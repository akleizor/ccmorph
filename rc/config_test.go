package rc

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func collectLogs() (*[]string, func(string, ...any)) {
	var logs []string
	return &logs, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
}

func TestConfigSettingsRegistryAndPrefixes(t *testing.T) {
	reg := SettingsRegistry()
	prefixes := SettingsPrefixes()
	if len(reg) != len(prefixes) || len(reg) == 0 {
		t.Fatalf("registry/prefixes length mismatch: %d vs %d", len(reg), len(prefixes))
	}
	seenIDs := make(map[SettingID]bool, len(reg))
	seenPrefixes := make(map[string]bool, len(reg))
	for i, e := range reg {
		if prefixes[i] != e.Prefix {
			t.Fatalf("SettingsPrefixes[%d] = %q, want %q", i, prefixes[i], e.Prefix)
		}
		if seenIDs[e.ID] {
			t.Fatalf("duplicate SettingID %v", e.ID)
		}
		if seenPrefixes[e.Prefix] {
			t.Fatalf("duplicate prefix %q", e.Prefix)
		}
		seenIDs[e.ID] = true
		seenPrefixes[e.Prefix] = true
		got, ok := SettingsKey(e.ID)
		if !ok || got != e.Prefix {
			t.Fatalf("SettingsKey(%v) = (%q, %v), want (%q, true)", e.ID, got, ok, e.Prefix)
		}
	}
	if _, ok := SettingsKey(SettingID(999)); ok {
		t.Fatal("SettingsKey(unknown) returned ok=true, want false")
	}

	// No registered setting line (with or without comments/spaces) may ever be parsed as a folder.
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Join([]string{
		"route=gw",
		"idle_days=2 # comment",
		"purge_days= 14",
		"park_hours=0",
		"permission=bypassPermissions",
		"inference=gateway",
		"retire=/nonexistent/retired",
		"tier.opus=model-x",
		dir,
	}, "\n")
	logs, logf := collectLogs()
	got := ParseHostsConfig(cfg, logf)
	if len(*logs) != 0 {
		t.Fatalf("unexpected logs: %v", *logs)
	}
	if len(got) != 1 {
		t.Fatalf("ParseHostsConfig returned %d entries (%v), want 1 (%s)", len(got), got, realDir)
	}
	if spec, ok := got[realDir]; !ok || spec.Route != "gw" || len(spec.Args) != 0 {
		t.Fatalf("got[%s] = %+v, want {Route:gw Args:[]}", realDir, spec)
	}
}

func TestConfigLineRuleAndSettingsReaders(t *testing.T) {
	text := strings.Join([]string{
		"  # full comment with inference=fake permission=auto idle_days=99",
		"permission=  acceptEdits  # inline comment",
		"inference=  edge-a # another comment",
		"idle_days= 2.5 # days",
		"purge_days=10.",
		"park_hours=.25",
		"tier.sonnet = custom-sonnet # override",
		"tier.haiku = ",
	}, "\r\n")

	logs, logf := collectLogs()
	if got := PermissionMode(text, logf); got != "acceptEdits" {
		t.Fatalf("PermissionMode = %q, want acceptEdits", got)
	}
	if got, ok := InferenceName(text); !ok || got != "edge-a" {
		t.Fatalf("InferenceName = (%q, %v), want (edge-a, true)", got, ok)
	}
	if got := Inference(text); got != "edge-a" {
		t.Fatalf("Inference = %q, want edge-a", got)
	}
	if got := IdleDays(text, logf); got != 2.5 {
		t.Fatalf("IdleDays = %v, want 2.5", got)
	}
	if got := PurgeDays(text, logf); got != 10.0 {
		t.Fatalf("PurgeDays = %v, want 10", got)
	}
	if got := ParkHours(text, logf); got != 0.25 {
		t.Fatalf("ParkHours = %v, want 0.25", got)
	}
	if got := HostTierMap(text, nil); !reflect.DeepEqual(got, map[string]string{"sonnet": "custom-sonnet"}) {
		t.Fatalf("HostTierMap = %v, want {sonnet:custom-sonnet}", got)
	}
	if len(*logs) != 0 {
		t.Fatalf("unexpected logs: %v", *logs)
	}

	// Commented-out inference= does not count as a setting.
	if name, ok := InferenceName("# inference=gw\n"); ok || name != "" {
		t.Fatalf("commented inference = (%q, %v), want ('', false)", name, ok)
	}
	if got := Inference("# inference=gw\n"); got != "" {
		t.Fatalf("Inference(commented) = %q, want empty", got)
	}
}

func TestConfigPermissionModeValidation(t *testing.T) {
	for _, mode := range PermissionModes() {
		logs, logf := collectLogs()
		if got := PermissionMode("permission="+mode+"\n", logf); got != mode {
			t.Fatalf("PermissionMode(%q) = %q, want %q", mode, got, mode)
		}
		if len(*logs) != 0 {
			t.Fatalf("unexpected log for valid mode %q: %v", mode, *logs)
		}
	}

	logs, logf := collectLogs()
	if got := PermissionMode("permission=yolo\n", logf); got != "" {
		t.Fatalf("PermissionMode(yolo) = %q, want empty", got)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "config: permission=yolo is not one of") {
		t.Fatalf("logs = %v, want refusal mentioning permission=yolo", *logs)
	}
}

func TestConfigDaysSettingsDefaultsAndMalformed(t *testing.T) {
	// Absent -> documented defaults, zero logs.
	logs, logf := collectLogs()
	if got := IdleDays("", logf); got != DefaultIdleDays {
		t.Fatalf("IdleDays('') = %v, want %v", got, DefaultIdleDays)
	}
	if got := PurgeDays("", logf); got != DefaultPurgeDays {
		t.Fatalf("PurgeDays('') = %v, want %v", got, DefaultPurgeDays)
	}
	if got := ParkHours("", logf); got != DefaultParkHours {
		t.Fatalf("ParkHours('') = %v, want %v", got, DefaultParkHours)
	}
	if len(*logs) != 0 {
		t.Fatalf("unexpected logs for absent defaults: %v", *logs)
	}

	// Malformed inputs (including '.', '1..0', negative, scientific, text) fall back and log.
	for _, bad := range []string{".", "1..0", "-1", "1e2", "NaN", "inf", "abc", "2 days"} {
		logs, logf := collectLogs()
		if got := IdleDays("idle_days="+bad+"\n", logf); got != DefaultIdleDays {
			t.Fatalf("IdleDays(%q) = %v, want %v", bad, got, DefaultIdleDays)
		}
		if len(*logs) != 1 || !strings.Contains((*logs)[0], "is not a number; using the default 1") {
			t.Fatalf("IdleDays(%q) logs = %v, want malformed warning", bad, *logs)
		}
	}

	// Zero is explicitly valid (e.g. park_hours=0 keeps every idle process).
	logs, logf = collectLogs()
	if got := ParkHours("park_hours=0\n", logf); got != 0 {
		t.Fatalf("ParkHours('0') = %v, want 0", got)
	}
	if len(*logs) != 0 {
		t.Fatalf("unexpected logs for park_hours=0: %v", *logs)
	}
}

func TestConfigRetireSetAndParseHosts(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	repoRetired := filepath.Join(base, "repo retired")
	repoPinned := filepath.Join(base, "repo-pinned")
	for _, d := range []string{repoA, repoB, repoRetired, repoPinned} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink to repoRetired to verify retire matching compares canonical paths.
	retiredLink := filepath.Join(base, "retired-link")
	if err := os.Symlink(repoRetired, retiredLink); err != nil {
		t.Fatal(err)
	}
	// Symlink loop to verify malformed path skips without crashing (#414).
	loopA := filepath.Join(base, "loop-a")
	loopB := filepath.Join(base, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	cfg := strings.Join([]string{
		"route=default-gw",
		"retire=" + repoRetired + " # spaces survive in retire=",
		"retire=" + loopA,
		repoA + " -- --name alpha --verbose",
		repoB + " route=custom-gw -- --flag=1",
		retiredLink + " route=default-gw",
		repoPinned + " -- --session-id sess_123 --other",
		loopA + " route=default-gw",
		"/tmp/bad\x00path route=default-gw",
	}, "\n")

	logs, logf := collectLogs()
	retired := RetireSet(cfg, logf)
	wantRetired := filepath.Join(realBase, "repo retired")
	if _, ok := retired[wantRetired]; !ok || len(retired) != 1 {
		t.Fatalf("RetireSet = %v, want only %q", retired, wantRetired)
	}

	logs, logf = collectLogs()
	got := ParseHostsConfig(cfg, logf)

	wantA := filepath.Join(realBase, "repo-a")
	wantB := filepath.Join(realBase, "repo-b")
	if len(got) != 2 {
		t.Fatalf("ParseHostsConfig returned %d hosts (%v), want 2", len(got), got)
	}
	if spec := got[wantA]; spec.Route != "default-gw" || !slices.Equal(spec.Args, []string{"--name", "alpha", "--verbose"}) {
		t.Fatalf("got[repo-a] = %+v, want default-gw [--name alpha --verbose]", spec)
	}
	if spec := got[wantB]; spec.Route != "custom-gw" || !slices.Equal(spec.Args, []string{"--flag=1"}) {
		t.Fatalf("got[repo-b] = %+v, want custom-gw [--flag=1]", spec)
	}

	// Verify refusals were logged for --session-id, loopA, and NUL byte.
	joinedLogs := strings.Join(*logs, "\n")
	for _, needle := range []string{
		"pinned --session-id hosts are not supported in rc-hosts",
		"config: cannot resolve",
		"embedded null byte",
	} {
		if !strings.Contains(joinedLogs, needle) {
			t.Fatalf("logs missing %q:\n%s", needle, joinedLogs)
		}
	}

	// Entries without any default or inline route are omitted.
	noRoute := ParseHostsConfig(repoA+"\n", nil)
	if len(noRoute) != 0 {
		t.Fatalf("ParseHostsConfig without route = %v, want empty", noRoute)
	}

	// Tilde expansion resolves against HOME.
	t.Setenv("HOME", base)
	tildeGot := ParseHostsConfig("route=gw\n~/repo-a\n", nil)
	if _, ok := tildeGot[wantA]; !ok {
		t.Fatalf("tilde path did not resolve to %q: %v", wantA, tildeGot)
	}
}
