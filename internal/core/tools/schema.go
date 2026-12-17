package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxValidationDepth  = 32
	maxValidationErrors = 4
)

type CompiledSchema struct {
	raw      map[string]any
	patterns map[string]*regexp.Regexp
}

func CompileSchema(schema map[string]any) *CompiledSchema {
	if len(schema) == 0 {
		return &CompiledSchema{}
	}
	patterns := make(map[string]*regexp.Regexp)
	precompilePatterns(schema, patterns, 0)
	return &CompiledSchema{
		raw:      schema,
		patterns: patterns,
	}
}

func precompilePatterns(v any, patterns map[string]*regexp.Regexp, depth int) {
	if depth > maxValidationDepth {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		if pat, ok := x["pattern"].(string); ok && pat != "" {
			compilePatternInto(pat, patterns)
		}
		if pp, ok := x["patternProperties"].(map[string]any); ok {
			for pat := range pp {
				compilePatternInto(pat, patterns)
			}
		}
		for k, child := range x {
			if k == "default" || k == "examples" || k == "enum" || k == "const" {
				continue
			}
			precompilePatterns(child, patterns, depth+1)
		}
	case []any:
		for _, child := range x {
			precompilePatterns(child, patterns, depth+1)
		}
	}
}

func compilePatternInto(pat string, patterns map[string]*regexp.Regexp) {
	if pat == "" {
		return
	}
	if _, seen := patterns[pat]; !seen {
		if re, err := regexp.Compile(pat); err == nil {
			patterns[pat] = re
		}
	}
}

func ValidateArgs(schema map[string]any, raw json.RawMessage) (json.RawMessage, error) {
	return CompileSchema(schema).Prepare(raw)
}

func (s *CompiledSchema) Prepare(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || (trimmed == "null" && (s == nil || !s.allowsNull(s.raw, 0))) {
		trimmed = "{}"
	}

	val, err := decodeSingleJSON(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if s == nil || len(s.raw) == 0 {
		return json.RawMessage(trimmed), nil
	}

	coerced, changed := s.coerceNode(val, s.raw, 0)
	var errs []string
	s.validateNode("arguments", coerced, s.raw, 0, &errs)
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	if !changed {
		return json.RawMessage(trimmed), nil
	}

	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(coerced); err != nil {
		return nil, err
	}
	return json.RawMessage(strings.TrimSuffix(b.String(), "\n")), nil
}

func decodeSingleJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON value")
		}
		return nil, err
	}
	return val, nil
}

func (s *CompiledSchema) resolveRef(ref string) map[string]any {
	if s.raw == nil || ref == "" || ref[0] != '#' {
		return nil
	}
	if ref == "#" {
		return s.raw
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}

	var cur any = s.raw
	for _, seg := range strings.Split(ref[2:], "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		switch x := cur.(type) {
		case map[string]any:
			next, ok := x[seg]
			if !ok {
				return nil
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(x) {
				return nil
			}
			cur = x[idx]
		default:
			return nil
		}
	}
	m, _ := cur.(map[string]any)
	return m
}

func (s *CompiledSchema) allowsNull(node map[string]any, depth int) bool {
	if len(node) == 0 || depth > maxValidationDepth {
		return true
	}
	if ref, ok := node["$ref"].(string); ok {
		if target := s.resolveRef(ref); target != nil && !s.allowsNull(target, depth+1) {
			return false
		}
	}
	if c, hasConst := node["const"]; hasConst && c != nil {
		return false
	}
	if enumVals, ok := sliceOfAny(node["enum"]); ok && len(enumVals) > 0 {
		if !slices.ContainsFunc(enumVals, func(e any) bool { return e == nil }) {
			return false
		}
	}
	if types := schemaTypes(node); len(types) > 0 {
		if !slices.Contains(types, "null") {
			return false
		}
	}
	for _, key := range [2]string{"anyOf", "oneOf"} {
		if branches, ok := node[key].([]any); ok && len(branches) > 0 {
			anyAllows := false
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok && s.allowsNull(bm, depth+1) {
					anyAllows = true
					break
				}
			}
			if !anyAllows {
				return false
			}
		}
	}
	if allOf, ok := node["allOf"].([]any); ok {
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok && !s.allowsNull(sm, depth+1) {
				return false
			}
		}
	}
	return true
}

func (s *CompiledSchema) coerceNode(val any, node map[string]any, depth int) (any, bool) {
	if node == nil || depth > maxValidationDepth {
		return val, false
	}
	changed := false

	if ref, ok := node["$ref"].(string); ok {
		if target := s.resolveRef(ref); target != nil {
			next, c := s.coerceNode(val, target, depth+1)
			val = next
			changed = changed || c
		}
	}

	if allOf, ok := node["allOf"].([]any); ok {
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok {
				next, c := s.coerceNode(val, sm, depth+1)
				val = next
				changed = changed || c
			}
		}
	}

	for _, key := range [2]string{"anyOf", "oneOf"} {
		if branches, ok := node[key].([]any); ok {
			if next, c := s.coerceUnion(val, branches, depth+1); c {
				val = next
				changed = true
			}
		}
	}

	types := schemaTypes(node)
	if slices.Contains(types, "integer") && !slices.Contains(types, "number") {
		if n, ok := normalizeWholeFloatToInt64(val); ok {
			return n, true
		}
	}

	if str, ok := val.(string); ok && len(types) > 0 && !slices.Contains(types, "string") {
		if coerced, c := s.coerceFromString(str, types, node, depth+1); c {
			return coerced, true
		}
	}

	switch x := val.(type) {
	case map[string]any:
		props, _ := node["properties"].(map[string]any)
		addMap, hasAddSchema := node["additionalProperties"].(map[string]any)
		_, hasPatternProps := node["patternProperties"].(map[string]any)
		if len(props) > 0 || hasAddSchema || hasPatternProps {
			reqSet := stringSet(sliceOfStrings(node["required"]))
			var out map[string]any
			for k, elem := range x {
				sub, ok := props[k].(map[string]any)
				if !ok {
					if matches := s.matchingPatternSchemas(k, node); len(matches) > 0 {
						sub = matches[0]
					} else if hasAddSchema {
						sub = addMap
					} else {
						continue
					}
				}
				if elem == nil && !reqSet[k] && len(sub) > 0 && !s.allowsNull(sub, depth+1) {
					if out == nil {
						out = maps.Clone(x)
					}
					delete(out, k)
					continue
				}
				next, c := s.coerceNode(elem, sub, depth+1)
				if c {
					if out == nil {
						out = maps.Clone(x)
					}
					out[k] = next
				}
			}
			if out != nil {
				return out, true
			}
		}
	case []any:
		prefix, _ := node["prefixItems"].([]any)
		itemsMap, hasItems := node["items"].(map[string]any)
		if len(prefix) > 0 || hasItems {
			var out []any
			for i, elem := range x {
				var sub map[string]any
				if i < len(prefix) {
					sub, _ = prefix[i].(map[string]any)
				} else if hasItems {
					sub = itemsMap
				}
				if sub == nil {
					continue
				}
				next, c := s.coerceNode(elem, sub, depth+1)
				if c {
					if out == nil {
						out = slices.Clone(x)
					}
					out[i] = next
				}
			}
			if out != nil {
				return out, true
			}
		}
	}

	return val, changed
}

func (s *CompiledSchema) coerceUnion(val any, branches []any, depth int) (any, bool) {
	for _, b := range branches {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		var errs []string
		s.validateNode("", val, bm, depth, &errs)
		if len(errs) == 0 {
			return val, false
		}
	}
	for _, b := range branches {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		cand, c := s.coerceNode(val, bm, depth)
		if !c {
			continue
		}
		var errs []string
		s.validateNode("", cand, bm, depth, &errs)
		if len(errs) == 0 {
			return cand, true
		}
	}
	return val, false
}

func (s *CompiledSchema) coerceFromString(raw string, types []string, node map[string]any, depth int) (any, bool) {
	trimmed := strings.TrimSpace(raw)
	for _, typ := range types {
		switch typ {
		case "integer":
			if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return n, true
			}
			if f, err := strconv.ParseFloat(trimmed, 64); err == nil &&
				!math.IsNaN(f) && !math.IsInf(f, 0) && f >= -1<<53 && f <= 1<<53 && math.Trunc(f) == f {
				return int64(f), true
			}
		case "number":
			if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		case "boolean":
			if strings.EqualFold(trimmed, "true") {
				return true, true
			}
			if strings.EqualFold(trimmed, "false") {
				return false, true
			}
		case "object":
			if sub, err := decodeSingleJSON(trimmed); err == nil {
				if m, ok := sub.(map[string]any); ok {
					coerced, _ := s.coerceNode(m, node, depth)
					return coerced, true
				}
			}
		case "array":
			if sub, err := decodeSingleJSON(trimmed); err == nil {
				if arr, ok := sub.([]any); ok {
					coerced, _ := s.coerceNode(arr, node, depth)
					return coerced, true
				}
			}
		}
	}
	return raw, false
}

func normalizeWholeFloatToInt64(val any) (int64, bool) {
	switch x := val.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			return 0, false
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) &&
			f >= -1<<53 && f <= 1<<53 && math.Trunc(f) == f {
			return int64(f), true
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= -1<<53 && x <= 1<<53 && math.Trunc(x) == x {
			return int64(x), true
		}
	}
	return 0, false
}

func (s *CompiledSchema) validateNode(path string, val any, node map[string]any, depth int, errs *[]string) {
	if node == nil || len(*errs) >= maxValidationErrors {
		return
	}
	if depth > maxValidationDepth {
		addSchemaErr(errs, "%s: schema nesting exceeds depth %d", path, maxValidationDepth)
		return
	}

	if ref, ok := node["$ref"].(string); ok {
		if target := s.resolveRef(ref); target != nil {
			s.validateNode(path, val, target, depth+1, errs)
			if len(*errs) >= maxValidationErrors {
				return
			}
		}
	}

	if allowed := schemaTypes(node); len(allowed) > 0 {
		if !slices.ContainsFunc(allowed, func(t string) bool { return matchesType(val, t) }) {
			addSchemaErr(errs, "%s: expected %s, got %s", path, strings.Join(allowed, " or "), jsonTypeName(val))
			return
		}
	}

	if c, hasConst := node["const"]; hasConst && !jsonValuesEqual(val, c) {
		addSchemaErr(errs, "%s: must equal %s", path, formatJSONShort(c))
	}

	if enumVals, ok := sliceOfAny(node["enum"]); ok && len(enumVals) > 0 {
		if !slices.ContainsFunc(enumVals, func(e any) bool { return jsonValuesEqual(val, e) }) {
			addSchemaErr(errs, "%s: invalid value %s; must be one of: %s", path, formatJSONShort(val), formatEnumList(enumVals))
		}
	}

	switch x := val.(type) {
	case map[string]any:
		s.validateObject(path, x, node, depth, errs)
	case []any:
		s.validateArray(path, x, node, depth, errs)
	case string:
		s.validateString(path, x, node, errs)
	default:
		if _, ok := toFloat(val); ok {
			validateNumber(path, val, node, errs)
		}
	}

	if allOf, ok := node["allOf"].([]any); ok {
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok {
				s.validateNode(path, val, sm, depth+1, errs)
			}
		}
	}
	if anyOf, ok := node["anyOf"].([]any); ok {
		s.validateUnion(path, val, anyOf, false, depth+1, errs)
	}
	if oneOf, ok := node["oneOf"].([]any); ok {
		s.validateUnion(path, val, oneOf, true, depth+1, errs)
	}
	if notMap, ok := node["not"].(map[string]any); ok {
		var subErrs []string
		s.validateNode(path, val, notMap, depth+1, &subErrs)
		if len(subErrs) == 0 {
			addSchemaErr(errs, "%s: must not match disallowed schema", path)
		}
	}
}

func (s *CompiledSchema) validateObject(path string, obj map[string]any, node map[string]any, depth int, errs *[]string) {
	if minP, ok := toInt(node["minProperties"]); ok && len(obj) < minP {
		addSchemaErr(errs, "%s: expected at least %d properties, got %d", path, minP, len(obj))
	}
	if maxP, ok := toInt(node["maxProperties"]); ok && len(obj) > maxP {
		addSchemaErr(errs, "%s: expected at most %d properties, got %d", path, maxP, len(obj))
	}

	props, _ := node["properties"].(map[string]any)
	propNames := make([]string, 0, len(props))
	for k := range props {
		propNames = append(propNames, k)
	}
	slices.Sort(propNames)

	apBool, isAPBool := node["additionalProperties"].(bool)
	apFalse := isAPBool && !apBool

	var unexpected []string
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		if _, known := props[k]; !known && len(s.matchingPatternSchemas(k, node)) == 0 {
			unexpected = append(unexpected, k)
		}
	}

	for _, req := range sliceOfStrings(node["required"]) {
		if _, ok := obj[req]; !ok {
			if !apFalse {
				if hint := SuggestName(req, unexpected); hint != "" {
					addSchemaErr(errs, "%s: missing required property %q (received unexpected %q — did you mean %q?)", path, req, hint, req)
					continue
				}
			}
			addSchemaErr(errs, "%s: missing required property %q", path, req)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(obj)) {
		if len(*errs) >= maxValidationErrors {
			return
		}
		if sub, ok := props[k].(map[string]any); ok {
			s.validateNode(path+"."+k, obj[k], sub, depth+1, errs)
			continue
		}
		if _, known := props[k]; known {
			continue
		}
		if matches := s.matchingPatternSchemas(k, node); len(matches) > 0 {
			for _, sub := range matches {
				s.validateNode(path+"."+k, obj[k], sub, depth+1, errs)
			}
			continue
		}
		switch ap := node["additionalProperties"].(type) {
		case bool:
			if !ap {
				if hint := SuggestName(k, propNames); hint != "" {
					addSchemaErr(errs, "%s: unknown property %q (did you mean %q?)", path, k, hint)
				} else {
					addSchemaErr(errs, "%s: unknown property %q", path, k)
				}
			}
		case map[string]any:
			s.validateNode(path+"."+k, obj[k], ap, depth+1, errs)
		}
	}
}

func (s *CompiledSchema) matchingPatternSchemas(key string, node map[string]any) []map[string]any {
	pp, ok := node["patternProperties"].(map[string]any)
	if !ok || len(pp) == 0 {
		return nil
	}
	var matched []map[string]any
	for _, pat := range slices.Sorted(maps.Keys(pp)) {
		re := s.patterns[pat]
		if re != nil && re.MatchString(key) {
			if sub, ok := pp[pat].(map[string]any); ok {
				matched = append(matched, sub)
			}
		}
	}
	return matched
}

func (s *CompiledSchema) validateArray(path string, arr []any, node map[string]any, depth int, errs *[]string) {
	if minI, ok := toInt(node["minItems"]); ok && len(arr) < minI {
		addSchemaErr(errs, "%s: expected at least %d items, got %d", path, minI, len(arr))
	}
	if maxI, ok := toInt(node["maxItems"]); ok && len(arr) > maxI {
		addSchemaErr(errs, "%s: expected at most %d items, got %d", path, maxI, len(arr))
	}
	if uniq, ok := node["uniqueItems"].(bool); ok && uniq {
		checkUniqueItems(path, arr, errs)
	}

	prefix, _ := node["prefixItems"].([]any)
	itemsBool, hasItemsBool := node["items"].(bool)
	itemsMap, hasItemsMap := node["items"].(map[string]any)

	for i, elem := range arr {
		if len(*errs) >= maxValidationErrors {
			return
		}
		elemPath := fmt.Sprintf("%s[%d]", path, i)
		if i < len(prefix) {
			if sub, ok := prefix[i].(map[string]any); ok {
				s.validateNode(elemPath, elem, sub, depth+1, errs)
			}
			continue
		}
		if hasItemsBool && !itemsBool {
			addSchemaErr(errs, "%s: unexpected item at index %d (max %d tuple items)", path, i, len(prefix))
			return
		}
		if hasItemsMap {
			s.validateNode(elemPath, elem, itemsMap, depth+1, errs)
		}
	}
}

func checkUniqueItems(path string, arr []any, errs *[]string) {
	for i := range arr {
		for j := i + 1; j < len(arr); j++ {
			if jsonValuesEqual(arr[i], arr[j]) {
				addSchemaErr(errs, "%s: items at [%d] and [%d] must be unique", path, i, j)
				return
			}
		}
	}
}

func (s *CompiledSchema) validateString(path, str string, node map[string]any, errs *[]string) {
	runes := utf8.RuneCountInString(str)
	if minL, ok := toInt(node["minLength"]); ok && runes < minL {
		addSchemaErr(errs, "%s: length %d is shorter than minLength %d", path, runes, minL)
	}
	if maxL, ok := toInt(node["maxLength"]); ok && runes > maxL {
		addSchemaErr(errs, "%s: length %d exceeds maxLength %d", path, runes, maxL)
	}
	if pat, ok := node["pattern"].(string); ok && pat != "" {
		if re := s.patterns[pat]; re != nil && !re.MatchString(str) {
			addSchemaErr(errs, "%s: value does not match pattern %q", path, pat)
		}
	}
}

func validateNumber(path string, val any, node map[string]any, errs *[]string) {
	f, _ := toFloat(val)

	if rawMin, has := node["minimum"]; has {
		exBool, _ := node["exclusiveMinimum"].(bool)
		if cmp, ok := compareNumbers(val, rawMin); ok {
			if exBool && cmp <= 0 {
				addSchemaErr(errs, "%s: %s must be > %s", path, formatJSONShort(val), formatJSONShort(rawMin))
			} else if !exBool && cmp < 0 {
				addSchemaErr(errs, "%s: %s must be >= %s", path, formatJSONShort(val), formatJSONShort(rawMin))
			}
		}
	}
	if rawExMin, has := node["exclusiveMinimum"]; has {
		if _, isBool := rawExMin.(bool); !isBool {
			if cmp, ok := compareNumbers(val, rawExMin); ok && cmp <= 0 {
				addSchemaErr(errs, "%s: %s must be > %s", path, formatJSONShort(val), formatJSONShort(rawExMin))
			}
		}
	}
	if rawMax, has := node["maximum"]; has {
		exBool, _ := node["exclusiveMaximum"].(bool)
		if cmp, ok := compareNumbers(val, rawMax); ok {
			if exBool && cmp >= 0 {
				addSchemaErr(errs, "%s: %s must be < %s", path, formatJSONShort(val), formatJSONShort(rawMax))
			} else if !exBool && cmp > 0 {
				addSchemaErr(errs, "%s: %s must be <= %s", path, formatJSONShort(val), formatJSONShort(rawMax))
			}
		}
	}
	if rawExMax, has := node["exclusiveMaximum"]; has {
		if _, isBool := rawExMax.(bool); !isBool {
			if cmp, ok := compareNumbers(val, rawExMax); ok && cmp >= 0 {
				addSchemaErr(errs, "%s: %s must be < %s", path, formatJSONShort(val), formatJSONShort(rawExMax))
			}
		}
	}
	if step, ok := toFloat(node["multipleOf"]); ok && step > 0 {
		quot := f / step
		if !math.IsInf(quot, 0) && math.Abs(quot-math.Round(quot)) > 1e-9 {
			addSchemaErr(errs, "%s: %s must be a multiple of %v", path, formatJSONShort(val), step)
		}
	}
}

func compareNumbers(a, b any) (int, bool) {
	if ia, okA := toExactInt64(a); okA {
		if ib, okB := toExactInt64(b); okB {
			switch {
			case ia < ib:
				return -1, true
			case ia > ib:
				return 1, true
			default:
				return 0, true
			}
		}
	}
	fa, okA := toFloat(a)
	fb, okB := toFloat(b)
	if !okA || !okB {
		return 0, false
	}
	switch {
	case fa < fb:
		return -1, true
	case fa > fb:
		return 1, true
	default:
		return 0, true
	}
}

func (s *CompiledSchema) validateUnion(path string, val any, branches []any, exactOne bool, depth int, errs *[]string) {
	passed := 0
	bestErr := ""
	bestScore := -1

	for _, b := range branches {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		var subErrs []string
		s.validateNode(path, val, bm, depth, &subErrs)
		if len(subErrs) == 0 {
			passed++
			if !exactOne {
				return
			}
			continue
		}
		score := branchErrorPriority(val, bm)
		if score > bestScore {
			bestScore = score
			bestErr = subErrs[0]
		}
	}

	if passed == 0 {
		if bestErr != "" {
			addSchemaErr(errs, "%s", bestErr)
		} else {
			addSchemaErr(errs, "%s: did not match any allowed schema variant", path)
		}
	} else if exactOne && passed > 1 {
		addSchemaErr(errs, "%s: matched %d variants in oneOf, expected 1", path, passed)
	}
}

func branchErrorPriority(val any, bm map[string]any) int {
	types := schemaTypes(bm)
	if len(types) == 0 {
		return 1
	}
	if slices.ContainsFunc(types, func(t string) bool { return matchesType(val, t) }) {
		return 2
	}
	if val != nil && len(types) == 1 && types[0] == "null" {
		return 0
	}
	return 1
}

// SuggestName returns the closest candidate for typo recovery, or "" if none is close.
func SuggestName(input string, candidates []string) string {
	if input == "" || len(candidates) == 0 {
		return ""
	}
	inLower := strings.ToLower(input)
	inNorm := stripSeparators(inLower)

	best := ""
	bestScore := math.MaxInt
	for _, cand := range candidates {
		cLower := strings.ToLower(cand)
		cNorm := stripSeparators(cLower)
		if inNorm != "" && inNorm == cNorm {
			return cand
		}
		maxLen := max(len([]rune(inLower)), len([]rune(cLower)))
		limit := maxLen / 3
		switch {
		case maxLen <= 2:
			limit = 0
		case maxLen <= 5:
			limit = 1
		default:
			limit = max(2, limit)
		}

		d := editDistance(inLower, cLower)
		contained := len(inNorm) >= 3 && len(cNorm) >= 3 &&
			(strings.Contains(cNorm, inNorm) || strings.Contains(inNorm, cNorm))
		if (limit > 0 && d <= limit) || contained {
			score := d * 10
			if contained {
				score -= 5
			}
			if score < bestScore {
				bestScore = score
				best = cand
			}
		}
	}
	return best
}

func stripSeparators(s string) string {
	return strings.NewReplacer("_", "", "-", "", ".", "").Replace(s)
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	na, nb := len(ra), len(rb)
	if na == 0 {
		return nb
	}
	if nb == 0 {
		return na
	}
	prev2 := make([]int, nb+1)
	prev := make([]int, nb+1)
	cur := make([]int, nb+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= na; i++ {
		cur[0] = i
		for j := 1; j <= nb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d := min(cur[j-1]+1, min(prev[j]+1, prev[j-1]+cost))
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d = min(d, prev2[j-2]+1)
			}
			cur[j] = d
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[nb]
}

func schemaTypes(node map[string]any) []string {
	var out []string
	switch t := node["type"].(type) {
	case string:
		if t != "" {
			out = append(out, t)
		}
	case []string:
		out = append(out, t...)
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	if nullable, ok := node["nullable"].(bool); ok && nullable && len(out) > 0 && !slices.Contains(out, "null") {
		out = append(out, "null")
	}
	return out
}

func matchesType(val any, typ string) bool {
	switch typ {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "integer":
		return isJSONInteger(val)
	case "number":
		_, ok := toFloat(val)
		return ok
	default:
		return true
	}
}

func isJSONInteger(val any) bool {
	switch x := val.(type) {
	case int, int64, int32, uint, uint64:
		return true
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return true
		}
		f, err := x.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) &&
			f >= -1<<53 && f <= 1<<53 && math.Trunc(f) == f
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0) &&
			x >= -1<<53 && x <= 1<<53 && math.Trunc(x) == x
	case float32:
		f := float64(x)
		return !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	default:
		return false
	}
}

func toFloat(val any) (float64, bool) {
	switch x := val.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		f := float64(x)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint64:
		return float64(x), true
	default:
		return 0, false
	}
}

func toInt(val any) (int, bool) {
	switch x := val.(type) {
	case int:
		return x, true
	case int64:
		if x < math.MinInt || x > math.MaxInt {
			return 0, false
		}
		return int(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			if n < math.MinInt || n > math.MaxInt {
				return 0, false
			}
			return int(n), true
		}
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) ||
			f < -1<<53 || f > 1<<53 || math.Trunc(f) != f {
			return 0, false
		}
		n := int64(f)
		if n < math.MinInt || n > math.MaxInt {
			return 0, false
		}
		return int(n), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) ||
			x < -1<<53 || x > 1<<53 || math.Trunc(x) != x {
			return 0, false
		}
		n := int64(x)
		if n < math.MinInt || n > math.MaxInt {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func toExactInt64(val any) (int64, bool) {
	switch x := val.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case uint:
		if uint64(x) > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func jsonValuesEqual(a, b any) bool {
	if ia, okA := toExactInt64(a); okA {
		if ib, okB := toExactInt64(b); okB {
			return ia == ib
		}
	}
	if fa, okA := toFloat(a); okA {
		if fb, okB := toFloat(b); okB {
			return fa == fb
		}
		return false
	}
	switch xa := a.(type) {
	case nil:
		return b == nil
	case bool:
		xb, ok := b.(bool)
		return ok && xa == xb
	case string:
		xb, ok := b.(string)
		return ok && xa == xb
	case []any:
		xb, ok := b.([]any)
		if !ok || len(xa) != len(xb) {
			return false
		}
		for i := range xa {
			if !jsonValuesEqual(xa[i], xb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		xb, ok := b.(map[string]any)
		if !ok || len(xa) != len(xb) {
			return false
		}
		for k, va := range xa {
			vb, exists := xb[k]
			if !exists || !jsonValuesEqual(va, vb) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func jsonTypeName(val any) string {
	switch val.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case json.Number:
		if isJSONInteger(val) {
			return "integer"
		}
		return "number"
	default:
		if isJSONInteger(val) {
			return "integer"
		}
		if _, ok := toFloat(val); ok {
			return "number"
		}
		return fmt.Sprintf("%T", val)
	}
}

func sliceOfAny(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func sliceOfStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func stringSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

func formatJSONShort(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	s := string(b)
	if len(s) > 48 {
		return s[:45] + "..."
	}
	return s
}

func formatEnumList(vals []any) string {
	limit := min(len(vals), 8)
	parts := make([]string, limit)
	for i := range limit {
		parts[i] = formatJSONShort(vals[i])
	}
	out := strings.Join(parts, ", ")
	if len(vals) > limit {
		out += fmt.Sprintf(" (+%d more)", len(vals)-limit)
	}
	return out
}

func addSchemaErr(errs *[]string, format string, a ...any) {
	if len(*errs) < maxValidationErrors {
		*errs = append(*errs, fmt.Sprintf(format, a...))
	}
}
