package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fakeChatGateway(t *testing.T, models []string, wantKey string) *httptest.Server {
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
	srv := fakeChatGateway(t, []string{"model-a", "model-b"}, "sk-inproc")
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
	// Mid-session switch to model-b must prepare in-process via EnsureModel.
	if got := call("model-b"); got != "hi from model-b" {
		t.Fatalf("model-b reply = %q, want %q", got, "hi from model-b")
	}
}

func TestStartInstanceConcurrentMultiProfile(t *testing.T) {
	srv1 := fakeChatGateway(t, []string{"m1"}, "key-one")
	defer srv1.Close()
	srv2 := fakeChatGateway(t, []string{"m2"}, "key-two")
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
