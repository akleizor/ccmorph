package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/profile"
)

// GH-370: the set form's warning trusted the discovered table — empty whenever
// no model could be sized — so a model the gateway lists was warned about like
// a made-up name. It now asks the route's own listing, the one `ccmorph models`
// reads. The gateway-listed, mapped and unreadable-listing cases are the zsh
// suite's (fake curl, tests/ccmorph_test.zsh); these are the cases decided
// without a fetch.
func TestTheUnlistedModelWarningAsksTheRouteThatCannotBeAskedOffline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := &launcher{dir: dir}
	// A provider's catalogue is not readable with the profile's own credentials,
	// so the record its probe fills is the evidence: a bridge refuses Anthropic
	// ids, and an unprobed id — a made-up name or the provider's own — is warned
	// with the probe that would list it.
	write("b", "type=provider\nprovider=codex\n")
	for _, model := range []string{"claude-opus-5-5", "gpt-5", "nosuch-model"} {
		for _, value := range []string{"100k", "64000"} {
			msg := l.verbs().unlistedWarning("b", model, value)
			for _, needle := range []string{
				"'" + model + "' is not listed by b",
				"the limit is saved for when it appears",
				"ccmorph models b",
			} {
				if !strings.Contains(msg, needle) {
					t.Fatalf("provider warning for %s at %s is missing %q: %q", model, value, needle, msg)
				}
			}
		}
	}
	// auto pins nothing, so there is nothing to warn about.
	if msg := l.verbs().unlistedWarning("b", "claude-opus-5-5", "auto"); msg != "" {
		t.Fatalf("auto must not warn: %q", msg)
	}
}

// #449 (from #268, #372, #390): both not-served sentences named `ccmorph
// models` for every kind, but models refuses a sub or token profile, and probe
// refuses them too. Both API-key and provider profiles answer `ccmorph models`.
// Each sentence names the verb its profile accepts.
func TestTheNotServedAdviceNamesAVerbTheProfileAccepts(t *testing.T) {
	t.Parallel()
	cases := []struct{ typ, want, refused string }{
		{"apikey", "ccmorph models gw", ""},
		{"provider", "ccmorph models gw", ""},
		{"sub", "ccmorph set gw model -i", "ccmorph models gw"},
		{"token", "ccmorph set gw model -i", "ccmorph models gw"},
	}
	for _, c := range cases {
		sentences := map[string]string{
			"read":  notServedAdvice("m-1", "gw", c.typ),
			"write": unlistedWarningText("m-1", "gw", c.typ),
		}
		for form, msg := range sentences {
			if !strings.Contains(msg, c.want) {
				t.Errorf("%s form for %s must name %q: %q", form, c.typ, c.want, msg)
			}
			if c.refused != "" && strings.Contains(msg, c.refused) {
				t.Errorf("%s form for %s names a verb that refuses it, %q: %q", form, c.typ, c.refused, msg)
			}
			if c.typ == "sub" || c.typ == "token" {
				if strings.Contains(msg, "ccmorph models probe gw") {
					t.Errorf("%s form for %s names probe, which refuses it (#390): %q", form, c.typ, msg)
				}
			}
		}
	}
}

// GH-561: both the save and the read forms of `models context` run in-process
// through windowCall without spawning ccmorph, pinning
// MODEL_WINDOW_PROFILE_CONF to the target profile and dropping any ambient
// CLAUDE_CODE_MAX_CONTEXT_TOKENS ceiling.
func TestBothContextFormsSpellOneCoreCallIssue561(t *testing.T) {
	dir := t.TempDir()
	libexec, binDir := filepath.Join(dir, "libexec"), filepath.Join(dir, "bin")
	for _, d := range []string{libexec, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(dir, "argv.log")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '" + logPath + "'\nexit 99\n"
	if err := os.WriteFile(filepath.Join(binDir, "ccmorph"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := storeTestLauncher(t, "ctx",
		"type=apikey\nbase_url=https://gw.test\napi_key={{SECRET_p9v3h8dqz2w4}}\n", "")
	l.libexec = libexec
	decoyConf := filepath.Join(dir, "decoy.conf")
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "ctx")
	t.Setenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "999999")
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", decoyConf)

	for _, row := range []struct {
		args []string
		want string
	}{
		{[]string{"ctx", "claude-opus-5", "256000"}, "context set to 256000 tokens"},
		{[]string{"ctx", "claude-opus-5"}, "256,000 tokens · set by hand"},
		{[]string{"ctx", "claude-opus-5", "auto"}, "context set to automatic"},
		{[]string{"ctx", "claude-opus-5"}, "200,000 tokens"},
	} {
		out, rc := captureStdout(t, func() int { return l.verbs().context(row.args) })
		if rc != 0 || !strings.Contains(out, row.want) || strings.Contains(out, "999,999") {
			t.Fatalf("context %v: rc=%d out=%q want=%q", row.args, rc, out, row.want)
		}
	}
	if _, err := os.Stat(decoyConf); !os.IsNotExist(err) {
		t.Fatalf("save form wrote to ambient MODEL_WINDOW_PROFILE_CONF %q", decoyConf)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		got, _ := os.ReadFile(logPath)
		t.Fatalf("models context spawned ccmorph unexpectedly: %q", got)
	}
}

// GH-370: the warning was one line of 140 cells, so an 80-column terminal broke
// it inside "Check". Wrapped to 80, no line may be wider, and the words must be
// exactly the single line's words: wrapping re-breaks lines, it never splits or
// drops a word (#364's rule).
func TestTheUnlistedModelWarningNeverCutsAWordAtEightyColumns(t *testing.T) {
	t.Parallel()
	msg := unlistedWarningText("alpha-sonnet-1", "work", "apikey")
	single := strings.Join(warnLines(msg, 32767), "\n") // a piped stderr keeps one line
	if single != "ccmorph: warning: "+msg {
		t.Fatalf("piped: %q", single)
	}
	wrapped := warnLines(msg, 80)
	if len(wrapped) < 2 {
		t.Fatalf("a 140-cell warning must wrap at 80 columns: %q", wrapped)
	}
	for _, line := range wrapped {
		if ui.Cells(line) > 80 {
			t.Errorf("line of %d cells: %q", ui.Cells(line), line)
		}
	}
	if got, want := strings.Join(strings.Fields(strings.Join(wrapped, "\n")), " "),
		strings.Join(strings.Fields(single), " "); got != want {
		t.Errorf("wrapping lost or cut words:\n got: %q\nwant: %q", got, want)
	}
	if lines := warnLines("", 80); len(lines) != 0 {
		t.Errorf("an empty warning prints nothing: %q", lines)
	}
}

// TestContextEnvHonoursUserAutoCompactFlag proves that when the caller passes
// native --autocompact, contextEnv suppresses CLAUDE_CODE_AUTO_COMPACT_WINDOW
// and CLAUDE_AUTOCOMPACT_PCT_OVERRIDE and leaves settings.json autoCompactWindow
// untouched (projecting none on a fresh profile while preserving previously
// derived values on a warm profile for concurrent sessions).
func TestContextEnvHonoursUserAutoCompactFlag(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "gw")
	t.Setenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "")
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CCMORPH_TASK", "")
	t.Setenv("CCMORPH_ATTEMPT", "")
	l := storeTestLauncher(t, "gw",
		"type=apikey\nbase_url=https://gw.test\ncontext_window.model-a=131072\n", "")
	l.env.launchEnv = profile.LaunchEnv()
	settingsPath := filepath.Join(l.profileDirs, "gw", "settings.json")

	penv := []string{"ANTHROPIC_BASE_URL=https://gw.test", "ANTHROPIC_MODEL=model-a"}
	outEnv, ok := l.ctx().contextEnv("gw", penv, "", "model-a", "", false, true, false, false, true)
	if !ok {
		t.Fatal("contextEnv returned false under userAutoCompact=true")
	}
	if envHas(outEnv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
		t.Fatalf("userAutoCompact must not inject CLAUDE_CODE_AUTO_COMPACT_WINDOW: %v", outEnv)
	}
	if envHas(outEnv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE") {
		t.Fatalf("userAutoCompact must not inject CLAUDE_AUTOCOMPACT_PCT_OVERRIDE: %v", outEnv)
	}
	if gen := mustReadFile(t, settingsPath); strings.Contains(gen, "autoCompactWindow") {
		t.Fatalf("fresh profile under userAutoCompact must not project autoCompactWindow:\n%s", gen)
	}

	// Control check: without --autocompact, the same sized model projects autoCompactWindow.
	outDefault, ok := l.ctx().contextEnv("gw", penv, "", "model-a", "", false, true, false, false, false)
	if !ok {
		t.Fatal("contextEnv returned false under userAutoCompact=false")
	}
	if !envHas(outDefault, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE") {
		t.Fatalf("default launch should inject CLAUDE_AUTOCOMPACT_PCT_OVERRIDE: %v", outDefault)
	}
	if genDefault := mustReadFile(t, settingsPath); !strings.Contains(genDefault, `"autoCompactWindow": 131072`) {
		t.Fatalf("default launch should project autoCompactWindow 131072 into settings.json:\n%s", genDefault)
	}

	// Warm profile: a subsequent --autocompact launch still suppresses both env
	// vars (including explicit-model CLAUDE_CODE_AUTO_COMPACT_WINDOW) while keeping
	// the previously derived settings.json intact for concurrent default sessions.
	outWarm, ok := l.ctx().contextEnv("gw", penv, "model-a", "model-a", "", false, true, false, false, true)
	if !ok {
		t.Fatal("contextEnv returned false on warm profile under userAutoCompact=true")
	}
	if envHas(outWarm, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
		t.Fatalf("warm userAutoCompact must not inject CLAUDE_CODE_AUTO_COMPACT_WINDOW: %v", outWarm)
	}
	if envHas(outWarm, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE") {
		t.Fatalf("warm userAutoCompact must not inject CLAUDE_AUTOCOMPACT_PCT_OVERRIDE: %v", outWarm)
	}
	if genWarm := mustReadFile(t, settingsPath); !strings.Contains(genWarm, `"autoCompactWindow": 131072`) {
		t.Fatalf("warm userAutoCompact should keep existing derived autoCompactWindow untouched:\n%s", genWarm)
	}
}

// GH-1138: the set form's warning dropped the refusals its reads returned —
// readQuiet swallowed a conf the save accepted but the validator refuses (an
// unknown key), and the merged provider record swallowed its own read error.
// A model the route does not carry was then pinned with no word, while
// `ccmorph quota` gives that same conf the skip line. The warning now names
// the refused conf (INTENT 8): the set path tells the truth the drop hid.
func TestTheUnlistedModelWarningNamesAProfileWhoseConfItCannotRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	body := "type=provider\nprovider=codex\nbogus_key=x\n" // the save takes it; the validator refuses it
	if err := os.WriteFile(filepath.Join(dir, "b.conf"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: dir}
	if _, ok := l.readQuiet("b"); ok {
		t.Fatal("the probe's premise: this conf must be one the reader refuses")
	}
	msg := l.verbs().unlistedWarning("b", "nosuch-model", "100000")
	want := "skipping invalid profile 'b' — remove the unknown key 'bogus_key' from b.conf, or delete it: ccmorph rm b"
	if msg != want {
		t.Fatalf("refused conf answers %q, want the skip line %q", msg, want)
	}
}

// The sizing probe keeps off a libexec core it could not exec: the non-exec
// name starts no probe, and the executable one starts exactly the one, joined
// before the test returns (awaitProbes leaves nothing of its own behind).
func TestProbeNudgeStartsOnlyAnExecutableCore(t *testing.T) {
	t.Parallel()
	probesWith := func(t *testing.T, mode os.FileMode) int {
		dir := t.TempDir()
		libexec, binDir := filepath.Join(dir, "libexec"), filepath.Join(dir, "bin")
		for _, d := range []string{libexec, binDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		core := filepath.Join(binDir, "ccmorph")
		// Hold syscall.ForkLock across open+write+close so a concurrent t.Parallel() fork
		// on Linux cannot inherit the write fd and trigger ETXTBSY (golang/go#22315);
		// matches cli/ops/adapter_start_test.go:fakeCore.
		syscall.ForkLock.Lock()
		err := os.WriteFile(core, []byte("#!/bin/sh\nexit 0\n"), 0o600)
		syscall.ForkLock.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(core, mode); err != nil { // pin the mode: WriteFile filters it through the host umask
			t.Fatal(err)
		}
		l := &launcher{libexec: libexec, logPath: filepath.Join(dir, "launch.log"), launcherPID: os.Getpid()}
		session := l.runner()
		session.startProbe("p")
		l.mu.Lock()
		n := len(l.run.probes)
		l.mu.Unlock()
		session.awaitProbes()
		return n
	}
	if n := probesWith(t, 0o644); n != 0 {
		t.Errorf("a core without an exec bit started %d probes, want none", n)
	}
	if n := probesWith(t, 0o755); n != 1 {
		t.Errorf("an executable core started %d probes, want the one", n)
	}
}
