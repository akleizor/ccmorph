package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func classifierRequest(j *judge, text string) (url, header, cred string, body object, err error) {
	f, err := fields(j.Profile)
	if err != nil || f["type"] != "apikey" {
		return "", "", "", nil, invalid
	}
	url = strings.TrimSuffix(strings.TrimSuffix(cmp.Or(f["base_url"], wire.AnthropicBaseURL), "/"), "/v1") + "/v1/messages"
	header, cred = "x-api-key", cmp.Or(f["api_key"], f["env.ANTHROPIC_API_KEY"])
	if cred == "" {
		header, cred = "Authorization", f["env.ANTHROPIC_AUTH_TOKEN"]
	}
	if profile.IsKeychainRef(cred) {
		cred, err = profile.KeychainGet(cred)
	}
	model := cmp.Or(j.Model, f["env."+modelid.TierEnvKey("haiku")], f["env.ANTHROPIC_SMALL_FAST_MODEL"], f["model"])
	if err != nil || cred == "" || model == "" {
		return "", "", "", nil, invalid
	}
	system := "Classify task as JSON {domain:code|mechanical|writing|search|design|vision,tier:small|mid|top}. JSON only."
	body = object{"model": model, "max_tokens": 128, "system": system, "messages": []object{{"role": "user", "content": text}}}
	return url, header, cred, body, nil
}

func ask(ctx context.Context, c Config, key, text string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	questions := object{}
	choice := func(name, options string) {
		criteria := map[string]string{}
		for _, v := range strings.Fields(options) {
			criteria[v] = v
		}
		questions[name] = object{"type": "choice", "criteria": criteria, "instructions": "Select the best " + name}
	}
	choice("tier", "small mid top")
	choice("domain", "code mechanical writing search design vision")
	j := cmp.Or(c.Decider, c.Classifier)
	var url, header, cred string
	var body object
	if c.Decider == nil {
		var err error
		url, header, cred, body, err = classifierRequest(j, text)
		if err != nil {
			return err
		}
	} else {
		url, header = j.URL, "Authorization"
		body = object{"state": object{key: text}, "questions": questions, "model": j.Model}
		if j.KeyEnv != "" {
			cred = os.Getenv(j.KeyEnv)
			if cred == "" {
				return invalid
			}
		}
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
		Transport:     netroute.Transport(proxyFn),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return cmp.Or(ctx.Err(), invalid)
	}
	defer resp.Body.Close()
	var reply struct {
		Answers map[string]struct{ Choice string }
		Content []struct{ Text string }
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) != nil {
		return cmp.Or(ctx.Err(), invalid)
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
	for _, a := range modelid.TierWords() {
		if strings.HasPrefix(base(o.Model), "claude-"+a+"-") || len(o.details.aliases) == 1 && a == o.details.aliases[0] {
			tier = aliasTier(a)
			break
		}
	}
	return Label{cmp.Or(fixed.Family, cached.Family, family), cmp.Or(fixed.Tier, tier, cached.Tier), cmp.Or(fixed.Vision, cached.Vision), cmp.Or(fixed.ImageGen, cached.ImageGen)}
}

func classifyTask(ctx context.Context, c Config, r *Request) error {
	needsTier := r.domain == "" || r.domain == "code" || r.domain == "mechanical"
	if r.domain != "" && (!needsTier || r.tier != "") {
		return nil
	}
	var t Task
	if err := ask(ctx, c, "task", r.prompt, &t); err != nil {
		return cmp.Or(ctx.Err(), invalid)
	}
	if metrics[t.Domain] == "" || (t.Domain == "code" || t.Domain == "mechanical") && level(t.Tier) < 0 {
		return cmp.Or(ctx.Err(), invalid)
	}
	r.domain = cmp.Or(r.domain, t.Domain)
	if level(t.Tier) >= 0 {
		r.tier = cmp.Or(r.tier, t.Tier)
	}
	return nil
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
	r.domain = cmp.Or(r.domain, "code")
	if r.domain == "code" || r.domain == "mechanical" {
		r.tier = cmp.Or(r.tier, "mid")
	} else if r.tier != "" && level(r.tier) < 0 {
		return Decision{}, errors.New("invalid tier")
	}
	if r.lang == "" && strings.ContainsFunc(r.prompt, func(v rune) bool { return unicode.Is(unicode.Han, v) }) {
		r.lang = "zh"
	}
	explicitEffort := r.effort != ""
	r.effort = cmp.Or(r.effort, map[string]string{"small": "low", "top": "high"}[r.tier], "medium")
	if !slices.Contains(profile.Efforts(), r.effort) {
		return Decision{}, errors.New("invalid effort")
	}
	s, err := rt.inventoryContext(ctx, c, *r, now)
	if err != nil {
		return Decision{}, err
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	r.snap = s
	d, err := Decide(c, *r)
	for err != nil && r.maxTier != "" && level(r.tier) > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Decision{}, ctxErr
		}
		r.tier = tiers[level(r.tier)-1]
		if !explicitEffort {
			r.effort = map[string]string{"small": "low", "mid": "medium"}[r.tier]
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
