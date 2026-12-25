package ctxwindow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/profile"
)

type env struct {
	root, state, a, b string
}

// setup mirrors tests/profile_context_store_test.py's setUp: two routed profiles
// in an isolated state dir.
func setup(t *testing.T) env {
	t.Helper()
	root := t.TempDir()
	e := env{root: root, state: filepath.Join(root, "state")}
	for _, k := range []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS", "MODEL_WINDOW_PROFILE_CONF", "MODEL_WINDOW_ENDPOINT_JSON", "CCMORPH_PROFILE_LOCK_HELD", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", root)
	t.Setenv("CCMORPH_STATE_DIR", e.state)
	if err := os.MkdirAll(e.state, 0o755); err != nil {
		t.Fatal(err)
	}
	e.a, e.b = filepath.Join(e.state, "a.conf"), filepath.Join(e.state, "b.conf")
	write(t, e.a, "# keep\ntype=apikey\nbase_url=https://a.invalid\napi_key=canary-a\n")
	if err := os.Chmod(e.a, 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, e.b, "type=apikey\nbase_url=https://b.invalid\napi_key=canary-b\n")
	ShareDir = func() string { return filepath.Join(root, "share") }
	t.Cleanup(func() { ShareDir = func() string { return filepath.Join(ExecDir(), "..", "share") } })
	return e
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func one(m string, v int64) map[string]int64 {
	o := map[string]int64{}
	o[m] = v
	return o
}

func save(profile string, values map[string]int64) bool {
	saved, err := SaveDiscovered(profile, values, ProfileIdentity(profile), true, nil, nil)
	if err != nil {
		panic(err)
	}
	return saved
}

func migrate() int {
	code, err := MigrateCtx(context.Background(), discard())
	if err != nil {
		panic(err)
	}
	return code
}

func recoverBackups() int {
	code, err := RecoverCacheBackups(discard())
	if err != nil {
		panic(err)
	}
	return code
}

func preview() string {
	p, err := MigrationPreview()
	if err != nil {
		panic(err)
	}
	return p
}

func windowsOf(profile string) map[string]int64 {
	w, err := ProfileWindows(profile)
	if err != nil {
		panic(err)
	}
	return w
}

func window(profile, model string) Record { return Resolve(profile, model) }

// Python: test_discovery_and_manual_values_share_conf_and_stay_profile_scoped.
func TestDiscoveryAndManualValuesShareConfAndStayProfileScoped(t *testing.T) {
	e := setup(t)
	if !save("a", one("m", 123000)) {
		t.Fatal("save failed")
	}
	if got := window("a", "m").Window; got != 123000 {
		t.Fatal(got)
	}
	if !window("b", "m").Unprobed {
		t.Fatal("b must not see a's window")
	}
	SetContext("a", "m", "654321")
	if got := window("a", "m").Window; got != 654321 {
		t.Fatal(got)
	}
	SetContext("a", "m", "auto")
	if got := window("a", "m").Window; got != 123000 {
		t.Fatal(got)
	}
	text := read(t, e.a)
	if !strings.Contains(text, "# keep\n") || !strings.Contains(text, "api_key=canary-a\n") {
		t.Fatal(text)
	}
	if fi, _ := os.Stat(e.a); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
	if _, err := os.Stat(filepath.Join(e.state, "model-registry")); err == nil {
		t.Fatal("a registry file appeared")
	}
}

// Python: test_unicode_line_separators_in_unrelated_values_are_preserved.
func TestUnicodeLineSeparatorsInUnrelatedValuesArePreserved(t *testing.T) {
	e := setup(t)
	write(t, e.a, "type=apikey\napi_key=before\u0085context_window.m=keep after\nenv.ANTHROPIC_AUTH_TOKEN=first\u0085second\n")
	_, fields, _ := ReadConf(e.a)
	if fields["api_key"] != "before\u0085context_window.m=keep after" || fields["env.ANTHROPIC_AUTH_TOKEN"] != "first\u0085second" {
		t.Fatal(fields)
	}
	SetContext("a", "m", "300000")
	save("a", one("other", 400000))
	_, after, _ := ReadConf(e.a)
	if after["api_key"] != "before\u0085context_window.m=keep after" || after["env.ANTHROPIC_AUTH_TOKEN"] != "first\u0085second" || after["context_window.m"] != "300000" {
		t.Fatal(after)
	}
}

// Python: test_route_change_invalidates_discovery_but_not_manual_pin.
func TestRouteChangeInvalidatesDiscoveryButNotManualPin(t *testing.T) {
	e := setup(t)
	save("a", one("m", 123000))
	SetContext("a", "manual", "300000")
	write(t, e.a, strings.ReplaceAll(read(t, e.a), "https://a.invalid", "https://other.invalid"))
	if !window("a", "m").Unprobed || window("a", "manual").Window != 300000 {
		t.Fatal("route change must drop discovery and keep the pin")
	}
}

// Python: test_deleted_recreated_renamed_or_edited_profile_rejects_stale_commit.
func TestDeletedRecreatedRenamedOrEditedProfileRejectsStaleCommit(t *testing.T) {
	for _, mutation := range []string{"delete", "recreate", "rename", "manual"} {
		t.Run(mutation, func(t *testing.T) {
			e := setup(t)
			write(t, e.a, "type=apikey\napi_key=canary\n")
			identity := ProfileIdentity("a")
			switch mutation {
			case "manual":
				SetContext("a", "m", "400000")
			case "rename":
				os.Rename(e.a, filepath.Join(e.state, "renamed.conf"))
			default:
				os.Remove(e.a)
				if mutation == "recreate" {
					write(t, e.a, "type=apikey\napi_key=canary\n")
				}
			}
			if ok, _ := SaveDiscovered("a", one("m", 900000), identity, true, nil, nil); ok {
				t.Fatal("stale commit accepted")
			}
			if b, err := os.ReadFile(e.a); err == nil && strings.Contains(string(b), "900000") {
				t.Fatal("stale value written")
			}
		})
	}
}

// Python: test_exact_manual_keys_preserve_credentials_and_neighbours.
func TestExactManualKeysPreserveCredentialsAndNeighbours(t *testing.T) {
	e := setup(t)
	write(t, e.a, "type=apikey\napi_key=context_window.a.b=keep\ncontext_window.axb=500000\n")
	SetContext("a", "a.b", "131072")
	if !strings.Contains(read(t, e.a), "api_key=context_window.a.b=keep") {
		t.Fatal(read(t, e.a))
	}
	if window("a", "axb").Window != 500000 || window("a", "a.b").Window != 131072 {
		t.Fatal("neighbour or value lost")
	}
	for _, c := range [][2]string{{"bad\nkey", "100000"}, {"a=b", "100000"}, {"m", "0"}, {"m", "-1"}} {
		if err := SetContext("a", c[0], c[1]); err == nil {
			t.Fatalf("%v: accepted", c)
		}
	}
}

func discard() *bytes.Buffer { return &bytes.Buffer{} }

// Python: test_migration_keeps_scoped_data_and_only_attributed_bare_data.
func TestMigrationKeepsScopedDataAndOnlyAttributedBareData(t *testing.T) {
	e := setup(t)
	legacy := filepath.Join(e.state, "model-registry")
	write(t, legacy, "a:scoped=300000\na:wild*=350000\nb:scoped=400000\nbare=500000\nunknown=600000\n")
	cache := filepath.Join(e.root, ".claude-profiles/a/cache/context-window")
	write(t, cache, "bare\t500000\nlocal:tag\t65536\n")
	SetContext("a", "scoped", "250000")
	if migrate() != 0 {
		t.Fatal("migrate failed")
	}
	for _, c := range []struct {
		profile, model string
		want           int64
	}{{"a", "scoped", 250000}, {"b", "scoped", 400000}, {"a", "wild-id", 350000}, {"a", "bare", 500000}, {"a", "local:tag", 65536}} {
		if got := window(c.profile, c.model).Window; got != c.want {
			t.Errorf("%s %s: %d, want %d", c.profile, c.model, got, c.want)
		}
	}
	if !window("b", "bare").Unprobed || !window("a", "unknown").Unprobed {
		t.Fatal("unattributed bare rows must not apply")
	}
	for _, gone := range []string{legacy, cache} {
		if _, err := os.Stat(gone); err == nil {
			t.Fatalf("%s should be archived", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(e.state, "model-registry.migrated")); err != nil {
		t.Fatal(err)
	}
	before := read(t, e.a)
	if migrate() != 0 || read(t, e.a) != before {
		t.Fatal("a second migration changed the conf")
	}
}

// Python: test_migration_preview_reports_counts_without_writing.
func TestMigrationPreviewReportsCountsWithoutWriting(t *testing.T) {
	e := setup(t)
	write(t, filepath.Join(e.state, "model-registry"), "a:m=321000\nunknown=500000\n")
	snapshot := func() string {
		var b strings.Builder
		entries, _ := os.ReadDir(e.state)
		for _, en := range entries {
			b.WriteString(en.Name() + "=" + read(t, filepath.Join(e.state, en.Name())) + "\n")
		}
		return b.String()
	}
	before := snapshot()
	preview := preview()
	if snapshot() != before {
		t.Fatal("preview wrote")
	}
	if !strings.Contains(preview, `"a":{"cached":0,"scoped":1}`) || !strings.Contains(preview, `"unattributed_entries":1`) || strings.Contains(preview, "canary") {
		t.Fatal(preview)
	}
}

// Python: test_concurrent_migrations_archive_once_and_preserve_values.
func TestConcurrentMigrationsArchiveOnceAndPreserveValues(t *testing.T) {
	e := setup(t)
	legacy := filepath.Join(e.state, "model-registry")
	write(t, legacy, "a:m=321000\n")
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = migrate()
		}()
	}
	wg.Wait()
	if codes[0] != 0 || codes[1] != 0 || window("a", "m").Window != 321000 {
		t.Fatal(codes)
	}
	if _, err := os.Stat(legacy + ".migrated"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy + ".migrated.1"); err == nil {
		t.Fatal("archived twice")
	}
}

// Python: test_symlink_cache_refuses_migration_without_archiving_registry.
func TestSymlinkCacheRefusesMigrationWithoutArchivingRegistry(t *testing.T) {
	e := setup(t)
	legacy := filepath.Join(e.state, "model-registry")
	write(t, legacy, "a:m=321000\n")
	cache := filepath.Join(e.root, ".claude-profiles/a/cache/context-window")
	os.MkdirAll(filepath.Dir(cache), 0o755)
	os.Symlink(e.b, cache)
	if _, err := MigrateCtx(context.Background(), discard()); err == nil {
		t.Fatal("symlinked cache migrated")
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatal("registry was archived")
	}
	if strings.Contains(read(t, e.a), "context_discovered") {
		t.Fatal("a value was applied")
	}
}

// Python: test_resolver_never_falls_back_to_legacy_registry_or_profile_cache.
func TestResolverNeverFallsBackToLegacyRegistryOrProfileCache(t *testing.T) {
	e := setup(t)
	write(t, filepath.Join(e.state, "model-registry"), "a:m=900000\nm=900000\n")
	if !window("a", "m").Unprobed {
		t.Fatal("legacy registry was read")
	}
}

// Python: test_migration_never_archives_cache_without_owning_profile.
func TestMigrationNeverArchivesCacheWithoutOwningProfile(t *testing.T) {
	e := setup(t)
	cache := filepath.Join(e.root, ".claude-profiles/unrelated/cache/context-window")
	write(t, cache, "m\t300000\n")
	migrate()
	if _, err := os.Stat(cache); err != nil {
		t.Fatal("cache without a profile was archived")
	}
}

// Python: test_explicit_recovery_imports_profile_backups_without_overwriting_current.
func TestExplicitRecoveryImportsProfileBackupsWithoutOverwritingCurrent(t *testing.T) {
	e := setup(t)
	cache := filepath.Join(e.root, ".claude-profiles/a/cache/context-window.migrated")
	write(t, cache, "m\t300000\nknown\t400000\n")
	save("a", one("known", 500000))
	recoverBackups()
	if window("a", "m").Window != 300000 || window("a", "known").Window != 500000 {
		t.Fatal("recovery overwrote or skipped")
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal("backup removed")
	}
}

// Python: test_cache_entry_rules_match_preview_migration_and_recovery.
func TestCacheEntryRulesMatchPreviewMigrationAndRecovery(t *testing.T) {
	e := setup(t)
	rows := "tag:variant[1m]\t300000\ntag:variant\t400000\nbad model\t100000\nzero\t0\nnegative\t-1\nextra\t200000\textra\nmissing-tab\n"
	write(t, filepath.Join(e.root, ".claude-profiles/a/cache/context-window"), rows)
	if !strings.Contains(preview(), `"a":{"cached":2,"scoped":0}`) {
		t.Fatal(preview())
	}
	migrate()
	migrated := windowsOf("a")
	if len(migrated) != 1 || migrated["tag:variant"] != 400000 {
		t.Fatal(migrated)
	}
	backup := filepath.Join(e.root, ".claude-profiles/b/cache/context-window.migrated")
	write(t, backup, rows)
	recoverBackups()
	got := windowsOf("b")
	if len(got) != 1 || got["tag:variant"] != 400000 || read(t, backup) != rows {
		t.Fatal(got)
	}
}

// Python: test_discovered_json_does_not_contain_credentials.
func TestDiscoveredJSONDoesNotContainCredentials(t *testing.T) {
	e := setup(t)
	save("a", one("m", 123000))
	if strings.Contains(read(t, e.a), "context_discovered") {
		t.Fatal("discovered windows written into the conf")
	}
	var doc obj
	if err := json.Unmarshal([]byte(read(t, DiscoveredPath(e.a))), &doc); err != nil {
		t.Fatal(err)
	}
	if got := jsonString(doc["models"]); got != `{"m":123000}` {
		t.Fatal(got)
	}
	if line := read(t, DiscoveredPath(e.a)); strings.Contains(line, "canary-a") || strings.Contains(line, "https://a.invalid") {
		t.Fatal("route leaked into the record")
	}
}

// Python: model_window_test.test_model_choice_does_not_change_the_route.
func TestModelChoiceDoesNotChangeTheRoute(t *testing.T) {
	base := map[string]string{"type": "apikey", "base_url": "https://gw.invalid", "api_key": "k"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	mapped := with(map[string]string{"env.ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5[1m]", "env.ANTHROPIC_SMALL_FAST_MODEL": "gpt-6-luna", "env.ANTHROPIC_MODEL": "x"})
	if RouteFingerprint(mapped) != RouteFingerprint(base) {
		t.Fatal("model choice changed the route")
	}
	if RouteFingerprint(with(map[string]string{"env.ANTHROPIC_CUSTOM_HEADERS": "x-route: eu"})) == RouteFingerprint(base) {
		t.Fatal("headers must change the route")
	}
}

// Python: model_window_test.test_every_shell_mapping_key_is_excluded_from_the_route.
func TestEveryMappingKeyIsExcludedFromTheRoute(t *testing.T) {
	n := 0
	for _, key := range profile.MappingEnv {
		if strings.HasPrefix(key, "ANTHROPIC_") {
			n++
			if !modelChoiceEnv.MatchString("env." + key) {
				t.Errorf("%s is not excluded from the route", key)
			}
		}
	}
	if n == 0 {
		t.Fatal("no keys found")
	}
}

// Python: model_window_test.test_real_id_and_exclusion_share_one_rule.
func TestRealIDAndExclusionShareOneRule(t *testing.T) {
	if RealID("claude-fable-5-dd-los-6-tpg") != "gpt-6-sol" || RealID("claude-opus-5") != "claude-opus-5" {
		t.Fatal("RealID")
	}
	fields := map[string]string{"excluded_models": "gpt-6-sol,claude-opus-5", "env.ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5[1m]"}
	if !IsExcluded(fields, "claude-fable-5-dd-los-6-tpg") || !IsExcluded(fields, "opus[1m]") || IsExcluded(fields, "gpt-6-luna") {
		t.Fatal("IsExcluded")
	}
}

// Python: model_window_test.ConfLayout.
func TestCanonicalConfGroupsKeysKeepsCommentsAndValues(t *testing.T) {
	messy := "context_discovered={}\n# why the shim flag\nenv.CCMORPH_RANDOM_DEVICE_ID=1\nmodel=m\napi_key=k\nmodel_defaults=1\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=o\ntype=apikey\ncontext_window.m=1000\neffort=high\n\nbase_url=https://g.invalid\n"
	tidy := CanonicalConf(messy)
	want := "type=apikey\nbase_url=https://g.invalid\napi_key=k\n\nmodel=m\neffort=high\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=o\n\n# why the shim flag\nenv.CCMORPH_RANDOM_DEVICE_ID=1\n\ncontext_window.m=1000\n\nmodel_defaults=1\ncontext_discovered={}\n"
	if tidy != want {
		t.Fatalf("got %q", tidy)
	}
	if CanonicalConf(tidy) != tidy {
		t.Fatal("not idempotent")
	}
}

// GH-862: model_source travels with the machine-written keys, right after
// model_defaults, with no blank line between them.
func TestCanonicalConfKeepsTheModelSourceWithTheMachineKeysIssue862(t *testing.T) {
	if got := CanonicalConf("model_source=claude-settings\nmodel=m\nmodel_defaults=1\n"); got != "model=m\n\nmodel_defaults=1\nmodel_source=claude-settings\n" {
		t.Fatalf("got %q", got)
	}
}

func TestARemovedRoleKeyIsNotLaidOutWithTheModelKeys(t *testing.T) {
	if got := CanonicalConf("model=m\nrole=r\neffort=high\n"); got != "model=m\neffort=high\n\nrole=r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestAContextWriteLandsTheFileInCanonicalLayout(t *testing.T) {
	e := setup(t)
	conf := filepath.Join(e.state, "p.conf")
	write(t, conf, "model=m\ntype=apikey\napi_key=k\n")
	if err := SetContext("p", "m", "5000"); err != nil {
		t.Fatalf("SetContext failed: %v", err)
	}
	if got := read(t, conf); got != "type=apikey\napi_key=k\n\nmodel=m\n\ncontext_window.m=5000\n" {
		t.Fatalf("got %q", got)
	}
}

// A caller resolving many models loads the conf, the endpoint env JSON and the
// catalogue once: after Preload, resolving further models answers from those
// inputs, not from files or the environment (#424).
func TestResolverInputsServeManyModelsAfterOneLoad(t *testing.T) {
	e := setup(t)
	write(t, e.a, "type=apikey\nbase_url=https://a.invalid\napi_key={{SECRET_mnvzztcsdqnk}}\n"+
		"context_window.pinned-model=123000\n")
	catalogue := filepath.Join(e.root, "share/model-catalogue.json")
	write(t, catalogue, `{"models":{"x/fam":{"family":"fam","limit":{"context":1000000}}}}`)
	t.Setenv("MODEL_WINDOW_ENDPOINT_JSON", `[{"id":"declared","context_length":321000}]`)

	in := LoadInputs(e.a)
	in.Preload()
	// Delete every file and change the env: a per-model read or parse would now
	// see nothing, so the answers below prove the inputs were hoisted.
	for _, path := range []string{e.a, catalogue} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MODEL_WINDOW_ENDPOINT_JSON", `[{"id":"declared","context_length":9}]`)
	for i := 0; i < 10; i++ {
		if got := in.Resolve("pinned-model"); got.Window != 123000 {
			t.Fatalf("conf pin lost on resolve %d: %+v", i, got)
		}
		if got := in.Resolve("declared"); got.Window != 321000 || got.Source != "endpoint" {
			t.Fatalf("endpoint window lost on resolve %d: %+v", i, got)
		}
		if got := in.Resolve("fam"); got.Window != 1000000 || got.Source != "catalogue-bundled" {
			t.Fatalf("catalogue window lost on resolve %d: %+v", i, got)
		}
	}
}

func TestCatalogueModelsMemoizesAcrossInputsAndInvalidatesOnChange(t *testing.T) {
	e := setup(t)
	catalogue := filepath.Join(e.root, "share/model-catalogue.json")
	write(t, catalogue, `{"models":{"x/fam":{"family":"fam","limit":{"context":1000000}}}}`)

	first := LoadInputs(e.a).catalogueModels()
	second := LoadInputs(e.a).catalogueModels()
	if first == nil || second == nil {
		t.Fatal("expected parsed catalogue models")
	}
	if got := LoadInputs(e.a).Resolve("fam"); got.Window != 1000000 || got.Source != "catalogue-bundled" {
		t.Fatalf("first resolve = %+v, want 1000000", got)
	}

	// Replace with different size/content via temp+rename (atomic update).
	tmp := catalogue + ".tmp"
	write(t, tmp, `{"models":{"x/fam":{"family":"fam","limit":{"context":2000000,"input":2000000}}}}`)
	if err := os.Rename(tmp, catalogue); err != nil {
		t.Fatal(err)
	}
	if got := LoadInputs(e.a).Resolve("fam"); got.Window != 2000000 || got.Source != "catalogue-bundled" {
		t.Fatalf("updated resolve = %+v, want 2000000", got)
	}

	if err := os.Remove(catalogue); err != nil {
		t.Fatal(err)
	}
	if got := LoadInputs(e.a).catalogueModels(); got != nil {
		t.Fatalf("removed catalogue must return nil, got %v", got)
	}
}

// GH-485: after Preload, Resolve parses neither the model map nor the discovered
// doc again: corrupting the caller's fields leaves every answer intact.
func TestResolverInputsParseTheMapAndDiscoveredDocOnceIssue485(t *testing.T) {
	e := setup(t)
	write(t, e.a, "type=apikey\nbase_url=https://a.invalid\napi_key={{SECRET_mnvzztcsdqnk}}\n"+
		"context_window.pinned-model=123000\nmodel_map={\"proxy-model\":\"real-model\"}\n")
	// A stored window for the mapped target, keyed to the conf's route.
	_, pre, _ := ReadConf(e.a)
	write(t, DiscoveredPath(e.a), `{"route":"`+RouteFingerprint(pre)+`","models":{"real-model":654000}}`+"\n")
	catalogue := filepath.Join(e.root, "share/model-catalogue.json")
	write(t, catalogue, `{"models":{"x/fam":{"family":"fam","limit":{"context":1000000}}}}`)
	t.Setenv("MODEL_WINDOW_ENDPOINT_JSON", `[{"id":"declared","context_length":321000}]`)

	_, fields, _ := ReadConf(e.a)
	in := NewInputs(fields)
	in.Preload()
	// Delete every file and change the env: a per-model read or parse would now
	// see nothing, so the answers below prove the inputs were hoisted. Corrupting
	// the caller's map covers the two parses that never touched a file.
	for _, path := range []string{e.a, DiscoveredPath(e.a), catalogue} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MODEL_WINDOW_ENDPOINT_JSON", `[{"id":"declared","context_length":9}]`)
	fields["model_map"] = "not json"
	fields["context_discovered"] = "not json"
	for i := 0; i < 10; i++ {
		if got := in.Resolve("pinned-model"); got.Window != 123000 {
			t.Fatalf("conf pin lost on resolve %d: %+v", i, got)
		}
		if got := in.Resolve("declared"); got.Window != 321000 || got.Source != "endpoint" {
			t.Fatalf("endpoint window lost on resolve %d: %+v", i, got)
		}
		if got := in.Resolve("fam"); got.Window != 1000000 || got.Source != "catalogue-bundled" {
			t.Fatalf("catalogue window lost on resolve %d: %+v", i, got)
		}
		if got := in.Resolve("proxy-model"); got.Window != 654000 || got.Source != "conf-discovered" || got.SendID != "proxy-model" {
			t.Fatalf("mapped discovered window lost on resolve %d: %+v", i, got)
		}
	}
}

// GH-561: the discovered values and sources tables are built once per Inputs:
// after a Resolve, replacing the cached doc's models and sources changes no
// later answer — a picker walk over N models does one build of each table.
func TestResolverInputsBuildTheDiscoveredTablesOnceIssue561(t *testing.T) {
	e := setup(t)
	write(t, e.a, "type=apikey\nbase_url=https://a.invalid\napi_key={{SECRET_mnvzztcsdqnk}}\n"+
		"model_map={\"proxy-model\":\"real-model\"}\n")
	// A stored window for the mapped target with its provenance, keyed to the
	// conf's route.
	_, pre, _ := ReadConf(e.a)
	write(t, DiscoveredPath(e.a), `{"route":"`+RouteFingerprint(pre)+
		`","models":{"real-model":654000},"sources":{"real-model":{"source":"catalogue"}}}`+"\n")

	_, fields, _ := ReadConf(e.a)
	in := NewInputs(fields)
	in.Preload()
	if got := in.Resolve("proxy-model"); got.Window != 654000 || got.Source != "conf-discovered-catalogue" || got.SendID != "proxy-model" {
		t.Fatalf("first resolve: %+v", got)
	}
	// Corrupt the cached doc after the first Resolve: a table rebuilt now would
	// hold only other-model and no provenance, so the answers below prove both
	// tables were built once and kept.
	doc := in.discoveredDoc()
	doc["models"] = obj{"other-model": json.Number("111000")}
	delete(doc, "sources")
	for i := 0; i < 3; i++ {
		if got := in.Resolve("proxy-model"); got.Window != 654000 || got.Source != "conf-discovered-catalogue" || got.SendID != "proxy-model" {
			t.Fatalf("resolve %d lost the built tables: %+v", i, got)
		}
	}
}

func TestGlobMatchesStarAndQuestionMark(t *testing.T) {
	for _, c := range []struct {
		name, pat string
		want      bool
	}{{"glm-5.2", "glm-*", true}, {"glm", "glm-*", false}, {"q1", "q?", true}, {"a[1m]", "a[1m]", true}, {"org/glm-5", "*glm-?", true}} {
		if got := glob(c.name, c.pat); got != c.want {
			t.Errorf("glob(%q,%q)=%v", c.name, c.pat, got)
		}
	}
}

func TestBundledCatalogueSizesAnUnknownRoutedModelByFamily(t *testing.T) {
	e := setup(t)
	write(t, filepath.Join(e.root, "share/model-catalogue.json"),
		`{"models":{"x/fam-1":{"family":"fam","limit":{"context":300000}},"y/fam-2":{"family":"fam","limit":{"context":300000,"input":250000}}}}`)
	_ = e
	// Two family members with different values are ambiguous; equal values resolve.
	if got := Resolve("a", "fam"); !got.Unprobed {
		t.Fatalf("ambiguous family resolved: %+v", got)
	}
	write(t, filepath.Join(e.root, "share/model-catalogue.json"),
		`{"models":{"x/fam-1":{"family":"fam","limit":{"context":300000}},"y/fam-2":{"family":"fam","limit":{"context":300000}}}}`)
	if got := Resolve("a", "fam"); got.Window != 300000 || got.Source != "catalogue-bundled" {
		t.Fatalf("got %+v", got)
	}
}

// The --context setter's answers through WindowMain, the surface `ccmorph
// context` runs: errors carry the ccmorph prefix, a k/m suffix is stored as the
// digits it means, an out-of-range limit gets one sentence saying what new
// sessions do with it, and a model the endpoint has not shown still saves. The
// warning that names an unlisted model is the cli's to say now, from the
// listing `ccmorph models` reads (#370) — the helper's discovered table cannot
// answer it — so a save here is silent (tests/ccmorph_test.zsh,
// test_context_save_warns_only_for_models_the_listing_leaves_out_issue_370).
func TestContextSetAnswersPrefixSuffixesRangeAndUnknownModels(t *testing.T) {
	e := setup(t)
	save("a", one("known.model", 200000))
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := WindowMain(append([]string{"--context"}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, out, errs := run("a", "m", "12x"); code != 1 || !strings.HasPrefix(errs, "ccmorph: ") || !strings.Contains(errs, "100k") {
		t.Fatalf("refusal: code=%d out=%q errs=%q", code, out, errs)
	}
	for _, v := range [][2]string{{"100k", "100000"}, {"1m", "1000000"}} {
		code, out, errs := run("a", "known.model", v[0])
		want, _ := strconv.ParseInt(v[1], 10, 64)
		if code != 0 || !strings.Contains(out, "set to "+v[1]+" tokens") || window("a", "known.model").Window != want {
			t.Fatalf("%s: code=%d out=%q value=%d", v[0], code, out, window("a", "known.model").Window)
		}
		if errs != "" {
			t.Fatalf("%s: in-range save spoke: %q", v[0], errs)
		}
	}
	code, out, errs := run("a", "known.model", "64000")
	if code != 0 || !strings.Contains(out, "set to 64000 tokens") || window("a", "known.model").Window != 64000 {
		t.Fatalf("out-of-range: code=%d out=%q value=%d", code, out, window("a", "known.model").Window)
	}
	if errs != "Limit saved. New sessions use it: the model's auto-compact window is sized from it, clamped into the 100,000–1,000,000 tokens Claude Code supports, and the session's context cap is the route's largest window, this limit included — set a value in that range, or auto, for a limit that is applied without clamping.\n" {
		t.Fatalf("range sentence: %q", errs)
	}
	if code, _, errs = run("a", "known.model", "auto"); code != 0 || errs != "" {
		t.Fatalf("auto: code=%d errs=%q", code, errs)
	}
	code, _, errs = run("a", "nosuch-model", "100k")
	if code != 0 || window("a", "nosuch-model").Window != 100000 || errs != "" {
		t.Fatalf("unknown model save: code=%d errs=%q", code, errs)
	}
	// Saving again is the same save: the pin already there is not evidence of
	// anything, and the helper has nothing to say about it either way.
	code, _, errs = run("a", "nosuch-model", "100000")
	if code != 0 || window("a", "nosuch-model").Window != 100000 || errs != "" {
		t.Fatalf("second save of an unlisted model: code=%d errs=%q", code, errs)
	}
	write(t, e.b, "type=provider\nprovider=codex\n")
	code, _, errs = run("b", "nosuch-model", "100k")
	if code != 0 || window("b", "nosuch-model").Window != 100000 || errs != "" {
		t.Fatalf("provider save: code=%d errs=%q", code, errs)
	}
}

// The --context read form answers the resolver's record — the window the
// session will use, with where it came from — not the pin alone (#372): a
// discovered or catalogue-estimated model answers its window, a model nothing
// sized answers the default, and an invalid id keeps its refusal.
func TestContextReadAnswersTheWindowTheSessionWillUseIssue372(t *testing.T) {
	e := setup(t)
	write(t, filepath.Join(e.root, "share/model-catalogue.json"),
		`{"models":{"anthropic/claude-opus-5":{"limit":{"context":1000000}}}}`)
	save("a", one("known.model", 200000))
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := WindowMain(append([]string{"--context"}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	for _, model := range []string{"known.model", "claude-opus-5", "brand-new"} {
		code, out, errs := run("a", model)
		if code != 0 || errs != "" {
			t.Fatalf("%s: code=%d errs=%q", model, code, errs)
		}
		if want := window("a", model).JSON() + "\n"; out != want {
			t.Fatalf("%s: read %q want %q", model, out, want)
		}
	}
	if code, _, errs := run("a", "bad\nkey"); code != 1 || !strings.HasPrefix(errs, "ccmorph: context model id is invalid") {
		t.Fatalf("invalid id: code=%d errs=%q", code, errs)
	}
}

// An inline context_discovered line from before models.json moves out on
// migration, keeps its windows, and the conf loses the line.
func TestMigrationMovesInlineDiscoveredToModelsJSON(t *testing.T) {
	e := setup(t)
	_, fields, _ := ReadConf(e.a)
	inline := `context_discovered={"route":"` + RouteFingerprint(fields) + `","models":{"m":321000}}`
	write(t, e.a, read(t, e.a)+inline+"\n")
	write(t, e.a+".lock", "")
	migrate()
	if strings.Contains(read(t, e.a), "context_discovered") || !strings.Contains(read(t, e.a), "# keep") {
		t.Fatal(read(t, e.a))
	}
	if windowsOf("a")["m"] != 321000 {
		t.Fatal(read(t, DiscoveredPath(e.a)))
	}
	if _, err := os.Stat(e.a + ".lock"); err == nil {
		t.Fatal("retired lock file left in the state root")
	}
}

// GH-485: migration rewrote with the conf text it read before taking the
// profile lock. A writer that held the lock and added a manual context pin
// while migration waited was erased: the identity check read the edited file,
// so it passed, and the rewrite wrote the older text. The text, the fields and
// the identity now come from one read inside the lock. The conf is a FIFO whose
// writer serves the old text and then holds it open, so migration's read parks
// with the old text consumed; the pin lands while it is parked, and only a read
// inside the lock can carry it into the rewrite.
func TestMigrationKeepsAPinAddedAfterItsReadIssue485(t *testing.T) {
	e := setup(t)
	base := read(t, e.a)
	record := `context_discovered={"route":"` + RouteFingerprint(mustParseConf(t, base)) + `","models":{"m":321000}}`
	v1 := base + record + "\n"
	if err := os.Remove(e.a); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(e.a, 0o600); err != nil {
		t.Fatal(err)
	}
	written := make(chan struct{})
	release := make(chan struct{})
	go func() { // the conf's writer: serves the old text, then holds it open
		f, err := os.OpenFile(e.a, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		if _, err := f.WriteString(v1); err != nil {
			f.Close()
			return
		}
		close(written)
		<-release
		f.Close()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := MigrateCtx(context.Background(), discard())
		done <- err
	}()
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("migration never read the conf")
	}
	// The lock-holding writer's edit, landed while migration is between its
	// read and its write.
	pin := base + "context_window.manual=456000\n" + record + "\n"
	if err := os.WriteFile(e.a+".new", []byte(pin), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.a+".new", e.a); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("migrate: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("migration never finished")
	}
	if got := read(t, e.a); !strings.Contains(got, "context_window.manual=456000") {
		t.Fatalf("migration erased a manual pin added while it ran:\n%s", got)
	}
}

// oneLockFile makes .locks/<a>.lock and .locks/<b>.lock one file on disk: a
// hard link where the volume tells the names apart, the same name where it
// does not (macOS ignores letter case).
func oneLockFile(t *testing.T, state, a, b string) {
	t.Helper()
	dir := filepath.Join(state, ".locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(dir, a+".lock"), filepath.Join(dir, b+".lock")
	if err := os.WriteFile(first, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, second); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
}

// lockChild is a command the lock tests run under --locked, named by its own
// absolute path. A host carrying another `true` (one that exits 7) must not
// answer for the test: the lock only needs a child that exits, so the test
// writes that child itself instead of resolving one on PATH (#414).
func lockChild(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "lock-child")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return exe
}

// GH-259: mv tok Tok named both profiles, and on a volume that ignores letter
// case both names reached one lock file. --locked flocked it twice and waited
// on itself forever.
func TestLockedNamesSharingOneLockFileTakeItOnce(t *testing.T) {
	e := setup(t)
	oneLockFile(t, e.state, "work2", "Work2")
	child := lockChild(t)
	done := make(chan int, 1)
	go func() {
		code, err := windowRun([]string{"--locked", "work2,Work2", child}, io.Discard, io.Discard)
		if err != nil {
			t.Error(err)
		}
		done <- code
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("locked exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("locked deadlocked on its own lock")
	}
}

// GH-259: a profile's writer passed through only when CCMORPH_PROFILE_LOCK_HELD
// spelled the conf path the same way; a held lock reached under another
// spelling blocked it.
func TestProfileLockPassesThroughALockHeldUnderAnotherSpelling(t *testing.T) {
	e := setup(t)
	oneLockFile(t, e.state, "a", "A")
	held, err := os.OpenFile(filepath.Join(e.state, ".locks", "A.lock"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_PROFILE_LOCK_HELD", filepath.Join(e.state, "A.conf"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ran := false
	ok, err := ProfileLockCtx(ctx, "a", func() error { ran = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !ran {
		t.Fatalf("writer did not pass through a lock held under another spelling (ran=%v ok=%v)", ran, ok)
	}
}

// GH-551: rm is the one verb that takes the pre-#373 range (#449), and its flow
// re-execs under `model-window --locked <name>`. That key was validated at
// ValidName, so the normal command refused a legacy name before removal could
// run and every test that set CCMORPH_CONTEXT_LOCKED missed it. The lock takes
// every name removal can address, and still refuses one past the storable bound.
func TestLockedTakesTheLegacyNamesRemovalAddresses(t *testing.T) {
	e := setup(t)
	child := lockChild(t)
	for _, length := range []int{profile.MaxNameLen + 1, 240, 241, 245, profile.LegacyMaxNameLen} {
		name := strings.Repeat("n", length)
		code, err := windowRun([]string{"--locked", name, child}, io.Discard, io.Discard)
		if err != nil || code != 0 {
			t.Fatalf("locked %d-byte name: exit %d, err %v", length, code, err)
		}
		if _, err := os.Stat(filepath.Join(e.state, ".locks", name+".lock")); err != nil {
			t.Fatalf("the %d-byte name's lock was not taken: %v", length, err)
		}
	}
	name := strings.Repeat("n", profile.LegacyMaxNameLen+1)
	if code, err := windowRun([]string{"--locked", name, child}, io.Discard, io.Discard); err == nil || code != 0 {
		t.Fatalf("a name past the storable bound must still be refused (exit %d, err %v)", code, err)
	}
}

// GH-915: a conf the validator rejects on its name alone — `my[proj].conf`,
// the shipped template copied under a name a person typed — is removable now,
// and rm re-execs under this lock. The lock takes that exact on-disk name; a
// word that is no conf on disk, and a separator that could leave the state
// directory, are still refused.
func TestLockedTakesASkippedConfsExactNameOnly(t *testing.T) {
	e := setup(t)
	child := lockChild(t)
	write(t, filepath.Join(e.state, "my[proj].conf"), "type=apikey\napi_key=k\n")
	code, err := windowRun([]string{"--locked", "my[proj]", child}, io.Discard, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("a skipped conf's exact name must lock: exit %d, err %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(e.state, ".locks", "my[proj].lock")); err != nil {
		t.Fatalf("the skipped conf's lock was not taken: %v", err)
	}
	// GH-915: a skipped stem may hold the separator itself. The key escapes a
	// name's own comma, so the lock takes that conf whole instead of locking
	// the fragments of a name nobody asked for.
	write(t, filepath.Join(e.state, "team,west[.conf"), "type=apikey\napi_key=k\n")
	code, err = windowRun([]string{"--locked", `team\,west[`, child}, io.Discard, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("a skipped comma name must lock as one name: exit %d, err %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(e.state, ".locks", "team,west[.lock")); err != nil {
		t.Fatalf("the comma name's lock was not taken: %v", err)
	}
	// Unescaped, the comma separates names, and neither fragment names a conf.
	if code, err := windowRun([]string{"--locked", "team,west[", child}, io.Discard, io.Discard); err == nil || code != 0 {
		t.Fatalf("an unescaped comma must still split (exit %d, err %v)", code, err)
	}
	// A dot stem names shared state (profiles/.rc-bridge is Remote Control's),
	// never a profile's own: refused even with its conf on disk (GH-915). Nor
	// is any other stem without private state of its own a lock key.
	write(t, filepath.Join(e.state, ".rc-bridge.conf"), "type=apikey\napi_key=k\n")
	for _, word := range []string{"nothere[", "my[proj]x", "../escape", "a/b", "", ".", "..", ".rc-bridge"} {
		if code, err := windowRun([]string{"--locked", word, child}, io.Discard, io.Discard); err == nil || code != 0 {
			t.Fatalf("--locked %q must still be refused (exit %d, err %v)", word, code, err)
		}
	}
}

// #544: an uppercase-marked id is sized by its bare id's pin and sent with one
// marker, never two; a pin saved under the marked spelling is still found.
func TestResolveStripsEitherMarkerCaseOnceIssue544(t *testing.T) {
	t.Setenv("MODEL_WINDOW_ENDPOINT_JSON", "")
	in := NewInputs(map[string]string{
		"context_window.claude-x-1": "1000000",
		"context_window.glm[1M]":    "300000",
	})
	if got := in.Resolve("claude-x-1[1M]"); got.Window != 1000000 || got.SendID != "claude-x-1[1m]" {
		t.Fatalf("claude-x-1[1M]: %+v", got)
	}
	if got := in.Resolve("glm[1M]"); got.Window != 300000 || got.SendID != "glm" {
		t.Fatalf("glm[1M]: %+v", got)
	}
	if got := in.Resolve("vendor[beta]"); got.SendID != "vendor[beta]" {
		t.Fatalf("vendor[beta] cut: %+v", got)
	}
}

func mustParseConf(t *testing.T, text string) map[string]string {
	t.Helper()
	f, err := parseConf("test.conf", text)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
