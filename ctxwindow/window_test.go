package ctxwindow

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

type env struct {
	root, state, a, b string
}

// setup creates two routed profiles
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
	shareDir = func() string { return filepath.Join(root, "share") }
	t.Cleanup(func() { shareDir = func() string { return filepath.Join(ExecDir(), "..", "share") } })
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

// profileIdentityForTest pins the profile's conf and models.json, as a writer
// sees them. It is nil for a symlink or an unreadable conf.
func profileIdentityForTest(profile string) *Identity {
	snap, _ := profileSnapshot(profile)
	if snap == nil {
		return nil
	}
	return snap.ID
}

func save(profile string, values map[string]int64) bool {
	saved, err := SaveDiscoveredCtx(context.Background(), profile, values, profileIdentityForTest(profile), true, nil, nil)
	if err != nil {
		panic(err)
	}
	return saved
}

func windowsOf(profile string) map[string]int64 {
	path, err := ProfilePath(profile)
	if err != nil {
		panic(err)
	}
	return LoadInputs(path).Windows()
}

func window(profile, model string) Record {
	path, err := ProfilePath(profile)
	if err != nil {
		return NewInputs(nil).Resolve(model)
	}
	return LoadInputs(path).Resolve(model)
}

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
			identity := profileIdentityForTest("a")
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
			if ok, _ := SaveDiscoveredCtx(context.Background(), "a", one("m", 900000), identity, true, nil, nil); ok {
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

// Python: test_resolver_never_falls_back_to_legacy_registry_or_profile_cache.
func TestResolverNeverFallsBackToLegacyRegistryOrProfileCache(t *testing.T) {
	e := setup(t)
	write(t, filepath.Join(e.state, "model-registry"), "a:m=900000\nm=900000\n")
	if !window("a", "m").Unprobed {
		t.Fatal("legacy registry was read")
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
	for _, key := range profile.MappingEnv() {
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
	// Two family members with different values are ambiguous; equal values resolve.
	if got := window("a", "fam"); !got.Unprobed {
		t.Fatalf("ambiguous family resolved: %+v", got)
	}
	write(t, filepath.Join(e.root, "share/model-catalogue.json"),
		`{"models":{"x/fam-1":{"family":"fam","limit":{"context":300000}},"y/fam-2":{"family":"fam","limit":{"context":300000}}}}`)
	if got := window("a", "fam"); got.Window != 300000 || got.Source != "catalogue-bundled" {
		t.Fatalf("got %+v", got)
	}
}

func TestContextPinAndClear(t *testing.T) {
	setup(t)
	save("a", one("known.model", 200000))
	for _, tc := range []struct {
		value string
		want  int64
	}{{"100k", 100000}, {"1m", 1000000}, {"64000", 64000}, {"auto", 200000}} {
		if err := SetContext("a", "known.model", tc.value); err != nil {
			t.Fatal(err)
		}
		if r := window("a", "known.model"); r.Window != tc.want {
			t.Fatalf("%s: %+v", tc.value, r)
		}
	}
}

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

// GH-259: case twins can refer to the same lock file.
func TestHeldWriterLockBoundsProfileOperations(t *testing.T) {
	e := setup(t)
	path := lockName(e.a)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := paths.OpenLockedFile(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	set := make(chan error, 1)
	remove := make(chan error, 1)
	go func() { set <- SetContext("a", "model", "1000") }()
	go func() {
		_, release, err := AcquireProfileLocks([]string{"a"})
		if release != nil {
			release()
		}
		remove <- err
	}()
	deadline := time.NewTimer(2 * paths.LockWait)
	defer deadline.Stop()
	for _, done := range []chan error{set, remove} {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("profile lock error = %v; want error naming %s", err, path)
			}
		case <-deadline.C:
			lock.Close()
			<-done
			t.Fatalf("profile operation blocked on %s", path)
		}
	}
}

func TestLockedNamesSharingOneLockFileTakeItOnce(t *testing.T) {
	e := setup(t)
	oneLockFile(t, e.state, "work2", "Work2")
	done := make(chan error, 1)
	go func() {
		_, release, err := AcquireProfileLocks([]string{"work2", "Work2"})
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlocked on the same lock file")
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

// GH-551 and GH-915: removal can address old long names and skipped
// confs. A comma in a skipped name belongs to that one lock.
func TestRemovalLockNames(t *testing.T) {
	e := setup(t)
	valid := []string{"my[proj]", "team,west["}
	for _, name := range valid {
		write(t, filepath.Join(e.state, name+".conf"), "type=apikey\n")
	}
	for _, length := range []int{profile.MaxNameLen + 1, 240, 241, 245, profile.LegacyMaxNameLen} {
		valid = append(valid, strings.Repeat("n", length))
	}
	for _, name := range valid {
		_, release, err := AcquireProfileLocks([]string{name})
		if err != nil {
			t.Fatalf("lock %q: %v", name, err)
		}
		release()
		if _, err := os.Stat(filepath.Join(e.state, ".locks", name+".lock")); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(e.state, ".rc-bridge.conf"), "type=apikey\n")
	for _, word := range []string{strings.Repeat("n", profile.LegacyMaxNameLen+1), "nothere[", "my[proj]x", "../escape", "a/b", "", ".", "..", ".rc-bridge"} {
		if _, release, err := AcquireProfileLocks([]string{word}); err == nil {
			release()
			t.Fatalf("locked invalid name %q", word)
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
