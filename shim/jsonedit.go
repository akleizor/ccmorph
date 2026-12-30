package shim

// Byte-level JSON editing. The shim never decodes a body into a map and
// re-serialises it: that would sort keys and renormalise numbers. Bodies are
// validated once, located by span, and either forwarded untouched or rewritten
// in one streaming pass (canon) that keeps key order.

import (
	"bytes"
	"encoding/json/jsontext"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
)

// maxDepth mirrors the nesting Python's json module survives (its recursion
// limit): a payload deeper than this is passed through unchanged.
const maxDepth = 1000

// Span is a half-open byte range of one JSON value inside a body.
type Span struct{ Start, End int }

// Member is one member of a JSON object: its unescaped key and its value span.
type Member struct {
	Key   string
	Value Span
}

// Edit replaces the value at [Start,End) in one canonical pass. Exactly one of
// Raw (verbatim JSON), Text (a string value, escaped by the pass) or Remove (an
// array element, with its separator) applies.
type Edit struct {
	Start, End int
	Raw        []byte
	Text       []byte
	IsText     bool
	Remove     bool
}

func skipWS(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanString returns the index just past the string that opens at b[i],
// or len(b) if it is unterminated. It skips escapes without validating them.
func scanString(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(b)
}

// scanValue returns the index just past the value that starts at b[i].
func scanValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return scanString(b, i)
	case '{', '[':
		depth := 0
		for ; i < len(b); i++ {
			switch b[i] {
			case '"':
				i = scanString(b, i) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return len(b)
	}
	for i < len(b) {
		switch b[i] {
		case ',', ']', '}', ' ', '\t', '\n', '\r':
			return i
		}
		i++
	}
	return i
}

// Object lists the members of the object that opens at b[i].
// b must be valid JSON.
func Object(b []byte, i int) []Member {
	var ms []Member
	i = skipWS(b, i+1)
	for i < len(b) && b[i] != '}' {
		ke := scanString(b, i)
		key := Unquote(b[i:ke])
		i = skipWS(b, ke)
		i = skipWS(b, i+1) // the colon
		ve := scanValue(b, i)
		ms = append(ms, Member{key, Span{i, ve}})
		i = skipWS(b, ve)
		if i < len(b) && b[i] == ',' {
			i = skipWS(b, i+1)
		}
	}
	return ms
}

// Array lists the elements of the array that opens at b[i].
// b must be valid JSON.
func Array(b []byte, i int) []Span {
	var es []Span
	i = skipWS(b, i+1)
	for i < len(b) && b[i] != ']' {
		ve := scanValue(b, i)
		es = append(es, Span{i, ve})
		i = skipWS(b, ve)
		if i < len(b) && b[i] == ',' {
			i = skipWS(b, i+1)
		}
	}
	return es
}

// TopObject locates the top-level members of a valid JSON body, if it is an object.
func TopObject(b []byte) ([]Member, bool) {
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	return Object(b, i), true
}

// ObjectAt lists an object span's members, or nil for another value type.
func ObjectAt(b []byte, s Span) []Member {
	if b[s.Start] != '{' {
		return nil
	}
	return Object(b, s.Start)
}

// ArrayAt lists an array span's elements, or nil for another value type.
func ArrayAt(b []byte, s Span) []Span {
	if b[s.Start] != '[' {
		return nil
	}
	return Array(b, s.Start)
}

// Unquote decodes the JSON string literal in raw (quotes included). A lone
// surrogate escape is kept as its 3-byte WTF-8 form, so no input is lost and
// the caller can tell it from text (see canon). The escape walker itself is
// ordjson.Unescape — the one rule both rewriters share (#524), so what this
// decodes and what canon quotes back cannot drift — and a literal cut off
// inside an escape now decodes to what precedes it, ordjson's edge, instead
// of panicking. Anything that does not start with a quote decodes to "".
func Unquote(raw []byte) string {
	if len(raw) < 2 || raw[0] != '"' {
		return ""
	}
	return ordjson.Unescape(raw[1 : len(raw)-1])
}

// Quote is the JSON string literal for s, escaped minimally (UTF-8 kept).
func Quote(s string) []byte {
	q, _ := jsontext.AppendQuote(nil, s)
	return q
}

// Apply returns b with the Raw edits (ascending, non-overlapping) spliced in.
func Apply(b []byte, edits []Edit) []byte {
	out := make([]byte, 0, len(b))
	at := 0
	for _, e := range edits {
		out = append(out, b[at:e.Start]...)
		out = append(out, e.Raw...)
		at = e.End
	}
	return append(out, b[at:]...)
}

// validJSON reports whether b is a JSON value Python's json.loads would
// accept: strict UTF-8 on the wire, duplicate names allowed, and lone surrogate
// escapes allowed.
func validJSON(b []byte) bool {
	return utf8.Valid(b) &&
		jsontext.Value(b).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
}

// doc is a validated JSON object body with its top-level members located.
type doc struct {
	b  []byte
	ms []Member
}

// parseDoc is nil unless b is a valid JSON object. A var so a test can wrap it
// and count how many times the same bytes are scanned (issue #477).
var parseDoc = func(b []byte) *doc {
	if len(b) == 0 || !validJSON(b) {
		return nil
	}
	i := skipWS(b, 0)
	if b[i] != '{' {
		return nil
	}
	ms := Object(b, i)
	return &doc{b, ms}
}

// reparse is the doc of out, a rewrite of a body the caller already parsed:
// the held doc whose bytes out repeats byte for byte (an encoder that refused,
// a hook that answered with what it got, edits that changed nothing), else out
// parsed. So a version relay already holds is never scanned twice (issue #477).
func reparse(out []byte, held ...*doc) *doc {
	for _, h := range held {
		if h != nil && bytes.Equal(out, h.b) {
			return h
		}
	}
	return parseDoc(out)
}

// last is the value span of the last member named key (JSON's duplicate rule).
func (d *doc) last(key string) (Span, bool) { return FindMember(d.ms, key) }

// FindMember locates the last member named key, following JSON's duplicate rule.
func FindMember(ms []Member, key string) (Span, bool) {
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Key == key {
			return ms[i].Value, true
		}
	}
	return Span{}, false
}

func lastIndex(ms []Member, key string) int {
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Key == key {
			return i
		}
	}
	return -1
}

// StringOf is the unescaped string at span s of b, if it is one.
func StringOf(b []byte, s Span) (string, bool) {
	if b[s.Start] != '"' {
		return "", false
	}
	return Unquote(b[s.Start:s.End]), true
}

func (d *doc) str(key string) (string, bool) {
	s, ok := d.last(key)
	if !ok {
		return "", false
	}
	return StringOf(d.b, s)
}

// canon re-emits JSON the way Python's json.dumps does, with the edits applied:
// no whitespace (or ", " and ": " when spaced), strings escaped minimally, or
// as \uXXXX when ascii, member order untouched, numbers kept as written.
type canon struct {
	ascii, spaced bool
	lone          bool // a lone surrogate met while writing raw UTF-8
}

type frame struct {
	object    bool
	n         int
	expectKey bool
}

type canonEnc struct {
	c          *canon
	src        []byte
	edits      []Edit
	out        []byte
	stack      []frame
	sep, colon string
	e          int
}

func (p *canonEnc) done() { // a value ended
	if n := len(p.stack); n > 0 && p.stack[n-1].object {
		p.stack[n-1].expectKey = true
	}
}

func (p *canonEnc) item() { // an array element or object key begins
	if n := len(p.stack); n > 0 {
		if p.stack[n-1].n > 0 {
			p.out = append(p.out, p.sep...)
		}
		p.stack[n-1].n++
	}
}

func (p *canonEnc) maybeEdit(i, top int) (next int, skip, ok bool) {
	if p.e >= len(p.edits) || p.edits[p.e].Start != i {
		if top >= 0 && !p.stack[top].object {
			p.item()
		}
		return i, false, true
	}
	ed := p.edits[p.e]
	p.e++
	if ed.Remove {
		return ed.End, true, true
	}
	if top >= 0 && !p.stack[top].object {
		p.item()
	}
	if ed.IsText {
		if !p.c.str(&p.out, ed.Text) {
			return 0, false, false
		}
	} else {
		p.out = append(p.out, ed.Raw...)
	}
	p.done()
	return ed.End, true, true
}

func (p *canonEnc) writeToken(i int, ch byte, isKey bool, top int) (next int, ok bool) {
	switch ch {
	case '{', '[':
		if len(p.stack) >= maxDepth {
			return 0, false
		}
		p.out = append(p.out, ch)
		p.stack = append(p.stack, frame{object: ch == '{', expectKey: true})
		return i + 1, true
	case '"':
		end := scanString(p.src, i)
		if isKey {
			p.item()
		}
		if !p.c.str(&p.out, unquoteBytes(p.src[i:end])) {
			return 0, false
		}
		if isKey {
			p.out = append(p.out, p.colon...)
			p.stack[top].expectKey = false
		} else {
			p.done()
		}
		return end, true
	default:
		end := scanValue(p.src, i)
		p.out = append(p.out, p.src[i:end]...)
		p.done()
		return end, true
	}
}

// encode returns the canonical form of src, or ok=false when src nests deeper
// than maxDepth or (when !ascii) holds a lone surrogate, which only the ascii
// form can carry.
func (c *canon) encode(src []byte, edits []Edit) (out []byte, ok bool) {
	p := canonEnc{
		c:     c,
		src:   src,
		edits: edits,
		out:   make([]byte, 0, len(src)+len(src)/16+64),
		sep:   ",",
		colon: ":",
	}
	if c.spaced {
		p.sep, p.colon = ", ", ": "
	}
	for i := 0; i < len(src); {
		ch := src[i]
		switch ch {
		case ' ', '\t', '\n', '\r', ',', ':':
			i++
			continue
		case '}', ']':
			p.out = append(p.out, ch)
			p.stack = p.stack[:len(p.stack)-1]
			i++
			p.done()
			continue
		}
		top := len(p.stack) - 1
		isKey := top >= 0 && p.stack[top].object && p.stack[top].expectKey
		if !isKey {
			next, skip, ok := p.maybeEdit(i, top)
			if !ok {
				return nil, false
			}
			if skip {
				i = next
				continue
			}
		}
		next, ok := p.writeToken(i, ch, isKey, top)
		if !ok {
			return nil, false
		}
		i = next
	}
	return p.out, true
}

// unquoteBytes is Unquote without the string copy when nothing is escaped.
func unquoteBytes(raw []byte) []byte {
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}
	return []byte(Unquote(raw))
}

var simpleEscape = [128]byte{
	'"':  '"',
	'\\': '\\',
	'\n': 'n',
	'\r': 'r',
	'\t': 't',
	'\b': 'b',
	'\f': 'f',
}

func (c *canon) appendNonASCII(o, tail []byte) ([]byte, int, bool) {
	r, size := utf8.DecodeRune(tail)
	if r == utf8.RuneError && size <= 1 {
		// WTF-8 surrogate (ED A0..BF xx) or stray byte.
		if tail[0] == 0xED && len(tail) > 2 && tail[1] >= 0xA0 {
			r = rune(tail[0]&0x0F)<<12 | rune(tail[1]&0x3F)<<6 | rune(tail[2]&0x3F)
			size = 3
			if !c.ascii {
				c.lone = true
				return nil, 0, false
			}
		} else {
			size = 1
		}
	}
	switch {
	case !c.ascii:
		o = append(o, tail[:size]...)
	case r >= 0x10000:
		r -= 0x10000
		o = appendU(appendU(o, 0xD800+(r>>10)), 0xDC00+(r&0x3FF))
	default:
		o = appendU(o, r)
	}
	return o, size, true
}

// str writes the string whose unescaped (UTF-8 or WTF-8) text is s as a quoted
// literal; false when raw UTF-8 mode meets a lone surrogate.
func (c *canon) str(out *[]byte, s []byte) bool {
	o := append(*out, '"')
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if esc := simpleEscape[b]; esc != 0 {
				o = append(o, '\\', esc)
			} else if b < 0x20 || (b == 0x7f && c.ascii) {
				o = append(o, '\\', 'u', '0', '0', hexd[b>>4], hexd[b&15])
			} else {
				o = append(o, b)
			}
			i++
			continue
		}
		var size int
		var ok bool
		o, size, ok = c.appendNonASCII(o, s[i:])
		if !ok {
			return false
		}
		i += size
	}
	*out = append(o, '"')
	return true
}

const hexd = "0123456789abcdef"

func appendU(o []byte, r rune) []byte {
	return append(o, '\\', 'u', hexd[r>>12&15], hexd[r>>8&15], hexd[r>>4&15], hexd[r&15])
}

// encodeBody is canon for a whole request body: raw UTF-8 first, falling back
// to the ascii form for a lone surrogate (which cannot be written as UTF-8).
func encodeBody(src []byte, edits []Edit) ([]byte, bool) {
	var c canon
	out, ok := c.encode(src, edits)
	if !ok && c.lone {
		c = canon{ascii: true}
		out, ok = c.encode(src, edits)
	}
	return out, ok
}
