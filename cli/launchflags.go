package cli

import (
	"errors"
	"strings"
)

// launchFlags is what the launch needs from Claude Code's own argv: model (an
// explicit --model), UserModel, SkipModel, AskMissingModel, Resume, Interactive,
// Relay (permission/isolation flags forwarded across hops), Effort (an explicit
// --effort, UserEffort its bare presence), UserPermission (caller explicitly
// passed --dangerously-skip-permissions, --permission-mode, or --restricted),
// Minimal (caller explicitly passed --bare or --safe-mode), UserAutoCompact
// (caller explicitly passed --autocompact), Background (caller explicitly
// passed --bg or --background), FallbackModels (comma-separated entries from
// --fallback-model), Resuming (any spelling that resumes a conversation instead
// of starting one) and Drop (the 1-based indexes of `--model -i` pairs to
// remove, highest first).
type launchFlags struct {
	Model, Resume, Effort                              string
	UserModel, SkipModel, AskMissingModel, Interactive bool
	UserEffort, UserPermission, Resuming               bool
	Minimal, UserAutoCompact, Background               bool
	FallbackModels                                     []string
	Relay                                              []string
	Drop                                               []int
}

// launchStep is one step of the launch flag grammar: the spelling the launch
// parses itself ("" when the token is a positional or an option only the arity
// table knows), the value the step owns — carried inside the token (inside) or
// the token after it — and how many tokens the step covers. No step owns the
// `--` separator: it ends the scan and the tokens after it are positionals
// (#405).
type launchStep struct {
	opt, value string
	inside     bool
	wide       int
}

// stepLaunch is the launch flag grammar's one walk, the reader behind every
// launch-side scan of Claude Code's argv (#490): what the token at argv[at] is
// and how far the step reaches. The spellings the launch parses itself carry
// their own rule; every other option follows the arity table (spelling to flag,
// value or optional), so a value that looks like a flag (`--system-prompt
// --continue`) is never read as one (#334).
func stepLaunch(argv []string, arity map[string]string, at int) launchStep {
	a := argv[at]
	next, hasNext := "", at+1 < len(argv)
	if hasNext {
		next = argv[at+1]
	}
	switch {
	case a == "--":
		return launchStep{opt: "--", wide: 1}
	case a == "--model" || a == "--effort" || a == "--permission-mode" || a == "--autocompact" || a == "--fallback-model":
		// #356: the value is the person's own decision, so anything that is
		// neither empty nor the separator is the value, flag-shaped or not.
		if hasNext && next != "" && next != "--" {
			return launchStep{opt: a, value: next, wide: 2}
		}
		return launchStep{opt: a, wide: 1}
	case strings.HasPrefix(a, "--model=") || strings.HasPrefix(a, "--effort=") || strings.HasPrefix(a, "--permission-mode=") ||
		strings.HasPrefix(a, "--autocompact=") || strings.HasPrefix(a, "--fallback-model=") ||
		strings.HasPrefix(a, "--resume=") || strings.HasPrefix(a, "--from-pr=") || strings.HasPrefix(a, "--print="):
		opt, value, _ := strings.Cut(a, "=")
		return launchStep{opt: opt, value: value, inside: true, wide: 1}
	case a == "-r" || a == "--resume":
		// An optional value never takes a flag-shaped token.
		if hasNext && next != "" && !strings.HasPrefix(next, "-") {
			return launchStep{opt: a, value: next, wide: 2}
		}
		return launchStep{opt: a, wide: 1}
	case a == "--dangerously-skip-permissions" || a == "--allow-dangerously-skip-permissions" ||
		a == "--restricted" || a == "--bare" || a == "--safe-mode" ||
		a == "-c" || a == "--continue" || a == "--from-pr" ||
		a == "-p" || a == "--print" || a == "-h" || a == "--help" || a == "-v" || a == "--version" ||
		a == "--bg" || a == "--background":
		return launchStep{opt: a, wide: 1}
	case len(a) > 1 && a[0] == '-':
		if optionStep(arity, a, next, hasNext) == 2 {
			return launchStep{wide: 2}
		}
	}
	return launchStep{wide: 1}
}

// parseLaunchFlags reads argv with the launch flag grammar (stepLaunch): the
// spellings the launch parses itself plus the option arity table. Every option
// steps over the value it owns, so a value that looks like a flag
// (`--system-prompt --continue`) is never read as one (#334).
func parseLaunchFlags(routed bool, argv []string, arity map[string]string) (launchFlags, error) {
	f := launchFlags{AskMissingModel: true}
	var drop []int
	for i := 0; i < len(argv); i++ {
		s := stepLaunch(argv, arity, i)
		switch {
		case s.opt == "--":
			f.AskMissingModel = false
			i = len(argv)
		case s.opt == "--model":
			// The = spelling carries its value inside the token, empty or not;
			// the bare spelling has none to carry.
			if s.inside {
				f.Model = s.value
			}
			if s.value == "" {
				return f, errors.New("--model requires a value")
			}
			// `--model -i` is the interactive pick of a model: the pair leaves
			// the argv (Drop names the --model) and the picker asks.
			if !s.inside && (s.value == "-i" || s.value == "--interactive") {
				f.Interactive = true
				drop = append(drop, i+1)
				break
			}
			f.Model, f.UserModel, f.SkipModel = s.value, true, true
		case s.opt == "--effort":
			// #356: an effort the person typed decides over any saved default.
			// A bare --effort stays on the argv for Claude Code to judge — its
			// levels are its enum, not ccmorph's to validate here.
			f.UserEffort = true
			if s.value != "" || s.inside {
				f.Effort = s.value
			}
		case s.opt == "--dangerously-skip-permissions" || s.opt == "--restricted":
			// Process launch state Claude Code does not restore from a resumed transcript;
			// --restricted refuses bypassPermissions so resume must never inject one.
			f.UserPermission = true
			f.Relay = append(f.Relay, s.opt)
		case s.opt == "--allow-dangerously-skip-permissions":
			f.Relay = append(f.Relay, s.opt)
		case s.opt == "--permission-mode":
			f.UserPermission = true
			if s.inside {
				f.Relay = append(f.Relay, s.opt+"="+s.value)
			} else if s.value != "" {
				f.Relay = append(f.Relay, s.opt, s.value)
			}
		case s.opt == "--bare" || s.opt == "--safe-mode":
			f.Minimal = true
		case s.opt == "--autocompact":
			f.UserAutoCompact = true
		case s.opt == "--fallback-model":
			for _, part := range strings.Split(s.value, ",") {
				if m := strings.TrimSpace(part); m != "" {
					f.FallbackModels = append(f.FallbackModels, m)
				}
			}
		case s.opt == "-r" || s.opt == "--resume":
			f.AskMissingModel, f.Resuming = false, true
			// The = spelling carries its value inside the token, empty or not:
			// the last selector wins, so a final --resume= clears the session
			// named before it (a routed launch reads Resume to pick its model).
			if s.value != "" || s.inside {
				f.Resume = s.value
			}
			// Claude Code cannot restore a routed model on resume, so a routed
			// profile keeps forcing it.
			f.SkipModel = f.SkipModel || !routed
		case s.opt == "-c" || s.opt == "--continue" || (s.opt == "--from-pr" && !s.inside):
			f.AskMissingModel, f.Resuming = false, true
			f.SkipModel = f.SkipModel || !routed
		case s.opt == "--from-pr":
			// Its = spelling marks the launch resuming without forcing the
			// model (pinned by TestLaunchFlags).
			f.AskMissingModel, f.Resuming = false, true
		case s.opt == "--bg" || s.opt == "--background":
			f.AskMissingModel, f.Background = false, true
		case s.opt == "-p" || s.opt == "--print" || s.opt == "-h" || s.opt == "--help" ||
			s.opt == "-v" || s.opt == "--version":
			f.AskMissingModel = false
		}
		i += s.wide - 1
	}
	for j := len(drop) - 1; j >= 0; j-- {
		f.Drop = append(f.Drop, drop[j])
	}
	return f, nil
}

// needsClaudeArity reports whether argv contains any option outside
// stepLaunch's built-in grammar, so launch only asks `claude --help` for an
// option-arity table when an unknown option actually appears.
func needsClaudeArity(argv []string) bool {
	for i := 0; i < len(argv); {
		s := stepLaunch(argv, nil, i)
		if s.opt == "--" {
			return false
		}
		if s.opt == "" && len(argv[i]) > 1 && argv[i][0] == '-' {
			return true
		}
		i += s.wide
	}
	return false
}

// opensNoSession reports an argv whose own options make Claude Code print and
// exit — its version or help — instead of opening a session: the exemption the
// native key check grants a launch with no session to kill (#255). The walk is
// stepLaunch's: every option steps over the value it owns, so a flag-shaped
// value (`--system-prompt --version`) is a value, never a version request
// (#334). A nil arity table covers the spellings the launch parses itself.
func opensNoSession(argv []string, arity map[string]string) bool {
	for i := 0; i < len(argv); i++ {
		s := stepLaunch(argv, arity, i)
		switch {
		case s.opt == "--":
			return false
		case s.opt == "-h" || s.opt == "--help" || s.opt == "-v" || s.opt == "--version":
			return true
		}
		i += s.wide - 1
	}
	return false
}

// optionStep is how many tokens a native option owns: 0 unknown, 1 itself, 2 with
// its value. A --spelling=value carries its value inside the token, and the `--`
// separator is never a value — it ends the scan (#405).
func optionStep(arity map[string]string, opt, next string, hasNext bool) int {
	name, embedded := opt, false
	if strings.HasPrefix(opt, "--") {
		if k, _, ok := strings.Cut(opt, "="); ok {
			name, embedded = k, true
		}
	}
	kind := arity[name]
	if kind == "" {
		return 0
	}
	if embedded || !hasNext {
		return 1
	}
	switch kind {
	case "value":
		if next != "--" {
			return 2
		}
	case "optional":
		if next != "" && !strings.HasPrefix(next, "-") {
			return 2
		}
	}
	return 1
}
