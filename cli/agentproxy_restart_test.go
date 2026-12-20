package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/agyadapter"
	"github.com/akleizor/ccmorph/router"
)

// bridgeSpy records the traffic a test bridge receives and forwards it to next.
type bridgeSpy struct {
	next     http.Handler
	messages atomic.Int32
	mu       sync.Mutex
	lastKey  string
}

func (b *bridgeSpy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/messages" {
		b.messages.Add(1)
		key := r.Header.Get("x-api-key")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		b.mu.Lock()
		b.lastKey = key
		b.mu.Unlock()
	}
	b.next.ServeHTTP(w, r)
}

func (b *bridgeSpy) key() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastKey
}

// bridgeRestartFixture is a launch on a provider profile behind the agent
// proxy, with a stub `ccmorph-core util bridge-start` that starts bridge 1 on
// its first call and bridge 2 on its second. Each bridge is a real listener
// served by the test and a live `sleep` process whose pid is the bridge handle,
// as the kernel would show it, so killing it models the bridge process exiting.
type bridgeRestartFixture struct {
	l        *launcher
	proxyURL string
	spy1     *bridgeSpy
	spy2     *bridgeSpy
	srv1     *httptest.Server
	srv2     *httptest.Server
	pid1     int
	pid2     int
	done1    chan struct{}
	done2    chan struct{}
	record   string
}

func startBridgeRestartFixture(t *testing.T, h1, h2 http.Handler) *bridgeRestartFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	bin := t.TempDir()
	libexec := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	writeFakeBin(t, bin, "cliproxyapi", "exit 0")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := os.MkdirAll(filepath.Join(state, "auth", "gw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "gw.conf"),
		[]byte("type=provider\nprovider=codex\nmodel=model-alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spy1 := &bridgeSpy{next: h1}
	spy2 := &bridgeSpy{next: h2}
	srv1 := httptest.NewServer(spy1)
	srv2 := httptest.NewServer(spy2)
	t.Cleanup(func() { srv1.Close(); srv2.Close() })
	port1 := strings.TrimPrefix(srv1.URL, "http://127.0.0.1:")
	port2 := strings.TrimPrefix(srv2.URL, "http://127.0.0.1:")

	bridges := t.TempDir()
	tmp1 := filepath.Join(bridges, "ccmorph-bridge-1000-one")
	tmp2 := filepath.Join(bridges, "ccmorph-bridge-1000-two")
	startBridge := func(tmp string) (*exec.Cmd, chan struct{}) {
		t.Helper()
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(tmp, "config.yaml")
		if err := os.WriteFile(cfg, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// A sleeper whose argv carries <tmp>/config.yaml, as cliproxyapi's does,
		// so the bridge lifecycle reads it as the bridge for this scratch dir.
		cmd := exec.Command("sleep", "60")
		cmd.Args = []string{cfg, "60"}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			select {
			case <-done:
			default:
			}
		})
		return cmd, done
	}
	b1, done1 := startBridge(tmp1)
	b2, done2 := startBridge(tmp2)

	seq := filepath.Join(libexec, "seq")
	lines := fmt.Sprintf("%d %s k1 %s\n%d %s k2 %s\n", b1.Process.Pid, port1, tmp1, b2.Process.Pid, port2, tmp2)
	if err := os.WriteFile(seq, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	core := "#!/bin/sh\n" +
		"[ \"$1 $2\" = \"util bridge-start\" ] || exit 1\n" +
		"n=0; [ -f '" + seq + ".n' ] && n=$(cat '" + seq + ".n')\n" +
		"n=$((n+1)); printf '%s' \"$n\" > '" + seq + ".n'\n" +
		"set -- $(sed -n \"${n}p\" '" + seq + "')\n" +
		"printf 'PID=%s\\nPORT=%s\\nKEY=%s\\nTMPDIR=%s\\n' \"$1\" \"$2\" \"$3\" \"$4\"\n"
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte(core), 0o755); err != nil {
		t.Fatal(err)
	}

	l := &launcher{dir: state, libexec: libexec, profileDirs: profiles}
	if !l.providerStart("gw") {
		t.Fatal("provider bridge did not start")
	}
	if err := router.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = router.SetEnabled(false) })
	penv, ok := l.route([]string{"ANTHROPIC_BASE_URL=http://127.0.0.1:" + l.providerPort, "ANTHROPIC_API_KEY=k1"}, l.providerPort, l.providerKey, false)
	if !ok {
		t.Fatal("route env refused")
	}
	penv = l.agentProxyEnv("gw", penv)
	if penv == nil {
		t.Fatal("agent proxy did not start")
	}
	proxyURL, _ := envGet(penv, "ANTHROPIC_BASE_URL")
	t.Cleanup(l.stopHelpers)

	return &bridgeRestartFixture{
		l:        l,
		proxyURL: proxyURL,
		spy1:     spy1,
		spy2:     spy2,
		srv1:     srv1,
		srv2:     srv2,
		pid1:     b1.Process.Pid,
		pid2:     b2.Process.Pid,
		done1:    done1,
		done2:    done2,
		record:   filepath.Join(state, "auth", ".gw.bridge"),
	}
}

// post sends an Anthropic Messages request through the agent proxy with the
// session's old bridge credential, as a running session does after a restart.
func (f *bridgeRestartFixture) post(t *testing.T, stream bool) (int, string) {
	t.Helper()
	payload := map[string]any{
		"model":  "model-alpha",
		"stream": stream,
		"tools": []map[string]any{{
			"name": "Read", "description": "Read file",
			"input_schema": map[string]any{"type": "object"},
		}},
		"messages": []map[string]any{{"role": "user", "content": "go"}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(f.proxyURL, "/")+"/v1/messages", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "k1")
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

// killBridge1 closes bridge 1's listener and kills its process, as a crashed or
// replaced provider bridge leaves the record naming a dead port and pid.
func (f *bridgeRestartFixture) killBridge1(t *testing.T) {
	t.Helper()
	f.srv1.Close()
	if err := syscall.Kill(f.pid1, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-f.done1
}

func TestTheAgentProxyFollowsARestartedProviderBridge(t *testing.T) {
	handler := func(tag, key string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"m1"}]}`)
				return
			}
			if r.URL.Path != "/v1/messages" {
				http.NotFound(w, r)
				return
			}
			got := r.Header.Get("x-api-key")
			if got != key {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"wrong bridge key"}`)
				return
			}
			raw, err := io.ReadAll(r.Body)
			if err != nil || !strings.Contains(string(raw), `"model":"model-alpha"`) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"request body not forwarded"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"`+tag+`"}],"stop_reason":"end_turn"}`)
		})
	}
	f := startBridgeRestartFixture(t, handler("bridge-1", "k1"), handler("bridge-2", "k2"))

	status, body := f.post(t, false)
	if status != http.StatusOK || !strings.Contains(body, "bridge-1") {
		t.Fatalf("first request status=%d body=%s, want bridge-1", status, body)
	}
	if f.spy1.messages.Load() != 1 || f.spy1.key() != "k1" {
		t.Fatalf("bridge 1 saw messages=%d key=%q, want 1/k1", f.spy1.messages.Load(), f.spy1.key())
	}

	f.killBridge1(t)
	status, body = f.post(t, false)
	if status != http.StatusOK || !strings.Contains(body, "bridge-2") {
		t.Fatalf("post-restart request status=%d body=%s, want bridge-2 (502 means the cached dead port was kept)", status, body)
	}
	if f.spy2.messages.Load() != 1 || f.spy2.key() != "k2" {
		t.Fatalf("bridge 2 saw messages=%d key=%q, want 1/k2", f.spy2.messages.Load(), f.spy2.key())
	}
	if f.spy1.messages.Load() != 1 {
		t.Fatalf("bridge 1 saw %d messages, want 1", f.spy1.messages.Load())
	}

	// The session's end releases its holds and stops the replacement bridge.
	f.l.stopHelpers()
	if _, err := os.Stat(f.record); !os.IsNotExist(err) {
		t.Fatalf("bridge record survives session end: %v", err)
	}
	if err := syscall.Kill(f.pid2, 0); err == nil {
		t.Fatal("replacement bridge survives session end")
	}
}

// unclosedAgyScript is an `agy` stand-in whose ACP turn answers with a complete
// Read tool call whose closing tag is omitted, carrying the per-turn tag.
func unclosedAgyScript(t *testing.T) string {
	t.Helper()
	script := `#!/bin/sh
case "$1" in
models)
  printf 'gemini-4-carbon-low\tGemini 4 Carbon (Low)\n'
  exit 0
  ;;
acp)
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-leak"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/resume"'*|*'"method":"session/fork"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      TAG=$(printf '%s\n' "$line" | grep -oE 'ccmorph_tool_call_[0-9a-f]+' | head -n 1)
      emit_msg() {
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-leak","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$1"
      }
      emit_msg "Let me read.\\n<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
      ;;
  esac
done
exit 0
;;
esac
`
	path := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnUnclosedToolCallAfterBridgeRestartDoesNotLeakIntoChatText(t *testing.T) {
	agy := unclosedAgyScript(t)
	s1 := &agyadapter.Server{Agy: agy, Key: "k1", WorkDir: t.TempDir()}
	s2 := &agyadapter.Server{Agy: agy, Key: "k2", WorkDir: t.TempDir()}
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	f := startBridgeRestartFixture(t, s1.Handler(), s2.Handler())

	checkBatch := func(status int, body string) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("batch status=%d body=%s", status, body)
		}
		var resp struct {
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type string `json:"type"`
				Name string `json:"name"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("decode batch response: %v body=%s", err, body)
		}
		if resp.StopReason != "tool_use" {
			t.Fatalf("batch stop_reason=%q, want tool_use (body=%s)", resp.StopReason, body)
		}
		tool, text := "", ""
		for _, b := range resp.Content {
			switch b.Type {
			case "tool_use":
				tool = b.Name
			case "text":
				text += b.Text
			}
		}
		if tool != "Read" || !strings.Contains(text, "Let me read.") {
			t.Fatalf("batch blocks tool=%q text=%q, want Read and prose", tool, text)
		}
		if strings.Contains(body, "ccmorph_tool_call_") {
			t.Fatalf("batch response leaked raw tool-call markup: %s", body)
		}
	}
	checkStream := func(status int, body string) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("stream status=%d body=%s", status, body)
		}
		if strings.Contains(body, "ccmorph_tool_call_") {
			t.Fatalf("stream response leaked raw tool-call markup: %s", body)
		}
		for _, want := range []string{`"name":"Read"`, `"stop_reason":"tool_use"`, "Let me read."} {
			if !strings.Contains(body, want) {
				t.Fatalf("stream response missing %q: %s", want, body)
			}
		}
	}

	status, body := f.post(t, false)
	checkBatch(status, body)
	if f.spy1.messages.Load() != 1 {
		t.Fatalf("first request did not reach bridge 1")
	}

	f.killBridge1(t)
	status, body = f.post(t, false)
	checkBatch(status, body)
	if f.spy2.messages.Load() != 1 || f.spy2.key() != "k2" {
		t.Fatalf("post-restart batch saw messages=%d key=%q, want 1/k2", f.spy2.messages.Load(), f.spy2.key())
	}
	status, body = f.post(t, true)
	checkStream(status, body)
	if f.spy2.messages.Load() != 2 || f.spy2.key() != "k2" {
		t.Fatalf("post-restart stream saw messages=%d key=%q, want 2/k2", f.spy2.messages.Load(), f.spy2.key())
	}
	if f.spy1.messages.Load() != 1 {
		t.Fatalf("bridge 1 saw %d messages after restart, want 1", f.spy1.messages.Load())
	}
}
