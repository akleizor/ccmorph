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

// Stable returns text with the per-request assignments removed when text is a
// billing header block, and text itself otherwise. Assignments are split on
// semicolons and ASCII whitespace, and the key is the part before the first
// "="; a token with no "=" is not an assignment. A removed assignment takes
// the whitespace immediately before it and one following semicolon, so the
// fields around it keep their order and spacing. Values, lookalike keys
// (vendor-cc_prev_msg, cc_prev_msg_extra) and unknown keys stay byte for byte.
func Stable(text string) string {
	if !strings.HasPrefix(text, Marker) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	b.WriteString(Marker)
	i := len(Marker)
	for i < len(text) {
		ws := i
		for i < len(text) && isSpace(text[i]) {
			i++
		}
		if i == len(text) {
			b.WriteString(text[ws:])
			break
		}
		if text[i] == ';' {
			b.WriteString(text[ws : i+1])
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
			continue // ws before it and the token itself go too
		}
		b.WriteString(text[ws:i])
	}
	return b.String()
}

// isSpace is ASCII whitespace, the separators a header assignment is read with.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}
