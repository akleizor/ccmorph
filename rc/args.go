package rc

import (
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/akleizor/ccmorph/util/argparse"
	"github.com/akleizor/ccmorph/util/modelid"
)

// Program names and exit statuses the Python CLI contract uses. Usage errors
// exit 2 (argparse), a human-facing refusal exits 1, and help exits 0.
const (
	ProgramLauncher = "ccmorph-rc"
	ProgramHosts    = "ccmorph-rc-hosts"

	UsageExitCode   = 2
	RefusalExitCode = 1
)

const launcherUsage = `usage: ccmorph-rc [-h] [--as ACCOUNT] [--debug] [--route-models]
                  [--tier ALIAS=MODEL] [--edge] [--switch] [--rehand]
                  [--session ID] [--unswitch ID] [--probe]
                  [route]`

const launcherHelp = `usage: ccmorph-rc [-h] [--as ACCOUNT] [--debug] [--route-models]
                  [--tier ALIAS=MODEL] [--edge] [--switch] [--rehand]
                  [--session ID] [--unswitch ID] [--probe]
                  [route]

Remote Control on a claude.ai account, inference on a ccmorph route profile.

positional arguments:
  route               ccmorph profile that serves inference

options:
  -h, --help          show this help message and exit
  --as ACCOUNT        Claude account profile (default: the only one)
  --debug             log method+path per request to the state dir
  --route-models      use the route profile's model aliases instead of real
                      Claude ids
  --tier ALIAS=MODEL  explicit tier pin override (repeatable); wins over route
                      and ambient env
  --edge              run the route's shared adapter+proxy for other bridges
                      to use, and stay up
  --switch            send every host's inference to this profile from the
                      next turn, with no restart
  --rehand            with --switch: hand the profile to the edge's proxy,
                      changing no word (ccmorph-rc-hosts after an edge or
                      proxy restart; the router for one subagent)
  --session ID        with --switch: only this phone session (cse_...) moves;
                      the rest keep theirs
  --unswitch ID       hand session ID back to every host's inference
  --probe             send one prompt through the same wiring (claude -p)
                      instead of Remote Control
`

const hostsUsage = `usage: ccmorph-rc-hosts [-h] [--config PATH] [--list-sessions]
                        [--session-titles]`

const hostsHelp = `usage: ccmorph-rc-hosts [-h] [--config PATH] [--list-sessions]
                        [--session-titles]

Keep one Remote Control host alive per folder listed in a config file.

options:
  -h, --help        show this help message and exit
  --config PATH     folder list to watch (default: $CCMORPH_STATE_DIR/rc-
                    hosts)
  --list-sessions   print the repo hosts' active sessions and each one's own
                    profile as JSON, then exit
  --session-titles  print every session's title, active and archived, as JSON,
                    then exit
`

// ProgramUsage returns the argparse usage block for program (without a
// trailing newline), or "" for an unknown program.
func ProgramUsage(program string) string {
	switch program {
	case ProgramLauncher:
		return launcherUsage
	case ProgramHosts:
		return hostsUsage
	default:
		return ""
	}
}

// ProgramHelp returns the full -h/--help text for program, including its
// trailing newline, or "" for an unknown program.
func ProgramHelp(program string) string {
	switch program {
	case ProgramLauncher:
		return launcherHelp
	case ProgramHosts:
		return hostsHelp
	default:
		return ""
	}
}

// UsageError is an argparse usage refusal: exit status 2, the program's usage
// block printed before the diagnostic, and a stable "<program>: error: "
// prefix on stderr.
type UsageError struct {
	Program string
	Message string
}

func (e *UsageError) Error() string {
	if e.Program == "" {
		return e.Message
	}
	return e.Program + ": error: " + e.Message
}

// ExitCode is the process status the caller returns after writing WriteTo.
func (e *UsageError) ExitCode() int { return UsageExitCode }

// WriteTo prints the usage block and the error line to w, matching argparse.
func (e *UsageError) WriteTo(w io.Writer) (int64, error) {
	if usage := ProgramUsage(e.Program); usage != "" {
		n, err := fmt.Fprintf(w, "%s\n%s\n", usage, e.Error())
		return int64(n), err
	}
	n, err := fmt.Fprintln(w, e.Error())
	return int64(n), err
}

// HelpRequested reports that -h/--help was seen; the caller prints WriteTo to
// stdout and exits 0 without running the command.
type HelpRequested struct {
	Program string
}

func (h *HelpRequested) Error() string { return "help requested" }

// ExitCode is the process status for a help request.
func (h *HelpRequested) ExitCode() int { return 0 }

// WriteTo prints the program's full help text to w.
func (h *HelpRequested) WriteTo(w io.Writer) (int64, error) {
	n, err := io.WriteString(w, ProgramHelp(h.Program))
	return int64(n), err
}

// DiagnosticError is a one-shot human-facing refusal: exit status 1 with one
// "<program>: <message>" line on stderr and no usage block. The account
// refusal and the --unswitch session-id refusal use it.
type DiagnosticError struct {
	Program string
	Message string
}

func (e *DiagnosticError) Error() string {
	if e.Program == "" {
		return e.Message
	}
	return e.Program + ": " + e.Message
}

// ExitCode is the process status for a diagnostic refusal.
func (e *DiagnosticError) ExitCode() int { return RefusalExitCode }

// WriteTo prints the diagnostic line to w.
func (e *DiagnosticError) WriteTo(w io.Writer) (int64, error) {
	n, err := fmt.Fprintln(w, e.Error())
	return int64(n), err
}

// LauncherArgs is the parsed ccmorph-rc command line. RouteSet, SessionSet,
// UnswitchSet and AccountSet distinguish an omitted option from an
// explicitly empty spelling such as --session=, matching Python argparse.
// Passthrough holds the arguments after the first "--" verbatim.
type LauncherArgs struct {
	Route       string
	RouteSet    bool
	Account     string
	AccountSet  bool
	Debug       bool
	RouteModels bool
	Tiers       []string
	Edge        bool
	Switch      bool
	Rehand      bool
	Session     string
	SessionSet  bool
	Unswitch    string
	UnswitchSet bool
	Probe       bool
	Passthrough []string
}

// HostsArgs is the parsed ccmorph-rc-hosts command line.
type HostsArgs struct {
	Config        string
	ConfigSet     bool
	ListSessions  bool
	SessionTitles bool
}

type optionSpec struct {
	name       string // canonical long option, e.g. "--as"
	display    string // spelling argparse names in diagnostics
	takesValue bool
}

func launcherOptions() []optionSpec {
	return []optionSpec{
		{name: "--help", display: "-h/--help"},
		{name: "--as", display: "--as", takesValue: true},
		{name: "--debug", display: "--debug"},
		{name: "--route-models", display: "--route-models"},
		{name: "--tier", display: "--tier", takesValue: true},
		{name: "--edge", display: "--edge"},
		{name: "--switch", display: "--switch"},
		{name: "--rehand", display: "--rehand"},
		{name: "--session", display: "--session", takesValue: true},
		{name: "--unswitch", display: "--unswitch", takesValue: true},
		{name: "--probe", display: "--probe"},
	}
}

func hostsOptions() []optionSpec {
	return []optionSpec{
		{name: "--help", display: "-h/--help"},
		{name: "--config", display: "--config", takesValue: true},
		{name: "--list-sessions", display: "--list-sessions"},
		{name: "--session-titles", display: "--session-titles"},
	}
}

// resolveOption implements argparse's long-option prefix matching, including
// exact-name priority and ambiguity refusal.
func resolveOption(program, arg string, specs []optionSpec) (optionSpec, string, bool, error) {
	names := make([]string, len(specs))
	byName := make(map[string]optionSpec, len(specs))
	for i, spec := range specs {
		names[i] = spec.name
		byName[spec.name] = spec
	}
	name, attached, hasEq := strings.Cut(arg, "=")
	matches := argparse.Matches(name, names)
	if len(matches) == 0 {
		return optionSpec{}, "", false, nil
	}
	if len(matches) > 1 {
		return optionSpec{}, "", false, &UsageError{
			Program: program,
			Message: fmt.Sprintf("ambiguous option: %s could match %s", arg, strings.Join(matches, ", ")),
		}
	}
	return byName[matches[0]], attached, hasEq, nil
}

// ParseLauncherArgs parses argv with the exact ccmorph-rc grammar, splitting
// at the first "--" before parsing so trailing arguments pass through
// untouched. It performs argparse's validation and the launcher's post-parse
// ordering: a non-empty --unswitch is validated and returned before any route,
// session or rehand check and requires no launch prerequisites. Help is
// returned as *HelpRequested; usage refusals are *UsageError and an invalid
// --unswitch id is a *DiagnosticError.
func ParseLauncherArgs(argv []string) (LauncherArgs, error) {
	args := LauncherArgs{}
	raw := argv
	for i, arg := range argv {
		if arg == "--" {
			raw = argv[:i]
			args.Passthrough = append([]string(nil), argv[i+1:]...)
			break
		}
	}
	specs := launcherOptions()
	var extras []string
	for i := 0; i < len(raw); i++ {
		arg := raw[i]
		if strings.HasPrefix(arg, "--") {
			spec, attached, hasEq, err := resolveOption(ProgramLauncher, arg, specs)
			if err != nil {
				return LauncherArgs{}, err
			}
			if spec.name == "" {
				if strings.Contains(arg, " ") {
					if !args.RouteSet {
						args.Route = arg
						args.RouteSet = true
					} else {
						extras = append(extras, arg)
					}
					continue
				}
				extras = append(extras, arg)
				continue
			}
			if spec.name == "--help" {
				if hasEq {
					return LauncherArgs{}, &UsageError{Program: ProgramLauncher,
						Message: fmt.Sprintf("argument %s: ignored explicit argument '%s'", spec.display, attached)}
				}
				return LauncherArgs{}, &HelpRequested{Program: ProgramLauncher}
			}
			if !spec.takesValue {
				if hasEq {
					return LauncherArgs{}, &UsageError{Program: ProgramLauncher,
						Message: fmt.Sprintf("argument %s: ignored explicit argument '%s'", spec.display, attached)}
				}
				switch spec.name {
				case "--debug":
					args.Debug = true
				case "--route-models":
					args.RouteModels = true
				case "--edge":
					args.Edge = true
				case "--switch":
					args.Switch = true
				case "--rehand":
					args.Rehand = true
				case "--probe":
					args.Probe = true
				}
				continue
			}
			value := attached
			if !hasEq {
				if i+1 >= len(raw) || isValueRefused(ProgramLauncher, raw[i+1], specs) {
					return LauncherArgs{}, &UsageError{Program: ProgramLauncher,
						Message: fmt.Sprintf("argument %s: expected one argument", spec.display)}
				}
				i++
				value = raw[i]
			}
			switch spec.name {
			case "--as":
				args.Account = value
				args.AccountSet = true
			case "--tier":
				args.Tiers = append(args.Tiers, value)
			case "--session":
				args.Session = value
				args.SessionSet = true
			case "--unswitch":
				args.Unswitch = value
				args.UnswitchSet = true
			}
			continue
		}
		if handled, err := parseShortHelp(ProgramLauncher, arg); handled {
			return LauncherArgs{}, err
		}
		if optionLikeShort(ProgramLauncher, arg, specs) {
			extras = append(extras, arg)
			continue
		}
		if !args.RouteSet {
			args.Route = arg
			args.RouteSet = true
		} else {
			extras = append(extras, arg)
		}
	}
	if len(extras) > 0 {
		return LauncherArgs{}, &UsageError{Program: ProgramLauncher,
			Message: "unrecognized arguments: " + strings.Join(extras, " ")}
	}
	if args.Unswitch != "" {
		if err := ValidateSessionID(args.Unswitch); err != nil {
			return LauncherArgs{}, err
		}
		return args, nil
	}
	if !args.RouteSet {
		return LauncherArgs{}, &UsageError{Program: ProgramLauncher, Message: "the route profile is required"}
	}
	if args.Session != "" && !args.Switch {
		return LauncherArgs{}, &UsageError{Program: ProgramLauncher, Message: "--session goes with --switch"}
	}
	if args.Rehand && (!args.Switch || args.Session != "") {
		return LauncherArgs{}, &UsageError{Program: ProgramLauncher,
			Message: "--rehand goes with --switch, for every host's word"}
	}
	return args, nil
}

// classifyOption reports whether argv token arg is an option string for
// argparse, in the order argparse._parse_optional decides it: an exact option,
// an exact option before "=", a long-option prefix (an ambiguous prefix is
// still an option; the refusal is raised when the loop reaches it), the
// single-dash -h cluster, then the negative-number and embedded-space rules
// that make a token a plain value. The space rule comes last, so "-h x" and
// "--edge=1 z" are options while "--edge z" is a value.
func classifyOption(program, arg string, specs []optionSpec) bool {
	if len(arg) <= 1 || arg[0] != '-' {
		return false
	}
	if arg == "-h" {
		return true
	}
	if strings.HasPrefix(arg, "--") {
		if spec, _, _, err := resolveOption(program, arg, specs); err != nil || spec.name != "" {
			return true
		}
	} else if strings.HasPrefix(arg, "-h") {
		return true
	}
	return !isNegativeNumber(arg) && !strings.Contains(arg, " ")
}

// isValueRefused reports whether next cannot be the value of an option that
// takes one: a "--" separator or any option string.
func isValueRefused(program, next string, specs []optionSpec) bool {
	return next == "--" || classifyOption(program, next, specs)
}

// isNegativeNumber mirrors argparse._negative_number_matcher's
// ^-\d+$|^-\d*\.\d+$ (Python \d is any Unicode decimal digit).
func isNegativeNumber(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	body := arg[1:]
	if allDecimalDigits(body) {
		return true
	}
	before, after, ok := strings.Cut(body, ".")
	return ok && allDecimalDigitsIfAny(before) && allDecimalDigits(after)
}

func allDecimalDigits(s string) bool {
	if s == "" {
		return false
	}
	return allDecimalDigitsIfAny(s)
}

func allDecimalDigitsIfAny(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// optionLikeShort is classifyOption for tokens not starting with "--" (the
// long-option branch handles those first).
func optionLikeShort(program, arg string, specs []optionSpec) bool {
	return classifyOption(program, arg, specs) && !strings.HasPrefix(arg, "--")
}

// parseShortHelp reproduces argparse's handling of a single-dash -h cluster:
// -hfoo and -hxh are a help request, while a '=' or another flag after the
// leading h's (or after any h cluster) is an ignored explicit argument, in
// the same words argparse prints. It reports false when arg is not -h-like.
func parseShortHelp(program, arg string) (bool, error) {
	if !strings.HasPrefix(arg, "-h") {
		return false, nil
	}
	i := 2
	for i < len(arg) && arg[i] == 'h' {
		i++
	}
	if i == len(arg) {
		return true, &HelpRequested{Program: program}
	}
	if arg[i] == '=' || arg[i] == '-' {
		explicit := arg[i+1:]
		if arg[i] == '-' {
			explicit = arg[i:]
		}
		return true, &UsageError{Program: program,
			Message: fmt.Sprintf("argument -h/--help: ignored explicit argument '%s'", explicit)}
	}
	return true, &HelpRequested{Program: program}
}

// ValidateSessionID returns the one-shot refusal for an --unswitch session id
// outside the bounded session grammar, or nil when it is valid.
func ValidateSessionID(session string) error {
	if ValidSessionID(session) {
		return nil
	}
	return &DiagnosticError{
		Program: ProgramLauncher,
		Message: fmt.Sprintf("'%s' is not a session id", session),
	}
}

// ValidSessionID reports whether id matches SESSION_ID.fullmatch in Python:
// [A-Za-z0-9][A-Za-z0-9_-]{0,127}. Path separators, dots and anything over
// 128 bytes are refused, so an id can only name one file under sessions/.
func ValidSessionID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	if !isASCIIAlnum(id[0]) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// ParseTierOverrides parses repeatable --tier alias=model arguments into
// {alias: model}: aliases are trimmed and lowercased, models trimmed, a
// missing separator or empty side is ignored, later duplicates win, and a
// trailing lowercase window marker is stripped as the Python
// parse_tier_overrides does: only the exact modelid.WindowMarker spelling, so
// a "[1M]" suffix stays part of the requested model id (modelid.TrimWindowMarker
// would also strip it and change the pin).
func ParseTierOverrides(items []string) map[string]string {
	out := map[string]string{}
	for _, item := range items {
		alias, model, ok := strings.Cut(item, "=")
		alias = strings.ToLower(strings.TrimSpace(alias))
		model = strings.TrimSpace(model)
		if ok && alias != "" && model != "" {
			out[alias] = strings.TrimSuffix(model, modelid.WindowMarker)
		}
	}
	return out
}

// ParseHostsArgs parses argv with the exact ccmorph-rc-hosts grammar:
// --config PATH (attached or separate, validated immediately like argparse's
// config_path type), --list-sessions, --session-titles, their mutual
// exclusion, -h/--help and unrecognized-argument refusal.
func ParseHostsArgs(argv []string) (HostsArgs, error) {
	args := HostsArgs{}
	specs := hostsOptions()
	var extras []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			extras = append(extras, argv[i:]...)
			break
		}
		if strings.HasPrefix(arg, "--") {
			spec, attached, hasEq, err := resolveOption(ProgramHosts, arg, specs)
			if err != nil {
				return HostsArgs{}, err
			}
			if spec.name == "" {
				extras = append(extras, arg)
				continue
			}
			if spec.name == "--help" {
				if hasEq {
					return HostsArgs{}, &UsageError{Program: ProgramHosts,
						Message: fmt.Sprintf("argument %s: ignored explicit argument '%s'", spec.display, attached)}
				}
				return HostsArgs{}, &HelpRequested{Program: ProgramHosts}
			}
			if !spec.takesValue {
				if hasEq {
					return HostsArgs{}, &UsageError{Program: ProgramHosts,
						Message: fmt.Sprintf("argument %s: ignored explicit argument '%s'", spec.display, attached)}
				}
				switch spec.name {
				case "--list-sessions":
					args.ListSessions = true
				case "--session-titles":
					args.SessionTitles = true
				}
				continue
			}
			value := attached
			if !hasEq {
				if i+1 >= len(argv) || isValueRefused(ProgramHosts, argv[i+1], specs) {
					return HostsArgs{}, &UsageError{Program: ProgramHosts,
						Message: fmt.Sprintf("argument %s: expected one argument", spec.display)}
				}
				i++
				value = argv[i]
			}
			if value == "" {
				return HostsArgs{}, &UsageError{Program: ProgramHosts, Message: "argument --config: requires a path"}
			}
			if strings.HasPrefix(value, "-") {
				return HostsArgs{}, &UsageError{Program: ProgramHosts,
					Message: fmt.Sprintf("argument --config: %s is a flag, not a path", value)}
			}
			args.Config = value
			args.ConfigSet = true
			continue
		}
		if handled, err := parseShortHelp(ProgramHosts, arg); handled {
			return HostsArgs{}, err
		}
		if optionLikeShort(ProgramHosts, arg, specs) {
			extras = append(extras, arg)
			continue
		}
		extras = append(extras, arg)
	}
	if len(extras) > 0 {
		return HostsArgs{}, &UsageError{Program: ProgramHosts,
			Message: "unrecognized arguments: " + strings.Join(extras, " ")}
	}
	if args.ListSessions && args.SessionTitles {
		return HostsArgs{}, &UsageError{Program: ProgramHosts,
			Message: "--list-sessions and --session-titles cannot be combined"}
	}
	return args, nil
}
