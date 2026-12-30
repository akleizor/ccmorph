package ctxwindow

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestCatalogueLookupPublicFallbacks(t *testing.T) {
	const (
		or         = "https://openrouter.ai/api/v1/models"
		hf         = "https://huggingface.co/Test-Org/New.Model_v1/raw/main/config.json"
		ms         = "https://modelscope.cn/api/v1/models/Test-Org/New.Model_v1/repo?Revision=master&FilePath=config.json"
		repo       = "Test-Org/New.Model_v1"
		openRouter = `{"data":[null,{"context_length":123},{"id":"missing","context_length":-1},
			{"id":"exact","context_length":16000},{"id":"Vendor/Exact","context_length":32000},
			{"id":"Vendor/Conflicted","context_length":64000},{"id":"other/conflicted","context_length":128000},
			{"id":"Vendor/Unique","context_length":96000},
			{"id":"first/agreed","context_length":100000},{"id":"second/agreed","context_length":100000},
			{"id":"Vendor/duplicate","context_length":4096},{"id":"vendor/Duplicate","context_length":8192},
			{"id":"test-org/new.model_v1","context_length":200000}]}`
	)
	for _, tt := range []struct {
		name, model, owner string
		offline            bool
		api, flat          string
		replies            map[string]string
		wantURLs           []string
		want               int64
	}{
		{name: "exact before owner", model: "EXACT", owner: "VeNdOr", replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 16000},
		{name: "qualified exact before repo", model: repo, replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 200000},
		{name: "tagged openrouter fallback", model: repo + ":free", replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 200000},
		{name: "tagged repo fallback", model: repo + ":auto", replies: map[string]string{hf: `{"max_position_embeddings":65536}`}, wantURLs: []string{or, hf}, want: 65536},
		{name: "owner before ambiguous leaf", model: "CONFLICTED", owner: "vEnDoR", replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 64000},
		{name: "unique case folded leaf", model: "uNIque", replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 96000},
		{name: "same-length leaf", model: "agreed", replies: map[string]string{or: openRouter}, wantURLs: []string{or}, want: 100000},
		{name: "conflicting leaf", model: "conflicted", replies: map[string]string{or: openRouter}, wantURLs: []string{or}},
		{name: "conflicting case-folded exact ID", model: "vendor/duplicate", replies: map[string]string{or: openRouter}, wantURLs: []string{or, "https://huggingface.co/vendor/duplicate/raw/main/config.json", "https://modelscope.cn/api/v1/models/vendor/duplicate/repo?Revision=master&FilePath=config.json"}},
		{name: "conflicting case-folded leaf", model: "duplicate", replies: map[string]string{or: openRouter}, wantURLs: []string{or}},
		{name: "offline", model: repo, offline: true},
		{name: "HF top level", model: repo, replies: map[string]string{hf: `{"max_position_embeddings":65536}`}, wantURLs: []string{or, hf}, want: 65536},
		{name: "HF nested text", model: repo, replies: map[string]string{hf: `{"max_position_embeddings":0,"text_config":{"max_position_embeddings":131072}}`}, wantURLs: []string{or, hf}, want: 131072},
		{name: "HF nested LLM", model: repo, replies: map[string]string{hf: `{"llm_config":{"max_seq_len":262144}}`}, wantURLs: []string{or, hf}, want: 262144},
		{name: "HF nested language", model: repo, replies: map[string]string{hf: `{"language_config":{"seq_length":128000}}`}, wantURLs: []string{or, hf}, want: 128000},
		{name: "ModelScope after unusable HF", model: repo, replies: map[string]string{hf: `{"max_position_embeddings":1.5,"model_max_length":9223372036854775808}`, ms: `{"n_positions":4096}`}, wantURLs: []string{or, hf, ms}, want: 4096},
		{name: "memoized repo miss", model: repo, wantURLs: []string{or, hf, ms}},
		{name: "bare ID", model: "gpt-5", wantURLs: []string{or}},
		{name: "traversal", model: "../repo", wantURLs: []string{or}},
		{name: "dot segment", model: "org/.", wantURLs: []string{or}},
		{name: "double dot", model: "org/repo..v1", wantURLs: []string{or}},
		{name: "extra segment", model: "org/other/repo", wantURLs: []string{or}},
		{name: "query", model: "org/repo?x", wantURLs: []string{or}},
		{name: "fragment", model: "org/repo#x", wantURLs: []string{or}},
		{name: "encoded path", model: "org/repo%2Fother", wantURLs: []string{or}},
		{name: "provider catalogue first", model: repo, owner: "gateway", api: `{"gateway":{"models":{"Test-Org/New.Model_v1":{"limit":{"context":9000}}}}}`, flat: `{"gateway/Test-Org/New.Model_v1":{"limit":{"context":10000}}}`, want: 9000},
		{name: "canonical catalogue second", model: repo, owner: "gateway", flat: `{"gateway/Test-Org/New.Model_v1":{"limit":{"context":10000}}}`, want: 10000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state(t)
			t.Setenv("CCMORPH_MODELSDEV_OFFLINE", "")
			if tt.offline {
				t.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
			}
			cache := NewCache(false)
			cache.api, cache.flat = dictOrEmpty([]byte(tt.api), nil), dictOrEmpty([]byte(tt.flat), nil)
			var urls []string
			fetchJSONDict = func(_ context.Context, url string, _ time.Duration) obj {
				urls = append(urls, url)
				return parseDict([]byte(tt.replies[url]))
			}
			for range 2 {
				got := CatalogueLookup(context.Background(), tt.model, tt.owner, cache, time.Second)
				if tt.want == 0 {
					if got != nil {
						t.Fatalf("lookup = %+v, want nil", got)
					}
				} else if got == nil || got.Value != tt.want || got.Context == nil || *got.Context != tt.want || got.Input != nil {
					t.Fatalf("lookup = %+v, want context-only limit %d", got, tt.want)
				}
			}
			if !slices.Equal(urls, tt.wantURLs) {
				t.Fatalf("fetches = %v, want %v", urls, tt.wantURLs)
			}
		})
	}
}
