package router

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

// agentPin is a leading `@ccmorph` directive line in an Agent/Task tool prompt:
//
//	@ccmorph <profile>[/<model>] [effort=<level>]   # explicit strict route pin
//	@ccmorph <domain>[/<tier>] [effort=<level>]     # auto-router domain/tier hint
//
// Key=value forms (`profile=...`, `model=...`, `domain=...`, `tier=...`,
// `effort=...`) are also accepted. Explicit pins and domain/tier hints cannot
// be combined in one directive.
type agentPin struct {
	Profile          string
	Model            string
	Domain           string
	Tier             string
	Effort           string
	Prompt           string // prompt with the directive line and leading blank lines stripped
	positionalDomain bool
}

func (p agentPin) isHint() bool { return p.Domain != "" || p.Tier != "" }

func (p agentPin) label() string {
	s := p.Profile
	if p.Model != "" {
		s += "/" + p.Model
	}
	if p.Effort != "" {
		s += " (effort=" + p.Effort + ")"
	}
	return s
}

var errPinNoProfile = errors.New("ccmorph: @ccmorph directive requires a profile or domain/tier (usage: @ccmorph <profile>[/<model>] [effort=<level>] or @ccmorph <domain>[/<tier>] [effort=<level>])")

func inputString(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func cloneToolInput(toolInput map[string]any, prompt, effort string) map[string]any {
	input := maps.Clone(toolInput)
	input["prompt"] = prompt
	if effort != "" {
		input["effort"] = effort
	}
	return input
}

// parseAgentPin parses a leading `@ccmorph` directive on the first line of
// prompt. found is false when the prompt does not begin with `@ccmorph`.
// When found is true and err != nil, the caller wrote an invalid directive and
// PreToolUse denies the call rather than leaking the raw directive or silently
// falling back to another model.
func parseAgentPin(prompt string) (pin agentPin, found bool, err error) {
	prompt = strings.TrimLeftFunc(prompt, unicode.IsSpace)
	line, rest, hasNL := strings.Cut(prompt, "\n")
	trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if trimmed != "@ccmorph" && !strings.HasPrefix(trimmed, "@ccmorph ") && !strings.HasPrefix(trimmed, "@ccmorph\t") {
		return agentPin{}, false, nil
	}
	fields := strings.Fields(trimmed)[1:]
	if len(fields) == 0 {
		return agentPin{}, true, errPinNoProfile
	}
	options := map[string]*string{"profile": &pin.Profile, "model": &pin.Model, "domain": &pin.Domain, "tier": &pin.Tier, "effort": &pin.Effort}
	for _, tok := range fields {
		if k, v, ok := strings.Cut(tok, "="); ok {
			field := options[k]
			switch {
			case v == "":
				return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has empty value for %q", k)
			case field == nil:
				return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has unknown option %q (supported: profile, model, domain, tier, effort)", k)
			case *field != "":
				return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive names %s more than once", k)
			}
			*field = v
			continue
		}
		if pin.Profile != "" || pin.Domain != "" {
			return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has unexpected argument %q", tok)
		}
		left, right, hasSlash := strings.Cut(tok, "/")
		if !hasSlash && slices.Contains(Domains, left) {
			pin.Domain, pin.positionalDomain = left, true
			continue
		}
		if hasSlash && slices.Contains(Domains, left) && slices.Contains(Tiers, right) {
			if pin.Tier != "" {
				return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names tier more than once")
			}
			pin.Domain, pin.Tier, pin.positionalDomain = left, right, true
			continue
		}
		pin.Profile = left
		if hasSlash {
			if right == "" {
				return agentPin{}, true, errors.New("ccmorph: @ccmorph directive has empty model after '/'")
			}
			if pin.Model != "" {
				return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names model more than once")
			}
			pin.Model = right
		}
	}
	if pin.Profile == "" && !pin.isHint() {
		return agentPin{}, true, errPinNoProfile
	}
	if (pin.Profile != "" || pin.Model != "") && pin.isHint() {
		return agentPin{}, true, errors.New("ccmorph: @ccmorph directive cannot combine profile/model with domain/tier")
	}
	if err := (Request{Domain: pin.Domain, Tier: pin.Tier}).validateDomainTier(); err != nil {
		return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive: %v", err)
	}
	if pin.Effort != "" && !slices.Contains(profile.Efforts, pin.Effort) {
		return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has invalid effort %q (valid: %s)", pin.Effort, profile.EffortList())
	}
	clean := strings.TrimSpace(rest)
	if !hasNL || clean == "" {
		return agentPin{}, true, errors.New("ccmorph: @ccmorph directive has no task prompt after the first line")
	}
	pin.Prompt = clean
	return pin, true, nil
}

func denyPreToolUse(w io.Writer, reason string) {
	hookOut(w, map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		},
	})
}

func denyPin(w io.Writer, pin agentPin, format string, args ...any) {
	denyPreToolUse(w, fmt.Sprintf("ccmorph: cannot route explicit pin %s: "+format, append([]any{pin.label()}, args...)...))
}

// routeAgentPin applies an explicit `@ccmorph` pin to an Agent/Task call.
// Explicit pins bypass automatic router rules (disabled_models, advisor_only,
// bandit, and disabled router on same-profile or edge sessions; cross-profile
// pins outside an edge require an active agent proxy) and NEVER silently fall
// back to another profile or model: if the requested route cannot be served,
// the tool call is denied with a clear reason.
func isFirstPartyConf(conf map[string]string) bool {
	switch conf["type"] {
	case "sub", "token":
		return true
	case "provider":
		return false
	}
	base := strings.TrimSpace(conf["base_url"])
	if base == "" {
		base = strings.TrimSpace(conf["env.ANTHROPIC_BASE_URL"])
	}
	if base == "" {
		return true
	}
	u, err := url.Parse(base)
	return err == nil && agentproxy.IsFirstPartyHost(u.Hostname())
}

func parseConfModelMap(conf map[string]string) map[string]string {
	raw := strings.TrimSpace(conf["model_map"])
	if raw == "" {
		return nil
	}
	var mm map[string]string
	if json.Unmarshal([]byte(raw), &mm) != nil {
		return nil
	}
	return mm
}

func confEnvTiers(conf map[string]string) map[string]string {
	out := map[string]string{}
	for _, t := range modelid.TierWords {
		if v := strings.TrimSpace(conf["env."+modelid.TierEnvKey(t)]); v != "" {
			out[t] = v
		}
	}
	return out
}

// edgeTargetSpec overlays the map snapshot actually held by the running edge.
func edgeTargetSpec(word string, port int, conf map[string]string, spec agentproxy.TargetSpec) agentproxy.TargetSpec {
	switch word {
	case "account":
		spec.Tiers = agentproxy.AccountTiers(rcBridge())
		return spec
	case "route":
		if rt, rm, ok := agentproxy.EdgeRouteTiers(rcBridge(), port); ok {
			spec.Tiers, spec.ModelMap = rt, rm
			return spec
		}
	}
	spec.ModelMap = parseConfModelMap(conf)
	return spec
}

func denyBareTierGap(w io.Writer, pin agentPin, firstParty bool) {
	if !firstParty {
		denyPin(w, pin, "profile %q has no model configured for tier %q; pass a full model ID", pin.Profile, pin.Model)
		return
	}
	denyPin(w, pin, "pass a full model ID when pinning tier %q on a fork or remapped session", pin.Model)
}

func routeAgentPin(w io.Writer, sessionID string, toolInput map[string]any, pin agentPin) {
	if inputString(toolInput, "resume") != "" {
		denyPin(w, pin, "cannot re-pin a resumed agent; start a new Agent call instead")
		return
	}
	explicitModel := pin.Model != ""
	pin.Model = cmp.Or(pin.Model, inputString(toolInput, "model"))
	pin.Effort = cmp.Or(pin.Effort, inputString(toolInput, "effort"))
	conf, err := readProfileConf(pin.Profile)
	if err != nil {
		denyPin(w, pin, "profile %q is not configured (%v)", pin.Profile, err)
		return
	}

	if !explicitModel {
		cfg, err := LoadConfig()
		if err != nil || !permittedTarget(cfg, pin.Profile, pin.Model, sessionProfile(sessionID) == pin.Profile, Task{}) {
			denyPin(w, pin, "the profile or inherited model is disabled, advisor-only or unresolved; name a permitted model")
			return
		}
	}
	input := cloneToolInput(toolInput, pin.Prompt, pin.Effort)

	allow := func(alias, via string) {
		if alias != "" {
			input["model"] = alias
		} else if pin.Model != "" {
			// When routed through edge/agentproxy with an explicit model, the
			// proxy rewrites the wire model; drop any conflicting tier alias.
			delete(input, "model")
		}
		parts := []string{pin.Profile}
		if pin.Model != "" {
			parts = append(parts, pin.Model)
		}
		if pin.Effort != "" {
			parts = append(parts, "effort "+pin.Effort)
		}
		hookOut(w, map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "PreToolUse",
				"updatedInput":      input,
				"additionalContext": fmt.Sprintf("ccmorph pin: %s%s.", strings.Join(parts, " · "), via),
			},
		})
	}

	def := strings.TrimSpace(conf["env.ANTHROPIC_MODEL"])
	if def == "" {
		def = strings.TrimSpace(conf["model"])
	}
	spec := agentproxy.TargetSpec{FirstParty: isFirstPartyConf(conf), Tiers: confEnvTiers(conf), DefaultModel: def}
	session := sessionProfile(sessionID)
	isFork := inputString(toolInput, "subagent_type") == "fork"
	ePort, hasEdge := edgePort()

	// Same-profile native path: only valid outside RC edge (on an edge session,
	// every explicit pin must stage Strict: true so 429/backoff/switch never
	// silently falls back and stale startup tier env never misroutes). A
	// profile-only pin (pin.Model == "") keeps the session's own model and runs
	// natively even on `fork`; explicit model pins on `fork` must go through a
	// proxy because Claude Code ignores `model` overrides on `fork`.
	if !hasEdge && pin.Profile == session {
		if pin.Model == "" {
			allow("", "")
			return
		}
		if !isFork {
			// The pin carries its model as the caller wrote it (opus[1m], OPUS):
			// the tier question is asked of the normalized word, and a kept
			// alias is that word — what Claude Code resolves.
			if tier := modelid.TierWord(pin.Model); modelid.IsTier(tier) {
				if spec.FirstParty || spec.HasTier(tier) {
					allow(tier, "")
					return
				}
				denyBareTierGap(w, pin, false)
				return
			}
			if alias := aliasFor(session, pin.Model); alias != "" {
				allow(alias, "")
				return
			}
		}
	}

	// For a non-fork bare tier pin (e.g. `@ccmorph kathy/sonnet`) on a
	// first-party profile without a target-configured tier override, keep
	// `model: <tier>` when the parent session has not remapped that tier env so
	// Claude Code resolves it to the real first-party Claude model ID before
	// hitting the proxy. Never do this for non-first-party profiles (which would
	// leak a Claude ID to a non-Claude gateway/provider).
	word, dir, kind := pin.Profile, os.Getenv(agentproxy.DirEnv), "agent proxy"
	if hasEdge {
		var ok bool
		word, ok = edgeWord(pin.Profile, time.Now().Add(hookBudget))
		if !ok {
			denyPin(w, pin, "edge proxy cannot serve profile %q", pin.Profile)
			return
		}
		dir, kind = edgeAgents(), "edge"
		spec = edgeTargetSpec(word, ePort, conf, spec)
	} else if dir == "" {
		denyPin(w, pin, "no edge or agent proxy is active in this session (enable router or run in an edge session)")
		return
	} else if !proxyServes(pin.Profile) {
		denyPin(w, pin, "agent proxy cannot serve profile %q", pin.Profile)
		return
	}
	alias := ""
	if tier := modelid.TierWord(pin.Model); modelid.IsTier(tier) && !spec.HasTier(pin.Model) {
		if isFork || !spec.FirstParty || os.Getenv(modelid.TierEnvKey(tier)) != "" {
			denyBareTierGap(w, pin, spec.FirstParty)
			return
		}
		alias = tier
	}
	model := pin.Model
	if hasEdge {
		model = spec.StagedModel(model, pin.Profile == session)
	}
	marked, err := stagePick(dir, sessionID, pin.Prompt, word, model)
	if err != nil {
		denyPin(w, pin, "failed to stage %s pick (%v)", kind, err)
		return
	}
	input["prompt"] = marked
	allow(alias, " (through the "+kind+")")
}

// A marker makes identical parallel prompts independent. A missing binding
// or an unavailable target then fails at the proxy instead of using its default.
func stagePick(dir, session, prompt, word, model string) (string, error) {
	id := agentproxy.NewPinMarker()
	err := agentproxy.LeaveMarkedPick(dir, session, id, agentproxy.Pick{Word: word, Model: model, Strict: true})
	return agentproxy.AppendPinMarker(prompt, id), err
}
