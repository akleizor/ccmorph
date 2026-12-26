package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

func TestDecideBoundsSpendAndExploration(t *testing.T) {
	task := Task{Domain: "code", Tier: "small"}
	opts := []Option{
		{Profile: "free", Model: "premium", Ceiling: "top", Class: "free", Rank: 1, Price: 50},
		{Profile: "free", Model: "advisor", Class: "free", Rank: 1},
		{Profile: "free", Model: "disabled", Class: "free", Rank: 1},
		{Profile: "off", Model: "other", Class: "free", Rank: 1},
		{Profile: "free", Model: "a", Ceiling: "small", Class: "free", Rank: 2, Price: 1},
		{Profile: "free", Model: "b", Ceiling: "small", Class: "free", Rank: 2, Price: 1},
		{Profile: "free", Model: "c", Ceiling: "small", Class: "free", Rank: 2, Price: 10},
	}
	before := slices.Clone(opts)
	state := State{Config: Config{Order: []string{"premium", "advisor", "disabled"}, AdvisorOnly: []string{"advisor"}, DisabledModels: []string{"disabled"}, Profiles: map[string]ProfileConfig{"off": {Disabled: true}}}, stats: loadBanditStats([]banditRow{{Domain: "code", Tier: "small", Model: "a", Outcome: "completed", InTok: 1000}})}
	for range 2 {
		got := Decide(task, opts, state)
		if !slices.Equal(opts, before) || len(got) != 3 || got[0].Model != "b" || got[1].Model != "a" || got[2].Model != "c" || got[0].TieReason != "tie → exploration" {
			t.Fatalf("unexpected ranking: %+v", got)
		}
	}
}

func TestHookSpendPolicy(t *testing.T) {
	for _, tc := range []struct{ name, model, prompt, agent string }{
		{"global", "BLOCKED[1m]", "task", ""},
		{"profile", "private", "task", ""},
		{"advisor", "advisor-2", "task", ""},
		{"resolved alias", "opus", "task", ""},
		{"profile alone is not a model pin", "advisor-2", "@ccmorph here\ntask", ""},
		{"hint does not exempt model", "private", "@ccmorph code/small\ntask", ""},
		{"frontmatter", "", "task", "restricted"},
		{"fork explicit model", "blocked", "task", "fork"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hookEnv(t, true)
			t.Setenv(modelid.TierEnvKey("opus"), "advisor-2")
			if err := os.MkdirAll(filepath.Join(root, "profiles", "here", "agents"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "profiles", "here", "agents", "restricted.md"), []byte("---\nmodel: private\n---\n"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := Config{Enabled: true, DisabledModels: []string{"blocked"}, AdvisorOnly: []string{"advisor"}, Profiles: map[string]ProfileConfig{"here": {Class: "free", DisabledModels: []string{"private"}}}}
			if err := writeJSON(ConfigPath(), cfg); err != nil {
				t.Fatal(err)
			}
			event, _ := json.Marshal(Row{"tool_name": "Agent", "tool_input": Row{"prompt": tc.prompt, "model": tc.model, "subagent_type": tc.agent}})
			var out bytes.Buffer
			PreToolUse(bytes.NewReader(event), &out)
			if got := decodeHookOutput(t, out.String()); got["permissionDecision"] != "deny" || got["updatedInput"] != nil {
				t.Fatalf("policy bypass: %v", got)
			}
		})
	}
}

func TestFullDirectiveIsAnExplicitException(t *testing.T) {
	hookEnv(t, true)
	if err := writeJSON(ConfigPath(), Config{Enabled: true, AdvisorOnly: []string{"opus"}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"tool_name":"Agent","tool_input":{"model":"haiku","prompt":"@ccmorph here/opus effort=high\ntask"}}`), &out)
	input, _ := decodeHookOutput(t, out.String())["updatedInput"].(map[string]any)
	if input["model"] != "opus" || input["effort"] != "high" || input["prompt"] != "task" {
		t.Fatalf("explicit pin: %v", input)
	}
}

func TestDispatchRoutesBeforeHooksDisabledWorker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   Config
		flags []string
		want  bool
	}{
		{"approved", Config{DisabledModels: []string{"opus", "haiku"}}, nil, true},
		{"all disabled", Config{DisabledModels: []string{"opus", "sonnet", "haiku"}}, nil, false},
		{"classifier failure", Config{Classifier: &ClassifierConfig{Profile: "missing"}}, nil, false},
		{"nested model", Config{}, []string{"--model", "opus"}, false},
		{"fallback", Config{}, []string{"--fallback-model=opus"}, false},
		{"settings override", Config{}, []string{`--settings={"env":{"ANTHROPIC_MODEL":"opus"}}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.9})
			if err := writeJSON(ConfigPath(), tc.cfg); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "worker")
			fakeWorker(t, `printf '%s\n' "$@" > "`+marker+`"; printf done`)
			args := append([]string{"--settings", `{"disableAllHooks":true}`}, tc.flags...)
			result := Dispatch(context.Background(), Request{Prompt: "task", ClaudeArgs: args}, "")
			got, err := os.ReadFile(marker)
			if tc.want {
				if err != nil || result.Status != 0 || !bytes.HasPrefix(got, []byte("run\nhere\n--model\nsonnet\n")) || !bytes.Contains(got, []byte(`"disableAllHooks":true`)) {
					t.Fatalf("unrouted worker: %q %+v", got, result)
				}
			} else if !os.IsNotExist(err) || result.Status == 0 {
				t.Fatalf("unexpected worker: %q %+v", got, result)
			}
		})
	}
}

func TestStaleLabelRefreshes(t *testing.T) {
	hookEnv(t, true)
	const model = "local/muse-glimmer-1.5"
	path := labelCachePath(model)
	if err := writeJSON(path, Label{Source: "decider", Family: "muse", Tier: "small", Vision: new(false), ImageGen: new(true)}); err != nil {
		t.Fatal(err)
	}
	past := time.Unix(1, 0)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"answers":{"tier":{"choice":"mid"},"vision":{"choice":"yes"},"image_gen":{"choice":"no"}}}`))
	}))
	defer srv.Close()
	got := labelModel(model, &Decider{URL: srv.URL}, nil, judgeTimeout, false)
	if got.Tier != "mid" || got.Vision == nil || !*got.Vision || got.ImageGen == nil || *got.ImageGen {
		t.Fatalf("stale judgment: %+v", got)
	}
}
