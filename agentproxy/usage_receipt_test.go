package agentproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type wireReceiptDoc struct {
	Schema         int            `json:"schema"`
	ResponseID     string         `json:"response_id"`
	Profile        string         `json:"profile"`
	RequestedModel string         `json:"requested_model"`
	ServedModel    string         `json:"served_model"`
	ResponseModel  string         `json:"response_model"`
	Session        string         `json:"session"`
	Task           string         `json:"task"`
	Complete       bool           `json:"complete"`
	Usage          map[string]any `json:"usage"`
}

func readWireReceipts(t *testing.T, stateRoot string) []wireReceiptDoc {
	t.Helper()
	usageDir := filepath.Join(stateRoot, "ccmorph", "usage")
	var out []wireReceiptDoc
	_ = filepath.WalkDir(usageDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatalf("read receipt %s: %v", path, rerr)
		}
		var doc wireReceiptDoc
		if jerr := json.Unmarshal(b, &doc); jerr != nil {
			t.Fatalf("unmarshal receipt %s: %v", path, jerr)
		}
		out = append(out, doc)
		return nil
	})
	return out
}

func sseMessageServer(t *testing.T, id, model string, in, outTok, cacheWrite, cacheRead int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":123}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"` + id + `","model":"` + model + `","usage":{"input_tokens":` + itoa(in) + `,"cache_creation_input_tokens":` + itoa(cacheWrite) + `,"cache_read_input_tokens":` + itoa(cacheRead) + `,"output_tokens":1}}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":` + itoa(outTok) + `}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWireReceiptMatrixAcrossProxyAndGateway(t *testing.T) {
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("routed subagent writes receipt for non-shim target and skips shim target", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		t.Setenv("CCMORPH_HOME", "")
		t.Setenv("CCMORPH_STATE_DIR", "")
		t.Setenv("CCMORPH_TASK", "verify-matrix")

		originSrv := sseMessageServer(t, "msg_origin_shim", "gemini-4-neon", 10, 20, 0, 0)
		kathySrv := sseMessageServer(t, "msg_kathy_sub_1", "claude-opus-5-6", 50, 400, 1000, 5000)
		shimSrv := sseMessageServer(t, "msg_shim_sub_1", "gemini-4-neon", 10, 20, 0, 0)

		originURL, _ := url.Parse(originSrv.URL)
		kathyURL, _ := url.Parse(kathySrv.URL)
		shimURL, _ := url.Parse(shimSrv.URL)

		dir := t.TempDir()
		p, err := Start(ca, Options{
			Dir:                dir,
			Origin:             originURL,
			OriginRecordsUsage: true, // parent llmgate runs behind a shim
			Profile:            "llmgate",
			Resolve: func(pick Pick) (Target, error) {
				switch pick.Word {
				case "kathy":
					return Target{Base: kathyURL, OAuth: "tok-kathy", RecordsUsage: false}, nil
				case "other-shim":
					return Target{Base: shimURL, Key: "k", RecordsUsage: true}, nil
				default:
					return Target{}, os.ErrNotExist
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		// 1. Direct parent turn to shim origin -> 0 receipts from proxy (shim owns it).
		postMessages(t, p.Port(), "", "sess-parent", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`)
		if got := readWireReceipts(t, state); len(got) != 0 {
			t.Fatalf("shim origin should not produce proxy receipt, got %+v", got)
		}

		// 2. Routed subagent to kathy (token/sub, RecordsUsage=false) -> exactly 1 receipt billed to kathy.
		writeBoundPick(t, dir, "agent-kathy", Pick{Word: "kathy", Model: "claude-opus-5-6"})
		postMessages(t, p.Port(), "agent-kathy", "sess-parent", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"audit"}]}`)
		// count_tokens on same subagent must produce 0 additional receipts.
		postPath(t, p.Port(), "/v1/messages/count_tokens", "agent-kathy", "sess-parent", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"audit"}]}`)

		// 3. Routed subagent to other-shim (RecordsUsage=true) -> 0 receipts from proxy.
		writeBoundPick(t, dir, "agent-shim", Pick{Word: "other-shim", Model: "gemini-4-neon"})
		postMessages(t, p.Port(), "agent-shim", "sess-parent", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"sub"}]}`)

		got := readWireReceipts(t, state)
		if len(got) != 1 {
			t.Fatalf("expected exactly 1 receipt (for kathy), got %d: %+v", len(got), got)
		}
		r := got[0]
		if r.Profile != "kathy" || r.ResponseID != "msg_kathy_sub_1" || !r.Complete {
			t.Fatalf("unexpected kathy receipt: %+v", r)
		}
		if r.RequestedModel != "claude-opus-5-6" || r.ServedModel != "claude-opus-5-6" || r.ResponseModel != "claude-opus-5-6" {
			t.Fatalf("expected rewritten kathy model, got req=%q served=%q resp=%q", r.RequestedModel, r.ServedModel, r.ResponseModel)
		}
		if r.Session != "sess-parent" || r.Task != "verify-matrix" {
			t.Fatalf("unexpected tags: session=%q task=%q", r.Session, r.Task)
		}
	})

	t.Run("direct non-shim session origin writes receipt", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		t.Setenv("CCMORPH_HOME", "")
		t.Setenv("CCMORPH_STATE_DIR", "")

		directSrv := sseMessageServer(t, "msg_direct_kathy_1", "claude-fable-5-2", 80, 300, 500, 1200)
		directURL, _ := url.Parse(directSrv.URL)

		p, err := Start(ca, Options{
			Dir:                t.TempDir(),
			Origin:             directURL,
			OriginRecordsUsage: false, // token/sub/provider/native apikey
			Profile:            "kathy",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		postMessages(t, p.Port(), "", "sess-direct", `{"model":"claude-fable-5-2","messages":[{"role":"user","content":"hi"}]}`)
		got := readWireReceipts(t, state)
		if len(got) != 1 || got[0].Profile != "kathy" || got[0].ResponseID != "msg_direct_kathy_1" {
			t.Fatalf("expected 1 direct kathy receipt, got %+v", got)
		}
	})

	t.Run("ccmorph serve gateway writes receipt for non-shim target and skips shim target", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		t.Setenv("CCMORPH_HOME", "")
		t.Setenv("CCMORPH_STATE_DIR", "")
		t.Setenv("CCMORPH_TASK", "should-not-leak-into-gateway")

		kathySrv := sseMessageServer(t, "msg_gw_kathy_1", "claude-opus-5-6", 20, 100, 0, 500)
		shimSrv := sseMessageServer(t, "msg_gw_shim_1", "gemini-4-neon", 20, 100, 0, 0)
		kathyURL, _ := url.Parse(kathySrv.URL)
		shimURL, _ := url.Parse(shimSrv.URL)

		gw, err := StartGateway(GatewayOptions{
			Listen:               "127.0.0.1:0",
			AllowUnauthenticated: true,
			Resolve: func(pick Pick) (Target, error) {
				switch pick.Word {
				case "kathy":
					return Target{Base: kathyURL, OAuth: "tok", RecordsUsage: false}, nil
				case "llmgate":
					return Target{Base: shimURL, Key: "k", RecordsUsage: true}, nil
				default:
					return Target{}, os.ErrNotExist
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer gw.Close()

		req1, _ := http.NewRequest(http.MethodPost, "http://"+gw.Addr()+"/p/kathy/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}`))
		req1.Header.Set("Content-Type", "application/json")
		resp1, err := http.DefaultClient.Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()

		req2, _ := http.NewRequest(http.MethodPost, "http://"+gw.Addr()+"/p/llmgate/v1/messages",
			strings.NewReader(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`))
		req2.Header.Set("Content-Type", "application/json")
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()

		got := readWireReceipts(t, state)
		if len(got) != 1 || got[0].Profile != "kathy" || got[0].ResponseID != "msg_gw_kathy_1" {
			t.Fatalf("expected 1 gateway receipt for kathy only, got %+v", got)
		}
		if got[0].Task != "" {
			t.Fatalf("gateway must not leak process env CCMORPH_TASK, got %q", got[0].Task)
		}
	})
}

func TestRoutedSubagentReceiptPersistsAcrossBudgetGateRestart(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	// Seed cached anthropic prices in the isolated state root so both the wire
	// receipt's estimated_cost and BudgetGate price claude-opus-5-6 deterministically.
	priceDir := filepath.Join(state, "ccmorph")
	if err := os.MkdirAll(priceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	priceJSON := `{"host":"owned:any","fetched":` + itoa(int(time.Now().Unix())) + `,"models":{"claude-opus-5-6":{"input":5,"output":25}}}`
	if err := os.WriteFile(filepath.Join(priceDir, "prices-owned-any.json"), []byte(priceJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "kathy.conf"), []byte("monthly_budget_usd=1.00\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	// 100k output tokens @ $25/M = $2.50 > $1.00 monthly cap.
	kathySrv := sseMessageServer(t, "msg_budget_restart_1", "claude-opus-5-6", 1000, 100000, 0, 0)
	kathyURL, _ := url.Parse(kathySrv.URL)
	originURL, _ := url.Parse(kathySrv.URL)

	dir := t.TempDir()
	p, err := Start(ca, Options{
		Dir:                dir,
		Origin:             originURL,
		OriginRecordsUsage: true,
		Profile:            "llmgate",
		ConfDir:            confDir,
		Resolve: func(pick Pick) (Target, error) {
			return Target{Base: kathyURL, OAuth: "tok", RecordsUsage: false}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	writeBoundPick(t, dir, "agent-cap", Pick{Word: "kathy", Model: "claude-opus-5-6"})
	postMessages(t, p.Port(), "agent-cap", "sess-cap", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"work"}]}`)

	// Simulate a brand new session / process restart: fresh BudgetGate with zero RAM pendingDelta.
	fresh := NewBudgetGate(confDir)
	limit, spent, exceeded, err := fresh.Check("kathy")
	if err != nil {
		t.Fatalf("fresh.Check: %v", err)
	}
	if !exceeded || limit != 1.0 || spent < 2.0 {
		t.Fatalf("expected restart BudgetGate to enforce disk receipt spend >= $2.00 against $1.00 cap; got limit=%.2f spent=%.4f exceeded=%v", limit, spent, exceeded)
	}
}

func writeBoundPick(t *testing.T, dir, agent string, pick Pick) {
	t.Helper()
	b, err := json.Marshal(pick)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, agent+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func postMessages(t *testing.T, port int, agent, session, body string) {
	t.Helper()
	postPath(t, port, "/v1/messages", agent, session, body)
}

func postPath(t *testing.T, port int, path, agent, session, body string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(port)+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if agent != "" {
		req.Header.Set(AgentHeader, agent)
	}
	if session != "" {
		req.Header.Set(SessionHeader, session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status %d", path, resp.StatusCode)
	}
}
