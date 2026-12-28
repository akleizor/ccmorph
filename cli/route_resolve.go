package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/modelid"
)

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
	if !agentProxyServes(meta.typ) {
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

// adapterModelHint resolves tier aliases and profile default model= before
// acquiring a cold-start adapter so it never probes a bare alias like "opus".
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

// prepareGatewayTarget populates key and base URL for an apikey/proxy profile,
// reporting whether the endpoint is native Anthropic (no local adapter needed).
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

// resolveNonGatewayTarget resolves sub, token, and provider profiles. When a
// shared provider bridge is acquired, the caller owns tracking and releasing it.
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
		b, err := acquireBridge(dir, filepath.Dir(core), logPath, word, io.Discard)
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
