package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOptionsThinkingOnlyModelAvoidsRejectedEffort(t *testing.T) {
	ps := []Profile{{Name: "llmgate", Class: "free", Enabled: true, Models: []string{"glm-5.3-flash"}}}
	labels := func(_, m string) (Label, bool) {
		return Label{Family: "glm", Tier: "mid", Source: "config", Efforts: []string{"low", "high", "max"}}, true
	}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "mid"}, ps, labels, nil, 0, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 {
		t.Fatalf("options = %+v, dropped %v, want the thinking-only model", opts, dropped)
	}
	if got := opts[0].Effort; got != "low" || got == "medium" {
		t.Fatalf("mid-tier pick effort = %q, want an allowed effort (low), never medium", got)
	}
}

func TestOptionsExplicitEffortRejectedByModelDropsIt(t *testing.T) {
	ps := []Profile{{Name: "llmgate", Class: "free", Enabled: true, Models: []string{"glm-5.3-flash", "normal-model"}}}
	labels := func(_, m string) (Label, bool) {
		l := Label{Family: "glm", Tier: "mid", Source: "config"}
		if m == "glm-5.3-flash" {
			l.Efforts = []string{"low", "high", "max"}
		}
		return l, true
	}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "mid"}, ps, labels, nil, 0, Pin{Effort: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].Model != "normal-model" || opts[0].Effort != "medium" {
		t.Fatalf("explicit effort options = %+v, dropped %v, want only normal-model at medium", opts, dropped)
	}
	if !strings.Contains(strings.Join(dropped, "\n"), "glm-5.3-flash: does not accept effort medium") {
		t.Fatalf("dropped = %v, want the rejected explicit effort reason", dropped)
	}
}

func TestNamedThinkingOnlyModelClampsDefaultAndRefusesExplicitEffort(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "llmgate.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=glm-5.3-flash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{Enabled: true, Labels: map[string]Label{
		"glm-5.3-flash": {Tier: "mid", Efforts: []string{"low", "high", "max"}},
	}}
	d, err := Decide(c, Request{Prompt: "fix", Domain: "code", Tier: "mid", Profile: "llmgate", Model: "glm-5.3-flash"})
	if err != nil || d.Pick == nil || d.Pick.Effort != "low" {
		t.Fatalf("named mid dispatch = %+v, err %v; want effort low", d.Pick, err)
	}
	if _, err := Decide(c, Request{Prompt: "fix", Domain: "code", Tier: "mid", Profile: "llmgate", Model: "glm-5.3-flash", Effort: "medium"}); err == nil || !strings.Contains(err.Error(), "does not accept effort") {
		t.Fatalf("explicit rejected effort err = %v, want a loud refusal", err)
	}
}

func TestEffortRejectionLearnsAllowedEfforts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(WorkerEnv, "")
	t.Setenv("CCMORPH_TASK", "")
	t.Setenv("CCMORPH_BUDGET_USD", "")
	for name, conf := range map[string]string{
		"here":    "type=sub\n",
		"there":   "type=sub\n",
		"llmgate": "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=glm-5.3-flash\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(ConfigPath(), Config{Enabled: true, Profiles: map[string]ProfileConfig{
		"here": {Disabled: true}, "there": {Disabled: true}, "llmgate": {Class: "free"},
	}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	t.Cleanup(func() { armLock(time.Time{}) })
	dir := t.TempDir()
	logPath := filepath.Join(dir, "argv.log")
	countPath := filepath.Join(dir, "count")
	fakeWorker(t, fmt.Sprintf(`printf '%%s\n' "$@" >> %q
if [ -f %q ]; then printf 'a decent answer'; exit 0; fi
: > %q
printf 'API Error: 400 [1210][This model always engages in thinking and cannot be disabled; please use low, high, or max]' >&2
exit 1`, logPath, countPath, countPath))
	run := func() string {
		var out, errOut bytes.Buffer
		if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"}, strings.NewReader(""), &out, &errOut); code != 0 {
			t.Fatalf("dispatch exit %d: out %q err %q", code, out.String(), errOut.String())
		}
		return out.String()
	}
	if got := run(); got != "a decent answer" {
		t.Fatalf("first dispatch = %q, want retried worker answer", got)
	}
	log, _ := os.ReadFile(logPath)
	if n := strings.Count(string(log), "--effort\nmedium\n"); n != 1 {
		t.Fatalf("first attempt argv = %q, want one medium attempt before learning", log)
	}
	if n := strings.Count(string(log), "--effort\nlow\n"); n != 1 {
		t.Fatalf("retry argv = %q, want low after learning allowed efforts", log)
	}
	if got := learnedEfforts("glm-5.3-flash"); strings.Join(got, ",") != "low,high,max" {
		t.Fatalf("learned efforts = %v, want low,high,max", got)
	}
	if unavailableUntil("llmgate/glm-5.3-flash") != 0 {
		t.Fatal("an effort rejection must not back the model off")
	}
	_ = os.WriteFile(logPath, nil, 0o600)
	if got := run(); got != "a decent answer" {
		t.Fatalf("second dispatch = %q, want worker answer", got)
	}
	log, _ = os.ReadFile(logPath)
	if strings.Contains(string(log), "--effort\nmedium\n") || !strings.Contains(string(log), "--effort\nlow\n") {
		t.Fatalf("second dispatch argv = %q, want low directly, never medium", log)
	}
}

func TestParseEffortRejection(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"API Error: 400 [1210][This model always engages in thinking and cannot be disabled; please use low, high, or max]", "low,high,max"},
		{"supported effort levels: low, high, max", "low,high,max"},
		{"Please use one of low, high, or max", "low,high,max"},
		{"that effort must be one of low or high", "low,high"},
		{"the model accepts only low/high/max", "low,high,max"},
		{"a plain 400 about an unrelated field", ""},
	}
	for _, c := range cases {
		got, ok := parseEffortRejection(c.text)
		if c.want == "" {
			if ok {
				t.Fatalf("parseEffortRejection(%q) = %v, want no match", c.text, got)
			}
			continue
		}
		if !ok || strings.Join(got, ",") != c.want {
			t.Fatalf("parseEffortRejection(%q) = %v (%v), want %s", c.text, got, ok, c.want)
		}
	}
}

func TestDeciderLabelModelRecordsAcceptedEfforts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sawQuestions := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]any `json:"questions"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			return
		}
		_, hasLow := req.Questions["effort_low"]
		_, hasMedium := req.Questions["effort_medium"]
		sawQuestions = hasLow && hasMedium
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
			"tier":          map[string]string{"choice": "mid"},
			"vision":        map[string]string{"choice": "no"},
			"image_gen":     map[string]string{"choice": "no"},
			"effort_low":    map[string]string{"choice": "yes"},
			"effort_medium": map[string]string{"choice": "no"},
			"effort_high":   map[string]string{"choice": "yes"},
			"effort_xhigh":  map[string]string{"choice": "no"},
			"effort_max":    map[string]string{"choice": "yes"},
		}})
	}))
	defer srv.Close()
	l := labelModel("thinking-only-test", &Decider{URL: srv.URL}, nil, 3*time.Second, false)
	if !sawQuestions {
		t.Fatal("decider label questions did not ask which efforts the model accepts")
	}
	if got := strings.Join(l.Efforts, ","); got != "low,high,max" {
		t.Fatalf("decider label efforts = %q, want low,high,max", got)
	}
}

func TestConfigLabelEffortsConstrainAcceptedLevels(t *testing.T) {
	l := applyConfigLabel(Label{Family: "glm", Tier: "mid"}, Label{Efforts: []string{"max", "low", "high", "bogus"}})
	if got := strings.Join(l.Efforts, ","); got != "low,high,max" {
		t.Fatalf("config efforts = %q, want ladder-ordered low,high,max", got)
	}
}
