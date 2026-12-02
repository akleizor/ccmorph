// Package billingheader owns the one rule for the per-request fields in Claude
// Code's x-anthropic-billing-header system block. Claude Code sends request
// ids and turn counters there, so a gateway that caches on the forwarded
// prefix rewrites the whole prompt each turn although nothing else changed.
// The shim, the agent proxy and the Remote Control edge name this leaf instead
// of spelling the field list again, and the fields kept are the client's own
// identity (cc_version, cc_entrypoint) rather than something to normalise.
package billingheader

import "strings"

// Marker is the exact text a billing header block starts with.
const Marker = "x-anthropic-billing-header:"

// perRequest are the assignments that vary from request to request. cc_version
// and cc_entrypoint stay: they are the client's identity, and a genuine client
// change must still move the cache.
var perRequest = map[string]bool{
	"cch":                    true,
	"cc_prev_req":            true,
	"cc_prompt_id":           true,
	"cc_turn_origin":         true,
	"cc_prompt_index":        true,
	"cc_turn_index":          true,
	"cc_prev_msg":            true,
	"cc_prev_prompt_index":   true,
	"cc_prev_turn_index":     true,
	"cc_dispatch_entrypoint": true,
}

// Span is a half-open range of decoded text bytes.
type Span struct{ Start, End int }

// Removals returns the decoded-text ranges Stable deletes, in increasing order
// and non-overlapping, or nil when text is not a billing block or carries no
// per-request assignment. A caller that edits a string literal in place (the
// shim) uses these ranges so every retained byte keeps the spelling the
// client sent.
func Removals(text string) []Span {
	if !strings.HasPrefix(text, Marker) {
		return nil
	}
	var out []Span
	i := len(Marker)
	for i < len(text) {
		ws := i
		for i < len(text) && isSpace(text[i]) {
			i++
		}
		if i == len(text) {
			break
		}
		if text[i] == ';' {
			i++
			continue
		}
		start := i
		for i < len(text) && text[i] != ';' && !isSpace(text[i]) {
			i++
		}
		token := text[start:i]
		if eq := strings.IndexByte(token, '='); eq >= 0 && perRequest[token[:eq]] {
			if i < len(text) && text[i] == ';' {
				i++ // the assignment's own separator
			}
			out = append(out, Span{ws, i}) // ws before it and the token go too
		}
	}
	return out
}

// Stable returns text with the per-request assignments removed when text is a
// billing header block, and text itself otherwise. Assignments are split on
// semicolons and ASCII whitespace, and the key is the part before the first
// "="; a token with no "=" is not an assignment. A removed assignment takes
// the whitespace immediately before it and one following semicolon, so the
// fields around it keep their order and spacing. Values, lookalike keys
// (vendor-cc_prev_msg, cc_prev_msg_extra) and unknown keys stay byte for byte.
func Stable(text string) string {
	rs := Removals(text)
	if len(rs) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	at := 0
	for _, r := range rs {
		b.WriteString(text[at:r.Start])
		at = r.End
	}
	b.WriteString(text[at:])
	return b.String()
}

// isSpace is ASCII whitespace, the separators a header assignment is read with.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}
