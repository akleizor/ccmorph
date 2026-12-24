package util

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWithDefaultCacheTTL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	extractSettings := func(t *testing.T, args []string) string {
		t.Helper()
		val := ""
		for i := 0; i < len(args); i++ {
			if args[i] == "--" {
				break
			}
			if args[i] == "--settings" && i+1 < len(args) {
				val = args[i+1]
				i++
			} else if after, ok := strings.CutPrefix(args[i], "--settings="); ok {
				val = after
			}
		}
		return val
	}

	parseObj := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("invalid settings JSON %q: %v", raw, err)
		}
		return m
	}

	// 1. No --settings: prepends 5m defaults for main and subagent TTLs.
	got := WithDefaultCacheTTL([]string{"-p", "hi"}, "")
	m := parseObj(t, extractSettings(t, got))
	env := m["env"].(map[string]any)
	if env[PromptCacheTTLEnv] != "5m" || env[SubagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("default env = %v, want 5m/5m", env)
	}

	// 2. Inline --settings preserves existing keys and fills missing TTLs.
	got = WithDefaultCacheTTL([]string{"-p", "hi", "--settings", `{"disableAllHooks":true}`}, "")
	m = parseObj(t, extractSettings(t, got))
	env = m["env"].(map[string]any)
	if m["disableAllHooks"] != true || env[PromptCacheTTLEnv] != "5m" || env[SubagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("merged inline = %v", m)
	}

	// 3. Explicit caller env TTL is preserved; missing sibling gets 5m.
	got = WithDefaultCacheTTL([]string{"-p", "hi", `--settings={"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"1h"}}`}, "")
	m = parseObj(t, extractSettings(t, got))
	env = m["env"].(map[string]any)
	if env[PromptCacheTTLEnv] != "1h" || env[SubagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("explicit env TTL overwritten: %v", env)
	}

	// 4. Explicit top-level promptCacheTtl is preserved without injecting env override.
	got = WithDefaultCacheTTL([]string{"-p", "hi", "--settings", `{"promptCacheTtl":"1h"}`}, "")
	m = parseObj(t, extractSettings(t, got))
	env = m["env"].(map[string]any)
	if m["promptCacheTtl"] != "1h" || env[PromptCacheTTLEnv] != nil || env[SubagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("explicit top-level promptCacheTtl overwritten: %v", m)
	}

	// 5. Complete settings file path stays untouched.
	complete := filepath.Join(dir, "complete.json")
	if err := os.WriteFile(complete, []byte(`{"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m","CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL":"5m"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	in := []string{"-p", "hi", "--settings", complete}
	if out := WithDefaultCacheTTL(in, dir); !reflect.DeepEqual(out, in) {
		t.Fatalf("complete file rewritten: got %q, want %q", out, in)
	}

	// 6. Relative partial settings file resolved against cwd is merged.
	if err := os.WriteFile(filepath.Join(dir, "partial.json"), []byte(`{"disableAllHooks":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = WithDefaultCacheTTL([]string{"-p", "hi", "--settings", "partial.json"}, dir)
	m = parseObj(t, extractSettings(t, got))
	env = m["env"].(map[string]any)
	if m["disableAllHooks"] != true || env[PromptCacheTTLEnv] != "5m" || env[SubagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("merged relative file = %v", m)
	}

	// 7. --settings after -- is positional and not modified; new --settings is prepended before --.
	got = WithDefaultCacheTTL([]string{"-p", "--", "--settings", `{"disableAllHooks":true}`}, "")
	if got[0] != "--settings" || got[2] != "-p" || got[3] != "--" || got[4] != "--settings" {
		t.Fatalf("post-separator --settings mishandled: %q", got)
	}
}
