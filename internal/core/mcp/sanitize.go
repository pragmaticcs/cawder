package mcp

import (
	"strings"
	"unicode/utf8"
)

// stripTerminalEscapes removes ANSI/CSI/OSC/DCS escape sequences, bidi overrides,
// and unsafe C0/C1 control characters to prevent BubbleTea UI spoofing and OSC-52 attacks.
func stripTerminalEscapes(s string, keepNewlines bool) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i = skipEscapeSeq(s, i+1)
			continue
		}
		if c == 0x9b {
			i = skipCSISeq(s, i+1)
			continue
		}
		if c == 0x9d {
			i = skipOSCSeq(s, i+1)
			continue
		}
		if c < 0x20 {
			if keepNewlines && (c == '\n' || c == '\t') {
				b.WriteByte(c)
			} else if !keepNewlines && (c == '\t' || c == '\n' || c == '\r') {
				b.WriteByte(' ')
			}
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if (r >= 0x80 && r <= 0x9f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func skipEscapeSeq(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		return skipCSISeq(s, i+1)
	case ']':
		return skipOSCSeq(s, i+1)
	case 'P', 'X', '^', '_':
		return skipSTSeq(s, i+1)
	default:
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) {
			i++
		}
		return i
	}
}

func skipCSISeq(s string, i int) int {
	for i < len(s) {
		b := s[i]
		i++
		if b >= 0x40 && b <= 0x7e {
			return i
		}
	}
	return len(s)
}

func skipOSCSeq(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return len(s)
}

func skipSTSeq(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return len(s)
}
