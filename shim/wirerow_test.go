package shim

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func collectReceiptFiles(t *testing.T, stateRoot string) []string {
	t.Helper()
	usageDir := filepath.Join(stateRoot, "ccmorph", "usage")
	var files []string
	_ = filepath.WalkDir(usageDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".json") {
			files = append(files, path)
		}
		return nil
	})
	return files
}

func TestTapUsageReceiptSSEAndDedupWithTranscript(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	usageDir := filepath.Join(state, "ccmorph", "usage")
	seedOwnedPrices(t, usageDir, "anthropic", map[string]price{
		"claude-opus-5-6": {Input: 5, Output: 25},
	})

	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_wire_dedup_1","model":"claude-opus-5-6","usage":{"input_tokens":100,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":1500,"ephemeral_1h_input_tokens":500}}}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":400}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	TapUsageReceipt(resp, nil, nil, &TapReceipt{
		Profile:        "kathy",
		Pricing:        "anthropic",
		RequestedModel: "claude-opus-5-6",
		Session:        "sess-123",
		Task:           "audit-task",
		Parent:         "parent-999",
		Attempt:        2,
	})
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	_ = resp.Body.Close()

	files := collectReceiptFiles(t, state)
	if len(files) != 1 {
		t.Fatalf("expected 1 wire receipt, got %d: %v", len(files), files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Schema         int            `json:"schema"`
		ResponseID     string         `json:"response_id"`
		RouteID        string         `json:"route_id"`
		Profile        string         `json:"profile"`
		RequestedModel string         `json:"requested_model"`
		ServedModel    string         `json:"served_model"`
		ResponseModel  string         `json:"response_model"`
		Session        string         `json:"session"`
		Task           string         `json:"task"`
		Parent         string         `json:"parent"`
		Attempt        int            `json:"attempt"`
		Complete       bool           `json:"complete"`
		Usage          map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal receipt %s: %v", raw, err)
	}
	if got.Schema != 1 || got.ResponseID != "msg_wire_dedup_1" || got.Profile != "kathy" || !got.Complete {
		t.Fatalf("unexpected receipt header: %+v", got)
	}
	if got.RequestedModel != "claude-opus-5-6" || got.ServedModel != "claude-opus-5-6" || got.ResponseModel != "claude-opus-5-6" {
		t.Fatalf("unexpected models: req=%q served=%q resp=%q", got.RequestedModel, got.ServedModel, got.ResponseModel)
	}
	if got.Session != "sess-123" || got.Task != "audit-task" || got.Parent != "parent-999" || got.Attempt != 2 {
		t.Fatalf("unexpected tags: %+v", got)
	}
	if got.Usage["input_tokens"] != float64(100) || got.Usage["output_tokens"] != float64(400) ||
		got.Usage["cache_creation_input_tokens"] != float64(2000) || got.Usage["cache_read_input_tokens"] != float64(5000) {
		t.Fatalf("unexpected usage buckets: %+v", got.Usage)
	}
	est, ok := got.Usage["estimated_cost"].(float64)
	if !ok || est <= 0 {
		t.Fatalf("expected positive estimated_cost, got %+v", got.Usage)
	}

	// Now run the Stop-hook transcript recorder for the same response_id with a
	// later timestamp: recordedElsewhere() must see the "proxy" wire receipt and
	// skip writing a duplicate.
	trPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	later := time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339Nano)
	line := `{"type":"assistant","timestamp":"` + later + `","message":{"id":"msg_wire_dedup_1","model":"claude-opus-5-6","usage":{"input_tokens":100,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":400}}}` + "\n"
	if err := os.WriteFile(trPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := recordTranscript(context.Background(), "kathy", "anthropic", trPath); n != 0 {
		t.Fatalf("recordTranscript wrote %d duplicate rows over wire receipt", n)
	}
	after := collectReceiptFiles(t, state)
	if len(after) != 1 {
		t.Fatalf("usage-row wrote a duplicate receipt over wire receipt: %v", after)
	}
}

func TestTapUsageReceiptNonSSEPartialAndIgnored(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")

	// Non-SSE JSON response (OpenAI prompt_tokens + cached_tokens normalization).
	jsonBody := `{"id":"chatcmpl_1","model":"gpt-6.2","usage":{"prompt_tokens":1000,"completion_tokens":250,"prompt_tokens_details":{"cached_tokens":600}}}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(jsonBody)),
	}
	TapUsageReceipt(resp, nil, nil, &TapReceipt{Profile: "codex", Pricing: "any"})
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Truncated SSE stream (Close before message_stop) writes complete:false.
	partialSSE := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_partial_1\",\"model\":\"claude-fable-5-2\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n"
	resp2 := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(partialSSE)),
	}
	TapUsageReceipt(resp2, nil, nil, &TapReceipt{Profile: "kathy", Pricing: "anthropic"})
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()

	// count_tokens response (no id, no model) and HTTP 429 error must write 0 rows.
	countResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"input_tokens":777}`)),
	}
	TapUsageReceipt(countResp, nil, nil, &TapReceipt{Profile: "kathy", Pricing: "anthropic"})
	_, _ = io.ReadAll(countResp.Body)
	_ = countResp.Body.Close()

	errResp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error"}}`)),
	}
	TapUsageReceipt(errResp, nil, nil, &TapReceipt{Profile: "kathy", Pricing: "anthropic"})
	_, _ = io.ReadAll(errResp.Body)
	_ = errResp.Body.Close()

	files := collectReceiptFiles(t, state)
	if len(files) != 2 {
		t.Fatalf("expected 2 receipts (non-SSE + partial SSE), got %d: %v", len(files), files)
	}
	seen := map[string]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			ResponseID string         `json:"response_id"`
			Complete   bool           `json:"complete"`
			Usage      map[string]any `json:"usage"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		seen[doc.ResponseID] = doc.Complete
		if doc.ResponseID == "chatcmpl_1" {
			if doc.Usage["input_tokens"] != float64(400) || doc.Usage["cache_read_input_tokens"] != float64(600) || doc.Usage["output_tokens"] != float64(250) {
				t.Fatalf("unexpected normalized OpenAI usage: %+v", doc.Usage)
			}
		}
	}
	if !seen["chatcmpl_1"] {
		t.Fatalf("chatcmpl_1 expected complete=true, got %+v", seen)
	}
	if v, ok := seen["msg_partial_1"]; !ok || v {
		t.Fatalf("msg_partial_1 expected complete=false, got %+v", seen)
	}
}
