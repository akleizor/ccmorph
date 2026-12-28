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
	selection := probeSelection{opts: ctxwindow.DefaultOptions()}
	if len(args) > 0 && interactive(args[0]) {
		p, ok := flow.l.verbs().menuProfile()
		if !ok {
			return 1
		}
		selection.profiles, args = append(selection.profiles, p), args[1:]
	} else if len(args) > 0 && !strings.HasPrefix(args[0], "--") {
		if strings.HasPrefix(args[0], "-") {
			return flow.l.verbs().badName("models probe", args[0])
		}
		selection.profiles, args = append(selection.profiles, args[0]), args[1:]
	}
	if done, code := parseProbeOptions(flow.l, args, &selection); done {
		return code
	}
	profiles, models, opts := selection.profiles, selection.models, selection.opts
	for _, p := range profiles {
		if !flow.l.verbs().judgeProfile(p, "models probe") || flow.noModelList(p) {
			return 1
		}
	}
	opts.Only = make(map[string]bool, len(models))
	for _, model := range models {
		if model == "" || interactive(model) {
			if len(profiles) == 0 {
				return probeUsageError(flow.l, "--model -i needs a profile: ccmorph models probe <profile> --model -i")
			}
			picked, ok := flow.l.verbs().pickValue("model", profiles[len(profiles)-1])
			if !ok {
				return 1
			}
			model = picked
		}
		opts.Only[model] = true
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	restore := holdEnv(append(flow.l.handoff(), "CCMORPH_STATE_DIR="+flow.l.dir), []string{"MODEL_WINDOW_PROFILE_CONF"})
	defer restore()
	result := ctxwindow.ProbeAll(ctx, profiles, opts)
	return result.Finish(ctx, selection.checkOnly, os.Stdout, os.Stderr)
}

type probeSelection struct {
	profiles, models []string
	opts             ctxwindow.Options
	checkOnly        bool
}

func probeUsageError(l *launcher, msg string) int {
	fmt.Fprintln(os.Stderr, "usage: "+usageLine("models probe"))
	fmt.Fprintln(os.Stderr, "Options and what they do: ccmorph models probe --help")
	l.err("models probe: error: " + msg)
	return 2
}

// parseProbeOptions stops at help or the first invalid argument, before any
// profile or model validation.
func parseProbeOptions(l *launcher, args []string, selection *probeSelection) (done bool, code int) {
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		name, value, inline := strings.Cut(arg, "=")
		matches := argparse.Matches(name, probeOptions)
		if !strings.HasPrefix(name, "--") || len(matches) == 0 || name == "--" {
			return true, probeUsageError(l, "unrecognized arguments: "+arg)
		}
		if len(matches) > 1 {
			return true, probeUsageError(l, fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(matches, ", ")))
		}
		name = matches[0]
		switch name {
		case "--declared-only", "--check", "--help":
			if inline {
				return true, probeUsageError(l, fmt.Sprintf("argument %s: ignored explicit argument '%s'", name, value))
			}
			if name == "--check" {
				selection.checkOnly = true
			}
			if name == "--help" {
				return true, l.verbs().usage("models probe")
			}
			continue
		}
		if !inline {
			value, args, code = probeOptionValue(l, name, args)
			if code != 0 {
				return true, code
			}
		}
		if code := setProbeOption(l, selection, name, value); code != 0 {
			return true, code
		}
	}
	return false, 0
}

func probeOptionValue(l *launcher, name string, args []string) (string, []string, int) {
	if name == "--model" && len(args) == 0 {
		return "-i", args, 0
	}
	// A single-dash profile spelling gets the same name error as
	// the positional form. A following long option is not a value.
	if name == "--profile" && len(args) > 0 && strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "--") {
		return "", nil, l.verbs().badName("models probe", args[0])
	}
	if len(args) == 0 || argparse.OptionLike(args[0]) && !(name == "--model" && interactive(args[0])) {
		return "", nil, probeUsageError(l, "argument "+name+": expected one argument")
	}
	return args[0], args[1:], 0
}

func setProbeOption(l *launcher, selection *probeSelection, name, value string) int {
	switch name {
	case "--profile":
		selection.profiles = append(selection.profiles, value)
	case "--model":
		selection.models = append(selection.models, value)
	case "--deadline", "--probe-timeout":
		seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return probeUsageError(l, fmt.Sprintf("argument %s: invalid positive_float value: '%s'", name, value))
		}
		if !(seconds > 0 && seconds < float64(math.MaxInt64)/float64(time.Second)) {
			return probeUsageError(l, "argument "+name+": must be finite and > 0")
		}
		if name == "--deadline" {
			selection.opts.Deadline = seconds
		} else {
			selection.opts.ProbeTimeout = seconds
		}
	}
	return 0
}
