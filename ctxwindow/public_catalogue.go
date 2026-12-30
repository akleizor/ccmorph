package ctxwindow

import (
	"context"
	"strings"
	"time"
)

const openRouterModelsURL = "https://openrouter.ai/api/v1/models"

func (c *Cache) openRouterWindow(ctx context.Context, model, owner string, timeout time.Duration) int64 {
	if c.openrouter == nil {
		c.openrouter = make(map[string]int64)
		c.openrouterLeaf = make(map[string]int64)
		rows, _ := ListingShape(fetchJSONDict(ctx, openRouterModelsURL, timeout))
		for _, raw := range rows {
			row := asObj(raw)
			id, _ := asStr(row["id"])
			if n, ok := asPosInt(row["context_length"]); ok && id != "" {
				id = strings.ToLower(id)
				if prev := c.openrouter[id]; prev != 0 && prev != n {
					n = -1 // conflicting case-folded IDs have no usable window
				}
				c.openrouter[id] = n
				if _, leaf, hasSlash := strings.Cut(id, "/"); hasSlash {
					leafVal := n
					if prev := c.openrouterLeaf[leaf]; prev != 0 && prev != leafVal {
						leafVal = -1
					}
					c.openrouterLeaf[leaf] = leafVal
				}
			}
		}
	}
	model = strings.ToLower(model)
	if n := c.lookupOpenRouter(model, owner); n > 0 {
		return n
	}
	if base, _, hasTag := strings.Cut(model, ":"); hasTag && base != "" {
		return c.lookupOpenRouter(base, owner)
	}
	return 0
}

func (c *Cache) lookupOpenRouter(model, owner string) int64 {
	if n, ok := c.openrouter[model]; ok {
		return max(0, n)
	}
	if owner != "" {
		if n, ok := c.openrouter[strings.ToLower(owner)+"/"+model]; ok {
			return max(0, n)
		}
	}
	return max(0, c.openrouterLeaf[model])
}

func isRepoSegment(s string) bool {
	if s == "" || s == "." || strings.Contains(s, "..") {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func (c *Cache) repoWindow(ctx context.Context, model string, timeout time.Duration) int64 {
	if base, _, hasTag := strings.Cut(model, ":"); hasTag {
		model = base
	}
	org, repo, hasSlash := strings.Cut(model, "/")
	if !hasSlash || !isRepoSegment(org) || !isRepoSegment(repo) {
		return 0
	}
	c.mu.Lock()
	n, checked := c.repoConfig[model]
	c.mu.Unlock()
	if checked {
		return n
	}
	n = configWindow(fetchJSONDict(ctx, "https://huggingface.co/"+model+"/raw/main/config.json", timeout))
	if n == 0 {
		n = configWindow(fetchJSONDict(ctx, "https://modelscope.cn/api/v1/models/"+model+"/repo?Revision=master&FilePath=config.json", timeout))
	}
	c.mu.Lock()
	if c.repoConfig == nil {
		c.repoConfig = make(map[string]int64)
	}
	c.repoConfig[model] = n
	c.mu.Unlock()
	return n
}

func configWindow(config obj) int64 {
	for _, section := range []obj{config, asObj(config["text_config"]), asObj(config["llm_config"]), asObj(config["language_config"])} {
		for _, key := range []string{"max_position_embeddings", "model_max_length", "max_seq_len", "seq_length", "n_positions"} {
			if n, ok := asPosInt(section[key]); ok {
				return n
			}
		}
	}
	return 0
}
