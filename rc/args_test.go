package rc

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"
)

func argsWantUsageError(t *testing.T, err error, program, message string) *UsageError {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want usage error %q", message)
	}
	ue, ok := err.(*UsageError)
	if !ok {
		t.Fatalf("got %T (%v), want *UsageError", err, err)
	}
	if ue.Program != program || ue.Message != message {
		t.Fatalf("got {%q %q}, want {%q %q}", ue.Program, ue.Message, program, message)
	}
	if got, want := ue.Error(), program+": error: "+message; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if got, want := ue.ExitCode(), UsageExitCode; got != want || got != 2 {
		t.Fatalf("ExitCode() = %d, want %d", got, want)
	}
	return ue
}

func argsWantHelp(t *testing.T, err error, program string) {
	t.Helper()
	hr, ok := err.(*HelpRequested)
	if !ok {
		t.Fatalf("got %T (%v), want *HelpRequested", err, err)
	}
	if hr.Program != program {
		t.Fatalf("help program = %q, want %q", hr.Program, program)
	}
	if got, want := hr.Error(), "help requested"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if got, want := hr.ExitCode(), 0; got != want {
		t.Fatalf("ExitCode() = %d, want %d", got, want)
	}
}

func TestArgsLauncherGrammar(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"route-a"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{Route: "route-a", RouteSet: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("all flags", func(t *testing.T) {
		argv := []string{"--as", "acct", "--debug", "--route-models", "--tier", "opus=claude-opus",
			"--edge", "--switch", "--rehand", "route-a"}
		got, err := ParseLauncherArgs(argv)
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{
			Route: "route-a", RouteSet: true, Account: "acct", AccountSet: true,
			Debug: true, RouteModels: true, Tiers: []string{"opus=claude-opus"},
			Edge: true, Switch: true, Rehand: true,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}

		got, err = ParseLauncherArgs([]string{"--probe", "route-b"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs probe: %v", err)
		}
		want = LauncherArgs{Route: "route-b", RouteSet: true, Probe: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("probe got %+v, want %+v", got, want)
		}
	})

	t.Run("session with switch", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"--switch", "--session", "cse_123", "route-c"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{Route: "route-c", RouteSet: true, Switch: true, Session: "cse_123", SessionSet: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("repeated tiers preserve order and spelling", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"--tier=A=1", "--tier", "b=2", "--tie", "C=3[1m]", "route"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := []string{"A=1", "b=2", "C=3[1m]"}
		if !slices.Equal(got.Tiers, want) {
			t.Fatalf("Tiers = %q, want %q", got.Tiers, want)
		}
	})

	t.Run("abbreviations and attached values", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"--de", "--ro", "--a=acct", "--sw", "--pr", "route"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{
			Route: "route", RouteSet: true, Account: "acct", AccountSet: true,
			Debug: true, RouteModels: true, Switch: true, Probe: true,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("explicit empty values and negative numbers", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"--as=", "--session=", "--switch", "route"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{Route: "route", RouteSet: true, AccountSet: true, SessionSet: true, Switch: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}

		got, err = ParseLauncherArgs([]string{"--as", "-5", "-5"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs negative: %v", err)
		}
		want = LauncherArgs{Route: "-5", RouteSet: true, Account: "-5", AccountSet: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("negative got %+v, want %+v", got, want)
		}

		got, err = ParseLauncherArgs([]string{""})
		if err != nil {
			t.Fatalf("ParseLauncherArgs empty route: %v", err)
		}
		want = LauncherArgs{Route: "", RouteSet: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("empty route got %+v, want %+v", got, want)
		}
	})

	t.Run("trailing passthrough after marker", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"route", "--switch", "--", "--help", "--bogus", "x", "--", "y"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{
			Route: "route", RouteSet: true, Switch: true,
			Passthrough: []string{"--help", "--bogus", "x", "--", "y"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("help spellings", func(t *testing.T) {
		for _, argv := range [][]string{
			{"--help"}, {"-h"}, {"--he"}, {"-hfoo"}, {"-hx=1"}, {"-hhh"},
			{"--bogus", "--help"}, {"route", "-h"}, {"-h", "--bogus"},
		} {
			_, err := ParseLauncherArgs(argv)
			argsWantHelp(t, err, ProgramLauncher)
		}
	})

	t.Run("negative grammar", func(t *testing.T) {
		cases := []struct {
			argv []string
			msg  string
		}{
			{[]string{}, "the route profile is required"},
			{[]string{"--", "--help"}, "the route profile is required"},
			{[]string{"--bogus", "val"}, "unrecognized arguments: --bogus"},
			{[]string{"route1", "--bogus", "route2"}, "unrecognized arguments: --bogus route2"},
			{[]string{"--s"}, "ambiguous option: --s could match --switch, --session"},
			{[]string{"--s=x"}, "ambiguous option: --s=x could match --switch, --session"},
			{[]string{"--re=1"}, "argument --rehand: ignored explicit argument '1'"},
			{[]string{"--debug=1"}, "argument --debug: ignored explicit argument '1'"},
			{[]string{"--list-sessions=1"}, "unrecognized arguments: --list-sessions=1"},
			{[]string{"--help=x"}, "argument -h/--help: ignored explicit argument 'x'"},
			{[]string{"-h=foo"}, "argument -h/--help: ignored explicit argument 'foo'"},
			{[]string{"-hh=foo"}, "argument -h/--help: ignored explicit argument 'foo'"},
			{[]string{"-h=foo=bar"}, "argument -h/--help: ignored explicit argument 'foo=bar'"},
			{[]string{"-h-x"}, "argument -h/--help: ignored explicit argument '-x'"},
			{[]string{"--as"}, "argument --as: expected one argument"},
			{[]string{"--as", "-x", "route"}, "argument --as: expected one argument"},
			{[]string{"--as", "-h", "route"}, "argument --as: expected one argument"},
			{[]string{"--tie"}, "argument --tier: expected one argument"},
			{[]string{"--session", "x", "route"}, "--session goes with --switch"},
			{[]string{"--session", "x"}, "the route profile is required"},
			{[]string{"--rehand", "route"}, "--rehand goes with --switch, for every host's word"},
			{[]string{"--rehand"}, "the route profile is required"},
			{[]string{"--rehand", "--switch", "--session", "x", "route"}, "--rehand goes with --switch, for every host's word"},
			{[]string{"-x", "route"}, "unrecognized arguments: -x"},
			{[]string{"-xh"}, "unrecognized arguments: -xh"},
			{[]string{"a", "b"}, "unrecognized arguments: b"},
		}
		for _, tc := range cases {
			_, err := ParseLauncherArgs(tc.argv)
			argsWantUsageError(t, err, ProgramLauncher, tc.msg)
		}
	})
}

func TestArgsUnswitch(t *testing.T) {
	t.Run("valid parses without launch prerequisites", func(t *testing.T) {
		got, err := ParseLauncherArgs([]string{"--unswitch", "cse_abc-123_Z"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		want := LauncherArgs{launcherUnswitch: launcherUnswitch{Unswitch: "cse_abc-123_Z", UnswitchSet: true}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}

		// Unswitch returns before route, session and rehand validation.
		got, err = ParseLauncherArgs([]string{"--unswitch=abc", "--rehand", "--session", "x"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs with conflicting flags: %v", err)
		}
		want = LauncherArgs{launcherUnswitch: launcherUnswitch{Unswitch: "abc", UnswitchSet: true}, Rehand: true, Session: "x", SessionSet: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("invalid unswitch is refused before launch prerequisites", func(t *testing.T) {
		for _, tc := range []struct {
			argv []string
			id   string
		}{
			{[]string{"--unswitch", "../escape", "--session", "x"}, "../escape"},
			{[]string{"--unswitch=bad/id"}, "bad/id"},
			{[]string{"--unswitch=-lead"}, "-lead"},
			{[]string{"--un", "a.b"}, "a.b"},
		} {
			_, err := ParseLauncherArgs(tc.argv)
			de, ok := err.(*DiagnosticError)
			if !ok {
				t.Fatalf("ParseLauncherArgs(%q) error = %T (%v), want *DiagnosticError", tc.argv, err, err)
			}
			want := "ccmorph-rc: '" + tc.id + "' is not a session id"
			if de.Error() != want || de.ExitCode() != 1 {
				t.Fatalf("refusal = %q exit %d, want %q exit 1", de.Error(), de.ExitCode(), want)
			}
		}
		_, err := ParseLauncherArgs([]string{"--unswitch", "-lead"})
		argsWantUsageError(t, err, ProgramLauncher, "argument --unswitch: expected one argument")
	})

	t.Run("empty unswitch is falsy and needs a route", func(t *testing.T) {
		_, err := ParseLauncherArgs([]string{"--unswitch="})
		argsWantUsageError(t, err, ProgramLauncher, "the route profile is required")
	})

	t.Run("session id validation", func(t *testing.T) {
		valid := []string{"a", "0", "cse_123", "Abc-xyz_9", string(bytes.Repeat([]byte("a"), 128))}
		for _, id := range valid {
			if !ValidSessionID(id) {
				t.Errorf("ValidSessionID(%q) = false, want true", id)
			}
			if err := ValidateSessionID(id); err != nil {
				t.Errorf("ValidateSessionID(%q) = %v, want nil", id, err)
			}
		}

		invalid := []string{"", "bad/id", "../escape", "-lead", "_lead", "a.b", "a b", "é", "a\nb",
			string(bytes.Repeat([]byte("a"), 129))}
		for _, id := range invalid {
			if ValidSessionID(id) {
				t.Errorf("ValidSessionID(%q) = true, want false", id)
			}
			err := ValidateSessionID(id)
			if err == nil {
				t.Errorf("ValidateSessionID(%q) = nil, want refusal", id)
				continue
			}
			de, ok := err.(*DiagnosticError)
			if !ok {
				t.Errorf("ValidateSessionID(%q) error type %T, want *DiagnosticError", id, err)
				continue
			}
			if de.Program != ProgramLauncher {
				t.Errorf("program = %q, want %q", de.Program, ProgramLauncher)
			}
			want := "ccmorph-rc: '" + id + "' is not a session id"
			if de.Error() != want {
				t.Errorf("Error() = %q, want %q", de.Error(), want)
			}
			if de.ExitCode() != RefusalExitCode || de.ExitCode() != 1 {
				t.Errorf("ExitCode() = %d, want 1", de.ExitCode())
			}
			var out bytes.Buffer
			if _, err := de.WriteTo(&out); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			if out.String() != want+"\n" {
				t.Errorf("WriteTo = %q, want %q", out.String(), want+"\n")
			}
		}
	})
}

func TestArgsTierOverrides(t *testing.T) {
	if got := ParseTierOverrides(nil); len(got) != 0 {
		t.Fatalf("nil tiers = %v, want empty map", got)
	}
	got := ParseTierOverrides([]string{
		" Opus = claude-opus ",
		"sonnet=claude-sonnet[1m]",
		"missing-equals",
		"=empty-alias",
		"empty-model=",
		"multi=a=b=c",
		"opus=last[1m]",
		"mark=not[1m]suffix",
		"upper=claude-opus[1M]",
		"mixed=claude-haiku[1M]",
	})
	want := map[string]string{
		"opus":   "last",
		"sonnet": "claude-sonnet",
		"multi":  "a=b=c",
		"mark":   "not[1m]suffix",
		"upper":  "claude-opus[1M]",
		"mixed":  "claude-haiku[1M]",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseTierOverrides = %v, want %v", got, want)
	}
}

func TestArgsHostsGrammar(t *testing.T) {
	t.Run("positive grammar", func(t *testing.T) {
		cases := []struct {
			argv []string
			want HostsArgs
		}{
			{[]string{}, HostsArgs{}},
			{[]string{"--config", "/tmp/hosts"}, HostsArgs{Config: "/tmp/hosts", ConfigSet: true}},
			{[]string{"--config=/tmp/hosts"}, HostsArgs{Config: "/tmp/hosts", ConfigSet: true}},
			{[]string{"--co", "/tmp/hosts"}, HostsArgs{Config: "/tmp/hosts", ConfigSet: true}},
			{[]string{"--config", "a", "--config", "b"}, HostsArgs{Config: "b", ConfigSet: true}},
			{[]string{"--list-sessions"}, HostsArgs{ListSessions: true}},
			{[]string{"--list"}, HostsArgs{ListSessions: true}},
			{[]string{"--session-titles"}, HostsArgs{SessionTitles: true}},
			{[]string{"--s"}, HostsArgs{SessionTitles: true}},
			{[]string{"--config", "/tmp/x", "--list-sessions"}, HostsArgs{Config: "/tmp/x", ConfigSet: true, ListSessions: true}},
		}
		for _, tc := range cases {
			got, err := ParseHostsArgs(tc.argv)
			if err != nil {
				t.Fatalf("ParseHostsArgs(%q): %v", tc.argv, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseHostsArgs(%q) = %+v, want %+v", tc.argv, got, tc.want)
			}
		}
	})

	t.Run("help spellings", func(t *testing.T) {
		for _, argv := range [][]string{
			{"--help"}, {"-h"}, {"--he"}, {"--h"}, {"-hfoo"}, {"--bogus", "-h"}, {"-h", "--bogus"},
		} {
			_, err := ParseHostsArgs(argv)
			argsWantHelp(t, err, ProgramHosts)
		}
	})

	t.Run("negative grammar", func(t *testing.T) {
		cases := []struct {
			argv []string
			msg  string
		}{
			{[]string{"--config"}, "argument --config: expected one argument"},
			{[]string{"--config", "--"}, "argument --config: expected one argument"},
			{[]string{"--config", "--list-sessions"}, "argument --config: expected one argument"},
			{[]string{"--config", "-h"}, "argument --config: expected one argument"},
			{[]string{"--config", ""}, "argument --config: requires a path"},
			{[]string{"--config="}, "argument --config: requires a path"},
			{[]string{"--config", "-5"}, "argument --config: -5 is a flag, not a path"},
			{[]string{"--config=-5"}, "argument --config: -5 is a flag, not a path"},
			{[]string{"--config", "-"}, "argument --config: - is a flag, not a path"},
			{[]string{"--config=--verbose"}, "argument --config: --verbose is a flag, not a path"},
			{[]string{"--config", "-h"}, "argument --config: expected one argument"},
			{[]string{"--list-sessions=1"}, "argument --list-sessions: ignored explicit argument '1'"},
			{[]string{"--session-titles=x"}, "argument --session-titles: ignored explicit argument 'x'"},
			{[]string{"--help=x"}, "argument -h/--help: ignored explicit argument 'x'"},
			{[]string{"-h=foo"}, "argument -h/--help: ignored explicit argument 'foo'"},
			{[]string{"-hh=foo"}, "argument -h/--help: ignored explicit argument 'foo'"},
			{[]string{"foo"}, "unrecognized arguments: foo"},
			{[]string{"--config", "a", "--bogus"}, "unrecognized arguments: --bogus"},
			{[]string{"--"}, "unrecognized arguments: --"},
			{[]string{"--", "--config", "foo"}, "unrecognized arguments: -- --config foo"},
			{[]string{"--config", "a", "--", "--list-sessions"}, "unrecognized arguments: -- --list-sessions"},
			{[]string{"--list-sessions", "--session-titles"}, "--list-sessions and --session-titles cannot be combined"},
			{[]string{"--list-sessions", "--session-titles", "--bogus"}, "unrecognized arguments: --bogus"},
			{[]string{"--s", "--l"}, "--list-sessions and --session-titles cannot be combined"},
		}
		for _, tc := range cases {
			_, err := ParseHostsArgs(tc.argv)
			argsWantUsageError(t, err, ProgramHosts, tc.msg)
			// Each duplicate row above must still produce a fresh error.
			if err != nil {
				ue := err.(*UsageError)
				var out bytes.Buffer
				if _, err := ue.WriteTo(&out); err != nil {
					t.Fatalf("WriteTo(%q): %v", tc.argv, err)
				}
				want := ProgramUsage(ProgramHosts) + "\n" + ue.Error() + "\n"
				if out.String() != want {
					t.Fatalf("WriteTo(%q) = %q, want %q", tc.argv, out.String(), want)
				}
			}
		}
	})
}

func TestUsageProgramTextAndWriters(t *testing.T) {
	if got := ProgramUsage("unknown"); got != "" {
		t.Fatalf("ProgramUsage(unknown) = %q, want empty", got)
	}
	if got := ProgramHelp("unknown"); got != "" {
		t.Fatalf("ProgramHelp(unknown) = %q, want empty", got)
	}
	if ProgramUsage(ProgramLauncher) != launcherUsage || ProgramUsage(ProgramHosts) != hostsUsage {
		t.Fatal("ProgramUsage does not expose the argparse usage blocks")
	}
	if ProgramHelp(ProgramLauncher) != launcherHelp || ProgramHelp(ProgramHosts) != hostsHelp {
		t.Fatal("ProgramHelp does not expose the argparse help texts")
	}
	if !bytes.HasPrefix([]byte(ProgramHelp(ProgramLauncher)), []byte(ProgramUsage(ProgramLauncher)+"\n\n")) {
		t.Fatal("launcher help does not start with its usage block")
	}
	if !bytes.HasPrefix([]byte(ProgramHelp(ProgramHosts)), []byte(ProgramUsage(ProgramHosts)+"\n\n")) {
		t.Fatal("hosts help does not start with its usage block")
	}

	// HelpRequested writes the full help text; the launcher and hosts texts
	// are the exact argparse outputs including the trailing newline.
	for _, tc := range []struct {
		program string
		help    string
	}{
		{ProgramLauncher, launcherHelp},
		{ProgramHosts, hostsHelp},
	} {
		hr := &HelpRequested{Program: tc.program}
		var out bytes.Buffer
		if _, err := hr.WriteTo(&out); err != nil {
			t.Fatalf("HelpRequested.WriteTo: %v", err)
		}
		if out.String() != tc.help {
			t.Fatalf("%s help = %q, want %q", tc.program, out.String(), tc.help)
		}
		if !bytes.HasSuffix([]byte(tc.help), []byte("\n")) {
			t.Fatalf("%s help lacks trailing newline", tc.program)
		}
	}

	// UsageError without a known program writes only its diagnostic line.
	ue := &UsageError{Message: "plain"}
	if ue.Error() != "plain" {
		t.Fatalf("bare UsageError.Error() = %q", ue.Error())
	}
	var out bytes.Buffer
	if _, err := ue.WriteTo(&out); err != nil {
		t.Fatalf("UsageError.WriteTo: %v", err)
	}
	if out.String() != "plain\n" {
		t.Fatalf("bare UsageError.WriteTo = %q", out.String())
	}

	// DiagnosticError formatting with and without a program prefix.
	de := &DiagnosticError{Program: ProgramHosts, Message: "service refused"}
	if de.Error() != "ccmorph-rc-hosts: service refused" || de.ExitCode() != 1 {
		t.Fatalf("DiagnosticError = %q exit %d", de.Error(), de.ExitCode())
	}
	out.Reset()
	if _, err := de.WriteTo(&out); err != nil {
		t.Fatalf("DiagnosticError.WriteTo: %v", err)
	}
	if out.String() != "ccmorph-rc-hosts: service refused\n" {
		t.Fatalf("DiagnosticError.WriteTo = %q", out.String())
	}
	bare := &DiagnosticError{Message: "bare"}
	if bare.Error() != "bare" {
		t.Fatalf("bare DiagnosticError.Error() = %q", bare.Error())
	}
}

// A token holding a space is a value only after argparse has found it is no
// option: the exact-option, "--opt=value", prefix and -h-cluster rules come
// first. Outcomes below were taken from argparse running the add-ons' own
// parser definitions.
func TestArgsOptionBeforeSpaceRule(t *testing.T) {
	refused := func(program, opt string) string {
		return program + ": error: argument " + opt + ": expected one argument"
	}
	t.Run("launcher option-like tokens with a space refuse a value", func(t *testing.T) {
		for _, next := range []string{"-h x", "-hx y", "-h=1 x", "--edge=1 z", "--as=a b", "--s=1 y", "--r"} {
			for _, opt := range []string{"--as", "--tier", "--session", "--unswitch"} {
				_, err := ParseLauncherArgs([]string{opt, next})
				var ue *UsageError
				if !errors.As(err, &ue) || ue.Error() != refused(ProgramLauncher, opt) {
					t.Errorf("%s %q: error = %v, want %q", opt, next, err, refused(ProgramLauncher, opt))
				}
			}
		}
	})
	t.Run("launcher non-option tokens with a space are values", func(t *testing.T) {
		for _, next := range []string{"--edge z", "-x y", "-e x", "-1 2", "--zz y", "--h x", "- x", "-ex y"} {
			got, err := ParseLauncherArgs([]string{"--as", next, "route"})
			if err != nil || got.Account != next || got.Route != "route" {
				t.Errorf("--as %q = %+v, %v; want the token as the account", next, got, err)
			}
		}
	})
	t.Run("hosts follows the same order", func(t *testing.T) {
		for _, next := range []string{"-h x", "--list-sessions=1 z", "--l y"} {
			_, err := ParseHostsArgs([]string{"--config", next})
			var ue *UsageError
			if next == "--l y" {
				if err == nil || errors.As(err, &ue) && ue.Message == "argument --config: expected one argument" {
					t.Errorf("--config %q = %v; want a path refusal, not an option", next, err)
				}
				continue
			}
			if !errors.As(err, &ue) || ue.Error() != refused(ProgramHosts, "--config") {
				t.Errorf("--config %q: error = %v, want %q", next, err, refused(ProgramHosts, "--config"))
			}
		}
	})
}
