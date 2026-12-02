package shim

import (
	"net/url"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/billingheader"
)

// anthropicHost is the first-party endpoint, which takes the session's body as
// it is; only a gateway needs the billing text stabilised.
const anthropicHost = "api.anthropic.com"

// directGateway is whether the relay target is another endpoint and not the
// adapter's translator. An invalid or hostless target is left alone, and so is
// api.anthropic.com however it is spelled (case, one trailing dot, a port).
// Loopback does not identify the translator: an actual loopback gateway is a
// gateway.
func directGateway(target string) bool {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" {
		return false
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") != anthropicHost
}

// stabilizeBilling drops the per-request assignments from every string text of
// the top-level system array, deleting only the assignment bytes from the
// literal so every retained byte keeps the client's spelling. It returns the
// new body and whether anything changed.
func stabilizeBilling(d *doc) ([]byte, bool) {
	if d == nil {
		return nil, false
	}
	sp, ok := d.last("system")
	if !ok || d.b[sp.Start] != '[' {
		return nil, false
	}
	blocks, _ := Array(d.b, sp.Start)
	var edits []Edit
	for _, blk := range blocks {
		if d.b[blk.Start] != '{' {
			continue
		}
		ms, _ := Object(d.b, blk.Start)
		tsp, ok := lastMember(ms, "text")
		if !ok || d.b[tsp.Start] != '"' {
			continue
		}
		if raw, changed := stableLiteral(d.b[tsp.Start:tsp.End]); changed {
			edits = append(edits, Edit{Start: tsp.Start, End: tsp.End, Raw: raw})
		}
	}
	if len(edits) == 0 {
		return nil, false
	}
	return Apply(d.b, edits), true
}

// stableLiteral removes the per-request assignments from the JSON string
// literal raw, leaving every other byte as the client spelled it — including
// \uXXXX escapes and the escapes of retained assignments. So two turns whose
// bodies differ only by a per-request assignment forward byte-identical
// literals, while an already-stable literal is not touched at all. When a
// removal boundary cannot be mapped to a raw byte (a malformed escape valid
// JSON cannot carry), it falls back to the canonical re-encoding of the stable
// text rather than dropping bytes.
func stableLiteral(raw []byte) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return raw, false
	}
	inner := raw[1 : len(raw)-1]
	text, starts, ok := unescapeWithStarts(inner)
	if !ok {
		return raw, false
	}
	rem := billingheader.Removals(text)
	if len(rem) == 0 {
		return raw, false
	}
	out := make([]byte, 0, len(raw))
	out = append(out, '"')
	at := 0 // offset in inner
	for _, r := range rem {
		rs, ok := starts[r.Start]
		if !ok || rs < at {
			return ordjson.Marshal(billingheader.Stable(text), false), true
		}
		re := len(inner)
		if r.End < len(text) {
			var found bool
			if re, found = starts[r.End]; !found || re < rs {
				return ordjson.Marshal(billingheader.Stable(text), false), true
			}
		}
		out = append(out, inner[at:rs]...)
		at = re
	}
	out = append(out, inner[at:]...)
	out = append(out, '"')
	return out, true
}

// unescapeWithStarts decodes a JSON string body exactly as ordjson.Unescape
// does and returns, for each decoded byte index, the offset in s where its
// raw bytes start. So a caller can delete decoded ranges without re-encoding
// the bytes around them.
func unescapeWithStarts(s []byte) (string, map[int]int, bool) {
	starts := make(map[int]int, len(s))
	var b []byte
	raw := 0
	for raw < len(s) {
		starts[len(b)] = raw
		if s[raw] != '\\' {
			b = append(b, s[raw])
			raw++
			continue
		}
		if raw+1 >= len(s) {
			return "", nil, false
		}
		switch e := s[raw+1]; e {
		case '"', '\\', '/':
			b = append(b, e)
			raw += 2
		case 'b':
			b = append(b, '\b')
			raw += 2
		case 'f':
			b = append(b, '\f')
			raw += 2
		case 'n':
			b = append(b, '\n')
			raw += 2
		case 'r':
			b = append(b, '\r')
			raw += 2
		case 't':
			b = append(b, '\t')
			raw += 2
		case 'u':
			if raw+6 > len(s) {
				return "", nil, false
			}
			r := hex4(s[raw+2 : raw+6])
			if r >= 0xD800 && r <= 0xDBFF && raw+12 <= len(s) && s[raw+6] == '\\' && s[raw+7] == 'u' {
				if r2 := hex4(s[raw+8 : raw+12]); r2 >= 0xDC00 && r2 <= 0xDFFF {
					b = utf8.AppendRune(b, utf16.DecodeRune(r, r2))
					raw += 12
					continue
				}
			}
			if r >= 0xD800 && r <= 0xDFFF {
				b = append(b, byte(0xE0|(r>>12)), byte(0x80|((r>>6)&0x3F)), byte(0x80|(r&0x3F)))
			} else {
				b = utf8.AppendRune(b, r)
			}
			raw += 6
		default:
			b = append(b, e)
			raw += 2
		}
	}
	return string(b), starts, true
}

// hex4 is ordjson's four-hex-digit reader: 0 for a malformed or short run.
func hex4(b []byte) rune {
	if len(b) < 4 {
		return 0
	}
	var r rune
	for _, c := range b[:4] {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0
		}
	}
	return r
}
