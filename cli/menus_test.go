package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

// The effort picker and the help name the levels the conf validator accepts, in
// order: #264 had both stop at xhigh while effort=max loaded fine.
func TestTheEffortPickerAndHelpNameTheConfLevels(t *testing.T) {
	rows := splitRows(effortRows)
	if len(rows) != len(profile.Efforts) {
		t.Fatalf("the picker offers %d levels, the conf accepts %d", len(rows), len(profile.Efforts))
	}
	for i, lvl := range profile.Efforts {
		if id := rowID(rows[i]); id != lvl {
			t.Errorf("picker row %d is %q, want %q", i, id, lvl)
		}
	}
	for _, verb := range []string{"get", "set"} { // each verb has its own page (#263)
		help := usageTopics[verb][1]
		for _, lvl := range profile.Efforts {
			if !strings.Contains(help, lvl) {
				t.Errorf("ccmorph help %s does not name the effort level %q", verb, lvl)
			}
		}
	}
	// The label the picker shows names the value the commands accept, so a word
	// learned in the menu works in set (#367): "Extra high" alone did not.
	for _, lvl := range profile.Efforts {
		if label := effortLabel(lvl); !strings.Contains(strings.ToLower(label), lvl) {
			t.Errorf("the picker labels %q as %q, which does not name the value", lvl, label)
		}
	}
}

// #489: the profile menu and `list` describe the same profile, so the menu
// carries the facts the listing does — the private mark #292 put on `list`
// reached only one of the two engines. The row is the whole contract: the
// kind, the detail under it (the saved model, or Browser login for a provider
// profile with none), and the default mark.
func TestTheProfileMenuRowsCarryTheListingsMarksIssue489(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	state, profiles := filepath.Join(root, "state"), filepath.Join(root, "profiles")
	for _, d := range []string{state, filepath.Join(profiles, "gw"), filepath.Join(profiles, "cx")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	conf := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(state, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	conf("work.conf", "type=sub\nemail=demo@example.com\n")
	conf("tok.conf", "type=token\ntoken={{SECRET_e695kwiyu4nm}}\nprivate=1\n")
	conf("gw.conf", "type=apikey\napi_key={{SECRET_9wwp6b425rxn}}\nbase_url=https://gw.example\n")
	conf("cx.conf", "type=provider\nprovider=codex\n")
	if err := os.WriteFile(filepath.Join(profiles, "gw", "settings.json"), []byte(`{"model":"gw-model"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles}
	rows := map[string]string{}
	for _, r := range l.profileRows("tok", nil, nil) {
		name, _, _ := strings.Cut(r, "\t")
		rows[name] = r
	}
	want := map[string]string{
		"work": "work\tClaude account\tdemo@example.com\t",
		"tok":  "tok\tClaude token\t· private\tdefault",
		"gw":   "gw\tAPI key\thttps://gw.example → gw-model, saved in this profile\t",
		"cx":   "cx\tCodex\tBrowser login\t",
	}
	if len(rows) != len(want) {
		t.Fatalf("the menu offers rows for %q, want %q", rows, want)
	}
	for name, row := range want {
		if rows[name] != row {
			t.Errorf("the menu row for %s is %q, want %q", name, rows[name], row)
		}
	}
}

// Both model menus mark the saved model the same way: first, as the Keep row
// `set model -i` opens on (#279). #377 had the launch picker open a bare
// catalogue that ignored it, so Enter alone started the alphabetically first
// model instead of the saved one.
func TestBothModelMenusMarkTheSavedModelAsTheKeepRowIssue377(t *testing.T) {
	rows := "picker-alpha\tfake\npicker-beta\tPicker Beta\n"
	cases := []struct {
		name         string
		current      string
		keep, custom bool
		want         []string
	}{
		{
			name:    "the launch picker with a saved model",
			current: "picker-beta", keep: true, custom: false,
			want: []string{
				"@keep\tKeep picker-beta",
				"picker-alpha\tpicker-alpha\tfake",
			},
		},
		{
			name:    "the set picker with the same saved model",
			current: "picker-beta", keep: true, custom: true,
			want: []string{
				"@keep\tKeep picker-beta",
				"picker-alpha\tpicker-alpha\tfake",
				"@custom\tEnter a custom model ID…",
			},
		},
		{
			name:    "the launch picker with nothing saved",
			current: "", keep: false, custom: false,
			want: []string{
				"picker-alpha\tpicker-alpha\tfake",
				"picker-beta\tpicker-beta\tPicker Beta",
			},
		},
		{
			name:    "the set picker with nothing saved",
			current: "", keep: true, custom: true,
			want: []string{
				"@keep\tKeep none — Claude Code picks the model",
				"picker-alpha\tpicker-alpha\tfake",
				"picker-beta\tpicker-beta\tPicker Beta",
				"@custom\tEnter a custom model ID…",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := menuRows("model", tc.current, "", "", rows, tc.keep, tc.custom)
			if !slices.Equal(got, tc.want) {
				t.Errorf("menuRows(%q) = %q, want %q", tc.current, got, tc.want)
			}
		})
	}
	// The Keep row is the row both menus share byte for byte: the marking a
	// person learns in one menu answers in the other.
	launch := menuRows("model", "picker-beta", "", "", rows, true, false)
	set := menuRows("model", "picker-beta", "", "", rows, true, true)
	if launch[0] != set[0] || launch[0] != "@keep\tKeep picker-beta" {
		t.Errorf("the launch menu marks the saved model as %q, the set menu as %q", launch[0], set[0])
	}
}

// GH-1377 (the profile half): menuProfile is the chooser `run`, `models`,
// `get`, `inspect`, `doctor`, `hop` and `_menu` share, and only `run`'s
// headless refusal gained a `Use:` line — the command answering its own
// launch. menuProfileUse takes that command; the zero-profile home keeps the
// one sentence pointing at `add`, and an empty use keeps the shared chooser's
// stderr exactly as it was.
// fzf1377Stub logs every fzf invocation's argv next to itself, answers
// --version, and treats a selection call as Esc (exit 130). A headless refusal
// must launch nothing at all — not even the --version probe — so both witness
// files stay absent; either one appearing names what ran (GH-1377).
const fzf1377Stub = "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"${0%/*}/calls\"\n" +
	"[ \"$1\" = --version ] && { echo '0.75.0 (fake)'; exit 0; }\n" +
	"[ -n \"${_CCM1377_MARKER:-}\" ] && printf invoked >\"$_CCM1377_MARKER\"\nexit 130\n"

func TestMenuProfileUseHeadlessNamesCommandIssue1377(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	state, profiles := filepath.Join(root, "state"), filepath.Join(root, "profiles")
	for _, d := range []string{state, profiles} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"dead", "gw2"} {
		body := "type=sub\nemail=" + n + "@example.com\n"
		if err := os.WriteFile(filepath.Join(state, n+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTTY, oldProbe := isTTY, pickerHasTerminal
	isTTY = func(int) bool { return false }
	pickerHasTerminal = func() bool { return false }
	t.Cleanup(func() { isTTY, pickerHasTerminal = oldTTY, oldProbe })
	for _, withFzf := range []bool{false, true} {
		name, refusal := "no fzf on PATH", "ccmorph: selection needs a terminal or fzf; pass the value directly"
		if withFzf {
			name, refusal = "fzf on PATH, no terminal", "ccmorph: selection needs a terminal; pass the value directly"
		}
		// PATH holds either nothing or only this test's stub fzf (Rule 3): the
		// stub witnesses every invocation, so a refusal that launched fzf —
		// even for its --version probe — leaves a trace behind.
		pinPath := func(t *testing.T) string {
			dir := t.TempDir()
			marker := filepath.Join(dir, "picked")
			if withFzf {
				stub := fzf1377Stub
				if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("_CCM1377_MARKER", marker)
			}
			t.Setenv("PATH", dir)
			t.Setenv("TERM", "xterm")
			return marker
		}
		t.Run("run names the run command, "+name, func(t *testing.T) {
			marker := pinPath(t)
			l := &launcher{dir: state, profileDirs: profiles}
			var v string
			var ok bool
			out := captureStderr(t, func() { v, ok = l.menuProfileUse("ccmorph run <profile>") })
			if ok || v != "" {
				t.Errorf("a headless refusal answered %q ok=%v, want no answer", v, ok)
			}
			want := []string{"dead", "gw2", refusal, "Use: ccmorph run <profile>"}
			if got := strings.Split(strings.TrimSuffix(out, "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("refusal stderr =\n%s\nwant\n%s", out, strings.Join(want, "\n"))
			}
			if strings.Contains(out, "\t") {
				t.Errorf("the refusal printed the menu's row format: %q", out)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("fzf was launched to select with no terminal to answer it")
			}
			if cb, err := os.ReadFile(filepath.Join(filepath.Dir(marker), "calls")); err == nil {
				t.Errorf("no terminal answered the picker, yet fzf ran, argv: %q", cb)
			}
		})
		t.Run("the shared chooser stays silent, "+name, func(t *testing.T) {
			marker := pinPath(t)
			l := &launcher{dir: state, profileDirs: profiles}
			var v string
			var ok bool
			out := captureStderr(t, func() { v, ok = l.menuProfile() })
			if ok || v != "" {
				t.Errorf("a headless refusal answered %q ok=%v, want no answer", v, ok)
			}
			want := []string{"dead", "gw2", refusal}
			if got := strings.Split(strings.TrimSuffix(out, "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("menuProfile stderr =\n%s\nwant\n%s", out, strings.Join(want, "\n"))
			}
			if strings.Contains(out, "Use:") {
				t.Errorf("the chooser shared by every verb grew a run-only line: %q", out)
			}
			if cb, err := os.ReadFile(filepath.Join(filepath.Dir(marker), "calls")); err == nil {
				t.Errorf("no terminal answered the chooser, yet fzf ran, argv: %q", cb)
			}
		})
	}
	// A home with no profiles is answered by the one sentence that names
	// `add`; a Use line there would name a command with nothing to pass.
	t.Run("zero profiles name add alone", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		t.Setenv("TERM", "xterm")
		l := &launcher{dir: filepath.Join(root, "empty"), profileDirs: profiles}
		var v string
		var ok bool
		out := captureStderr(t, func() { v, ok = l.menuProfileUse("ccmorph run <profile>") })
		if ok || v != "" {
			t.Errorf("the zero-profile answer was %q ok=%v, want none", v, ok)
		}
		if strings.Contains(out, "Use:") {
			t.Errorf("a Use line named a command with no profiles to name: %q", out)
		}
		if !strings.Contains(out, "add <name>") {
			t.Errorf("the zero-profile refusal must point at add: %q", out)
		}
	})
}

// GH-1377: headless `run <profile> -i` refused the model picker with
// `Use: ccmorph set <profile> model <model>` — the command that rewrites the
// saved default, not the one that starts the session that was asked for. The
// launch picker's refusal now spells `ccmorph run <profile> --model <model>`,
// and only the launch picker's: pickValue keeps naming its own set command.
// No terminal answers here (the state #725 refuses in), and PATH is pinned to
// an empty dir or to this test's own stub fzf (Rule 3): no host fzf may answer,
// and the stub marks any body that reaches a selection — only the --version
// probe, which no selection follows, may run.
func TestPickLaunchModelHeadlessNamesRunCommandIssue1377(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	state, profiles := filepath.Join(root, "state"), filepath.Join(root, "profiles")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profiles, "cx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "cx.conf"), []byte("type=provider\nprovider=codex\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := `{"additionalModelOptionsCache":[{"value":"gpt-5"},{"value":"o3"}]}`
	if err := os.WriteFile(filepath.Join(profiles, "cx", ".claude.json"), []byte(cache+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTTY, oldProbe := isTTY, pickerHasTerminal
	isTTY = func(int) bool { return false }
	pickerHasTerminal = func() bool { return false }
	t.Cleanup(func() { isTTY, pickerHasTerminal = oldTTY, oldProbe })
	for _, withFzf := range []bool{false, true} {
		name, refusal := "no fzf on PATH", "ccmorph: selection needs a terminal or fzf; pass the value directly"
		if withFzf {
			name, refusal = "fzf on PATH, no terminal", "ccmorph: selection needs a terminal; pass the value directly"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "picked")
			if withFzf {
				stub := fzf1377Stub
				if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("_CCM1377_MARKER", marker)
			}
			t.Setenv("PATH", dir)
			t.Setenv("TERM", "xterm")
			l := &launcher{dir: state, profileDirs: profiles}
			var v string
			var ok bool
			out := captureStderr(t, func() { v, ok = l.pickLaunchModel("cx", "o3", "") })
			if ok || v != "" {
				t.Errorf("a headless refusal answered %q ok=%v, want no answer", v, ok)
			}
			// The saved o3 rides as the @keep row, so the bare listing under the
			// refusal is the one catalogue row a direct command can take (#840).
			want := []string{"gpt-5", refusal, "Use: ccmorph run cx --model <model>"}
			if got := strings.Split(strings.TrimSuffix(out, "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("refusal stderr =\n%s\nwant\n%s", out, strings.Join(want, "\n"))
			}
			if strings.Contains(out, "@keep") || strings.Contains(out, "\t") {
				t.Errorf("the refusal carried menu records: %q", out)
			}
			if strings.Contains(out, "Use: ccmorph set") {
				t.Errorf("the launch refusal sent the person to rewrite a default: %q", out)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("fzf was launched to select with no terminal to answer it")
			}
			if cb, err := os.ReadFile(filepath.Join(filepath.Dir(marker), "calls")); err == nil {
				t.Errorf("no terminal answered the picker, yet fzf ran, argv: %q", cb)
			}
		})
	}
	// pickValue is every non-run picker: its headless refusal keeps naming the
	// set command, unchanged by the launch picker's fix.
	t.Run("pickValue keeps the set command", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		t.Setenv("TERM", "xterm")
		l := &launcher{dir: state, profileDirs: profiles}
		var v string
		var ok bool
		out := captureStderr(t, func() { v, ok = l.pickValue("effort", "cx") })
		if ok || v != "" {
			t.Errorf("a headless refusal answered %q ok=%v, want no answer", v, ok)
		}
		// The effort picker is the inline native menu: its refusal names the
		// terminal alone, never fzf it never asked for.
		want := "ccmorph: selection needs a terminal; pass the value directly\n" +
			"Use: ccmorph set cx effort <effort>\n"
		if !strings.HasSuffix(out, want) {
			t.Errorf("pickValue refusal ended\n%s\nwant suffix\n%s", out, want)
		}
		if strings.Contains(out, "--model") {
			t.Errorf("the set picker's refusal named a run command: %q", out)
		}
	})
}

// GH-862: list and the profile menu showed a model taken from
// ~/.claude/settings.json as the profile's own. Each row now says where its
// model came from, and reading the rows writes nothing.
func TestProfileRowsSayWhereTheModelCameFromIssue862(t *testing.T) {
	type fixture struct {
		shared string
		confs  map[string]string
		layers map[string]string
		want   map[string]string
	}
	gw := "type=apikey\napi_key=k\nbase_url=https://gw.example\n"
	for name, fx := range map[string]fixture{
		"a model in ~/.claude/settings.json": {
			shared: `{"model":"opus"}`,
			confs: map[string]string{
				"gwshared": gw,
				"gwseeded": gw + "model=opus\nmodel_source=claude-settings\nmodel_defaults=1\n",
				"gwown":    gw + "model=model-a\n",
				"gwlayer":  gw,
			},
			layers: map[string]string{"gwlayer": `{"model":"mine"}`},
			want: map[string]string{
				"gwshared": "gwshared\tAPI key\thttps://gw.example → opus, from ~/.claude/settings.json\t",
				"gwseeded": "gwseeded\tAPI key\thttps://gw.example → opus, from ~/.claude/settings.json\t",
				"gwown":    "gwown\tAPI key\thttps://gw.example → model-a, saved in this profile\t",
				"gwlayer":  "gwlayer\tAPI key\thttps://gw.example → mine, saved in this profile\t",
			},
		},
		"no ~/.claude/settings.json": {
			confs: map[string]string{
				"cx":     "type=provider\nprovider=codex\n",
				"cxm":    "type=provider\nprovider=codex\n",
				"gwnone": gw,
			},
			layers: map[string]string{"cxm": `{"model":"codex-model"}`},
			want: map[string]string{
				"cx":     "cx\tCodex\tBrowser login\t",
				"cxm":    "cxm\tCodex\tcodex-model, saved in this profile\t",
				"gwnone": "gwnone\tAPI key\thttps://gw.example\t",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			state, profiles := filepath.Join(root, "state"), filepath.Join(root, "profiles")
			for _, d := range []string{state, profiles, filepath.Join(root, ".claude")} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			shared := filepath.Join(root, ".claude", "settings.json")
			if fx.shared != "" {
				if err := os.WriteFile(shared, []byte(fx.shared), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for n, body := range fx.confs {
				if err := os.WriteFile(filepath.Join(state, n+".conf"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for n, body := range fx.layers {
				if err := os.MkdirAll(filepath.Join(profiles, n), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(profiles, n, "settings.json"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := map[string]string{shared: readBack(t, shared)}
			for n := range fx.confs {
				p := filepath.Join(state, n+".conf")
				before[p] = readBack(t, p)
			}
			l := &launcher{dir: state, profileDirs: profiles}
			rows := map[string]string{}
			for _, r := range l.profileRows("", nil, nil) {
				n, _, _ := strings.Cut(r, "\t")
				rows[n] = r
			}
			for n, want := range fx.want {
				if rows[n] != want {
					t.Errorf("the row for %s is %q, want %q", n, rows[n], want)
				}
			}
			for p, b := range before {
				if got := readBack(t, p); got != b {
					t.Errorf("reading the rows changed %s:\n%s\n->\n%s", p, b, got)
				}
			}
		})
	}
}
