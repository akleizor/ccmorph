package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLaunchFlags(t *testing.T) {
	t.Parallel()
	arity := map[string]string{"--system-prompt": "value", "-d": "optional", "--debug": "optional"}
	for _, c := range []struct {
		routed bool
		argv   []string
		want   launchFlags
	}{
		{false, nil, launchFlags{model: launchModelFlags{AskMissing: true}}},
		{false, []string{"--model", "m1"}, launchFlags{model: launchModelFlags{ID: "m1", Explicit: true, Skip: true, AskMissing: true}}},
		{true, []string{"--resume", "abc"}, launchFlags{Resume: "abc", Resuming: true}},
		{false, []string{"--resume", "abc"}, launchFlags{Resume: "abc", Resuming: true, model: launchModelFlags{Skip: true}}},
		// Every resume spelling marks the launch as resuming (#356): the saved
		// effort is a default for new conversations only.
		{true, []string{"--resume"}, launchFlags{Resuming: true}},
		{false, []string{"--resume=abc"}, launchFlags{Resume: "abc", Resuming: true, model: launchModelFlags{Skip: true}}},
		// The = spelling carries its value inside the token, empty or not: the
		// last selector wins, so a final --resume= clears the session named
		// before it (a routed launch reads Resume to pick its model, run.go).
		{false, []string{"--resume=abc", "--resume="}, launchFlags{Resuming: true, model: launchModelFlags{Skip: true}}},
		{true, []string{"--resume", "abc", "--resume="}, launchFlags{Resuming: true}},
		{false, []string{"-c"}, launchFlags{Resuming: true, model: launchModelFlags{Skip: true}}},
		{false, []string{"--continue"}, launchFlags{Resuming: true, model: launchModelFlags{Skip: true}}},
		{false, []string{"--from-pr", "12"}, launchFlags{Resuming: true, model: launchModelFlags{Skip: true}}},
		{false, []string{"--from-pr=12"}, launchFlags{Resuming: true}},
		// #356: a typed effort is the person's own decision; a bare --effort stays
		// on the argv for Claude Code to judge, and a flag-shaped token is its
		// value (#334), never an option.
		{false, []string{"--effort", "xhigh"}, launchFlags{UserEffort: true, model: launchModelFlags{AskMissing: true}}},
		{false, []string{"--effort=low"}, launchFlags{UserEffort: true, model: launchModelFlags{AskMissing: true}}},
		{false, []string{"--effort"}, launchFlags{UserEffort: true, model: launchModelFlags{AskMissing: true}}},
		{false, []string{"--effort="}, launchFlags{UserEffort: true, model: launchModelFlags{AskMissing: true}}},
		{false, []string{"--effort", "--continue"}, launchFlags{UserEffort: true, model: launchModelFlags{AskMissing: true}}},
		// #334: a value that looks like a flag is the option's value, not a resume.
		{false, []string{"--system-prompt", "--continue"}, launchFlags{model: launchModelFlags{AskMissing: true}}},
		{false, []string{"-p", "hi", "--dangerously-skip-permissions"}, launchFlags{UserPermission: true, Relay: []string{"--dangerously-skip-permissions"}}},
		{false, []string{"--permission-mode", "plan"}, launchFlags{model: launchModelFlags{AskMissing: true}, UserPermission: true, Relay: []string{"--permission-mode", "plan"}}},
		{false, []string{"--permission-mode=bypassPermissions"}, launchFlags{model: launchModelFlags{AskMissing: true}, UserPermission: true, Relay: []string{"--permission-mode=bypassPermissions"}}},
		{false, []string{"--allow-dangerously-skip-permissions"}, launchFlags{model: launchModelFlags{AskMissing: true}, Relay: []string{"--allow-dangerously-skip-permissions"}}},
		{false, []string{"--permission-mode", "--continue"}, launchFlags{model: launchModelFlags{AskMissing: true}, UserPermission: true, Relay: []string{"--permission-mode", "--continue"}}},
		{true, []string{"x", "--model", "-i"}, launchFlags{model: launchModelFlags{AskMissing: true, Drop: []int{2}}, Interactive: true}},
		{false, []string{"--", "--model", "m"}, launchFlags{}},
	} {
		got, err := parseLaunchFlags(c.routed, c.argv, arity)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: err=%v\n got %+v\nwant %+v", c.argv, err, got, c.want)
		}
	}
	if _, err := parseLaunchFlags(false, []string{"--model"}, nil); err == nil || err.Error() != "--model requires a value" {
		t.Fatalf("missing value: %v", err)
	}
}

func TestLaunchArgvClaimsOnlyRunsOwnFlags(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args        []string
		profile     string
		interactive bool
		fwd         []string
	}{
		{[]string{"-a", "gw", "-i", "-p", ""}, "gw", true, []string{"-p", ""}},
		{[]string{"--system-prompt", "--profile", "--profile=x"}, "x", false, []string{"--system-prompt", "--profile"}},
		// The grammar's own --model owns its value with no arity table to say
		// so (#490): -i is the pair's value, forwarded, not the interactive flag.
		{[]string{"--model", "-i"}, "", false, []string{"--model", "-i"}},
		// The same rule one level deeper: the value --model owns is itself a
		// native option, so the claim after it stays a claim — the flags walk
		// has always read --model's value this way (#334, #490).
		{[]string{"--model", "--system-prompt", "-i"}, "", true, []string{"--model", "--system-prompt"}},
		{[]string{"--", "-a", "gw"}, "", false, []string{"--", "-a", "gw"}},
	} {
		got, err := parseLaunchArgv(c.args, map[string]string{"--system-prompt": "value"})
		if err != nil || got.Profile != c.profile || got.Interactive != c.interactive || strings.Join(got.Forward, "|") != strings.Join(c.fwd, "|") || len(got.Forward) != len(c.fwd) {
			t.Errorf("%v: got %+v %v", c.args, got, err)
		}
	}
	if _, err := parseLaunchArgv([]string{"-a", "x", "-a", "y"}, nil); err == nil || !strings.Contains(err.Error(), "only once") {
		t.Errorf("duplicate -a: %v", err)
	}
}

// A value an option owns is its value whatever it looks like (#334); arity comes
// from the installed binary's --help, so invented options are proof of discovery.
func TestOptionStep(t *testing.T) {
	t.Parallel()
	arity := map[string]string{"--invented-value": "value", "--invented-flag": "flag", "-z": "optional", "--invented-optional": "optional"}
	for _, c := range []struct {
		opt, next string
		want      int
	}{
		{"--invented-value", "--continue", 2},
		// The -- separator is never an option's value: it ends the scan, so
		// the tokens after it stay positionals (#405, #490).
		{"--invented-value", "--", 1},
		{"--invented-flag", "x", 1},
		{"-z", "x", 2},
		{"--invented-optional", "-p", 1},
		{"--invented-value=v", "x", 1},
		{"--no-such-option", "x", 0},
	} {
		if got := optionStep(arity, c.opt, c.next, true); got != c.want {
			t.Errorf("optionStep(%q, %q) = %d, want %d", c.opt, c.next, got, c.want)
		}
	}
}

// The exemption the native key check grants a launch that opens no session (#255)
// reads argv with parseLaunchFlags' own walk: an option's flag-shaped value is
// its value, never a version request (#334).
func TestOpensNoSession(t *testing.T) {
	t.Parallel()
	arity := map[string]string{"--system-prompt": "value", "-z": "optional"}
	for _, c := range []struct {
		argv []string
		want bool
	}{
		{[]string{"--version"}, true},
		{[]string{"-v"}, true},
		{[]string{"prompt", "--help"}, true},
		{nil, false},
		{[]string{"-p", "hello"}, false},
		// A flag-shaped value is the value --system-prompt owns.
		{[]string{"--system-prompt", "--version", "-p", "hello"}, false},
		{[]string{"--system-prompt=--version"}, false},
		// --model owns its value even with no arity table to say so.
		{[]string{"--model", "--version"}, false},
		// So does --effort (#356); its = spelling carries the value inside.
		{[]string{"--effort", "--version"}, false},
		{[]string{"--effort=xhigh", "--version"}, true},
		// An optional value never takes a flag-shaped token; -p owns nothing.
		{[]string{"--resume", "--version"}, true},
		{[]string{"--resume", "abc", "--version"}, true},
		{[]string{"-z", "--version"}, true},
		{[]string{"-p", "--version"}, true},
		// After -- every token is a positional, even a version spelling.
		{[]string{"--", "--version"}, false},
	} {
		if got := opensNoSession(c.argv, arity); got != c.want {
			t.Errorf("opensNoSession(%q) = %v, want %v", c.argv, got, c.want)
		}
	}
}

func TestInheritResumePermission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profiles := filepath.Join(dir, "profiles")
	store := filepath.Join(profiles, "work", "projects", "proj")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(sid, body string) {
		if err := os.WriteFile(filepath.Join(store, sid+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("s-bypass", `{"type":"user","permissionMode":"bypassPermissions","sessionId":"s-bypass","uuid":"u1"}`+"\n")
	write("s-plan", `{"type":"user","permissionMode":"bypassPermissions","sessionId":"s-plan","uuid":"u1"}`+"\n"+
		`{"type":"permission-mode","permissionMode":"plan","sessionId":"s-plan"}`+"\n")
	write("s-none", `{"type":"user","sessionId":"s-none","uuid":"u1"}`+"\n")

	l := &launcher{profileDirs: profiles}
	fullArity := map[string]string{"--dangerously-skip-permissions": "flag", "--permission-mode": "value"}
	pmOnlyArity := map[string]string{"--permission-mode": "value"}

	for _, c := range []struct {
		name         string
		args         []string
		resume       string
		flags        launchFlags
		opensSession bool
		arity        map[string]string
		want         []string
	}{
		{
			name:         "inherits bypassPermissions as --dangerously-skip-permissions before --",
			args:         []string{"--resume", "s-bypass", "--", "hi"},
			resume:       "s-bypass",
			opensSession: true,
			arity:        fullArity,
			want:         []string{"--resume", "s-bypass", "--dangerously-skip-permissions", "--", "hi"},
		},
		{
			name:         "falls back to --permission-mode bypassPermissions when skip flag absent",
			args:         []string{"--resume", "s-bypass"},
			resume:       "s-bypass",
			opensSession: true,
			arity:        pmOnlyArity,
			want:         []string{"--resume", "s-bypass", "--permission-mode", "bypassPermissions"},
		},
		{
			name:         "inherits latest permission-mode record",
			args:         []string{"--resume", "s-plan"},
			resume:       "s-plan",
			opensSession: true,
			arity:        fullArity,
			want:         []string{"--resume", "s-plan", "--permission-mode", "plan"},
		},
		{
			name:         "explicit user permission flag is never overridden",
			args:         []string{"--resume", "s-bypass", "--permission-mode", "auto"},
			resume:       "s-bypass",
			flags:        launchFlags{UserPermission: true},
			opensSession: true,
			arity:        fullArity,
			want:         []string{"--resume", "s-bypass", "--permission-mode", "auto"},
		},
		{
			name:         "transcript without permissionMode adds nothing",
			args:         []string{"--resume", "s-none"},
			resume:       "s-none",
			opensSession: true,
			arity:        fullArity,
			want:         []string{"--resume", "s-none"},
		},
		{
			name:         "non-session launch adds nothing",
			args:         []string{"--resume", "s-bypass", "--version"},
			resume:       "s-bypass",
			opensSession: false,
			arity:        fullArity,
			want:         []string{"--resume", "s-bypass", "--version"},
		},
	} {
		got, _ := l.runner().inheritResumePermission(c.args, c.resume, c.flags, c.opensSession, c.arity)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}

	gotRelay := stripPermissionModeRelay([]string{"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions", "--permission-mode", "plan", "--permission-mode=auto"})
	wantRelay := []string{"--allow-dangerously-skip-permissions"}
	if !reflect.DeepEqual(gotRelay, wantRelay) {
		t.Errorf("stripPermissionModeRelay = %q, want %q", gotRelay, wantRelay)
	}
}

func TestInheritResumeEffort(t *testing.T) {
	home := realTempDir(t)
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, "profiles")
	proj := filepath.Join(profiles, "work", "projects", "p")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(id, body string) {
		if err := os.WriteFile(filepath.Join(proj, id+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("s-eff",
		`{"type":"assistant","effort":"medium","message":{"role":"assistant","model":"gemini-4-carbon","content":[]}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"effort":"low","message":{"role":"assistant","model":"side","content":[]}}`+"\n"+
			`{"type":"assistant","effort":"high","message":{"role":"assistant","model":"<synthetic>","content":[]}}`+"\n")
	write("s-none", `{"type":"user","sessionId":"s-none","uuid":"u1"}`+"\n")

	l := &launcher{profileDirs: profiles}
	arity := map[string]string{"--effort": "value"}

	for _, c := range []struct {
		name         string
		args         []string
		resume       string
		flags        launchFlags
		opensSession bool
		arity        map[string]string
		want         []string
	}{
		{
			name: "inherits transcript effort before -- ignoring sidechain and synthetic",
			args: []string{"--resume", "s-eff", "--", "hi"}, resume: "s-eff", opensSession: true, arity: arity,
			want: []string{"--resume", "s-eff", "--effort", "medium", "--", "hi"},
		},
		{
			name: "explicit user effort is never overridden",
			args: []string{"--resume", "s-eff", "--effort", "high"}, resume: "s-eff", flags: launchFlags{UserEffort: true}, opensSession: true, arity: arity,
			want: []string{"--resume", "s-eff", "--effort", "high"},
		},
		{
			name: "transcript without effort adds nothing",
			args: []string{"--resume", "s-none"}, resume: "s-none", opensSession: true, arity: arity,
			want: []string{"--resume", "s-none"},
		},
		{
			name: "non-session launch adds nothing",
			args: []string{"--resume", "s-eff", "--version"}, resume: "s-eff", opensSession: false, arity: arity,
			want: []string{"--resume", "s-eff", "--version"},
		},
	} {
		got, _ := l.runner().inheritResumeEffort(c.args, c.resume, c.flags, c.opensSession, c.arity)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestNeedsClaudeArityUsesStepLaunchSSOT(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{"empty", nil, false},
		{"builtin flags and equals", []string{"--model=sonnet", "--fallback-model", "haiku", "--autocompact=150000", "--restricted", "--bare", "--bg", "-p", "hi"}, false},
		{"flag-shaped value owned by builtin", []string{"--model", "-i", "--effort", "-x"}, false},
		{"unknown flag after separator", []string{"--model", "opus", "--", "--unknown-flag"}, false},
		{"unknown native option", []string{"--system-prompt", "--version"}, true},
		{"unknown short flag", []string{"-w", "feat"}, true},
	} {
		if got := needsClaudeArity(tc.argv); got != tc.want {
			t.Errorf("%s: needsClaudeArity(%q) = %v, want %v", tc.name, tc.argv, got, tc.want)
		}
	}
}

func TestLaunchEffortUsesProfileDefaultWhenResumeModelRejected(t *testing.T) {
	dir := realTempDir(t)
	profiles := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "target.conf"),
		[]byte("type=sub\nemail=a@b.c\neffort=low\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: dir, profileDirs: profiles}
	arity := map[string]string{"--effort": "value"}

	// Normal resume keeps conversation effort (launchEffort skips).
	gotNormal, _ := (runtimePrep{session: l.runner()}).launchEffort(launchPlan{
		name:         "target",
		args:         []string{"--resume", "s1"},
		arity:        arity,
		flags:        launchFlags{Resuming: true},
		opensSession: true,
	})
	if !reflect.DeepEqual(gotNormal, []string{"--resume", "s1"}) {
		t.Fatalf("normal resume args = %q, want no saved effort injected", gotNormal)
	}

	// Resume whose carried model was rejected falls back to target profile's saved effort.
	gotFallback, _ := (runtimePrep{session: l.runner()}).launchEffort(launchPlan{
		name:         "target",
		args:         []string{"--resume", "s1"},
		arity:        arity,
		flags:        launchFlags{Resuming: true},
		opensSession: true,
		model:        launchPlanModel{resumeModelRejected: true},
	})
	if !reflect.DeepEqual(gotFallback, []string{"--resume", "s1", "--effort", "low"}) {
		t.Fatalf("rejected-model resume args = %q, want [--resume s1 --effort low]", gotFallback)
	}
}
