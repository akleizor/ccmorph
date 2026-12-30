//go:build ccmorph_test_harness

package cli

import (
	"encoding/json"
	"fmt"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/budget"
	"os"
	"slices"
	"strings"
)

func rc(ok bool) int {
	if ok {
		return 0
	}
	return 1
}

// pad is a, extended with empty strings to at least n.
func pad(a []string, n int) []string {
	for len(a) < n {
		a = append(a, "")
	}
	return a
}

// stages are single-stage entry points for the test harness. Each gets the
// whole argv, args[0] being the stage's own name.
var stages = map[string]func(l *launchController, args []string) int{
	"--run-claude": func(l *launchController, args []string) int { // <env...> -- <claude args...>
		i := slices.Index(args, "--")
		if i < 0 {
			return 2
		}
		return l.session.runClaude(args[1:i], args[i+1:])
	},
	"--project-picker": func(l *launchController, args []string) int { // <profile> <base> <key> [own] [tag] [launch]
		a := pad(args[1:], 6)
		switch l.session.projectPicker(a[0], a[1], a[2], a[3], a[4], a[5]) {
		case pickerDone:
			return 0
		case pickerUnreached:
			return util.RCGatewayDown // a silent gateway, not a refused projection (#723)
		}
		return 1
	},
	"--project": func(l *launchController, args []string) int { // <one|pair|model-settings> <profile> [opts...] -- [penv...]
		i := slices.Index(args, "--")
		if i < 3 {
			return 2
		}
		name, opts, penv, op := args[2], args[3:i], args[i+1:], args[1]
		switch op {
		case "one":
			return (&contextProjector{env: l.env}).prepareAndProject(name, opts, penv, l.session.contextProjection())
		case "pair": // the GH-433 reference: save, then project, as two steps
			op = "prepare-launch"
		}
		var saved string
		var code int
		if op == "model-settings" {
			saved, code = l.env.profiles.storeModelSettings(name, os.Stderr)
		} else { // "prepare-launch" is a save; the store itself refuses any other op
			saved, code = l.env.profiles.runStore(l.env.profiles.storeArgs(op, name, ""), os.Stderr)
		}
		if code != 0 {
			return 10
		}
		return (&contextProjector{env: l.env}).projectSettings(name, saved, opts, penv, l.session.routes.providerSnapshot().usageHook)
	},
	"--adapter-start": func(l *launchController, args []string) int { // <profile> [model]
		a := pad(args[1:], 2)
		return rc(l.session.routes.adapterStart(a[0], a[1]))
	},
	"--invariant": func(l *launchController, args []string) int { // <profile> [pct] [max-output] [no-1m] [budget] [pct-in-env]
		a := pad(args[1:], 6)
		if a[5] == "" {
			a[5] = "1"
		}
		(&contextProjector{env: l.env}).reportInvariant(a[0], (&contextProjector{env: l.env}).diagnostics(a[0], a[5] == "1", a[1], a[2], a[3] != "", a[4], "", "", false, "", nil))
		return 0
	},
	"--launch-window": func(l *launchController, args []string) int { // <profile> [model]
		a := pad(args[1:], 2)
		fields, _ := (windowReader{env: l.env}).launchWindow(a[0], a[1], false)
		fmt.Println(strings.Join(fields, "\t"))
		return 0
	},
	"--fold": func(l *launchController, args []string) int { // <profile>: prints "fold" when one ran
		if (profileSetup{env: l.env}).foldSettings(args[1]) {
			fmt.Println("fold")
		}
		return 0
	},
	"--hazard-set": func(l *launchController, args []string) int { // <profile> <budget> <ceiling> <settings> -- [penv...]
		i := slices.Index(args, "--")
		if i < 5 {
			return 2
		}
		if rows := (&contextProjector{env: l.env}).hazardSet(args[1], args[2], args[3], args[4], args[i+1:]); len(rows) > 0 {
			fmt.Println(strings.Join(rows, "\n"))
		}
		return 0
	},
	"--model-window": func(l *launchController, args []string) int { // <profile> <model>
		a := pad(args[1:], 2)
		rec := (windowReader{env: l.env}).modelWindow(a[0], a[1])
		if rec.Window == 0 {
			return 1
		}
		b, _ := json.Marshal(struct {
			Window   int64  `json:"window"`
			SendID   string `json:"send_id"`
			Source   string `json:"source"`
			Unprobed bool   `json:"unprobed,omitempty"`
			Budget   int64  `json:"budget,omitempty"`
		}{rec.Window, rec.SendID, rec.Source, rec.Unprobed, rec.Budget})
		fmt.Println(string(b))
		return 0
	},
	"--prelaunch": func(l *launchController, args []string) int {
		prelaunch(l.session.routes.prepCtx(), l.env, args[1])
		return 0
	},
	"--remove-profile": func(l *launchController, args []string) int {
		return rc((&verbCLI{env: l.env}).removeProfileDir(args[1]))
	},
	// <id> <dst>: rc 1 when nothing was carried
	"--carry-session": func(l *launchController, args []string) int {
		if err := l.env.history().carrySessionFor(args[1], args[2], true); err != nil {
			l.env.err(fmt.Sprintf("could not carry session %s: %v", args[1], err))
			return 1
		}
		return 0
	},
	"--models-json": func(l *launchController, args []string) int { // <profile> [base] [key]: the /v1/models listing
		out, ok := (&contextProjector{env: l.env}).modelsJSON(args[1], args[2:]...)
		if ok {
			fmt.Println(out)
		}
		return rc(ok)
	},
	// <word>: rc 0 when the installed claude names it
	"--profile-ok": func(l *launchController, args []string) int { return rc(store.ProfileOK(l.env.profileDirs, args[1])) },
	// <op> <profile> [key]: the store's text; the change and materialize argv come
	// from _CCM_CONFIG_{MODEL,EFFORT,SNAPSHOT,TYPE,ENDPOINT,CREDENTIAL} and _CCM_MATERIALIZE
	"--config-store": func(l *launchController, args []string) int {
		a := l.env.profiles.storeArgs(args[1], args[2], pad(args[3:], 1)[0])
		if m := os.Getenv("_CCM_MATERIALIZE"); m != "" {
			a.Materialize = strings.Split(m, "\n")
		}
		a.Change = store.StoreChange{Model: os.Getenv("_CCM_CONFIG_MODEL"), Effort: os.Getenv("_CCM_CONFIG_EFFORT"),
			Snapshot: os.Getenv("_CCM_CONFIG_SNAPSHOT"), Type: os.Getenv("_CCM_CONFIG_TYPE"),
			Endpoint: os.Getenv("_CCM_CONFIG_ENDPOINT"), Credential: os.Getenv("_CCM_CONFIG_CREDENTIAL")}
		out, rc := store.ConfigStore(a, os.Stderr)
		fmt.Print(out)
		return rc
	},
	"--listing-has-unsized": func(l *launchController, args []string) int {
		return rc(store.ListingHasUnsized(l.env.conf(args[1]), args[2]))
	}, // <profile> <listing json>
	"--claude-subcommand": func(l *launchController, args []string) int { return rc(l.env.claudeArgs.isClaudeSubcommand(args[1])) },
	"--listing": func(l *launchController, args []string) int { // <base> <key> [<base> <key>...]: one launch's memo
		for i := 1; i+1 < len(args); i += 2 {
			body, ok := l.session.routes.listing(args[i], args[i+1])
			if !ok {
				return 1
			}
			fmt.Println(body)
		}
		return 0
	},
	"--resume-model": func(l *launchController, args []string) int { // <session id>: the model it last ran
		m, ok := l.env.history().resumeModel(args[1])
		if ok {
			fmt.Println(m)
		}
		return rc(ok)
	},
	"--probe-nudge": func(l *launchController, args []string) int {
		(&contextProjector{env: l.env}).probeNudge(args[1])
		return 0
	},
	"--log": func(l *launchController, args []string) int { l.env.log(strings.Join(args[1:], " ")); return 0 },
}

// stageOperands is each stage's least argv, its own name included, and the rest of
// its usage line. A stage called short refuses with that line instead of indexing
// past its argv (#162).
var stageOperands = map[string]struct {
	min   int
	usage string
}{
	"--run-claude":          {1, "[env...] -- [claude args...]"},
	"--project-picker":      {3, "<profile> <base> <key> [own] [tag] [launch]"},
	"--project":             {3, "<one|pair|model-settings> <profile> [opts...] -- [penv...]"},
	"--adapter-start":       {1, "<profile> [model]"},
	"--invariant":           {1, "<profile> [pct] [max-output] [no-1m] [budget] [pct-in-env]"},
	"--launch-window":       {1, "<profile> [model]"},
	"--fold":                {1, "<profile>"},
	"--hazard-set":          {5, "<profile> <budget> <ceiling> <settings> -- [penv...]"},
	"--model-window":        {2, "<profile> <model>"},
	"--prelaunch":           {1, "<profile>"},
	"--remove-profile":      {1, "<profile>"},
	"--carry-session":       {2, "<id> <dst>"},
	"--models-json":         {1, "<profile> [base] [key]"},
	"--profile-ok":          {1, "<profile>"},
	"--config-store":        {2, "<op> <profile> [key]"},
	"--listing-has-unsized": {2, "<profile> <listing json>"},
	"--claude-subcommand":   {1, "<word>"},
	"--listing":             {0, "[<base> <key>...]"},
	"--resume-model":        {1, "<session id>"},
	"--probe-nudge":         {1, "<profile>"},
	"--log":                 {0, "[message...]"},
}

// stageShort is the usage line for a stage invoked without its operands.
func stageShort(args []string) (string, bool) {
	op := stageOperands[args[0]]
	if len(args)-1 >= op.min {
		return "", false
	}
	return strings.TrimSpace("usage: ccmorph --internal launch " + args[0] + " " + op.usage), true
}

func dispatchLaunchStage(l *launchController, args []string, ticket *budget.TicketBudget) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	stage, ok := stages[args[0]]
	if !ok {
		return 0, false
	}
	if ticket.Metered() {
		l.env.err("a metered launch requires a full session; use ccmorph run <profile>")
		return 1, true
	}
	if usage, short := stageShort(args); short {
		fmt.Fprintln(os.Stderr, usage)
		return 2, true
	}
	return stage(l, args), true
}
