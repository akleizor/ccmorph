package util

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	PromptCacheTTLEnv         = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	SubagentPromptCacheTTLEnv = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
	PrintCacheTTL             = "5m"
	defaultPrintCacheSettings = `{"env":{"` + PromptCacheTTLEnv + `":"` + PrintCacheTTL + `","` + SubagentPromptCacheTTLEnv + `":"` + PrintCacheTTL + `"}}`
)

// WithDefaultCacheTTL ensures a headless one-shot print launch defaults both
// prompt cache TTLs to 5m via --settings (which overrides ~/.claude/settings.json's
// env block, where interactive sessions may keep 1h). A caller-supplied
// --settings before `--` (last flag wins, matching Claude CLI) is merged in place
// without overwriting explicit TTL keys (in env or top-level settings), resolving
// relative file paths against cwd when non-empty.
func WithDefaultCacheTTL(args []string, cwd string) []string {
	idx, val, eq := -1, "", false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--settings" && i+1 < len(args) && args[i+1] != "--" {
			idx, val, eq = i+1, args[i+1], false
			i++
		} else if after, ok := strings.CutPrefix(a, "--settings="); ok {
			idx, val, eq = i, after, true
		}
	}
	if idx < 0 {
		out := make([]string, 0, len(args)+2)
		return append(append(out, "--settings", defaultPrintCacheSettings), args...)
	}
	raw := []byte(strings.TrimSpace(val))
	if len(raw) == 0 || raw[0] != '{' {
		path := val
		if !filepath.IsAbs(path) && cwd != "" {
			path = filepath.Join(cwd, path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return args
		}
		raw = b
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return args
	}
	env, ok := obj["env"].(map[string]any)
	if !ok {
		if obj["env"] != nil {
			return args
		}
		env = map[string]any{}
	}
	changed := false
	for _, pair := range [][2]string{
		{PromptCacheTTLEnv, "promptCacheTtl"},
		{SubagentPromptCacheTTLEnv, "subagentPromptCacheTtl"},
	} {
		_, envSet := env[pair[0]]
		_, topSet := obj[pair[1]]
		if !envSet && !topSet {
			env[pair[0]] = PrintCacheTTL
			changed = true
		}
	}
	if !changed {
		return args
	}
	obj["env"] = env
	merged, err := json.Marshal(obj)
	if err != nil {
		return args
	}
	out := slices.Clone(args)
	if eq {
		out[idx] = "--settings=" + string(merged)
	} else {
		out[idx] = string(merged)
	}
	return out
}
