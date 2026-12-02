package agentproxy

import (
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Target is the endpoint and credential a picked profile serves on.
type Target struct {
	Base *url.URL // scheme and host the request goes to; the path is the request's own
	// Key is an API key, sent as x-api-key and as a bearer token (a gateway
	// may read either). OAuth is a Claude subscription token instead.
	Key, OAuth string
	// Tiers is the profile's {alias: model}, for a pick that names an alias.
	Tiers map[string]string
	// Provider and Hop say, in fixed words set by the resolver that built this
	// target and from the profile's own validated fields, whose endpoint this
	// is ("anthropic" for first party, the profile's configured provider id
	// for a provider bridge, the resolved gateway authority for any other
	// route) and how a request reaches it: the endpoint itself ("direct"), the
	// profile's bridge ("bridge") or the profile's adapter ("adapter"). They
	// are never inferred from a model id, a header, a pick word or the hop's
	// dial address.
	Provider, Hop string
}

// FirstParty is whether the target is Anthropic's own API, which takes the
// session's request as it is: only another endpoint needs it made portable.
func (t Target) FirstParty() bool { return t.Base.Hostname() == anthropicHost }

const anthropicHost = "api.anthropic.com"

var authHeaders = []string{"Authorization", "X-Api-Key", "Cookie", "Proxy-Authorization"}

const oauthBeta = "oauth-2025-04-20"

// setAuth puts the target's credential on h in place of the session's own.
func (t Target) setAuth(h http.Header) {
	for _, k := range authHeaders {
		h.Del(k)
	}
	var betas []string
	for _, v := range h.Values("Anthropic-Beta") {
		for _, b := range strings.Split(v, ",") {
			if b = strings.TrimSpace(b); b != "" && !strings.HasPrefix(b, "oauth-") {
				betas = append(betas, b)
			}
		}
	}
	if t.OAuth != "" {
		betas = append(betas, oauthBeta)
		h.Set("Authorization", "Bearer "+t.OAuth)
	} else {
		h.Set("X-Api-Key", t.Key)
		if !t.FirstParty() { // first party reads a bearer as OAuth; a gateway may read either
			h.Set("Authorization", "Bearer "+t.Key)
		}
	}
	h.Del("Anthropic-Beta")
	if len(betas) > 0 {
		h.Set("Anthropic-Beta", strings.Join(betas, ","))
	}
}

// servedModel is the model the pick serves for a request that asked for asked.
// A pick on an alias (the subscription's opus) is that profile's own model for
// the alias when it pins one, else the request's own model when it is already
// of that family, else the alias as named.
func servedModel(pick string, asked string, tiers map[string]string) string {
	if pick == "" {
		return asked
	}
	if modelid.IsTier(pick) {
		if m := modelid.TrimWindowMarker(tiers[pick]); m != "" {
			return m
		}
		if strings.HasPrefix(modelid.TierWord(asked), "claude-"+pick+"-") {
			return asked
		}
	}
	return modelid.TrimWindowMarker(pick)
}

// The session believes it talks to api.anthropic.com, so it sends request
// fields only first party accepts; another endpoint gets their portable form
// (makePortable holds the reasons, case by case).
var turnFields = regexp.MustCompile(`\s*\b(?:cch|cc_prev_req|cc_prompt_id|cc_turn_origin|cc_prompt_index|cc_turn_index)=[^;\s]*;?`)

const billingHeader = "x-anthropic-billing-header:"

// rewriteBody points the body at the served model and, for an endpoint that
// is not first party, drops what only first party accepts. With repairTail it
// also answers a backend that refuses requests ending with a model turn
// (appendAfterPrefill). It returns the body unchanged when nothing changed or
// it is not a JSON object, and the bounded shape (shapeOf) of what leaves.
func rewriteBody(body []byte, pick string, t Target, repairTail bool) ([]byte, wireShape) {
	v, err := ordjson.Parse(body)
	p, ok := v.(*ordjson.Obj)
	if err != nil || !ok {
		return body, wireShape{tail: "unknown", content: "unknown"}
	}
	changed := false
	asked, _ := str(p, "model")
	if m := servedModel(pick, asked, t.Tiers); m != "" && m != asked {
		p.Set("model", m)
		changed = true
	}
	if !t.FirstParty() {
		changed = makePortable(p, true) || changed
	}
	if repairTail && appendAfterPrefill(p) {
		changed = true
	}
	return reencode(body, p, changed), shapeOf(p)
}

// wireShape is the bounded words a routed request's body leaves as — how many
// messages and what the last turn is, never what any of them say. Every field
// is a count or a word from a fixed allowlist; a body that is not a request
// the proxy can read is "unknown".
type wireShape struct {
	messages int
	tail     string // user, assistant or unknown
	content  string // string, blocks or unknown
	blocks   int    // content blocks of the last message
	toolRes  bool   // a tool_result block among them
}

// shapeOf reads the shape of a rewritten request body.
func shapeOf(p *ordjson.Obj) wireShape {
	s := wireShape{tail: "unknown", content: "unknown"}
	v, _ := p.Get("messages")
	msgs, ok := v.([]any)
	if !ok {
		return s
	}
	s.messages = len(msgs)
	if len(msgs) == 0 {
		return s
	}
	last, ok := msgs[len(msgs)-1].(*ordjson.Obj)
	if !ok {
		return s
	}
	switch role, _ := str(last, "role"); role {
	case "user", "assistant":
		s.tail = role
	}
	switch c := field(last, "content").(type) {
	case string:
		s.content = "string"
	case []any:
		s.content = "blocks"
		s.blocks = len(c)
		for _, b := range c {
			if m, ok := b.(*ordjson.Obj); ok && field(m, "type") == "tool_result" {
				s.toolRes = true
			}
		}
	}
	return s
}

// continueTurn is the user turn that follows a repaired prefill.
const continueTurn = "Continue from the preceding assistant message."

// wantsTailRepair is the whole gate for appendAfterPrefill: only a POST whose
// origin-relative path is exactly the messages endpoint of an endpoint that is
// not first party is a turn that backend may refuse. First party takes the
// session's request as it is; count_tokens answers from a body it never sends
// as a turn; anything else keeps its shape.
func wantsTailRepair(method string, t Target, path string) bool {
	return method == http.MethodPost && !t.FirstParty() && path == "/v1/messages"
}

// appendAfterPrefill answers a routed backend that refuses "requests ending
// with a model turn" (#1190). Claude Code sometimes opens a subagent's turn by
// writing the model's next reply's first words for it (an assistant prefill);
// the request then ends on an assistant turn and such a backend will not
// answer its own last turn. When the request's last message is the model's own
// plain text — a string, or text blocks only — a user turn asking for the
// continuation is appended, so the turn ends on the user as the backend
// demands and the prefill stays where it was, second to last. No other tail
// is touched: one holding a tool_use or a thinking block carries an
// outstanding call or signed reasoning, and appending after it would falsify
// the conversation the model has to answer. It reports whether it changed p.
func appendAfterPrefill(p *ordjson.Obj) bool {
	v, _ := p.Get("messages")
	msgs, ok := v.([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	last, ok := msgs[len(msgs)-1].(*ordjson.Obj)
	if !ok {
		return false
	}
	if role, _ := str(last, "role"); role != "assistant" {
		return false
	}
	switch c := field(last, "content").(type) {
	case string:
	case []any:
		if len(c) == 0 {
			return false
		}
		for _, b := range c {
			m, ok := b.(*ordjson.Obj)
			if !ok {
				return false
			}
			if t, _ := str(m, "type"); t != "text" {
				return false
			}
			if _, ok := str(m, "text"); !ok {
				return false
			}
		}
	default: // null, missing, or not content a turn ends on
		return false
	}
	u := ordjson.New()
	u.Set("role", "user")
	u.Set("content", continueTurn)
	p.Set("messages", append(msgs, u))
	return true
}

// reencode is p as bytes when it changed, else the original body.
func reencode(body []byte, p *ordjson.Obj, changed bool) []byte {
	if !changed {
		return body
	}
	return ordjson.Marshal(p, false)
}

// makePortable drops from p what only first party accepts and reports whether
// it changed anything: the display mode streamed thinking asks for, the cache
// breakpoints' scope, and the per-turn fields of the billing header (they
// rewrite the whole prompt each turn, so no endpoint's cache survives them).
// serverTools also drops Anthropic's server tools (web search, the advisor):
// typed, with no input_schema, which another endpoint refuses the whole request
// for, and no gateway session ever sends them.
func makePortable(p *ordjson.Obj, serverTools bool) bool {
	changed := false
	if th := child(p, "thinking"); th != nil && field(th, "display") == "updates" {
		th.Set("display", "omitted")
		changed = true
	}
	if l := list(p, "tools"); serverTools && l != nil {
		kept := l[:0:0]
		for _, t := range l {
			if m, ok := t.(*ordjson.Obj); ok && field(m, "input_schema") == nil && field(m, "type") != nil && field(m, "type") != "custom" {
				continue
			}
			kept = append(kept, t)
		}
		if len(kept) != len(l) {
			p.Set("tools", kept)
			changed = true
		}
	}
	for _, f := range []string{"system", "messages", "tools"} {
		if v, ok := p.Get(f); ok {
			changed = dropCacheScope(v) || changed
		}
	}
	for _, b := range list(p, "system") {
		if m, ok := b.(*ordjson.Obj); ok {
			if s, ok := str(m, "text"); ok && strings.HasPrefix(s, billingHeader) {
				if stable := turnFields.ReplaceAllString(s, ""); stable != s {
					m.Set("text", stable)
					changed = true
				}
			}
		}
	}
	return changed
}

func dropCacheScope(node any) bool {
	changed := false
	switch n := node.(type) {
	case []any:
		for _, item := range n {
			changed = dropCacheScope(item) || changed
		}
	case *ordjson.Obj:
		if cc := child(n, "cache_control"); cc != nil && del(cc, "scope") {
			changed = true
		}
		if c, ok := field(n, "content").([]any); ok {
			changed = dropCacheScope(c) || changed
		}
	}
	return changed
}
