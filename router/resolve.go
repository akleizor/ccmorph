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

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

type object = map[string]any
type judge struct {
	URL     string `json:"url,omitempty"`
	Model   string `json:"model,omitempty"`
	KeyEnv  string `json:"key_env,omitempty"`
	Profile string `json:"profile,omitempty"`
}

var invalid = errors.New("classifier failed or returned invalid data")

func judgeQuestions(key string) object {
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
	return questions
}

func classifierRequest(j *judge, key, text string) (url, header, cred string, body object, err error) {
	f, err := fields(j.Profile)
	if err != nil || f["type"] != "apikey" {
		return "", "", "", nil, invalid
	}
	url = strings.TrimSuffix(strings.TrimSuffix(cmp.Or(f["base_url"], wire.AnthropicBaseURL), "/"), "/v1") + "/v1/messages"
	header, cred = "x-api-key", cmp.Or(f["api_key"], f["env.ANTHROPIC_API_KEY"])
	if cred == "" {
		header, cred = "Authorization", f["env.ANTHROPIC_AUTH_TOKEN"]
	}
	if strings.HasPrefix(cred, "keychain:") {
		cred, err = profile.KeychainGet(cred)
	}
	model := cmp.Or(j.Model, f["env."+modelid.TierEnvKey("haiku")], f["env.ANTHROPIC_SMALL_FAST_MODEL"], f["model"])
	if err != nil || cred == "" || model == "" {
		return "", "", "", nil, invalid
	}
	system := "Classify task as JSON {domain:code|mechanical|writing|search|design|vision,tier:small|mid|top}. JSON only."
	if key == "model" {
		system = "Classify model ID as JSON with family, tier (small|mid|top), vision and image_gen (booleans for image input and image-only generation). JSON only."
	}
	body = object{"model": model, "max_tokens": 128, "system": system, "messages": []object{{"role": "user", "content": text}}}
	return url, header, cred, body, nil
}

func prepareAsk(c Config, key, text string, questions object) (url, header, cred string, body object, err error) {
	j := cmp.Or(c.Decider, c.Classifier)
	if c.Decider == nil {
		return classifierRequest(j, key, text)
	}
	url, header = j.URL, "Authorization"
	body = object{"state": object{key: text}, "questions": questions, "model": j.Model}
	if j.KeyEnv != "" {
		cred = os.Getenv(j.KeyEnv)
		if cred == "" {
			return "", "", "", nil, invalid
		}
	}
	return url, header, cred, body, nil
}

type askReply struct {
	Answers map[string]struct{ Choice string }
	Content []struct{ Text string }
}

func decodeAskReply(c Config, questions object, reply askReply, dst any) error {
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
	b, _ := json.Marshal(result)
	return json.Unmarshal(b, dst)
}

func ask(ctx context.Context, c Config, key, text string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	questions := judgeQuestions(key)
	url, header, cred, body, err := prepareAsk(c, key, text, questions)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return invalid
	}
	if cred != "" {
		if header == "Authorization" {
			cred = "Bearer " + cred
		}
		req.Header.Set(header, cred)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", wire.AnthropicVersion)
	// The RC edge would replace the classifier's credential and model with its route's.
	proxyFn := http.ProxyFromEnvironment
	if netroute.IsFirstPartyHost(req.URL.Hostname()) && os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "" {
		if _, ok := util.LoopbackProxyPort(); ok {
			proxyFn = netroute.ProxyFromMap(util.LocalProxyEnv(paths.ProfileRoot()))
		}
	}
	client := http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{Proxy: proxyFn, TLSClientConfig: netroute.ExtraCAs()},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return cmp.Or(ctx.Err(), invalid)
	}
	defer resp.Body.Close()
	var reply askReply
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) != nil {
		return cmp.Or(ctx.Err(), invalid)
	}
	return decodeAskReply(c, questions, reply, dst)
}

func labels(c Config, o Option, state map[string]record) Label {
	fixed := cmp.Or(c.Labels[o.key()], c.Labels[o.Model], c.Labels[base(o.Model)])
	cached := cmp.Or(state["label:"+o.Model].Label, &Label{})
	family, _, _ := strings.Cut(filepath.Base(base(o.Model)), "-")
	tier := aliasTier(o.Model)
	if tier != "" {
		family = "claude"
	}
	for _, a := range modelid.TierWords() {
		if strings.HasPrefix(base(o.Model), "claude-"+a+"-") || len(o.details.aliases) == 1 && a == o.details.aliases[0] {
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
	for i, o := range r.snap.routes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !eligibleForLabel(c, *r, o) {
			continue
		}
		if score, _ := r.snap.scores[index(o.Model)].metric(metric, r.effort); score < minimum {
			continue
		}
		key := "label:" + o.Model
		hit := r.snap.state[key]
		r.snap.routes[i].Label = labels(c, o, r.snap.state)
		if hit.Until > r.snap.now || hit.Label == nil && r.snap.routes[i].Label.Tier != "" {
			continue
		}
		rec, err := classifyRoute(ctx, c, o.Model, r.snap.now)
		if err != nil {
			return err
		}
		r.snap.state[key] = rec
		dirty[key] = rec
		r.snap.routes[i].Label = labels(c, o, r.snap.state)
	}
	if !r.mode.preview && len(dirty) > 0 {
		_ = changeState(r.snap.now, func(m map[string]record) error {
			maps.Copy(m, dirty)
			return nil
		})
	}
	return nil
}

func classifyRoute(ctx context.Context, c Config, model string, now int64) (record, error) {
	var l Label
	if err := ask(ctx, c, "model", model, &l); err != nil || level(l.Tier) < 0 {
		return record{}, cmp.Or(ctx.Err(), invalid)
	}
	return record{Until: now + week, Label: &l}, nil
}

func classifyTask(ctx context.Context, c Config, r *Request) error {
	if r.domain != "" && (!tiered(r.domain) || r.tier != "") {
		return nil
	}
	var t Task
	if err := ask(ctx, c, "task", r.prompt, &t); err != nil {
		return cmp.Or(ctx.Err(), invalid)
	}
	if metrics[t.Domain] == "" || tiered(t.Domain) && level(t.Tier) < 0 {
		return cmp.Or(ctx.Err(), invalid)
	}
	r.domain = cmp.Or(r.domain, t.Domain)
	if tiered(r.domain) {
		r.tier = cmp.Or(r.tier, t.Tier)
	}
	return nil
}

func normalizeRequest(r *Request) error {
	r.domain = cmp.Or(r.domain, "code")
	if tiered(r.domain) {
		r.tier = cmp.Or(r.tier, "mid")
	} else if r.tier != "" {
		return errors.New("flat domain cannot have a tier")
	}
	if r.lang == "" && strings.ContainsFunc(r.prompt, func(v rune) bool { return unicode.Is(unicode.Han, v) }) {
		r.lang = "zh"
	}
	r.effort = cmp.Or(r.effort, map[string]string{"small": "low", "top": "high"}[r.tier], "medium")
	if !slices.Contains(profile.Efforts(), r.effort) {
		return errors.New("invalid effort")
	}
	return nil
}

func decideWithFallback(ctx context.Context, c Config, r *Request, judgeOn bool) (Decision, error) {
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

// resolve freezes all external inputs before ranking. Explicit hints do not
// need a task classifier. Stored judgments never replace operator labels.
func (rt routerRuntime) resolve(ctx context.Context, c Config, r *Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	now := time.Now()
	judgeOn := !r.mode.noJudge && !r.mode.fullPin && (c.Decider != nil || c.Classifier != nil)
	if judgeOn {
		if err := classifyTask(ctx, c, r); err != nil {
			return Decision{}, err
		}
	}
	if err := normalizeRequest(r); err != nil {
		return Decision{}, err
	}
	s, err := rt.inventoryContext(ctx, c, *r, now)
	if err != nil {
		return Decision{}, err
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	r.snap = s
	if judgeOn {
		if err := classifyRoutes(ctx, c, r); err != nil {
			return Decision{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	return decideWithFallback(ctx, c, r, judgeOn)
}
