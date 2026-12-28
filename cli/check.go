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
)

// check is `ccmorph doctor check <profile> <model> [--json]`: does this model of this
// profile answer right now? One smallest real request on the route a session
// of the profile takes, with its own credential; exit 0 answered, 1 refused,
// 2 a usage error.
func (flow *doctorFlow) check(args []string) int {
	asJSON, words := false, []string{}
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			words = append(words, a)
		}
	}
	if len(words) != 2 {
		flow.l.err("usage: " + usageLine("doctor check"))
		return 2
	}
	name, model := words[0], words[1]
	if !profile.ValidName(name) || !flow.l.exists(name) {
		flow.l.err(flow.l.verbs().noProfileMsg(name))
		return 2
	}
	typ, env, err := util.ProfileEnv(flow.l.dir, flow.l.profileDirs, name, func(string) {})
	if err != nil {
		flow.l.err(err.Error())
		return 2
	}
	get := func(k string) string { v, _ := envGet(env, k); return v }
	base := get("ANTHROPIC_BASE_URL")
	if base == "" {
		base = "https://api.anthropic.com" // Claude Code's own default
	}
	modelMap := map[string]any{}
	_ = json.Unmarshal([]byte(get("CCMORPH_MODEL_MAP")), &modelMap)
	wire := adapter.LaunchModel(model, modelMap)
	anthropic := []string{"anthropic"}
	var r adapter.CheckResult
	switch typ {
	case "apikey":
		routes := adapter.Routes
		if d := adapter.CachedRoute(base, flow.l.profileDirs, wire); d != "" {
			routes = []string{d}
		}
		r = adapter.Check(base, get("ANTHROPIC_API_KEY"), wire, get("CCMORPH_UPSTREAM_PROXY"), false, routes)
	case "token":
		r = adapter.Check(base, get("CLAUDE_CODE_OAUTH_TOKEN"), wire, "", true, anthropic)
	case "sub":
		if token, _, err := quota.SubscriptionToken(filepath.Join(flow.l.profileDirs, name)); err != nil {
			r = adapter.CheckResult{Route: "anthropic", Note: err.Error()}
		} else {
			r = adapter.Check(base, token, wire, "", true, anthropic)
		}
	case "provider":
		// The bridge a session runs on: joined if one is up, else started for
		// this check alone and stopped after it.
		if why := flow.l.runner().providerStartRefusal(name); why != "" {
			r = adapter.CheckResult{Route: "anthropic", Note: why}
		} else if !flow.l.runner().providerStart(name) {
			r = adapter.CheckResult{Route: "anthropic", Note: "the provider bridge did not start"}
		} else {
			defer flow.l.runner().providerStop()
			if timeout := bridge.BridgeDriverForConf(flow.l.conf(name)).CheckTimeout; timeout > 0 {
				adapter.SetProbeTimeout(timeout)
			}
			r = adapter.Check("http://127.0.0.1:"+flow.l.provider.port, flow.l.provider.key, wire, "", false, anthropic)
		}
	default:
		flow.l.err("profile '" + name + "' has type '" + typ + "', which check cannot ask")
		return 2
	}
	return printCheckResult(flow.l, name, model, asJSON, r)
}

func printCheckResult(l *launcher, name, model string, asJSON bool, r adapter.CheckResult) int {
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			l.err(err.Error())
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
