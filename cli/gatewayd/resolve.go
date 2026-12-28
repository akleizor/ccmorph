package gatewayd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	failureKept  = time.Minute
	subTokenKept = 5 * time.Minute
)

var (
	anthropicURL = &url.URL{Scheme: "https", Host: "api.anthropic.com"}
	errNotServed = errors.New("not served by the agent proxy")
)

type confStamp struct {
	mtime int64
	size  int64
}

type cachedConfMeta struct {
	stamp        confStamp
	typ          string
	env          []string
	tiers        map[string]string
	defaultModel string
}

type heldBridge struct {
	b    *bridge.SharedBridge
	auth string
}

type nonGWTarget struct {
	once    sync.Once
	t       agentproxy.Target
	err     error
	at      time.Time
	stamp   confStamp
	sub     bool
	sb      *bridge.SharedBridge
	sbAuth  string
	evicted bool
}

func servesProfileType(typ string) bool {
	return typ == "token" || typ == "apikey" || typ == "proxy" || typ == "provider" || typ == "sub"
}

func envGet(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):], true
		}
	}
	return "", false
}

func envDrop(env []string, key string) []string {
	prefix := key + "="
	out := env[:0]
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func nativeBase(base string) (string, bool) {
	if base == "" {
		return "https://api.anthropic.com", true
	}
	return base, util.NativeBase(base)
}

func bridgeGone(sb *bridge.SharedBridge) bool {
	if sb == nil {
		return false
	}
	pid, err := strconv.Atoi(sb.PID)
	return err == nil && pid > 0 && proc.Probe(pid) == proc.Gone
}

func loadProfileTargetMeta(dir, profiles, word string, stamp confStamp) (*cachedConfMeta, error) {
	typ, env, err := util.ProfileEnv(dir, profiles, word, func(string) {})
	if err != nil {
		return nil, err
	}
	tiers := map[string]string{}
	for _, tier := range modelid.TierWords {
		if v, ok := envGet(env, modelid.TierEnvKey(tier)); ok && v != "" {
			tiers[tier] = v
		}
	}
	defaultModel, _ := envGet(env, "ANTHROPIC_MODEL")
	if defaultModel == "" {
		if f, err := profile.Read(dir, word, false, profile.Defaults(), func(string) {}); err == nil {
			defaultModel = f["model"]
		}
	}
	return &cachedConfMeta{
		stamp:        stamp,
		typ:          typ,
		env:          env,
		tiers:        tiers,
		defaultModel: modelid.TrimWindowMarker(defaultModel),
	}, nil
}

func targetFromMeta(meta *cachedConfMeta) (agentproxy.Target, error) {
	if !servesProfileType(meta.typ) {
		return agentproxy.Target{}, errNotServed
	}
	t := agentproxy.Target{
		Base:         anthropicURL,
		Tiers:        make(map[string]string, len(meta.tiers)),
		DefaultModel: meta.defaultModel,
	}
	for k, v := range meta.tiers {
		t.Tiers[k] = v
	}
	return t, nil
}

func adapterModelHint(t agentproxy.Target, pick agentproxy.Pick) string {
	hint := agentproxy.Pick{Word: pick.Word, Model: pick.Model}
	adapterModel, _ := t.Spec().AdapterModel(hint)
	if modelid.IsTier(adapterModel) {
		hint.Model = ""
		adapterModel, _ = t.Spec().AdapterModel(hint)
		if modelid.IsTier(adapterModel) {
			adapterModel = ""
		}
	}
	return adapterModel
}

func prepareGatewayTarget(env []string, t agentproxy.Target, word string) (agentproxy.Target, bool, error) {
	t.Key, _ = envGet(env, "ANTHROPIC_API_KEY")
	base, _ := envGet(env, "ANTHROPIC_BASE_URL")
	b, native := nativeBase(base)
	var err error
	if t.Base, err = url.Parse(b); err != nil || t.Base.Host == "" {
		return agentproxy.Target{}, false, fmt.Errorf("profile %s has no usable base URL", word)
	}
	return t, native, nil
}

func defaultClaudeAuthCtx(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "claude", append([]string{"auth"}, args...)...)
	env := os.Environ()
	for _, k := range append(slices.Clone(profile.BackendEnv), "CLAUDE_SECURESTORAGE_CONFIG_DIR") {
		env = envDrop(env, k)
	}
	cmd.Env = append(env, "CLAUDE_CONFIG_DIR="+dir)
	return cmd
}

func subToken(dir string, read func(string) (string, string, error), auth func(context.Context, string, ...string) *exec.Cmd) (string, error) {
	tok, _, err := read(dir)
	if err == nil || !strings.Contains(err.Error(), "expired") {
		return tok, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := auth(ctx, dir, "status")
	cmd.WaitDelay = time.Second
	_ = cmd.Run()
	tok, _, err = read(dir)
	return tok, err
}

func acquireBridge(dir, core, logPath, name string, errw io.Writer) (*bridge.SharedBridge, error) {
	bin, why := bridge.BridgeDriverForConf(filepath.Join(dir, name+".conf")).CheckPrereq(dir, name)
	if why != "" {
		return nil, errors.New(why)
	}
	root := filepath.Join(dir, "auth")
	auth := filepath.Join(root, name)
	start := func() (pid, port, key, tmp string, ok bool) {
		cmd := exec.Command(core, "util", "bridge-start", name, bin, auth, logPath)
		cmd.Stderr = errw
		out, err := cmd.Output()
		if err != nil {
			return "", "", "", "", false
		}
		for _, line := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(line, "=")
			switch k {
			case "PID":
				pid = v
			case "PORT":
				port = v
			case "KEY":
				key = v
			case "TMPDIR":
				tmp = v
			}
		}
		return pid, port, key, tmp, true
	}
	b, ok, err := bridge.AcquireBridge(root, name, start)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, bridge.ErrBridgeNotStarted
	}
	return b, nil
}

func resolveNonGatewayTarget(typ string, env []string, t agentproxy.Target, dir, profiles, core, logPath, word string, authCmd func(context.Context, string, ...string) *exec.Cmd) (agentproxy.Target, *bridge.SharedBridge, string, error) {
	switch typ {
	case "sub":
		tok, err := subToken(filepath.Join(profiles, word), quota.SubscriptionToken, authCmd)
		if err != nil {
			return agentproxy.Target{}, nil, "", err
		}
		t.OAuth = tok
		return t, nil, "", nil
	case "token":
		if t.OAuth, _ = envGet(env, "CLAUDE_CODE_OAUTH_TOKEN"); t.OAuth == "" {
			return agentproxy.Target{}, nil, "", errors.New("no OAuth token")
		}
		return t, nil, "", nil
	case "provider":
		b, err := acquireBridge(dir, core, logPath, word, io.Discard)
		if err != nil {
			return agentproxy.Target{}, nil, "", err
		}
		auth := filepath.Join(dir, "auth", word)
		t.Base, t.Key = &url.URL{Scheme: "http", Host: "127.0.0.1:" + b.Port}, b.Key
		return t, b, auth, nil
	default:
		return agentproxy.Target{}, nil, "", fmt.Errorf("unsupported profile type %q", typ)
	}
}

func (d *Server) loadCachedConfMeta(word string, stamp confStamp) (*cachedConfMeta, error) {
	d.mu.Lock()
	meta := d.confMeta[word]
	d.mu.Unlock()
	if meta != nil && meta.stamp == stamp {
		return meta, nil
	}
	meta, err := loadProfileTargetMeta(d.stateDir, d.profileDirs, word, stamp)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.confMeta[word] = meta
	d.mu.Unlock()
	return meta, nil
}

func (d *Server) resolveGatewayPick(meta *cachedConfMeta, t agentproxy.Target, pick agentproxy.Pick) (agentproxy.Target, error) {
	t, native, err := prepareGatewayTarget(meta.env, t, pick.Word)
	if err != nil || native {
		return t, err
	}
	leaseID, port, err := d.AcquireProfile(pick.Word, adapterModelHint(t, pick), "subagent", 0)
	if err != nil {
		return agentproxy.Target{}, err
	}
	t.Base = &url.URL{Scheme: "http", Host: "127.0.0.1:" + port}
	if _, err := t.Spec().AdapterModel(pick); err != nil {
		d.ReleaseLease(leaseID)
		return agentproxy.Target{}, err
	}
	var once sync.Once
	t.Release = func() { once.Do(func() { d.ReleaseLease(leaseID) }) }
	return t, nil
}

func nonGWNeedsRefresh(e *nonGWTarget, stamp confStamp) bool {
	if e == nil || e.stamp != stamp {
		return true
	}
	if e.err != nil && time.Since(e.at) > failureKept {
		return true
	}
	if e.sub && time.Since(e.at) > subTokenKept {
		return true
	}
	return bridgeGone(e.sb)
}

func (d *Server) resolveNonGatewayPick(word string, stamp confStamp, meta *cachedConfMeta, t agentproxy.Target, core, logPath string, authCmd func(context.Context, string, ...string) *exec.Cmd) (agentproxy.Target, error) {
	var deadBridge heldBridge
	d.mu.Lock()
	e := d.nonGW[word]
	if nonGWNeedsRefresh(e, stamp) {
		if e != nil && e.sb != nil {
			deadBridge = heldBridge{b: e.sb, auth: e.sbAuth}
			d.bridges = slices.DeleteFunc(d.bridges, func(hb heldBridge) bool { return hb.b == e.sb })
		}
		e = &nonGWTarget{stamp: stamp}
		d.nonGW[word] = e
	}
	d.mu.Unlock()
	if deadBridge.b != nil {
		deadBridge.b.Release(deadBridge.auth)
	}

	e.once.Do(func() {
		res, sb, sbAuth, rerr := resolveNonGatewayTarget(meta.typ, meta.env, t, d.stateDir, d.profileDirs, core, logPath, word, authCmd)
		d.mu.Lock()
		if sb != nil {
			d.bridges = append(d.bridges, heldBridge{b: sb, auth: sbAuth})
		}
		e.t, e.err, e.at, e.sub, e.sb, e.sbAuth = res, rerr, time.Now(), res.OAuth != "", sb, sbAuth
		d.mu.Unlock()
	})

	d.mu.Lock()
	res, rerr := e.t, e.err
	d.mu.Unlock()
	return res, rerr
}

// gatewayResolver returns the agentproxy.GatewayOptions.Resolve function for
// `ccmorph serve`. Gateway apikey profiles resolve directly to in-process
// adapter.Instances owned by d (zero child adapter/translator/tether/route-hold).
func (d *Server) gatewayResolver(core, logPath string, authCmd func(context.Context, string, ...string) *exec.Cmd) func(agentproxy.Pick) (agentproxy.Target, error) {
	if authCmd == nil {
		authCmd = defaultClaudeAuthCtx
	}
	if logPath == "" {
		logPath = os.DevNull
	}
	return func(pick agentproxy.Pick) (agentproxy.Target, error) {
		stamp, err := d.statProfileStamp(pick.Word)
		if err != nil {
			return agentproxy.Target{}, err
		}
		meta, err := d.loadCachedConfMeta(pick.Word, stamp)
		if err != nil {
			return agentproxy.Target{}, err
		}
		t, err := targetFromMeta(meta)
		if err != nil {
			return agentproxy.Target{}, err
		}
		if meta.typ == "apikey" || meta.typ == "proxy" {
			return d.resolveGatewayPick(meta, t, pick)
		}
		return d.resolveNonGatewayPick(pick.Word, stamp, meta, t, core, logPath, authCmd)
	}
}
