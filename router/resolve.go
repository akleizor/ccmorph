package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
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

type object = map[string]any
type judge struct {
	URL     string `json:"url,omitempty"`
	Model   string `json:"model,omitempty"`
	KeyEnv  string `json:"key_env,omitempty"`
	Profile string `json:"profile,omitempty"`
}

var invalid = errors.New("classifier failed or returned invalid data")

func ask(ctx context.Context, c Config, key, text string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j := cmp.Or(c.Decider, c.Classifier)
	url, header, secret := j.URL, "Authorization", ""
	questions := object{}
	choice := func(name, options string) {
		criteria := map[string]string{}
		for _, v := range strings.Fields(options) {
			criteria[v] = v
		}
		questions[name] = object{"type": "choice", "criteria": criteria, "instructions": "Select the best " + name}
	}
	choice("tier", "small mid top")
	if key == "task" {
		choice("domain", "code mechanical writing search design vision")
	} else {
		choice("vision", "yes no")
		choice("image_gen", "yes no")
	}
	body := object{"state": object{key: text}, "questions": questions, "model": j.Model}
	if c.Decider == nil {
		f, err := fields(j.Profile)
		if err != nil || f["type"] != "apikey" {
			return invalid
		}
		url = strings.TrimSuffix(strings.TrimSuffix(cmp.Or(f["base_url"], "https://api.anthropic.com"), "/"), "/v1") + "/v1/messages"
		header, secret = "x-api-key", cmp.Or(f["api_key"], f["env.ANTHROPIC_API_KEY"])
		if secret == "" {
			header, secret = "Authorization", f["env.ANTHROPIC_AUTH_TOKEN"]
		}
		if strings.HasPrefix(secret, "keychain:") {
			secret, err = profile.KeychainGet(secret)
		}
		model := cmp.Or(j.Model, f["env."+modelid.TierEnvKey("haiku")], f["env.ANTHROPIC_SMALL_FAST_MODEL"], f["model"])
		if err != nil || secret == "" || model == "" {
			return invalid
		}
		system := "Classify task as JSON {domain:code|mechanical|writing|search|design|vision,tier:small|mid|top}. JSON only."
		if key == "model" {
			system = "Classify model ID as JSON with family, tier (small|mid|top), vision and image_gen (booleans for image input and image-only generation). JSON only."
		}
		body = object{"model": model, "max_tokens": 128, "system": system, "messages": []object{{"role": "user", "content": text}}}
	} else if j.KeyEnv != "" {
		secret = os.Getenv(j.KeyEnv)
		if secret == "" {
			return invalid
		}
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return invalid
	}
	if secret != "" {
		if header == "Authorization" {
			secret = "Bearer " + secret
		}
		req.Header.Set(header, secret)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return invalid
	}
	defer resp.Body.Close()
	var reply struct {
		Answers map[string]struct{ Choice string }
		Content []struct{ Text string }
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return invalid
	}
	if c.Decider == nil {
		for _, part := range reply.Content {
			if part.Text != "" {
				return json.Unmarshal([]byte(part.Text), dst)
			}
		}
		return invalid
	}
	result := object{}
	for k := range questions {
		v := reply.Answers[k].Choice
		if k == "domain" || k == "tier" {
			result[k] = v
		} else if v == "yes" || v == "no" {
			result[k] = v == "yes"
		}
	}
	b, _ = json.Marshal(result)
	return json.Unmarshal(b, dst)
}
func labels(c Config, o Option, state map[string]record) Label {
	fixed := cmp.Or(c.Labels[o.key()], c.Labels[o.Model], c.Labels[base(o.Model)])
	cached := cmp.Or(state["label:"+o.Model].Label, &Label{})
	family, _, _ := strings.Cut(filepath.Base(base(o.Model)), "-")
	tier := aliasTier(o.Model)
	if tier != "" {
		family = "claude"
	}
	for _, a := range modelid.TierWords {
		if strings.HasPrefix(base(o.Model), "claude-"+a+"-") || len(o.aliases) == 1 && a == o.aliases[0] {
			tier = aliasTier(a)
			break
		}
	}
	return Label{cmp.Or(fixed.Family, cached.Family, family), cmp.Or(fixed.Tier, tier, cached.Tier), cmp.Or(fixed.Vision, cached.Vision), cmp.Or(fixed.ImageGen, cached.ImageGen)}
}

func classifyRoutes(ctx context.Context, c Config, r *Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metric := taskMetric(*r)
	if metric == "" || tiered(r.domain) && level(r.tier) < 0 {
		return nil
	}
	minimum := floor(c, *r, metric)
	dirty := map[string]record{}
	for i, o := range r.routes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !eligibleForLabel(c, *r, o) {
			continue
		}
		if score, _ := r.scores[index(o.Model)].metric(metric, r.effort); score < minimum {
			continue
		}
		key := "label:" + o.Model
		hit := r.state[key]
		r.routes[i].Label = labels(c, o, r.state)
		if hit.Until > r.now || hit.Label == nil && r.routes[i].Tier != "" {
			continue
		}
		var l Label
		if err := ask(ctx, c, "model", o.Model, &l); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return invalid
		}
		if level(l.Tier) < 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return invalid
		}
		rec := record{Until: r.now + week, Label: &l}
		r.state[key] = rec
		dirty[key] = rec
		r.routes[i].Label = labels(c, o, r.state)
	}
	if !r.preview && len(dirty) > 0 {
		_ = changeState(r.now, func(m map[string]record) error {
			maps.Copy(m, dirty)
			return nil
		})
	}
	return nil
}

// Resolve freezes all external inputs before ranking. Explicit hints do not
// need a task classifier. Stored judgments never replace operator labels.
func Resolve(ctx context.Context, c Config, r *Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	now := time.Now()
	judgeOn := !r.noJudge && !r.fullPin && (c.Decider != nil || c.Classifier != nil)
	if judgeOn && (r.domain == "" || tiered(r.domain) && r.tier == "") {
		var t Task
		if err := ask(ctx, c, "task", r.prompt, &t); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Decision{}, ctxErr
			}
			return Decision{}, invalid
		}
		if metrics[t.Domain] == "" || tiered(t.Domain) && level(t.Tier) < 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Decision{}, ctxErr
			}
			return Decision{}, invalid
		}
		r.domain = cmp.Or(r.domain, t.Domain)
		if tiered(r.domain) {
			r.tier = cmp.Or(r.tier, t.Tier)
		}
	}
	r.domain = cmp.Or(r.domain, "code")
	if tiered(r.domain) {
		r.tier = cmp.Or(r.tier, "mid")
	} else if r.tier != "" {
		return Decision{}, errors.New("flat domain cannot have a tier")
	}
	if r.lang == "" && strings.ContainsFunc(r.prompt, func(v rune) bool { return unicode.Is(unicode.Han, v) }) {
		r.lang = "zh"
	}
	r.effort = cmp.Or(r.effort, map[string]string{"small": "low", "top": "high"}[r.tier], "medium")
	if !slices.Contains(profile.Efforts, r.effort) {
		return Decision{}, errors.New("invalid effort")
	}
	s, err := inventoryContext(ctx, c, *r, now)
	if err != nil {
		return Decision{}, err
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	r.snapshot = s
	if judgeOn {
		if err := classifyRoutes(ctx, c, r); err != nil {
			return Decision{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	d, err := Decide(c, *r)
	for err != nil && r.maxTier != "" && level(r.tier) > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Decision{}, ctxErr
		}
		r.tier = tiers[level(r.tier)-1]
		r.effort = map[string]string{"small": "low", "mid": "medium"}[r.tier]
		if judgeOn {
			if cerr := classifyRoutes(ctx, c, r); cerr != nil {
				return Decision{}, cerr
			}
		}
		d, err = Decide(c, *r)
	}
	if err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Decision{}, ctxErr
		}
	}
	return d, err
}
