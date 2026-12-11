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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

const maxChars = 7000

var kindCriteria = map[string]string{
	"writing":    "Write, rewrite, summarize or translate text.",
	"search":     "Find live information on the web.",
	"x":          "Find posts on X (Twitter).",
	"mechanical": "Read files, run checks, rename or make routine edits.",
	"code":       "Implement, debug, review or reason about code.",
	"design":     "Design a product, interface or visual direction.",
	"image_gen":  "Generate or edit an image, not just inspect one.",
	"vision":     "Inspect images, screenshots, scanned PDFs or video.",
}

var tierCriteria = map[string]string{
	"small": "Routine, bounded work with a clear answer or procedure.",
	"mid":   "Everyday work that needs reasoning and implementation.",
	"top":   "Hard, ambiguous or high-stakes work that needs the strongest model.",
}

// Decider is an optional typed-decision endpoint: it takes {state, questions}
// and answers {answers: {name: {choice|noul: ...}}}. Without one, keyword rules decide.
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

type rule struct {
	kind string
	re   *regexp.Regexp
}

// kindRules holds the keyword fallback rules when no decider or classifier
// answers. Gated capability kinds (search, x, image_gen) are intentionally
// omitted: those kinds admit only their configured families in Options, so a
// casual word like "latest", "research", or "create ... image" must never trap
// ordinary coding or writing prompts behind a family allowlist. Use --kind or
// a decider/classifier for gated kinds.
var kindRules = []rule{
	{"vision", regexp.MustCompile(`\b(screenshot|image|photo|picture|diagram|pdf|video)\b|截圖|圖片|相片|照片|圖表|影片`)},
	{"design", regexp.MustCompile(`\b(design|figma|mockup|interface|layout|ui|ux)\b|介面|版面|排版|設計稿`)},
	{"mechanical", regexp.MustCompile(`\b(rename|bulk|every file|all files|grep|list|format|move|copy|bump)\b|批量|全部檔案|所有文件|重新命名|格式化`)},
	{"code", regexp.MustCompile(`\b(fix|implement|refactor|debug|audit|review|bug|test|function|class|endpoint|code|architecture)\b|修復|重構|除錯|測試|程式碼|代碼|架構`)},
	{"writing", regexp.MustCompile(`\b(write|draft|rewrite|email|blog|readme|report|summari[sz]e|translate)\b|寫一篇|撰寫|改寫|翻譯|總結|摘要|報告|文章|短文`)},
}

var (
	hardWords = regexp.MustCompile(`\b(architecture|concurrency|race|security|migration|distributed|optimization|prove|from scratch)\b|架構設計|併發|競態|安全審計|分散式|從零開始`)
	easyWords = regexp.MustCompile(`\b(rename|typo|list|bump|format|one line|small|quick|simple|grep)\b|錯字|列出|一行|簡單|快速`)
)

// Heuristic is the keyword fallback when no decider answers.
func Heuristic(prompt string) Task {
	text := strings.ToLower(prompt)
	t := Task{Kind: "code", Tier: "mid", Source: "heuristic"}
	for _, r := range kindRules {
		if r.re.MatchString(text) {
			t.Kind = r.kind
			break
		}
	}
	if hardWords.MatchString(text) {
		t.Tier = "top"
	} else if easyWords.MatchString(text) {
		t.Tier = "small"
	}
	return t
}

var (
	hanRune    = regexp.MustCompile(`\p{Han}`)
	latinRune  = regexp.MustCompile(`\p{Latin}`)
	zhLanguage = regexp.MustCompile(`(?i)\b(chinese|cantonese|mandarin)\b|中文|粵語|廣東話|普通話`)
	// The language a brief asks the text to come out in: "into English",
	// "in Cantonese", "譯成英文".
	targetLanguage = regexp.MustCompile(`(?i)\b(?:into|in)\s+(\p{L}+)|(?:成|做|為|为)\s*(中文|粵語|廣東話|普通話|英文|英語|日文|韓文|法文|德文)`)
)

// writtenLang is "zh" when the text to write is Chinese. A named output
// language decides ("translate this Chinese article into English" is not);
// otherwise a brief mostly in Han characters, or one that names Chinese.
func writtenLang(prompt string) string {
	for _, m := range targetLanguage.FindAllStringSubmatch(prompt, -1) {
		lang := m[1] + m[2]
		if zhLanguage.MatchString(lang) {
			return "zh"
		}
		if hanRune.MatchString(lang) || latinRune.MatchString(lang) && languageWord.MatchString(lang) {
			return ""
		}
	}
	han := len(hanRune.FindAllStringIndex(prompt, -1))
	if han > len(latinRune.FindAllStringIndex(prompt, -1)) || zhLanguage.MatchString(prompt) {
		return "zh"
	}
	return ""
}

// languageWord tells a language after "in"/"into" from any other word there
// ("in a friendly tone", "into three parts").
var languageWord = regexp.MustCompile(`(?i)^(english|japanese|korean|french|german|spanish|italian|portuguese|russian|arabic|hindi|thai|vietnamese|indonesian|malay)$`)

// Classify asks the decider for kind and tier, or falls back to keyword rules with a note.
func Classify(prompt string, d *Decider, timeout time.Duration) (Task, string) {
	return classifyTask(prompt, d, nil, timeout)
}

func classifyTask(prompt string, d *Decider, cls *ClassifierConfig, timeout time.Duration) (Task, string) {
	if d.set() {
		a, err := d.ask(map[string]any{"task": clipped(prompt)}, map[string]any{
			"kind": choice("What kind of work is this task mainly?", kindCriteria),
			"tier": choice("Which model tier does this task need?", tierCriteria),
		}, timeout)
		if err == nil && slices.Contains(Kinds, a["kind"].Choice) && Efforts[a["tier"].Choice] != "" {
			return Task{Kind: a["kind"].Choice, Tier: a["tier"].Choice, Source: "decider"}, ""
		}
		return Heuristic(prompt), "decider unavailable; used keyword rules"
	}
	if cls.set() {
		if t, err := classifyWithProfile(cls, prompt, timeout); err == nil {
			return t, ""
		}
		return Heuristic(prompt), "classifier unavailable; used keyword rules"
	}
	return Heuristic(prompt), ""
}

var (
	tokenSplit = regexp.MustCompile(`[-_/.\s]+`)
	tierWords  = []string{"haiku", "sonnet", "opus", "luna", "terra", "sol", "mini", "nano", "flash", "lite", "small",
		"pro", "ultra", "max", "argon", "reasoner"}
	knownFamilies = []string{"claude", "gpt", "gemini", "grok", "qwen", "deepseek", "glm", "kimi"}
)

func tokens(model string) []string {
	return tokenSplit.Split(strings.ToLower(modelid.TrimWindowMarker(model)), -1)
}

// namedTier: a vendor tier word in the ID is the vendor's own label.
func namedTier(model string) bool {
	for _, t := range tokens(model) {
		if slices.Contains(tierWords, t) {
			return true
		}
	}
	return false
}

// HeuristicLabel reads family and tier from the served ID's own words.
func HeuristicLabel(model string) Label {
	toks := tokens(model)
	has := func(w ...string) bool {
		for _, t := range toks {
			if slices.Contains(w, t) {
				return true
			}
		}
		return false
	}
	for fam, aliases := range map[string][3]string{"claude": {"haiku", "sonnet", "opus"}, "gpt": {"luna", "terra", "sol"}} {
		for i, a := range aliases {
			if has(a) {
				return Label{Family: fam, Tier: Tiers[i]}
			}
		}
	}
	family := ""
	for _, f := range knownFamilies {
		for _, t := range toks {
			if strings.HasPrefix(t, f) {
				family = f
			}
		}
		if family != "" {
			break
		}
	}
	if family == "gemini" && has("flash") {
		family = "gemini-flash"
	}
	if family == "" {
		name := strings.ToLower(modelid.TrimWindowMarker(model))
		name = name[strings.LastIndex(name, "/")+1:]
		family = regexp.MustCompile(`[-_.]`).Split(name, 2)[0]
		if family == "" {
			family = "unknown"
		}
	}
	tier := "mid"
	if has("mini", "nano", "flash", "lite", "small") {
		tier = "small"
	} else if has("pro", "ultra", "max", "argon", "reasoner", "top") {
		tier = "top"
	}
	return Label{Family: family, Tier: tier}
}

// labelModel labels an unseen served ID once and caches it: the decider (or
// built-in profile classifier) when the ID names no tier, the ID's own words
// otherwise. readOnly stops before both network calls and the cache write, so a
// status preview has no side effect (#1212).
func labelModel(model string, d *Decider, cls *ClassifierConfig, timeout time.Duration, readOnly bool) Label {
	sum := sha256.Sum256([]byte(model))
	path := filepath.Join(routerDir(), "labels", hex.EncodeToString(sum[:])+".json")
	var hit Label
	if readJSON(path, &hit) && hit.Family != "" && Efforts[hit.Tier] != "" {
		return hit
	}
	l := HeuristicLabel(model)
	if readOnly {
		return l
	}
	if !namedTier(model) && timeout > 0 {
		switch {
		case d.set():
			criteria := map[string]string{l.Family: l.Family}
			for _, f := range append(knownFamilies, "gemini-flash") {
				criteria[f] = f
			}
			a, err := d.ask(map[string]any{"model": model}, map[string]any{
				"family": choice("Which model family does this served ID belong to?", criteria),
				"tier":   choice("Which tier is this model within its family?", tierCriteria),
			}, timeout)
			if err == nil && criteria[a["family"].Choice] != "" && Efforts[a["tier"].Choice] != "" {
				l = Label{Family: a["family"].Choice, Tier: a["tier"].Choice}
			}
		case cls.set():
			if got, err := labelWithProfile(cls, model, timeout); err == nil {
				l = got
			}
		}
	}
	_ = writeJSON(path, l)
	return l
}

// verdicts are the three things a finished answer can be. A format problem is
// the right work in the wrong shape: the model is not wrong, so it is not escalated.
var verdicts = map[string]string{
	"pass":   "The result does what the brief asked.",
	"wrong":  "The result is wrong, incomplete or does not do what the brief asked.",
	"format": "The work is right but its shape is not what the brief asked (format, length, language, missing wrapper).",
}

// checkResult asks the decider for the answer's verdict; "" when it cannot say.
// The decider read the answer, not its effect, so its verdict is weak evidence:
// an accepted result (merged, tests passed) outranks it in the ledger.
func checkResult(d *Decider, brief, result string) string {
	a, err := d.ask(map[string]any{"brief": clipped(brief), "result": clipped(result)}, map[string]any{
		"verdict": choice("Did the result do the brief?", verdicts),
	}, 3*time.Second)
	if err != nil || verdicts[a["verdict"].Choice] == "" {
		return ""
	}
	return a["verdict"].Choice
}
