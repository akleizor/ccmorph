package router

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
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

var errPinNoProfile = errors.New("ccmorph: @ccmorph directive requires a profile (usage: @ccmorph <profile>[/<model>] [effort=<level>])")

func inputString(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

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
		return agentPin{}, true, errPinNoProfile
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
		return agentPin{}, true, errPinNoProfile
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

// stageExclusivePick writes a strict pending pick without overwriting another
// active pending pick for the same prompt in the same session. When two
// parallel Agent calls share an identical task body (e.g. multi-model review
// fan-out), the colliding call gets a short correlation tag appended to its
// prompt so each subagent claims its own exact (profile, model, effort) pick.
func stageExclusivePick(stage func(prompt string) error, prompt, toolUseID string) (string, error) {
	if err := stage(prompt); !errors.Is(err, os.ErrExist) {
		return prompt, err
	}
	base := strings.TrimRight(prompt, "\r\n")
	for attempt := 0; attempt < 8; attempt++ {
		seed := fmt.Sprintf("%s:%d:%d:%d", toolUseID, os.Getpid(), time.Now().UnixNano(), attempt)
		sum := sha256.Sum256([]byte(seed))
		tagged := base + "\n\n[ccmorph-pin:" + hex.EncodeToString(sum[:4]) + "]"
		if err := stage(tagged); !errors.Is(err, os.ErrExist) {
			return tagged, err
		}
	}
	return prompt, os.ErrExist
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
// Explicit pins bypass automatic router config/restrictions (disabled router,
// disabled_models, advisor_only, bandit) and NEVER silently fall back to
// another profile or model: if the requested route cannot be served, the tool
// call is denied with a clear reason.
func routeAgentPin(w io.Writer, sessionID, toolUseID string, toolInput map[string]any, pin agentPin) {
	if pin.Model == "" {
		pin.Model = inputString(toolInput, "model")
	}
	if pin.Effort == "" {
		pin.Effort = inputString(toolInput, "effort")
	}
	conf, err := readProfileConf(pin.Profile)
	if err != nil {
		denyPin(w, pin, "profile %q is not configured (%v)", pin.Profile, err)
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
	isFork := inputString(toolInput, "subagent_type") == "fork"
	_, hasEdge := edgePort()

	// Same-profile native path: only valid outside RC edge (on an edge session,
	// every explicit pin must stage Strict: true so 429/backoff/switch never
	// silently falls back and stale startup tier env never misroutes) and only
	// for non-fork subagents (Claude Code ignores `model` overrides on `fork`).
	if !hasEdge && !isFork && pin.Profile == session {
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

	// For a non-fork bare tier pin (e.g. `@ccmorph kathy/sonnet`) on a profile
	// without its own tier override, keep `model: <tier>` when the parent
	// session has not remapped that tier env so Claude Code resolves it to the
	// real first-party Claude model ID before hitting the proxy.
	keepTierAlias := ""
	if !isFork && modelid.IsTier(pin.Model) &&
		conf["env."+modelid.TierEnvKey(pin.Model)] == "" &&
		os.Getenv(modelid.TierEnvKey(pin.Model)) == "" {
		keepTierAlias = pin.Model
	}

	deadline := time.Now().Add(hookBudget)
	if hasEdge {
		word, ok := edgeWord(pin.Profile, deadline)
		if !ok {
			denyPin(w, pin, "edge proxy cannot serve profile %q", pin.Profile)
			return
		}
		staged, err := stageExclusivePick(func(prompt string) error {
			return leavePickExclusive(sessionID, prompt, agentproxy.Pick{Word: word, Model: pin.Model, Strict: true})
		}, pin.Prompt, toolUseID)
		if err != nil {
			denyPin(w, pin, "failed to stage edge pick (%v)", err)
			return
		}
		input["prompt"] = staged
		allow(keepTierAlias, " (through the edge)")
		return
	}

	if dir := os.Getenv(agentproxy.DirEnv); dir != "" {
		if !proxyServes(pin.Profile) {
			denyPin(w, pin, "agent proxy cannot serve profile %q", pin.Profile)
			return
		}
		staged, err := stageExclusivePick(func(prompt string) error {
			return agentproxy.LeavePickExclusive(dir, sessionID, prompt, agentproxy.Pick{Word: pin.Profile, Model: pin.Model, Strict: true})
		}, pin.Prompt, toolUseID)
		if err != nil {
			denyPin(w, pin, "failed to stage agent proxy pick (%v)", err)
			return
		}
		input["prompt"] = staged
		allow(keepTierAlias, " (through the agent proxy)")
		return
	}

	denyPin(w, pin, "no edge or agent proxy is active in this session (enable router or run in an edge session)")
}
