package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

// ClassifierConfig names an existing API-key ccmorph profile (and optional
// model) that classifies tasks and labels unknown models over the standard
// Anthropic Messages API when no custom Decider endpoint is configured.
type ClassifierConfig struct {
	Profile string `json:"profile"`
	Model   string `json:"model,omitempty"`
}

func (cfg *ClassifierConfig) set() bool { return cfg != nil && cfg.Profile != "" }

const defaultAnthropicBase = "https://api.anthropic.com"

// keychainGet resolves keychain:<account> references; overridable in tests.
var keychainGet = profile.KeychainGet

// classifierRouteKey carries the resolved proxy route (netroute.Parse of the
// profile's CCMORPH_UPSTREAM_PROXY knob) to the shared transport's Proxy
// selector, so each profile's classification calls take their own upstream
// route while the shared connection pool stands. Without a route on the
// request the resolver falls through to netroute.Proxy(nil, ...), which
// delegates to net/http's ProxyFromEnvironment.
type classifierRouteKey struct{}

// classifierHTTPClient is shared across classifier calls so TLS connections
// reuse their pool; it clones http.DefaultTransport to keep its dial, TLS
// handshake, and idle-connection timeouts while routing proxy selection
// through netroute via the request context. Redirects are refused so
// credentials never leave the configured host.
var classifierHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		via, _ := r.Context().Value(classifierRouteKey{}).(*url.URL)
		return netroute.Proxy(via, r)
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}()

type classifierTarget struct {
	url, headerName, headerVal, model string
	via                               *url.URL
}

// classifierTargetFromFields resolves endpoint, auth header, and model from
// already-read profile conf fields. Set resolveKey=false for dry validation
// without reading the keychain.
func classifierTargetFromFields(profileName, modelOverride string, f map[string]string, resolveKey bool) (classifierTarget, error) {
	if f["type"] != "apikey" {
		return classifierTarget{}, fmt.Errorf("classifier profile %q must be an API-key profile", profileName)
	}
	base := strings.TrimSpace(f["base_url"])
	if base == "" {
		base = defaultAnthropicBase
	}
	field := func(k string) string { return strings.TrimSpace(f[k]) }
	var hName, rawKey string
	switch {
	case field("api_key") != "":
		hName, rawKey = "x-api-key", field("api_key")
	case field("env.ANTHROPIC_API_KEY") != "":
		hName, rawKey = "x-api-key", field("env.ANTHROPIC_API_KEY")
	case field("env.ANTHROPIC_AUTH_TOKEN") != "":
		hName, rawKey = "authorization", field("env.ANTHROPIC_AUTH_TOKEN")
	default:
		return classifierTarget{}, fmt.Errorf("classifier profile %q has no API key", profileName)
	}
	hVal := rawKey
	if resolveKey && strings.HasPrefix(rawKey, "keychain:") {
		got, err := keychainGet(rawKey)
		if err != nil || strings.TrimSpace(got) == "" {
			return classifierTarget{}, fmt.Errorf("classifier profile %q keychain credential unavailable", profileName)
		}
		hVal = strings.TrimSpace(got)
	}
	if hName == "authorization" {
		hVal = "Bearer " + hVal
	}
	model := strings.TrimSpace(modelOverride)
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
			return classifierTarget{}, fmt.Errorf("classifier profile %q has no model configured; set --classifier %s:<model>", profileName, profileName)
		}
	}
	return classifierTarget{
		url:        messagesURL(base),
		headerName: hName,
		headerVal:  hVal,
		model:      model,
		// The profile's own upstream route, same resolver every other reader
		// of a profile's endpoint uses: an unusable knob leaves the
		// environment its own resolution (GH-580).
		via: netroute.Parse(f["env.CCMORPH_UPSTREAM_PROXY"]),
	}, nil
}

func resolveClassifier(cfg *ClassifierConfig, resolveKey bool) (classifierTarget, error) {
	if !cfg.set() {
		return classifierTarget{}, errors.New("no classifier configured")
	}
	f, err := readProfileConf(cfg.Profile)
	if err != nil {
		return classifierTarget{}, fmt.Errorf("classifier profile %q unreadable", cfg.Profile)
	}
	return classifierTargetFromFields(cfg.Profile, cfg.Model, f, resolveKey)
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
func (cfg *ClassifierConfig) askJSON(system, user string, timeout time.Duration, dst any) error {
	target, err := resolveClassifier(cfg, true)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	body, err := json.Marshal(map[string]any{
		"model":       target.model,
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
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ctx = context.WithValue(ctx, classifierRouteKey{}, target.via)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set(target.headerName, target.headerVal)
	resp, err := classifierHTTPClient.Do(req)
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

func normChoice(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func classifyWithProfile(cfg *ClassifierConfig, prompt string, timeout time.Duration) (Task, error) {
	var out struct {
		Kind string `json:"kind"`
		Tier string `json:"tier"`
	}
	if err := cfg.askJSON(taskClassifierSystem, clipped(prompt), timeout, &out); err != nil {
		return Task{}, err
	}
	kind, tier := normChoice(out.Kind), normChoice(out.Tier)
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
	family, tier := normChoice(out.Family), normChoice(out.Tier)
	if family == "" || Efforts[tier] == "" {
		return Label{}, errors.New("classifier returned invalid model label")
	}
	return Label{Family: family, Tier: tier}, nil
}
