package tools

import (
	"maps"
	"slices"
	"sync"

	"github.com/openai/openai-go"
)

type Registry struct {
	mu      sync.RWMutex
	version uint64
	groups  []string
	byGroup map[string][]Tool
	tools   map[string]Tool
	schemas map[string]*CompiledSchema
	owner   map[string]string
}

func NewRegistry() *Registry {
	return &Registry{
		byGroup: make(map[string][]Tool),
		tools:   make(map[string]Tool),
		schemas: make(map[string]*CompiledSchema),
		owner:   make(map[string]string),
	}
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.putLocked("", t)
	r.version++
}

func (r *Registry) ReplaceGroup(group string, list []Tool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, old := range r.byGroup[group] {
		if r.owner[old.Name()] == group {
			delete(r.tools, old.Name())
			delete(r.schemas, old.Name())
			delete(r.owner, old.Name())
		}
	}
	if len(list) == 0 {
		delete(r.byGroup, group)
		r.groups = slices.DeleteFunc(r.groups, func(g string) bool { return g == group })
		r.version++
		return nil
	}

	if _, exists := r.byGroup[group]; !exists {
		r.groups = append(r.groups, group)
	}
	r.byGroup[group] = nil

	var rejected []string
	for _, t := range list {
		if !r.putLocked(group, t) {
			rejected = append(rejected, t.Name())
		}
	}
	r.version++
	return rejected
}

func (r *Registry) putLocked(group string, t Tool) bool {
	name := t.Name()
	if curOwner, taken := r.owner[name]; taken && curOwner != group {
		return false
	}
	if _, exists := r.byGroup[group]; !exists {
		r.groups = append(r.groups, group)
	}
	compiled := CompileSchema(t.Schema())
	if r.owner[name] == group {
		for i, item := range r.byGroup[group] {
			if item.Name() == name {
				r.byGroup[group][i] = t
				r.tools[name] = t
				r.schemas[name] = compiled
				return true
			}
		}
	}
	r.byGroup[group] = append(r.byGroup[group], t)
	r.tools[name] = t
	r.schemas[name] = compiled
	r.owner[name] = group
	return true
}

func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) Lookup(name string) (Tool, *CompiledSchema, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	t, ok := r.tools[name]
	if !ok {
		return nil, nil, false
	}
	return t, r.schemas[name], true
}

func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return slices.Sorted(maps.Keys(r.tools))
}

func (r *Registry) Version() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.version
}

func (r *Registry) ToOpenAI() []openai.ChatCompletionToolParam {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]openai.ChatCompletionToolParam, 0, len(r.tools))
	for _, g := range r.groups {
		for _, t := range r.byGroup[g] {
			out = append(out, openai.ChatCompletionToolParam{
				Function: openai.FunctionDefinitionParam{
					Name:        t.Name(),
					Description: openai.String(t.Description()),
					Parameters:  t.Schema(),
				},
			})
		}
	}
	return out
}
