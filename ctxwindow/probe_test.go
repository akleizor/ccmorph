package ctxwindow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/util/modelsdev"
	"github.com/akleizor/ccmorph/util/paths"
)

// fake is a scripted Opener: each call pops the next reply for its method+path.
type fake struct {
	mu    sync.Mutex
	reply func(r Request) ([]byte, error)
	seen  []Request
}

func (f *fake) Open(ctx context.Context, r Request, timeout time.Duration) ([]byte, error) {
	f.mu.Lock()
	f.seen = append(f.seen, r)
	f.mu.Unlock()
	return f.reply(r)
}

func httpErr(code int, body string) error { return &HTTPError{code, []byte(body)} }

func parse(t *testing.T, text string) obj {
	t.Helper()
	v, err := parseJSON([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return v.(obj)
}

func captureStderr(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := stderr
	stderr = &b
	t.Cleanup(func() { stderr = old })
	return &b
}

func state(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", dir)
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(dir, "lib"))
	// The runner's own context pin must not reach Resolve: an inherited
	// CLAUDE_CODE_MAX_CONTEXT_TOKENS made every window in a profile read back
	// as that number.
	for _, k := range []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS", "MODEL_WINDOW_PROFILE_CONF", "CCMORPH_PROFILE_LOCK_HELD"} {
		t.Setenv(k, "")
	}
	old := fetchJSONDict
	fetchJSONDict = func(ctx context.Context, url string, timeout time.Duration) obj { return obj{} }
	t.Cleanup(func() { fetchJSONDict = old })
	// api.json's fetch is stubbed at its var (it does not flow through
	// fetchJSONDict); the flat catalogue stays production so its bundled-snapshot
	// fallback keeps running, its wire blocked by the stub above.
	api := fetchCatalogue
	fetchCatalogue = func(context.Context, time.Duration) obj { return obj{} }
	t.Cleanup(func() { fetchCatalogue = api })
	probeShareDir = func() string { return filepath.Join(dir, "share") }
	t.Cleanup(func() { probeShareDir = func() string { return filepath.Join(paths.LibDir(), "..", "share") } })
	return dir
}

func put(t *testing.T, path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// stubCore stands body in for the install's core (state puts CCMORPH_LIB_DIR
// at dir/lib). A script cannot see the argv[0] it was run under, so the name
// is checked on the command itself in TestCcmorphRunsTheCoreAsTheCommand.
func stubCore(t *testing.T, dir, body string) {
	t.Helper()
	core := filepath.Join(dir, "libexec", "ccmorph-core")
	put(t, core, "#!/bin/sh\n"+body+"\n")
	os.Chmod(core, 0o755)
}

// stubs replaces the discovery seams; restore is automatic.
func stubs(t *testing.T, env func(string) (map[string]string, error), list func(base string) ([]string, map[string]int64, []obj, error)) {
	t.Helper()
	oe, ol, os_ := ccmorphEnv, listModelsFn, routeStop
	t.Cleanup(func() { ccmorphEnv, listModelsFn, routeStop = oe, ol, os_ })
	ccmorphEnv = func(ctx context.Context, p string) (map[string]string, error) { return env(p) }
	listModelsFn = func(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
		ids, sizes, rows, err := list(base)
		m := map[string]int64{}
		keys := make([]string, 0)
		for k := range sizes {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			m[k] = sizes[k]
		}
		return ids, m, rows, err
	}
	routeStop = func(ctx context.Context, h string) {}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

func okEnv(string) (map[string]string, error) {
	return map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "http://x"}, nil
}

func vals(r Run) map[string]int64 {
	out := map[string]int64{}
	for _, k := range slices.Sorted(maps.Keys(r.Values)) {
		out[k], _ = r.Values[k]
	}
	return out
}

func eq(t *testing.T, got, want map[string]int64) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func hasNote(r Run, substr string) bool {
	for _, n := range r.Notes {
		if strings.Contains(n.Reason, substr) {
			return true
		}
	}
	return false
}

// Python: DiagnosticWording.
func TestWhyUnreachable(t *testing.T) {
	denied := WhyUnreachable(&HTTPError{Code: 403}, "https://gw")
	if !strings.Contains(denied, "HTTP 403") || !strings.Contains(denied, "access") {
		t.Fatal(denied)
	}
	to := WhyUnreachable(context.DeadlineExceeded, "https://gw")
	if !strings.Contains(to, "did not answer at gw") || strings.Contains(to, "URLError") || len(to) >= 150 {
		t.Fatal(to)
	}
	if got := WhyUnreachable(&net.DNSError{Name: "x"}, "https://gw/api"); got != "could not resolve gw (DNS); check the endpoint and network access" {
		t.Fatal(got)
	}
	if got := WhyUnreachable(errors.New("boom"), "https://gw"); got != "could not be reached at gw (boom); check the endpoint and network access" {
		t.Fatal(got)
	}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	if got := WhyUnreachable(refused, "https://gw"); got != "did not answer at gw (Connection refused); check the endpoint and network access" {
		t.Fatalf("errno branch: %q", got)
	}
}

func TestProbeUsesDeclaredSizes(t *testing.T) {
	state(t)
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"a", "b", "c"}, map[string]int64{"a": 128000, "b": 1000000}, nil, nil
	})
	r := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	eq(t, r.Values, map[string]int64{"gw:a": 128000, "gw:b": 1000000})
	if !hasNote(r, Unresolved) {
		t.Fatal(r.Notes)
	}
}

// Python: RouteScopedMetadata + cached_readings_survive_lower_metadata.
func TestBaselineIsScopedAndCachedReadingsSurvive(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\n")
	save("gw", one("a", 1000000))
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"a"}, map[string]int64{"a": 200000}, nil, nil
	})

	eq(t, vals(ProbeAll(context.Background(), []string{"other"}, DefaultOptions())), map[string]int64{"other:a": 200000})

	o := DefaultOptions()
	captureStderr(t)
	eq(t, vals(ProbeAll(context.Background(), []string{"gw"}, o)), map[string]int64{"gw:a": 1000000})
}

// Python: DiscoveryDeadline.
func TestOneDeadlineCoversEveryPhase(t *testing.T) {
	for _, phase := range []string{"ccmorph_env", "list_models", "route_stop"} {
		t.Run(phase, func(t *testing.T) {
			state(t)
			block := func(ctx context.Context) { <-ctx.Done() }
			stubs(t, func(string) (map[string]string, error) {
				return map[string]string{"ANTHROPIC_API_KEY": "k", "CCMORPH_ROUTE_HANDLE": "handle"}, nil
			}, func(string) ([]string, map[string]int64, []obj, error) {
				return []string{"a"}, map[string]int64{"a": 123000}, nil, nil
			})

			ctxEnv, ctxList, ctxStop := ccmorphEnv, listModelsFn, routeStop
			switch phase {
			case "ccmorph_env":
				ccmorphEnv = func(ctx context.Context, p string) (map[string]string, error) {
					block(ctx)
					check(ctx)
					return ctxEnv(ctx, p)
				}
			case "list_models":
				listModelsFn = func(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
					block(ctx)
					return ctxList(ctx, base, key, timeout, op)
				}
			case "route_stop":
				routeStop = func(ctx context.Context, h string) { block(ctx); check(ctx); ctxStop(ctx, h) }
			}
			out := captureStderr(t)
			o := DefaultOptions()
			o.Deadline = 0.5
			r := ProbeAll(context.Background(), []string{"gw"}, o)
			if !hasNote(r, "deadline reached") || !strings.Contains(out.String(), "deadline reached") {
				t.Fatalf("notes %v stderr %q", r.Notes, out.String())
			}
		})
	}
}

// Python: test_deadline_during_route_cleanup_preserves_discovered_values +
// test_deadline_attempts_bounded_route_cleanup.
func TestDeadlineDuringCleanupKeepsValuesAndTriesCleanup(t *testing.T) {
	state(t)
	stubs(t, func(string) (map[string]string, error) {
		return map[string]string{"ANTHROPIC_API_KEY": "k", "CCMORPH_ROUTE_HANDLE": "handle"}, nil
	}, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"a"}, map[string]int64{"a": 123000}, nil, nil
	})

	var stops []string
	routeStop = func(ctx context.Context, h string) { stops = append(stops, h); panic(runDeadline{}) }
	captureStderr(t)
	o := DefaultOptions()
	o.Deadline = 30
	r := ProbeAll(context.Background(), []string{"gw"}, o)
	eq(t, vals(r), map[string]int64{"gw:a": 123000})
	if len(stops) != 1 || stops[0] != "handle" || !hasNote(r, "deadline reached") {
		t.Fatal(stops, r.Notes)
	}

	// A deadline during listing still attempts one bounded cleanup.
	stops = nil
	routeStop = func(ctx context.Context, h string) { stops = append(stops, h) }
	listModelsFn = func(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
		panic(runDeadline{})
	}
	o.Deadline = 5
	ProbeAll(context.Background(), []string{"gw"}, o)
	if len(stops) != 1 || stops[0] != "H" && stops[0] != "handle" {
		t.Fatal(stops)
	}
}

// A Ctrl-C landing inside the route stop used to abort it: the zsh ran on
// the cancelled context and never started, and the last-chance cleanup saw
// the handle already cleared, so the bridge and its key-bearing /tmp config
// outlived the command (#66). The real routeStop runs here, against a
// ccmorph stub that records what it was asked to do.
func TestCancelInsideRouteStopStillRetiresTheRoute(t *testing.T) {
	dir := state(t)
	stops := filepath.Join(dir, "stops")
	stubCore(t, dir, `echo "$*" >> '`+stops+`'`)
	realStop := routeStop
	stubs(t, func(string) (map[string]string, error) {
		return map[string]string{"ANTHROPIC_API_KEY": "k", "CCMORPH_ROUTE_HANDLE": "handle"}, nil
	}, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"a"}, map[string]int64{"a": 123000}, nil, nil
	})

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeStop = func(ctx context.Context, h string) { cancel(); realStop(ctx, h) }
	captureStderr(t)
	r := ProbeAll(parent, []string{"gw"}, DefaultOptions())
	got, _ := os.ReadFile(stops)
	if string(got) != "_route_stop handle\n" || !hasNote(r, "interrupted") {
		t.Fatalf("stops %q notes %v", got, r.Notes)
	}
}

// GH-554: interrupted runs still report failures seen before route cleanup.
func TestCancelAfterAFailedProbeStillPrintsItsNote(t *testing.T) {
	state(t)
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return nil, nil, nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeStop = func(context.Context, string) { cancel() }
	var errb bytes.Buffer
	code := ProbeAll(ctx, []string{"gw"}, DefaultOptions()).Finish(ctx, false, io.Discard, &errb)
	if code != 130 || !strings.Contains(errb.String(), "timed out") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

// Python: ProbeOutputStaysOnPoint + ModelScope + catalogue-on-listing-failure.
// A profile lock held by `ccmorph config` used to sit in a blocking Flock the
// deadline never saw: measured 20.0s against --deadline 4. The save now waits
// on the run's context, so the run ends at its deadline and writes nothing.
func TestHeldProfileLockCannotOutliveTheDeadline(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=k\n")
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"known"}, map[string]int64{"known": 922000}, nil, nil
	})

	lockFile, err := lockPath(filepath.Join(dir, "gw.conf"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(lockFile, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	errw := captureStderr(t)
	done := make(chan int, 1)
	go func() {
		opts := DefaultOptions()
		opts.Deadline = 0.5
		done <- ProbeAll(context.Background(), []string{"gw"}, opts).Finish(context.Background(), false, &out, errw)
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		<-done
		t.Fatal("kind 16: discovery outlived its 0.5s deadline behind a held lock — a blocking profile lock waits past the deadline the caller honours only between steps; fix: pass the probe's context into the nonblocking lock loop and refuse the save at ctx.Done")
	}
	if code != 1 || !strings.Contains(errw.String(), "Save deadline reached") {
		t.Fatalf("kind 16: code %d stderr %q — a held profile lock must end the save at --deadline with exit 1 and a named deadline, not block or write late; fix: poll the profile lock nonblocking against the probe's context and write nothing after expiry", code, errw.String())
	}
	if _, fields, _ := ReadConf(filepath.Join(dir, "gw.conf")); fields["context_discovered"] != "" {
		t.Fatal("kind 16: a value was written past the deadline — the lock wait outlived --deadline and the save still ran; fix: cancel the nonblocking lock loop at ctx.Done and skip the write once the deadline has passed")
	}
}

func TestScopeExclusionsAndNearMisses(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "excluded_models=hidden\n")
	stubs(t, func(string) (map[string]string, error) { return map[string]string{"ANTHROPIC_API_KEY": "k"}, nil },
		func(string) ([]string, map[string]int64, []obj, error) {
			return []string{"kept", "hidden", "claude-opus-5-5", "gpt-5"}, nil, nil, nil
		})

	captureStderr(t)
	r := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	for _, n := range r.Notes {
		if n.Reason == Unresolved && n.Subject == "hidden" {
			t.Fatal("an excluded model was reported unresolved")
		}
	}
	o := DefaultOptions()
	o.Only = map[string]bool{"opus-5-5": true}
	r = ProbeAll(context.Background(), []string{"gw"}, o)
	if !hasNote(r, "did you mean claude-opus-5-5") {
		t.Fatal(r.Notes)
	}
	o.Only = map[string]bool{"not-in-catalogue": true}
	r = ProbeAll(context.Background(), []string{"gw"}, o)
	if len(r.Values) != 0 {
		t.Fatal("an absent model produced a value")
	}

	// With the listing down, an explicit --model still reaches the catalogue.
	listModelsFn = func(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
		return nil, nil, nil, context.DeadlineExceeded
	}
	os.WriteFile(filepath.Join(probeShareDir(), "x"), nil, 0) // no-op: share dir may not exist
	put(t, filepath.Join(probeShareDir(), "model-catalogue.json"), `{"retrieved":"2026-01-01","models":{"openai/gpt-5":{"limit":{"context":400000,"input":272000}}}}`)
	o.Only = map[string]bool{"gpt-5": true}
	out := captureStderr(t)
	r = ProbeAll(context.Background(), []string{"sample"}, o)
	eq(t, vals(r), map[string]int64{"sample:gpt-5": 272000})
	if r.Sources["sample:gpt-5"] == nil || !strings.Contains(out.String(), "gateway metadata unavailable") {
		t.Fatal(out.String())
	}
}

// Python: test_declared_only_run_fills_only_the_gap_and_tags_provenance, ..._supersedes_..., ..._keeps_the_catalogue_tag.
func TestCatalogueTagLifecycle(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=canary\n")
	rows := []obj{parse(t, `{"id":"acme/solo","owned_by":"acme"}`)}
	stubs(t, func(string) (map[string]string, error) { return map[string]string{"ANTHROPIC_API_KEY": "k"}, nil },
		func(string) ([]string, map[string]int64, []obj, error) {
			return []string{"acme/solo"}, nil, rows, nil
		})
	fetchCatalogue = func(context.Context, time.Duration) obj {
		return parse(t, `{"acme":{"models":{"acme/solo":{"limit":{"context":128000,"input":100000}}}}}`)
	}
	captureStderr(t)
	r := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	eq(t, vals(r), map[string]int64{"gw:acme/solo": 100000})
	tag := r.Sources["gw:acme/solo"]
	if tag == nil || tag["source"] != "catalogue" {
		t.Fatal("untagged catalogue value")
	}
	v := tag["context"]
	if v != int64(128000) {
		t.Fatal(tag)
	}

	// Commit stores the value and its tag.
	identities := map[string]*Identity{"gw": profileIdentityForTest("gw")}
	if code, _ := Commit(context.Background(), r.Values, nil, identities, r.Sources); code != 0 {
		t.Fatal("commit failed")
	}
	_, fields, _ := ReadConf(filepath.Join(dir, "gw.conf"))
	if s, ok := ParseDiscovered(fields).Sources["acme/solo"]; !ok || s["source"] != "catalogue" {
		t.Fatal("tag not stored")
	}

	// A second run with no declared size carries the value AND the tag, without refetching.

	fetchJSONDict = func(context.Context, string, time.Duration) obj { t.Fatal("refetched"); return nil }
	fetchCatalogue = func(context.Context, time.Duration) obj { t.Fatal("refetched"); return nil }
	r = ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	eq(t, vals(r), map[string]int64{"gw:acme/solo": 100000})
	if jsonString(r.Sources["gw:acme/solo"]) != jsonString(tag) {
		t.Fatal("the tag was dropped")
	}

	// A gateway that now declares a size supersedes the prior catalogue guess.
	listModelsFn = func(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
		d := map[string]int64{}
		d["acme/solo"] = 900000
		return []string{"acme/solo"}, d, rows, nil
	}
	r = ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	eq(t, vals(r), map[string]int64{"gw:acme/solo": 900000})
	if r.Sources["gw:acme/solo"] != nil {
		t.Fatal("a declared value kept the catalogue tag")
	}
}

func TestCatalogueFetchedAtMostOncePerRun(t *testing.T) {
	apiFetch, flatFetch, opener := fetchCatalogue, fetchJSONDict, defaultOpener
	state(t)
	t.Setenv("CCMORPH_MODELSDEV_OFFLINE", "")
	fetchCatalogue, fetchJSONDict = apiFetch, flatFetch
	f := &fake{reply: func(r Request) ([]byte, error) {
		if r.Method != http.MethodGet || !slices.Contains([]string{modelsdev.URL, canonicalCatalogueURL, openRouterModelsURL}, r.URL) {
			t.Fatalf("unexpected catalogue request: %s %s", r.Method, r.URL)
		}
		return []byte(`{}`), nil
	}}
	defaultOpener = f
	t.Cleanup(func() { defaultOpener = opener })
	cache := NewCache(false)
	for _, m := range []string{"x", "y", "z"} {
		if got := CatalogueLookup(context.Background(), m, "", cache, time.Second); got != nil {
			t.Fatalf("empty catalogues returned a limit for %s: %+v", m, got)
		}
	}
	want := []string{modelsdev.URL, canonicalCatalogueURL, openRouterModelsURL}
	var got []string
	for _, req := range f.seen {
		got = append(got, req.URL)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("catalogue requests = %v, want %v", got, want)
	}
}

var catalogueFixture = `{
 "anthropic":{"models":{"claude-x":{"limit":{"context":400000}}}},
 "acme":{"models":{"acme/solo":{"limit":{"context":128000,"input":100000}},"shared-name":{"limit":{"context":50000}},
   "input-only":{"limit":{"input":30000}},"no-limit-field":{"name":"nope"},"zero":{"limit":{"context":0}}}},
 "other-co":{"models":{"shared-name":{"limit":{"context":999999}}}}}`

// Python: CatalogueFallback.
func TestCatalogueWindow(t *testing.T) {
	c := parse(t, catalogueFixture)
	cases := []struct {
		model, owner string
		want         int64
	}{
		{"claude-x", "anthropic", 400000}, {"acme/solo", "acme", 100000}, {"claude-x", "wrong", 400000},
		{"input-only", "acme", 30000}, {"shared-name", "acme", 50000}, {"shared-name", "", 0}, {"shared-name", "nobody", 0},
		{"no-limit-field", "acme", 0}, {"zero", "acme", 0}, {"nope", "acme", 0},
	}
	for _, tc := range cases {
		got := CatalogueWindow(c, tc.model, tc.owner)
		switch {
		case tc.want == 0 && got != nil:
			t.Errorf("%s/%s: want absent, got %v", tc.owner, tc.model, got.Value)
		case tc.want != 0 && (got == nil || got.Value != tc.want):
			t.Errorf("%s/%s: want %d, got %v", tc.owner, tc.model, tc.want, got)
		}
	}
	if w := CatalogueWindow(c, "acme/solo", "acme"); *w.Input != 100000 || *w.Context != 128000 {
		t.Fatal("both the operational value and the parts are kept")
	}
}

// Python: CanonicalCatalogueFallback (the function lives in the conf store, shared with the resolver).
func TestCanonicalCatalogueWindow(t *testing.T) {
	c := parse(t, `{"swiss-ai/apertus-8b":{"limit":{"context":65536}},"acme/solo":{"limit":{"context":128000,"input":100000}},
 "acme/shared-name":{"limit":{"context":1}},"other/shared-name":{"limit":{"context":2}},
 "acme/widget-v2":{"family":"widget","limit":{"context":300000}},"acme/widget-v3":{"family":"widget","limit":{"context":300000}},
 "acme/conflict-v2":{"family":"conflict","limit":{"context":100000}},"acme/conflict-v3":{"family":"conflict","limit":{"context":200000}},
 "acme/partial-v1":{"family":"partial","limit":{}},"acme/partial-v2":{"family":"partial","limit":{"context":300000}},
 "acme/shared-v2":{"family":"shared-name","limit":{"context":1000000}}}`)
	for _, tc := range []struct {
		model, owner string
		want         int64
	}{
		{"apertus-8b", "swiss-ai", 65536}, {"apertus-8b", "", 65536}, {"apertus-8b", "cloudsway", 65536},
		{"shared-name", "", 0}, {"shared-name", "wrong-co", 0}, {"shared-name", "acme", 1},
		{"widget", "acme", 300000}, {"conflict", "acme", 0}, {"partial", "acme", 300000}, {"nope", "acme", 0},
	} {
		got := CanonicalCatalogueWindow(c, tc.model, tc.owner)
		if (got == nil) != (tc.want == 0) || (got != nil && got.Value != tc.want) {
			t.Errorf("%s/%s: got %v want %d", tc.owner, tc.model, got, tc.want)
		}
	}
}

// Python: catalogue_offline_test.
func TestBlockedCatalogueUsesTheBundledSnapshot(t *testing.T) {
	state(t)
	put(t, filepath.Join(probeShareDir(), "model-catalogue.json"),
		`{"retrieved":"2026-09-01","models":{"openai/gpt-5":{"limit":{"context":400000,"input":272000}}}}`)
	out := captureStderr(t)
	cat := fetchCanonicalCatalogue(context.Background(), time.Second, stderr)
	got := CanonicalCatalogueWindow(cat, "gpt-5", "")
	if got == nil || got.Value != 272000 || *got.Input != 272000 || *got.Context != 400000 {
		t.Fatal(got)
	}
	if !strings.Contains(out.String(), "using bundled snapshot from 2026-09-01 (models.dev)") {
		t.Fatal(out.String())
	}
}

// Python: test_catalogue_fetch_sends_a_user_agent.
func TestCatalogueFetchSendsAUserAgent(t *testing.T) {
	f := &fake{reply: func(r Request) ([]byte, error) {
		if r.URL != modelsdev.URL {
			return nil, httpErr(404, "")
		}
		for _, h := range r.Header {
			if h[0] == "User-Agent" && h[1] == modelsdev.UserAgent {
				return []byte(`{"ok":1}`), nil
			}
		}
		return nil, httpErr(403, "")
	}}
	defaultOpener = f
	t.Cleanup(func() { defaultOpener = BuildOpener() })
	if got := dictOrEmpty(modelsdev.Get(context.Background(), time.Second, openURL)); len(got) != 1 {
		t.Fatal("the fetch was rejected")
	}
}

// Python: DeclaredSizes.
func TestDeclaredSizes(t *testing.T) {
	rows := []obj{parse(t, `{"id":"a","context_length":128000}`), parse(t, `{"id":"b","max_input_tokens":200000}`),
		parse(t, `{"id":"c"}`), parse(t, `{"id":"d","max_context_length":"not-an-int"}`), parse(t, `{"id":"e","context_window":true}`),
		parse(t, `{"id":"f","max_input_tokens":0,"context_length":5}`)}
	got := DeclaredSizes(rows)
	want := map[string]int64{"a": 128000, "b": 200000, "f": 5}
	if len(got) != 3 {
		t.Fatal(slices.Sorted(maps.Keys(got)))
	}
	for k, v := range want {
		if g, _ := got[k]; g != v {
			t.Errorf("%s: %d", k, g)
		}
	}
}

// Python: MetadataCompatibility.
func TestListModelsOllamaAndDisguisedIDs(t *testing.T) {
	f := &fake{reply: func(r Request) ([]byte, error) {
		if r.Method == "GET" {
			return []byte(`{"data":[{"id":"qwen3-coder:64k","owned_by":"ollama"},{"id":"known","owned_by":"ollama","context_length":32000},
				{"id":"opaque","owned_by":"other"},{"id":"claude-fable-5-dd-los-6-tpg","context_length":272000},
				{"id":"embed","capabilities":{"chat_completion":false}}]}`), nil
		}
		return []byte(`{"parameters":"num_ctx 65536\n","model_info":{"context_length":262144}}`), nil
	}}
	ids, sizes, rows, err := ListModels(context.Background(), "http://local", "k", time.Second, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "gpt-6-sol,known,opaque,qwen3-coder:64k" {
		t.Fatal(ids)
	}
	for k, v := range map[string]int64{"qwen3-coder:64k": 65536, "known": 32000, "gpt-6-sol": 272000} {
		if g, _ := sizes[k]; g != v {
			t.Errorf("%s: %d", k, g)
		}
	}
	if sizes["opaque"] != 0 || len(rows) != 4 {
		t.Fatal("opaque must stay unknown; the embedding row is dropped")
	}
	var post *Request
	for i := range f.seen {
		if f.seen[i].Method == "POST" {
			post = &f.seen[i]
		}
	}
	if post == nil || !strings.HasSuffix(post.URL, "/api/show") || string(post.Body) != `{"model":"qwen3-coder:64k"}` || len(f.seen) != 2 {
		t.Fatalf("%+v", f.seen)
	}
	if f.seen[0].URL != "http://local/v1/models" {
		t.Fatal(f.seen[0].URL)
	}
	var sawVersion bool
	for _, h := range f.seen[0].Header {
		sawVersion = sawVersion || (h[0] == "anthropic-version" && h[1] == "2023-06-01")
	}
	if !sawVersion {
		t.Fatal("the version header is missing")
	}
}

// Python: test_probe_urls_match_each_protocols_serving_client.
func TestAPIURL(t *testing.T) {
	// The GH-563 parity table: the one join's answers on the rows that once
	// split util's, adapter's and this package's spellings of it.
	for _, tc := range [][3]string{
		{"https://gw", "/v1/models", "https://gw/v1/models"},
		{"https://gw/", "/v1/models", "https://gw/v1/models"},
		{"https://gw//", "/v1/models", "https://gw/v1/models"},
		{"https://gw/api/v1", "/v1/models", "https://gw/api/v1/models"},
		{"https://gw/V1", "/v1/models", "https://gw/V1/models"},
		{"https://gw/api/v4", "/v1/models", "https://gw/api/v4/models"},
		{"https://alice:tok3n@gw/v1", "/v1/models", "https://alice:tok3n@gw/v1/models"},
		{"https://gw/v1", "/v1/messages", "https://gw/v1/v1/messages"}, // appended verbatim: the serving client's spelling
		{"https://gw", "/v1/messages", "https://gw/v1/messages"},
		{"https://gw/v1", "/v1/models?limit=1000", "https://gw/v1/models?limit=1000"},
		{"https://gw/v1", "/v1", "https://gw/v1"},
		{"https://gw/api/v4", "/v1/chat/completions", "https://gw/api/v4/chat/completions"},
		{"http://127.0.0.1:8080", "/v1/models", "http://127.0.0.1:8080/v1/models"},
	} {
		if got := APIURL(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s + %s = %s, want %s", tc[0], tc[1], got, tc[2])
		}
	}
}

// Python: HexWrappedBodies.
func TestDecodeHexBodies(t *testing.T) {
	wrapped := `{"detailMsg":"bedrock-claude 400 client error SdkBytes(bytes=0x7b226d657373616765223a2270726f6d707420697320746f6f206c6f6e673a203232373737393420746f6b656e73203e2031303030303030206d6178696d756d227d)"}`
	text := DecodeHexBodies(wrapped)
	if !strings.Contains(text, "prompt is too long: 2277794 tokens > 1000000 maximum") {
		t.Fatal(text)
	}
	for _, junk := range []string{"0x7b226", "0xzz", "no hex here", ""} {
		_ = DecodeHexBodies(junk)
	}
}

func TestWrappedTimeout(t *testing.T) {
	for _, err := range []error{context.DeadlineExceeded, fmt.Errorf("wrapped: %w", context.DeadlineExceeded), os.ErrDeadlineExceeded} {
		if !IsTimeout(err) {
			t.Fatalf("not recognized: %v", err)
		}
	}
}

// Python: ProfileCommitOrdering.
func TestStaleResultIsRejectedAndOtherProfileSurvives(t *testing.T) {
	dir := state(t)
	for _, n := range []string{"a", "b"} {
		put(t, filepath.Join(dir, n+".conf"), "type=apikey\napi_key=canary\n")
	}
	ids := map[string]*Identity{"a": profileIdentityForTest("a"), "b": profileIdentityForTest("b")}
	captureStderr(t)
	v := map[string]int64{}
	v["a:m"] = 500000
	if c, _ := Commit(context.Background(), v, nil, ids, nil); c != 0 {
		t.Fatal(c)
	}
	v = map[string]int64{}
	v["a:m"] = 200000
	v["b:m"] = 300000
	if c, _ := Commit(context.Background(), v, nil, ids, nil); c != 1 {
		t.Fatal("the stale profile must fail the commit")
	}
	if windowsOf("a")["m"] != 500000 || windowsOf("b")["m"] != 300000 {
		t.Fatal("lost saved windows")
	}
}

func TestNewModelWritePreservesExistingValuesAndManualPin(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "a.conf"), "type=apikey\napi_key=canary\ncontext_window.manual=100000\n")
	captureStderr(t)
	for _, c := range []struct {
		m string
		v int64
	}{{"one", 200000}, {"two", 300000}} {
		v := map[string]int64{}
		v["a:"+c.m] = c.v
		ids := map[string]*Identity{"a": profileIdentityForTest("a")}
		if code, _ := Commit(context.Background(), v, nil, ids, nil); code != 0 {
			t.Fatal(code)
		}
	}
	_, fields, err := ReadConf(filepath.Join(dir, "a.conf"))
	if err != nil {
		t.Fatal(err)
	}
	prior := DiscoveredValues(fields)
	if len(prior) != 2 || prior["one"] != 200000 || prior["two"] != 300000 || window("a", "manual").Window != 100000 {
		t.Fatal(prior)
	}
}

// Python: AmbientProxyIsUsed.test_env_asks_ccmorph_for_the_route and CCMorphEnv.
func TestRouteEnvGoesThroughRouteEnvWithPositionalArgs(t *testing.T) {
	dir := state(t)
	stubCore(t, dir, `printf "%s\n" "ARGS=$1" "KEY=value"`)
	env, err := ccmorphEnv(context.Background(), "name; touch /tmp/pwned")
	if err != nil || env["KEY"] != "value" || env["ARGS"] != "_route_env" {
		t.Fatal(env, err)
	}
	stubCore(t, dir, `echo "ccmorph: nope" >&2; exit 1`)
	_, err = ccmorphEnv(context.Background(), "gw")
	var ru *RouteUnavailable
	if !errors.As(err, &ru) || ru.Msg != "ccmorph: nope" {
		t.Fatal(err)
	}
}

func TestRoutedProfilesAreChosenByConfType(t *testing.T) {
	dir := state(t)
	for n, k := range map[string]string{"gw": "apikey", "old": "proxy", "codex": "provider", "me": "sub", "tk": "token"} {
		put(t, filepath.Join(dir, n+".conf"), "type="+k+"\n")
	}
	put(t, filepath.Join(dir, "broken.conf"), "type=apikey\r\xff\n")
	names, snaps := routedProfiles()
	if got := strings.Join(names, ","); got != "codex,gw,old" {
		t.Fatal(got)
	}
	for _, n := range names {
		if snaps[n] == nil {
			t.Fatalf("no snapshot for %s", n)
		}
	}
}

// Python: test_the_ambient_proxy_reaches_the_opener (the effect, not the handler)
// and the same-origin redirect guard.
func TestOpenerUsesTheAmbientProxyAndRefusesCrossOriginRedirects(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://ambient.invalid:1")
	t.Setenv("https_proxy", "http://ambient.invalid:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	op := BuildOpener().(*sameOriginClient)
	tr := op.client.Transport.(*http.Transport)
	probe, _ := http.NewRequest("GET", "https://gw.example/v1/models", nil)
	u, err := tr.Proxy(probe)
	if err != nil || u == nil || u.String() != "http://ambient.invalid:1" {
		t.Fatalf("the caller's proxy was blanked: %v %v", u, err)
	}
	mk := func(raw string) *http.Request { r, _ := http.NewRequest("GET", raw, nil); return r }
	if err := op.client.CheckRedirect(mk("http://a.example/x"), []*http.Request{mk("http://a.example/y")}); err != nil {
		t.Fatalf("same origin must follow: %v", err)
	}
	err = op.client.CheckRedirect(mk("http://b.example/x"), []*http.Request{mk("http://a.example/y")})
	if err == nil || !strings.Contains(err.Error(), "cross-origin") {
		t.Fatalf("cross origin must fail: %v", err)
	}
}

// waitsTransport answers after `headers`; its body's first byte comes at `first`.
// Both waits honour the request context, the way a real socket does.
type waitsTransport struct{ headers, first time.Duration }

type waitsBody struct {
	ctx  context.Context
	wait time.Duration
	r    io.Reader
}

func (b *waitsBody) Read(p []byte) (int, error) {
	if b.wait > 0 {
		select {
		case <-time.After(b.wait):
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
		b.wait = 0
	}
	return b.r.Read(p)
}

func (b *waitsBody) Close() error { return nil }

func (f waitsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-time.After(f.headers):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r,
		Body: &waitsBody{r.Context(), f.first - f.headers, strings.NewReader("{}")}}, nil
}

// fakeClock replaces time.AfterFunc in the per-wait tests: time moves only when
// the test calls advance, which runs the armed callback at its deadline.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Duration
	timer *fakeTimer
}

type fakeTimer struct {
	clock    *fakeClock
	deadline time.Duration
	idle     time.Duration
	armed    bool
	fired    bool
	resets   int
	f        func()
}

func newFakeClock() *fakeClock { return &fakeClock{} }

func (c *fakeClock) afterFunc(d time.Duration, f func()) waitTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, deadline: c.now + d, idle: d, armed: true, f: f}
	c.timer = t
	return t
}

func (c *fakeClock) advance(d time.Duration) bool {
	c.mu.Lock()
	c.now += d
	var fire func()
	if t := c.timer; t != nil && t.armed && !t.fired && c.now >= t.deadline {
		t.armed, t.fired = false, true
		fire = t.f
	}
	c.mu.Unlock()
	if fire == nil {
		return false
	}
	fire()
	return true
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := t.armed && !t.fired
	t.resets++
	t.idle = d
	t.deadline = c.now + d
	t.armed, t.fired = true, false
	return wasActive
}

func (t *fakeTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := t.armed && !t.fired
	t.armed = false
	return wasActive
}

// chunkBody answers each Read from a channel the test feeds, so body chunks
// arrive only when the test sends them. Read announces itself before blocking;
// seeing that signal means the previous Read and its timer reset have finished.
type chunkBody struct {
	ctx    context.Context
	chunks chan []byte
	reads  chan struct{}
	stop   chan struct{}
}

func (b *chunkBody) Read(p []byte) (int, error) {
	select {
	case b.reads <- struct{}{}:
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-b.stop:
		return 0, errors.New("test released body")
	}
	select {
	case chunk, ok := <-b.chunks:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, chunk), nil
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-b.stop:
		return 0, errors.New("test released body")
	}
}

func (b *chunkBody) Close() error { return nil }

type chunkTransport struct {
	chunks chan []byte
	reads  chan struct{}
	stop   chan struct{}
}

func (t chunkTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Request:    r,
		Body:       &chunkBody{r.Context(), t.chunks, t.reads, t.stop},
	}, nil
}

type openResult struct {
	body []byte
	err  error
}

// progress resets the idle timer only when bytes arrive: an empty read or EOF
// must leave the current wait's deadline alone.
func TestProgressResetsTimerOnlyOnBytes(t *testing.T) {
	clock := newFakeClock()
	fired := 0
	timer := clock.afterFunc(500*time.Millisecond, func() { fired++ }).(*fakeTimer)
	src := &stepReadCloser{steps: []readStep{{0, nil}, {0, io.EOF}, {1, nil}, {0, io.EOF}}}
	p := &progress{ReadCloser: src, timer: timer, idle: 500 * time.Millisecond}
	clock.advance(400 * time.Millisecond)
	if n, err := p.Read(make([]byte, 8)); n != 0 || err != nil {
		t.Fatalf("empty read = %d, %v", n, err)
	}
	if n, err := p.Read(make([]byte, 8)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("eof read = %d, %v", n, err)
	}
	if timer.resets != 0 {
		t.Fatalf("progress.Read reset the timer %d time(s) without bytes", timer.resets)
	}
	if !clock.advance(100*time.Millisecond) || fired != 1 {
		t.Fatalf("an empty read or EOF extended the 500ms wait: fired=%d", fired)
	}
	if n, err := p.Read(make([]byte, 8)); n != 1 || err != nil {
		t.Fatalf("byte read = %d, %v", n, err)
	}
	if timer.resets != 1 {
		t.Fatalf("progress.Read reset the timer %d time(s) after a byte; want 1", timer.resets)
	}
	if clock.advance(499 * time.Millisecond) {
		t.Fatal("timer fired 499ms after a byte reset")
	}
	if _, err := p.Read(make([]byte, 8)); !errors.Is(err, io.EOF) {
		t.Fatalf("eof read = %v", err)
	}
	if timer.resets != 1 {
		t.Fatalf("EOF reset the timer after bytes: %d resets", timer.resets)
	}
	if !clock.advance(time.Millisecond) || fired != 2 {
		t.Fatalf("timer did not fire 500ms after the last byte: fired=%d", fired)
	}
}

type readStep struct {
	n   int
	err error
}

type stepReadCloser struct {
	steps []readStep
	i     int
}

func (s *stepReadCloser) Read(p []byte) (int, error) {
	st := s.steps[s.i]
	s.i++
	for j := 0; j < st.n; j++ {
		p[j] = 'x'
	}
	return st.n, st.err
}

func (s *stepReadCloser) Close() error { return nil }

// A slow link must not cost the launch catalogue. models.dev/api.json is
// 5.9 MB, fetched under launchCatalogueTimeout (3s) when a launch meets an
// unsized model; one budget over the whole exchange fails any transfer below
// about 2 MB/s even though bytes keep arriving. urllib bounded each socket
// operation, and so does this: a flowing transfer finishes however long it
// takes, a stalled one still times out.
func TestTimeoutBoundsEachWaitNotTheWholeTransfer(t *testing.T) {
	t.Run("flowing", func(t *testing.T) {
		const budget = 500 * time.Millisecond
		const gap = 50 * time.Millisecond
		clock := newFakeClock()
		restoreAfter := afterFunc
		afterFunc = clock.afterFunc
		t.Cleanup(func() { afterFunc = restoreAfter })
		chunks := make(chan []byte)
		reads := make(chan struct{})
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		cl := &sameOriginClient{&http.Client{Transport: chunkTransport{chunks, reads, stop}}}
		result := make(chan openResult, 1)
		go func() {
			body, err := cl.Open(context.Background(), Request{Method: "GET", URL: "http://gw.invalid/v1/models"}, budget)
			result <- openResult{body, err}
		}()
		waitRead := func() {
			t.Helper()
			select {
			case <-reads:
			case r := <-result:
				t.Fatalf("a flowing transfer outlived a 500ms whole-exchange budget: body %q err %v", r.body, r.err)
			}
		}
		send := func(chunk []byte) {
			t.Helper()
			select {
			case chunks <- chunk:
			case r := <-result:
				t.Fatalf("a flowing transfer outlived a 500ms whole-exchange budget: body %q err %v", r.body, r.err)
			}
		}
		waitRead() // headers arrived; the first body byte is the next wait
		// Each gap is a tenth of the budget; the whole body takes 1.5x it.
		for i := 0; i < 15; i++ {
			if clock.advance(gap) {
				t.Fatalf("idle timer fired at fake time %v although chunks stayed within the %v budget", clock.now, budget)
			}
			send([]byte(" "))
			waitRead()
		}
		send([]byte("{}"))
		waitRead()
		close(chunks)
		r := <-result
		if r.err != nil {
			t.Fatalf("a flowing transfer outlived a 500ms whole-exchange budget: %v", r.err)
		}
		if want := strings.Repeat(" ", 15) + "{}"; string(r.body) != want {
			t.Fatalf("body %q, want %q", r.body, want)
		}
		if clock.now <= budget {
			t.Fatalf("fake elapsed %v did not exceed the %v wait budget", clock.now, budget)
		}
		if got := clock.timer.idle; got != budget {
			t.Fatalf("idle wait budget %v, want %v", got, budget)
		}
	})
	t.Run("stalled", func(t *testing.T) {
		const budget = 200 * time.Millisecond
		clock := newFakeClock()
		restoreAfter := afterFunc
		afterFunc = clock.afterFunc
		t.Cleanup(func() { afterFunc = restoreAfter })
		chunks := make(chan []byte)
		reads := make(chan struct{})
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		cl := &sameOriginClient{&http.Client{Transport: chunkTransport{chunks, reads, stop}}}
		result := make(chan openResult, 1)
		go func() {
			body, err := cl.Open(context.Background(), Request{Method: "GET", URL: "http://gw.invalid/v1/models"}, budget)
			result <- openResult{body, err}
		}()
		select {
		case <-reads:
		case r := <-result:
			t.Fatalf("a stalled read must time out: transfer ended early: body %q err %v", r.body, r.err)
		}
		if !clock.advance(budget) {
			t.Fatal("a stalled read must time out with context.DeadlineExceeded: the idle timer was not armed")
		}
		r := <-result
		if !errors.Is(r.err, context.DeadlineExceeded) || !IsTimeout(r.err) {
			t.Fatalf("a stalled read must time out with context.DeadlineExceeded: body %q err %v", r.body, r.err)
		}
	})
	// The headers and the first body byte are two waits. 0.9s then 0.4s under a
	// 1.2s timeout never stalled; one budget over both failed a slow gateway and
	// cost the launch its catalogue (#66).
	t.Run("headers then first byte", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			headers time.Duration
			first   time.Duration
			ok      bool
		}{
			{"each wait under the budget", 900 * time.Millisecond, 1300 * time.Millisecond, true},
			{"stalled before the first byte", 900 * time.Millisecond, 9 * time.Second, false},
			{"stalled before the headers", 9 * time.Second, 10 * time.Second, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cl := &sameOriginClient{&http.Client{Transport: waitsTransport{c.headers, c.first}}}
					body, err := cl.Open(context.Background(), Request{Method: "GET", URL: "http://gw.invalid/v1/models"}, 1200*time.Millisecond)
					if c.ok {
						if err != nil || string(body) != "{}" {
							t.Fatalf("each wait is under the budget: body %q err %v", body, err)
						}
						return
					}
					if !IsTimeout(err) {
						t.Fatalf("a stalled fetch must time out: %v", err)
					}
				})
			})
		}
	})
}

// Python: provider_windows contract.
func TestProviderSourceContract(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(probeShareDir(), "window-sources.json"), `{"sources":[{"name":"t","owned_by":["openai"],"url":"https://t.invalid/m.json",
	 "rows":"models","id":"slug","default":"context_window","window":"max_context_window"}]}`)
	_ = dir
	catalogue := `{"models":[{"slug":"gpt-6-sol","context_window":272000,"max_context_window":872000},
	 {"slug":"gpt-5.6-sol","context_window":272000,"max_context_window":872000},
	 {"slug":"gpt-new","context_window":272000,"max_context_window":500000},
	 {"slug":"gpt-small","context_window":1000000,"max_context_window":272000}]}`
	var rows []obj
	for _, m := range []string{"gpt-6-sol", "gpt-5.6-sol", "gpt-new", "gpt-small"} {
		rows = append(rows, parse(t, fmt.Sprintf(`{"id":%q,"owned_by":"openai"}`, m)))
	}
	rows = append(rows, parse(t, `{"id":"glm-9","owned_by":"zhipu"}`))
	declared := func() map[string]int64 {
		d := map[string]int64{}
		for _, kv := range []struct {
			k string
			v int64
		}{{"gpt-6-sol", 272000}, {"gpt-5.6-sol", 372000}, {"gpt-small", 1000000}, {"glm-9", 272000}} {
			d[kv.k] = kv.v
		}
		return d
	}
	serve := func(c string) {
		fetchJSONDict = func(ctx context.Context, url string, timeout time.Duration) obj {
			if c == "" {
				return obj{}
			}
			return parse(t, c)
		}
	}
	serve(catalogue)
	out, pending := ProviderWindows(context.Background(), declared(), rows, map[string]string{"window_sources": "t"}, time.Second, NewCache(false))
	want := map[string]int64{"gpt-6-sol": 872000, "gpt-5.6-sol": 372000, "gpt-small": 1000000, "glm-9": 272000}
	for k, v := range want {
		if g, _ := out[k]; g != v {
			t.Errorf("%s: %d want %d", k, g, v)
		}
	}
	if len(pending) != 0 || out["gpt-new"] != 0 {
		t.Fatal(pending)
	}
	// A profile that does not opt in is untouched.
	out, _ = ProviderWindows(context.Background(), declared(), rows, map[string]string{}, time.Second, NewCache(false))
	if g, _ := out["gpt-6-sol"]; g != 272000 {
		t.Fatal(g)
	}
	// An unreachable source leaves the models it speaks for undecided.
	serve("")
	_, pending = ProviderWindows(context.Background(), declared(), rows, map[string]string{"window_sources": "t"}, time.Second, NewCache(false))
	if !pending["gpt-6-sol"] || pending["glm-9"] || len(pending) != 3 {
		t.Fatal(pending)
	}
	// On the launch path a failure is remembered, so an offline source costs one timeout.
	fetches := 0
	fetchJSONDict = func(ctx context.Context, url string, timeout time.Duration) obj {
		fetches++
		return obj{}
	}
	ProviderWindows(context.Background(), declared(), rows, map[string]string{"window_sources": "t"}, time.Second, NewCache(true))
	ProviderWindows(context.Background(), declared(), rows, map[string]string{"window_sources": "t"}, time.Second, NewCache(true))
	if fetches != 1 {
		t.Fatalf("fetches %d", fetches)
	}
}

const listing = `{"data":[{"id":"known-model"},{"id":"declared-new","max_input_tokens":500000},{"id":"claude-fable-5-dd-5-tpg"},
 {"id":"mystery-new"},{"id":"hidden-new"},{"id":"embed-new","capabilities":{"chat_completion":false}}]}`

// Python: launch_new_models_test.
func TestLaunchSizesOnlyNewModelsAndRemembersMisses(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key=canary\nexcluded_models=hidden-new\n")
	_, fields, _ := ReadConf(conf)
	route := RouteFingerprint(fields)
	f, _ := os.OpenFile(conf, os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintf(f, `context_discovered={"route":%q,"models":{"known-model":123456}}`+"\n", route)
	f.Close()
	fetches := 0
	fetchCatalogue = func(context.Context, time.Duration) obj {
		fetches++
		return parse(t, `{"openai":{"models":{"gpt-5":{"limit":{"context":400000,"input":272000}}}}}`)
	}
	oldV := validationWindowFn
	t.Cleanup(func() { validationWindowFn = oldV })
	validationWindowFn = func(context.Context, string, string, string, Opener, time.Duration) (int64, bool) { return 0, true }
	out := captureStderr(t)
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", nil); c != 0 {
		t.Fatal(c)
	}
	w := windowsOf("gw")
	if len(w) != 3 || w["known-model"] != 123456 || w["declared-new"] != 500000 || w["gpt-5"] != 272000 {
		t.Fatal(w)
	}
	_, fields, _ = ReadConf(conf)
	today := time.Now().UTC().Format("2006-01-02")
	if m := ParseDiscovered(fields).Misses; len(m) != 1 {
		t.Fatal(slices.Sorted(maps.Keys(m)))
	} else if d, _ := m["mystery-new"]; d != today {
		t.Fatal(d)
	}
	if s, _ := ParseDiscovered(fields).Sources["gpt-5"]; s["source"] != "catalogue" || fetches == 0 {
		t.Fatal("catalogue estimate not tagged")
	}
	for _, line := range []string{"sized gw:declared-new 500000\n", "sized gw:gpt-5 272000 (catalogue estimate)\n", "no size for gw:mystery-new; launch fallback applies\n"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("%q missing from %q", line, out.String())
		}
	}
	// Next launch inside the retry window asks nobody.
	fetchJSONDict = func(context.Context, string, time.Duration) obj { t.Fatal("fetched again"); return nil }
	fetchCatalogue = func(context.Context, time.Duration) obj { t.Fatal("fetched again"); return nil }
	validationWindowFn = func(context.Context, string, string, string, Opener, time.Duration) (int64, bool) {
		t.Fatal("asked again")
		return 0, true
	}
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", nil); c != 0 {
		t.Fatal(c)
	}
	if RecentlyMissed("2026-09-01", "2026-09-08") || !RecentlyMissed("2026-09-02", "2026-09-08") || RecentlyMissed("garbage", "2026-09-08") {
		t.Fatal("retry window")
	}
	// A later value retires the miss.
	v := map[string]int64{}
	v["mystery-new"] = 64000
	SaveDiscoveredCtx(context.Background(), "gw", v, profileIdentityForTest("gw"), true, nil, nil)
	_, fields, _ = ReadConf(conf)
	if len(ParseDiscovered(fields).Misses) != 0 {
		t.Fatal("miss survived")
	}
}

// GH-522: the launch's sizing read opens the conf once. It used to read the
// fields with ReadConf and then re-open the conf, re-read the sidecar and
// re-parse the text through the identity helper, only to take the identity — the
// two-read path #485 closed for discovery. One read of a
// profile with nothing to size is all a launch may spend.
func TestSizeListingReadsTheConfOnceIssue522(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key=canary\nexcluded_models=hidden-new\n\n")
	_, fields, _ := ReadConf(conf)
	route := RouteFingerprint(fields)
	f, _ := os.OpenFile(conf, os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintf(f, `context_discovered={"route":%q,"models":{"known-model":123456}}`+"\n", route)
	f.Close()
	reads := 0
	ox := textOf
	t.Cleanup(func() { textOf = ox })
	textOf = func(b []byte, path string) (string, error) {
		if path == conf {
			reads++
		}
		return ox(b, path)
	}
	// The one listed model is already sized, so the run sizes nothing and the
	// only conf reads left are the sizing read's own.
	if c := SizeListing(context.Background(), stderr, "gw", `{"data":[{"id":"known-model"}]}`, "", "", nil); c != 0 {
		t.Fatal(c)
	}
	if reads != 1 {
		t.Fatalf("the launch's sizing read opened the conf %d time(s)", reads)
	}
}

// unknownListing is a gateway listing of n models neither the profile nor the
// catalogue knows.
func unknownListing(n int) string {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":"new-model-%02d"}`, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

// GH-603: the models left after the declared pre-pass are independent, so they
// are sized a few at a time. Serial, every one of them waited out a shared
// catalogue lookup and up to two validation POSTs before the next started.
func TestSizeListingSizesUnknownModelsConcurrentlyIssue603(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\nbase_url=https://gw.invalid\napi_key={{SECRET_q7t2w9dxk4}}\n")
	oldV := validationWindowFn
	t.Cleanup(func() { validationWindowFn = oldV })
	var mu sync.Mutex
	inflight, peak := 0, 0
	var release chan struct{}
	validationWindowFn = func(_ context.Context, _, _, model string, _ Opener, _ time.Duration) (int64, bool) {
		mu.Lock()
		inflight++
		if inflight > peak {
			peak = inflight
		}
		mu.Unlock()
		<-release
		mu.Lock()
		inflight--
		mu.Unlock()
		if last := model[len(model)-1]; last%2 == 0 {
			return 131072, true
		}
		return 0, true
	}
	captureStderr(t)
	synctest.Test(t, func(t *testing.T) {
		release = make(chan struct{})
		done := make(chan int, 1)
		go func() {
			done <- SizeListing(context.Background(), stderr, "gw", unknownListing(16), "https://gw.invalid", "canary", nil)
		}()
		// Every worker is now at its validation call; one model at a time would
		// leave exactly one there.
		synctest.Wait()
		mu.Lock()
		got := peak
		mu.Unlock()
		close(release)
		if c := <-done; c != 0 {
			t.Fatal(c)
		}
		if got <= 1 || got > 8 {
			t.Fatalf("in-flight validation calls peaked at %d; want more than 1 and at most 8", got)
		}
	})
	w := windowsOf("gw")
	_, fields, _ := ReadConf(filepath.Join(dir, "gw.conf"))
	if len(w) != 8 || len(ParseDiscovered(fields).Misses) != 8 {
		t.Fatalf("values %v, misses %v", w, ParseDiscovered(fields).Misses)
	}
	for i := range 16 {
		model := fmt.Sprintf("new-model-%02d", i)
		if got, ok := w[model]; i%2 == 0 && (!ok || got != 131072) {
			t.Errorf("%s: %d (present %v), want 131072", model, got, ok)
		} else if i%2 == 1 && ok {
			t.Errorf("%s: sized %d, want a miss", model, got)
		}
	}
}

// GH-603: concurrency must not reorder a listing that names one model twice.
// The serial loop let the later row win; applied in completion order, a slow
// first row's validation answer overwrote the later row's catalogue one and
// left the later row's provenance on it.
func TestSizeListingDuplicateIDsKeepListingOrderIssue603(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\nbase_url=https://gw.invalid\napi_key={{SECRET_q7t2w9dxk4}}\n")
	oldV, oldA, oldF := validationWindowFn, fetchCatalogue, fetchCanonicalCatalogue
	t.Cleanup(func() { validationWindowFn, fetchCatalogue, fetchCanonicalCatalogue = oldV, oldA, oldF })
	// Under acme the id is unique; with gamma as owner the bare-id scan sees it
	// under two providers and refuses to pick, so the first row falls through
	// to the slow validation probe.
	fetchCatalogue = func(context.Context, time.Duration) obj {
		return parse(t, `{"acme":{"models":{"same":{"limit":{"input":32768}}}},"beta":{"models":{"same":{"limit":{"input":16384}}}}}`)
	}
	fetchCanonicalCatalogue = func(context.Context, time.Duration, io.Writer) obj { return obj{} }
	var release chan struct{}
	validationWindowFn = func(context.Context, string, string, string, Opener, time.Duration) (int64, bool) {
		<-release
		return 16384, true
	}
	captureStderr(t)
	synctest.Test(t, func(t *testing.T) {
		release = make(chan struct{}) // made in the bubble, as synctest requires
		done := make(chan int, 1)
		go func() {
			done <- SizeListing(context.Background(), stderr, "gw",
				`{"data":[{"id":"same","owned_by":"gamma"},{"id":"same","owned_by":"acme"}]}`,
				"https://gw.invalid", "canary", nil)
		}()
		synctest.Wait() // the second row has its catalogue answer; the first waits in validation
		close(release)
		if c := <-done; c != 0 {
			t.Fatal(c)
		}
	})
	if w := windowsOf("gw"); w["same"] != 32768 {
		t.Fatalf("saved %d for a model listed twice; the later row's catalogue 32768 must win", w["same"])
	}
	_, fields, _ := ReadConf(filepath.Join(dir, "gw.conf"))
	if s := ParseDiscovered(fields).Sources["same"]; s["source"] != "catalogue" {
		t.Fatalf("provenance %v, want the later row's catalogue tag", s)
	}
}

// sleepingGateway is a gateway that answers neither API shape and spends a
// second on each POST: the slow endpoint #603 is about.
type sleepingGateway struct {
	mu       sync.Mutex
	posts    int
	inflight int
	peak     int
}

func (g *sleepingGateway) Open(context.Context, Request, time.Duration) ([]byte, error) {
	g.mu.Lock()
	g.posts++
	g.inflight++
	if g.inflight > g.peak {
		g.peak = g.inflight
	}
	g.mu.Unlock()
	time.Sleep(time.Second)
	g.mu.Lock()
	g.inflight--
	g.mu.Unlock()
	return nil, errors.New("gateway did not answer")
}

// GH-603: sixteen unknown models cost two validation POSTs each. A gateway
// spending a second on every POST made the serial launch spend 32 s before
// Claude started; sized a few at a time the same gateway answers in about
// four. synctest virtualizes the gateway's sleep, so the launch's wall time is
// measured exactly and costs the suite nothing.
func TestSizeListingUnknownModelsDoNotSerializeTheLaunchIssue603(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\nbase_url=https://gw.invalid\napi_key={{SECRET_q7t2w9dxk4}}\n")
	captureStderr(t)
	gw := &sleepingGateway{}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if c := SizeListing(context.Background(), stderr, "gw", unknownListing(16), "https://gw.invalid", "canary", gw); c != 0 {
			t.Fatal(c)
		}
		elapsed := time.Since(start)
		gw.mu.Lock()
		posts, peak := gw.posts, gw.peak
		gw.mu.Unlock()
		if posts != 32 {
			t.Fatalf("gateway saw %d validation POSTs; want two per unknown model", posts)
		}
		if peak <= 1 || peak > 8 {
			t.Fatalf("validation POSTs in flight peaked at %d; want more than 1 and at most 8", peak)
		}
		if elapsed >= 8*time.Second {
			t.Fatalf("16 unknown models took %v; the 32 serial POSTs alone are 32s", elapsed)
		}
		t.Logf("16 unknown models took %v; %d POSTs, %d in flight at peak", elapsed, posts, peak)
	})
}

// Python: size_listing replaces the six-byte escape before matching; the
// decoded ">" this port used to write matched itself and normalized nothing.
func TestValidationNormalizesTheEscapedGT(t *testing.T) {
	if got := unicodeGT.Replace(`maximum context length is \u003e 42`); got != "maximum context length is > 42" {
		t.Fatalf("the escape was not normalized: %q", got)
	}
}

func TestInternalModelIsSizedFromItsValidationRefusal(t *testing.T) {
	ctx := context.Background()
	seq := func(replies ...[2]any) Opener {
		return &fake{reply: func(Request) ([]byte, error) {
			r := replies[0]
			replies = replies[1:]
			return nil, httpErr(r[0].(int), r[1].(string))
		}}
	}
	vllm := "max_tokens=100000000 cannot be greater than max_model_len=max_total_tokens=1000000."
	if got, answered := ValidationWindow(ctx, "https://gw.invalid", "k", "m", seq([2]any{429, "rate limited"}, [2]any{400, vllm}), time.Second); got != 1_000_000 || !answered {
		t.Fatal(got, answered)
	}
	capped := "The max_tokens parameter is illegal: range [1,131072]"
	if got, answered := ValidationWindow(ctx, "https://gw.invalid", "k", "m", seq([2]any{400, capped}, [2]any{400, capped}), time.Second); got != 0 || !answered {
		t.Fatal("an output cap is not a window", got, answered)
	}
	// An accepting gateway states nothing, and that is an answer.
	acc := &fake{reply: func(Request) ([]byte, error) { return []byte(`{}`), nil }}
	if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", acc, time.Second); got != 0 || !answered {
		t.Fatal(got, answered)
	}
	// A request that never got a response — its own deadline, or the caller's
	// cancellation — states nothing and is not an answer (#775).
	timedOut := &fake{reply: func(Request) ([]byte, error) { return nil, context.DeadlineExceeded }}
	if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", timedOut, time.Second); got != 0 || answered {
		t.Fatal("a timeout was recorded as an answer", got, answered)
	}
}

func TestProviderProfileKeepsWindowsSizedThroughItsBridge(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "codex.conf"), "type=provider\nprovider=codex\n")
	fetchJSONDict = func(context.Context, string, time.Duration) obj {
		t.Fatal("declared size needs no catalogue")
		return nil
	}
	fetchCatalogue = func(context.Context, time.Duration) obj {
		t.Fatal("declared size needs no catalogue")
		return nil
	}
	body := `{"data":[{"id":"claude-fable-5-dd-los-6-tpg","context_length":272000}]}`
	if c := SizeListing(context.Background(), stderr, "codex", body, "http://127.0.0.1:54321", "ephemeral", nil); c != 0 {
		t.Fatal(c)
	}
	if w := windowsOf("codex"); len(w) != 1 || w["gpt-6-sol"] != 272000 {
		t.Fatal(w)
	}
}

func TestOpenRouterShapedListingNeedsNoManualNumber(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "or.conf"), "type=apikey\nbase_url=https://openrouter.ai/api\napi_key=canary\n")
	fixture, err := os.ReadFile(filepath.Join("..", "tests", "fixtures", "openrouter-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c := SizeListing(context.Background(), stderr, "or", string(fixture), "https://openrouter.ai/api", "canary", nil); c != 0 {
		t.Fatal(c)
	}
	_, fields, _ := ReadConf(filepath.Join(dir, "or.conf"))
	for k := range fields {
		if strings.HasPrefix(k, "context_window.") {
			t.Fatal("a number was hand-entered")
		}
	}
	for model, want := range map[string]int64{"anthropic/claude-sonnet-4": 1000000, "openai/gpt-5": 400000, "meta-llama/llama-4-maverick": 900000} {
		if r := window("or", model); r.Window != want || r.Unprobed {
			t.Errorf("%s: %+v", model, r)
		}
	}
	if _, ok := windowsOf("or")["openai/text-embedding-3-large"]; ok {
		t.Fatal("a non-chat model was sized")
	}
}

func TestSizeListingIgnoresGarbage(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=k\n")
	out := captureStderr(t)
	for _, tc := range []struct {
		body string
		want int64 // window stored for "new": 0 unless the body is a listing
	}{
		{"not json", 0},
		{"[]", 0},
		{`{"data": 5}`, 0},
		{"", 0},
		// #767: a 200 that is not a listing — a proxy's error envelope — is no
		// endpoint's empty listing. It sizes nothing, as before, through the
		// shared shape verdict rather than a raw data read.
		{`{"error":{"type":"upstream_error"}}`, 0},
		// The reading side: the same call sizes a well-formed listing, so the
		// zeros above prove the garbage was parsed and refused, not ignored
		// along with the body by a SizeListing that never reads its argument.
		{`{"data":[{"id":"new","max_input_tokens":500000}]}`, 500000},
	} {
		if c := SizeListing(context.Background(), stderr, "gw", tc.body, "", "", nil); c != 0 {
			t.Errorf("%q: %d", tc.body, c)
		}
		if got := windowsOf("gw")["new"]; got != tc.want {
			t.Errorf("%q: stored window %d, want %d", tc.body, got, tc.want)
		}
	}
	if !strings.Contains(out.String(), "sized gw:new 500000") {
		t.Fatalf("the size was not reported:\n%s", out.String())
	}
}

// GH-757: a listing's save takes the profile lock, which another process can
// hold while a person thinks — `ccmorph rm` at its confirm does. The launch
// runs the sizer with a deadline, so the pass gives up inside it, writes
// nothing, and leaves the model unsized for the next launch to retry. A flock
// belongs to an open file description, so a second fd is a second holder even
// inside this process, exactly as another process's fd is.
func TestSizeListingGivesUpOnAHeldProfileLockIssue757(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\napi_key=k\n")
	lock, err := lockPath(conf)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	listing := `{"data":[{"id":"new","max_input_tokens":500000}]}`
	done := make(chan int, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done <- SizeListing(ctx, stderr, "gw", listing, "", "", nil)
	}()
	start := time.Now()
	var code int
	select {
	case code = <-done:
	case <-time.After(3 * time.Second):
		// Release the holder so the pass can finish instead of leaking a
		// goroutine parked in flock, then fail: the deadline was ignored.
		held.Close()
		<-done
		t.Fatal("kind 16: still waiting on a held profile lock after 3s; the sizing pass ignored its --deadline — a blocking profile lock outlives the deadline the caller stopped waiting at; fix: pass the sizing context into the nonblocking lock loop and give up at ctx.Done")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("kind 16: the pass took %v; its --deadline was 2s — a blocking profile lock outlived the deadline the pass claims to honour; fix: poll the profile lock nonblocking against the sizing context and return at ctx.Done", elapsed)
	}
	if code != 1 {
		t.Fatalf("kind 16: exit %d, want 1: a save that timed out writes nothing — the work must obey the same --deadline the caller stops waiting at; fix: refuse the save at ctx.Done instead of writing past expiry", code)
	}
	after, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("kind 16: a timed-out save rewrote the conf:\nbefore: %q\nafter:  %q — a blocking profile lock let the work run past --deadline; fix: pass the sizing context into the nonblocking lock loop and write nothing after expiry", before, after)
	}
	if _, err := os.Stat(DiscoveredPath(conf)); !os.IsNotExist(err) {
		t.Fatalf("kind 16: a timed-out save wrote a discovered record: %v — a write after the deadline is the work outliving the caller; fix: refuse at ctx.Done and write nothing once the deadline has passed", err)
	}
	// The model the save would have sized is still unknown, which is what
	// makes the next launch's ListingHasUnsized pass the listing to the sizer.
	if _, sized := windowsOf("gw")["new"]; sized {
		t.Fatal("kind 16: the model must stay unsized, so the next launch retries the sizing pass — a save that ran past --deadline recorded work the caller had abandoned; fix: cancel the lock wait at ctx.Done and write nothing after expiry")
	}
}

// timeoutGateway answers one model with a stated window when healthy, and
// otherwise lets its validation requests die on their own deadline; the other
// model is always answered "no size stated". A live launch context must not
// turn the former's timeout into a verdict.
type timeoutGateway struct{ healthy bool }

func (g timeoutGateway) Open(_ context.Context, r Request, _ time.Duration) ([]byte, error) {
	if strings.Contains(string(r.Body), "slow-model") {
		if g.healthy {
			return nil, &HTTPError{400, []byte("maximum context length is 131072")}
		}
		return nil, context.DeadlineExceeded
	}
	return nil, &HTTPError{400, []byte("no window stated")}
}

// probeMustNotRun fails the test if the sizing pass reaches a probe.
type probeMustNotRun struct{ t *testing.T }

func (p probeMustNotRun) Open(context.Context, Request, time.Duration) ([]byte, error) {
	p.t.Fatal("a sized or recently missed model was asked again")
	return nil, nil
}

// GH-775: a probe that died on its own deadline was never answered for, so it
// must not become a dated miss — even though the launch's context is alive and
// the save runs. A model the gateway answered "no size" for keeps its miss.
func TestDeadlineLeavesUnprobedModelsForTheNextLaunchIssue775(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key={{SECRET_q7t2w9dxk4}}\n")
	listing := `{"data":[{"id":"slow-model"},{"id":"refused-model"}]}`
	captureStderr(t)

	// First launch: slow-model's validation requests time out while the launch
	// context is still live, so the save runs. No clock: the fake opener reports
	// the probe's own deadline, exactly as sameOriginClient does.
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", timeoutGateway{}); c != 0 {
		t.Fatalf("the timed-out launch exited %d", c)
	}
	_, fields, err := ReadConf(conf)
	if err != nil {
		t.Fatal(err)
	}
	if _, missed := ParseDiscovered(fields).Misses["slow-model"]; missed {
		t.Errorf("the launch recorded a miss for a model whose probe never answered: %v", ParseDiscovered(fields).Misses)
	}
	if _, missed := ParseDiscovered(fields).Misses["refused-model"]; !missed {
		t.Fatalf("the answered-unsizeable model's miss was not recorded: %v", ParseDiscovered(fields).Misses)
	}

	// The next launch is healthy: the timed-out model is sized; the answered
	// one stays out on its dated miss.
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", timeoutGateway{healthy: true}); c != 0 {
		t.Fatalf("the healthy launch exited %d", c)
	}
	w := windowsOf("gw")
	if got := w["slow-model"]; got != 131072 {
		t.Fatalf("the healthy launch did not re-size the timed-out model: %v", w)
	}
	if got, sized := w["refused-model"]; sized {
		t.Fatalf("the answered-unsizeable model was sized %d instead of kept out: %v", got, w)
	}
	// Nothing is left to ask: one size, one recent miss.
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", probeMustNotRun{t}); c != 0 {
		t.Fatalf("the third launch exited %d", c)
	}
	if w := windowsOf("gw"); len(w) != 1 || w["slow-model"] != 131072 {
		t.Fatalf("the recorded state changed on a launch with nothing to size: %v", w)
	}
}

// GH-775: a save whose deadline has passed writes nothing even when the
// profile lock is free. The cancelled probes' zero results are not verdicts.
func TestSaveAfterTheDeadlineWritesNothingIssue775(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\napi_key=k\n")
	before, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	saved, err := SaveDiscoveredCtx(ctx, "gw", map[string]int64{"sized-model": 65536}, profileIdentityForTest("gw"), true,
		nil, map[string]string{"timed-out-model": "2026-11-22"})
	if err != nil {
		t.Fatal(err)
	}
	if saved {
		t.Fatal("a save past its deadline wrote to the profile")
	}
	after, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("a save past its deadline rewrote the conf:\nbefore: %q\nafter:  %q", before, after)
	}
	if _, err := os.Stat(DiscoveredPath(conf)); !os.IsNotExist(err) {
		t.Fatalf("a save past its deadline wrote a discovered record: %v", err)
	}
}

// cancelOnDone cancels its context the first time Done is read, modelling a
// deadline that lands as the free profile lock is being taken. Err still reports
// the cancellation, so a check after the lock sees it.
type cancelOnDone struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelOnDone) Done() <-chan struct{} {
	c.cancel()
	return c.Context.Done()
}

// GH-775: a deadline that lands while the free profile lock is being taken must
// stop the save too. flockCtx can succeed after ctx.Done, and ProfileLockCtx
// used to run the callback anyway, writing the record.
func TestSaveStopsWhenTheDeadlineLandsAtLockAcquisitionIssue775(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\napi_key=k\n")
	before, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	saved, err := SaveDiscoveredCtx(cancelOnDone{ctx, cancel}, "gw", map[string]int64{"sized-model": 65536},
		profileIdentityForTest("gw"), true, nil, map[string]string{"timed-out-model": "2026-11-22"})
	if err != nil {
		t.Fatal(err)
	}
	if saved {
		t.Fatal("a save whose deadline landed at lock acquisition wrote to the profile")
	}
	after, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("a save whose deadline landed at lock acquisition rewrote the conf:\nbefore: %q\nafter:  %q", before, after)
	}
	if _, err := os.Stat(DiscoveredPath(conf)); !os.IsNotExist(err) {
		t.Fatalf("a save whose deadline landed at lock acquisition wrote a discovered record: %v", err)
	}
}

// GH-775: a saved miss must cite an answer. The collection loop receives one
// result whose lookup the deadline cancelled (no value, no answer) and one the
// probe answered "no size" for. Only the answered result may become a miss.
func TestASavedMissMustCiteAnAnswerIssue775(t *testing.T) {
	today := "2026-11-22"
	values, sources, missed := collectSizes([]sized{
		{model: "timed-out-model"},               // cancelled: no verdict
		{model: "refused-model", answered: true}, // the probe answered "no size"
	}, today)
	if len(missed) != 1 || missed["refused-model"] != today {
		t.Fatalf("a timeout was recorded as a verdict: misses %v, want only refused-model", missed)
	}
	if _, ok := missed["timed-out-model"]; ok {
		t.Fatalf("a timeout was recorded as a verdict: misses %v", missed)
	}
	if len(values) != 0 || len(sources) != 0 {
		t.Fatalf("a cancelled lookup produced a value: values %v, sources %v", values, sources)
	}
}

func TestDiscoveryReporting(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=k\n")
	stubs(t, okEnv,
		func(string) ([]string, map[string]int64, []obj, error) {
			return []string{"known", "gpt-5.6-sol"}, map[string]int64{"known": 922000}, nil, nil
		})

	var out bytes.Buffer
	errw := captureStderr(t)
	code := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions()).Finish(context.Background(), false, &out, errw)
	// GH-371: an unsized model is reported in the profile's group, and a run that
	// sized something keeps its old exit status when one stayed unsized. A
	// lookup that breaks is exit 1 too, and is not passed off as a result, as
	// the not-on-this-route run below shows.
	if code != 1 || !strings.Contains(errw.String(), "gw: looked for context window sizes for 1 model and found none:") ||
		!strings.Contains(errw.String(), "ccmorph models context gw gpt-5.6-sol <tokens>") ||
		strings.Contains(out.String(), "matches discovery") {
		t.Fatal(code, errw.String())
	}
	out.Reset()
	errw.Reset()
	opts := DefaultOptions()
	opts.Only = make(map[string]bool)
	opts.Only["not-on-this-route"] = true
	code = ProbeAll(context.Background(), []string{"gw"}, opts).Finish(context.Background(), false, &out, errw)
	if code != 1 || !strings.Contains(errw.String(), "gw: 'not-on-this-route' is not on this route") ||
		strings.Contains(errw.String(), "The profile still works") {
		t.Fatal(code, errw.String())
	}
	out.Reset()
	errw.Reset()
	// The run above saved its sizes; a --check compares against what is stored
	// (GH-485: the baseline is the run's own read of the profile), so clear the
	// sidecar to give this run a drift to report.
	os.Remove(DiscoveredPath(filepath.Join(dir, "gw.conf")))
	code = ProbeAll(context.Background(), []string{"gw"}, DefaultOptions()).Finish(context.Background(), true, &out, errw)
	if code != 2 || out.String() != "DRIFT gw:known: None -> 922000\n" { // drift wins over the unresolved exit
		t.Fatal(code, out.String())
	}
}

// GH-371: --check saves nothing, so Commit never speaks for it. A check that
// found sizes and no change must still name the profile and say what it found,
// rather than leave stderr empty under an anonymous stdout line.
func TestCheckSaysWhatItFoundWhenNothingChanged(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\napi_key=k\n")
	// The stored sizes are real: the run reads the profile and takes its
	// baseline from that read (GH-485), so they live on disk, not in a stub.
	_, fields, _ := ReadConf(conf)
	route := RouteFingerprint(fields)
	put(t, DiscoveredPath(conf), "{\"route\":\""+route+"\",\"models\":{\"a\":1000,\"b\":2000}}\n")
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"a", "b"}, map[string]int64{"a": 1000, "b": 2000}, nil, nil
	})
	var out bytes.Buffer
	errw := captureStderr(t)
	if code := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions()).Finish(context.Background(), true, &out, errw); code != 0 {
		t.Fatalf("exit %d\n%s", code, errw.String())
	}
	if out.String() != "No context-limit changes found.\n" {
		t.Errorf("stdout = %q", out.String())
	}
	if errw.String() != "gw: found context window sizes for 2 models; no changes.\n" {
		t.Errorf("stderr = %q", errw.String())
	}
}

// GH-485: the production probe pins identities, so each profile's baseline and
// fields come from the one read that pins it; the whole-set sweeps before and
// inside the loop never run on that path, and the selection's read is the same
// one the loop reuses: a run reads each routed conf exactly once.
func TestTheProductionProbeSkipsTheBaselineSweepIssue485(t *testing.T) {
	dir := state(t)
	for _, name := range []string{"gw", "other"} {
		put(t, filepath.Join(dir, name+".conf"), "type=apikey\napi_key=k\n")
	}
	// No model carries a size, so the run reports and writes nothing: the only
	// conf reads left are the probing ones this test counts.
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return nil, nil, nil, nil
	})

	reads := map[string]int{}
	ox := textOf
	t.Cleanup(func() { textOf = ox })
	textOf = func(b []byte, path string) (string, error) {
		reads[path]++
		return ox(b, path)
	}
	var out bytes.Buffer
	errw := captureStderr(t)
	if code := ProbeAll(context.Background(), nil, DefaultOptions()).Finish(context.Background(), false, &out, errw); code != 0 {
		t.Fatalf("exit %d\n%s", code, errw.String())
	}

	for _, name := range []string{"gw", "other"} {
		if n := reads[filepath.Join(dir, name+".conf")]; n != 1 {
			t.Fatalf("the production run read %s's conf %d time(s)", name, n)
		}
	}
}

// GH-522: the entry sweep takes both prior maps from one walk of the confs.
// The values and the tags used to be two folds invoked back-to-back, so every
// conf was read and parsed twice — the double walk the pinned path exists to
// avoid (the production probe pins identities and skips this sweep; GH-485).
// The listing fails, so the loop never reaches its own fields read: the only
// conf reads left are the sweep's.
func TestTheEntrySweepWalksEachConfOnceIssue522(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=k\n")
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return nil, nil, nil, errors.New("gateway unreachable")
	})
	conf := filepath.Join(dir, "gw.conf")
	reads := 0
	ox := textOf
	t.Cleanup(func() { textOf = ox })
	textOf = func(b []byte, path string) (string, error) {
		if path == conf {
			reads++
		}
		return ox(b, path)
	}
	captureStderr(t)
	ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	if reads != 1 {
		t.Fatalf("the entry sweep read the conf %d time(s)", reads)
	}
}

// GH-539: the entry sweep parses each conf's sidecar once. The walk took its
// two maps from DiscoveredValues and DiscoveredSources, each of which re-runs
// discoveredDoc — parsing the sidecar JSON and checking its route twice over
// the one read the walk's doc promises (#522 closed the read; this closes the
// parse). The conf carries a route-bound sidecar so there is a parse to count.
func TestTheEntrySweepParsesEachSidecarOnceIssue539(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key=canary\nexcluded_models=hidden-new\n\n")
	_, fields, _ := ReadConf(conf)
	route := RouteFingerprint(fields)
	f, _ := os.OpenFile(conf, os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintf(f, `context_discovered={"route":%q,"models":{"known-model":123456},"sources":{"known-model":{"source":"listing"}}}`+"\n", route)
	f.Close()
	parses := 0
	od := discoveredDoc
	t.Cleanup(func() { discoveredDoc = od })
	discoveredDoc = func(fields map[string]string) obj {
		parses++
		return od(fields)
	}
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) { return []string{"known-model"}, nil, nil, nil })
	r := ProbeAll(context.Background(), []string{"gw"}, DefaultOptions())
	values, tags := r.Baseline, r.Sources
	if parses != 1 {
		t.Fatalf("the entry sweep parsed the sidecar %d time(s)", parses)
	}
	if values["gw:known-model"] != 123456 || tags["gw:known-model"]["source"] != "listing" {
		t.Fatalf("the sweep's maps lost the sidecar's entry: %v %v", values, tags)
	}
}

// GH-561: the save parses the sidecar once. SaveDiscoveredCtx took its merge
// tables from DiscoveredValues, DiscoveredSources and DiscoveredMisses, each of
// which re-runs discoveredDoc — three parses of the one record the save itself
// read (#539 closed the sweep's parse; this closes the save's). The conf
// carries a route-bound record with all three tables so each wrapper has a
// parse to double.
func TestTheSaveParsesTheSidecarOnceIssue561(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key=canary\nexcluded_models=hidden-new\n\n")
	_, fields, _ := ReadConf(conf)
	route := RouteFingerprint(fields)
	f, _ := os.OpenFile(conf, os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintf(f, `context_discovered={"route":%q,"models":{"known-model":123456},"sources":{"known-model":{"source":"listing"}},"misses":{"missed-model":"2026-01-01"}}`+"\n", route)
	f.Close()
	parses := 0
	od := discoveredDoc
	t.Cleanup(func() { discoveredDoc = od })
	discoveredDoc = func(fields map[string]string) obj {
		parses++
		return od(fields)
	}
	v := map[string]int64{"fresh-model": 200000}
	SaveDiscoveredCtx(context.Background(), "gw", v, profileIdentityForTest("gw"), true, nil, map[string]string{"missed-model": "2026-01-02"})
	if parses != 1 {
		t.Fatalf("the save parsed the sidecar %d time(s)", parses)
	}
	_, after, _ := ReadConf(conf)
	if d := ParseDiscovered(after); d.Values["fresh-model"] != 200000 || d.Values["known-model"] != 123456 ||
		d.Sources["known-model"]["source"] != "listing" || d.Misses["missed-model"] != "2026-01-02" {
		t.Fatalf("the save's merge lost the record's entries: %+v", d)
	}
}

// #449 (from #371): a --check run's per-profile result is the found/would-change
// line. A note about one model — here a failed listing — must not stand
// in for it: the run that found sizes still says how many would change.
func TestCheckSummaryPrintsBesideANote(t *testing.T) {
	notes := []Note{{Profile: "gw", Subject: "unlisted-model", Reason: "probe failed: connection refused"}}
	var b bytes.Buffer
	reportProfiles(&b, []string{"gw"}, notes, map[string]int{"gw": 3}, map[string]int{"gw": 1})
	s := b.String()
	if !strings.Contains(s, "probe failed: connection refused") {
		t.Fatalf("the note must still print:\n%s", s)
	}
	if !strings.Contains(s, "gw: found context window sizes for 3 models; 1 would change.") {
		t.Fatalf("a note must not hide the check's result:\n%s", s)
	}

	// The save path's summary is Commit's to print, note or no note: the report
	// must not say it twice.
	b.Reset()
	reportProfiles(&b, []string{"gw"}, notes, map[string]int{"gw": 3}, nil)
	if strings.Contains(b.String(), "found context window sizes") {
		t.Fatalf("the save path must not repeat Commit's summary:\n%s", b.String())
	}
}

func TestReportUnresolvedNamesTheManualOverride(t *testing.T) {
	var b bytes.Buffer
	ReportUnresolved(&b, "gateway", []string{"deepseek-v4.1-flash"})
	s := b.String()
	if !strings.Contains(s, "ccmorph models context gateway deepseek-v4.1-flash") || !strings.Contains(s, "200,000") {
		t.Fatal(s)
	}
	b.Reset()
	ReportUnresolved(&b, "gw", []string{"a", "b"})
	if !strings.Contains(b.String(), "2 models") || !strings.Contains(b.String(), "ccmorph models context gw <model> <tokens>") {
		t.Fatal(b.String())
	}
}

// GH-371: the issue's case. A gateway lists models and publishes no sizes, and
// nothing else knows them. That is a result — the profile still works at the
// default — and the run must say what it looked for, name the models, and give
// both fixes in the order a reader should try them.
func TestProbeSaysWhatItLookedForWhenNoSizeIsPublished(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "work.conf"), "type=apikey\napi_key=k\n")
	stubs(t, func(p string) (map[string]string, error) {
		if p == "nokey" {
			return map[string]string{"ANTHROPIC_BASE_URL": "http://x"}, nil
		}
		return okEnv(p)
	}, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"alpha-haiku-1", "alpha-opus-1", "alpha-sonnet-1"}, nil, nil, nil
	})

	var out bytes.Buffer
	errw := captureStderr(t)
	code := ProbeAll(context.Background(), []string{"work"}, DefaultOptions()).Finish(context.Background(), false, &out, errw)
	if code != 0 {
		t.Fatalf("exit %d, want 0 (an unsized model is not a failure):\n%s", code, errw.String())
	}
	want := "work: looked for context window sizes for 3 models and found none:\n" +
		"  alpha-haiku-1, alpha-opus-1, alpha-sonnet-1\n"
	if !strings.HasPrefix(errw.String(), want) {
		t.Fatalf("stderr starts:\n%s\nwant:\n%s", errw.String(), want)
	}
	s := errw.String()
	for _, needle := range []string{
		"The profile still works",
		"200,000",
		"ccmorph models context work <model> <tokens>",
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("missing %q:\n%s", needle, s)
		}
	}

	if strings.Contains(s, "Nothing discovered") || out.Len() != 0 {
		t.Errorf("old wording or stdout output:\nstdout %q\nstderr %s", out.String(), s)
	}

	// A lookup that broke is still a failure, and still names its profile.
	put(t, filepath.Join(dir, "nokey.conf"), "type=apikey\n")
	out.Reset()
	errw.Reset()
	if code := ProbeAll(context.Background(), []string{"nokey"}, DefaultOptions()).Finish(context.Background(), false, &out, errw); code != 1 ||
		!strings.Contains(errw.String(), "nokey: profile has no api key, skipped") {
		t.Fatalf("a run with no key: exit %d\n%s", code, errw.String())
	}
}

// GH-371: every profile's result has one shape — the profile's name, then what
// the run found about context window sizes — whether it saved sizes or found
// none, and whether it runs once or twice.
func TestProbeReportsEveryProfileInOneShape(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gamma.conf"), "type=apikey\napi_key=k\n")
	put(t, filepath.Join(dir, "work.conf"), "type=apikey\napi_key=k\n")
	stubs(t, func(p string) (map[string]string, error) {
		return map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "http://" + p}, nil
	}, func(base string) ([]string, map[string]int64, []obj, error) {
		if base == "http://gamma" {
			return []string{"g1", "g2", "g3"}, map[string]int64{"g1": 1000, "g2": 2000, "g3": 3000}, nil, nil
		}
		return []string{"alpha-haiku-1", "alpha-opus-1", "alpha-sonnet-1"}, nil, nil, nil
	})
	var out bytes.Buffer
	errw := captureStderr(t)
	// gamma was sized, so the run keeps the old exit while work stays unsized.
	if code := ProbeAll(context.Background(), nil, DefaultOptions()).Finish(context.Background(), false, &out, errw); code != 1 {
		t.Fatalf("sweep: exit %d\n%s", code, errw.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(errw.String()), "\n") {
		if line != "" && !strings.HasPrefix(line, " ") &&
			!strings.HasPrefix(line, "gamma: ") && !strings.HasPrefix(line, "work: ") {
			t.Errorf("result line does not start with its profile: %q", line)
		}
	}
	if !strings.Contains(errw.String(), "gamma: found context window sizes for 3 models; 3 saved for new sessions:") {
		t.Errorf("first run does not say what it saved:\n%s", errw.String())
	}
	if !strings.Contains(errw.String(), "work: looked for context window sizes for 3 models and found none:") {
		t.Errorf("first run does not say what it looked for:\n%s", errw.String())
	}
	out.Reset()
	errw.Reset()
	if code := ProbeAll(context.Background(), nil, DefaultOptions()).Finish(context.Background(), false, &out, errw); code != 1 {
		t.Fatalf("second sweep: exit %d\n%s", code, errw.String())
	}
	if !strings.Contains(errw.String(), "gamma: found context window sizes for 3 models; all were already saved.") {
		t.Errorf("second run does not say the sizes were already saved:\n%s", errw.String())
	}
}

// GH-449: a wrapped line is as wide as the terminal shows it, not as many
// runes as it holds. Ten four-rune CJK words are 49 runes but 89 cells, and
// the rune count kept all ten on one line twice the terminal's width.
func TestWrapLineCountsDisplayCells(t *testing.T) {
	word := "中中中中" // four runes, eight cells
	var b bytes.Buffer
	wrapLine(&b, strings.TrimSpace(strings.Repeat(word+" ", 10)), "", "  ")
	want := strings.TrimRight(strings.Repeat(word+" ", 9), " ") + "\n  " + word + "\n"
	if b.String() != want {
		t.Fatalf("wrapLine put the words on the wrong lines:\ngot  %q\nwant %q", b.String(), want)
	}
}

// GH-449: the report's columns are display cells. pad gave a two-rune CJK
// model id six cells of padding as if it were six wide, so the size column of
// the next row sat four cells to the left.
func TestProbeReportColumnsCountDisplayCells(t *testing.T) {
	if got, want := pad("模型", 6), "模型  "; got != want {
		t.Fatalf("pad(%q, 6) = %q, want %q (two runes, four cells)", "模型", got, want)
	}
}

// GH-371: a long profile name and long model ids still fit a 80-column
// terminal: no line is wider, no id is split, and no line is a lone bracket.
func TestProbeOutputFitsEightyColumns(t *testing.T) {
	dir := state(t)
	profile := "a_profile_with_a_rather_long_name"
	put(t, filepath.Join(dir, profile+".conf"), "type=apikey\napi_key=k\n")
	ids := []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)}
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return append(append([]string{}, ids...), "sized-model"), map[string]int64{"sized-model": 1000}, nil, nil
	})

	var out bytes.Buffer
	errw := captureStderr(t)
	// One model was sized, so the run keeps the old exit; its output is what
	// this test is about.
	if code := ProbeAll(context.Background(), []string{profile}, DefaultOptions()).Finish(context.Background(), false, &out, errw); code != 1 {
		t.Fatalf("exit %d\n%s", code, errw.String())
	}
	s := errw.String()
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if n := len([]rune(line)); n > 80 {
			t.Errorf("line of %d cells: %q", n, line)
		}
		if strings.TrimSpace(line) == ")" || strings.Count(line, "(") != strings.Count(line, ")") {
			t.Errorf("line splits a bracket: %q", line)
		}
	}
	for _, id := range ids {
		if !strings.Contains(s, id) {
			t.Errorf("model id %q is missing or was split:\n%s", id, s)
		}
	}
	if !strings.Contains(s, "<model>") {
		t.Errorf("a command names a model it could not fit whole:\n%s", s)
	}
}

// GH-371: a note names the profile it belongs to and says whether the lookup
// failed, so the report can group it and the exit code can tell an unsized
// model (a result) from a broken lookup (a failure).
func TestNotesNameTheirProfileAndWhetherTheyFailed(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "nokey.conf"), "type=apikey\n")
	put(t, filepath.Join(dir, "work.conf"), "type=apikey\napi_key=k\n")
	stubs(t, func(p string) (map[string]string, error) {
		if p == "nokey" {
			return map[string]string{"ANTHROPIC_BASE_URL": "http://x"}, nil
		}
		return okEnv(p)
	}, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"mystery"}, nil, nil, nil
	})

	r := ProbeAll(context.Background(), []string{"nokey", "work"}, DefaultOptions())
	var noKey, unresolved *Note
	for i := range r.Notes {
		switch {
		case r.Notes[i].Reason == "profile has no api key, skipped":
			noKey = &r.Notes[i]
		case r.Notes[i].Reason == Unresolved:
			unresolved = &r.Notes[i]
		}
	}
	if noKey == nil || noKey.Profile != "nokey" || !noKey.Failed {
		t.Errorf("no-key note = %+v, want profile nokey, failed", noKey)
	}
	if unresolved == nil || unresolved.Profile != "work" || unresolved.Failed {
		t.Errorf("unresolved note = %+v, want profile work, not failed", unresolved)
	}
}

func TestDifflibMatchesPython(t *testing.T) {
	// Values from difflib.get_close_matches(word, possibilities, n=1) under Python 3.
	for _, tc := range []struct {
		word   string
		models []string
		want   string
	}{
		{"opus-5-5", []string{"claude-opus-5-5", "gpt-5"}, "claude-opus-5-5"},
		{"gpt5", []string{"gpt-5", "gpt-6"}, "gpt-5"},
		{"abcd", []string{"abce", "abcf"}, "abcf"}, // equal ratios: the larger string wins, as in Python
		{"zzz", []string{"gpt-5"}, ""},
		{"kimi-k2", []string{"kimi-k2.5", "glm-5"}, "kimi-k2.5"},
	} {
		if got := ClosestMatch(tc.word, tc.models); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.word, got, tc.want)
		}
	}
}

func TestFormatting(t *testing.T) {
	// #562: the negative half the cli spelling of the rule dropped (-,123) —
	// no count a caller prints is negative today, but the one helper every
	// count goes through keeps the minus before the digits.
	if got := Commas(-1234567); got != "-1,234,567" {
		t.Fatalf("a negative count keeps its minus before the digits: %s", got)
	}
	// The int64 boundary: the minus cannot be negated out of the value
	// (-MinInt64 overflows), so it is split off the formatted string; a
	// negation instead prints it twice (--9,223,372,036,854,775,808).
	if got := Commas(math.MinInt64); got != "-9,223,372,036,854,775,808" {
		t.Fatalf("the int64 boundary keeps one minus before its groups: %s", got)
	}
	if Commas(1234567) != "1,234,567" || Commas(12) != "12" || gFormat(30) != "30" || gFormat(0.2) != "0.2" {
		t.Fatal(Commas(1234567), gFormat(30))
	}
}

var _ = io.Discard

// Ported from tests/profile_context_lifecycle_test.py (ProfileDiscoveryLifecycle).
func TestManualOverrideNeverBecomesDiscoveredData(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "gw.conf"), "type=apikey\napi_key=canary\ncontext_window.manual=333333\n")
	stubs(t, okEnv, func(string) ([]string, map[string]int64, []obj, error) {
		return []string{"manual"}, map[string]int64{}, nil, nil
	})

	captureStderr(t)
	o := DefaultOptions()
	o.Only = map[string]bool{"manual": true}
	r := ProbeAll(context.Background(), []string{"gw"}, o)
	if _, ok := vals(r)["gw:manual"]; ok {
		t.Fatal("manual model became discovered data")
	}
	if !hasNote(r, "manual") {
		t.Fatal(r.Notes)
	}
}

// Check the offline catalogue snapshot shape and the shipped
// model sources against their data contracts.
func TestShippedDataFilesFollowTheirContracts(t *testing.T) {
	read := func(name string) obj {
		b, err := os.ReadFile(filepath.Join("..", "share", name))
		if err != nil {
			t.Fatal(err)
		}
		return parse(t, string(b))
	}
	cat := read("model-catalogue.json")
	if s, _ := cat["source"]; s != "https://models.dev/models.json" {
		t.Fatal(s)
	}
	if s, _ := cat["retrieved"]; s == nil || s == "" {
		t.Fatal("no retrieved date")
	}
	if l, _ := cat["license"]; !strings.Contains(fmt.Sprint(l), "Copyright (c) 2025 models.dev") {
		t.Fatal(l)
	}
	models := cat["models"]
	rows, ok := models.(obj)
	if !ok || len(rows) == 0 {
		t.Fatal("no models")
	}
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		v := rows[id]
		for k := range v.(obj) {
			if k != "id" && k != "family" && k != "limit" {
				t.Fatalf("%s carries %q", id, k)
			}
		}
	}
	srcs := read("window-sources.json")["sources"]
	list, ok := srcs.([]any)
	if !ok || len(list) == 0 {
		t.Fatal("no sources")
	}
	for _, s := range list {
		o := s.(obj)
		for _, k := range []string{"name", "owned_by", "url", "rows", "id", "window"} {
			if _, ok := o[k]; !ok {
				t.Fatalf("source lacks %q", k)
			}
		}
		if u, _ := o["url"]; !strings.HasPrefix(fmt.Sprint(u), "https://") {
			t.Fatal(u)
		}
	}
}

// The OpenRouter listing publishes context windows for chat models only.
func TestOpenRouterListingPublishesWindowsAndDropsNonChatModels(t *testing.T) {
	state(t)
	fixture, err := os.ReadFile(filepath.Join("..", "tests", "fixtures", "openrouter-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{reply: func(Request) ([]byte, error) { return fixture, nil }}
	ids, sizes, _, err := ListModels(context.Background(), "http://local", "k", time.Second, f)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"anthropic/claude-sonnet-4": 1000000, "openai/gpt-5": 400000, "meta-llama/llama-4-maverick": 900000}
	if len(ids) != len(want) || len(sizes) != len(want) {
		t.Fatal(ids)
	}
	for _, id := range ids {
		if g, _ := sizes[id]; g != want[id] {
			t.Errorf("%s: %d want %d", id, g, want[id])
		}
	}
}

// shippedSources installs the real share/window-sources.json, as the Python tests read it.
func shippedSources(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "share", "window-sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(probeShareDir(), "window-sources.json"), string(b))
}

func codexListing() string {
	return `{"data":[{"id":"gpt-6-sol","owned_by":"openai","context_length":272000}]}`
}

// Ported from launch_new_models_test.py: test_unreachable_source_leaves_the_model_for_the_next_launch.
func TestUnreachableSourceLeavesTheModelForTheNextLaunch(t *testing.T) {
	dir := state(t)
	shippedSources(t)
	put(t, filepath.Join(dir, "codex.conf"), "type=provider\nprovider=codex\nwindow_sources=codex\n")
	if c := SizeListing(context.Background(), stderr, "codex", codexListing(), "http://127.0.0.1:1", "k", nil); c != 0 {
		t.Fatal(c)
	}
	_, fields, _ := ReadConf(filepath.Join(dir, "codex.conf"))
	if w := windowsOf("codex"); len(w) != 0 || len(ParseDiscovered(fields).Misses) != 0 {
		t.Fatal("a bare declaration was stored while the source was down")
	}
}

// Ported from launch_new_models_test.py: test_unreachable_source_is_fetched_once_per_retry_window.
func TestUnreachableSourceIsFetchedOncePerRetryWindow(t *testing.T) {
	dir := state(t)
	shippedSources(t)
	put(t, filepath.Join(dir, "codex.conf"), "type=provider\nprovider=codex\nwindow_sources=codex\n")
	var urls []string
	fetchJSONDict = func(ctx context.Context, url string, timeout time.Duration) obj {
		urls = append(urls, url)
		return obj{}
	}
	oldV := validationWindowFn
	t.Cleanup(func() { validationWindowFn = oldV })
	validationWindowFn = func(context.Context, string, string, string, Opener, time.Duration) (int64, bool) {
		t.Fatal("quota spent")
		return 0, true
	}
	SizeListing(context.Background(), stderr, "codex", codexListing(), "http://127.0.0.1:1", "k", nil)
	SizeListing(context.Background(), stderr, "codex", codexListing(), "http://127.0.0.1:1", "k", nil)
	n := 0
	for _, u := range urls {
		if strings.Contains(u, "codex_client_models") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("source fetched %d times: %v", n, urls)
	}
	if len(windowsOf("codex")) != 0 {
		t.Fatal("window stored")
	}
}

// Ported from launch_new_models_test.py: test_provider_bridge_is_never_validated_with_a_request.
func TestProviderBridgeIsNeverValidatedWithARequest(t *testing.T) {
	dir := state(t)
	put(t, filepath.Join(dir, "codex.conf"), "type=provider\nprovider=codex\n")
	oldV := validationWindowFn
	t.Cleanup(func() { validationWindowFn = oldV })
	validationCalls := 0
	validationWindowFn = func(context.Context, string, string, string, Opener, time.Duration) (int64, bool) {
		validationCalls++
		t.Fatal("quota spent")
		return 0, true
	}
	if c := SizeListing(context.Background(), stderr, "codex", `{"data":[{"id":"gpt-unknown","owned_by":"openai"}]}`, "http://127.0.0.1:1", "k", nil); c != 0 {
		t.Fatal(c)
	}
	if validationCalls != 0 {
		t.Fatalf("the provider bridge was validated %d time(s)", validationCalls)
	}
	// The listing must have been read: the unknown model became a recorded
	// miss. A SizeListing that skipped the body would satisfy the checks above
	// without ever reaching the decision not to validate.
	_, fields, err := ReadConf(filepath.Join(dir, "codex.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if _, missed := ParseDiscovered(fields).Misses["gpt-unknown"]; !missed {
		t.Fatalf("the provider listing was not processed: misses %v", ParseDiscovered(fields).Misses)
	}
}

// Ported from tests/product_defaults_test.py: the catalogue URLs are fixed.
func TestCatalogueURLsAreFixed(t *testing.T) {
	if modelsdev.URL != "https://models.dev/api.json" || canonicalCatalogueURL != "https://models.dev/models.json" {
		t.Fatal(modelsdev.URL, canonicalCatalogueURL)
	}
}

// GH-775: a reply that defers the request (a timeout, a rate limit, an
// overloaded upstream) states nothing about the model, so it is not a verdict.
func TestRetryLaterReplyIsNotAVerdictIssue775(t *testing.T) {
	ctx := context.Background()
	always := func(code int, body string) Opener {
		return &fake{reply: func(Request) ([]byte, error) { return nil, httpErr(code, body) }}
	}
	for _, code := range []int{408, 429, 502, 503, 504} {
		if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", always(code, "try again later"), time.Second); got != 0 || answered {
			t.Errorf("HTTP %d was recorded as a verdict: window %d answered %v", code, got, answered)
		}
	}
	for _, code := range []int{400, 404, 500} {
		if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", always(code, "no window stated"), time.Second); got != 0 || !answered {
			t.Errorf("HTTP %d is a verdict: window %d answered %v", code, got, answered)
		}
	}
	if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", always(503, "maximum context length is 131072"), time.Second); got != 131072 || !answered {
		t.Errorf("a retry-later reply that states the window must still size the model: window %d answered %v", got, answered)
	}
	replies := []error{httpErr(429, "slow down"), httpErr(400, "no window stated")}
	mixed := &fake{reply: func(Request) ([]byte, error) { e := replies[0]; replies = replies[1:]; return nil, e }}
	if got, answered := ValidationWindow(ctx, "https://gw", "k", "m", mixed, time.Second); got != 0 || !answered {
		t.Errorf("a 429 then a 400 naming no window is a verdict: window %d answered %v", got, answered)
	}
}

// busyGateway rate-limits slow-model until it is healthy; refused-model is
// always answered with no window stated. A 429 defers the request: it is not a
// verdict.
type busyGateway struct{ healthy bool }

func (g busyGateway) Open(_ context.Context, r Request, _ time.Duration) ([]byte, error) {
	if strings.Contains(string(r.Body), "slow-model") {
		if g.healthy {
			return nil, &HTTPError{400, []byte("maximum context length is 131072")}
		}
		return nil, &HTTPError{429, []byte("rate limited")}
	}
	return nil, &HTTPError{400, []byte("no window stated")}
}

// GH-775: a launch whose probe was only rate-limited records no miss for that
// model, so the next healthy launch sizes it; the answered model keeps its miss.
func TestRateLimitedProbeLeavesTheModelForTheNextLaunchIssue775(t *testing.T) {
	dir := state(t)
	conf := filepath.Join(dir, "gw.conf")
	put(t, conf, "type=apikey\nbase_url=https://gw.invalid\napi_key=k\n")
	listing := `{"data":[{"id":"slow-model"},{"id":"refused-model"}]}`
	captureStderr(t)

	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", busyGateway{}); c != 0 {
		t.Fatalf("the rate-limited launch exited %d", c)
	}
	_, fields, err := ReadConf(conf)
	if err != nil {
		t.Fatal(err)
	}
	if _, missed := ParseDiscovered(fields).Misses["slow-model"]; missed {
		t.Errorf("the launch recorded a miss for a model whose probe never answered: %v", ParseDiscovered(fields).Misses)
	}
	if _, missed := ParseDiscovered(fields).Misses["refused-model"]; !missed {
		t.Fatalf("the answered-unsizeable model's miss was not recorded: %v", ParseDiscovered(fields).Misses)
	}

	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", busyGateway{healthy: true}); c != 0 {
		t.Fatalf("the healthy launch exited %d", c)
	}
	w := windowsOf("gw")
	if got := w["slow-model"]; got != 131072 {
		t.Fatalf("the healthy launch did not re-size the rate-limited model: %v", w)
	}
	if got, sized := w["refused-model"]; sized {
		t.Fatalf("the answered-unsizeable model was sized %d instead of kept out: %v", got, w)
	}
	if c := SizeListing(context.Background(), stderr, "gw", listing, "https://gw.invalid", "canary", probeMustNotRun{t}); c != 0 {
		t.Fatalf("the third launch exited %d", c)
	}
	if w := windowsOf("gw"); len(w) != 1 || w["slow-model"] != 131072 {
		t.Fatalf("the recorded state changed on a launch with nothing to size: %v", w)
	}
}
