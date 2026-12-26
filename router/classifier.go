package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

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

type classifierKeyFlight struct {
	done chan struct{}
	val  string
	err  error
}

var classifierKeyMemo struct {
	mu       sync.Mutex
	values   map[string]string
	inflight map[string]*classifierKeyFlight
}

func resolveClassifierKey(ref string) (string, error) {
	classifierKeyMemo.mu.Lock()
	if val, ok := classifierKeyMemo.values[ref]; ok {
		classifierKeyMemo.mu.Unlock()
		return val, nil
	}
	if f := classifierKeyMemo.inflight[ref]; f != nil {
		classifierKeyMemo.mu.Unlock()
		<-f.done
		return f.val, f.err
	}
	if classifierKeyMemo.inflight == nil {
		classifierKeyMemo.inflight = make(map[string]*classifierKeyFlight)
	}
	f := &classifierKeyFlight{done: make(chan struct{})}
	classifierKeyMemo.inflight[ref] = f
	classifierKeyMemo.mu.Unlock()

	got, err := keychainGet(ref)
	val := strings.TrimSpace(got)

	classifierKeyMemo.mu.Lock()
	f.val, f.err = val, err
	if err == nil && val != "" {
		if classifierKeyMemo.values == nil {
			classifierKeyMemo.values = make(map[string]string)
		}
		classifierKeyMemo.values[ref] = val
	}
	delete(classifierKeyMemo.inflight, ref)
	close(f.done)
	classifierKeyMemo.mu.Unlock()
	return val, err
}

// classifierHTTPClient is shared across classifier calls so TLS connections
// reuse their pool; per-call deadlines ride on request context, and redirects
// are refused so credentials never leave the configured host.
var classifierHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type classifierTarget struct {
	url, headerName, headerVal, model string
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
		got, err := resolveClassifierKey(rawKey)
		if err != nil || got == "" {
			return classifierTarget{}, fmt.Errorf("classifier profile %q keychain credential unavailable", profileName)
		}
		hVal = got
	}
	if hName == "authorization" {
		hVal = "Bearer " + hVal
	}
	model := strings.TrimSpace(modelOverride)
	if model == "" {
		for _, cand := range []string{
			f["env."+modelid.TierEnvKey("haiku")],
			f["env.ANTHROPIC_SMALL_FAST_MODEL"],
			f["model"],
		} {
			if m := modelid.TrimWindowMarker(strings.TrimSpace(cand)); m != "" {
				model = m
				break
			}
		}
	}
	if model == "" {
		return classifierTarget{}, fmt.Errorf("classifier profile %q has no model configured; set --classifier %s:<model>", profileName, profileName)
	}
	return classifierTarget{
		url:        messagesURL(base),
		headerName: hName,
		headerVal:  hVal,
		model:      model,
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

const taskClassifierSystem = `Classify the task into JSON with two keys: "domain" and "tier". Reply with JSON only, no explanation.
Domains: writing (write/rewrite/summarize/translate text), search (find live web info), mechanical (read files, rename, format, routine bulk edits), code (implement/debug/review/reason about code), design (product/UI/UX/visual design), vision (inspect images/screenshots/PDFs/video).
Tiers: small (routine/bounded), mid (everyday reasoning/implementation), top (hard/ambiguous/high-stakes architecture/security/concurrency).`

const labelClassifierSystem = `Classify the served LLM model ID into JSON with four keys: "family", "tier", "vision" (boolean), and "image_gen" (boolean). Reply with JSON only, no explanation.
family: lowercase model vendor/family name.
tier (hardest task tier this model handles reliably): small (routine, bounded work), mid (everyday reasoning and implementation), top (hard, ambiguous or high-stakes work).
vision: true if the model can inspect images, screenshots, PDFs or video; false if text-only.
image_gen: true if this is an image-generation model rather than a general text/chat model; false otherwise.`

const failureClassifierSystem = `Classify the failed LLM run's error text into JSON with one key: "kind". Reply with JSON only, no explanation.
kind: quota (rate limit, usage/credit/quota/budget exhausted), auth (invalid/missing key, unauthorized, forbidden, login required), timeout (request timed out or deadline exceeded), error (any other failure).`

func normChoice(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func classifyWithProfile(cfg *ClassifierConfig, prompt string, timeout time.Duration) (Task, error) {
	var out struct {
		Domain string `json:"domain"`
		Tier   string `json:"tier"`
	}
	if err := cfg.askJSON(taskClassifierSystem, clipped(prompt), timeout, &out); err != nil {
		return Task{}, err
	}
	domain, tier := normChoice(out.Domain), normChoice(out.Tier)
	if !slices.Contains(Domains, domain) || IsTiered(domain) && Efforts[tier] == "" {
		return Task{}, errors.New("classifier returned unknown domain or tier")
	}
	if !IsTiered(domain) {
		tier = ""
	}
	return Task{Domain: domain, Tier: tier, Source: "classifier"}, nil
}

func labelWithProfile(cfg *ClassifierConfig, model string, timeout time.Duration) (Label, error) {
	var out struct {
		Family   string `json:"family"`
		Tier     string `json:"tier"`
		Vision   *bool  `json:"vision"`
		ImageGen *bool  `json:"image_gen"`
	}
	if err := cfg.askJSON(labelClassifierSystem, "Model ID: "+model, timeout, &out); err != nil {
		return Label{}, err
	}
	family, tier := normChoice(out.Family), normChoice(out.Tier)
	if family == "" || Efforts[tier] == "" {
		return Label{}, errors.New("classifier returned invalid model label")
	}
	return Label{Family: family, Tier: tier, Vision: out.Vision, ImageGen: out.ImageGen}, nil
}

func classifyFailureWithProfile(cfg *ClassifierConfig, text string, timeout time.Duration) (string, error) {
	var out struct {
		Kind string `json:"kind"`
	}
	if err := cfg.askJSON(failureClassifierSystem, clipped(text), timeout, &out); err != nil {
		return "", err
	}
	kind := normChoice(out.Kind)
	if failureCriteria[kind] == "" {
		return "", errors.New("classifier returned unknown failure kind")
	}
	return kind, nil
}
