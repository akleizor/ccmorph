package router

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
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
	Profile, Model, Domain, Tier, Effort, Prompt string
	positionalDomain                             bool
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

// Preserve every host field not controlled by the router. Proxy picks remove
// conflicting aliases, while non-routing hints only strip their directive.
func updateAgent(w io.Writer, input map[string]any, prompt, effort, alias, note string) {
	input = maps.Clone(input)
	input["prompt"] = prompt
	if effort != "" {
		input["effort"] = effort
	}
	output := Row{"hookEventName": "PreToolUse", "updatedInput": input}
	if note != "" {
		output["additionalContext"] = note
		if alias != "" {
			input["model"] = alias
		} else {
			delete(input, "model")
		}
	}
	hookOut(w, Row{"hookSpecificOutput": output})
}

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
		hint := slices.Contains(Domains, left) && (!hasSlash || slices.Contains(Tiers, right))
		key := "model"
		if hint {
			pin.Domain, pin.positionalDomain, key = left, true, "tier"
		} else {
			pin.Profile = left
		}
		if !hasSlash {
			continue
		}
		if right == "" {
			return agentPin{}, true, errors.New("ccmorph: @ccmorph directive has empty model after '/'")
		}
		if *options[key] != "" {
			return agentPin{}, true, fmt.Errorf("ccmorph: @ccmorph directive names %s more than once", key)
		}
		*options[key] = right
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
	hookOut(w, Row{"hookSpecificOutput": Row{"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reason}})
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
	base := cmp.Or(strings.TrimSpace(conf["base_url"]), strings.TrimSpace(conf["env.ANTHROPIC_BASE_URL"]))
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

func routeAgentPin(w io.Writer, sessionID string, input map[string]any, pin agentPin) {
	if inputString(input, "resume") != "" {
		denyPin(w, pin, "cannot re-pin a resumed agent; start a new Agent call instead")
		return
	}
	explicit := pin.Model != ""
	pin.Model = cmp.Or(pin.Model, inputString(input, "model"))
	pin.Effort = cmp.Or(pin.Effort, inputString(input, "effort"))
	conf, err := readProfileConf(pin.Profile)
	if err != nil {
		denyPin(w, pin, "profile %q is not configured (%v)", pin.Profile, err)
		return
	}
	local := pin.Profile == sessionProfile(sessionID)
	if !explicit {
		cfg, err := LoadConfig()
		if err != nil || !permittedTarget(cfg, pin.Profile, pin.Model, local, Task{}) {
			denyPin(w, pin, "the profile or inherited model is disabled, advisor-only or unresolved; name a permitted model")
			return
		}
	}
	allow := func(alias, via string) {
		parts := []string{pin.Profile}
		if pin.Model != "" {
			parts = append(parts, pin.Model)
		}
		if pin.Effort != "" {
			parts = append(parts, "effort "+pin.Effort)
		}
		updateAgent(w, input, pin.Prompt, pin.Effort, alias, "ccmorph pin: "+strings.Join(parts, " · ")+via+".")
	}
	spec := agentproxy.TargetSpec{FirstParty: isFirstPartyConf(conf), Tiers: confEnvTiers(conf),
		DefaultModel: cmp.Or(strings.TrimSpace(conf["env.ANTHROPIC_MODEL"]), strings.TrimSpace(conf["model"]))}
	fork := inputString(input, "subagent_type") == "fork"
	tier := modelid.TierWord(pin.Model)
	bare := modelid.IsTier(tier)
	port, edge := edgePort()
	if local && !edge && (!fork || pin.Model == "") {
		alias := aliasFor(pin.Profile, pin.Model)
		if bare {
			if !spec.FirstParty && !spec.HasTier(tier) {
				denyPin(w, pin, "profile %q has no model configured for tier %q; pass a full model ID", pin.Profile, pin.Model)
				return
			}
			alias = tier
		}
		if pin.Model == "" || alias != "" {
			allow(alias, "")
			return
		}
	}
	binding, err := bindAgent(pin.Profile, time.Now().Add(hookBudget), true)
	if err != nil {
		denyPin(w, pin, "%v", err)
		return
	}
	model, alias := pin.Model, ""
	if edge {
		spec = edgeTargetSpec(binding.word, port, conf, spec)
		model = spec.StagedModel(model, local)
	}
	if bare && !spec.HasTier(pin.Model) {
		if !spec.FirstParty {
			denyPin(w, pin, "profile %q has no model configured for tier %q; pass a full model ID", pin.Profile, pin.Model)
			return
		}
		if fork || os.Getenv(modelid.TierEnvKey(tier)) != "" {
			denyPin(w, pin, "pass a full model ID when pinning tier %q on a fork or remapped session", pin.Model)
			return
		}
		alias = tier
	}
	pin.Prompt, err = stagePick(binding.dir, sessionID, pin.Prompt, binding.word, model)
	if err != nil {
		denyPin(w, pin, "failed to stage %s pick (%v)", binding.kind, err)
		return
	}
	allow(alias, binding.via())
}

// Explicit pins stop on a failed edge handoff. Automatic routing may still
// try the agent proxy for the same target before a ranked native fallback.
type agentBinding struct{ word, dir, key, kind string }

func (b agentBinding) via() string { return " (through the " + b.kind + ")" }
func bindAgent(name string, deadline time.Time, strict bool) (agentBinding, error) {
	if word, ok := edgeWord(name, deadline); ok {
		return agentBinding{word, edgeAgents(), "edge", "edge"}, nil
	}
	if _, edge := edgePort(); edge && strict {
		return agentBinding{}, fmt.Errorf("edge proxy cannot serve profile %q", name)
	}
	dir := os.Getenv(agentproxy.DirEnv)
	if dir == "" {
		return agentBinding{}, errors.New("no edge or agent proxy is active in this session (enable router or run in an edge session)")
	}
	f, err := readProfileConf(name)
	if err != nil || !slices.Contains([]string{"token", "apikey", "proxy", "provider", "sub"}, f["type"]) {
		return agentBinding{}, fmt.Errorf("agent proxy cannot serve profile %q", name)
	}
	return agentBinding{name, dir, "proxy", "agent proxy"}, nil
}

func stagePick(dir, session, prompt, word, model string) (string, error) {
	id := agentproxy.NewPinMarker()
	err := agentproxy.LeaveMarkedPick(dir, session, id, agentproxy.Pick{Word: word, Model: model, Strict: true})
	return agentproxy.AppendPinMarker(prompt, id), err
}

func rcBridge() string { return filepath.Join(paths.ProfileRoot(), "profiles", ".rc-bridge") }

// edgePort is this session's edge proxy port, when it is an edge session.
func edgePort() (int, bool) {
	if os.Getenv("CCMORPH_EDGE_ROUTE_ENV") == "" {
		return 0, false
	}
	return util.LoopbackProxyPort()
}

// rcHold makes the edge's proxy hold profile without changing any switch word
// (`ccmorph-rc <profile> --switch --rehand`): a no-op when it already holds it.
// A var so a test can stand in for the launcher.
var rcHold = func(ctx context.Context, profile, account string) error {
	rc, err := exec.LookPath("ccmorph-rc")
	if err != nil {
		rc = filepath.Join(paths.Home(), ".local", "bin", "ccmorph-rc") // where the add-on's install.sh links it
	}
	cmd := exec.CommandContext(ctx, rc, profile, "--as", account, "--switch", "--rehand")
	// The deadline asks ccmorph-rc to stop (it finishes a handoff it is publishing
	// on TERM) and kills it only after rcWaitDelay, inside the hook's headroom.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = rcWaitDelay
	return cmd.Run()
}

// rcWaitDelay is how long ccmorph-rc may finish after TERM. edgeWord sends TERM
// this long before the hook's deadline, so the wait fits inside hookBudget.
const rcWaitDelay = 3 * time.Second

// edgeWord is the switch word under which this edge session's proxy serves
// profile ("account", "route" or the profile's name), once the proxy holds it;
// ok is false outside an edge session or when the proxy cannot serve it.
func edgeWord(profile string, deadline time.Time) (string, bool) {
	port, ok := edgePort()
	if !ok {
		return "", false
	}
	account := filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR"))
	switch profile {
	case account:
		return "account", true
	case agentproxy.EdgeRoute(rcBridge(), port):
		return "route", true
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(-rcWaitDelay))
	defer cancel()
	if rcHold(ctx, profile, account) != nil {
		return "", false
	}
	return profile, true
}

func edgeAgents() string { return filepath.Join(rcBridge(), "agents") }
