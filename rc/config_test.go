package rc

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func configDir(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	resolved, ok := ResolveConfigPath(path, nil)
	if !ok {
		t.Fatalf("resolve %s failed", path)
	}
	return resolved
}

func configLogs() (func(string), *[]string) {
	var lines []string
	return func(line string) { lines = append(lines, line) }, &lines
}

func TestConfigSettingsRegistryAndLineGrammar(t *testing.T) {
	registry := SettingsRegistry()
	wantPrefixes := []string{
		"idle_days=", "purge_days=", "park_hours=",
		"permission=", "inference=", "retire=", TierPrefix,
	}
	if got := SettingsPrefixes(); !slices.Equal(got, wantPrefixes) {
		t.Fatalf("SettingsPrefixes = %q, want %q", got, wantPrefixes)
	}
	if len(registry) != len(wantPrefixes) {
		t.Fatalf("registry entries = %d, want %d", len(registry), len(wantPrefixes))
	}
	seenReaders := map[SettingReader]string{}
	for i, entry := range registry {
		if entry.Prefix != wantPrefixes[i] {
			t.Errorf("registry[%d].Prefix = %q, want %q", i, entry.Prefix, wantPrefixes[i])
		}
		if prev, dup := seenReaders[entry.Reader]; dup {
			t.Errorf("reader %v registered twice (%q and %q)", entry.Reader, prev, entry.Prefix)
		}
		seenReaders[entry.Reader] = entry.Prefix
	}
	if len(seenReaders) != len(wantPrefixes) {
		t.Fatalf("distinct readers = %d, want %d", len(seenReaders), len(wantPrefixes))
	}
	if got := DefaultSettings().Entries(); !slices.Equal(got, registry) {
		t.Fatalf("DefaultSettings entries = %#v, want %#v", got, registry)
	}

	// Each reader consumes exactly its registered prefix under the shared line
	// rule: plain, spaced, inline-comment, and skip commented lines.
	samples := map[SettingReader]struct {
		text string
		want string
	}{
		ReaderIdleDays:   {"idle_days=2.5 # comment", "2.5"},
		ReaderPurgeDays:  {"purge_days=  7.25 # c", "7.25"},
		ReaderParkHours:  {"park_hours=4.5", "4.5"},
		ReaderPermission: {"permission=auto", "auto"},
		ReaderInference:  {"inference=gw-eu", "gw-eu"},
		ReaderRetire:     {"retire=/tmp/retired", "/tmp/retired"},
		ReaderTierMap:    {"tier.opus = explicit-model # c", "opus = explicit-model"},
	}
	for _, entry := range registry {
		sample := samples[entry.Reader]
		if got, ok := SettingValue(sample.text, entry.Reader); !ok || got != sample.want {
			t.Errorf("SettingValue(%q, %v) = %q, want %q", sample.text, entry.Reader, got, sample.want)
		}
		if vals := SettingValues("# "+sample.text+"\n  # "+sample.text+"\n", entry.Reader); len(vals) != 0 {
			t.Errorf("commented %v line read values %q", entry.Reader, vals)
		}
		// A line mentioning the setting after content is not anchored.
		if vals := SettingValues("not-"+sample.text, entry.Reader); len(vals) != 0 {
			t.Errorf("unanchored %v line read values %q", entry.Reader, vals)
		}
		// The raw line is kept separately from its cut, stripped text.
		line := ConfigLines("\u2028" + sample.text + " # tail\x1e")[1]
		if line.Raw != sample.text+" # tail" || line.Text != strings.Split(sample.text, " # ")[0] {
			t.Errorf("ConfigLines raw/text = %q/%q for %q", line.Raw, line.Text, sample.text)
		}
		if got := SettingText(line.Text, entry.Prefix); got == "" {
			t.Errorf("SettingText(%q, %q) empty", line.Text, entry.Prefix)
		}
	}

	// Non-anchored or empty values are absent; first value wins.
	if got, ok := SettingValue("permission=\npermission=auto\n", ReaderPermission); !ok || got != "auto" {
		t.Errorf("empty line should be skipped, got %q %v", got, ok)
	}
	if got, ok := SettingValue("permission=plan\npermission=auto\n", ReaderPermission); !ok || got != "plan" {
		t.Errorf("first value should win, got %q %v", got, ok)
	}
	if got, ok := SettingValue("x inference=ghost\n", ReaderInference); ok || got != "" {
		t.Errorf("unanchored inference= read %q %v, want absent", got, ok)
	}

	// Every default settings line, plain or spaced, is skipped by Parse.
	for _, entry := range registry {
		text := "route=gw\n" + entry.Prefix + "ghost\n" + entry.Prefix + "   ghost-two # c\n"
		if hosts := ParseConfig(text, nil); len(hosts) != 0 {
			t.Errorf("%q settings line parsed as folder(s): %+v", entry.Prefix, hosts)
		}
	}
	if hosts := ParseConfig("route=gw\ninference=ghost\n# inference=commented\n", nil); len(hosts) != 0 {
		t.Fatalf("inference= became a ghost folder: %+v", hosts)
	}

	// Dropping any registry entry silences its reader and stops Parse skipping
	// the line in the same edit, so both sides stay owned by one registry.
	root := t.TempDir()
	for drop, dropped := range registry {
		trimmed := append([]SettingEntry(nil), registry[:drop]...)
		trimmed = append(trimmed, registry[drop+1:]...)
		custom := NewSettings(trimmed)
		line := dropped.Prefix + filepath.Join(root, "ghost")
		switch dropped.Reader {
		case ReaderIdleDays:
			if got := custom.IdleDays(line, nil); got != DefaultIdleDays {
				t.Errorf("dropped idle_days reader = %v, want default %v", got, DefaultIdleDays)
			}
		case ReaderPurgeDays:
			if got := custom.PurgeDays(line, nil); got != DefaultPurgeDays {
				t.Errorf("dropped purge_days reader = %v, want default %v", got, DefaultPurgeDays)
			}
		case ReaderParkHours:
			if got := custom.ParkHours(line, nil); got != DefaultParkHours {
				t.Errorf("dropped park_hours reader = %v, want default %v", got, DefaultParkHours)
			}
		case ReaderPermission:
			log, logs := configLogs()
			if got, ok := custom.PermissionMode("permission=bogus\n", log); ok || got != "" || len(*logs) != 0 {
				t.Errorf("dropped permission reader = %q %v logs %q", got, ok, *logs)
			}
		case ReaderInference:
			if got := custom.Inference("inference=ghost\n"); got != "" {
				t.Errorf("dropped inference reader = %q", got)
			}
		case ReaderRetire:
			if got := custom.RetireSet("retire="+line+"\n", nil); len(got) != 0 {
				t.Errorf("dropped retire reader = %v", got)
			}
		case ReaderTierMap:
			got := custom.TierMap("tier.opus=explicit\n", map[string]string{"haiku": "gw/haiku"})
			if want := map[string]string{"haiku": "gw/haiku"}; len(got) != len(want) || got["opus"] != "" || got["haiku"] != "gw/haiku" {
				t.Errorf("dropped tier reader = %v, want only profile tiers %v", got, want)
			}
		}
		if vals := custom.Values(line, dropped.Reader); len(vals) != 0 {
			t.Errorf("dropped reader %v still read %q", dropped.Reader, vals)
		}
		hosts := custom.Parse("route=gw\n"+line+"\n", nil)
		wantFolder, ok := ResolveConfigPath(line, nil)
		if !ok || len(hosts) != 1 || hosts[0].Folder != wantFolder || hosts[0].Route != "gw" {
			t.Errorf("with %q dropped, Parse -> %+v, want ghost folder %q", dropped.Prefix, hosts, wantFolder)
		}
	}
}

func TestConfigPermissionInferenceAndNumericRules(t *testing.T) {
	wantModes := []string{"default", "acceptEdits", "auto", "bypassPermissions", "dontAsk", "plan"}
	if got := PermissionModes(); !slices.Equal(got, wantModes) {
		t.Fatalf("PermissionModes = %q, want %q", got, wantModes)
	}
	for _, mode := range wantModes {
		log, logs := configLogs()
		got, ok := PermissionMode("permission= "+mode+" # inline\n", log)
		if !ok || got != mode || len(*logs) != 0 {
			t.Errorf("PermissionMode(%q) = %q %v logs %q", mode, got, ok, *logs)
		}
	}
	log, logs := configLogs()
	if got, ok := PermissionMode("route=gw\n", log); ok || got != "" || len(*logs) != 0 {
		t.Errorf("absent permission = %q %v logs %q", got, ok, *logs)
	}
	if got, ok := PermissionMode("permission=bogus\n", log); ok || got != "" {
		t.Errorf("invalid permission accepted as %q", got)
	}
	wantLog := "config: permission=bogus is not one of default, acceptEdits, auto, bypassPermissions, dontAsk, plan; ignoring the line"
	if len(*logs) != 1 || (*logs)[0] != wantLog {
		t.Errorf("invalid permission logs = %q, want [%q]", *logs, wantLog)
	}
	// The first permission line is the one read, even if a later one is valid.
	log, logs = configLogs()
	if got, ok := PermissionMode("permission=nope\npermission=auto\n", log); ok || got != "" || len(*logs) != 1 {
		t.Errorf("first invalid permission = %q %v logs %q", got, ok, *logs)
	}
	// Commented lines never take effect and line-start anchoring is required.
	log, logs = configLogs()
	if got, ok := PermissionMode("# permission=bypassPermissions\nx permission=auto\n", log); ok || got != "" || len(*logs) != 0 {
		t.Errorf("comment/unanchored permission = %q %v logs %q", got, ok, *logs)
	}

	if got := Inference("route=gw\ninference=gw-eu # comment\n"); got != "gw-eu" {
		t.Errorf("Inference = %q, want gw-eu", got)
	}
	if got := Inference("route=gw\n# inference=ghost\n"); got != "" {
		t.Errorf("commented Inference = %q, want empty", got)
	}
	if got := Inference("route=gw\ninference=   \n"); got != "" {
		t.Errorf("empty Inference = %q, want empty", got)
	}

	type numericCase struct {
		text     string
		reader   SettingReader
		fallback float64
		want     float64
		wantLog  string
	}
	cases := []numericCase{
		{"", ReaderIdleDays, DefaultIdleDays, 1.0, ""},
		{"idle_days=2.5\n", ReaderIdleDays, DefaultIdleDays, 2.5, ""},
		{"idle_days= 3 # inline\n", ReaderIdleDays, DefaultIdleDays, 3.0, ""},
		{"idle_days=0\n", ReaderIdleDays, DefaultIdleDays, 0.0, ""},
		{"idle_days=.\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=. is not a number; using the default 1"},
		{"idle_days=1..0\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=1..0 is not a number; using the default 1"},
		{"idle_days=0.5.5\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=0.5.5 is not a number; using the default 1"},
		{"idle_days=1e3\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=1e3 is not a number; using the default 1"},
		{"idle_days=-1\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=-1 is not a number; using the default 1"},
		{"idle_days=NaN\n", ReaderIdleDays, DefaultIdleDays, 1.0, "config: idle_days=NaN is not a number; using the default 1"},
		{"# idle_days=9\n", ReaderIdleDays, DefaultIdleDays, 1.0, ""},
		{"idle_days=4\nidle_days=9\n", ReaderIdleDays, DefaultIdleDays, 4.0, ""},
		{"purge_days=7.25\n", ReaderPurgeDays, DefaultPurgeDays, 7.25, ""},
		{"purge_days=bogus\n", ReaderPurgeDays, DefaultPurgeDays, 7.0, "config: purge_days=bogus is not a number; using the default 7"},
		{"park_hours=4.5\n", ReaderParkHours, DefaultParkHours, 4.5, ""},
		{"park_hours=0\n", ReaderParkHours, DefaultParkHours, 0.0, ""},
		{"park_hours=1.2.3\n", ReaderParkHours, DefaultParkHours, 6.0, "config: park_hours=1.2.3 is not a number; using the default 6"},
	}
	for _, tc := range cases {
		log, logs := configLogs()
		got := DaysSetting(tc.text, tc.reader, tc.fallback, log)
		if got != tc.want {
			t.Errorf("DaysSetting(%q, %v) = %v, want %v", tc.text, tc.reader, got, tc.want)
		}
		if tc.wantLog == "" {
			if len(*logs) != 0 {
				t.Errorf("DaysSetting(%q) logged %q, want none", tc.text, *logs)
			}
		} else if len(*logs) != 1 || (*logs)[0] != tc.wantLog {
			t.Errorf("DaysSetting(%q) logs = %q, want [%q]", tc.text, *logs, tc.wantLog)
		}
	}
	if got := IdleDays("idle_days=1.75\n", nil); got != 1.75 {
		t.Errorf("IdleDays = %v, want 1.75", got)
	}
	if got := PurgeDays("", nil); got != DefaultPurgeDays {
		t.Errorf("PurgeDays default = %v, want %v", got, DefaultPurgeDays)
	}
	if got := ParkHours("park_hours=2.25\n", nil); got != 2.25 {
		t.Errorf("ParkHours = %v, want 2.25", got)
	}
}

func TestRetireSetCanonicalAndParseGrammar(t *testing.T) {
	root := t.TempDir()
	realFolder := configDir(t, root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(realFolder, alias); err != nil {
		t.Fatal(err)
	}
	realFolder = configDir(t, root, "real") // canonical target, not the alias spelling

	log, logs := configLogs()
	retired := RetireSet("retire= "+alias+" # comment\nretire=\n", log)
	if _, ok := retired[realFolder]; !ok || len(retired) != 1 {
		t.Fatalf("RetireSet = %v, want canonical %q", retired, realFolder)
	}
	if len(*logs) != 0 {
		t.Fatalf("retire logs = %q", *logs)
	}

	text := "route=gw\n" + realFolder + "\nretire=" + alias + "\n# retire=" + realFolder + "\n"
	if hosts := ParseConfig(text, nil); len(hosts) != 0 {
		t.Fatalf("retired canonical folder hosted: %+v", hosts)
	}
	// Commenting the retire line reattaches the folder; an unresolvable retire
	// marker is dropped (with its refusal logged) and never matches a folder.
	log, logs = configLogs()
	hosts := ParseConfig("route=gw\n# retire="+realFolder+"\n"+realFolder+" -- arg\n", log)
	if len(hosts) != 1 || hosts[0].Folder != realFolder || !slices.Equal(hosts[0].Args, []string{"arg"}) {
		t.Fatalf("commented retire parse = %+v", hosts)
	}
	badRetire := "retire=bad\x00marker\n"
	if got := RetireSet(badRetire, log); len(got) != 0 {
		t.Fatalf("unresolvable retire = %v, want empty", got)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "config: cannot resolve") ||
		!strings.Contains((*logs)[0], "embedded null byte") {
		t.Fatalf("bad retire logs = %q", *logs)
	}
}

func TestConfigParseGrammarFoldersRoutesArgsAndRefusals(t *testing.T) {
	root := t.TempDir()
	folderA := configDir(t, root, "A")
	folderB := configDir(t, root, "B")
	folderC := configDir(t, root, "C")
	folderD := configDir(t, root, "D")
	folderE := configDir(t, root, "E")
	folderF := configDir(t, root, "F")
	folderG := configDir(t, root, "G")

	text := "route=early\n" +
		"# " + folderG + " route=commented\n" +
		folderA + " # inline comment\n" +
		folderB + " route=own -- --flag value\n" +
		folderA + " route=second -- one   two\n" +
		folderC + " -- x   y\n" +
		folderD + " --session-id abc\n" +
		folderE + " -- --session-id=abc\n" +
		"route= final # trailing\n" +
		folderF + " -- --session-id pinned-dir\n"
	log, logs := configLogs()
	hosts := ParseConfig(text, log)
	want := []HostEntry{
		{Folder: folderA, Route: "second", Args: []string{"one", "two"}},
		{Folder: folderB, Route: "own", Args: []string{"--flag", "value"}},
		{Folder: folderC, Route: "final", Args: []string{"x", "y"}},
		{Folder: folderD, Route: "final"},
		{Folder: folderE, Route: "final", Args: []string{"--session-id=abc"}},
	}
	if len(hosts) != len(want) {
		t.Fatalf("Parse = %+v, want %+v", hosts, want)
	}
	for i := range want {
		if hosts[i].Folder != want[i].Folder || hosts[i].Route != want[i].Route ||
			!slices.Equal(hosts[i].Args, want[i].Args) {
			t.Errorf("Parse[%d] = %+v, want %+v", i, hosts[i], want[i])
		}
	}
	refusal := folderF + ": refused, pinned --session-id hosts are not supported in rc-hosts (use ccmorph-rc directly)"
	if len(*logs) != 1 || (*logs)[0] != refusal {
		t.Fatalf("refusal logs = %q, want [%q]", *logs, refusal)
	}

	// No global route: a folder with no own route is excluded, while another
	// folder's own route still hosts it. Empty final route makes own-route
	// folders survive and bare folders vanish.
	hosts = ParseConfig(folderA+"\n"+folderB+" route=own\n", nil)
	if len(hosts) != 1 || hosts[0].Folder != folderB || hosts[0].Route != "own" {
		t.Fatalf("no-global-route parse = %+v", hosts)
	}
	hosts = ParseConfig("route=gone\n"+folderA+" route=own\n"+folderB+"\nroute=\n", nil)
	if len(hosts) != 1 || hosts[0].Folder != folderA || hosts[0].Route != "own" {
		t.Fatalf("empty-final-route parse = %+v", hosts)
	}

	// An own route in the args (after " -- ") is never a folder override.
	hosts = ParseConfig("route=gw\n"+folderA+" -- route=not-own\n", nil)
	if len(hosts) != 1 || hosts[0].Route != "gw" || !slices.Equal(hosts[0].Args, []string{"route=not-own"}) {
		t.Fatalf("route in args parse = %+v", hosts)
	}

	// A valueless route= pin is no pin; spaces around own route value work.
	hosts = ParseConfig("route=gw\n"+folderA+" route=\n", nil)
	if len(hosts) != 1 || hosts[0].Route != "gw" {
		t.Fatalf("valueless pin parse = %+v", hosts)
	}
	hosts = ParseConfig(folderA+" route=own   \n", nil)
	if len(hosts) != 1 || hosts[0].Route != "own" {
		t.Fatalf("trailing-space own route parse = %+v", hosts)
	}
	hosts = ParseConfig("route=gw\n"+folderA+" route=  own\n", nil)
	if len(hosts) != 1 || hosts[0].Route != "gw" {
		t.Fatalf("space-after-equals own route parse = %+v", hosts)
	}
}

func TestConfigParseResolveRefusalsAndTilde(t *testing.T) {
	root := t.TempDir()
	valid := configDir(t, root, "valid")
	home := configDir(t, root, "home")
	t.Setenv("HOME", home)

	loopA := filepath.Join(root, "loop-a")
	loopB := filepath.Join(root, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	log, logs := configLogs()
	text := "route=gw\n" +
		filepath.Join(root, "nul\x00bad") + "\n" +
		loopA + "\n" +
		"~/project\n" +
		filepath.Join(root, "missing-folder") + "\n" +
		valid + "\n"
	hosts := ParseConfig(text, log)
	wantTilde := filepath.Join(home, "project")
	wantMissing := filepath.Join(root, "missing-folder")
	if len(hosts) != 3 {
		t.Fatalf("Parse with malformed paths = %+v, want 3 hosts (logs %q)", hosts, *logs)
	}
	if hosts[0].Folder != wantTilde || hosts[1].Folder != wantMissing || hosts[2].Folder != valid {
		t.Fatalf("Parse folders = %q, %q, %q; want %q, %q, %q",
			hosts[0].Folder, hosts[1].Folder, hosts[2].Folder, wantTilde, wantMissing, valid)
	}
	if len(*logs) != 2 {
		t.Fatalf("malformed path logs = %q, want 2", *logs)
	}
	for _, line := range *logs {
		if !strings.Contains(line, "config: cannot resolve") {
			t.Errorf("unexpected refusal log %q", line)
		}
	}
	if !strings.Contains((*logs)[0], "embedded null byte") {
		t.Errorf("NUL refusal log = %q", (*logs)[0])
	}
	if !strings.Contains((*logs)[1], "loop-a") {
		t.Errorf("symlink loop refusal log = %q", (*logs)[1])
	}

	// The exported resolver is the same gate.
	if _, ok := ResolveConfigPath(filepath.Join(root, "nul\x00bad"), nil); ok {
		t.Error("ResolveConfigPath accepted an embedded NUL")
	}
	if _, ok := ResolveConfigPath(loopA, nil); ok {
		t.Error("ResolveConfigPath accepted a symlink loop")
	}
	if got, ok := ResolveConfigPath("~/project", nil); !ok || got != wantTilde {
		t.Errorf("ResolveConfigPath(~/project) = %q %v, want %q", got, ok, wantTilde)
	}
}
