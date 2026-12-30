package quirks

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/shim"
)

func effortRequest(level string) string {
	return `{"model":"m", "messages":[], "output_config":{"effort": "` + level + `"}}`
}

func TestEffortClamp(t *testing.T) {
	for _, tc := range []struct{ name, level, response, want string }{
		{"kimi tie at xhigh", "xhigh", `{"error":{"message":"Output_Config.Effort must be one of: low, high, max"}}`, "high"},
		{"kimi tie at medium", "medium", "effort: supported values: ['low', 'high', 'max']", "low"},
		{"use higher when no lower is listed", "low", `invalid effort "low"; expected one of "medium", "high"`, "medium"},
		{"only parse the allowed list", "max", "effort `max` is unsupported; supported values: [`low`, `medium`]; high is unavailable", "medium"},
		{"prefer any lower level", "xhigh", "effort: Input should be 'low' or 'max'", "low"},
		{"openai param with supported values are and", "max", `{"error":{"message":"Invalid value: 'xhigh'. Supported values are: 'low', 'medium', and 'high'.","param":"reasoning_effort"}}`, "high"},
		{"openai param translated max without list", "max", `{"error":{"message":"Invalid value: 'xhigh'.","param":"reasoning_effort"}}`, "high"},
		{"top-level param is not one of", "xhigh", `{"param":"reasoning_effort","message":"'xhigh' is not one of ['low', 'high']"}`, "high"},
		{"generic max", "max", "invalid effort value", "xhigh"},
		{"generic xhigh", "xhigh", "invalid effort value", "high"},
		{"generic high", "high", "invalid effort value", "medium"},
		{"generic medium", "medium", "invalid effort value", "low"},
		{"generic low", "low", "invalid effort value", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := build("", "")
			body, want := []byte(effortRequest(tc.level)), effortRequest(tc.want)
			if tc.want == "" {
				want = `{"model":"m", "messages":[]}`
			}
			if got, changed := h.RepairRequest(body); changed || got != nil {
				t.Fatalf("cold cache rewrote request: %s", got)
			}
			if got := h.ResendBody(body, []byte(tc.response)); string(got) != want {
				t.Fatalf("retry = %s, want %s", got, want)
			}
			if got, changed := h.RepairRequest(body); !changed || string(got) != want {
				t.Fatalf("cached = %s, want %s", got, want)
			}
			other, _ := build("", "")
			if _, changed := other.RepairRequest(body); changed {
				t.Fatal("new hooks inherited the cache")
			}
			if _, changed := h.RepairRequest([]byte(strings.Replace(string(body), `"m"`, `"other"`, 1))); changed {
				t.Fatal("another model inherited the clamp")
			}
		})
	}
}

func TestEffortCacheLearnsWhenAClampIsAlsoRejected(t *testing.T) {
	h, _ := build("", "")
	original := []byte(effortRequest("max"))
	rejection := []byte("invalid effort value")
	first := h.ResendBody(original, rejection)
	if want := effortRequest("xhigh"); string(first) != want {
		t.Fatalf("first retry = %s, want %s", first, want)
	}
	if got := h.ResendBody(first, rejection); string(got) != effortRequest("high") {
		t.Fatalf("retry on a later turn = %s, want high", got)
	}
	if got, changed := h.RepairRequest(original); !changed || string(got) != effortRequest("high") {
		t.Fatalf("cached = %s, want high", got)
	}
}

func TestEffortStrip(t *testing.T) {
	const cfg = `"output_config":{"effort":"xhigh"}`
	for _, tc := range []struct{ name, body, response, want string }{
		{"first outer", ` { ` + cfg + `,"model":"m"}`, `output_config: extra inputs are not permitted`, ` {"model":"m"}`},
		{"middle outer", `{"model":"m",` + cfg + `,"messages":[]}`, `reasoning_effort is not supported`, `{"model":"m","messages":[]}`},
		{"last outer", `{"model":"m",` + cfg + ` }`, `unknown field: "output_config".`, `{"model":"m" }`},
		{"first inner", `{"model":"m","output_config":{"effort":"xhigh", "format":"json"}}`, `output_config.effort: extra inputs are not permitted`, `{"model":"m","output_config":{ "format":"json"}}`},
		{"middle inner", `{"model":"m","output_config":{"a":{"x":1}, "effort":"xhigh", "format":"json"}}`, `reasoning_effort is not supported`, `{"model":"m","output_config":{"a":{"x":1}, "format":"json"}}`},
		{"last inner", `{"model":"m","output_config":{"format":"json", "\u0065ffort":"xhigh"}}`, `reasoning_effort is not supported`, `{"model":"m","output_config":{"format":"json"}}`},
		{"openai unrecognized request argument", `{"model":"m",` + cfg + `}`, `{"error":{"message":"Unrecognized request argument supplied: reasoning_effort","param":"reasoning_effort"}}`, `{"model":"m"}`},
		{"openai param unsupported", `{"model":"m",` + cfg + `}`, `{"error":{"message":"Unsupported parameter: 'reasoning_effort' is not supported with this model.","param":"reasoning_effort"}}`, `{"model":"m"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := build("", "")
			if got := h.ResendBody([]byte(tc.body), []byte(tc.response)); !json.Valid(got) || string(got) != tc.want {
				t.Fatalf("retry = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestEffortResendFallsBackToThinkingRepair(t *testing.T) {
	body := []byte(strings.TrimSuffix(signedTurn, "}") + `,"output_config":{"effort":"xhigh"}}`)
	want := strings.Replace(string(body), `{"type":"thinking","thinking":".","signature":"sig"}`, `{"type":"text","text":"."}`, 1)
	for _, tc := range []struct{ name, response string }{
		{"empty", ""},
		{"signature", `invalid thinking signature`},
		{"image with effort echoed in metadata", `{"error":{"message":"invalid image data","request":{"output_config":{"effort":"xhigh"}}}}`},
		{"context", `maximum context length exceeded at high effort`},
		{"format", `output_config.format: unsupported format`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := build("", "")
			if got := h.ResendBody(body, []byte(tc.response)); string(got) != want {
				t.Fatalf("retry = %s, want %s", got, want)
			}
			if _, changed := h.RepairRequest(body); changed {
				t.Fatal("unrelated error changed the cache")
			}
		})
	}
}

func TestEffortCacheConcurrent(t *testing.T) {
	h, _ := build("", "")
	body, want := []byte(effortRequest("xhigh")), effortRequest("high")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, changed := h.RepairRequest(body); changed && string(got) != want {
				t.Errorf("cached = %s, want %s", got, want)
			}
		})
		wg.Go(func() {
			if got := h.ResendBody(body, []byte("invalid effort value")); string(got) != want {
				t.Errorf("retry = %s, want %s", got, want)
			}
		})
	}
	wg.Wait()
}

func TestEffortRetryThroughShim(t *testing.T) {
	// The second turn must make just one upstream request, already clamped.
	original := effortRequest("xhigh")
	var mu sync.Mutex
	var levels []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			OutputConfig struct{ Effort string } `json:"output_config"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		level := body.OutputConfig.Effort
		mu.Lock()
		levels = append(levels, level)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if level != "high" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"message":"output_config.effort must be one of: low, high, max"}}`)
			return
		}
		io.WriteString(w, `{"id":"msg_ok","type":"message","role":"assistant","content":[]}`)
	}))
	defer up.Close()
	s := shim.NewServer(up.URL)
	s.Hooks, _ = build("", "")
	for range 2 {
		resp := httptest.NewRecorder()
		s.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(original)))
		if resp.Code != http.StatusOK {
			t.Fatalf("status %d: %s", resp.Code, resp.Body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"xhigh", "high", "high"}; !slices.Equal(levels, want) {
		t.Fatalf("upstream got %q, want %q", levels, want)
	}
}

func TestEffortResendParsesDetailAndOxfordComma(t *testing.T) {
	hooks, _ := build("", "")
	req := []byte(`{"model":"kimi-k2","output_config":{"effort":"xhigh"}}`)
	resp := []byte(`{"detail":"reasoning_effort must be one of 'low', 'high', or 'max'"}`)
	got := hooks.ResendBody(req, resp)
	if !strings.Contains(string(got), `"effort":"high"`) {
		t.Fatalf("ResendBody = %s, want effort clamped to high", got)
	}
}
