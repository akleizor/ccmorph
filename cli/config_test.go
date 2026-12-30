package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #358: the fold erases every row the value line took, and no more.
func TestValueRowsCountsEveryRowTheValueTook(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		value   string
		columns int
		want    int
	}{
		{"high", 100, 1},
		{"", 80, 1},
		{strings.Repeat("a", 100), 100, 1},
		{strings.Repeat("a", 101), 100, 2},
		{strings.Repeat("a", 200), 100, 2},
		{strings.Repeat("a", 201), 100, 3},
		{"picker-alpha", 10, 2},
	} {
		if got := valueRows(c.value, c.columns); got != c.want {
			t.Errorf("valueRows(%d cells, %d columns) = %d, want %d", len(c.value), c.columns, got, c.want)
		}
	}
}

// #788: --json reads the same before or after the profile. A leading flag moves
// behind the profile slot; every other shape is left exactly as it came.
func TestJSONLastMovesTheFlagBehindTheProfile(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args  []string
		want  []string
		moved bool
	}{
		{nil, nil, false},
		{[]string{"work"}, []string{"work"}, false},
		{[]string{"work", "--json"}, []string{"work", "--json"}, false},
		{[]string{"model", "base_url"}, []string{"model", "base_url"}, false},
		{[]string{"--json"}, []string{"", "--json"}, true},
		{[]string{"--json", "work"}, []string{"work", "--json"}, true},
	} {
		got, moved := jsonLast(c.args)
		if moved != c.moved || strings.Join(got, "\x00") != strings.Join(c.want, "\x00") {
			t.Errorf("jsonLast(%q) = %q, %v; want %q, %v", c.args, got, moved, c.want, c.moved)
		}
	}
}

// GH-1082: only a leading option or separator with extra words gets the
// name-slot diagnostic. Help, other verbs and other add refusals are unchanged.
func TestAddRefusalNamesTheMisusedWord(t *testing.T) {
	for _, c := range []struct {
		words []string
		code  int
		msg   string
		usage bool
	}{
		{[]string{"add", "--type", "apikey", "fl10"}, 1, "unknown option '--type'", true},
		{[]string{"add", "--type", "apikey"}, 1, "unknown option '--type'", true},
		{[]string{"add", "--", "fl16"}, 1, "unexpected argument '--'", true},
		{[]string{"add", "a", "b"}, 2, "unexpected argument 'b'", true},
		{[]string{"add", "a", "--type"}, 2, "unexpected argument '--type'", true},
		{[]string{"add", "--type"}, 1, "invalid profile name '--type':", false},
		{[]string{"add", "-x"}, 1, "invalid profile name '-x':", false},
		{[]string{"add", "a.b"}, 1, "invalid profile name 'a.b':", false},
		{[]string{"add", "a.b", "extra"}, 2, "unexpected argument 'extra'", true},
		{[]string{"add", "--help"}, 0, "", false},
		{[]string{"add", "--type", "apikey", "--help"}, 0, "", false},
		{[]string{"login", "--type", "apikey"}, 2, "unexpected argument 'apikey'", false},
	} {
		t.Run(strings.Join(c.words, " "), func(t *testing.T) {
			home := t.TempDir()
			state := filepath.Join(home, "state")
			t.Setenv("HOME", home)
			t.Setenv("_CCMORPH_DIR", state)
			t.Setenv("_CCMORPH_PROFILE_DIRS", filepath.Join(state, "profiles"))
			t.Setenv("_CCMORPH_LOG", "")
			var code int
			stderr := captureStderr(t, func() {
				captureStdout(t, func() int {
					code = Verb(append([]string{"main"}, c.words...))
					return code
				})
			})
			if code != c.code {
				t.Errorf("exit %d, want %d: %s", code, c.code, stderr)
			}
			if c.msg != "" && !strings.HasPrefix(stderr, "ccmorph: "+c.msg) {
				t.Errorf("stderr %q, want diagnostic %q", stderr, c.msg)
			}
			if c.usage && !strings.Contains(stderr, "usage: ccmorph add <profile>") {
				t.Errorf("stderr %q, missing add usage", stderr)
			}
			if _, err := os.Lstat(state); !os.IsNotExist(err) {
				t.Errorf("state root should not exist: lstat error = %v", err)
			}
		})
	}
	// A valid or omitted name goes to dispatch, which must secure state
	// before it can open the picker or prompt. A file blocks setup here.
	for _, words := range [][]string{{"add", "work"}, {"add", ""}, {"add"}} {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "not-a-directory")
			if err := os.WriteFile(state, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", filepath.Dir(state))
			t.Setenv("_CCMORPH_DIR", state)
			t.Setenv("_CCMORPH_PROFILE_DIRS", filepath.Join(state, "profiles"))
			t.Setenv("_CCMORPH_LOG", "")
			stderr := captureStderr(t, func() {
				if got := Verb(append([]string{"main"}, words...)); got != 1 {
					t.Errorf("exit %d, want 1", got)
				}
			})
			if !strings.Contains(stderr, "cannot secure ccmorph directories") {
				t.Errorf("stderr %q, want state setup refusal", stderr)
			}
		})
	}
}

// GH-862 review: a config pass that keeps the saved model (enter through the
// prompts) is not a model preference. It must leave the imported model_source
// marker alone, or list and inspect would start calling the person's Claude
// model the profile's own after a connection edit.
func TestConfigKeepingTheModelKeepsItsImportedSourceIssue862(t *testing.T) {
	root := t.TempDir()
	state, profiles, home := filepath.Join(root, "state"), filepath.Join(root, "profiles"), filepath.Join(root, "home")
	for _, d := range []string{state, filepath.Join(profiles, "gw"), filepath.Join(home, ".claude")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(state, "gw.conf")
	before := "type=apikey\nbase_url=https://gw.test\napi_key={{SECRET_2x8mwnb2ps6p}}\nmodel=opus\nmodel_source=claude-settings\nmodel_defaults=1\n"
	if err := os.WriteFile(conf, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	// Enter keeps the endpoint, n keeps the credential, then Enter keeps the
	// model and the effort: no prompt asks for a new model.
	stdin := filepath.Join(root, "stdin")
	if err := os.WriteFile(stdin, []byte("\nn\n\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(stdin)
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldTTY := os.Stdin, isTTY
	os.Stdin, isTTY = in, func(int) bool { return false }
	t.Cleanup(func() { os.Stdin, isTTY = oldIn, oldTTY; in.Close() })
	t.Setenv("HOME", home)
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "gw")
	l := &launcher{dir: state, profileDirs: profiles}
	if rc := l.verbs().config([]string{"gw"}); rc != 0 {
		t.Fatalf("config rc %d, want 0", rc)
	}
	after, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"model=opus", "model_source=claude-settings", "model_defaults=1"} {
		if !strings.Contains(string(after), want) {
			t.Fatalf("keeping the model dropped %q:\n%s", want, after)
		}
	}
}

// GH-862 review: a model the person answers at config's model prompt is theirs,
// even when it is the imported id itself: the store drops model_source. Enter
// keeps it, and the marker with it.
func TestConfigAnExplicitModelAnswerDropsTheImportedSourceIssue862(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		source       bool
	}{
		{"the same id typed", "opus", false},
		{"another id typed", "model-a", false},
		{"Enter keeps it", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			state, profiles, home := filepath.Join(root, "state"), filepath.Join(root, "profiles"), filepath.Join(root, "home")
			for _, d := range []string{state, filepath.Join(profiles, "gw"), filepath.Join(home, ".claude")} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			conf := filepath.Join(state, "gw.conf")
			if err := os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.test\napi_key=test-key\nmodel=opus\nmodel_source=claude-settings\nmodel_defaults=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Enter keeps the endpoint, n keeps the credential, then the model
			// answer, then Enter keeps the effort.
			stdin := filepath.Join(root, "stdin")
			if err := os.WriteFile(stdin, []byte("\nn\n"+tc.answer+"\n\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			in, err := os.Open(stdin)
			if err != nil {
				t.Fatal(err)
			}
			oldIn, oldTTY := os.Stdin, isTTY
			os.Stdin, isTTY = in, func(int) bool { return false }
			t.Cleanup(func() { os.Stdin, isTTY = oldIn, oldTTY; in.Close() })
			t.Setenv("HOME", home)
			t.Setenv("CCMORPH_CONTEXT_LOCKED", "gw")
			l := &launcher{dir: state, profileDirs: profiles}
			if rc := l.verbs().config([]string{"gw"}); rc != 0 {
				t.Fatalf("config rc %d, want 0", rc)
			}
			after := readBack(t, conf)
			want := tc.answer
			if want == "" {
				want = "opus"
			}
			if !strings.Contains(after, "\nmodel="+want+"\n") {
				t.Fatalf("the conf does not hold model=%s:\n%s", want, after)
			}
			if got := strings.Contains(after, "model_source=claude-settings"); got != tc.source {
				t.Fatalf("model_source kept=%v, want %v:\n%s", got, tc.source, after)
			}
		})
	}
}

// Saving defaults must not turn a retained keychain credential into plaintext.
func TestConfigKeepsTheStoredKeychainReference(t *testing.T) {
	const ref = "keychain:" + "login.fixture.demo.api_key"
	const resolved = "{{SECRET_b4eyqomtyepy}}"
	f := newAddReceiptFixture(t, securityLogsItsCalls+addTestKeychainPaths+
		"[ \"$1\" = find-generic-password ] && printf '%s\\n' '"+resolved+"'\n")
	if err := os.WriteFile(f.l.conf("demo"), []byte("type=apikey\napi_key="+ref+"\nmodel=opus\nmodel_defaults=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "demo")
	pipeAddAnswers(t, "", "n", "", "")
	if _, rc := readerOutput(t, func() int { return f.l.verbs().config([]string{"demo"}) }); rc != 0 {
		t.Fatalf("config rc = %d", rc)
	}
	saved, err := os.ReadFile(f.l.conf("demo"))
	if err != nil || !strings.Contains(string(saved), "api_key="+ref) || strings.Contains(string(saved), resolved) {
		t.Fatalf("configuration did not preserve the keychain reference: %v", err)
	}
}

func TestGetJSONIncludesModelMapWhenSet(t *testing.T) {
	root := t.TempDir()
	state, profiles := filepath.Join(root, "state"), filepath.Join(root, "profiles")
	for _, d := range []string{state, filepath.Join(profiles, "gw"), filepath.Join(profiles, "plain")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", root)
	t.Setenv("_CCMORPH_DIR", state)
	t.Setenv("_CCMORPH_PROFILE_DIRS", profiles)
	if err := os.WriteFile(filepath.Join(state, "gw.conf"),
		[]byte("type=apikey\napi_key=k\nmodel_map={\"claude-opus-4-8\":\"gpt-6-astra\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "plain.conf"),
		[]byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles}
	out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{"gw", "--json"}) })
	if rc != 0 || !strings.Contains(out, `"model_map":{"claude-opus-4-8":"gpt-6-astra"}`) {
		t.Fatalf("gw get --json rc=%d out=%s", rc, out)
	}
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("get", []string{"plain", "--json"}) })
	if rc != 0 || strings.Contains(out, `"model_map"`) {
		t.Fatalf("plain get --json rc=%d out=%s", rc, out)
	}
}

func TestMalformedProfileLayerNamesFileAudit56(t *testing.T) {
	for _, args := range [][]string{
		{"get", "demo", "--json"},
		{"inspect", "demo"},
		{"set", "demo", "model", "opus"},
		{"run", "demo"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			bin := t.TempDir()
			extraWrite(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexit 0\n", 0o700)
			t.Setenv("PATH", bin)
			l := testLauncher(t)
			extraWrite(t, l.conf("demo"), "type=sub\nemail=fixture@example.invalid\nmodel=opus\n", 0o600)
			layer := filepath.Join(l.profileDirs, "demo", "settings.profile.json")
			extraWrite(t, layer, "{", 0o600)
			out, stderr, rc := capturePrepareOutput(t, func() int {
				if args[0] == "run" {
					_, rc := l.controller().resolveLaunch(args[1], false, true, nil)
					return rc
				}
				return l.dispatch(args)
			})
			if rc == 0 || !strings.Contains(stderr, layer) {
				t.Fatalf("should fail and name %s: rc=%d stdout=%q stderr=%q", layer, rc, out, stderr)
			}
			if args[0] == "get" && out != "" {
				t.Fatalf("get --json must not print a partial result: %q", out)
			}
		})
	}
}
