package rc

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadConfigRefusesFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rc-hosts.conf")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		text string
		ok   bool
	}
	done := make(chan result, 1)
	go func() {
		text, ok := ReadConfig(path, nil)
		done <- result{text, ok}
	}()
	select {
	case got := <-done:
		if got != (result{}) {
			t.Fatalf("ReadConfig(FIFO) = (%q, %t), want (\"\", false)", got.text, got.ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadConfig blocked on a FIFO with no writer")
	}
}

func writeFileWithMtime(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestReloadRetainsRunningFoldersOnUnreadableConfigAndRetries(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stateRoot := filepath.Join(base, "state")
	cfgPath := filepath.Join(base, "rc-hosts.conf")

	t1 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	writeFileWithMtime(t, cfgPath, []byte("route=gw\npermission=bypassPermissions\n"+repoA+"\n"), t1)

	logs, logf := collectLogs()
	reloader := NewConfigReloader(cfgPath, stateRoot, nil, logf)
	ctx := context.Background()

	snap, changed, ok := reloader.Check(ctx)
	if !ok || !changed {
		t.Fatalf("initial Check = (changed=%v, ok=%v), want (true, true)", changed, ok)
	}
	wantA := filepath.Join(realBase, "repo-a")
	wantB := filepath.Join(realBase, "repo-b")
	if _, exists := snap.Hosts[wantA]; !exists || len(snap.Hosts) != 1 {
		t.Fatalf("initial hosts = %v, want only %s", snap.Hosts, wantA)
	}
	if snap.Permission != "bypassPermissions" {
		t.Fatalf("Permission = %q, want bypassPermissions", snap.Permission)
	}

	// Unchanged tick is a no-op.
	_, changed, ok = reloader.Check(ctx)
	if !ok || changed {
		t.Fatalf("unchanged Check = (changed=%v, ok=%v), want (false, true)", changed, ok)
	}

	// #340 case 1: file changes (new mtime) and turns unreadable before ReadConfig.
	// Reloader must retain repoA, log the error, and leave seen mtime uncommitted.
	t2 := t1.Add(10 * time.Second)
	writeFileWithMtime(t, cfgPath, []byte("route=gw\n"+repoB+"\n"), t2)
	if err := os.Chmod(cfgPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })

	if os.Geteuid() != 0 {
		snap, changed, ok = reloader.Check(ctx)
		if ok || changed {
			t.Fatalf("unreadable Check = (changed=%v, ok=%v), want (false, false)", changed, ok)
		}
		if _, exists := snap.Hosts[wantA]; !exists || len(snap.Hosts) != 1 {
			t.Fatalf("unreadable reload dropped prior hosts: %v", snap.Hosts)
		}
		if len(*logs) == 0 || !strings.Contains((*logs)[len(*logs)-1], "config not read, keeping the loaded folders") {
			t.Fatalf("expected unreadable log, got: %v", *logs)
		}

		// Restoring permissions without changing mtime must retry cleanly on next Check (#340).
		if err := os.Chmod(cfgPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(cfgPath, t2, t2); err != nil {
			t.Fatal(err)
		}
		snap, changed, ok = reloader.Check(ctx)
		if !ok || !changed {
			t.Fatalf("retry after chmod Check = (changed=%v, ok=%v), want (true, true)", changed, ok)
		}
		if _, exists := snap.Hosts[wantB]; !exists || len(snap.Hosts) != 1 {
			t.Fatalf("retry hosts = %v, want only %s", snap.Hosts, wantB)
		}
	}

	// #340 case 2: undecodable UTF-8 bytes (mid-byte write) also retain running folders and retry.
	t3 := t2.Add(10 * time.Second)
	writeFileWithMtime(t, cfgPath, []byte{0xff, 0xfe, 0xfd}, t3)
	snap, changed, ok = reloader.Check(ctx)
	if ok || changed {
		t.Fatalf("invalid UTF-8 Check = (changed=%v, ok=%v), want (false, false)", changed, ok)
	}
	if len(snap.Hosts) != 1 {
		t.Fatalf("invalid UTF-8 reload dropped prior hosts: %v", snap.Hosts)
	}
}

func TestReloadLogsConfigFailureOncePerEpisode(t *testing.T) {
	for _, tc := range []struct {
		name, warning string
		interrupt     func(t *testing.T, path string, replace func()) func()
	}{
		{"unsearchable-parent-audit-37-f2", "config not statted", func(t *testing.T, path string, _ func()) func() {
			if os.Geteuid() == 0 {
				t.Skip("root can stat files in an unsearchable directory")
			}
			dir := filepath.Dir(path)
			restore := func() {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(restore)
			if err := os.Chmod(dir, 0o000); err != nil {
				t.Fatal(err)
			}
			return restore
		}},
		{"missing-after-load-audit-37-f2", "config not statted", func(t *testing.T, path string, replace func()) func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return replace
		}},
		{"invalid-utf8-audit-37-f2", "config not read", func(t *testing.T, path string, replace func()) func() {
			writeFileWithMtime(t, path, []byte{0xff}, time.Unix(200, 0))
			return replace
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkConfigOutageEpisodes(t, tc.warning, tc.interrupt)
		})
	}
}

func checkConfigOutageEpisodes(t *testing.T, warning string, interrupt func(*testing.T, string, func()) func()) {
	t.Helper()
	base := t.TempDir()
	path := filepath.Join(base, "config", "rc-hosts.conf")
	mtime := time.Unix(100, 0)
	config := []byte("route=gw\ninference=xprof\n" + base + "\n")
	replace := func() { writeFileWithMtime(t, path, config, mtime) }
	replace()
	logs, logf := collectLogs()
	r := NewConfigReloader(path, base, nil, logf)
	now := mtime
	r.Now = func() time.Time { return now }
	before, changed, ok := r.Check(t.Context())
	if !changed || !ok || len(before.Hosts) != 1 {
		t.Fatalf("initial Check = (hosts=%v, changed=%v, ok=%v)", before.Hosts, changed, ok)
	}
	for episode := 1; episode <= 2; episode++ {
		restore := interrupt(t, path, replace)
		for range 12 {
			now = now.Add(hostTick)
			snap, changed, ok := r.Check(t.Context())
			if changed || ok || !reflect.DeepEqual(snap, before) {
				t.Fatalf("failed Check = (%+v, %v, %v), want unchanged snapshot and (false, false)", snap, changed, ok)
			}
		}
		if len(*logs) != episode || !strings.Contains((*logs)[episode-1], warning) {
			t.Fatalf("episode %d: wanted one new %q log, got %v", episode, warning, *logs)
		}
		restore() // The recovered file has its original contents and mtime.
		snap, changed, ok := r.Check(t.Context())
		if changed || !ok || !reflect.DeepEqual(snap, before) {
			t.Fatalf("recovered Check = (%+v, %v, %v), want unchanged snapshot and (false, true)", snap, changed, ok)
		}
	}
}

func TestReloadLogsAgainAfterRecoveryToAbsentConfigAudit38D1(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "rc-hosts.conf")
	logs, logf := collectLogs()
	r := NewConfigReloader(path, base, nil, logf)
	now := time.Unix(100, 0)
	r.Now = func() time.Time { return now }

	if _, changed, ok := r.Check(t.Context()); !changed || !ok {
		t.Fatalf("startup with absent config: changed=%v ok=%v, want true, true", changed, ok)
	}
	for episode := 1; episode <= 2; episode++ {
		now = now.Add(hostTick)
		writeFileWithMtime(t, path, []byte{0xff}, now)
		if _, changed, ok := r.Check(t.Context()); changed || ok {
			t.Fatalf("episode %d invalid config: changed=%v ok=%v, want false, false", episode, changed, ok)
		}
		if len(*logs) != episode || !strings.Contains((*logs)[episode-1], "config not read") {
			t.Fatalf("episode %d: wanted %d config-not-read logs, got %v", episode, episode, *logs)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		now = now.Add(hostTick)
		if _, changed, ok := r.Check(t.Context()); changed || !ok {
			t.Fatalf("episode %d recovery to absent: changed=%v ok=%v, want false, true", episode, changed, ok)
		}
	}
}

func TestReloadDoesNotRepeatConfigWarningsOnRouteRetry(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "hosts.conf")
	now := time.Unix(100, 0)
	config := []byte("idle_days=2\npermission=bogus\ninference=xprof\n" + base + " route=unread\n")
	writeFileWithMtime(t, path, config, now)
	logs, logf := collectLogs()
	env := NewEnvSession(nil)
	reads := 0
	env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		if !slices.Equal(args, []string{"--internal", "cli", "get", "unread", "--json"}) {
			t.Fatalf("unexpected profile read: %v", args)
		}
		reads++
		return CoreResult{ExitCode: 1}, nil
	}
	r := NewConfigReloader(path, base, env, logf)
	r.Now = func() time.Time { return now }
	before, changed, ok := r.Check(t.Context())
	if !changed || ok || !before.UnreadableRoutes["unread"] || before.Inference != "xprof" || before.Text != string(config) {
		t.Fatalf("initial Check = (%+v, %v, %v), want loaded config with unreadable route", before, changed, ok)
	}
	for range 20 {
		now = now.Add(hostTick)
		snap, changed, ok := r.Check(t.Context())
		if changed || ok || !reflect.DeepEqual(snap, before) {
			t.Fatalf("retry Check = (%+v, %v, %v), want unchanged snapshot with unreadable route", snap, changed, ok)
		}
	}
	if reads < 3 {
		t.Fatalf("wanted repeated profile reads, got %d total", reads)
	}
	writeFileWithMtime(t, path, config, now) // A touch must not repeat warnings either.
	r.Check(t.Context())
	for _, warning := range []string{`setting "idle_days" is unsupported`, "permission=bogus is not one of"} {
		if got := strings.Count(strings.Join(*logs, "\n"), warning); got != 1 {
			t.Errorf("audit-37-f2: %q logged %d times, want once; logs: %v", warning, got, *logs)
		}
	}
}

func TestReloadProfileStampOnlyChangeUpdatesDesiredState(t *testing.T) {
	base := t.TempDir()
	a, b := t.TempDir(), t.TempDir()
	cfgPath, profPath := filepath.Join(base, "hosts.conf"), filepath.Join(base, "b.conf")
	config := a + " route=a\n" + b + " route=b\n"
	now := time.Unix(100, 0)
	writeFileWithMtime(t, cfgPath, []byte(config), now)
	writeFileWithMtime(t, profPath, []byte("type=gateway\n"), now)

	logs, logf := collectLogs()
	env := NewEnvSession(nil)
	env.Log = func(msg string) { logf("%s", msg) }
	profileB := `{"type":"gateway","tiers":{"opus":"model-v1","haiku":"claude-haiku-5"},"model_map":{"m-old":"target-v1"}}`
	var calls []string
	env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		calls = append(calls, args[3])
		switch args[3] {
		case "a":
			return CoreResult{Stdout: `{"tiers":{}}`}, nil
		case "b":
			return CoreResult{Stdout: profileB}, nil
		default:
			t.Fatalf("unexpected core command: %v", args)
			return CoreResult{}, nil
		}
	}
	r := NewConfigReloader(cfgPath, base, env, logf)
	r.Now = func() time.Time { return now }
	check := func(wantChanged, wantOK bool, wantCalls ...string) ConfigSnapshot {
		t.Helper()
		calls = nil
		snap, changed, ok := r.Check(t.Context())
		if changed != wantChanged || ok != wantOK || !slices.Equal(calls, wantCalls) {
			t.Fatalf("Check at %v = (%v, %v), reads %v; want (%v, %v), reads %v", now, changed, ok, calls, wantChanged, wantOK, wantCalls)
		}
		return snap
	}
	before := check(true, true, "a", "b")

	// An invalid profile must not publish its new type or model map on failure.
	profileB = `{"type":"provider","model_map":{"m-old":"not-ready"}}`
	writeFileWithMtime(t, profPath, []byte("type=provider\n"), now.Add(time.Second))
	if snap := check(false, false, "b"); !reflect.DeepEqual(snap, before) {
		t.Fatalf("audit-36-m1: failed edit lost last good snapshot: %+v", snap)
	}
	writeFileWithMtime(t, cfgPath, []byte("tier.sonnet=config-model\n"+config), now.Add(time.Second))
	fallback := check(true, false, "a", "b")
	if !reflect.DeepEqual(fallback.Tiers["b"], map[string]string{"opus": "model-v1", "sonnet": "config-model"}) ||
		fallback.UnreadableRoutes["b"] || fallback.ModelMaps["b"]["m-old"] != "target-v1" {
		t.Fatalf("audit-36-m1: fallback did not retain last good profile and overlay config: %+v", fallback)
	}

	for _, delay := range []time.Duration{4, 8, 16, 30, 30} {
		now = now.Add(delay*time.Second - time.Nanosecond)
		check(false, false)
		now = now.Add(time.Nanosecond)
		check(false, false, "b")
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "b: cannot read the profile's tiers") {
		t.Fatalf("wanted one failure log, got %v", *logs)
	}

	profileB = `{"type":"provider","tiers_route":{"opus":"model-v2"},"model_map":{"m-old":"target-v2"}}`
	// A new profile stamp bypasses backoff; it must not reread route a.
	writeFileWithMtime(t, profPath, []byte("type=provider\n# fixed\n"), now)
	recovered := check(true, true, "b")
	if recovered.Tiers["b"]["opus"] != "model-v2" || recovered.ModelMaps["b"]["m-old"] != "target-v2" {
		t.Fatalf("profile recovery did not publish new tiers and model map: %+v", recovered)
	}
	check(false, true)

	// Removing a failed route cancels its retry and clears degraded status.
	profileB = "invalid"
	writeFileWithMtime(t, profPath, []byte("broken"), now.Add(time.Second))
	check(false, false, "b")
	writeFileWithMtime(t, cfgPath, []byte("route=a\n"+a+"\n"), now)
	removed := check(true, true, "a")
	if !slices.Equal(removed.Routes, []string{"a"}) || len(removed.Tiers) != 1 {
		t.Fatalf("removed route still configured: %+v", removed)
	}
	now = now.Add(time.Minute)
	check(false, true)
}
