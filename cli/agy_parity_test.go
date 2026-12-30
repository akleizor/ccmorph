package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/bridge"
)

func writeFakeBin(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAgyModelKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles")}

	// Probed agy profile: accepts served Claude-family model, rejects absent ones.
	route := ctxwindow.RouteFingerprint(map[string]string{"type": "provider", "provider": "agy"})
	disc, _ := json.Marshal(map[string]any{
		"route":  route,
		"models": map[string]int64{"claude-alpha-high": 1000000},
		"misses": map[string]string{"claude-unsizeable": "2026-12-10"},
	})
	conf := filepath.Join(dir, "agy.conf")
	if err := os.WriteFile(conf, []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := ctxwindow.DiscoveredPath(conf)
	if err := os.MkdirAll(filepath.Dir(sidecar), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, disc, 0o600); err != nil {
		t.Fatal(err)
	}
	ri := routeInspector{env: l.runtimeEnv()}
	if got := ri.modelKnown("agy", "claude-alpha-high"); got != 0 {
		t.Fatalf("modelKnown(probed claude-alpha-high) = %d, want 0", got)
	}
	if got := ri.modelKnown("agy", "claude-unsizeable"); got != 0 {
		t.Fatalf("modelKnown(probed miss claude-unsizeable) = %d, want 0", got)
	}
	if got := ri.modelKnown("agy", "claude-alpha"); got != 0 {
		t.Fatalf("modelKnown(bare claude-alpha of claude-alpha-high) = %d, want 0", got)
	}
	if got := ri.modelKnown("agy", "claude-absent"); got != 1 {
		t.Fatalf("modelKnown(absent claude-absent) = %d, want 1", got)
	}

	// Unprobed agy profile: must not falsely refuse Claude-family IDs before probe.
	if err := os.WriteFile(filepath.Join(dir, "agy-fresh.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ri.modelKnown("agy-fresh", "claude-alpha-high"); got != 2 {
		t.Fatalf("modelKnown(unprobed agy) = %d, want 2 (unknown)", got)
	}
}

func TestAgyDoctorReportsAgyBridge(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	writeFakeBin(t, binDir, "agy", "exit 0")
	writeFakeBin(t, binDir, "ccmorph-driver-agy", "exit 1")
	writeFakeBin(t, binDir, "claude", "exit 0")
	t.Setenv("PATH", binDir)
	if err := os.WriteFile(filepath.Join(dir, "agy.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles"), version: "test"}
	out, rc := doctorOutput(t, l, "agy")
	if rc != 0 {
		t.Fatalf("doctor agy rc=%d:\n%s", rc, out)
	}
	if !strings.Contains(out, "OK provider bridge: agy installed") {
		t.Fatalf("expected agy bridge OK row, got:\n%s", out)
	}
	if strings.Contains(out, "cliproxyapi") {
		t.Fatalf("doctor agy must not mention cliproxyapi:\n%s", out)
	}
}

func TestAgyAddProvidersAndLogin(t *testing.T) {
	binDir := t.TempDir()
	// Go-only CI runs from a source checkout without make build.
	if _, err := os.Stat("../libexec/ccmorph-driver-agy"); os.IsNotExist(err) {
		cmd := exec.Command("go", "build", "-o", filepath.Join(binDir, "ccmorph-driver-agy"), "../cmd/ccmorph-driver-agy")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build driver: %v %s", err, out)
		}
	}
	writeFakeBin(t, binDir, "agy", "printf 'claude-alpha-high\\tAlpha High\\n'")
	t.Setenv("PATH", binDir)

	providers, haveBridge := addProvidersIn("")
	if haveBridge {
		t.Fatal("haveBridge should be false without cliproxyapi")
	}
	if !slices.Equal(providers, []string{"agy"}) {
		t.Fatalf("addProviders() = %v, want [agy]", providers)
	}
	kind, prov, ok := methodAction("4", providers, haveBridge)
	if !ok || kind != "provider" || prov != "agy" {
		t.Fatalf("choice 4 = (%q, %q, %v), want (provider, agy, true)", kind, prov, ok)
	}
	kind, _, ok = methodAction("5", providers, haveBridge)
	if !ok || kind != "more" {
		t.Fatalf("choice 5 = (%q, %v), want (more, true)", kind, ok)
	}

	dir := t.TempDir()
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles")}
	if !l.adder().providerLogin("myagy", "agy") {
		t.Fatal("providerLogin(agy) failed when agy models succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "auth", "myagy")); err == nil {
		t.Fatal("providerLogin(agy) must not create cliproxyapi auth directory")
	}

	// Signed-out agy must fail cleanly.
	writeFakeBin(t, binDir, "agy", "exit 1")
	if l.adder().providerLogin("myagy", "agy") {
		t.Fatal("providerLogin(agy) succeeded when agy models failed")
	}
}

func TestAgyGetJSONEmitsTiersRouteWithoutSettingsFallback(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Put a settings.json fallback for haiku that is NOT declared in agy.conf.
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"),
		[]byte(`{"env":{"ANTHROPIC_DEFAULT_HAIKU_MODEL":"settings-haiku-fallback"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := "type=provider\nprovider=agy\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-alpha-high\n"
	if err := os.WriteFile(filepath.Join(dir, "agy.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles")}
	out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{"agy", "--json"}) })
	if rc != 0 {
		t.Fatalf("get agy --json rc=%d out=%q", rc, out)
	}
	var doc struct {
		Type       string            `json:"type"`
		Provider   string            `json:"provider"`
		Bridge     string            `json:"bridge"`
		Tiers      map[string]string `json:"tiers"`
		TiersRoute map[string]string `json:"tiers_route"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal get --json: %v\n%s", err, out)
	}
	if doc.Type != "provider" || doc.Provider != "agy" || doc.Bridge != "agy" {
		t.Fatalf("got type=%q provider=%q bridge=%q, want provider/agy/agy", doc.Type, doc.Provider, doc.Bridge)
	}
	if doc.TiersRoute["opus"] != "claude-alpha-high" {
		t.Fatalf("tiers_route.opus = %q, want claude-alpha-high", doc.TiersRoute["opus"])
	}
	if _, leaked := doc.TiersRoute["haiku"]; leaked {
		t.Fatalf("tiers_route must not include settings.json fallback, got %v", doc.TiersRoute)
	}

	// Verify inspect and get --json report the bridge generically for cliproxyapi too.
	if err := os.WriteFile(filepath.Join(dir, "antig.conf"), []byte("type=provider\nprovider=antigravity\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out2, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{"antig", "--json"}) })
	if rc != 0 || !strings.Contains(out2, `"provider":"antigravity"`) || !strings.Contains(out2, `"bridge":"cliproxyapi"`) {
		t.Fatalf("get antig --json rc=%d out=%q", rc, out2)
	}
	inspAgy, rc := captureStdout(t, func() int { return l.verbs().inspect([]string{"agy"}) })
	if rc != 0 || !strings.Contains(inspAgy, "bridge     agy") {
		t.Fatalf("inspect agy rc=%d out=%q", rc, inspAgy)
	}
	inspAntig, rc := captureStdout(t, func() int { return l.verbs().inspect([]string{"antig"}) })
	if rc != 0 || !strings.Contains(inspAntig, "bridge     cliproxyapi") {
		t.Fatalf("inspect antig rc=%d out=%q", rc, inspAntig)
	}
}

func TestCarrySessionSanitizesForeignThinkingOnAnthropicSwitch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := t.TempDir()

	srcDir := filepath.Join(profiles, "src", "projects", "proj-1")
	dstProjects := filepath.Join(profiles, "dst", "projects")
	dstDir := filepath.Join(dstProjects, "proj-1")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}

	l := &launcher{profileDirs: profiles}

	// 1. Transcript containing synthetic agy-thought block -> copied & sanitized when sanitizeForeignThinking=true.
	dirtyID := "sess-dirty"
	dirtyLines := strings.Join([]string{
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"internal","signature":"agy-thought"},{"type":"text","text":"kept answer"}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"real","signature":"real-sig"},{"type":"text","text":"second"}]}}`,
		`{"type":"user","message":{"role":"user","content":"follow up"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(srcDir, dirtyID+".jsonl"), []byte(dirtyLines), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := l.runtimeEnv().history().carrySessionFor(dirtyID, dstProjects, true); err != nil {
		t.Fatal("dirty transcript was not carried", err)
	}

	dstFile := filepath.Join(dstDir, dirtyID+".jsonl")
	fi, err := os.Lstat(dstFile)
	if err != nil {
		t.Fatalf("carried dirty transcript missing: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("sanitized transcript should be a regular file copy, not a symlink")
	}
	got, err := os.ReadFile(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "agy-thought") {
		t.Fatalf("agy-thought leaked into carried transcript:\n%s", got)
	}
	for _, want := range []string{"kept answer", "real-sig", "follow up"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("carried transcript missing %q:\n%s", want, got)
		}
	}

	// 2. Clean transcript without agy-thought stays a lightweight symlink.
	cleanID := "sess-clean"
	cleanLine := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"plain"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(srcDir, cleanID+".jsonl"), []byte(cleanLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.runtimeEnv().history().carrySessionFor(cleanID, dstProjects, true); err != nil {
		t.Fatal("clean transcript was not carried", err)
	}
	fiClean, err := os.Lstat(filepath.Join(dstDir, cleanID+".jsonl"))
	if err != nil {
		t.Fatalf("carried clean transcript missing: %v", err)
	}
	if fiClean.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("clean transcript should remain a symlink, got mode %v", fiClean.Mode())
	}
}

func TestSanitizeForeignThinkingForProfileTargets(t *testing.T) {
	dir := t.TempDir()
	writeConf := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConf("agy-prof", "type=provider\nprovider=agy\n")
	writeConf("other-prov", "type=provider\nprovider=codex\n")
	writeConf("gw-prof", "type=api\n")

	l := &launcher{dir: dir}
	if sanitizeForeignThinkingFor(l.conf("agy-prof"), true) {
		t.Fatal("resuming onto provider=agy must not sanitize agy-thought")
	}
	if !sanitizeForeignThinkingFor(l.conf("other-prov"), true) {
		t.Fatal("resuming onto a non-agy provider profile must sanitize agy-thought")
	}
	if !sanitizeForeignThinkingFor(l.conf("gw-prof"), false) {
		t.Fatal("resuming onto a non-provider profile must sanitize agy-thought")
	}
}

func TestBridgeGoneDetectsDeadSharedBridgePID(t *testing.T) {
	if gatewayd.BridgeGone(nil) {
		t.Fatal("nil bridge must not report gone")
	}
	if gatewayd.BridgeGone(&bridge.SharedBridge{PID: ""}) {
		t.Fatal("empty PID bridge must not report gone")
	}
	if !gatewayd.BridgeGone(&bridge.SharedBridge{PID: "9999999"}) {
		t.Fatal("dead PID must report gatewayd.BridgeGone == true")
	}
}
