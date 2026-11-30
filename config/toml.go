package config

import (
	"fmt"
	"strconv"
	"strings"
)

// entry is one key of a file: its value (string, int64, float64, bool,
// []any or map[string]any inside an array), and where it is written.
type entry struct {
	val  any
	file string
	line int
}

func (e entry) at() string { return fmt.Sprintf("%s:%d", e.file, e.line) }

// tomlParser reads the TOML vuka.toml is written in into dotted keys:
// tables, dotted and quoted keys, strings (basic, literal, multi-line),
// integers, floats, booleans, arrays and inline tables (flattened). A
// date stays its text; an array of tables is an error.
type tomlParser struct {
	file string
	src  string
	i    int
	line int
	out  map[string]entry
}

func parseTOML(file string, src []byte) (map[string]entry, error) {
	p := &tomlParser{file: file, src: strings.ReplaceAll(strings.TrimPrefix(string(src), "\xef\xbb\xbf"), "\r\n", "\n"), line: 1, out: map[string]entry{}}
	table := ""
	for {
		p.space(true)
		if p.i >= len(p.src) {
			return p.out, nil
		}
		switch p.src[p.i] {
		case '[':
			if strings.HasPrefix(p.src[p.i:], "[[") {
				return nil, p.errorf("an array of tables ([[…]]) is not supported in vuka.toml")
			}
			p.i++
			p.space(false)
			parts, err := p.key()
			if err != nil {
				return nil, err
			}
			p.space(false)
			if p.i >= len(p.src) || p.src[p.i] != ']' {
				return nil, p.errorf("a table's name ends with ]")
			}
			p.i++
			table = strings.Join(parts, ".")
		default:
			parts, err := p.key()
			if err != nil {
				return nil, err
			}
			p.space(false)
			if p.i >= len(p.src) || p.src[p.i] != '=' {
				return nil, p.errorf("expected key = value")
			}
			p.i++
			p.space(false)
			key := strings.Join(parts, ".")
			if table != "" {
				key = table + "." + key
			}
			line := p.line
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			if err := p.set(key, v, line); err != nil {
				return nil, err
			}
		}
		if err := p.endLine(); err != nil {
			return nil, err
		}
	}
}

func (p *tomlParser) errorf(format string, args ...any) error {
	return fmt.Errorf("%s:%d: %s", p.file, p.line, fmt.Sprintf(format, args...))
}

func (p *tomlParser) set(key string, v any, line int) error {
	if m, ok := v.(map[string]any); ok {
		for k, sub := range m {
			if err := p.set(key+"."+k, sub, line); err != nil {
				return err
			}
		}
		return nil
	}
	if prev, dup := p.out[key]; dup {
		return fmt.Errorf("%s:%d: %s is set twice (first at line %d)", p.file, line, key, prev.line)
	}
	p.out[key] = entry{val: v, file: p.file, line: line}
	return nil
}

// space skips blanks and comments; with lines, newlines too.
func (p *tomlParser) space(lines bool) {
	for p.i < len(p.src) {
		switch c := p.src[p.i]; {
		case c == ' ' || c == '\t':
			p.i++
		case c == '#':
			for p.i < len(p.src) && p.src[p.i] != '\n' {
				p.i++
			}
		case c == '\n' && lines:
			p.i++
			p.line++
		default:
			return
		}
	}
}

func (p *tomlParser) endLine() error {
	p.space(false)
	if p.i < len(p.src) && p.src[p.i] != '\n' {
		return p.errorf("unexpected %q after the value", p.src[p.i])
	}
	return nil
}

func bareKeyByte(c byte) bool {
	return c == '_' || c == '-' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func (p *tomlParser) key() ([]string, error) {
	var parts []string
	for {
		p.space(false)
		if p.i >= len(p.src) {
			return nil, p.errorf("expected a key")
		}
		switch c := p.src[p.i]; {
		case c == '"' || c == '\'':
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			parts = append(parts, s)
		case bareKeyByte(c):
			start := p.i
			for p.i < len(p.src) && bareKeyByte(p.src[p.i]) {
				p.i++
			}
			parts = append(parts, p.src[start:p.i])
		default:
			return nil, p.errorf("expected a key, found %q", c)
		}
		p.space(false)
		if p.i < len(p.src) && p.src[p.i] == '.' {
			p.i++
			continue
		}
		return parts, nil
	}
}

func (p *tomlParser) value() (any, error) {
	if p.i >= len(p.src) {
		return nil, p.errorf("expected a value")
	}
	switch c := p.src[p.i]; c {
	case '"', '\'':
		return p.str()
	case '[':
		return p.array()
	case '{':
		return p.inline()
	}
	start := p.i
	for p.i < len(p.src) && !strings.ContainsRune(" \t\n#,]}", rune(p.src[p.i])) {
		p.i++
	}
	// a date-time's space: 1979-05-27 07:32:00
	if p.i+1 < len(p.src) && p.src[p.i] == ' ' && len(p.src[start:p.i]) == 10 && p.src[start+4] == '-' && '0' <= p.src[p.i+1] && p.src[p.i+1] <= '9' {
		p.i++
		for p.i < len(p.src) && !strings.ContainsRune(" \t\n#,]}", rune(p.src[p.i])) {
			p.i++
		}
	}
	raw := p.src[start:p.i]
	switch raw {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "":
		return nil, p.errorf("expected a value")
	}
	clean := strings.ReplaceAll(raw, "_", "")
	if n, err := strconv.ParseInt(clean, 0, 64); err == nil {
		return n, nil
	}
	switch clean {
	case "inf", "+inf", "-inf", "nan", "+nan", "-nan":
		f, _ := strconv.ParseFloat(strings.TrimPrefix(clean, "+"), 64)
		return f, nil
	}
	if f, err := strconv.ParseFloat(clean, 64); err == nil {
		return f, nil
	}
	if len(raw) >= 8 && (raw[4] == '-' || raw[2] == ':') {
		return raw, nil // a date or time, as written
	}
	return nil, p.errorf("%s is not a value: quote a string (\"%s\")", raw, raw)
}

func (p *tomlParser) array() ([]any, error) {
	p.i++
	out := []any{}
	for {
		p.space(true)
		if p.i >= len(p.src) {
			return nil, p.errorf("an array ends with ]")
		}
		if p.src[p.i] == ']' {
			p.i++
			return out, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.space(true)
		if p.i < len(p.src) && p.src[p.i] == ',' {
			p.i++
		} else if p.i < len(p.src) && p.src[p.i] != ']' {
			return nil, p.errorf("expected , or ] in an array")
		}
	}
}

func (p *tomlParser) inline() (map[string]any, error) {
	p.i++
	out := map[string]any{}
	for {
		p.space(false)
		if p.i < len(p.src) && p.src[p.i] == '}' {
			p.i++
			return out, nil
		}
		parts, err := p.key()
		if err != nil {
			return nil, err
		}
		p.space(false)
		if p.i >= len(p.src) || p.src[p.i] != '=' {
			return nil, p.errorf("expected key = value in an inline table")
		}
		p.i++
		p.space(false)
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		m := out
		for _, k := range parts[:len(parts)-1] {
			sub, ok := m[k].(map[string]any)
			if !ok {
				sub = map[string]any{}
				m[k] = sub
			}
			m = sub
		}
		m[parts[len(parts)-1]] = v
		p.space(false)
		if p.i < len(p.src) && p.src[p.i] == ',' {
			p.i++
		} else if p.i >= len(p.src) || p.src[p.i] != '}' {
			return nil, p.errorf("expected , or } in an inline table")
		}
	}
}

func (p *tomlParser) str() (string, error) {
	q := p.src[p.i]
	multi := strings.HasPrefix(p.src[p.i:], strings.Repeat(string(q), 3))
	if multi {
		p.i += 3
		if p.i < len(p.src) && p.src[p.i] == '\n' {
			p.i++
			p.line++
		}
	} else {
		p.i++
	}
	var b strings.Builder
	for {
		if p.i >= len(p.src) || !multi && p.src[p.i] == '\n' {
			return "", p.errorf("unterminated string")
		}
		c := p.src[p.i]
		if multi && strings.HasPrefix(p.src[p.i:], strings.Repeat(string(q), 3)) {
			p.i += 3
			return b.String(), nil
		}
		if !multi && c == q {
			p.i++
			return b.String(), nil
		}
		if c == '\n' {
			p.line++
		}
		if c == '\\' && q == '"' && p.i+1 < len(p.src) {
			p.i++
			switch e := p.src[p.i]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case '"', '\\':
				b.WriteByte(e)
			case 'u', 'U':
				n := 4
				if e == 'U' {
					n = 8
				}
				if p.i+n >= len(p.src) {
					return "", p.errorf("short \\%c escape", e)
				}
				r, err := strconv.ParseUint(p.src[p.i+1:p.i+1+n], 16, 32)
				if err != nil {
					return "", p.errorf("bad \\%c escape", e)
				}
				b.WriteRune(rune(r))
				p.i += n
			case '\n':
				if !multi {
					return "", p.errorf("unterminated string")
				}
				p.line++
				for p.i+1 < len(p.src) && strings.ContainsRune(" \t\n", rune(p.src[p.i+1])) {
					p.i++
					if p.src[p.i] == '\n' {
						p.line++
					}
				}
			default:
				return "", p.errorf("unknown escape \\%c", e)
			}
			p.i++
			continue
		}
		b.WriteByte(c)
		p.i++
	}
}
