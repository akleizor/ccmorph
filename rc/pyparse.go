package rc

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// pySplitLines mirrors Python's str.splitlines(): it splits on LF, CRLF, CR,
// VT (\v), FF (\f), FS (\x1c), GS (\x1d), RS (\x1e), NEL (\u0085), Line
// Separator (\u2028), and Paragraph Separator (\u2029), omitting a trailing
// empty element after a final line break.
func pySplitLines(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isPyLineBreak(r) {
			i += size
			continue
		}
		lines = append(lines, s[start:i])
		i += size
		if r == '\r' && i < len(s) && s[i] == '\n' {
			i++
		}
		start = i
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func isPyLineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, '\u2028', '\u2029':
		return true
	}
	return false
}

// isPySpace matches Python's str.isspace() (Unicode whitespace plus ASCII C0
// bidirectional/separator controls \x1c-\x1f and NEL \x85).
func isPySpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f, 0x85:
		return true
	}
	return unicode.IsSpace(r)
}

func pyStrip(s string) string {
	return strings.TrimFunc(s, isPySpace)
}

// pyIntMaxStrDigits matches Python 3.11+ sys.get_int_max_str_digits().
const pyIntMaxStrDigits = 4300

// pyParseJSONObject parses a JSON object with Python json.loads semantics:
// it accepts arbitrary-magnitude numbers (like 1e400, which Python decodes as
// float('inf') rather than rejecting the whole document) as well as NaN,
// Infinity, and -Infinity, while rejecting invalid UTF-8, BOM, trailing
// commas, trailing data, and overlong integer literals (> 4300 digits).
func pyParseJSONObject(raw string) (map[string]any, bool) {
	if !utf8.ValidString(raw) {
		return nil, false
	}
	p := pyJSONParser{src: raw}
	p.skipWS()
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, false
	}
	obj, ok := p.parseObject()
	if !ok {
		return nil, false
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return nil, false
	}
	return obj, true
}

type pyJSONParser struct {
	src   string
	pos   int
	depth int
}

const maxJSONDepth = 512

func (p *pyJSONParser) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *pyJSONParser) parseValue() (any, bool) {
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, false
	}
	switch p.src[p.pos] {
	case '{':
		return p.parseObject()
	case '[':
		return p.parseArray()
	case '"':
		return p.parseString()
	case 't':
		if strings.HasPrefix(p.src[p.pos:], "true") {
			p.pos += 4
			return true, true
		}
		return nil, false
	case 'f':
		if strings.HasPrefix(p.src[p.pos:], "false") {
			p.pos += 5
			return false, true
		}
		return nil, false
	case 'n':
		if strings.HasPrefix(p.src[p.pos:], "null") {
			p.pos += 4
			return nil, true
		}
		return nil, false
	case 'N':
		if strings.HasPrefix(p.src[p.pos:], "NaN") {
			p.pos += 3
			return math.NaN(), true
		}
		return nil, false
	case 'I':
		if strings.HasPrefix(p.src[p.pos:], "Infinity") {
			p.pos += 8
			return math.Inf(1), true
		}
		return nil, false
	case '-':
		if strings.HasPrefix(p.src[p.pos:], "-Infinity") {
			p.pos += 9
			return math.Inf(-1), true
		}
		return p.parseNumber()
	default:
		if p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			return p.parseNumber()
		}
		return nil, false
	}
}

func (p *pyJSONParser) parseObject() (map[string]any, bool) {
	if p.depth >= maxJSONDepth {
		return nil, false
	}
	p.depth++
	defer func() { p.depth-- }()

	p.pos++ // '{'
	p.skipWS()
	out := make(map[string]any)
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		return out, true
	}
	for {
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return nil, false
		}
		key, ok := p.parseString()
		if !ok {
			return nil, false
		}
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, false
		}
		p.pos++
		val, ok := p.parseValue()
		if !ok {
			return nil, false
		}
		out[key] = val
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, false
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return out, true
		}
		if p.src[p.pos] != ',' {
			return nil, false
		}
		p.pos++
	}
}

func (p *pyJSONParser) parseArray() ([]any, bool) {
	if p.depth >= maxJSONDepth {
		return nil, false
	}
	p.depth++
	defer func() { p.depth-- }()

	p.pos++ // '['
	p.skipWS()
	out := []any{}
	if p.pos < len(p.src) && p.src[p.pos] == ']' {
		p.pos++
		return out, true
	}
	for {
		val, ok := p.parseValue()
		if !ok {
			return nil, false
		}
		out = append(out, val)
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, false
		}
		if p.src[p.pos] == ']' {
			p.pos++
			return out, true
		}
		if p.src[p.pos] != ',' {
			return nil, false
		}
		p.pos++
	}
}

func (p *pyJSONParser) parseString() (string, bool) {
	p.pos++ // '"'
	start := p.pos
	var b strings.Builder
	hasEscape := false
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == '"' {
			if !hasEscape {
				s := p.src[start:p.pos]
				p.pos++
				return s, true
			}
			b.WriteString(p.src[start:p.pos])
			p.pos++
			return b.String(), true
		}
		if ch < 0x20 {
			return "", false
		}
		if ch != '\\' {
			p.pos++
			continue
		}
		if !hasEscape {
			hasEscape = true
		}
		b.WriteString(p.src[start:p.pos])
		p.pos++
		if p.pos >= len(p.src) {
			return "", false
		}
		esc := p.src[p.pos]
		p.pos++
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			r1, ok := p.parseHex4()
			if !ok {
				return "", false
			}
			if utf16.IsSurrogate(r1) {
				if r1 >= 0xD800 && r1 <= 0xDBFF && strings.HasPrefix(p.src[p.pos:], `\u`) {
					saved := p.pos
					p.pos += 2
					if r2, ok := p.parseHex4(); ok && r2 >= 0xDC00 && r2 <= 0xDFFF {
						b.WriteRune(utf16.DecodeRune(r1, r2))
						start = p.pos
						continue
					}
					p.pos = saved
				}
				return "", false
			}
			b.WriteRune(r1)
		default:
			return "", false
		}
		start = p.pos
	}
	return "", false
}

func (p *pyJSONParser) parseHex4() (rune, bool) {
	if p.pos+4 > len(p.src) {
		return 0, false
	}
	var val rune
	for i := 0; i < 4; i++ {
		c := p.src[p.pos+i]
		val <<= 4
		switch {
		case c >= '0' && c <= '9':
			val |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			val |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			val |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	p.pos += 4
	return val, true
}

type pyJSONNumber string

func (p *pyJSONParser) parseNumber() (any, bool) {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
		if p.pos >= len(p.src) {
			return nil, false
		}
	}
	intStart := p.pos
	if p.src[p.pos] == '0' {
		p.pos++
	} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return nil, false
	}
	intDigits := p.pos - intStart

	isFloat := false
	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		isFloat = true
		p.pos++
		fracStart := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == fracStart {
			return nil, false
		}
	}
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		isFloat = true
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		expStart := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == expStart {
			return nil, false
		}
	}
	if !isFloat && intDigits > pyIntMaxStrDigits {
		return nil, false
	}
	return pyJSONNumber(p.src[start:p.pos]), true
}
