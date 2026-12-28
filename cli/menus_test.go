package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/profile"
)

// The effort picker and the help name the levels the conf validator accepts, in
// order: #264 had both stop at xhigh while effort=max loaded fine.
func TestTheEffortPickerAndHelpNameTheConfLevels(t *testing.T) {
	t.Parallel()
	rows := ui.SplitRows(effortRows)
	if len(rows) != len(profile.Efforts) {
		t.Fatalf("the picker offers %d levels, the conf accepts %d", len(rows), len(profile.Efforts))
	}
	for i, lvl := range profile.Efforts {
		if id := ui.RowID(rows[i]); id != lvl {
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
	for _, r := range l.verbs().profileRows("tok", nil, nil) {
		name, _, _ := strings.Cut(r, "\t")
		rows[name] = r
	}
	want := map[string]string{
		"work": "work\tClaude account\tdemo@example.com\t",
		"tok":  "tok\tClaude token\t· private\tdefault",
		"gw":   "gw\tAPI key\thttps://gw.example → gw-model, saved in this profile\t",
		"cx":   "cx\tCodex\tBrowser login · via cliproxyapi\t",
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
	t.Parallel()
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
				"agy0":   "type=provider\nprovider=agy\n",
				"agym":   "type=provider\nprovider=agy\n",
				"cx":     "type=provider\nprovider=codex\n",
				"cxm":    "type=provider\nprovider=codex\n",
				"gwnone": gw,
			},
			layers: map[string]string{
				"agym": `{"model":"agy-model"}`,
				"cxm":  `{"model":"codex-model"}`,
			},
			want: map[string]string{
				"agy0":   "agy0\tAntigravity CLI\tCLI login · via agy\t",
				"agym":   "agym\tAntigravity CLI\tagy-model, saved in this profile · via agy\t",
				"cx":     "cx\tCodex\tBrowser login · via cliproxyapi\t",
				"cxm":    "cxm\tCodex\tcodex-model, saved in this profile · via cliproxyapi\t",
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
			for _, r := range l.verbs().profileRows("", nil, nil) {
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

func TestDescribeProfilesKeepsRowsAndDiagnosticsInProfileOrder(t *testing.T) {
	l := testLauncher(t)
	var wantRows []string
	var wantErr strings.Builder
	for i := range 6 {
		bad, ok := fmt.Sprintf("p%d_bad", i), fmt.Sprintf("p%d_ok", i)
		conf := map[string]string{
			bad: "type=sub\nlean=1\nbad_key=1\n",
			ok:  "type=sub\nrole=1\nemail=fixture@example.com\n",
		}
		for name, text := range conf {
			if err := os.WriteFile(filepath.Join(l.dir, name+".conf"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		wantRows = append(wantRows, ok+"\tClaude account\tfixture@example.com\t")
		wantErr.WriteString("ccmorph: lean= was removed; launch behavior no longer varies by it\n")
		fmt.Fprintf(&wantErr, "ccmorph: unknown key 'bad_key' in '%s'\n", bad)
		fmt.Fprintf(&wantErr, "ccmorph: skipping invalid profile '%s' — remove the unknown key 'bad_key' from %s.conf, or delete it: ccmorph rm %s\n", bad, bad, bad)
		wantErr.WriteString("ccmorph: role= was removed; pick the model with --model instead\n")
	}
	var rows []string
	_, stderr, _ := capturePrepareOutput(t, func() int {
		rows = l.verbs().profileRows("", nil, nil)
		return 0
	})
	if !slices.Equal(rows, wantRows) || stderr != wantErr.String() {
		t.Fatalf("profile rows = %q, stderr = %q; want %q and %q", rows, stderr, wantRows, wantErr.String())
	}
}
