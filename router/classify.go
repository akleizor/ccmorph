package router

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
	labelTTL     = 7 * 24 * time.Hour
	maxChars     = 7000
	judgeTimeout = 3 * time.Second
)

var domainCriteria = map[string]string{
	"writing":    "Write, rewrite, summarize or translate text.",
	"search":     "Find live information on the web.",
	"mechanical": "Read files, run checks, rename or make routine edits.",
	"code":       "Implement, debug, review or reason about code.",
	"design":     "Design a product, interface or visual direction.",
	"vision":     "Inspect images, screenshots, scanned PDFs or video.",
}

var tierCriteria = map[string]string{
	"small": "Routine, bounded work with a clear answer or procedure.",
	"mid":   "Everyday work that needs reasoning and implementation.",
	"top":   "Hard, ambiguous or high-stakes work that needs the strongest model.",
}

// Decider is an optional typed-decision endpoint: it takes {state, questions}
// and answers {answers: {name: {choice|noul: ...}}}. Without one, tasks fall
// back to the neutral default (code / mid) unless --domain/--tier are passed.
type Decider struct {
	URL    string `json:"url"`
	Model  string `json:"model,omitempty"`
	KeyEnv string `json:"key_env,omitempty"`
}

func (d *Decider) set() bool { return d != nil && d.URL != "" }

var (
	visionCriteria = map[string]string{
		"yes": "The model can inspect images, screenshots, PDFs or video.",
		"no":  "Text-only or cannot inspect images.",
	}
	imageGenCriteria = map[string]string{
		"yes": "An image-generation model (generates/edits images rather than general chat).",
		"no":  "Not an image-generation-only model.",
	}
	failureCriteria = map[string]string{
		"quota":   "Rate limit, quota, usage limit, credit or budget exhausted.",
		"auth":    "Authentication or authorization failure (invalid key, unauthorized, forbidden, login required).",
		"timeout": "Request timed out or deadline exceeded.",
		"error":   "Any other failure.",
	}
)

type ClassifierConfig struct {
	Profile string `json:"profile"`
	Model   string `json:"model,omitempty"`
}

func (cfg *ClassifierConfig) set() bool { return cfg != nil && cfg.Profile != "" }

const defaultAnthropicBase = "https://api.anthropic.com"

// keychainGet resolves keychain:<account> references; overridable in tests.
var keychainGet = profile.KeychainGet

// One lookup per key, including concurrent model-label requests. A failed
// read is shared only by waiters already holding that lookup.
var classifierKeyMemo struct {
	mu     sync.Mutex
	values map[string]*keyLookup
}

type keyLookup struct {
	once  sync.Once
	value string
}

func classifierKey(ref string) string {
	m := &classifierKeyMemo
	m.mu.Lock()
	if m.values == nil {
		m.values = make(map[string]*keyLookup)
	}
	entry := m.values[ref]
	if entry == nil {
		entry = new(keyLookup)
		m.values[ref] = entry
	}
	m.mu.Unlock()
	entry.once.Do(func() {
		if val, err := keychainGet(ref); err == nil {
			entry.value = strings.TrimSpace(val)
		}
		if entry.value == "" {
			m.mu.Lock()
			delete(m.values, ref)
			m.mu.Unlock()
		}
	})
	return entry.value
}

type classifierTarget struct{ url, headerName, headerVal, model string }

func classifierTargetFromFields(name, override string, f map[string]string, resolveKey bool) (classifierTarget, error) {
	var t classifierTarget
	if f["type"] != "apikey" {
		return t, fmt.Errorf("classifier profile %q must be an API-key profile", name)
	}
	field := func(k string) string { return strings.TrimSpace(f[k]) }
	t.headerName, t.headerVal = "x-api-key", cmp.Or(field("api_key"), field("env.ANTHROPIC_API_KEY"))
	if t.headerVal == "" {
		t.headerName, t.headerVal = "authorization", field("env.ANTHROPIC_AUTH_TOKEN")
	}
	if t.headerVal == "" {
		return classifierTarget{}, fmt.Errorf("classifier profile %q has no API key", name)
	}
	if resolveKey && strings.HasPrefix(t.headerVal, "keychain:") {
		t.headerVal = classifierKey(t.headerVal)
		if t.headerVal == "" {
			return classifierTarget{}, fmt.Errorf("classifier profile %q keychain credential unavailable", name)
		}
	}
	if t.headerName == "authorization" {
		t.headerVal = "Bearer " + t.headerVal
	}
	id := func(k string) string { return modelid.TrimWindowMarker(field(k)) }
	t.model = cmp.Or(strings.TrimSpace(override), id("env."+modelid.TierEnvKey("haiku")), id("env.ANTHROPIC_SMALL_FAST_MODEL"), id("model"))
	if t.model == "" {
		return classifierTarget{}, fmt.Errorf("classifier profile %q has no model configured; set --classifier %s:<model>", name, name)
	}
	t.url = messagesURL(cmp.Or(field("base_url"), defaultAnthropicBase))
	return t, nil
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

// Both protocols send credentials only to the configured endpoint. The
// decider also bypasses environment proxies; the profile uses its normal route.
var directJudgeTransport = &http.Transport{}

func postJudge(t classifierTarget, body Row, timeout time.Duration, direct bool, dst any) bool {
	raw, err := json.Marshal(body)
	if err != nil {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, t.url, bytes.NewReader(raw))
	if err != nil {
		return false
	}
	client := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if direct {
		client.Transport = directJudgeTransport
	} else {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if t.headerName != "" {
		req.Header.Set(t.headerName, t.headerVal)
	}
	req.Header.Set("content-type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if direct {
		return json.NewDecoder(resp.Body).Decode(dst) == nil
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return err == nil && json.Unmarshal(raw, dst) == nil
}

type answer struct{ Choice string }

func (d *Decider) ask(state, questions Row, timeout time.Duration) map[string]answer {
	t := classifierTarget{url: d.URL}
	if d.KeyEnv != "" {
		key := os.Getenv(d.KeyEnv)
		if key == "" {
			return nil
		}
		t.headerName, t.headerVal = "authorization", "Bearer "+key
	}
	body := Row{"state": state, "questions": questions}
	if d.Model != "" {
		body["model"] = d.Model
	}
	var reply struct{ Answers map[string]answer }
	if !postJudge(t, body, timeout, true, &reply) {
		return nil
	}
	return reply.Answers
}

func (cfg *ClassifierConfig) askJSON(system, user string, timeout time.Duration, dst any) bool {
	t, err := resolveClassifier(cfg, true)
	if err != nil {
		return false
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	body := Row{"model": t.model, "max_tokens": 64, "temperature": 0, "system": system,
		"messages": []Row{{"role": "user", "content": user}}}
	var reply struct{ Content []struct{ Type, Text string } }
	if !postJudge(t, body, timeout, false, &reply) {
		return false
	}
	var text strings.Builder
	for _, b := range reply.Content {
		if b.Type == "text" || b.Type == "" {
			text.WriteString(b.Text)
		}
	}
	s := text.String()
	start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	return start >= 0 && end > start && json.Unmarshal([]byte(s[start:end+1]), dst) == nil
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

func choice(instructions string, criteria map[string]string) map[string]any {
	return map[string]any{"type": "choice", "instructions": instructions, "criteria": criteria}
}

func clipped(s string) string {
	if len(s) <= maxChars {
		return s
	}
	return s[:maxChars/2] + "\n...\n" + s[len(s)-maxChars/2:]
}

var defaultTask = Task{Domain: "code", Tier: "mid", Source: "default"}

func classifyTask(prompt string, d *Decider, cls *ClassifierConfig, timeout time.Duration) (Task, string) {
	var t Task
	switch {
	case d.set():
		answers := d.ask(Row{"task": clipped(prompt)}, Row{
			"domain": choice("What domain of work is this task mainly?", domainCriteria),
			"tier":   choice("Which model tier does this task need?", tierCriteria),
		}, timeout)
		t = Task{Domain: answers["domain"].Choice, Tier: answers["tier"].Choice, Source: "decider"}
	case cls.set():
		var result struct{ Domain, Tier string }
		t.Source = "classifier"
		if cls.askJSON(taskClassifierSystem, clipped(prompt), timeout, &result) {
			t.Domain, t.Tier = normChoice(result.Domain), normChoice(result.Tier)
		}
	default:
		return defaultTask, ""
	}
	if !slices.Contains(Domains, t.Domain) || IsTiered(t.Domain) && Efforts[t.Tier] == "" {
		return Task{}, t.Source + " unavailable; supply a domain and tier"
	}
	if !IsTiered(t.Domain) {
		t.Tier = ""
	}
	return t, ""
}

// HeuristicLabel derives a served ID's structural family prefix from its name
// without hardcoded brand tables, codenames, or tier guesses: Claude Code's
// native tier aliases resolve to "claude", and every other model takes the
// leading alphabetic prefix of its bare ID (e.g. Qwen/Qwen4-35B -> "qwen").
func HeuristicLabel(model string) Label {
	name := modelid.TierWord(strings.TrimSpace(model))
	if slices.Contains(modelid.TierWords, name) {
		return Label{Family: "claude"}
	}
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	tok := name
	if i := strings.IndexAny(name, "-_."); i >= 0 {
		tok = name[:i]
	}
	if i := strings.IndexFunc(tok, func(r rune) bool { return !unicode.IsLetter(r) }); i > 0 {
		return Label{Family: tok[:i]}
	}
	if tok != "" {
		return Label{Family: tok}
	}
	return Label{Family: "unknown"}
}

func choiceBool(a answer) *bool {
	if a.Choice != "yes" && a.Choice != "no" {
		return nil
	}
	return new(a.Choice == "yes")
}

func labelCachePath(model string) string { return hashedJSONPath("labels", model) }

// Refresh old judgments only on live lookups. Keep the last restriction
// on offline reads or failed refreshes; manual overrides are applied later.
func labelModel(model string, d *Decider, cls *ClassifierConfig, timeout time.Duration, readOnly bool) Label {
	path := labelCachePath(model)
	var prior, next Label
	if !readJSON(path, &prior) || prior.Family == "" || prior.Source == "" || Efforts[prior.Tier] == "" {
		prior = HeuristicLabel(model)
	} else if info, err := os.Stat(path); err == nil && prior.Vision != nil && time.Since(info.ModTime()) < labelTTL {
		return prior
	}
	switch {
	case readOnly || timeout <= 0:
		return prior
	case d.set():
		a := d.ask(Row{"model": model}, Row{
			"tier":      choice("Which is the hardest task tier this model does reliably?", tierCriteria),
			"vision":    choice("Can this model inspect images, screenshots, PDFs or video?", visionCriteria),
			"image_gen": choice("Is this an image-generation model rather than a general text/chat model?", imageGenCriteria),
		}, timeout)
		next = Label{Family: prior.Family, Tier: a["tier"].Choice, Source: "decider", Vision: choiceBool(a["vision"]), ImageGen: choiceBool(a["image_gen"])}
	case cls.set():
		if !cls.askJSON(labelClassifierSystem, "Model ID: "+model, timeout, &next) {
			return prior
		}
		next.Family, next.Tier, next.Source = normChoice(next.Family), normChoice(next.Tier), "classifier"
	}
	if next.Family == "" || Efforts[next.Tier] == "" {
		return prior
	}
	_ = writeJSON(path, next)
	return next
}

func judgeFailure(d *Decider, cls *ClassifierConfig, text string, timeout time.Duration) string {
	var out struct{ Kind string }
	if d.set() {
		a := d.ask(Row{"error": clipped(text)}, Row{"kind": choice("What kind of failure caused this failed LLM run?", failureCriteria)}, timeout)
		out.Kind = a["kind"].Choice
	} else if cls.set() {
		if !cls.askJSON(failureClassifierSystem, clipped(text), timeout, &out) {
			return ""
		}
		out.Kind = normChoice(out.Kind)
	}
	if failureCriteria[out.Kind] == "" {
		return ""
	}
	return out.Kind
}
