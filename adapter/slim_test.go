package adapter

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/translator"
)

func render(rows []Row, key string, port int, upstream, proxy string, shimEnv []string) string {
	return marshalConfig(renderConfig(rows, key, port, upstream, proxy, shimEnv))
}

func decodeRenderedConfig(t *testing.T, text string) translator.Config {
	t.Helper()
	var cfg translator.Config
	if err := json.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatalf("rendered config is not valid JSON: %v\n%s", err, text)
	}
	return cfg
}

func routeByName(cfg translator.Config, name string) (translator.ModelRoute, bool) {
	for _, m := range cfg.Models {
		if m.Name == name {
			return m, true
		}
	}
	return translator.ModelRoute{}, false
}

// Moved from tests/adapter_test.py: the rendering and input-validation rules
// below were asserted there through a subprocess and a stub gateway.

func TestRenderPlacesEachModelInItsDialectBlock(t *testing.T) { // test_config_places_each_model_in_its_dialect_block
	cap8192 := 8192
	capped := Row{Model: "m-capped", Dialect: "chat", Status: 200, Cap: &cap8192}
	raw := render([]Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-responses", Dialect: "responses", Status: 200},
		{Model: "m-noreason", Dialect: "chat-noreason", Status: 200},
		{Model: "m-dead", Dialect: "unusable", Status: 400},
		capped,
	}, "stub-key", 1234, "https://gw", "", nil)
	cfg := decodeRenderedConfig(t, raw)
	if cfg.Host != "127.0.0.1" || cfg.Port != 1234 || cfg.APIKey != "stub-key" {
		t.Fatalf("unexpected server fields: %+v", cfg)
	}
	if cfg.Upstream != "https://gw" || cfg.OpenAIBase != "https://gw/v1" || cfg.RequestRetry != 3 {
		t.Fatalf("unexpected upstream fields: %+v", cfg)
	}
	for _, want := range []struct {
		name      string
		dialect   string
		maxTokens int
	}{
		{"m-anthropic", "anthropic", 0},
		{"m-responses", "responses", 0},
		{"m-noreason", "chat-noreason", 0},
		{"m-capped", "chat", 8192},
	} {
		r, ok := routeByName(cfg, want.name)
		if !ok {
			t.Errorf("model %q missing from config: %+v", want.name, cfg.Models)
			continue
		}
		if r.Dialect != want.dialect || r.MaxTokens != want.maxTokens {
			t.Errorf("model %q = %+v, want dialect=%q max_tokens=%d", want.name, r, want.dialect, want.maxTokens)
		}
	}
	if _, ok := routeByName(cfg, "m-dead"); ok {
		t.Error("an unusable model was rendered")
	}
}

func TestRenderThinkingOverride(t *testing.T) {
	// test_reason_by_default_model_gets_thinking_disabled (the rendering half),
	// test_thinking_override_never_replaces_the_system_prompt,
	// test_thinking_override_is_only_rendered_for_anthropic_dialect.
	raw := render([]Row{
		{Model: "m-reasoner", Dialect: "anthropic", Status: 200, Nothink: true},
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-responses", Dialect: "responses", Status: 200, Nothink: true},
		{Model: "m-noreason", Dialect: "chat-noreason", Status: 200, Nothink: true},
	}, "k", 1234, "https://gw", "", nil)
	cfg := decodeRenderedConfig(t, raw)
	if r, ok := routeByName(cfg, "m-reasoner"); !ok || !r.Nothink {
		t.Errorf("a reason-by-default anthropic model carries no nothink flag: %+v (ok=%v)", r, ok)
	}
	for _, m := range []string{"m-anthropic", "m-responses", "m-noreason"} {
		if r, ok := routeByName(cfg, m); !ok || r.Nothink {
			t.Errorf("%s must carry nothink=false: %+v (ok=%v)", m, r, ok)
		}
	}
	if strings.Contains(raw, `"system"`) || strings.Contains(raw, "Think briefly") {
		t.Errorf("unexpected system prompt field in config: %s", raw)
	}
}

func TestRenderQuotesSafeIDsAndSkipsUnsafeOnes(t *testing.T) { // test_model_ids_are_escaped_and_unsafe_ones_skipped
	rows := []Row{row("anthropic"), {Model: "m-evil\"\nport: 1\n", Dialect: "anthropic", Status: 200},
		{Model: "m-evil ok:", Dialect: "anthropic", Status: 200}, {Model: "m-evil.safe-1", Dialect: "anthropic", Status: 200}}
	raw := render(rows, "k", 1234, "https://gw", "", nil)
	cfg := decodeRenderedConfig(t, raw)
	if cfg.Port != 1234 {
		t.Fatalf("port = %d, want 1234", cfg.Port)
	}
	if _, ok := routeByName(cfg, "m-evil.safe-1"); !ok {
		t.Fatalf("safe model missing from config:\n%s", raw)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("unsafe ids reached the config: %+v", cfg.Models)
	}
	if strings.Contains(raw, "m-evil ok:") {
		t.Fatalf("unsafe id reached the raw JSON:\n%s", raw)
	}
}

func TestInventorySkipsUnsafeIDs(t *testing.T) { // the inventory half of the same Python test
	base, _ := modelsServer(t, func() any {
		return []any{map[string]any{"id": "m-evil\"\nport: 1\n"}, map[string]any{"id": "m-evil ok:"}, map[string]any{"id": "m-evil.safe-1"}}
	})
	output := captureStdio(t)
	_, got, err := inventoryListing(context.Background(), base, "k", http.DefaultClient)
	if err != nil || len(got) != 1 || got[0] != "m-evil.safe-1" || !strings.Contains(output(), "unsafe characters") {
		t.Fatal(got, err, output())
	}
}

func TestPrintConfigRedactsAKeyNeedingEscaping(t *testing.T) { // test_a_key_needing_escaping_is_still_fully_redacted
	key := `sk-a"b\c-live`
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m", "supported_endpoints": []any{"/v1/messages"}}}})
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": key, "ANTHROPIC_BASE_URL": gw.URL})
	swap(t, &profileDirs, t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	swap(t, &freePortFn, func() (int, error) { return 1234, nil })
	output := captureStdio(t)
	if got := Main([]string{"demo", "--auto", "--print-config"}); got != 0 {
		t.Fatalf("Main = %d", got)
	}
	text := output()
	for _, spelling := range []string{key, `sk-a\"b\\c-live`} {
		if strings.Contains(text, spelling) {
			t.Errorf("the credential printed unredacted as %q", spelling)
		}
	}
	if !strings.Contains(text, "<redacted>") {
		t.Error("no redaction marker")
	}
}

// test_long_lived_endpoint_refuses_bad_inputs_before_starting: every input is
// judged before anything starts, nothing is contacted, and the token never
// reaches an output stream.
func TestLongLivedEndpointRefusesBadInputsBeforeStarting(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("something was contacted")
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
	dir := t.TempDir()
	tokenFile := func(name, text string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, text, mode)
		return p
	}
	good := tokenFile("good", strings.Repeat("t", 40), 0o600)
	linked := filepath.Join(dir, "link")
	os.Symlink(good, linked)
	directory := filepath.Join(dir, "dir")
	os.Mkdir(directory, 0o700)
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	// A wildcard listener receives 127.0.0.1 traffic too; the check must see it.
	wildcard, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer wildcard.Close()
	port := func(l net.Listener) int { return l.Addr().(*net.TCPAddr).Port }
	long := strings.Repeat("t", 20) + "\n" + strings.Repeat("t", 19)
	for _, tc := range []struct {
		name, file string
		port       int
		phrase     string
		secret     string
	}{
		{"mode-0644", tokenFile("broad", strings.Repeat("t", 40), 0o644), 41001, "must have mode 0600", strings.Repeat("t", 40)},
		{"symlink-to-valid-file", linked, 41001, "inbound token file " + linked, strings.Repeat("t", 40)},
		{"directory", directory, 41001, "inbound token file " + directory, ""},
		{"too-short", tokenFile("short", strings.Repeat("t", 31), 0o600), 41001, "holds fewer than 32 characters", strings.Repeat("t", 31)},
		{"missing-path", filepath.Join(dir, "missing"), 41001, "inbound token file", ""},
		{"empty-path-supplied", "", 41001, "inbound token file", ""},
		{"interior-newline", tokenFile("nl", long, 0o600), 41001, "holds control characters", long},
		{"oversized", tokenFile("big", strings.Repeat("t", 5000), 0o600), 41001, "holds more than 4096 characters", strings.Repeat("t", 5000)},
		{"port-held-by-another-socket", good, port(held), "--port " + strconv.Itoa(port(held)), strings.Repeat("t", 40)},
		{"port-held-by-a-wildcard-listener", good, port(wildcard), "--port " + strconv.Itoa(port(wildcard)), strings.Repeat("t", 40)},
		{"port-out-of-range", good, 80, "--port 80", strings.Repeat("t", 40)},
		{"port-zero", good, 0, "--port 0", strings.Repeat("t", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureStdio(t)
			code, did := exits(t, func(run *adapterRun) {
				run.runMain([]string{"demo", "--auto", "--port", strconv.Itoa(tc.port), "--inbound-token-file", tc.file})
			})
			text := output()
			if !did || code == 0 {
				t.Fatalf("started: exit %d did %v", code, did)
			}
			if strings.Contains(text, "PORT=") || strings.Contains(text, "TOKEN=") ||
				(tc.secret != "" && strings.Contains(text, tc.secret)) || !strings.Contains(text, tc.phrase) {
				t.Fatalf("want %q, no secret: %q", tc.phrase, text)
			}
		})
	}
}
