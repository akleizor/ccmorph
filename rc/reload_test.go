package rc

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type reloadCoreStub struct {
	doc   string
	fail  bool
	calls int
}

func newReloadFixture(t *testing.T, doc string) (*Reloader, *reloadCoreStub, *[]string, string, string, string) {
	t.Helper()
	root := t.TempDir()
	stateRoot := filepath.Join(root, "state")
	if err := os.MkdirAll(stateRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "rc-hosts")
	var logs []string
	log := func(line string) { logs = append(logs, line) }
	stub := &reloadCoreStub{doc: doc}
	session := &EnvSession{
		CorePath:  "/core",
		StateRoot: stateRoot,
		Log:       log,
		Runner: func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
			stub.calls++
			if stub.fail {
				return CoreResult{ExitCode: 1}, nil
			}
			return CoreResult{Stdout: stub.doc}, nil
		},
	}
	reloader := NewReloader(configPath, stateRoot, session)
	reloader.Log = log
	return reloader, stub, &logs, configPath, stateRoot, root
}

func reloadWriteConfig(t *testing.T, path, text string, second int) time.Time {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return reloadSetTime(t, path, second)
}

func reloadWriteProfile(t *testing.T, stateRoot, route string, second int) string {
	t.Helper()
	path := filepath.Join(stateRoot, route+".conf")
	if err := os.WriteFile(path, []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadSetTime(t, path, second)
	return path
}

func reloadSetTime(t *testing.T, path string, second int) time.Time {
	t.Helper()
	tm := time.Date(2026, 12, 27, 12, 0, second, 0, time.UTC)
	if err := os.Chtimes(path, tm, tm); err != nil {
		t.Fatal(err)
	}
	return tm
}

func reloadRunningKeys(snapshot ReloadSnapshot) []string {
	keys := make([]string, 0, len(snapshot.Running))
	for key := range snapshot.Running {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func reloadIsZeroResult(res ReloadResult) bool {
	return !res.Changed && !res.Reloaded && !res.ReadFailed && len(res.Started) == 0 && len(res.Stopped) == 0
}

func reloadHasLog(logs []string, substring string) int {
	count := 0
	for _, line := range logs {
		if strings.Contains(line, substring) {
			count++
		}
	}
	return count
}

func TestReloadInitialSnapshotUnchangedAndProfileOnlyChanges(t *testing.T) {
	const docV1 = `{"type":"sub","tiers":{"haiku":"gw/haiku1"},"model_map":{"claude-x":"target1"}}`
	reloader, stub, logs, configPath, stateRoot, root := newReloadFixture(t, docV1)
	folder := configDir(t, root, "A")
	profilePath := reloadWriteProfile(t, stateRoot, "gw", 10)
	configTime := reloadWriteConfig(t, configPath, "route=gw\n"+folder+" -- --flag\n", 5)
	ctx := context.Background()

	mt, ok := MtimeOf(configPath)
	if !ok || !mt.Equal(configTime) {
		t.Fatalf("MtimeOf(config) = %v %v, want %v", mt, ok, configTime)
	}
	if _, ok := MtimeOf(filepath.Join(root, "absent")); ok {
		t.Error("MtimeOf(absent) reported a stamp")
	}
	if reloader.DestructivePurgeAllowed() {
		t.Error("destructive purge allowed before the config was loaded")
	}

	res := reloader.Reload(ctx)
	if !res.Changed || !res.Reloaded || res.ReadFailed {
		t.Fatalf("initial Reload = %+v, want changed+reloaded", res)
	}
	if len(res.Stopped) != 0 || len(res.Started) != 2 {
		t.Fatalf("initial started/stopped = %+v / %+v", res.Started, res.Stopped)
	}
	edge, host := res.Started[0], res.Started[1]
	if !edge.Edge || edge.Route != "gw" || edge.Folder != bridgeDirForState(stateRoot) {
		t.Fatalf("first started host = %+v, want gw edge", edge)
	}
	if !maps.Equal(edge.Tiers, map[string]string{"haiku": "gw/haiku1"}) ||
		!maps.Equal(edge.ModelMap, map[string]string{"claude-x": "target1"}) {
		t.Fatalf("edge maps = %v / %v", edge.Tiers, edge.ModelMap)
	}
	if host.Edge || host.Folder != folder || host.Route != "gw" || host.Permission != "" ||
		!slices.Equal(host.Args, []string{"--flag"}) ||
		!maps.Equal(host.Tiers, map[string]string{"haiku": "gw/haiku1"}) {
		t.Fatalf("folder host = %+v", host)
	}
	if stub.calls != 1 {
		t.Fatalf("route tier reads = %d, want 1", stub.calls)
	}

	snap := reloader.Snapshot()
	if !snap.Loaded || snap.Text != "route=gw\n"+folder+" -- --flag\n" {
		t.Fatalf("snapshot loaded/text = %v %q", snap.Loaded, snap.Text)
	}
	if len(snap.Hosts) != 1 || snap.Hosts[0].Folder != folder || snap.Hosts[0].Route != "gw" ||
		!slices.Equal(snap.Hosts[0].Args, []string{"--flag"}) {
		t.Fatalf("snapshot hosts = %+v", snap.Hosts)
	}
	if !slices.Equal(snap.Routes, []string{"gw"}) || !slices.Equal(snap.HostedRoutes, []string{"gw"}) ||
		len(snap.RefusedRoutes) != 0 || snap.Permission != "" || snap.Inference != "" {
		t.Fatalf("snapshot routes/hosted/refused/perm/inference = %q %q %q %q %q",
			snap.Routes, snap.HostedRoutes, snap.RefusedRoutes, snap.Permission, snap.Inference)
	}
	if !maps.Equal(snap.Tiers["gw"], map[string]string{"haiku": "gw/haiku1"}) ||
		!maps.Equal(snap.ModelMaps["gw"], map[string]string{"claude-x": "target1"}) {
		t.Fatalf("snapshot maps = %v / %v", snap.Tiers, snap.ModelMaps)
	}
	if got := reloadRunningKeys(snap); !slices.Equal(got, []string{folder, "edge:gw"}) {
		t.Fatalf("running keys = %q", got)
	}
	if !reloader.DestructivePurgeAllowed() {
		t.Error("destructive purge refused after a successful load")
	}

	// Unchanged config and profile mtimes: no reload, no profile tier read.
	if res := reloader.Reload(ctx); !reloadIsZeroResult(res) {
		t.Fatalf("unchanged Reload = %+v, want zero", res)
	}
	if stub.calls != 1 {
		t.Fatalf("unchanged tick re-read profile tiers: calls=%d", stub.calls)
	}

	// Profile-only mtime change (config mtime untouched) reloads and restarts
	// hosts whose tiers changed, with the new tier map on the edge and folder.
	stub.doc = `{"type":"sub","tiers":{"haiku":"gw/haiku2"},"model_map":{"claude-x":"target1"}}`
	reloadSetTime(t, profilePath, 20)
	res = reloader.Reload(ctx)
	if !res.Changed || !res.Reloaded || res.ReadFailed {
		t.Fatalf("profile-only Reload = %+v", res)
	}
	if stub.calls != 2 {
		t.Fatalf("profile-only route tier reads = %d, want 2", stub.calls)
	}
	if len(res.Stopped) != 2 || res.Stopped[0].Edge || res.Stopped[0].Folder != folder ||
		!res.Stopped[1].Edge || res.Stopped[1].Route != "gw" {
		t.Fatalf("profile-only stopped order = %+v, want folder then edge", res.Stopped)
	}
	if len(res.Started) != 2 || !res.Started[0].Edge || res.Started[0].Route != "gw" ||
		res.Started[1].Edge || res.Started[1].Folder != folder {
		t.Fatalf("profile-only started order = %+v, want edge then folder", res.Started)
	}
	if !maps.Equal(res.Started[0].Tiers, map[string]string{"haiku": "gw/haiku2"}) ||
		!maps.Equal(res.Started[1].Tiers, map[string]string{"haiku": "gw/haiku2"}) {
		t.Fatalf("restarted tiers = %v / %v", res.Started[0].Tiers, res.Started[1].Tiers)
	}
	snap = reloader.Snapshot()
	if !maps.Equal(snap.Tiers["gw"], map[string]string{"haiku": "gw/haiku2"}) {
		t.Fatalf("snapshot tiers after profile change = %v", snap.Tiers)
	}
	if !maps.Equal(snap.Running["edge:gw"].Tiers, map[string]string{"haiku": "gw/haiku2"}) ||
		!maps.Equal(snap.Running[folder].Tiers, map[string]string{"haiku": "gw/haiku2"}) {
		t.Fatalf("running tiers after profile change = %+v", snap.Running)
	}
	if mt2, ok := MtimeOf(configPath); !ok || !mt2.Equal(configTime) {
		t.Fatalf("config mtime moved during profile-only test: %v %v", mt2, ok)
	}

	// Model-map-only change (tiers equal): only the shared edge restarts, never
	// the folder bridge.
	stub.doc = `{"type":"sub","tiers":{"haiku":"gw/haiku2"},"model_map":{"claude-x":"target2"}}`
	reloadSetTime(t, profilePath, 30)
	res = reloader.Reload(ctx)
	if !res.Changed || !res.Reloaded {
		t.Fatalf("model-map-only Reload = %+v", res)
	}
	if len(res.Stopped) != 1 || !res.Stopped[0].Edge || res.Stopped[0].Route != "gw" {
		t.Fatalf("model-map-only stopped = %+v, want only edge", res.Stopped)
	}
	if len(res.Started) != 1 || !res.Started[0].Edge ||
		!maps.Equal(res.Started[0].ModelMap, map[string]string{"claude-x": "target2"}) {
		t.Fatalf("model-map-only started = %+v, want only restarted edge", res.Started)
	}
	snap = reloader.Snapshot()
	if !maps.Equal(snap.ModelMaps["gw"], map[string]string{"claude-x": "target2"}) {
		t.Fatalf("snapshot model map after change = %v", snap.ModelMaps)
	}
	if _, still := snap.Running[folder]; !still {
		t.Fatal("model-map-only change restarted the folder host")
	}

	// Snapshots are deep copies: caller mutations cannot alter loaded state.
	snap.Tiers["gw"]["haiku"] = "mutated"
	snap.Running[folder].Args[0] = "mutated"
	snap.Hosts[0].Args[0] = "mutated"
	fresh := reloader.Snapshot()
	if fresh.Tiers["gw"]["haiku"] != "gw/haiku2" || fresh.Running[folder].Args[0] != "--flag" ||
		fresh.Hosts[0].Args[0] != "--flag" {
		t.Fatalf("snapshot mutation leaked: %+v", fresh)
	}
	if got := reloadHasLog(*logs, "cannot read the profile's tiers"); got != 0 {
		t.Fatalf("unexpected profile failure logs: %q", *logs)
	}
}

func TestReloadUnreadableConfigRetainsFoldersAndRetries(t *testing.T) {
	const doc = `{"type":"sub","tiers":{"haiku":"gw/haiku1"},"model_map":{"claude-x":"target1"}}`
	t.Run("invalid utf8 and same-mtime restore retries", func(t *testing.T) {
		reloader, stub, logs, configPath, stateRoot, root := newReloadFixture(t, doc)
		folderA := configDir(t, root, "A")
		folderB := configDir(t, root, "B")
		reloadWriteProfile(t, stateRoot, "gw", 10)
		reloadWriteConfig(t, configPath, "route=gw\n"+folderA+" -- one\n", 5)
		ctx := context.Background()
		if res := reloader.Reload(ctx); !res.Reloaded {
			t.Fatalf("initial Reload = %+v", res)
		}
		before := reloader.Snapshot()
		callsBefore := stub.calls

		// A changed config whose bytes are undecodable is a failed read, not
		// content: running folders and last-good maps stay, and the mtime is
		// not committed.
		if err := os.WriteFile(configPath, []byte("route=gw\n"+folderB+"\n\xff\xfe"), 0o600); err != nil {
			t.Fatal(err)
		}
		failedTime := reloadSetTime(t, configPath, 40)
		res := reloader.Reload(ctx)
		if !res.Changed || res.Reloaded || !res.ReadFailed {
			t.Fatalf("unreadable Reload = %+v, want changed read failure", res)
		}
		if len(res.Started) != 0 || len(res.Stopped) != 0 {
			t.Fatalf("unreadable reload touched hosts: %+v / %+v", res.Started, res.Stopped)
		}
		after := reloader.Snapshot()
		if !after.Loaded || after.Text != before.Text || !slices.Equal(after.Routes, before.Routes) ||
			!slices.Equal(after.Hosts[0].Args, before.Hosts[0].Args) {
			t.Fatalf("unreadable reload changed snapshot: before=%+v after=%+v", before, after)
		}
		if !maps.Equal(after.Tiers["gw"], before.Tiers["gw"]) ||
			!maps.Equal(after.ModelMaps["gw"], before.ModelMaps["gw"]) {
			t.Fatalf("unreadable reload lost maps: %v/%v -> %v/%v",
				before.Tiers, before.ModelMaps, after.Tiers, after.ModelMaps)
		}
		if got := reloadRunningKeys(after); !slices.Equal(got, []string{folderA, "edge:gw"}) {
			t.Fatalf("running hosts after failed read = %q", got)
		}
		if stub.calls != callsBefore {
			t.Fatalf("failed config read still read route tiers: calls %d -> %d", callsBefore, stub.calls)
		}
		if got := reloadHasLog(*logs, "config not read, keeping the loaded folders:"); got != 1 {
			t.Fatalf("failed read log count = %d, logs %q", got, *logs)
		}
		if reloader.DestructivePurgeAllowed() {
			t.Fatal("destructive purge allowed while config mtime is ahead of loaded snapshot")
		}

		// Unchanged bad bytes retry on the next tick (failure commits nothing).
		res = reloader.Reload(ctx)
		if !res.Changed || !res.ReadFailed || len(res.Stopped) != 0 || len(res.Started) != 0 {
			t.Fatalf("retry of unreadable config = %+v", res)
		}
		if got := reloadHasLog(*logs, "config not read, keeping the loaded folders:"); got != 2 {
			t.Fatalf("retry log count = %d", got)
		}

		// Restoring readable bytes does not move the mtime; the reload still
		// retries because the failed attempt never committed seen.
		reloadWriteConfig(t, configPath, "route=gw\n"+folderB+" -- two\n", 40)
		if mt, ok := MtimeOf(configPath); !ok || !mt.Equal(failedTime) {
			t.Fatalf("restored config mtime = %v %v, want %v", mt, ok, failedTime)
		}
		res = reloader.Reload(ctx)
		if !res.Changed || !res.Reloaded || res.ReadFailed {
			t.Fatalf("restored Reload = %+v", res)
		}
		if len(res.Stopped) != 1 || res.Stopped[0].Folder != folderA || res.Stopped[0].Edge {
			t.Fatalf("restored stopped = %+v, want folder A", res.Stopped)
		}
		if len(res.Started) != 1 || res.Started[0].Folder != folderB || res.Started[0].Edge ||
			!slices.Equal(res.Started[0].Args, []string{"two"}) {
			t.Fatalf("restored started = %+v, want folder B", res.Started)
		}
		restored := reloader.Snapshot()
		if restored.Text != "route=gw\n"+folderB+" -- two\n" ||
			!slices.Equal(reloadRunningKeys(restored), []string{folderB, "edge:gw"}) {
			t.Fatalf("restored snapshot = %+v", restored)
		}
		if !reloader.DestructivePurgeAllowed() {
			t.Fatal("destructive purge still refused after successful reload")
		}
	})

	t.Run("permission failure seam retains last good state", func(t *testing.T) {
		reloader, _, logs, configPath, stateRoot, root := newReloadFixture(t, doc)
		folder := configDir(t, root, "A")
		reloadWriteProfile(t, stateRoot, "gw", 10)
		reloadWriteConfig(t, configPath, "route=gw\n"+folder+"\n", 5)
		ctx := context.Background()
		if res := reloader.Reload(ctx); !res.Reloaded {
			t.Fatalf("initial Reload = %+v", res)
		}
		before := reloader.Snapshot()
		reloadWriteConfig(t, configPath, "route=gw\n"+folder+" -- changed\n", 50)
		reloader.Read = func(path string) ([]byte, error) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
		}
		res := reloader.Reload(ctx)
		if !res.Changed || res.Reloaded || !res.ReadFailed {
			t.Fatalf("permission failure Reload = %+v", res)
		}
		if got := reloader.Snapshot(); !maps.Equal(got.Tiers["gw"], before.Tiers["gw"]) ||
			!slices.Equal(got.Hosts[0].Args, before.Hosts[0].Args) ||
			!slices.Equal(reloadRunningKeys(got), []string{folder, "edge:gw"}) {
			t.Fatalf("permission failure changed state: %+v", got)
		}
		if reloader.DestructivePurgeAllowed() {
			t.Fatal("destructive purge allowed under failed permission read")
		}
		if reloadHasLog(*logs, "permission denied") == 0 {
			t.Fatalf("permission failure log missing: %q", *logs)
		}
		// Restoring readability at the same mtime retries and commits.
		reloader.Read = nil
		res = reloader.Reload(ctx)
		if !res.Reloaded || len(res.Stopped) != 1 || len(res.Started) != 1 ||
			!slices.Equal(res.Started[0].Args, []string{"changed"}) {
			t.Fatalf("permission-restored Reload = %+v", res)
		}
		if reloader.Snapshot().Text != "route=gw\n"+folder+" -- changed\n" {
			t.Fatalf("permission-restored snapshot text = %q", reloader.Snapshot().Text)
		}
	})

	t.Run("read config helper and missing config", func(t *testing.T) {
		reloader, _, _, configPath, stateRoot, root := newReloadFixture(t, doc)
		folder := configDir(t, root, "A")
		reloadWriteProfile(t, stateRoot, "gw", 10)
		reloadWriteConfig(t, configPath, "route=gw\n"+folder+"\n", 5)
		ctx := context.Background()
		if res := reloader.Reload(ctx); !res.Reloaded {
			t.Fatalf("initial Reload = %+v", res)
		}
		if text, ok := ReadConfig(configPath, nil); !ok || text != "route=gw\n"+folder+"\n" {
			t.Fatalf("ReadConfig = %q %v", text, ok)
		}
		badPath := filepath.Join(root, "bad-config")
		if err := os.WriteFile(badPath, []byte{0xff}, 0o600); err != nil {
			t.Fatal(err)
		}
		var readLogs []string
		if text, ok := ReadConfig(badPath, func(line string) { readLogs = append(readLogs, line) }); ok || text != "" ||
			len(readLogs) != 1 || !strings.Contains(readLogs[0], "config not read, keeping the loaded folders:") {
			t.Fatalf("ReadConfig(invalid utf8) = %q %v logs %q", text, ok, readLogs)
		}
		if err := os.Remove(configPath); err != nil {
			t.Fatal(err)
		}
		res := reloader.Reload(ctx)
		if !res.Changed || !res.Reloaded || res.ReadFailed ||
			len(res.Stopped) != 2 || res.Stopped[0].Edge || !res.Stopped[1].Edge {
			t.Fatalf("removed config Reload = %+v", res)
		}
		snap := reloader.Snapshot()
		if snap.Text != "" || len(snap.Hosts) != 0 || len(snap.Routes) != 0 || len(snap.Running) != 0 {
			t.Fatalf("removed config snapshot = %+v", snap)
		}
		if !reloader.DestructivePurgeAllowed() {
			t.Fatal("missing config should permit destructive pass")
		}
		// A missing config is the empty config and does not need a read.
		if res := reloader.Reload(ctx); !reloadIsZeroResult(res) {
			t.Fatalf("unchanged missing config Reload = %+v", res)
		}
	})
}

func TestReloadPermissionArgsAndEdgeNameOwnership(t *testing.T) {
	const doc = `{"type":"sub","tiers":{"haiku":"gw/haiku1"},"model_map":{"claude-x":"target1"}}`
	reloader, _, logs, configPath, stateRoot, root := newReloadFixture(t, doc)
	folder := configDir(t, root, "A")
	reloadWriteProfile(t, stateRoot, "gw", 10)
	reloadWriteProfile(t, stateRoot, "GW", 10)
	reloadWriteConfig(t, configPath, "route=gw\n"+folder+" -- one\n", 5)
	ctx := context.Background()
	if res := reloader.Reload(ctx); !res.Reloaded {
		t.Fatalf("initial Reload = %+v", res)
	}

	// Permission-only config change restarts the folder host, not the edge.
	reloadWriteConfig(t, configPath, "route=gw\npermission=auto\n"+folder+" -- one\n", 20)
	res := reloader.Reload(ctx)
	if len(res.Stopped) != 1 || res.Stopped[0].Edge || res.Stopped[0].Folder != folder {
		t.Fatalf("permission change stopped = %+v, want folder only", res.Stopped)
	}
	if len(res.Started) != 1 || res.Started[0].Edge || res.Started[0].Permission != "auto" {
		t.Fatalf("permission change started = %+v, want folder with auto", res.Started)
	}
	if reloader.Snapshot().Permission != "auto" {
		t.Fatalf("snapshot permission = %q", reloader.Snapshot().Permission)
	}

	// Invalid permission is ignored with a log line and falls back to no mode,
	// which restarts the folder carrying the previous mode.
	reloadWriteConfig(t, configPath, "route=gw\npermission=bogus\n"+folder+" -- one\n", 30)
	res = reloader.Reload(ctx)
	if len(res.Stopped) != 1 || len(res.Started) != 1 || res.Started[0].Permission != "" {
		t.Fatalf("invalid permission reload = %+v", res)
	}
	if got := reloadHasLog(*logs, "config: permission=bogus is not one of"); got != 1 {
		t.Fatalf("invalid permission log count = %d logs %q", got, *logs)
	}
	if reloader.Snapshot().Permission != "" {
		t.Fatalf("snapshot permission after invalid = %q", reloader.Snapshot().Permission)
	}

	// Args change restarts only the folder; inference is part of the snapshot
	// desired state.
	reloadWriteConfig(t, configPath, "route=gw\npermission=auto\ninference=gw-eu\n"+folder+" -- two\n", 40)
	res = reloader.Reload(ctx)
	if len(res.Stopped) != 1 || res.Stopped[0].Edge || len(res.Started) != 1 || res.Started[0].Edge {
		t.Fatalf("args change reload = %+v", res)
	}
	if !slices.Equal(res.Started[0].Args, []string{"two"}) || res.Started[0].Permission != "auto" {
		t.Fatalf("args change started folder = %+v", res.Started[0])
	}
	if reloader.Snapshot().Inference != "gw-eu" {
		t.Fatalf("snapshot inference = %q", reloader.Snapshot().Inference)
	}

	// A later route whose edge name folds onto a running edge (GW vs gw) is
	// refused: no edge starts and none of its folders are hosted.
	reloader2, _, logs2, configPath2, stateRoot2, root2 := newReloadFixture(t, doc)
	folderA := configDir(t, root2, "A")
	folderB := configDir(t, root2, "B")
	reloadWriteProfile(t, stateRoot2, "gw", 10)
	reloadWriteProfile(t, stateRoot2, "GW", 10)
	reloadWriteConfig(t, configPath2, folderA+" route=gw\n", 5)
	if res := reloader2.Reload(ctx); !res.Reloaded {
		t.Fatalf("ownership initial Reload = %+v", res)
	}
	reloadWriteConfig(t, configPath2, folderA+" route=gw\n"+folderB+" route=GW\n", 20)
	res = reloader2.Reload(ctx)
	if len(res.Started) != 0 || len(res.Stopped) != 0 {
		t.Fatalf("refused route started/stopped hosts: %+v / %+v", res.Started, res.Stopped)
	}
	snap := reloader2.Snapshot()
	if !slices.Equal(snap.RefusedRoutes, []string{"GW"}) || !slices.Equal(snap.HostedRoutes, []string{"gw"}) {
		t.Fatalf("ownership refused/hosted = %q / %q", snap.RefusedRoutes, snap.HostedRoutes)
	}
	if got := reloadRunningKeys(snap); !slices.Equal(got, []string{folderA, "edge:gw"}) {
		t.Fatalf("ownership running keys = %q", got)
	}
	if reloadHasLog(*logs2, "edge: GW refused, gw already owns the name gw (the same file on a case-insensitive volume); its folders are not hosted") != 1 ||
		reloadHasLog(*logs2, folderB+": not hosted, its route GW was refused") != 1 {
		t.Fatalf("ownership logs = %q", *logs2)
	}
}

func TestReloadFailedProfileReadKeepsLastGoodMapAndLogsOnce(t *testing.T) {
	const docV1 = `{"type":"sub","tiers":{"haiku":"gw/haiku1"},"model_map":{"claude-x":"target1"}}`
	reloader, stub, logs, configPath, stateRoot, root := newReloadFixture(t, docV1)
	folder := configDir(t, root, "A")
	profilePath := reloadWriteProfile(t, stateRoot, "gw", 10)
	reloadWriteConfig(t, configPath, "route=gw\n"+folder+"\n", 5)
	ctx := context.Background()
	if res := reloader.Reload(ctx); !res.Reloaded {
		t.Fatalf("initial Reload = %+v", res)
	}
	before := reloader.Snapshot()

	// A profile-only mtime change with the profile read failing keeps the last
	// good tier map and model map, restarts nothing, and logs once.
	stub.fail = true
	reloadSetTime(t, profilePath, 20)
	res := reloader.Reload(ctx)
	if !res.Changed || !res.Reloaded || res.ReadFailed {
		t.Fatalf("failed profile Reload = %+v", res)
	}
	if len(res.Started) != 0 || len(res.Stopped) != 0 {
		t.Fatalf("failed profile read restarted hosts: %+v / %+v", res.Started, res.Stopped)
	}
	snap := reloader.Snapshot()
	if !maps.Equal(snap.Tiers["gw"], before.Tiers["gw"]) ||
		!maps.Equal(snap.ModelMaps["gw"], before.ModelMaps["gw"]) {
		t.Fatalf("failed profile read lost maps: %v/%v -> %v/%v",
			before.Tiers, before.ModelMaps, snap.Tiers, snap.ModelMaps)
	}
	if got := reloadHasLog(*logs, "gw: cannot read the profile's tiers (ccmorph get gw --json); pinning the last read map and the tier. lines"); got != 1 {
		t.Fatalf("unread profile log count = %d logs %q", got, *logs)
	}

	// A second reload in the same unread episode still logs only once.
	reloadWriteConfig(t, configPath, "route=gw\n# comment\n"+folder+"\n", 30)
	if res := reloader.Reload(ctx); !res.Reloaded {
		t.Fatalf("same-episode Reload = %+v", res)
	}
	if got := reloadHasLog(*logs, "cannot read the profile's tiers"); got != 1 {
		t.Fatalf("same unread episode logged %d times: %q", got, *logs)
	}

	// Recovery updates the maps and restarts the hosts carrying them.
	stub.fail = false
	stub.doc = `{"type":"sub","tiers":{"haiku":"gw/haiku2"},"model_map":{"claude-x":"target2"}}`
	reloadSetTime(t, profilePath, 40)
	res = reloader.Reload(ctx)
	if len(res.Stopped) != 2 || len(res.Started) != 2 {
		t.Fatalf("profile recovery reload = %+v", res)
	}
	snap = reloader.Snapshot()
	if !maps.Equal(snap.Tiers["gw"], map[string]string{"haiku": "gw/haiku2"}) ||
		!maps.Equal(snap.ModelMaps["gw"], map[string]string{"claude-x": "target2"}) {
		t.Fatalf("recovered maps = %v / %v", snap.Tiers, snap.ModelMaps)
	}

	// A later failure is a new episode and logs once more.
	stub.fail = true
	reloadWriteConfig(t, configPath, "route=gw\n# second episode\n"+folder+"\n", 50)
	if res := reloader.Reload(ctx); !res.Reloaded {
		t.Fatalf("new-episode Reload = %+v", res)
	}
	if got := reloadHasLog(*logs, "cannot read the profile's tiers"); got != 2 {
		t.Fatalf("new unread episode log count = %d: %q", got, *logs)
	}
}
