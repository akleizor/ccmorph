package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/paths"
)

func fakeChatGateway(t *testing.T, models []string, wantKey string, onListing ...func(*http.Request)) *httptest.Server {
	t.Helper()
	return fakeChatGatewayResponseID(t, "chatcmpl-test", models, wantKey, onListing...)
}

// fakeChatGatewayResponseID is fakeChatGateway with the completion id chosen by
// the caller: a test that must find its own row in a usage store the package
// shares needs an id no other test writes (GH-2181).
func fakeChatGatewayResponseID(t *testing.T, responseID string, models []string, wantKey string, onListing ...func(*http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		apiKey := r.Header.Get("X-Api-Key")
		if apiKey != wantKey && auth != "Bearer "+wantKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			for _, hook := range onListing {
				hook(r)
			}
			data := make([]map[string]any, 0, len(models))
			for _, m := range models {
				data = append(data, map[string]any{
					"id":                  m,
					"object":              "model",
					"supported_endpoints": []string{"/v1/chat/completions"},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			model, _ := body["model"].(string)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      responseID,
				"object":  "chat.completion",
				"model":   model,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "hi from " + model}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
		}
	}))
}

func TestStartInstanceTranslatedInProcessAndDynamicEnsureModel(t *testing.T) {
	var listings atomic.Int32
	srv := fakeChatGateway(t, []string{"model-a", "model-b"}, "sk-inproc", func(*http.Request) { listings.Add(1) })
	defer srv.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=sk-inproc\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	inst, err := StartInstance(t.Context(), InstanceOptions{
		Profile:     "gw",
		Model:       "model-a",
		StateDir:    state,
		ProfileDirs: profiles,
	})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	if inst.translation.handler == nil || inst.Port <= 0 {
		t.Fatalf("expected in-process translator and bound shim port, got tr=%v port=%d", inst.translation.handler != nil, inst.Port)
	}

	call := func(model string) string {
		t.Helper()
		payload := map[string]any{
			"model":      model,
			"max_tokens": 64,
			"messages":   []map[string]any{{"role": "user", "content": "hello"}},
		}
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(inst.Port)+"/v1/messages", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-inproc")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", model, err)
		}
		defer resp.Body.Close()
		var out struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status=%d err=%+v", model, resp.StatusCode, out.Error)
		}
		if len(out.Content) == 0 {
			t.Fatalf("POST %s returned empty content", model)
		}
		return out.Content[0].Text
	}

	if got := call("model-a"); got != "hi from model-a" {
		t.Fatalf("model-a reply = %q, want %q", got, "hi from model-a")
	}
	// Mid-session switch reuses one inventory document for membership and dialect.
	before := listings.Load()
	if got := call("model-b"); got != "hi from model-b" {
		t.Fatalf("model-b reply = %q, want %q", got, "hi from model-b")
	}
	if got := listings.Load() - before; got != 1 {
		t.Fatalf("dynamic ensure fetched /v1/models %d times, want 1", got)
	}
}

func TestStartInstanceConcurrentMultiProfile(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	barrier := func(r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	srv1 := fakeChatGateway(t, []string{"m1"}, "key-one", barrier)
	defer srv1.Close()
	srv2 := fakeChatGateway(t, []string{"m2"}, "key-two", barrier)
	defer srv2.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	_ = os.WriteFile(filepath.Join(state, "p1.conf"), []byte("type=apikey\nbase_url="+srv1.URL+"\napi_key=key-one\n"), 0o600)
	_ = os.WriteFile(filepath.Join(state, "p2.conf"), []byte("type=apikey\nbase_url="+srv2.URL+"\napi_key=key-two\n"), 0o600)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	insts := make([]*Instance, 2)
	for i, tc := range []struct{ prof, model string }{{"p1", "m1"}, {"p2", "m2"}} {
		wg.Add(1)
		go func(idx int, prof, model string) {
			defer wg.Done()
			inst, err := StartInstance(t.Context(), InstanceOptions{
				Profile:     prof,
				Model:       model,
				StateDir:    state,
				ProfileDirs: profiles,
			})
			if err != nil {
				errs <- err
				return
			}
			insts[idx] = inst
		}(i, tc.prof, tc.model)
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			unblock()
			wg.Wait()
			for _, inst := range insts {
				if inst != nil {
					inst.Close()
				}
			}
			t.Fatal("different gateways did not reach classification concurrently")
		}
	}
	unblock()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent StartInstance failed: %v", err)
	}
	for _, inst := range insts {
		defer inst.Close()
		if !inst.Alive() {
			t.Fatalf("instance %s not alive", inst.Profile)
		}
	}
}

func TestInstanceAliveDoesNotBlockDuringEnsureModel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	gw := fakeChatGateway(t, []string{"m-old", "m-new"}, "sk-lock")
	defer gw.Close()
	conf := "type=apikey\nbase_url=" + gw.URL + "\n" + "api_" + "key=sk-lock\nmodel=m-old\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	inst, err := StartInstance(t.Context(), InstanceOptions{Profile: "gw", Model: "m-old", StateDir: state, ProfileDirs: profiles})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	inst.translation.prober = defaultProber()
	inst.translation.prober.inventory = func(context.Context, string, string, *http.Client) ([]any, []string, error) {
		close(entered)
		<-release
		return nil, nil, context.DeadlineExceeded
	}
	done := make(chan error, 1)
	go func() { done <- inst.ensureModel(context.Background(), "m-new") }()
	<-entered

	aliveDone := make(chan bool, 1)
	go func() { aliveDone <- inst.Alive() }()
	select {
	case ok := <-aliveDone:
		if !ok {
			t.Fatal("Alive() returned false while instance was running")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Alive() blocked while ensureModel was in network I/O")
	}
	close(release)
	<-done
}

func itoa(n int) string {
	return json.Number(bytes.TrimSpace(mustMarshalInt(n))).String()
}

func mustMarshalInt(n int) []byte {
	b, _ := json.Marshal(n)
	return b
}

// A failure preparing one profile must not terminate either shared-daemon route.
func TestInstanceClassificationFailureIsolation(t *testing.T) {
	for _, operation := range []string{"start", "guarded-start", "ensure"} {
		for _, failure := range []string{"cached-unusable", "probed-unusable", "lock-required", "lock-empty"} {
			if operation == "ensure" && failure == "lock-empty" {
				continue
			}
			t.Run(operation+"/"+failure, func(t *testing.T) {
				first := fakeChatGateway(t, []string{"good"}, "key-one")
				defer first.Close()
				second := fakeChatGateway(t, []string{"good", "bad"}, "key-two")
				defer second.Close()
				state := t.TempDir()
				profiles := filepath.Join(state, "profiles")
				if err := os.MkdirAll(profiles, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, p := range []struct{ name, base, key string }{{"p1", first.URL, "key-one"}, {"p2", second.URL, "key-two"}} {
					writeFile(t, filepath.Join(state, p.name+".conf"), "type=apikey\nbase_url="+p.base+"\napi_key="+p.key+"\n", 0o600)
				}
				opts := InstanceOptions{Profile: "p1", Model: "good", StateDir: state, ProfileDirs: profiles}
				a, err := StartInstance(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
				opts.Profile = "p2"
				b, err := StartInstance(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()

				cache := cachePath(profiles, second.URL)
				required := "bad"
				var want string
				callCtx := context.Background()
				probe := defaultProber()
				switch failure {
				case "cached-unusable":
					if err := writeCache(cache, second.URL, []Row{{Model: "bad", Dialect: "unusable", Status: 404, Note: "unsupported"}}); err != nil {
						t.Fatal(err)
					}
					want = fmt.Sprintf("model 'bad' is cached as unusable on %s (unsupported); choose another model. Cache: %s", second.URL, cache)
				case "probed-unusable":
					probe.dialectAuto = func(context.Context, string, string, string) (string, string, int) {
						return "unusable", "no metadata", 404
					}
					probe.dialectOf = func(context.Context, string, string, string, bool) (string, string, int) {
						return "unusable", "unsupported", 404
					}
					// ensureModel classifies with the listing it just fetched;
					// an auto pass answers a fresh model from that listing
					// unless it declares nothing. The stand-in listing
					// declares nothing, so the verdict falls to the
					// inference probe the dialectOf stub answers.
					probe.inventory = func(context.Context, string, string, *http.Client) ([]any, []string, error) {
						return []any{map[string]any{"id": "good"}, map[string]any{"id": "bad"}}, []string{"good", "bad"}, nil
					}
					want = fmt.Sprintf("model 'bad' is unusable on %s (unsupported)", second.URL)
				case "lock-required", "lock-empty":
					swap(t, &lockWait, time.Duration(0))
					if err := os.Remove(cache); err != nil {
						t.Fatal(err)
					}
					lock, err := os.OpenFile(cache+".lock", os.O_WRONLY|os.O_CREATE, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					defer lock.Close()
					if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
						t.Fatal(err)
					}
					want = fmt.Sprintf("another classification of %s has held the lock for 0s and 'bad' is still not cached; retry after the active check finishes", second.URL)
					if failure == "lock-empty" {
						required = ""
						want = fmt.Sprintf("another classification of %s has held the lock for 0s and nothing is cached yet; retry after the active check finishes", second.URL)
					}
				}
				if operation != "ensure" {
					if operation == "guarded-start" {
						opts.Budget = &budget.TicketBudget{}
					}
					opts.Model = required
					failed, startErr := startInstance(callCtx, opts, probe)
					if failed != nil {
						failed.Close()
						t.Fatal("failed classification started an instance")
					}
					err = startErr
				} else {
					b.translation.prober = probe
					err = b.ensureModel(callCtx, required)
				}
				if err == nil || err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
				if operation == "guarded-start" {
					var refusal *RefusalError
					if !errors.As(err, &refusal) || !refusal.Refused {
						t.Fatalf("guarded launch error = %T, want RefusalError", err)
					}
				} else {
					var fatal classifyFatalError
					if !errors.As(err, &fatal) {
						t.Fatalf("error = %T, want classifyFatalError", err)
					}
				}
				for _, inst := range []*Instance{a, b} {
					if !inst.Alive() {
						t.Fatalf("profile %s stopped after another classification failed", inst.Profile)
					}
					req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+itoa(inst.Port)+"/v1/models", nil)
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("x-api-key", inst.key)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("profile %s no longer serves: HTTP %d", inst.Profile, resp.StatusCode)
					}
				}
			})
		}
	}
}

// Cancellation covers both discovery and the selected-model inference path.
func TestEnsureModelCancellation(t *testing.T) {
	for _, phase := range []string{"expired", "inventory", "inference"} {
		t.Run(phase, func(t *testing.T) {
			initial := fakeChatGateway(t, []string{"old"}, "key")
			defer initial.Close()
			state := t.TempDir()
			writeFile(t, filepath.Join(state, "gw.conf"), "type=apikey\nbase_url="+initial.URL+"\napi_key=key\n", 0o600)
			inst, err := StartInstance(t.Context(), InstanceOptions{Profile: "gw", Model: "old", StateDir: state, ProfileDirs: filepath.Join(state, "profiles")})
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close()
			if phase == "expired" {
				ctx, cancel := context.WithDeadline(context.Background(), time.Time{})
				defer cancel()
				if err := inst.ensureModel(ctx, "new"); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expired ensure = %v, want DeadlineExceeded", err)
				}
				return
			}
			entered, cancelled := make(chan struct{}), make(chan struct{})
			var enteredOnce, cancelledOnce sync.Once
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if phase == "inference" && r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"data":[{"id":"new"}]}`))
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				enteredOnce.Do(func() { close(entered) })
				<-r.Context().Done()
				cancelledOnce.Do(func() { close(cancelled) })
			}))
			defer func() { upstream.CloseClientConnections(); upstream.Close() }()
			inst.upstream = upstream.URL
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- inst.ensureModel(ctx, "new") }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("probe never reached upstream")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled ensure = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ensure did not return on cancellation")
			}
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("upstream request was not cancelled")
			}
		})
	}
}

// usageRowPath finds a usage row under root whose content contains needle — a
// response id no other test writes, so only this test's own turn can satisfy it.
func usageRowPath(root, needle string) (string, bool) {
	usage := filepath.Join(root, "usage")
	found := ""
	_ = filepath.WalkDir(usage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), needle) {
			found = p
		}
		return nil
	})
	return found, found != ""
}

// GH-2181: the in-process shim behind StartInstance appends its usage rows at
// paths.StateDir() — XDG_STATE_HOME/ccmorph, else ~/.local/state/ccmorph —
// never the InstanceOptions.StateDir and never CCMORPH_STATE_DIR: with the
// variable unset every turn this package served appended its chatcmpl-test
// fixture to the operator's real ledger. TestMain pins the root; this serves
// one real turn through the same path and proves the row lands there, with
// HOME pointed at a temp dir so the fallback root the row would have polluted
// is this test's own — and must stay absent.
func TestStartInstanceTurnKeepsUsageRowsOutOfHomeState(t *testing.T) {
	// The reviewed hole: a nonblank inherited XDG_STATE_HOME was kept as if it
	// were a harness pin, but a live ledger and a scratch override look the
	// same from here. The binary must own its root outright.
	if got, want := paths.StateDir(), filepath.Join(testStateRoot, "ccmorph"); got != want {
		t.Fatalf("GH-2181: this binary does not own its usage root: StateDir()=%s, TestMain pinned %s. An inherited XDG_STATE_HOME cannot be told apart from the operator's live ledger, so TestMain must pin a throwaway root unconditionally", got, want)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := fakeChatGatewayResponseID(t, "gh2181-adapter-row", []string{"model-a"}, "sk-gh2181")
	defer srv.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_" + "key=sk-gh2181\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	inst, err := StartInstance(t.Context(), InstanceOptions{Profile: "gw", Model: "model-a", StateDir: state, ProfileDirs: profiles})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	raw, _ := json.Marshal(map[string]any{
		"model":      "model-a",
		"max_tokens": 64,
		"messages":   []map[string]any{{"role": "user", "content": "gh2181"}},
	})
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(inst.Port)+"/v1/messages", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-gh2181")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "hi from model-a") {
		t.Fatalf("turn: status=%d body=%s", resp.StatusCode, string(body))
	}

	// The row lands after the client has its bytes (server.go: the response is
	// the product, the row is bookkeeping), so wait for the write.
	root := paths.StateDir()
	deadline := time.Now().Add(5 * time.Second)
	rowPath := ""
	for time.Now().Before(deadline) {
		if p, ok := usageRowPath(root, `"gh2181-adapter-row"`); ok {
			rowPath = p
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rowPath == "" {
		t.Fatalf("the served turn's usage row never landed under the pinned state root %s", root)
	}
	if data, _ := os.ReadFile(rowPath); !strings.Contains(string(data), `"profile":"gw"`) {
		t.Fatalf("row %s is not this fixture's gw row: %s", rowPath, data)
	}
	fallback := filepath.Join(home, ".local", "state", "ccmorph")
	if _, err := os.Stat(fallback); !os.IsNotExist(err) {
		t.Fatalf("GH-2181: the turn wrote into the $HOME fallback ledger %s (err=%v)", fallback, err)
	}
}

func TestInstanceTranslatorServeErrorLoggedAndMarksDead(t *testing.T) {
	srv := fakeChatGateway(t, []string{"model-a"}, "sk-trerr")
	defer srv.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_" + "key=sk-trerr\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var logs []string
	inst, err := StartInstance(t.Context(), InstanceOptions{
		Profile:     "gw",
		Model:       "model-a",
		StateDir:    state,
		ProfileDirs: profiles,
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	if !inst.Alive() {
		t.Fatal("instance should be alive after start")
	}
	// Closing the translator listener directly triggers a non-ErrServerClosed error from Serve.
	if err := inst.translation.listener.Close(); err != nil {
		t.Fatalf("trLn.Close: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && inst.Alive() {
		time.Sleep(10 * time.Millisecond)
	}
	if inst.Alive() {
		t.Fatal("instance still Alive() after translator listener failed")
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "translator serve failed for profile gw:") {
		t.Fatalf("expected translator serve error log, got %q", joined)
	}
}

func TestInstanceCloseGracefulShutdownAndBoundedFallback(t *testing.T) {
	t.Run("drains-in-flight", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
				close(entered)
				<-release
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chatcmpl-drain","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"drained"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer gw.Close()

		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		_ = os.MkdirAll(profiles, 0o700)
		writeFile(t, filepath.Join(state, "gw.conf"), "type=apikey\nbase_url="+gw.URL+"\napi_"+"key=sk-drain\n", 0o600)

		inst, err := StartInstance(t.Context(), InstanceOptions{Profile: "gw", Model: "m1", StateDir: state, ProfileDirs: profiles})
		if err != nil {
			t.Fatalf("StartInstance: %v", err)
		}

		reqDone := make(chan int, 1)
		go func() {
			raw := []byte(`{"model":"m1","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
			req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(inst.Port)+"/v1/messages", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", "sk-drain")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				reqDone <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			reqDone <- resp.StatusCode
		}()

		<-entered
		closeDone := make(chan struct{})
		go func() {
			inst.Close()
			close(closeDone)
		}()

		// Give Close() time to enter Shutdown(ctx), then release the upstream response.
		time.Sleep(50 * time.Millisecond)
		close(release)

		select {
		case status := <-reqDone:
			if status != http.StatusOK {
				t.Fatalf("in-flight request status = %d, want 200 (graceful drain)", status)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight request did not finish")
		}
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Instance.Close() did not return after drain")
		}
	})

	t.Run("bounded-timeout-fallback", func(t *testing.T) {
		entered := make(chan struct{})
		unblock := make(chan struct{})
		var enteredOnce sync.Once
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-unblock:
				case <-r.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer func() {
			close(unblock)
			gw.CloseClientConnections()
			gw.Close()
		}()

		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		_ = os.MkdirAll(profiles, 0o700)
		writeFile(t, filepath.Join(state, "gw.conf"), "type=apikey\nbase_url="+gw.URL+"\napi_"+"key=sk-bound\n", 0o600)

		inst, err := StartInstance(t.Context(), InstanceOptions{Profile: "gw", Model: "m1", StateDir: state, ProfileDirs: profiles})
		if err != nil {
			t.Fatalf("StartInstance: %v", err)
		}

		inst.mu.Lock()
		inst.shutdownTimeout = 100 * time.Millisecond
		inst.mu.Unlock()

		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			raw := []byte(`{"model":"m1","max_tokens":8,"messages":[{"role":"user","content":"hang"}]}`)
			req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(inst.Port)+"/v1/messages", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", "sk-bound")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()

		<-entered
		closeDone := make(chan struct{})
		go func() {
			inst.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Instance.Close() hung past bounded shutdown timeout")
		}
		select {
		case <-inst.translation.serveDone:
		default:
			t.Fatal("Instance.Close() returned before translator Serve stopped")
		}
		<-reqDone
	})
}

func audit18InstanceOptions(t *testing.T, upstream string) InstanceOptions {
	t.Helper()
	state := t.TempDir()
	writeFile(t, filepath.Join(state, "gw.conf"), "type="+"apikey\nbase_url="+upstream+"\napi_"+"key=k\n", 0o600)
	return InstanceOptions{Profile: "gw", Model: "known", StateDir: state}
}

func TestInstanceAudit18CloseCancelsAndJoinsEnsureProbe(t *testing.T) {
	gw := fakeChatGateway(t, []string{"known"}, "k")
	defer gw.Close()
	inst, err := StartInstance(t.Context(), audit18InstanceOptions(t, gw.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	entered, canceled, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer cancel()
	inst.translation.prober.inventory = func(probeCtx context.Context, _, _ string, _ *http.Client) ([]any, []string, error) {
		defer close(returned)
		close(entered)
		select {
		case <-probeCtx.Done():
			close(canceled)
			return nil, nil, probeCtx.Err()
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	ensured := make(chan error, 1)
	go func() { ensured <- inst.ensureModel(t.Context(), "new") }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("ensure probe did not start")
	}
	closed := make(chan struct{})
	go func() { inst.Close(); close(closed) }()
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("Close did not cancel and join the probe")
	}
	select {
	case <-returned:
	default:
		t.Fatal("Close returned before the probe finished")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("Close did not cancel the probe context")
	}
	if !inst.ensureMu.TryLock() {
		t.Fatal("Close returned before ensureModel released the probe lock")
	}
	inst.ensureMu.Unlock()
	if err := <-ensured; !errors.Is(err, context.Canceled) {
		t.Fatalf("ensureModel returned %v, want cancellation", err)
	}
}

func TestInstanceAudit18StartupContextCancelsProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer cancel()
	probeCtx, cancelProbe := context.WithCancel(ctx)
	defer cancelProbe()
	entered, canceled := make(chan struct{}), make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-ctx.Done():
		}
	}))
	defer gw.Close()
	opts := audit18InstanceOptions(t, gw.URL)
	started := make(chan error, 1)
	go func() {
		inst, err := StartInstance(probeCtx, opts)
		inst.Close()
		started <- err
	}()
	select {
	case <-entered:
	case err := <-started:
		t.Fatalf("StartInstance returned before probing: %v", err)
	case <-ctx.Done():
		t.Fatal("startup probe did not reach the upstream")
	}
	cancelProbe()
	select {
	case err := <-started:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StartInstance returned %v, want cancellation", err)
		}
	case <-ctx.Done():
		t.Fatal("StartInstance did not return after cancellation")
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("startup probe was not canceled upstream")
	}
}
