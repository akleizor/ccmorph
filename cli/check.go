package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/wire"
)

// check is `ccmorph doctor check <profile> <model> [--json]`: does this model of this
// profile answer right now? One smallest real request on the route a session
// of the profile takes, with its own credential; exit 0 answered, 1 refused,
// 2 a usage error.
func (flow *doctorRunner) check(args []string) int {
	asJSON, name, model, ok := parseCheckArgs(args)
	if !ok {
		flow.env.err("usage: " + usageLine("doctor check"))
		return 2
	}
	if !profile.ValidName(name) || !flow.env.exists(name) {
		flow.env.err(profileGuard{env: flow.env}.noProfileMsg(name))
		return 2
	}
	leaveEdge(flow.env.dir)
	typ, env, err := util.ProfileEnv(flow.env.dir, flow.env.profileDirs, name, func(string) {})
	if err != nil {
		flow.env.err(err.Error())
		return 2
	}
	get := func(k string) string { v, _ := wire.EnvGet(env, k); return v }
	base := get("ANTHROPIC_BASE_URL")
	if base == "" {
		base = wire.AnthropicBaseURL // Claude Code's own default
	}
	modelMap := map[string]any{}
	_ = json.Unmarshal([]byte(get("CCMORPH_MODEL_MAP")), &modelMap)
	wire := adapter.LaunchModel(model, modelMap)
	anthropic := []string{"anthropic"}
	var r adapter.CheckResult
	switch typ {
	case "apikey":
		routes := adapter.Routes()
		if d := adapter.CachedRoute(base, flow.env.profileDirs, wire); d != "" {
			routes = []string{d}
		}
		r = adapter.Check(base, get("ANTHROPIC_API_KEY"), wire, get("CCMORPH_UPSTREAM_PROXY"), false, routes, 0)
	case "token":
		r = adapter.Check(base, get("CLAUDE_CODE_OAUTH_TOKEN"), wire, "", true, anthropic, 0)
	case "sub":
		if token, _, err := quota.SubscriptionToken(filepath.Join(flow.env.profileDirs, name)); err != nil {
			r = adapter.CheckResult{Route: "anthropic", Note: err.Error()}
		} else {
			r = adapter.Check(base, token, wire, "", true, anthropic, 0)
		}
	case "provider":
		// The bridge a session runs on: joined if one is up, else started for
		// this check alone and stopped after it.
		session := newAdapterSession(flow.env)
		if why := session.providerStartRefusal(name); why != "" {
			r = adapter.CheckResult{Route: "anthropic", Note: why}
		} else if !session.providerStart(name) {
			r = adapter.CheckResult{Route: "anthropic", Note: "the provider bridge did not start"}
		} else {
			defer session.providerStop()
			timeout := bridge.BridgeDriverForConf(flow.env.conf(name)).CheckTimeout
			provider := session.providerSnapshot()
			r = adapter.Check("http://127.0.0.1:"+provider.port, provider.key, wire, "", false, anthropic, timeout)
		}
	default:
		flow.env.err("profile '" + name + "' has type '" + typ + "', which check cannot ask")
		return 2
	}
	return flow.printCheckResult(name, model, asJSON, r)
}

func parseCheckArgs(args []string) (asJSON bool, name, model string, ok bool) {
	words := []string{}
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			words = append(words, a)
		}
	}
	if len(words) != 2 {
		return false, "", "", false
	}
	return asJSON, words[0], words[1], true
}

func (flow *doctorRunner) printCheckResult(name, model string, asJSON bool, r adapter.CheckResult) int {
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			flow.env.err(err.Error())
			return 1
		}
	} else {
		verdict := "refused"
		if r.OK {
			verdict = "ok"
		}
		line := fmt.Sprintf("%s %s: %s on %s (HTTP %d, %d ms)", name, model, verdict, r.Route, r.Status, r.MS)
		if r.Note != "" {
			line += ": " + r.Note
		}
		fmt.Println(line)
	}
	if !r.OK {
		return 1
	}
	return 0
}
