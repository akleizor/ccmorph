package agentproxy

import (
	"fmt"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/wire"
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
	// Release, when non-nil, is invoked once the request using this Target
	// finishes streaming its response so an evicted shared adapter or bridge
	// handle is not killed under in-flight requests.
	Release func()
	// RecordsUsage reports that this target already persists its own schema-1
	// usage receipt (a local gateway shim with UsageSidecar), so agentproxy
	// must not write a duplicate receipt for responses served by this target.
	RecordsUsage bool
}

// FirstParty is whether the target is Anthropic's own API, which takes the
// session's request as it is: only another endpoint needs it made portable.
func (t Target) FirstParty() bool { return netroute.IsFirstPartyHost(t.Base.Hostname()) }

// ErrNoConcreteModel reports that a strict explicit pin named a bare tier word
// with no concrete model configured on the target.
func ErrNoConcreteModel(word, pick, tier string) error {
	return fmt.Errorf("explicit pick %s/%s has no concrete model configured for tier %q; pass a full model ID", word, pick, tier)
}

const anthropicHost = netroute.AnthropicHost

var authHeaders = []string{"Authorization", "X-Api-Key", "Cookie", "Proxy-Authorization"}

const oauthBeta = wire.OAuthBeta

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

// The session believes it talks to api.anthropic.com, so it sends request
// fields only first party accepts; another endpoint gets their portable form
// (makePortable holds the reasons, case by case).
var turnFields = regexp.MustCompile(`\s*\b(?:cch|cc_prev_req|cc_prompt_id|cc_turn_origin|cc_prompt_index|cc_turn_index)=[^;\s]*;?`)

const billingHeader = "x-anthropic-billing-header:"

// rewriteBodyForPick applies the local target's model and portability policies.
func rewriteBodyForPick(body []byte, p *ordjson.Obj, pick *Pick, t Target, sameProfile bool, dir, agent string) ([]byte, error) {
	if p == nil {
		return body, nil
	}
	changed := normalizeWindowMarker(p)
	asked, _ := str(p, "model")
	m, err := t.Spec().Resolve(*pick, asked, sameProfile)
	if err != nil {
		return nil, fmt.Errorf("agent proxy: %w", err)
	}
	if m != "" && m != asked {
		p.Set("model", m)
		changed = true
	}
	// Neither target can verify a legacy translator signature.
	changed = applyForkPortability(p, dir, agent, pick, !sameProfile || (m != "" && m != asked), stripForeignThinking) || changed
	if !t.FirstParty() {
		changed = makePortable(p, true) || changed
	}
	return reencode(body, p, changed), nil
}

// applyForkPortability retires a compacted boundary before inspecting the fork.
// Only inherited history loses all reasoning. The transport chooses the filter
// for the remaining history (nil when the route needs no further stripping).
func applyForkPortability(p *ordjson.Obj, dir, agent string, pick *Pick, crossed bool, filter func(*ordjson.Obj) bool) bool {
	n := len(list(p, "messages"))
	settleForkPrefix(dir, agent, pick, n)
	changed := false
	if crossed && pick.ForkPrefix > 0 && n >= pick.ForkPrefix {
		changed = stripThinkingPrefix(p, pick.ForkPrefix, true)
		if n == pick.ForkPrefix {
			return changed
		}
	}
	return (filter != nil && filter(p)) || changed
}

func stripForeignThinking(p *ordjson.Obj) bool { return stripThinking(p, false) }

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
		changed = shim.DropServerTools(p) || changed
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

// filterMessageBlocksPrefix removes matching blocks from messages (assistant
// turns only when assistantOnly is true), allocating a new content slice only
// when a message actually drops a block. An emptied message keeps a text
// placeholder because neither API accepts an empty turn.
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
			kept = []any{shim.PlaceholderTextBlock()}
		}
		msg.Set("content", kept)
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
		if cc := child(n, "cache_control"); cc != nil && cc.Delete("scope") {
			changed = true
		}
		if c, ok := field(n, "content").([]any); ok {
			changed = dropCacheScope(c) || changed
		}
	}
	return changed
}
