package settingscompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	canonical, profile, shared string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{filepath.Join(dir, "claude", "settings.json"), filepath.Join(dir, "profile"), filepath.Join(dir, "policy.json")}
	write(t, f.canonical, "{}")
	if err := os.MkdirAll(f.profile, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) run(command string) (int, string) {
	var stderr bytes.Buffer
	args := []string{command, f.profile, "--canonical", f.canonical}
	if command == "materialize" {
		args = append(args, "--saved", "{}")
	}
	code := Main(args, &stderr)
	return code, stderr.String()
}

func (f fixture) linkPolicy(t *testing.T, policy string) {
	t.Helper()
	write(t, f.shared, policy)
	if err := os.Symlink(f.shared, filepath.Join(f.profile, PolicyFile)); err != nil {
		t.Fatal(err)
	}
}

const sandbox = `{"sandbox":{"enabled":true,"filesystem":{"denyRead":["~/Documents"]}}}`

func settingsBytes(t *testing.T, f fixture) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.profile, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Python: test_a_policy_read_failure_preserves_the_generated_sandbox (issues 308, 318).
func TestPolicyReadFailurePreservesTheGeneratedSandbox(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		replacement bool
	}{
		{"disappearing-target", fs.ErrNotExist, false},
		{"unreadable-target", &fs.PathError{Op: "open", Err: syscall.EACCES}, false},
		{"replaced-policy", fs.ErrNotExist, true},
		{"other-read-error", errors.New("boom"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.linkPolicy(t, sandbox)
			if code, stderr := f.run("materialize"); code != 0 {
				t.Fatalf("first projection: %d %s", code, stderr)
			}
			before := settingsBytes(t, f)
			policy := filepath.Join(f.profile, PolicyFile)
			real := readFile
			readFile = func(path string) ([]byte, error) {
				if path == policy {
					if c.replacement {
						if err := os.Rename(f.shared, policy); err != nil {
							t.Fatal(err)
						}
					}
					return nil, c.err
				}
				return real(path)
			}
			defer func() { readFile = real }()
			code, stderr := f.run("materialize")
			if code != 3 || !strings.Contains(stderr, "settings.policy.json") {
				t.Fatalf("want exit 3 naming the policy, got %d %q", code, stderr)
			}
			if !bytes.Equal(settingsBytes(t, f), before) {
				t.Fatal("settings.json changed")
			}
			if !strings.Contains(string(before), `"denyRead"`) {
				t.Fatal("the generated settings lost the sandbox")
			}
		})
	}
}

func TestMaterializeNamesBadSettingsFiles(t *testing.T) {
	type testCase struct{ name, fault string }
	cases := []testCase{{lockFile, "fifo"}}
	for _, name := range []string{GeneratedFile, LayerFile, BaseFile} {
		cases = append(cases, testCase{name, "fifo"}, testCase{name, "json"})
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.fault, func(t *testing.T) {
			f := newFixture(t)
			path := filepath.Join(f.profile, tc.name)
			want := "invalid JSON"
			if tc.fault == "fifo" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
				want = (&os.PathError{Op: "open", Path: path, Err: paths.ErrNotRegular}).Error()
			} else {
				write(t, path, "{")
			}
			type result struct {
				code   int
				stderr string
			}
			done := make(chan result, 1)
			go func() {
				code, stderr := f.run("materialize")
				done <- result{code, stderr}
			}()
			select {
			case r := <-done:
				if r.code == 0 || !strings.Contains(r.stderr, path) || !strings.Contains(r.stderr, want) {
					t.Fatalf("expected %q for %s, got %d %q", want, path, r.code, r.stderr)
				}
			case <-time.After(paths.LockWait):
				t.Fatalf("materialize blocked on %s", path)
			}
		})
	}
}

func TestMaterializeReportsHeldSettingsLock(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.profile, lockFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := paths.OpenLockedFile(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	type result struct {
		code   int
		stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, stderr := f.run("materialize")
		done <- result{code, stderr}
	}()
	select {
	case got := <-done:
		if got.code == 0 || !strings.Contains(got.stderr, path+": lock busy") {
			t.Fatalf("materialize = %d %q; want busy error for %s", got.code, got.stderr, path)
		}
	case <-time.After(2 * paths.LockWait):
		lock.Close()
		<-done
		t.Fatalf("materialize blocked on %s", path)
	}
}

func TestMaterializeReadsBaseFileOncePerPass(t *testing.T) {
	f := newFixture(t)
	var stderr bytes.Buffer
	// Seed settings.json and settings.base.json with both top-level ACW and per-model ACW.
	if code := Main([]string{
		"materialize", f.profile,
		"--canonical", f.canonical,
		"--saved", "{}",
		"--acw", "200000",
		"--model-acw", `{"claude-sonnet-5-5":180000}`,
	}, &stderr); code != 0 {
		t.Fatalf("seed materialize: %d %s", code, stderr.String())
	}
	basePath := filepath.Join(f.profile, BaseFile)
	baseReads := 0
	real := readFile
	readFile = func(path string) ([]byte, error) {
		if path == basePath {
			baseReads++
		}
		return real(path)
	}
	defer func() { readFile = real }()

	// Steady-state materialize with no --acw / --model-acw (e.g. explicit --model,
	// --resume, or --autocompact): capture, ACW carry-over, and saveBase must share
	// the single read of settings.base.json under the directory lock.
	if code, errOut := f.run("materialize"); code != 0 {
		t.Fatalf("steady-state materialize: %d %s", code, errOut)
	}
	if baseReads != 1 {
		t.Fatalf("settings.base.json read %d times in one materialize pass, want 1", baseReads)
	}
	got := string(settingsBytes(t, f))
	if !strings.Contains(got, `"autoCompactWindow": 200000`) || !strings.Contains(got, `"autoCompactWindow": 180000`) {
		t.Fatalf("steady-state materialize lost carried ACW values: %s", got)
	}
}

// Python: test_a_policy_sharing_canonicals_deny_list_still_counts_as_carried.
func TestPolicySharingCanonicalsDenyListCountsAsCarried(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"permissions":{"deny":["Bash(shutdown*)"]}}`)
	f.linkPolicy(t, `{"permissions":{"deny":["Read(~/.ssh/**)"]}}`)
	if code, stderr := f.run("materialize"); code != 0 {
		t.Fatal(code, stderr)
	}
	policy := readPolicy(f.profile)
	if !carriesPolicy(f.profile, policy) {
		t.Fatal("policy deny rule is in settings.json but was not counted as carried")
	}
}

// Python: test_a_crash_while_deciding_the_fallback_refuses_issue_420.
func TestACrashWhileDecidingTheFallbackRefuses(t *testing.T) {
	f := newFixture(t)
	f.linkPolicy(t, sandbox)
	if code, stderr := f.run("materialize"); code != 0 {
		t.Fatal(code, stderr)
	}
	before := settingsBytes(t, f)
	lock := filepath.Join(f.profile, lockFile)
	os.Remove(lock)
	if err := os.MkdirAll(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	real := readPolicyFn
	readPolicyFn = func(dir string) *obj { panic(errors.New("cannot hold the policy")) }
	defer func() { readPolicyFn = real }()
	code, stderr := f.run("materialize")
	if code != 3 || !strings.Contains(stderr, "settings.policy.json") {
		t.Fatalf("want exit 3, got %d %q", code, stderr)
	}
	if !bytes.Equal(settingsBytes(t, f), before) {
		t.Fatal("settings.json changed")
	}
}

func TestMalformedTombstonesFailTheProjection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, filepath.Join(f.profile, LayerFile), readFixture(t, "layer-null-tombstones.json"))
	code, stderr := f.run("materialize")
	if code != 1 || !strings.Contains(stderr, establishedTombstoneKey(t)) {
		t.Fatalf("got %d %q", code, stderr)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "the following arguments are required: command"},
		{[]string{"nope"}, "invalid choice"},
		{[]string{"materialize"}, "the following arguments are required: profile_dir"},
		{[]string{"fold", "p", "--bogus"}, "unrecognized arguments: --bogus"},
		// GH-487 pins the flag-spelling rules the shared argparse helper now
		// owns, through Main's own errors: a unique prefix resolves (--mapp was
		// accepted as --mapping and ate the positional, so the complaint is the
		// missing profile_dir), and a value-taking option at the end of argv
		// says "expected one argument".
		{[]string{"fold", "--mapp", "x"}, "the following arguments are required: profile_dir"},
		{[]string{"materialize", "p", "--saved"}, "argument --saved: expected one argument"},
	} {
		var stderr bytes.Buffer
		if code := Main(tc.args, &stderr); code != 2 {
			t.Errorf("%v: exit %d", tc.args, code)
		}
		if !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%v: stderr %q does not contain %q", tc.args, stderr.String(), tc.want)
		}
	}
}

func TestFoldKeepsClaudeEditsInTheLayer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"theme":"dark"}`)
	if code, stderr := f.run("materialize"); code != 0 {
		t.Fatal(code, stderr)
	}
	write(t, filepath.Join(f.profile, "settings.json"), `{"theme":"dark","verbose":true}`)
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatal(code, stderr)
	}
	layer, _ := os.ReadFile(filepath.Join(f.profile, LayerFile))
	// The rewritten settings lost the projection's status line (#275), so the
	// fold records that deletion too: the next projection leaves it out.
	want := readFixture(t, "fold-layer.json")
	if got := string(layer); got != want {
		t.Fatalf("layer = %q, want %q", layer, want)
	}
}

// #185: the history cleanupPeriodDays prunes is now shared by every profile,
// so a profile layer's old per-profile value must not decide it — the base
// settings' value (or their silence) wins, as CHANGELOG.md already claims.
func TestAProfileLayerNeverOverridesTheBaseCleanupPeriod(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, canonical, layer, want string }{
		{"a layer value is ignored", `{"cleanupPeriodDays":30}`, `{"cleanupPeriodDays":5}`, "30"},
		{"a layer value is dropped with no base value", `{}`, `{"cleanupPeriodDays":5}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			write(t, f.canonical, tc.canonical)
			write(t, filepath.Join(f.profile, LayerFile), tc.layer)
			if code, stderr := f.run("materialize"); code != 0 {
				t.Fatalf("materialize exited %d: %s", code, stderr)
			}
			var got map[string]any
			if err := json.Unmarshal(settingsBytes(t, f), &got); err != nil {
				t.Fatal(err)
			}
			v, present := got["cleanupPeriodDays"]
			if tc.want == "" {
				if present {
					t.Fatalf("a shared profile must not carry a layer cleanupPeriodDays: %v", v)
				}
				return
			}
			n, ok := v.(float64)
			if !ok || int(n) != 30 {
				t.Fatalf("composed cleanupPeriodDays = %v, want %s", v, tc.want)
			}
		})
	}
}

// --- the launch's usage hook ---------------------------------------------------------

const usageHook = "/libexec/ccmorph-core usage-row --profile 'work' --pricing 'anthropic'"

func (f fixture) materialize(t *testing.T, hook string) {
	t.Helper()
	var stderr bytes.Buffer
	args := []string{"materialize", f.profile, "--canonical", f.canonical, "--saved", "{}"}
	if hook != "" {
		args = append(args, "--usage-hook", hook)
	}
	if code := Main(args, &stderr); code != 0 {
		t.Fatalf("materialize exited %d: %s", code, stderr.String())
	}
}

// stopCommands is every command the generated settings' Stop list runs.
func stopCommands(t *testing.T, f fixture) []string {
	t.Helper()
	var doc struct {
		Hooks struct {
			Stop []struct {
				Hooks []struct{ Command string } `json:"hooks"`
			} `json:"Stop"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range doc.Hooks.Stop {
		for _, h := range e.Hooks {
			out = append(out, h.Command)
		}
	}
	return out
}

func TestMaterializeAddsTheUsageHookOnceAfterTheUsers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`)
	f.materialize(t, usageHook)
	f.materialize(t, usageHook)
	if got := stopCommands(t, f); len(got) != 2 || got[0] != "say done" || got[1] != usageHook {
		t.Fatalf("Stop = %q", got)
	}
	// The hook is the launch's, never the user's layer: a fold must not save it.
	var stderr bytes.Buffer
	if code := Main([]string{"fold", f.profile, "--canonical", f.canonical}, &stderr); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr.String())
	}
	layer, err := os.ReadFile(filepath.Join(f.profile, LayerFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if strings.Contains(string(layer), "usage-row") {
		t.Fatalf("a fold wrote the usage hook into the layer: %s", layer)
	}
	// The canonical settings are the user's file: untouched.
	if b, _ := os.ReadFile(f.canonical); !strings.Contains(string(b), "say done") || strings.Contains(string(b), "usage-row") {
		t.Fatalf("canonical = %s", b)
	}
}

// A session's last response reaches the transcript after its last Stop, so only
// SessionEnd can record it; SessionStart marks where this launch begins reading,
// so a resumed transcript's history is not charged to it. A launch without a
// hook must remove all three.
func TestUsageHookCoversSessionEndAndLeavesWithIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"hooks":{"SessionEnd":[{"hooks":[{"type":"command","command":"say bye"}]}]}}`)
	f.materialize(t, usageHook)
	f.materialize(t, usageHook)
	got := string(settingsBytes(t, f))
	if strings.Count(got, "usage-row") != 3 || !strings.Contains(got, `"SessionEnd"`) || !strings.Contains(got, `"SessionStart"`) {
		t.Fatalf("want one usage hook in each of SessionStart, Stop and SessionEnd: %s", got)
	}
	f.materialize(t, "")
	got = string(settingsBytes(t, f))
	if strings.Contains(got, "usage-row") || !strings.Contains(got, "say bye") {
		t.Fatalf("after a launch with no hook: %s", got)
	}
}

// A core path the launch shell-quotes (a home with a space) is still ccmorph's
// own command: the first-run capture must not fold it into the user's layer, and
// a launch with no hook must remove it.
func TestAQuotedCorePathIsStillTheLaunchsHook(t *testing.T) {
	t.Parallel()
	quoted := "'/Users/a b/libexec/ccmorph-core' usage-row --profile 'work' --pricing 'anthropic'"
	for _, hook := range []string{usageHook, quoted} {
		t.Run(hook, func(t *testing.T) {
			f := newFixture(t)
			write(t, f.canonical, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`)
			f.materialize(t, hook)
			// The first-run capture is where a hook it cannot recognize lands in
			// the user's layer; drop the cache so the next launch takes it.
			for _, name := range []string{BaseFile, LayerFile} {
				if err := os.Remove(filepath.Join(f.profile, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
			}
			f.materialize(t, hook)
			f.materialize(t, hook)
			if got := stopCommands(t, f); len(got) != 2 || got[0] != "say done" || got[1] != hook {
				t.Fatalf("Stop = %q", got)
			}
			// A direct launch asks for no hook: the old one must go.
			f.materialize(t, "")
			if got := stopCommands(t, f); len(got) != 1 || got[0] != "say done" {
				t.Fatalf("after a launch with no hook: Stop = %q", got)
			}
		})
	}
}

// Only the command the launcher builds, word for word, is ccmorph's hook. A
// user's own command that merely mentions the verb — a wrapper, a redirect, a
// command plus something after it — is theirs.
func TestIsUsageCommandMatchesOnlyTheLaunchersCommand(t *testing.T) {
	t.Parallel()
	core := func(path string) string {
		return path + " usage-row --profile work --pricing anthropic"
	}
	ours := []string{
		usageHook,
		"'/Users/a b/libexec/ccmorph-core' usage-row --profile 'work' --pricing 'anthropic'",
		"/opt/cc/libexec/ccmorph-core usage-row --profile sub --pricing any",
		"'/Users/o'\\''n/libexec/ccmorph-core' usage-row --profile work --pricing anthropic",
		"$HOME/.config/ccmorph/libexec/ccmorph-core usage-row --profile gw --pricing anthropic",
	}
	for _, c := range ours {
		if !isUsageCommand(c) {
			t.Errorf("not recognized as the launcher's: %q", c)
		}
	}
	theirs := []string{
		"sh -c 'ccmorph-core usage-row --profile work >> ~/usage.log'",
		"ccmorph-core usage-row --profile work >> ~/usage.log",
		core("echo /x/ccmorph-core"),
		core("/x/ccmorph-core") + "; say hi",
		core("/x/not-ccmorph-core"),
		"ccmorph-core usage-row --profile work",
	}
	for _, c := range theirs {
		if isUsageCommand(c) {
			t.Errorf("a user's command read as the launcher's: %q", c)
		}
	}
}

// GH-638: the matcher is built from the builder's word shapes, so every command
// the builder writes is ccmorph's own — including a core path, profile or
// pricing value that has to be quoted. A table that edits either spelling alone
// fails here.
func TestUsageHookCommandRoundTripsThroughTheMatcher(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ core, profile, pricing string }{
		{"/opt/cc/libexec/ccmorph-core", "work", "anthropic"},
		{"/opt/cc/libexec/ccmorph-core", "work", "any"},
		{"/Users/a b/libexec/ccmorph-core", "work", "anthropic"},
		{"/Users/o'brien/libexec/ccmorph-core", "work", "any"},
		{"$HOME/bin/ccmorph-core", "sub", "provider slice"},
		{"~/bin/ccmorph-core", "sub", "o'brien"},
	} {
		command := UsageHookCommand(c.core, c.profile, c.pricing)
		if !isUsageCommand(command) {
			t.Errorf("the builder wrote a command the matcher refuses: %q", command)
		}
	}
}

// #987: a launch built outside the install, with no installed core to name,
// hands the profile's own usage hook back unchanged so the fold leaves it
// where it found it. LiveUsageHook is the reader for that hand-back: the
// command ccmorph wrote, verbatim, or "" — a user's own hook, an empty or
// unparseable document included, is never handed back as ccmorph's.
func TestLiveUsageHookReadsBackWhatTheBuilderWrote(t *testing.T) {
	t.Parallel()
	command := UsageHookCommand("/opt/ccmorph/libexec/ccmorph-core", "sub", "anthropic")
	settings := `{"model":"x","hooks":{"Stop":[{"hooks":[{"type":"command",` +
		`"command":"echo mine"}]},{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`
	if got := LiveUsageHook([]byte(settings)); got != command {
		t.Errorf("LiveUsageHook = %q, want %q", got, command)
	}
	for _, settings := range []string{
		`{}`,
		`{"hooks":{}}`,
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo mine"}]}]}}`,
		`{"hooks":{"Stop":"not a list"}}`,
		`not json`,
	} {
		if got := LiveUsageHook([]byte(settings)); got != "" {
			t.Errorf("LiveUsageHook(%s) = %q, want none", settings, got)
		}
	}
}

// A user's hook that wraps the usage verb is theirs: a launch must keep running
// it, and a fold must not save it away.
func TestAUsersHookEmbeddingTheUsageVerbSurvives(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const wrapper = `sh -c 'ccmorph-core usage-row --profile work >> ~/usage.log'`
	write(t, f.canonical, `{}`)
	// A settings.json that predates ccmorph: the first launch captures its hooks
	// as the user's layer.
	write(t, filepath.Join(f.profile, "settings.json"),
		`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":`+
			`"sh -c 'ccmorph-core usage-row --profile work >> ~/usage.log'"}]}]}}`)
	f.materialize(t, usageHook)
	got := stopCommands(t, f)
	if len(got) != 2 || got[0] != wrapper || got[1] != usageHook {
		t.Fatalf("Stop = %q", got)
	}
	// The fold runs on every launch: the user's hook stays in their layer.
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	layer, err := os.ReadFile(filepath.Join(f.profile, LayerFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layer), "~/usage.log") {
		t.Fatalf("the fold dropped the user's hook from the layer: %s", layer)
	}
	f.materialize(t, usageHook)
	if got := stopCommands(t, f); len(got) != 2 || got[0] != wrapper {
		t.Fatalf("the launch after the fold lost the user's hook: Stop = %q", got)
	}
}

func TestMaterializeWithoutAHookRemovesTheOldOneAndKeepsTheUsers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`)
	f.materialize(t, usageHook)
	// A direct or API-key launch asks for no hook; the previous launch's must go.
	f.materialize(t, "")
	if got := stopCommands(t, f); len(got) != 1 || got[0] != "say done" {
		t.Fatalf("Stop = %q", got)
	}
	// With no user hook either, the list does not linger empty.
	f2 := newFixture(t)
	f2.materialize(t, usageHook)
	f2.materialize(t, "")
	var doc map[string]any
	json.Unmarshal(settingsBytes(t, f2), &doc)
	if hooks, ok := doc["hooks"].(map[string]any); ok {
		if _, ok := hooks["Stop"]; ok {
			t.Fatalf("an empty Stop list survived: %v", hooks)
		}
	}
}

// --- the profile's status line --------------------------------------------------------

// namedFixture is a fixture whose profile directory carries a profile's name:
// the status line a projection adds names that directory (#275).
func namedFixture(t *testing.T, name string) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{filepath.Join(dir, "claude", "settings.json"), filepath.Join(dir, name), filepath.Join(dir, "policy.json")}
	write(t, f.canonical, "{}")
	if err := os.MkdirAll(f.profile, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// statusLineField is one field of the generated settings' status line, "" when
// there is no status line.
func statusLineField(t *testing.T, f fixture, field string) string {
	t.Helper()
	var doc struct {
		StatusLine map[string]any `json:"statusLine"`
	}
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	s, _ := doc.StatusLine[field].(string)
	return s
}

// statusLineCommand is the command the generated settings' status line runs.
func statusLineCommand(t *testing.T, f fixture) string {
	t.Helper()
	return statusLineField(t, f, "command")
}

// noticeCommands are the profile-naming session-start hooks in the generated
// settings: the notice a profile with its own status line gets instead of one.
func noticeCommands(t *testing.T, f fixture) []string {
	t.Helper()
	var doc struct {
		Hooks struct {
			SessionStart []struct {
				Hooks []struct{ Command string } `json:"hooks"`
			}
		} `json:"hooks"`
	}
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range doc.Hooks.SessionStart {
		for _, h := range e.Hooks {
			if h.Command == noticeCommand {
				out = append(out, h.Command)
			}
		}
	}
	return out
}

// editSettings changes the generated settings the way Claude Code does: read
// the document, change it, write it back.
func editSettings(t *testing.T, f fixture, change func(doc map[string]any)) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	change(doc)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.profile, "settings.json"), string(b))
}

// #275: a running session must show which profile it is on without a command,
// and the one surface Claude Code renders on its own is the status line, so a
// profile without a status line of its own gets one naming it.
func TestMaterializeNamesTheProfileInTheStatusLine(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	f.materialize(t, "")
	if got := statusLineCommand(t, f); got != "printf 'profile: work'" {
		t.Fatalf("statusLine.command = %q", got)
	}
	// The line is the projection's, never the profile's own: a fold must not
	// save it into the layer.
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	layer, err := os.ReadFile(filepath.Join(f.profile, LayerFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(layer), "statusLine") {
		t.Fatalf("a fold saved the projection's status line into the layer: %s", layer)
	}
}

// A user's own status line, wherever they set it, is theirs: the projection
// never replaces it.
func TestAUsersOwnStatusLineWins(t *testing.T) {
	t.Parallel()
	mine := `{"type":"command","command":"~/.bin/line"}`
	for _, where := range []string{"canonical", "layer", "saved"} {
		t.Run(where, func(t *testing.T) {
			f := namedFixture(t, "work")
			switch where {
			case "canonical":
				write(t, f.canonical, `{"statusLine":`+mine+`}`)
			case "layer":
				write(t, filepath.Join(f.profile, LayerFile), `{"statusLine":`+mine+`}`)
			}
			var stderr bytes.Buffer
			args := []string{"materialize", f.profile, "--canonical", f.canonical, "--saved", "{}"}
			if where == "saved" {
				args[5] = `{"statusLine":` + mine + `}`
			}
			if code := Main(args, &stderr); code != 0 {
				t.Fatalf("materialize exited %d: %s", code, stderr.String())
			}
			if got := statusLineCommand(t, f); got != "~/.bin/line" {
				t.Fatalf("%s: statusLine.command = %q", where, got)
			}
		})
	}
}

// Deleting the status line opts out: the fold tombstones it, and the next
// projection leaves the settings without one instead of bringing it back.
func TestDeletingTheStatusLineSticks(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	f.materialize(t, "")
	editSettings(t, f, func(doc map[string]any) { delete(doc, "statusLine") })
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	layer, err := os.ReadFile(filepath.Join(f.profile, LayerFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layer), `"statusLine"`) {
		t.Fatalf("the fold kept no tombstone for the deleted line: %s", layer)
	}
	f.materialize(t, "")
	if got := statusLineCommand(t, f); got != "" {
		t.Fatalf("the projection brought the deleted line back: %q", got)
	}
}

// Editing the projected line makes it the user's: the fold saves it into the
// layer, and the next projection keeps it as written.
func TestEditingTheProjectedStatusLineMakesItTheUsers(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	f.materialize(t, "")
	editSettings(t, f, func(doc map[string]any) {
		sl, ok := doc["statusLine"].(map[string]any)
		if !ok {
			t.Fatal("no status line to edit")
		}
		sl["command"] = "echo mine"
	})
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	layer, err := os.ReadFile(filepath.Join(f.profile, LayerFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layer), "echo mine") {
		t.Fatalf("the fold did not save the edited line: %s", layer)
	}
	f.materialize(t, "")
	if got := statusLineCommand(t, f); got != "echo mine" {
		t.Fatalf("statusLine.command = %q", got)
	}
	// The unchanged type travels with the edited command: a line without its
	// type is invalid, and the fold must not have dropped it as "unchanged".
	if got := statusLineField(t, f, "type"); got != "command" {
		t.Fatalf("the edited status line lost its type: %q", got)
	}
}

// Removing one field of an inherited status line sticks: the fold records the
// removal, and the next projection does not bring the field back from canonical.
func TestRemovingAFieldOfAnInheritedStatusLineSticks(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	write(t, f.canonical, `{"statusLine":{"type":"command","command":"echo context","padding":2}}`)
	f.materialize(t, "")
	editSettings(t, f, func(doc map[string]any) {
		sl, ok := doc["statusLine"].(map[string]any)
		if !ok {
			t.Fatal("no status line to edit")
		}
		delete(sl, "padding")
	})
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	f.materialize(t, "")
	var doc struct {
		StatusLine map[string]any `json:"statusLine"`
	}
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.StatusLine["padding"]; ok {
		t.Fatalf("the removed padding came back: %v", doc.StatusLine)
	}
	if doc.StatusLine["type"] != "command" || doc.StatusLine["command"] != "echo context" {
		t.Fatalf("the rest of the inherited line changed: %v", doc.StatusLine)
	}
}

// A profile that keeps its own status line cannot show the profile there, so
// it gets the profile named once per start (and again on every resume, so after
// a hop) by a session-start hook; a profile with the projected line or none gets
// A user's own statusLine is preserved without injecting a noisy SessionStart
// profile banner, and any legacy noticeCommand hook is stripped on fold.
func TestAUsersOwnStatusLineHasNoSessionStartNotice(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	write(t, f.canonical, `{"statusLine":{"type":"command","command":"~/.bin/line"}}`)
	f.materialize(t, "")
	if got := statusLineCommand(t, f); got != "~/.bin/line" {
		t.Fatalf("statusLine.command = %q", got)
	}
	if n := len(noticeCommands(t, f)); n != 0 {
		t.Fatalf("%d profile notices, want 0", n)
	}
	// Legacy settings.json containing noticeCommand must not fold it into layer.
	editSettings(t, f, func(doc map[string]any) {
		hooks, _ := doc["hooks"].(map[string]any)
		if hooks == nil {
			hooks = map[string]any{}
			doc["hooks"] = hooks
		}
		ss, _ := hooks["SessionStart"].([]any)
		hooks["SessionStart"] = append(ss, map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": noticeCommand}},
		})
	})
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	if layer, _ := os.ReadFile(filepath.Join(f.profile, LayerFile)); strings.Contains(string(layer), "systemMessage") {
		t.Fatalf("a fold saved legacy notice into the layer: %s", layer)
	}
	f.materialize(t, "")
	if n := len(noticeCommands(t, f)); n != 0 {
		t.Fatalf("%d profile notices after re-materialize, want 0", n)
	}
}

func TestTheProjectedStatusLineNeedsNoNotice(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "work")
	f.materialize(t, "")
	if n := len(noticeCommands(t, f)); n != 0 {
		t.Fatalf("%d profile notices beside the projected status line", n)
	}
	editSettings(t, f, func(doc map[string]any) { delete(doc, "statusLine") })
	if code, stderr := f.run("fold"); code != 0 {
		t.Fatalf("fold: %d %s", code, stderr)
	}
	f.materialize(t, "")
	if n := len(noticeCommands(t, f)); n != 0 {
		t.Fatalf("%d profile notices after the person opted out of a status line", n)
	}
}

// The line bakes the directory's name into a single-quoted shell word, so a
// directory whose name is not a profile name gets no line at all.
func TestADirectoryThatIsNotAProfileNameGetsNoStatusLine(t *testing.T) {
	t.Parallel()
	f := namedFixture(t, "od d; rm -rf")
	f.materialize(t, "")
	if got := statusLineCommand(t, f); got != "" {
		t.Fatalf("statusLine.command = %q", got)
	}
}

// #852: the backup prune globs the profile's backups dir, under the
// user-settable profile root, which must stay literal. A root with an
// unclosed `[` made the joined pattern invalid, the ignored error listed
// nothing, and old settings.*.json backups accumulated instead of going.
func TestBackupPruneKeepsExactlyKeepBackupsUnderABracketedProfileDir(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "prof[ile")
	folder := join(root, backupsDir)
	if err := os.MkdirAll(folder, 0o777); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < keepBackups+3; i++ { // older than any new stamp, so they prune first
		name := "settings.20200101T000000." + fmt.Sprintf("%06d", i) + ".json"
		if err := os.WriteFile(join(folder, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	backup(root, []byte("{}"))
	ents, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != keepBackups {
		t.Fatalf("the prune left %d backups under a profile dir holding `[`, want exactly %d", len(ents), keepBackups)
	}
	fresh := 0
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "settings.2020") {
			fresh++ // the just-written backup, stamped now, is the only non-seeded name
		}
	}
	if fresh != 1 {
		t.Fatalf("the prune left %d just-written backups, want the one it just made", fresh)
	}
}

func TestMaterializeStripsProxyEnvFromCanonicalAndProfile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	write(t, f.canonical, `{"env":{"HTTP_PROXY":"http://p.test:3128","http_proxy":"http://p.test:3128","HTTPS_PROXY":"http://p.test:3128","https_proxy":"http://p.test:3128","ALL_PROXY":"socks5://p.test:1080","all_proxy":"socks5://p.test:1080","NO_PROXY":"*","no_proxy":"api.anthropic.com","KEEP_ME":"1"}}`)
	write(t, filepath.Join(f.profile, LayerFile), `{"env":{"HTTPS_PROXY":"http://stale.example:3128","NO_PROXY":"localhost,127.0.0.1,::1","no_proxy":"localhost"}}`)
	f.materialize(t, "")
	var doc map[string]any
	if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
		t.Fatal(err)
	}
	env, _ := doc["env"].(map[string]any)
	for _, banned := range profile.SessionProxyEnv() {
		if _, ok := env[banned]; ok {
			t.Fatalf("projected settings.json must not carry %s (would override launch/edge process env): %v", banned, env)
		}
	}
	if env["KEEP_ME"] != "1" {
		t.Fatalf("non-proxy canonical env lost: %v", env)
	}
}

// Gate (#1403): every proxy URL and exemption variable that ccmorph-rc's edge
// launch writes into the session env must be stripped from projected settings.json,
// because Claude Code's settings.json env overrides the process environment.
func TestMaterializeGateStripsLaunchOwnedProxyVars(t *testing.T) {
	launchOwned := []struct {
		key, val string
	}{
		{"HTTPS_PROXY", "http://127.0.0.1:47670"},
		{"https_proxy", "http://127.0.0.1:47670"},
		{"HTTP_PROXY", "http://127.0.0.1:47670"},
		{"http_proxy", "http://127.0.0.1:47670"},
		{"ALL_PROXY", "http://127.0.0.1:47670"},
		{"all_proxy", "http://127.0.0.1:47670"},
		{"NO_PROXY", "localhost,127.0.0.1,::1"},
		{"no_proxy", "localhost,127.0.0.1,::1"},
	}
	for _, tc := range launchOwned {
		f := newFixture(t)
		write(t, f.canonical, `{"env":{"`+tc.key+`":"`+tc.val+`","OTHER":"ok"}}`)
		f.materialize(t, "")
		var doc map[string]any
		if err := json.Unmarshal(settingsBytes(t, f), &doc); err != nil {
			t.Fatal(err)
		}
		env, _ := doc["env"].(map[string]any)
		if _, ok := env[tc.key]; ok {
			t.Fatalf("launch-owned proxy var %s projected into settings.json (settings.json env overrides edge/launch process env; add %s to profile.SessionProxyEnv)", tc.key, tc.key)
		}
	}
}

func TestBackupCreatesPrivateDirAndFile(t *testing.T) {
	dir := t.TempDir()
	backup(dir, []byte(`{"env":{"SECRET":"val"}}`))
	folder := filepath.Join(dir, backupsDir)
	fi, err := os.Stat(folder)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("backup dir mode = %04o, want 0700", perm)
	}
	files, err := filepath.Glob(filepath.Join(folder, "settings.*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("backups = %v, err = %v", files, err)
	}
	bfi, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if perm := bfi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("backup file mode = %04o, want 0600", perm)
	}
}
