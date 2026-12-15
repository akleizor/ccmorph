package router

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/modelid"
)

// agentPin is an explicit caller-specified route from a leading `@ccmorph`
// directive line in an Agent/Task tool prompt:
//
//	@ccmorph <profile>[/<model>] [effort=<level>]
//	<task prompt>
//
// Key=value forms (`profile=...`, `model=...`, `effort=...`) are also accepted.
type agentPin struct {
	Profile string
	Model   string
	Effort  string
	Prompt  string // prompt with the directive line and leading blank lines stripped
}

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

var validEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// parseAgentPin parses a leading `@ccmorph` directive on the first line of
// prompt. found is false when the prompt does not begin with `@ccmorph`.
// When found is true and err != nil, the caller wrote an invalid directive and
// PreToolUse denies the call rather than leaking the raw directive or silently
// falling back to another model.
func parseAgentPin(prompt string) (pin agentPin, found bool, err error) {
	line, rest, hasNL := strings.Cut(prompt, "\n")
	trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if trimmed != "@ccmorph" && !strings.HasPrefix(trimmed, "@ccmorph ") && !strings.HasPrefix(trimmed, "@ccmorph\t") {
		return agentPin{}, false, nil
	}
	fields := strings.Fields(trimmed)[1:]
	if len(fields) == 0 {
		return agentPin{}, true, errors.New("ccmorph: @ccmorph directive requires a profile (usage: @ccmorph <profile>[/<model>] [effort=<level>])")
	}
	for _, tok := range fields {
		if k, v, isKV := strings.Cut(tok, "="); isKV {
			v = strings.TrimSpace(v)
			if v == "" {
				return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has empty value for %q", k)
			}
			switch k {
			case "profile":
				if pin.Profile != "" {
					return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names profile more than once")
				}
				pin.Profile = v
			case "model":
				if pin.Model != "" {
					return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names model more than once")
				}
				pin.Model = v
			case "effort":
				if pin.Effort != "" {
					return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names effort more than once")
				}
				pin.Effort = v
			default:
				return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has unknown option %q (supported: profile, model, effort)", k)
			}
			continue
		}
		if pin.Profile != "" {
			return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has unexpected argument %q", tok)
		}
		p, m, hasSlash := strings.Cut(tok, "/")
		pin.Profile = p
		if hasSlash {
			if m == "" {
				return agentPin{}, true, errors.New("ccmorph: @ccmorph directive has empty model after '/'")
			}
			if pin.Model != "" {
				return agentPin{}, true, errors.New("ccmorph: @ccmorph directive names model more than once")
			}
			pin.Model = m
		}
	}
	if pin.Profile == "" {
		return agentPin{}, true, errors.New("ccmorph: @ccmorph directive requires a profile (usage: @ccmorph <profile>[/<model>] [effort=<level>])")
	}
	if pin.Effort != "" && !slices.Contains(validEfforts, pin.Effort) {
		return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive has invalid effort %q (valid: %s)", pin.Effort, strings.Join(validEfforts, ", "))
	}
	clean := strings.TrimLeft(rest, "\r\n")
	if !hasNL || strings.TrimSpace(clean) == "" {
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

// routeAgentPin applies an explicit `@ccmorph` pin to an Agent/Task call.
// Explicit pins bypass automatic router config/restrictions (disabled router,
// disabled_models, advisor_only, bandit) and NEVER silently fall back to
// another profile or model: if the requested route cannot be served, the tool
// call is denied with a clear reason.
func routeAgentPin(w io.Writer, sessionID string, toolInput map[string]any, pin agentPin) {
	str := func(k string) string { s, _ := toolInput[k].(string); return s }
	if pin.Model == "" {
		pin.Model = str("model")
	}
	if pin.Effort == "" {
		pin.Effort = str("effort")
	}
	if _, err := readProfileConf(pin.Profile); err != nil {
		denyPreToolUse(w, fmt.Sprintf("ccmorph: cannot route explicit pin %s: profile %q is not configured (%v)", pin.label(), pin.Profile, err))
		return
	}

	input := make(map[string]any, len(toolInput)+2)
	for k, v := range toolInput {
		input[k] = v
	}
	input["prompt"] = pin.Prompt
	if pin.Effort != "" {
		input["effort"] = pin.Effort
	}

	allow := func(alias, via string) {
		if alias != "" {
			input["model"] = alias
		} else if pin.Model != "" {
			// When routed through edge/agentproxy with an explicit model, the
			// proxy rewrites the wire model; drop any conflicting tier alias.
			delete(input, "model")
		}
		var parts []string
		parts = append(parts, pin.Profile)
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

	session := sessionProfile(sessionID)
	isFork := str("subagent_type") == "fork"

	// Same-profile native path: only valid for non-fork subagents (Claude Code
	// ignores `model` overrides on `fork`, so a forked subagent with an
	// explicit model must go through edge or agentproxy to rewrite on the wire).
	if !isFork && pin.Profile == session {
		if pin.Model == "" {
			allow("", "")
			return
		}
		if modelid.IsTier(pin.Model) {
			allow(pin.Model, "")
			return
		}
		if alias := aliasFor(session, pin.Model); alias != "" {
			allow(alias, "")
			return
		}
	}

	deadline := time.Now().Add(hookBudget)
	if _, ok := edgePort(); ok {
		word, ok := edgeWord(pin.Profile, deadline)
		if !ok {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: cannot route explicit pin %s on this edge session: edge proxy cannot serve profile %q", pin.label(), pin.Profile))
			return
		}
		if err := leavePickWith(sessionID, pin.Prompt, agentproxy.Pick{Word: word, Model: pin.Model, Strict: true}); err != nil {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: failed to stage edge pick for %s: %v", pin.label(), err))
			return
		}
		allow("", " (through the edge)")
		return
	}

	if dir := os.Getenv(agentproxy.DirEnv); dir != "" {
		if !proxyServes(pin.Profile) {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: cannot route explicit pin %s: agent proxy cannot serve profile %q", pin.label(), pin.Profile))
			return
		}
		if err := agentproxy.LeavePick(dir, sessionID, pin.Prompt, agentproxy.Pick{Word: pin.Profile, Model: pin.Model, Strict: true}); err != nil {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: failed to stage agent proxy pick for %s: %v", pin.label(), err))
			return
		}
		allow("", " (through the agent proxy)")
		return
	}

	denyPreToolUse(w, fmt.Sprintf("ccmorph: cannot route explicit pin %s: no edge or agent proxy is active in this session (enable router or run in an edge session)", pin.label()))
}
