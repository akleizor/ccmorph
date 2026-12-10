package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

// ClassifierConfig names an existing API-key ccmorph profile (and optional
// model) that classifies tasks and labels unknown models over the standard
// Anthropic Messages API when no custom Decider endpoint is configured.
type ClassifierConfig struct {
	Profile string `json:"profile"`
	Model   string `json:"model,omitempty"`
}

const defaultAnthropicBase = "https://api.anthropic.com"

// classifierEndpoint returns the Messages API URL, auth header name/value, and
// model ID for cfg by reading its profile conf. Only apikey profiles are
// supported; credentials are never included in returned errors.
func classifierEndpoint(cfg *ClassifierConfig) (endpoint, headerName, headerVal, model string, err error) {
	if cfg == nil || cfg.Profile == "" {
		return "", "", "", "", errors.New("no classifier configured")
	}
	f, err := readProfileConf(cfg.Profile)
	if err != nil {
		return "", "", "", "", fmt.Errorf("classifier profile %q unreadable", cfg.Profile)
	}
	if f["type"] != "apikey" {
		return "", "", "", "", fmt.Errorf("classifier profile %q must be an API-key profile", cfg.Profile)
	}
	base := strings.TrimSpace(f["base_url"])
	if base == "" {
		base = defaultAnthropicBase
	}
	endpoint = messagesURL(base)
	switch {
	case strings.TrimSpace(f["api_key"]) != "":
		headerName, headerVal = "x-api-key", strings.TrimSpace(f["api_key"])
	case strings.TrimSpace(f["env.ANTHROPIC_API_KEY"]) != "":
		headerName, headerVal = "x-api-key", strings.TrimSpace(f["env.ANTHROPIC_API_KEY"])
	case strings.TrimSpace(f["env.ANTHROPIC_AUTH_TOKEN"]) != "":
		headerName, headerVal = "authorization", "Bearer "+strings.TrimSpace(f["env.ANTHROPIC_AUTH_TOKEN"])
	default:
		return "", "", "", "", fmt.Errorf("classifier profile %q has no API key", cfg.Profile)
	}
	model = strings.TrimSpace(cfg.Model)
	if model == "" {
		for _, cand := range []string{
			f["env."+modelid.TierEnvKey("haiku")],
			f["model"],
		} {
			if m := modelid.TrimWindowMarker(strings.TrimSpace(cand)); m != "" {
				model = m
				break
			}
		}
	}
	if model == "" {
		if base == defaultAnthropicBase {
			model = "claude-haiku-4-5"
		} else {
			return "", "", "", "", fmt.Errorf("classifier profile %q has no model configured; set --classifier %s:<model>", cfg.Profile, cfg.Profile)
		}
	}
	return endpoint, headerName, headerVal, model, nil
}

func messagesURL(base string) string {
	b := strings.TrimRight(base, "/")
	switch {
	case strings.HasSuffix(b, "/v1/messages"):
		return b
	case strings.HasSuffix(b, "/v1"):
		return b + "/messages"
	default:
		return b + "/v1/messages"
	}
}

// askJSON sends one small classification prompt to the configured profile's
// Anthropic Messages endpoint and decodes the JSON object from its reply.
// Redirects are refused so credentials never leave the configured host.
func (cfg *ClassifierConfig) askJSON(system, user string, timeout time.Duration, dst any) error {
	endpoint, hName, hVal, model, err := classifierEndpoint(cfg)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	body, err := json.Marshal(map[string]any{
		"model":       model,
		"max_tokens":  64,
		"temperature": 0,
		"system":      system,
		"messages": []map[string]string{
			{"role": "user", "content": user},
		},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set(hName, hVal)
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("classifier request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("classifier answered %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return errors.New("classifier read failed")
	}
	var msg struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return errors.New("classifier returned invalid envelope")
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" || b.Type == "" {
			text.WriteString(b.Text)
		}
	}
	js := extractJSONObject(text.String())
	if js == "" {
		return errors.New("classifier returned no JSON object")
	}
	if err := json.Unmarshal([]byte(js), dst); err != nil {
		return errors.New("classifier returned invalid JSON")
	}
	return nil
}

// extractJSONObject pulls the first {...} JSON object from a model reply,
// tolerating optional markdown code fences around it.
func extractJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

const taskClassifierSystem = `Classify the task into JSON with two keys: "kind" and "tier". Reply with JSON only, no explanation.
Kinds: writing (write/rewrite/summarize/translate text), search (find live web info), x (posts on X/Twitter), mechanical (read files, rename, format, routine bulk edits), code (implement/debug/review/reason about code), design (product/UI/UX/visual design), image_gen (generate/edit images), vision (inspect images/screenshots/PDFs/video).
Tiers: small (routine/bounded), mid (everyday reasoning/implementation), top (hard/ambiguous/high-stakes architecture/security/concurrency).`

const labelClassifierSystem = `Classify the served LLM model ID into JSON with two keys: "family" and "tier". Reply with JSON only, no explanation.
Families: claude, gpt, gemini, gemini-flash, grok, qwen, deepseek, glm, kimi, or the lowercase vendor/family name.
Tiers: small (mini/nano/flash/lite/haiku/luna), mid (everyday flagship-mid/sonnet/terra), top (strongest/opus/sol/pro/ultra/reasoner).`

func classifyWithProfile(cfg *ClassifierConfig, prompt string, timeout time.Duration) (Task, error) {
	var out struct {
		Kind string `json:"kind"`
		Tier string `json:"tier"`
	}
	if err := cfg.askJSON(taskClassifierSystem, clipped(prompt), timeout, &out); err != nil {
		return Task{}, err
	}
	kind := strings.TrimSpace(strings.ToLower(out.Kind))
	tier := strings.TrimSpace(strings.ToLower(out.Tier))
	if !slices.Contains(Kinds, kind) || Efforts[tier] == "" {
		return Task{}, errors.New("classifier returned unknown kind or tier")
	}
	return Task{Kind: kind, Tier: tier, Source: "classifier"}, nil
}

func labelWithProfile(cfg *ClassifierConfig, model string, timeout time.Duration) (Label, error) {
	var out struct {
		Family string `json:"family"`
		Tier   string `json:"tier"`
	}
	if err := cfg.askJSON(labelClassifierSystem, "Model ID: "+model, timeout, &out); err != nil {
		return Label{}, err
	}
	family := strings.TrimSpace(strings.ToLower(out.Family))
	tier := strings.TrimSpace(strings.ToLower(out.Tier))
	if family == "" || Efforts[tier] == "" {
		return Label{}, errors.New("classifier returned invalid model label")
	}
	return Label{Family: family, Tier: tier}, nil
}
