package agentproxy

import (
	"fmt"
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
	// Tiers is the profile's {alias: model}, for a pick that names an alias or
	// leaves the model empty.
	Tiers map[string]string
	// DefaultModel is the profile's configured default model (model= or
	// env.ANTHROPIC_MODEL), used on a non-first-party profile-only pin when no
	// tier entry matches the request's model.
	DefaultModel string
}

// FirstParty is whether the target is Anthropic's own API, which takes the
// session's request as it is: only another endpoint needs it made portable.
func (t Target) FirstParty() bool { return IsFirstPartyHost(t.Base.Hostname()) }

// ErrNoConcreteModel reports that a strict explicit pin named a bare tier word
// with no concrete model configured on the target.
func ErrNoConcreteModel(word, pick, tier string) error {
	return fmt.Errorf("explicit pick %s/%s has no concrete model configured for tier %q; pass a full model ID", word, pick, tier)
}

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

// resolveTierPick resolves a bare tier word against tiers, or passes through
// the request's own claude-<tier>-* model when allowAskedFamily is true.
func resolveTierPick(tier, asked string, tiers map[string]string, allowAskedFamily bool) string {
	if m := modelid.TrimWindowMarker(tiers[tier]); m != "" {
		return m
	}
	if allowAskedFamily && strings.HasPrefix(modelid.TierWord(asked), "claude-"+tier+"-") {
		return modelid.TrimWindowMarker(asked)
	}
	return ""
}

// servedModel is the model the pick serves for a request that asked for asked.
// A pick on an alias (the subscription's opus) is that profile's own model for
// the alias when it pins one, else (for first-party targets or non-strict
// picks) the request's own model when it is already of that family, else the
// alias as named.
func servedModel(pick string, asked string, tiers map[string]string, strict, firstParty bool) string {
	if pick == "" {
		if m := pinnedModel(asked, tiers); m != "" {
			return m
		}
		return asked
	}
	if modelid.IsTier(pick) {
		if m := resolveTierPick(pick, asked, tiers, !strict || firstParty); m != "" {
			return m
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
// is not first party, drops what only first party accepts. It returns the body
// unchanged when nothing changed or it is not a JSON object.
func rewriteBody(body []byte, pick string, t Target) []byte {
	out, _, _ := rewriteBodyForPick(body, Pick{Model: pick}, t, false)
	return out
}

// rewriteBodyForPick is rewriteBody with fork history portability and strict
// bare-tier refusal. When a fork subagent (pick.ForkPrefix > 0) crosses
// profiles or models, inherited parent thinking/redacted_thinking blocks in
// messages[:pick.ForkPrefix] are stripped on every turn while the fork's own
// assistant turns at messages[pick.ForkPrefix:] stay untouched. It also returns
// len(messages) so the caller can settle ForkPrefix after compaction.
func rewriteBodyForPick(body []byte, pick Pick, t Target, sameProfile bool) ([]byte, int, error) {
	v, err := ordjson.Parse(body)
	p, ok := v.(*ordjson.Obj)
	if err != nil || !ok {
		return body, 0, nil
	}
	changed := normalizeWindowMarker(p)
	asked, _ := str(p, "model")
	m := asked
	if pick.Model != "" || !sameProfile {
		m = servedModel(pick.Model, asked, t.Tiers, pick.Strict, t.FirstParty())
		if pick.Model == "" && m == asked && t.DefaultModel != "" && !t.FirstParty() && pinnedModel(asked, t.Tiers) == "" {
			m = modelid.TrimWindowMarker(t.DefaultModel)
		}
	}
	if pick.Strict && pick.Model != "" && modelid.IsTier(m) {
		return nil, 0, fmt.Errorf("agent proxy: %w", ErrNoConcreteModel(pick.Word, pick.Model, m))
	}
	if m != "" && m != asked {
		p.Set("model", m)
		changed = true
	}
	msgs := list(p, "messages")
	prefixStripped := false
	if pick.ForkPrefix > 0 && len(msgs) >= pick.ForkPrefix && (!sameProfile || (m != "" && m != asked)) {
		changed = stripThinkingPrefix(p, pick.ForkPrefix, true) || changed
		prefixStripped = true
	}
	// Strip foreign thinking signatures appropriate to the target: first-party
	// rejects all non-Anthropic signatures (both placeholder and translator
	// carriers), while non-first-party gateway/translator routes strip only the
	// synthetic placeholder so translator carrier signatures survive turn-to-turn.
	// Skip when the prefix pass above already stripped every message.
	if !prefixStripped || pick.ForkPrefix < len(msgs) {
		if t.FirstParty() {
			changed = stripThinking(p, false) || changed
		} else {
			changed = stripPlaceholderThinking(p) || changed
		}
	}
	if !t.FirstParty() {
		changed = makePortable(p, true) || changed
	}
	return reencode(body, p, changed), len(msgs), nil
}

// normalizeWindowMarker drops ccmorph's trailing context-window marker from
// the body's model; true if it did. The marker is ccmorph's own spelling and
// never part of an id any route serves, so no target should receive it.
func normalizeWindowMarker(p *ordjson.Obj) bool {
	m, ok := str(p, "model")
	if !ok {
		return false
	}
	if bare := modelid.TrimWindowMarker(m); bare != m {
		p.Set("model", bare)
		return true
	}
	return false
}

// reencode is p as bytes when it changed, else the original body.
func reencode(body []byte, p *ordjson.Obj, changed bool) []byte {
	if !changed {
		return body
	}
	return ordjson.Marshal(p, false)
}

// makePortable drops from p what only first party accepts and reports whether
// it changed anything: ccmorph's own context-window marker on the model (never
// part of an id a route serves), the display mode streamed thinking asks for,
// the cache breakpoints' scope, and the per-turn fields of the billing header
// (they rewrite the whole prompt each turn, so no endpoint's cache survives
// them).
// serverTools also drops Anthropic's server tools (web search, the advisor):
// typed, with no input_schema, which another endpoint refuses the whole request
// for, and no gateway session ever sends them. With them go the history's
// server_tool_use and server tool result blocks, which that endpoint cannot
// read either, and a tool_choice that named a tool the drop removed. A route
// that may serve those tools keeps both by calling with serverTools false;
// the launcher's agent proxy calls with true.
func makePortable(p *ordjson.Obj, serverTools bool) bool {
	changed := normalizeWindowMarker(p)
	if th := child(p, "thinking"); th != nil && field(th, "display") == "updates" {
		th.Set("display", "summarized")
		changed = true
	}
	if serverTools {
		if l := list(p, "tools"); l != nil {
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
		changed = dropServerToolHistory(p) || changed
		changed = sanitizeToolChoice(p) || changed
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

// filterMessageBlocks removes blocks matching drop from messages (assistant
// turns only when assistantOnly is true), allocating a new content slice only
// when a message actually drops a block. An emptied message keeps a text
// placeholder because neither API accepts an empty turn.
func filterMessageBlocks(p *ordjson.Obj, assistantOnly bool, drop func(*ordjson.Obj) bool) bool {
	return filterMessageBlocksPrefix(p, -1, assistantOnly, drop)
}

func filterMessageBlocksPrefix(p *ordjson.Obj, limit int, assistantOnly bool, drop func(*ordjson.Obj) bool) bool {
	changed := false
	for idx, m := range list(p, "messages") {
		if limit >= 0 && idx >= limit {
			break
		}
		msg, ok := m.(*ordjson.Obj)
		if !ok {
			continue
		}
		if assistantOnly {
			if role, _ := str(msg, "role"); role != "assistant" {
				continue
			}
		}
		content, ok := field(msg, "content").([]any)
		if !ok {
			continue
		}
		var kept []any
		for i, b := range content {
			if blk, ok := b.(*ordjson.Obj); ok && drop(blk) {
				if kept == nil {
					kept = make([]any, 0, len(content)-1)
					kept = append(kept, content[:i]...)
				}
				continue
			}
			if kept != nil {
				kept = append(kept, b)
			}
		}
		if kept == nil {
			continue
		}
		changed = true
		if len(kept) == 0 {
			kept = []any{placeholderBlock()}
		}
		msg.Set("content", kept)
	}
	return changed
}

// dropServerToolHistory removes server tool blocks from message history, for
// an endpoint whose tools no longer declare them; true if it did.
func dropServerToolHistory(p *ordjson.Obj) bool {
	return filterMessageBlocks(p, false, serverToolBlock)
}

// serverToolBlock is whether b is a server tool's use or result block. A
// client tool's tool_use/tool_result pair is never one.
func serverToolBlock(b *ordjson.Obj) bool {
	t, _ := str(b, "type")
	return strings.HasSuffix(t, "_tool_use") || strings.HasSuffix(t, "_tool_result")
}

// sanitizeToolChoice drops a tool_choice that cannot name a tool the body now
// declares: type "tool" whose name is not there, or type "any" with no tools
// left. "none" and the default stay valid with no tools. True if it dropped it.
func sanitizeToolChoice(p *ordjson.Obj) bool {
	tc := child(p, "tool_choice")
	if tc == nil {
		return false
	}
	typ, _ := str(tc, "type")
	if typ != "tool" && typ != "any" {
		return false
	}
	names := map[string]bool{}
	for _, t := range list(p, "tools") {
		if m, ok := t.(*ordjson.Obj); ok {
			if n, ok := str(m, "name"); ok {
				names[n] = true
			}
		}
	}
	if typ == "tool" {
		if name, _ := str(tc, "name"); name != "" && names[name] {
			return false
		}
	}
	if len(names) > 0 && typ == "any" {
		return false
	}
	return del(p, "tool_choice")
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
