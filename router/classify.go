package router

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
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

type answer struct {
	Choice string   `json:"choice"`
	Noul   *float64 `json:"noul"`
}

// ask sends one decision request. No proxy and no redirect: a key never follows a 3xx.
func (d *Decider) ask(state, questions map[string]any, timeout time.Duration) (map[string]answer, error) {
	if d == nil || d.URL == "" {
		return nil, errors.New("no decider")
	}
	payload := map[string]any{"state": state, "questions": questions}
	if d.Model != "" {
		payload["model"] = d.Model
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", d.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	if d.KeyEnv != "" {
		key := os.Getenv(d.KeyEnv)
		if key == "" {
			return nil, errors.New("decider key is not set")
		}
		req.Header.Set("authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("decider answered " + resp.Status)
	}
	var out struct {
		Answers map[string]answer `json:"answers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Answers == nil {
		return nil, errors.New("decider returned invalid answers")
	}
	return out.Answers, nil
}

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
	if d.set() {
		a, err := d.ask(map[string]any{"task": clipped(prompt)}, map[string]any{
			"domain": choice("What domain of work is this task mainly?", domainCriteria),
			"tier":   choice("Which model tier does this task need?", tierCriteria),
		}, timeout)
		domain, tier := a["domain"].Choice, a["tier"].Choice
		if err == nil && slices.Contains(Domains, domain) && (!IsTiered(domain) || Efforts[tier] != "") {
			if !IsTiered(domain) {
				tier = ""
			}
			return Task{Domain: domain, Tier: tier, Source: "decider"}, ""
		}
		return defaultTask, "decider unavailable; used default code/mid"
	}
	if cls.set() {
		if t, err := classifyWithProfile(cls, prompt, timeout); err == nil {
			return t, ""
		}
		return defaultTask, "classifier unavailable; used default code/mid"
	}
	return defaultTask, ""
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

func labelCachePath(model string) string {
	sum := sha256.Sum256([]byte(model))
	return filepath.Join(routerDir(), "labels", hex.EncodeToString(sum[:])+".json")
}

var (
	visionCriteria = map[string]string{
		"yes": "The model can inspect images, screenshots, PDFs or video.",
		"no":  "Text-only or cannot inspect images.",
	}
	imageGenCriteria = map[string]string{
		"yes": "An image-generation model (generates/edits images rather than general chat).",
		"no":  "Not an image-generation-only model.",
	}
	effortCriteria = map[string]string{
		"yes": "The model accepts this effort level.",
		"no":  "The model rejects this effort level (for example, a thinking-only model that rejects medium).",
	}
	failureCriteria = map[string]string{
		"quota":   "Rate limit, quota, usage limit, credit or budget exhausted.",
		"auth":    "Authentication or authorization failure (invalid key, unauthorized, forbidden, login required).",
		"timeout": "Request timed out or deadline exceeded.",
		"error":   "Any other failure.",
	}
)

// labelModel labels an unseen served ID once via the decider or profile
// classifier (tier, vision, image_gen) and caches only judged answers (with
// Source and Vision set). Legacy cache entries without Source or Vision count
// as misses so they are re-judged once in place.
// readOnly stops before both network calls and cache writes (#1212).
func labelModel(model string, d *Decider, cls *ClassifierConfig, timeout time.Duration, readOnly bool) Label {
	path := labelCachePath(model)
	var hit Label
	hasHit := readJSON(path, &hit) && hit.Family != "" && hit.Source != "" && Efforts[hit.Tier] != ""
	if hasHit && hit.Vision != nil {
		return hit
	}
	l := HeuristicLabel(model)
	if hasHit {
		l = hit
	}
	if readOnly || timeout <= 0 {
		return l
	}
	switch {
	case d.set():
		questions := map[string]any{
			"tier":      choice("Which is the hardest task tier this model does reliably?", tierCriteria),
			"vision":    choice("Can this model inspect images, screenshots, PDFs or video?", visionCriteria),
			"image_gen": choice("Is this an image-generation model rather than a general text/chat model?", imageGenCriteria),
		}
		for _, e := range profile.Efforts {
			questions["effort_"+e] = choice("Does this model accept effort "+e+"?", effortCriteria)
		}
		a, err := d.ask(map[string]any{"model": model}, questions, timeout)
		if err == nil && Efforts[a["tier"].Choice] != "" {
			var vis *bool
			if vc := a["vision"].Choice; vc == "yes" || vc == "no" {
				v := vc == "yes"
				vis = &v
			}
			var efforts []string
			for _, e := range profile.Efforts {
				if a["effort_"+e].Choice == "yes" {
					efforts = append(efforts, e)
				}
			}
			l = Label{
				Family:   l.Family,
				Tier:     a["tier"].Choice,
				Source:   "decider",
				Vision:   vis,
				ImageGen: a["image_gen"].Choice == "yes",
				Efforts:  constrainEfforts(efforts),
			}
			_ = writeJSON(path, l)
		}
	case cls.set():
		if got, err := labelWithProfile(cls, model, timeout); err == nil {
			got.Source = "classifier"
			l = got
			_ = writeJSON(path, l)
		}
	}
	return l
}

// judgeFailure asks the configured decider or classifier to classify a failed
// run's error text when no HTTP status code or transport signal already did.
func judgeFailure(d *Decider, cls *ClassifierConfig, text string, timeout time.Duration) string {
	switch {
	case d.set():
		a, err := d.ask(map[string]any{"error": clipped(text)}, map[string]any{
			"kind": choice("What kind of failure caused this failed LLM run?", failureCriteria),
		}, timeout)
		if err == nil && failureCriteria[a["kind"].Choice] != "" {
			return a["kind"].Choice
		}
	case cls.set():
		if kind, err := classifyFailureWithProfile(cls, text, timeout); err == nil {
			return kind
		}
	}
	return ""
}
