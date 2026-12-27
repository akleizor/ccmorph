package rc

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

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

	// Removing the config file stops hosting cleanly (stamp.Exists == false).
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	snap, changed, ok = reloader.Check(ctx)
	if !ok || !changed {
		t.Fatalf("removed config Check = (changed=%v, ok=%v), want (true, true)", changed, ok)
	}
	if len(snap.Hosts) != 0 || len(snap.Routes) != 0 {
		t.Fatalf("removed config should empty hosts/routes, got hosts=%v routes=%v", snap.Hosts, snap.Routes)
	}
}

func TestReloadProfileStampOnlyChangeUpdatesDesiredState(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(base, "state")
	cfgPath := filepath.Join(base, "rc-hosts.conf")
	profPath := filepath.Join(stateRoot, "gw.conf")

	t1 := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	writeFileWithMtime(t, cfgPath, []byte("route=gw\n"+repo+"\n"), t1)
	writeFileWithMtime(t, profPath, []byte("type=gateway\n"), t1)

	tierVersion := 1
	runner := func(_ context.Context, _ string, _ string, args []string, _ []string) (CoreResult, error) {
		if len(args) >= 4 && args[0] == "cli" && args[1] == "get" && args[2] == "gw" {
			if tierVersion == 1 {
				return CoreResult{Stdout: `{"type":"gateway","tiers":{"opus":"model-v1"},"model_map":{"m-old":"m-target-1"}}`}, nil
			}
			return CoreResult{Stdout: `{"type":"gateway","tiers":{"opus":"model-v2"},"model_map":{"m-old":"m-target-2"}}`}, nil
		}
		return CoreResult{ExitCode: 1}, nil
	}
	env := NewEnvSession(nil)
	env.CorePath = "/fake/ccmorph-core"
	env.StateRoot = stateRoot
	env.Runner = runner
	reloader := NewConfigReloader(cfgPath, stateRoot, env, nil)
	ctx := context.Background()

	snap, changed, ok := reloader.Check(ctx)
	if !ok || !changed {
		t.Fatalf("initial Check = (changed=%v, ok=%v), want (true, true)", changed, ok)
	}
	if !slices.Equal(snap.Routes, []string{"gw"}) {
		t.Fatalf("Routes = %v, want [gw]", snap.Routes)
	}
	if !reflect.DeepEqual(snap.Tiers["gw"], map[string]string{"opus": "model-v1"}) {
		t.Fatalf("initial Tiers = %v, want {opus:model-v1}", snap.Tiers["gw"])
	}
	if !reflect.DeepEqual(snap.ModelMaps["gw"], map[string]string{"m-old": "m-target-1"}) {
		t.Fatalf("initial ModelMaps = %v, want {m-old:m-target-1}", snap.ModelMaps["gw"])
	}

	// Touch ONLY gw.conf (hosts config file untouched): reloader must refresh tiers & model_map.
	tierVersion = 2
	t2 := t1.Add(30 * time.Second)
	writeFileWithMtime(t, profPath, []byte("type=gateway\n# updated\n"), t2)

	snap, changed, ok = reloader.Check(ctx)
	if !ok || !changed {
		t.Fatalf("profile-only change Check = (changed=%v, ok=%v), want (true, true)", changed, ok)
	}
	if !reflect.DeepEqual(snap.Tiers["gw"], map[string]string{"opus": "model-v2"}) {
		t.Fatalf("updated Tiers = %v, want {opus:model-v2}", snap.Tiers["gw"])
	}
	if !reflect.DeepEqual(snap.ModelMaps["gw"], map[string]string{"m-old": "m-target-2"}) {
		t.Fatalf("updated ModelMaps = %v, want {m-old:m-target-2}", snap.ModelMaps["gw"])
	}

	// Subsequent unchanged Check is a no-op again.
	_, changed, ok = reloader.Check(ctx)
	if !ok || changed {
		t.Fatalf("post-profile-reload Check = (changed=%v, ok=%v), want (false, true)", changed, ok)
	}
}
