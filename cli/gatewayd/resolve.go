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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

const (
	FailureKept  = time.Minute
	SubTokenKept = 5 * time.Minute
)

var (
	defaultAnthropicURL = url.URL{Scheme: "https", Host: "api.anthropic.com"}
	ErrNotServed        = errors.New("not served by the agent proxy")
)

// ConfStamp identifies the on-disk profile configuration used by a cached target.
type ConfStamp struct {
	ModUnixNano int64
	Size        int64
}

// CachedConfMeta is the profile metadata shared by session and daemon resolvers.
type CachedConfMeta struct {
	Stamp        ConfStamp
	Type         string
	Env          []string
	Tiers        map[string]string
	DefaultModel string
}

type heldBridge struct {
	b    *bridge.SharedBridge
	auth string
}

// ServesProfileType reports whether the agent proxy can carry this sign-in type.
func ServesProfileType(typ string) bool {
	return typ == "token" || typ == "apikey" || typ == "proxy" || typ == "provider" || typ == "sub"
}

func envGet(env []string, key string) (string, bool) { return wire.EnvGet(env, key) }

func envDrop(env []string, key string) []string { return wire.EnvDrop(env, key) }

// NativeBase fills the default Anthropic endpoint and reports whether it is native.
func NativeBase(base string) (string, bool) {
	if base == "" {
		return "https://api.anthropic.com", true
	}
	return base, util.NativeBase(base)
}

// BridgeGone reports whether a previously acquired provider bridge has exited.
func BridgeGone(sb *bridge.SharedBridge) bool {
	if sb == nil {
		return false
	}
	pid, err := strconv.Atoi(sb.PID)
	return err == nil && pid > 0 && proc.Probe(pid) == proc.Gone
}

// loadProfileTargetMeta reads the environment and model mapping for a profile.
func loadProfileTargetMeta(dir, profiles, word string, stamp ConfStamp) (*CachedConfMeta, error) {
	typ, env, err := util.ProfileEnv(dir, profiles, word, func(string) {})
	if err != nil {
		return nil, err
	}
	tiers := map[string]string{}
	for _, tier := range modelid.TierWords() {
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
	return &CachedConfMeta{
		Stamp:        stamp,
		Type:         typ,
		Env:          env,
		Tiers:        tiers,
		DefaultModel: modelid.TrimWindowMarker(defaultModel),
	}, nil
}

// targetFromMeta creates an independently owned target model map from metadata.
func targetFromMeta(meta *CachedConfMeta, base url.URL) (agentproxy.Target, error) {
	if !ServesProfileType(meta.Type) {
		return agentproxy.Target{}, ErrNotServed
	}
	t := agentproxy.Target{
		Base:         &base,
		Tiers:        make(map[string]string, len(meta.Tiers)),
		DefaultModel: meta.DefaultModel,
	}
	for k, v := range meta.Tiers {
		t.Tiers[k] = v
	}
	return t, nil
}

// AdapterModelHint resolves tier aliases before acquiring a cold-start adapter.
func AdapterModelHint(t agentproxy.Target, pick agentproxy.Pick) string {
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

// prepareGatewayTarget fills a gateway target and reports whether it needs no adapter.
func prepareGatewayTarget(env []string, t agentproxy.Target, word string) (agentproxy.Target, bool, error) {
	t.Key, _ = envGet(env, "ANTHROPIC_API_KEY")
	base, _ := envGet(env, "ANTHROPIC_BASE_URL")
	if util.NativeBase(base) {
		return t, true, nil
	}
	var err error
	if t.Base, err = url.Parse(base); err != nil || t.Base.Host == "" {
		return agentproxy.Target{}, false, fmt.Errorf("profile %s has no usable base URL", word)
	}
	return t, false, nil
}

// ClaudeAuthCmd isolates a Claude auth command from inherited backend credentials.
// Non-interactive subcommands (everything except browser `login`, which owns the
// foreground TTY) run in their own process group with group-kill cancellation
// and a 1 s pipe WaitDelay so wedged helpers cannot outlive a timeout or signal.
func ClaudeAuthCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "claude", append([]string{"auth"}, args...)...)
	env := os.Environ()
	for _, k := range append(profile.BackendEnv(), "CLAUDE_SECURESTORAGE_CONFIG_DIR") {
		env = envDrop(env, k)
	}
	cmd.Env = append(env, "CLAUDE_CONFIG_DIR="+dir)
	if len(args) == 0 || args[0] != "login" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		cmd.WaitDelay = time.Second
	}
	return cmd
}

// SubToken reads a subscription token, letting Claude refresh an expired sign-in.
func SubToken(dir string, read func(string) (string, string, error), auth func(context.Context, string, ...string) *exec.Cmd) (string, error) {
	tok, _, err := read(dir)
	if err == nil || !strings.Contains(err.Error(), "expired") {
		return tok, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := auth(ctx, dir, "status")
	_ = cmd.Run()
	tok, _, err = read(dir)
	return tok, err
}

// AcquireBridge starts or joins a provider bridge using the core executable at core.
// The caller owns releasing the returned bridge with the profile auth directory.
func AcquireBridge(ctx context.Context, dir, core, coreVersion, logPath, name string, errw io.Writer) (*bridge.SharedBridge, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bin, why := bridge.BridgeDriverForConf(filepath.Join(dir, name+".conf")).CheckPrereq(dir, name)
	if why != "" {
		return nil, errors.New(why)
	}
	root := filepath.Join(dir, "auth")
	auth := filepath.Join(root, name)
	start := func() (pid, port, key, tmp string, ok bool) {
		cmd := exec.CommandContext(ctx, core, "util", "bridge-start", name, bin, auth, logPath)
		cmd.Stderr = errw
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 3 * time.Second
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
	b, ok, err := bridge.AcquireBridge(ctx, root, name, coreVersion, start)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, bridge.ErrBridgeNotStarted
	}
	return b, nil
}

// resolveNonGatewayTarget resolves subscription, token, and provider targets.
// The caller owns releasing any returned provider bridge.
func resolveNonGatewayTarget(ctx context.Context, typ string, env []string, t agentproxy.Target, dir, profiles, core, coreVersion, logPath, word string, authCmd func(context.Context, string, ...string) *exec.Cmd) (agentproxy.Target, *bridge.SharedBridge, string, error) {
	switch typ {
	case "sub":
		tok, err := SubToken(filepath.Join(profiles, word), quota.SubscriptionToken, authCmd)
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
		b, err := AcquireBridge(ctx, dir, core, coreVersion, logPath, word, io.Discard)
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

func (d *Server) resolveGatewayPick(t agentproxy.Target, pick agentproxy.Pick) (agentproxy.Target, func() bool, error) {
	leaseID, port, err := d.AcquireProfile(pick.Word, AdapterModelHint(t, pick), daemonclient.RoleSubagent, 0)
	if err != nil {
		return agentproxy.Target{}, nil, err
	}
	t.Base = &url.URL{Scheme: "http", Host: "127.0.0.1:" + port}
	if _, err := t.Spec().AdapterModel(pick); err != nil {
		d.ReleaseLease(leaseID)
		return agentproxy.Target{}, nil, err
	}
	var once sync.Once
	t.Release = func() { once.Do(func() { d.ReleaseLease(leaseID) }) }
	return t, nil, nil
}
