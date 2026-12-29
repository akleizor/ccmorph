package cli

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/argparse"
)

var probeOptions = []string{"--profile", "--model", "--check", "--deadline", "--probe-timeout", "--declared-only", "--help"}

// probeVerb selects profiles and models before opening any routes. Discovery
// reads only gateway metadata and the catalogue; launch validation is separate.
func (flow *contextProjector) probeVerb(args []string) int {
	p := probeCLI{env: flow.env}
	selection := probeSelection{opts: ctxwindow.DefaultOptions()}
	profiles, args, code, ok := p.initialProfile(args)
	if !ok {
		return code
	}
	selection.profiles = profiles
	if done, code := p.parseOptions(args, &selection); done {
		return code
	}
	profiles, models, opts := selection.profiles, selection.models, selection.opts
	for _, prof := range profiles {
		if !flow.env.judgeProfile(prof, "models probe") || flow.noModelList(prof) {
			return 1
		}
	}
	only, code, ok := p.resolveModels(profiles, models)
	if !ok {
		return code
	}
	opts.Only = only
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	restore := holdEnv(append(flow.env.handoff(), "CCMORPH_STATE_DIR="+flow.env.dir), []string{"MODEL_WINDOW_PROFILE_CONF"})
	defer restore()
	result := ctxwindow.ProbeAll(ctx, profiles, opts)
	return result.Finish(ctx, selection.checkOnly, os.Stdout, os.Stderr)
}

// probeCLI parses and validates `ccmorph models probe` options.
type probeCLI struct{ env *runtimeEnv }

func (p probeCLI) initialProfile(args []string) ([]string, []string, int, bool) {
	l := p.env
	if len(args) == 0 {
		return nil, args, 0, true
	}
	if interactive(args[0]) {
		picked, ok := (&configFlow{env: l}).menuProfile()
		if !ok {
			return nil, nil, 1, false
		}
		return []string{picked}, args[1:], 0, true
	}
	if !strings.HasPrefix(args[0], "--") {
		if strings.HasPrefix(args[0], "-") {
			return nil, nil, l.badName("models probe", args[0]), false
		}
		return []string{args[0]}, args[1:], 0, true
	}
	return nil, args, 0, true
}

func (p probeCLI) resolveModels(profiles, models []string) (map[string]bool, int, bool) {
	l := p.env
	only := make(map[string]bool, len(models))
	for _, model := range models {
		if model == "" || interactive(model) {
			if len(profiles) == 0 {
				return nil, p.usageError("--model -i needs a profile: ccmorph models probe <profile> --model -i"), false
			}
			picked, ok := (&configFlow{env: l}).pickValue("model", profiles[len(profiles)-1])
			if !ok {
				return nil, 1, false
			}
			model = picked
		}
		only[model] = true
	}
	return only, 0, true
}

type probeSelection struct {
	profiles, models []string
	opts             ctxwindow.Options
	checkOnly        bool
}

func (p probeCLI) usageError(msg string) int {
	fmt.Fprintln(os.Stderr, "usage: "+usageLine("models probe"))
	fmt.Fprintln(os.Stderr, "Options and what they do: ccmorph models probe --help")
	p.env.err("models probe: error: " + msg)
	return 2
}

// parseOptions stops at help or the first invalid argument, before any
// profile or model validation.
func (p probeCLI) parseOptions(args []string, selection *probeSelection) (done bool, code int) {
	l := p.env
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		name, value, inline := strings.Cut(arg, "=")
		matches := argparse.Matches(name, probeOptions)
		if !strings.HasPrefix(name, "--") || len(matches) == 0 || name == "--" {
			return true, p.usageError("unrecognized arguments: " + arg)
		}
		if len(matches) > 1 {
			return true, p.usageError(fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(matches, ", ")))
		}
		name = matches[0]
		switch name {
		case "--declared-only", "--check", "--help":
			if inline {
				return true, p.usageError(fmt.Sprintf("argument %s: ignored explicit argument '%s'", name, value))
			}
			if name == "--check" {
				selection.checkOnly = true
			}
			if name == "--help" {
				return true, (&verbCLI{env: l}).usage("models probe")
			}
			continue
		}
		if !inline {
			value, args, code = p.optionValue(name, args)
			if code != 0 {
				return true, code
			}
		}
		if code := p.setOption(selection, name, value); code != 0 {
			return true, code
		}
	}
	return false, 0
}

func (p probeCLI) optionValue(name string, args []string) (string, []string, int) {
	l := p.env
	if name == "--model" && len(args) == 0 {
		return "-i", args, 0
	}
	// A single-dash profile spelling gets the same name error as
	// the positional form. A following long option is not a value.
	if name == "--profile" && len(args) > 0 && strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "--") {
		return "", nil, l.badName("models probe", args[0])
	}
	if len(args) == 0 || argparse.OptionLike(args[0]) && !(name == "--model" && interactive(args[0])) {
		return "", nil, p.usageError("argument " + name + ": expected one argument")
	}
	return args[0], args[1:], 0
}

func (p probeCLI) setOption(selection *probeSelection, name, value string) int {
	switch name {
	case "--profile":
		selection.profiles = append(selection.profiles, value)
	case "--model":
		selection.models = append(selection.models, value)
	case "--deadline", "--probe-timeout":
		seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return p.usageError(fmt.Sprintf("argument %s: invalid positive_float value: '%s'", name, value))
		}
		if !(seconds > 0 && seconds < float64(math.MaxInt64)/float64(time.Second)) {
			return p.usageError("argument " + name + ": must be finite and > 0")
		}
		if name == "--deadline" {
			selection.opts.Deadline = seconds
		} else {
			selection.opts.ProbeTimeout = seconds
		}
	}
	return 0
}
