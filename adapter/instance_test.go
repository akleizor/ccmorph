package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/akleizor/ccmorph/util"
)

func fakeChatGateway(t *testing.T, models []string, wantKey string, onListing ...func(*http.Request)) *httptest.Server {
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
				"id":      "chatcmpl-test",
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

	inst, err := StartInstance(InstanceOptions{
		Profile:     "gw",
		Model:       "model-a",
		StateDir:    state,
		ProfileDirs: profiles,
	})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	if inst.tr == nil || inst.Port <= 0 {
		t.Fatalf("expected in-process translator and bound shim port, got tr=%v port=%d", inst.tr != nil, inst.Port)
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
			inst, err := StartInstance(InstanceOptions{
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
	prevInv := inventoryFn
	t.Cleanup(func() { inventoryFn = prevInv })

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	gw := fakeChatGateway(t, []string{"m-old", "m-new"}, "sk-lock")
	defer gw.Close()
	conf := "type=apikey\nbase_url=" + gw.URL + "\n" + "api_" + "key=sk-lock\nmodel=m-old\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	inst, err := StartInstance(InstanceOptions{Profile: "gw", Model: "m-old", StateDir: state, ProfileDirs: profiles})
	if err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	defer inst.Close()

	inventoryFn = func(string, string, *http.Client) ([]any, []string, error) {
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
				a, err := StartInstance(opts)
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
				opts.Profile = "p2"
				b, err := StartInstance(opts)
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				swap(t, &exitFn, func(code int) {
					exiting.Store(false)
					t.Errorf("classification invoked process exit(%d)", code)
				})
				cache := cachePath(profiles, second.URL)
				required := "bad"
				var want string
				switch failure {
				case "cached-unusable":
					if err := writeCache(cache, second.URL, []Row{{Model: "bad", Dialect: "unusable", Status: 404, Note: "unsupported"}}); err != nil {
						t.Fatal(err)
					}
					want = fmt.Sprintf("model 'bad' is cached as unusable on %s (unsupported); choose another model. Cache: %s", second.URL, cache)
				case "probed-unusable":
					swap(t, &dialectAutoFn, func(string, string, string) (string, string, int) { return "unusable", "no metadata", 404 })
					swap(t, &dialectOfFn, func(string, string, string, bool) (string, string, int) { return "unusable", "unsupported", 404 })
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
						opts.Budget = &util.TicketBudget{}
					}
					opts.Model = required
					failed, startErr := StartInstance(opts)
					if failed != nil {
						failed.Close()
						t.Fatal("failed classification started an instance")
					}
					err = startErr
				} else {
					err = b.ensureModel(context.Background(), required)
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
			inst, err := StartInstance(InstanceOptions{Profile: "gw", Model: "old", StateDir: state, ProfileDirs: filepath.Join(state, "profiles")})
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
