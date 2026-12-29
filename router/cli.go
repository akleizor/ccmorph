package router

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util"
)

const Usage = "ccmorph router [on|off|set|status|task|dispatch|hook]"
const SetHelp = `usage: ccmorph router set <profile> [--class free|subscription|budget|api|auto] [--reserved|--no-reserved]
       ccmorph router set [--classifier PROFILE[:MODEL]|off] [--benchmarks-file PATH] [--benchmarks-url URL] [--ruler KEY=MODEL]`
const TaskHelp = `usage: ccmorph router dispatch [--dry-run] [flags] [brief] [-- worker flags]
       ccmorph router task [flags] [brief]
Read the brief from words or stdin. task and --dry-run never run a worker.
  --domain D --tier small|mid|top --lang L --effort E --ruler M
  --profile P --model M --family F   constrain selection, not policy
  --refresh --no-decider --json --explain
  --cwd DIR --id ID --budget USD    worker directory, task tag and spend cap
  -- --mcp-config FILE              attach servers to the isolated worker`

func (rt routerRuntime) status(c Config, refresh, jsonOut bool, out io.Writer) error {
	r := Request{domain: "writing", effort: "medium", mode: requestMode{preview: true, refresh: refresh, noJudge: true}}
	s, err := rt.inventoryContext(context.Background(), c, r, time.Now())
	if err != nil {
		return err
	}
	r.snap = s
	d, _ := Decide(c, r)
	if jsonOut {
		return json.NewEncoder(out).Encode(object{"enabled": c.Enabled, "routes": s.routes, "pick": d.Pick, "notes": s.notes})
	}
	state, word := "off", "if enabled"
	if c.Enabled {
		state, word = "on", "now"
	}
	fmt.Fprintf(out, "Router %s (%s)\n", state, ConfigPath())
	for _, note := range s.notes {
		fmt.Fprintln(out, note)
	}
	if len(s.routes) == 0 {
		return nil
	}
	last := ""
	for _, o := range s.routes {
		if last == o.Profile {
			continue
		}
		last = o.Profile
		p := c.Profiles[last]
		mark := ""
		switch {
		case p.Disabled:
			mark = "disabled"
		case p.Reserved:
			mark = "reserved"
		case s.state[last].Until > s.now:
			mark = "unavailable"
		}
		o.Model = "" // Show the tightest profile window across models.
		pace(&o, s.entries[last], s.now)
		fmt.Fprintf(out, "  %-14s %-12s R %.2f (%s) · λ %.2f %s\n", last, o.Class, o.Runway, cmp.Or(o.Window, "not quota-paced"), o.Lambda, mark)
	}
	pick := "none — no matching profile"
	if d.Pick != nil {
		pick = d.Pick.Profile + " · " + d.Pick.Model
	}
	fmt.Fprintf(out, "  picks in order: configured model order, expected cost, runway, capability, warm cache.\n  first pick %s (writing, no decider): %s\n", word, pick)
	fmt.Fprintln(out, `legend: free (no plan), subscription (a paid plan), budget (a monthly cap) or api (a key billed per call).
  Runway R is (1-used)/(1-elapsed). R >= 1 means behind pace (λ = 0, free to burn).
  Costs within max($0.01, 5%) tie and pick the largest runway R first among behind-pace plans.
  Actual picks also depend on the task and session. Free and API are not quota-paced.
  reserved keeps it for you alone, disabled is off, unavailable is in a backoff.`)
	return nil
}
func section(m object, key string) object {
	sub, _ := m[key].(object)
	if sub == nil {
		sub = object{}
		m[key] = sub
	}
	return sub
}
func configure(verb, name string, flags map[string]string) error {
	if verb != "set" && name == "" {
		return SetEnabled(verb == "on")
	}
	return update(ConfigPath(), func(m object) error {
		var p object
		if name != "" {
			if _, err := fields(name); err != nil {
				return err
			}
			p = section(section(m, "profiles"), name)
		}
		if verb != "set" {
			p["disabled"] = verb == "off"
			if verb == "on" {
				delete(p, "reserved")
			}
			return nil
		}
		if len(flags) == 0 {
			return fmt.Errorf("set needs an option")
		}
		for k, v := range flags {
			if err := applyConfigFlag(m, p, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

func applyConfigFlag(m, p object, k, v string) error {
	switch k {
	case "--reserved", "--no-reserved", "--class":
		if p == nil {
			return fmt.Errorf("%s needs a profile", k)
		}
		if k != "--class" {
			p["reserved"] = k == "--reserved"
		} else if v == "auto" {
			delete(p, "class")
		} else if slices.Contains([]string{"api", "free", "subscription", "budget"}, v) {
			p["class"] = v
		} else {
			return fmt.Errorf("invalid class %s", v)
		}
	case "--classifier":
		if v == "off" {
			delete(m, "classifier")
			return nil
		}
		n, model, _ := strings.Cut(v, ":")
		if f, err := fields(n); err != nil || f["type"] != "apikey" {
			return fmt.Errorf("expected API-key classifier profile")
		}
		m["classifier"] = judge{Profile: n, Model: model}
	case "--benchmarks-file", "--benchmarks-url":
		m[strings.ReplaceAll(k[2:], "-", "_")] = v
	default:
		section(m, "rulers")[k[8:]] = v
	}
	return nil
}

func unexpectedArg(v string) string {
	if strings.HasPrefix(v, "-") {
		return "unknown option '" + v + "'"
	}
	return "unexpected argument '" + v + "'"
}

func isRouterBoolFlag(verb, k string, task bool) bool {
	return (task || verb == "status") && (k == "--refresh" || k == "--json") ||
		task && (k == "--dry-run" || k == "--no-decider" || k == "--explain") ||
		verb == "set" && (k == "--reserved" || k == "--no-reserved")
}

func isRouterValFlag(verb, k string, task bool, vals map[string]*string) bool {
	return task && vals[k] != nil ||
		verb == "set" && slices.Contains([]string{"--class", "--classifier", "--benchmarks-url", "--benchmarks-file", "--ruler"}, k)
}

func parseMainArgs(verb string, args []string) (job, map[string]string, string) {
	var j job
	task := verb == "task" || verb == "dispatch"
	j.req.mode.preview = verb == "task"
	flags := map[string]string{}
	var words []string
	var vals map[string]*string
	if task {
		vals = map[string]*string{"--domain": &j.req.domain, "--tier": &j.req.tier, "--lang": &j.req.lang, "--effort": &j.req.effort, "--ruler": &j.req.ruler,
			"--profile": &j.req.profile, "--model": &j.req.model, "--family": &j.req.family, "--cwd": &j.cwd, "--id": &j.id, "--budget": &j.budget}
	}
	for len(args) > 0 {
		k := args[0]
		args = args[1:]
		switch {
		case k == "--" && verb == "dispatch":
			j.args, args = args, nil
		case !strings.HasPrefix(k, "-"):
			if !task && (len(words) > 0 || !slices.Contains([]string{"set", "on", "off"}, verb)) {
				return j, flags, unexpectedArg(k)
			}
			words = append(words, k)
		case isRouterBoolFlag(verb, k, task):
			flags[k] = "yes"
		case isRouterValFlag(verb, k, task, vals):
			if len(args) == 0 {
				return j, flags, k + " needs a value"
			}
			v := args[0]
			if args = args[1:]; strings.HasPrefix(v, "-") {
				return j, flags, k + " needs a value, not the option '" + v + "'"
			}
			if msg := assignRouterValue(vals[k], flags, k, v); msg != "" {
				return j, flags, msg
			}
		default:
			return j, flags, unexpectedArg(k)
		}
	}
	j.req.prompt = strings.Join(words, " ")
	j.req.mode.refresh, j.req.mode.noJudge = flags["--refresh"] != "", flags["--no-decider"] != ""
	return j, flags, ""
}

func assignRouterValue(dst *string, flags map[string]string, k, v string) string {
	if dst != nil {
		*dst = v
		return ""
	}
	if k == "--ruler" {
		id, model, ok := strings.Cut(v, "=")
		if !ok {
			return "expected KEY=MODEL"
		}
		flags["--ruler="+id] = model
		return ""
	}
	flags[k] = v
	return ""
}

func readStdinPrompt(stdin io.Reader) (string, error) {
	if f, ok := stdin.(*os.File); ok && util.IsTerminal(int(f.Fd())) {
		stdin = strings.NewReader("")
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (rt routerRuntime) runPreview(verb string, c Config, j job, jsonOut, explain bool, stdout, stderr io.Writer) int {
	if verb == "dispatch" {
		if _, _, _, _, _, err := prepareJob(j); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	d, err := rt.resolve(context.Background(), c, &j.req)
	if jsonOut {
		_ = json.NewEncoder(stdout).Encode(d)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 3
	}
	if !jsonOut {
		o := d.Pick
		fmt.Fprintf(stdout, "→ %s · %s · effort %s · %s · %s · λ %.2f (%s)\n", o.Profile, o.Model, o.Effort, strings.TrimSuffix(j.req.domain+"/"+j.req.tier, "/"), o.Class, o.Lambda, cmp.Or(o.Window, o.Class))
		if explain {
			for _, a := range d.Shortlist {
				fmt.Fprintf(stdout, "  %s · %s · λ %.2f (%s) · $%.4f\n", a.Profile, a.Model, a.Lambda, cmp.Or(a.Window, a.Class), a.Cost)
			}
			for _, reason := range d.Dropped {
				fmt.Fprintln(stdout, "dropped:", reason)
			}
		}
	}
	return 0
}

func (rt routerRuntime) runTaskVerb(verb string, c Config, j job, flags map[string]string, stdin io.Reader, stdout, stderr io.Writer, bad func(string) int, fail func(error) int) int {
	if j.req.prompt == "" {
		p, err := readStdinPrompt(stdin)
		if err != nil {
			return fail(err)
		}
		j.req.prompt = p
	}
	if j.req.prompt == "" {
		return bad(verb + " needs a task: give it as words or on stdin")
	}
	if err := directive(&j.req); err != nil {
		return bad(err.Error())
	}
	j.req.mode.preview = j.req.mode.preview || flags["--dry-run"] != ""
	if !j.req.mode.preview {
		return rt.dispatch(c, j, stdout, stderr)
	}
	return rt.runPreview(verb, c, j, flags["--json"] != "", flags["--explain"] != "", stdout, stderr)
}

// Main runs a router command. A nil quotaInput restricts quota reads to the cache.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer, quotaInput func([]string) string) int {
	return newRouterRuntime(quotaInput).main(args, stdin, stdout, stderr)
}

func (rt routerRuntime) main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	bad := func(msg string) int {
		fmt.Fprintf(stderr, "ccmorph: router: %s\nusage: %s\n", msg, Usage)
		return 2
	}
	fail := func(err error) int {
		if err == nil {
			return 0
		}
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 1
	}
	verb := "status"
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	if verb == "hook" && len(args) == 1 && slices.Contains([]string{"pre", "post", "fail", "stop", "stopfailure"}, args[0]) {
		return fail(rt.hook(args[0], stdin, stdout))
	}
	j, flags, badMsg := parseMainArgs(verb, args)
	if badMsg != "" {
		return bad(badMsg)
	}
	if verb == "on" || verb == "off" || verb == "set" {
		if err := configure(verb, j.req.prompt, flags); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Router %s. %s\n", verb, j.req.prompt)
		return 0
	}
	c, err := LoadConfig()
	if err != nil {
		return fail(err)
	}
	if verb == "status" {
		return fail(rt.status(c, j.req.mode.refresh, flags["--json"] != "", stdout))
	}
	if verb != "task" && verb != "dispatch" {
		return bad(unexpectedArg(verb))
	}
	return rt.runTaskVerb(verb, c, j, flags, stdin, stdout, stderr, bad, fail)
}
