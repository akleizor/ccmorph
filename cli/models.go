package cli

import (
	"fmt"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"strings"

	"github.com/akleizor/ccmorph/profile"
)

// models is `ccmorph models [profile] [--filtered|--filtered-json]` plus its
// model-metadata subcommands: `price`, `context`, and `probe`.
func (flow *contextProjector) models(args []string) int {
	if code, handled := modelsSubcommand(flow, args); handled {
		return code
	}
	cli := modelsCLI{env: flow.env}
	name, mode, code, ok := cli.resolveArgs(args)
	if !ok {
		return code
	}
	if !flow.env.judgeProfile(name, "models") {
		return 1
	}
	if flow.noModelList(name) {
		return 1
	}
	return cli.list(name, mode)
}

// modelsCLI parses and renders `ccmorph models`.
type modelsCLI struct{ env *runtimeEnv }

func modelsSubcommand(flow *contextProjector, args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "price":
		return (&verbCLI{env: flow.env}).price(args[1:]), true
	case "context":
		return flow.context(args[1:]), true
	case "probe":
		return flow.probeVerb(args[1:]), true
	}
	return 0, false
}

func (m modelsCLI) resolveArgs(args []string) (name, mode string, code int, ok bool) {
	l := m.env
	if len(args) > 2 {
		return "", "", (profileGuard{env: l}).extraArg("models", args[2]), false
	}
	// A mode flag with no profile leaves the profile out, not wrong: the
	// picker still chooses one, as it does when the word is absent.
	if len(args) == 1 && (args[0] == "--filtered" || args[0] == "--filtered-json") {
		args = []string{"-i", args[0]}
	}
	if len(args) == 0 || args[0] == "-i" || args[0] == "--interactive" {
		picked, ok := (&configFlow{env: l}).menuProfile("apikey", "provider")
		if !ok {
			return "", "", 1, false
		}
		args = append([]string{picked}, args[min(1, len(args)):]...)
	}
	if len(args) > 1 {
		mode = args[1]
	}
	if mode != "" && mode != "--filtered" && mode != "--filtered-json" {
		return "", "", (profileGuard{env: l}).extraArg("models", mode), false
	}
	return args[0], mode, 0, true
}

func (m modelsCLI) list(name, mode string) int {
	l := m.env
	// A provider profile has no key of its own: its listing is the bridge's,
	// joined if one is up and started for this command alone otherwise, the
	// same lifetime check gives a route.
	var listing string
	var ok bool
	if f, read := l.profiles.readQuiet(name); read && f["type"] == "provider" {
		session := newAdapterSession(l)
		if !session.providerStart(name) {
			return 1
		}
		defer session.providerStop()
		provider := session.providerSnapshot()
		listing, ok = (&contextProjector{env: l}).modelsBridge(provider.port, provider.key)
	} else {
		listing, ok = (&contextProjector{env: l}).modelsJSON(name)
	}
	if !ok {
		return 1
	}
	if mode == "--filtered-json" {
		out, ok := ops.ModelsFilteredJSON(l.conf(name), listing)
		if !ok {
			return 1
		}
		printNonEmpty(out)
		return 0
	}
	style := "catalogue"
	if mode == "--filtered" {
		style = "picker"
	}
	rows, ok := ops.GwModels(l.conf(name), style == "picker", listing)
	if !ok {
		l.err("'" + name + "' endpoint returned no usable model list")
		return 1
	}
	printNonEmpty(modelRows(rows))
	return 0
}

func printNonEmpty(s string) {
	if s != "" {
		fmt.Println(s)
	}
}

// noModelList answers models and probe for a Claude account or token profile
// (#390): neither kind has a model list from an endpoint, and set's picker is
// what chooses its model. It reports whether it answered; any other kind, or a
// conf that does not read, goes on to the command's own checks and refusal.
// The command its advice names is listingAdvice's — the one policy for which
// command answers what a route carries (#562).
func (flow *contextProjector) noModelList(name string) bool {
	f, ok := flow.env.profiles.readQuiet(name)
	if !ok || (f["type"] != "sub" && f["type"] != "token") {
		return false
	}
	flow.env.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile and has no model list from an endpoint")
	flow.env.err("choose its model: " + listingAdvice(name, f["type"]))
	return true
}

// modelsJSON is _ccm_gw_models_json. preview is an unsaved base and key that
// configure is trying: never the old endpoint with the new credential.
func (flow *contextProjector) modelsJSON(name string, preview ...string) (string, bool) {
	f, ok := flow.env.profiles.read(name)
	if !ok {
		return "", false
	}
	if len(preview) > 0 {
		f["base_url"] = preview[0]
	}
	if len(preview) > 1 {
		f["api_key"] = preview[1]
	}
	base, _ := gatewayd.NativeBase(f["base_url"])
	if f["api_key"] == "" {
		flow.env.err("'" + name + "' has no api_key — model discovery needs one")
		return "", false
	}
	out, status, why, ok := ops.ModelsAnswerWhy(base, f["api_key"])
	out = strings.TrimRight(out, "\n")
	if !ok {
		flow.env.err(listingFailureWhy(name, profile.RedactURL(base), status, why))
		return "", false
	}
	return out, true
}

// modelsBridge is a provider profile's /v1/models, read from the bridge the
// launch itself would use: the caller starts it and stops it after.
func (flow *contextProjector) modelsBridge(port, key string) (string, bool) {
	base := "http://127.0.0.1:" + port
	out, status, why, ok := ops.ModelsAnswerWhy(base, key)
	out = strings.TrimRight(out, "\n")
	if !ok {
		flow.env.err(listingFailureWhy("bridge", base, status, why))
		return "", false
	}
	return out, true
}

// listingFailure is what a person reads when the endpoint gave no model list:
// the status the endpoint refused with names the fix.
func listingFailure(name, endpoint string, status int) string {
	return listingFailureWhy(name, endpoint, status, "")
}

// listingFailureWhy is listingFailure with why, ops.WhyUnreachable's cause for
// a request nothing answered (status 0): which of the four causes it was, with
// the host and port, and the private-network advice only when nothing answered
// at all. With no cause to name, the sentence says only that no list came back
// (#260).
func listingFailureWhy(name, endpoint string, status int, why string) string {
	switch {
	case status == 401 || status == 403:
		return fmt.Sprintf("'%s' rejected the API key for '%s' (HTTP %d) — replace it with: ccmorph config %s", endpoint, name, status, name)
	case status == 404:
		return fmt.Sprintf("'%s' has no model list (HTTP 404) — a model id must be given by hand: ccmorph set %s model <model-id>, or check the endpoint with: ccmorph config %s", endpoint, name, name)
	case status != 0:
		return fmt.Sprintf("'%s' answered the model list request with HTTP %d", endpoint, status)
	}
	if why == "" {
		why = "no model list came back"
	}
	return "could not reach '" + endpoint + "' — " + why
}
