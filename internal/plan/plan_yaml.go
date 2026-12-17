package plan

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// normalizeJSONC strips // and /* */ comments outside quoted strings and
// trailing commas before } or ] so the result passes json.Unmarshal.
func normalizeJSONC(data []byte) ([]byte, error) {
	s := strings.TrimPrefix(string(data), "\uFEFF")
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			b.WriteByte(c)
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			for i < len(s) && s[i] != '\n' {
				i++
			}
			if i < len(s) {
				b.WriteByte('\n')
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("unterminated block comment")
			}
			b.WriteByte(' ')
			i += 2 + end + 1 // positioned on '/'
		default:
			b.WriteByte(c)
		}
	}
	if inStr {
		return nil, fmt.Errorf("unterminated string")
	}
	return []byte(stripTrailingCommas(b.String())), nil
}

func stripTrailingCommas(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			b.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// parsePlanYAML parses the supported YAML subset into a Plan via generic
// decoding plus JSON tag mapping.
func parsePlanYAML(data []byte) (*Plan, error) {
	v, err := parseYAMLGeneric(string(data))
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("empty plan")
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, fmt.Errorf("plan YAML must be a mapping at the top level")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("decode plan YAML: %w", err)
	}
	var p Plan
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode plan YAML: %w", err)
	}
	return &p, nil
}

type yamlLine struct {
	indent int
	text   string
	raw    string
}

func yamlLines(src string) []yamlLine {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
	var out []yamlLine
	for _, raw := range strings.Split(src, "\n") {
		expanded := strings.ReplaceAll(raw, "\t", "  ")
		trimmed := strings.TrimSpace(expanded)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == "..." {
			continue
		}
		indent := len(expanded) - len(strings.TrimLeft(expanded, " "))
		if strings.HasPrefix(trimmed, "%") {
			continue
		}
		out = append(out, yamlLine{indent: indent, text: strings.TrimRight(expanded[indent:], " \t"), raw: expanded})
	}
	return out
}

func parseYAMLGeneric(src string) (any, error) {
	lines := yamlLines(src)
	if len(lines) == 0 {
		return nil, nil
	}
	p := &yamlParser{lines: lines}
	v, _, err := p.parseBlock(0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	return v, nil
}

type yamlParser struct {
	lines []yamlLine
}

func isListItem(text string) (item string, offset int, ok bool) {
	if text == "-" {
		return "", 1, true
	}
	if strings.HasPrefix(text, "- ") {
		rest := text[1:]
		n := len(rest) - len(strings.TrimLeft(rest, " "))
		return strings.TrimLeft(rest, " "), 1 + n, true
	}
	return "", 0, false
}

func (p *yamlParser) parseBlock(i, indent int) (any, int, error) {
	if i >= len(p.lines) {
		return nil, i, nil
	}
	if _, _, isItem := isListItem(p.lines[i].text); isItem && p.lines[i].indent == indent {
		return p.parseList(i, indent)
	}
	if key, _, ok := splitYAMLKey(p.lines[i].text); ok && p.lines[i].indent == indent {
		_ = key
		return p.parseMap(i, indent)
	}
	// Bare scalar block.
	v, err := parseYAMLScalar(strings.TrimSpace(stripYAMLComment(p.lines[i].text)))
	if err != nil {
		return nil, i, err
	}
	return v, i + 1, nil
}

func (p *yamlParser) parseList(i, indent int) (any, int, error) {
	var out []any
	for i < len(p.lines) {
		ln := p.lines[i]
		if ln.indent != indent {
			break
		}
		item, offset, isItem := isListItem(ln.text)
		if !isItem {
			break
		}
		itemIndent := indent + offset
		if item == "" {
			if i+1 < len(p.lines) && p.lines[i+1].indent > indent {
				v, next, err := p.parseBlock(i+1, p.lines[i+1].indent)
				if err != nil {
					return nil, i, err
				}
				out = append(out, v)
				i = next
			} else {
				out = append(out, nil)
				i++
			}
			continue
		}
		if _, _, isNested := isListItem(item); isNested {
			p.lines[i] = yamlLine{indent: itemIndent, text: item, raw: ln.raw}
			v, next, err := p.parseList(i, itemIndent)
			if err != nil {
				return nil, i, err
			}
			out = append(out, v)
			i = next
			continue
		}
		if _, _, isMap := splitYAMLKey(item); isMap {
			p.lines[i] = yamlLine{indent: itemIndent, text: item, raw: ln.raw}
			v, next, err := p.parseMap(i, itemIndent)
			if err != nil {
				return nil, i, err
			}
			out = append(out, v)
			i = next
			continue
		}
		v, err := parseYAMLScalar(strings.TrimSpace(stripYAMLComment(item)))
		if err != nil {
			return nil, i, err
		}
		out = append(out, v)
		i++
	}
	return out, i, nil
}

func (p *yamlParser) parseMap(i, indent int) (any, int, error) {
	out := map[string]any{}
	for i < len(p.lines) {
		ln := p.lines[i]
		if ln.indent != indent {
			break
		}
		if _, _, isItem := isListItem(ln.text); isItem {
			break
		}
		key, rest, ok := splitYAMLKey(ln.text)
		if !ok {
			return nil, i, fmt.Errorf("invalid YAML mapping line %q", ln.text)
		}
		name, err := yamlKeyName(key)
		if err != nil {
			return nil, i, err
		}
		restTrim := strings.TrimSpace(stripYAMLComment(rest))
		switch {
		case restTrim == "|" || restTrim == ">" || restTrim == "|-" || restTrim == ">-" || restTrim == "|+" || restTrim == ">+":
			j := i + 1
			var parts []string
			blockIndent := -1
			for j < len(p.lines) && p.lines[j].indent > indent {
				if blockIndent < 0 {
					blockIndent = p.lines[j].indent
				}
				raw := p.lines[j].raw
				if len(raw) >= blockIndent {
					parts = append(parts, raw[blockIndent:])
				} else {
					parts = append(parts, strings.TrimSpace(raw))
				}
				j++
			}
			sep := "\n"
			if strings.HasPrefix(restTrim, ">") {
				sep = " "
			}
			out[name] = strings.Join(parts, sep)
			if !strings.HasSuffix(restTrim, "-") && len(parts) > 0 {
				out[name] = out[name].(string) + "\n"
			}
			i = j
		case restTrim == "":
			if i+1 < len(p.lines) && p.lines[i+1].indent > indent {
				v, next, err := p.parseBlock(i+1, p.lines[i+1].indent)
				if err != nil {
					return nil, i, err
				}
				out[name] = v
				i = next
			} else if i+1 < len(p.lines) && p.lines[i+1].indent == indent {
				if _, _, isItem := isListItem(p.lines[i+1].text); isItem {
					v, next, err := p.parseList(i+1, indent)
					if err != nil {
						return nil, i, err
					}
					out[name] = v
					i = next
				} else {
					out[name] = nil
					i++
				}
			} else {
				out[name] = nil
				i++
			}
		default:
			v, err := parseYAMLScalar(restTrim)
			if err != nil {
				return nil, i, err
			}
			if _, isStr := v.(string); isStr && !strings.HasPrefix(restTrim, "\"") && !strings.HasPrefix(restTrim, "'") && !strings.HasPrefix(restTrim, "[") && !strings.HasPrefix(restTrim, "{") {
				// Plain scalar continuation lines.
				for i+1 < len(p.lines) && p.lines[i+1].indent > indent {
					if _, _, isItem := isListItem(p.lines[i+1].text); isItem {
						break
					}
					if _, _, isMap := splitYAMLKey(p.lines[i+1].text); isMap {
						break
					}
					v = v.(string) + " " + strings.TrimSpace(stripYAMLComment(p.lines[i+1].text))
					i++
				}
			}
			out[name] = v
			i++
		}
	}
	return out, i, nil
}

// splitYAMLKey splits "key: rest" at the first colon outside quotes/flow
// where the colon is followed by a space or end of line.
func splitYAMLKey(text string) (key, rest string, ok bool) {
	depth := 0
	inS, inD := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inS {
			if c == '\'' {
				inS = false
			}
			continue
		}
		if inD {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inD = false
			}
			continue
		}
		switch c {
		case '\'':
			inS = true
		case '"':
			inD = true
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ':':
			if depth == 0 && (i+1 >= len(text) || text[i+1] == ' ' || text[i+1] == '\t') {
				return strings.TrimSpace(text[:i]), strings.TrimSpace(text[i+1:]), true
			}
		}
	}
	return "", "", false
}

func yamlKeyName(key string) (string, error) {
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "\"") || strings.HasPrefix(key, "'") {
		v, err := parseYAMLQuoted(key)
		if err != nil {
			return "", err
		}
		if s, ok := v.(string); ok {
			return s, nil
		}
		return fmt.Sprint(v), nil
	}
	return key, nil
}

func stripYAMLComment(s string) string {
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inS {
			if c == '\'' {
				inS = false
			}
			continue
		}
		if inD {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inD = false
			}
			continue
		}
		switch c {
		case '\'':
			inS = true
		case '"':
			inD = true
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return strings.TrimRight(s[:i], " \t")
			}
		}
	}
	return s
}

func parseYAMLScalar(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	switch s[0] {
	case '[', '{':
		f := &flowParser{s: s}
		v, err := f.parseValue()
		if err != nil {
			return nil, err
		}
		f.skipWS()
		if f.pos < len(f.s) {
			return nil, fmt.Errorf("trailing characters in flow value %q", s)
		}
		return v, nil
	case '"', '\'':
		return parseYAMLQuoted(s)
	}
	switch strings.ToLower(s) {
	case "null", "~":
		return nil, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	clean := strings.ReplaceAll(s, "_", "")
	if iv, err := strconv.ParseInt(clean, 0, 64); err == nil {
		return iv, nil
	}
	if fv, err := strconv.ParseFloat(clean, 64); err == nil && looksNumeric(clean) {
		return fv, nil
	}
	return s, nil
}

func looksNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r == '.' || r == '-' || r == '+' || r == 'e' || r == 'E') {
			return false
		}
	}
	return true
}

func parseYAMLQuoted(s string) (any, error) {
	if strings.HasPrefix(s, "'") {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				if strings.TrimSpace(s[i+1:]) != "" {
					return nil, fmt.Errorf("trailing characters after quoted string %q", s)
				}
				return b.String(), nil
			}
			b.WriteByte(s[i])
		}
		return nil, fmt.Errorf("unterminated single-quoted string %q", s)
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			if strings.TrimSpace(s[i+1:]) != "" {
				return nil, fmt.Errorf("trailing characters after quoted string %q", s)
			}
			return b.String(), nil
		}
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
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
			case '0':
				b.WriteByte(0)
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case '/':
				b.WriteByte('/')
			case 'u':
				if i+4 >= len(s) {
					return nil, fmt.Errorf("invalid unicode escape in %q", s)
				}
				n, err := strconv.ParseInt(s[i+1:i+5], 16, 32)
				if err != nil {
					return nil, fmt.Errorf("invalid unicode escape in %q", s)
				}
				b.WriteRune(rune(n))
				i += 4
			case 'x':
				if i+2 >= len(s) {
					return nil, fmt.Errorf("invalid hex escape in %q", s)
				}
				n, err := strconv.ParseInt(s[i+1:i+3], 16, 32)
				if err != nil {
					return nil, fmt.Errorf("invalid hex escape in %q", s)
				}
				b.WriteRune(rune(n))
				i += 2
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return nil, fmt.Errorf("unterminated double-quoted string %q", s)
}

type flowParser struct {
	s   string
	pos int
}

func (f *flowParser) skipWS() {
	for f.pos < len(f.s) && (f.s[f.pos] == ' ' || f.s[f.pos] == '\t') {
		f.pos++
	}
}

func (f *flowParser) parseValue() (any, error) {
	f.skipWS()
	if f.pos >= len(f.s) {
		return nil, nil
	}
	switch f.s[f.pos] {
	case '[':
		f.pos++
		out := []any{}
		f.skipWS()
		if f.pos < len(f.s) && f.s[f.pos] == ']' {
			f.pos++
			return out, nil
		}
		for {
			v, err := f.parseValue()
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			f.skipWS()
			if f.pos < len(f.s) && f.s[f.pos] == ',' {
				f.pos++
				continue
			}
			if f.pos < len(f.s) && f.s[f.pos] == ']' {
				f.pos++
				return out, nil
			}
			return nil, fmt.Errorf("expected ',' or ']' in flow sequence %q", f.s)
		}
	case '{':
		f.pos++
		out := map[string]any{}
		f.skipWS()
		if f.pos < len(f.s) && f.s[f.pos] == '}' {
			f.pos++
			return out, nil
		}
		for {
			kv, err := f.parseValue()
			if err != nil {
				return nil, err
			}
			f.skipWS()
			if f.pos >= len(f.s) || f.s[f.pos] != ':' {
				return nil, fmt.Errorf("expected ':' in flow mapping %q", f.s)
			}
			f.pos++
			v, err := f.parseValue()
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(kv)] = v
			f.skipWS()
			if f.pos < len(f.s) && f.s[f.pos] == ',' {
				f.pos++
				continue
			}
			if f.pos < len(f.s) && f.s[f.pos] == '}' {
				f.pos++
				return out, nil
			}
			return nil, fmt.Errorf("expected ',' or '}' in flow mapping %q", f.s)
		}
	case '"', '\'':
		start := f.pos
		// Scan quoted token honoring escapes/doubling.
		i := f.pos + 1
		for i < len(f.s) {
			if f.s[f.pos] == '"' && f.s[i] == '\\' {
				i += 2
				continue
			}
			if f.s[i] == f.s[f.pos] {
				if f.s[f.pos] == '\'' && i+1 < len(f.s) && f.s[i+1] == '\'' {
					i += 2
					continue
				}
				i++
				break
			}
			i++
		}
		tok := f.s[start:i]
		f.pos = i
		return parseYAMLQuoted(tok)
	default:
		start := f.pos
		for f.pos < len(f.s) {
			c := f.s[f.pos]
			if c == ',' || c == ']' || c == '}' {
				break
			}
			if c == ':' && f.pos+1 < len(f.s) && (f.s[f.pos+1] == ' ' || f.s[f.pos+1] == ',' || f.s[f.pos+1] == ']' || f.s[f.pos+1] == '}') {
				break
			}
			f.pos++
		}
		return parseYAMLScalar(strings.TrimSpace(f.s[start:f.pos]))
	}
}
