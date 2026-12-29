package router

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

type event struct {
	AgentPath  string          `json:"agent_transcript_path"`
	Tool       string          `json:"tool_name"`
	ID         string          `json:"tool_use_id"`
	Agent      string          `json:"agent_id"`
	Session    string          `json:"session_id"`
	Transcript string          `json:"transcript_path"`
	Input      object          `json:"tool_input"`
	Response   json.RawMessage `json:"tool_response"`
	Message    string          `json:"last_assistant_message"`
	Interrupt  bool            `json:"is_interrupt"`
	Error      any
	Status     string
	Cwd        string
}

func str(m object, k string) string { v, _ := m[k].(string); return v }
func parseDirectiveHead(r *Request, w string, seen map[string]bool, bad error) error {
	name, value, slash := strings.Cut(w, "/")
	if name == "" || slash && value == "" {
		return bad
	}
	if metrics[name] != "" {
		if _, err := fields(name); err == nil {
			return bad
		}
		r.domain, r.tier = name, value
		seen["domain"], seen["tier"] = true, slash
		return nil
	}
	r.profile, r.model = name, value
	seen["profile"], seen["model"] = true, slash
	return nil
}

func directive(r *Request) error {
	line, body, _ := strings.Cut(r.prompt, "\n")
	parts := strings.Fields(line)
	if len(parts) == 0 || parts[0] != "@ccmorph" {
		return nil
	}
	bad := errors.New("invalid or ambiguous @ccmorph directive")
	r.prompt = body
	seen := make(map[string]bool)
	for i, w := range parts[1:] {
		k, v, kv := strings.Cut(w, "=")
		if !kv && i == 0 {
			if err := parseDirectiveHead(r, w, seen, bad); err != nil {
				return err
			}
			continue
		}
		ptr := map[string]*string{"profile": &r.profile, "model": &r.model, "domain": &r.domain, "tier": &r.tier, "effort": &r.effort}[k]
		if ptr == nil || seen[k] || v == "" {
			return bad
		}
		*ptr = v
		seen[k] = true
	}
	if !validDirectiveTarget(*r) {
		return bad
	}
	r.mode.fullPin = seen["profile"] && seen["model"]
	return nil
}

func validDirectiveTarget(r Request) bool {
	if r.profile != "" {
		return r.domain == "" && r.tier == ""
	}
	return r.domain != "" && r.model == "" && metrics[r.domain] != ""
}

func frontmatter(cwd, name string) string {
	if name == "" || filepath.Base(name) != name {
		return ""
	}
	for _, root := range []string{filepath.Join(cwd, ".claude"), os.Getenv("CLAUDE_CONFIG_DIR"), paths.ClaudeHome()} {
		if root == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, "agents", name+".md"))
		if err != nil {
			continue
		}
		header, ok := strings.CutPrefix(strings.ReplaceAll(string(b), "\r\n", "\n"), "---\n")
		if !ok {
			return ""
		}
		for _, line := range strings.Split(header, "\n") {
			if line == "---" {
				break
			}
			if v, ok := strings.CutPrefix(line, "model:"); ok {
				v, _, _ = strings.Cut(v, "#")
				return strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
		break
	}
	return ""
}
func resolvePreModel(ev event, in object, r *Request) (model string, fork bool, err error) {
	name := str(in, "subagent_type")
	model = str(in, "model")
	if model == "" || model == "inherit" {
		model = frontmatter(ev.Cwd, name)
	}
	fork = name == "fork"
	if fork && r.profile == "" {
		if r.homeModel == "" || model != "" && model != "inherit" {
			return "", false, errors.New("unknown fork model or conflicting model override")
		}
		model = r.homeModel
	}
	if !r.mode.fullPin && model != "" && model != "inherit" {
		r.model = model
		r.profile = cmp.Or(r.profile, r.home)
	}
	return model, fork, nil
}

func resolveEdgeTarget(ctx context.Context, word, account, bridge string, port int) (string, error) {
	switch word {
	case account:
		return "account", nil
	case agentproxy.EdgeRoute(bridge, port):
		return "route", nil
	default:
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := proc.Run(ctx, "ccmorph-rc", word, "--as", account, "--switch", "--rehand"); err != nil {
			return "", fmt.Errorf("edge cannot hold %s: %w", word, err)
		}
		return word, nil
	}
}

func applyProxyPin(r Request, ev event, in object, o *Option, account, bridge string, port int, fork bool) error {
	dir, word := os.Getenv(agentproxy.DirEnv), o.Profile
	if r.mode.edge {
		dir = filepath.Join(bridge, "agents")
		var err error
		word, err = resolveEdgeTarget(context.Background(), word, account, bridge, port)
		if err != nil {
			return err
		}
	}
	if dir == "" {
		return errors.New("no agent proxy or edge")
	}
	delete(in, "model")
	if modelid.IsTier(o.Model) {
		if fork || os.Getenv(modelid.TierEnvKey(o.Model)) != "" {
			return errors.New("need a concrete model")
		}
		in["model"] = o.Model
	}
	marker := agentproxy.NewPinMarker()
	if err := agentproxy.LeaveMarkedPick(dir, ev.Session, marker, agentproxy.Pick{Word: word, Model: o.Model, Strict: true}); err != nil {
		return err
	}
	in["prompt"] = agentproxy.AppendPinMarker(r.prompt, marker)
	return nil
}

func applyPrePick(r Request, ev event, in object, o *Option, model, account, bridge string, port int, fork bool) error {
	in["prompt"], in["effort"] = r.prompt, o.Effort
	direct := !r.mode.edge && r.home == o.Profile
	switch {
	case direct && !r.mode.fullPin && model != "" && o.matches(model): // authorized native passthrough
		return nil
	case direct && !fork && len(o.details.aliases) > 0:
		in["model"] = o.details.aliases[0]
		if slices.Contains(o.details.aliases, r.model) {
			in["model"] = r.model
		}
		return nil
	default:
		return applyProxyPin(r, ev, in, o, account, bridge, port, fork)
	}
}

func (rt routerRuntime) pre(c Config, ev event) (object, error) {
	in := ev.Input
	r := Request{prompt: str(in, "prompt"), effort: str(in, "effort"), mode: requestMode{native: true}}
	if err := directive(&r); err != nil {
		return nil, err
	}
	if !c.Enabled && r.profile == "" {
		return nil, nil
	}
	if in == nil {
		return nil, errors.New("missing agent input")
	}
	if str(in, "resume") != "" {
		if r.profile != "" || r.domain != "" {
			return nil, errors.New("cannot reroute a resumed agent")
		}
		return nil, nil
	}
	account := filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR"))
	bridge := filepath.Join(paths.ProfileRoot(), "profiles", ".rc-bridge")
	port, ok := util.LoopbackProxyPort()
	r.home, r.homeModel = account, util.TranscriptModel(ev.Transcript)
	r.mode.edge = ok && os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != ""
	if r.mode.edge {
		r.home = agentproxy.EdgeSessionProfile(bridge, ev.Session, account, port)
	}
	model, fork, err := resolvePreModel(ev, in, &r)
	if err != nil {
		return nil, err
	}
	d, err := rt.resolve(context.Background(), c, &r)
	if err != nil {
		return nil, err
	}
	o := d.Pick
	if err := applyPrePick(r, ev, in, o, model, account, bridge, port, fork); err != nil {
		return nil, err
	}
	if ev.ID != "" {
		v := d.start(ev.ID, 1)
		err = changeState(v.Start, func(m map[string]record) error {
			m["pending:"+ev.ID] = record{Until: v.Start + week, Pending: &v, Session: ev.Session}
			return nil
		})
	}
	return object{"updatedInput": in, "additionalContext": "router: " + o.key() + " · effort " + o.Effort}, err
}

type hookResp struct {
	Status, AgentID string
	Error           any
	IsError         bool `json:"is_error"`
	Usage           usage
}

func (rt routerRuntime) runPreHook(decodeErr error, ev event, out io.Writer) error {
	c, e := LoadConfig()
	var msg object
	err := cmp.Or(decodeErr, e)
	if err == nil {
		msg, err = rt.pre(c, ev)
	}
	if err != nil {
		msg = object{"permissionDecision": "deny", "permissionDecisionReason": "ccmorph: " + err.Error()}
	}
	if msg == nil {
		return nil
	}
	msg["hookEventName"] = "PreToolUse"
	return json.NewEncoder(out).Encode(object{"hookSpecificOutput": msg})
}

func accumulateTranscriptUsage(path string, dst *usage) {
	f, ok := util.OpenTranscript(path)
	if !ok {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	turns := map[string]usage{}
	for sc.Scan() {
		var row struct {
			Message struct {
				ID    string
				Usage usage
			}
		}
		if json.Unmarshal(sc.Bytes(), &row) == nil && row.Message.ID != "" {
			turns[row.Message.ID] = row.Message.Usage
		}
	}
	for _, u := range turns {
		dst.In, dst.Out = dst.In+u.In, dst.Out+u.Out
		dst.Read, dst.Write = dst.Read+u.Read, dst.Write+u.Write
	}
}

func settleHookPending(verb string, ev event, resp hookResp, now int64, m map[string]record, key string) error {
	rec := m[key]
	v := rec.Pending
	if v == nil {
		return nil
	}
	delete(m, key)
	if resp.Status == "async_launched" && resp.AgentID != "" {
		m["pending:"+resp.AgentID] = rec
		return nil
	}
	v.End, v.Usage = now, resp.Usage
	switch {
	case verb == "stopfailure":
		v.Failure = failure(fmt.Sprint(ev.Error), ev.Message, string(ev.Response))
	case ev.Interrupt:
		v.Failure = "aborted"
	case verb == "fail" || ev.Error != nil || resp.Error != nil || resp.IsError || slices.Contains([]string{"failed", "error"}, cmp.Or(resp.Status, ev.Status)):
		v.Failure = failure(fmt.Sprint(ev.Error), ev.Message, string(ev.Response))
	}
	return v.settle(m)
}

func settleStopFailureHooks(verb string, ev event, resp hookResp, now int64, m map[string]record) error {
	if ev.Agent != "" {
		return settleHookPending(verb, ev, resp, now, m, "pending:"+ev.Agent)
	}
	var keys []string
	for k, rec := range m {
		if ev.Session != "" && rec.Pending != nil && rec.Session == ev.Session && k == "pending:"+rec.Pending.ID {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		if err := settleHookPending(verb, ev, resp, now, m, k); err != nil {
			return err
		}
	}
	return nil
}

func (rt routerRuntime) hook(verb string, in io.Reader, out io.Writer) error {
	var ev event
	err := json.NewDecoder(in).Decode(&ev)
	if err == nil && verb != "stop" && verb != "stopfailure" && ev.Tool != "Agent" && ev.Tool != "Task" {
		return nil
	}
	if verb == "pre" {
		return rt.runPreHook(err, ev, out)
	}
	if err != nil {
		return err
	}
	var resp hookResp
	_ = json.Unmarshal(ev.Response, &resp)
	accumulateTranscriptUsage(ev.AgentPath, &resp.Usage)
	now := time.Now().Unix()
	return changeState(now, func(m map[string]record) error {
		if verb == "stopfailure" {
			return settleStopFailureHooks(verb, ev, resp, now, m)
		}
		key := "pending:" + ev.ID
		if ev.Agent != "" && m["pending:"+ev.Agent].Pending != nil {
			key = "pending:" + ev.Agent
		}
		return settleHookPending(verb, ev, resp, now, m, key)
	})
}
