package quota

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util"
)

// readKeychain is swapped by tests.
var readKeychain = util.ReadSigninKeychain

// tokenNoPlanUsage is a token profile's row whenever its read does not come back
// as usage. A pasted long-lived token is not allowed to read plan usage, and the
// endpoint's answer to it varies (403, then the rate limit repeated reads earn),
// so the row cannot follow the answer: it explains instead, the same wording in
// the text and JSON views on every run, never a cached reading (#270).
const tokenNoPlanUsage = "plan usage needs a Claude account profile (ccmorph add)"

// readClaude reads one Claude subscription or setup-token profile.
func readClaude(client *http.Client, name, token, plan string, tokenOnly bool) Entry {
	e := Entry{Profile: name, Kind: "claude", Plan: plan, Windows: []Window{}}
	req, _ := http.NewRequest("GET", usageURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	body, status, err := fetch(client, req)
	// A token's refusal varies (403, then 429 once repeated reads earn a rate
	// limit); its row must not, and no cached reading stands in for it (#270).
	if tokenOnly && (err != nil || status != 200) {
		e.Error = tokenNoPlanUsage
		return e
	}
	if v, ok := usageVerdict(e, status, err); !ok {
		return v
	}
	ws, werr := claudeWindows(body)
	if werr != nil {
		e.Error = werr.Error()
		return e
	}
	e.Windows = ws
	save(name, Reading{Plan: plan, Windows: ws, ReadAt: now().Unix()})
	fresh(&e)
	return e
}

type claudeWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

// claudeWindows reads the usage reply's plan windows. The reply carries either
// a `limits` array or the older five_hour/seven_day members; both are read, and
// a window the provider reported no percent for is dropped rather than guessed.
func claudeWindows(body []byte) ([]Window, error) {
	var u struct {
		Limits []struct {
			Kind     string   `json:"kind"`
			Percent  *float64 `json:"percent"`
			ResetsAt string   `json:"resets_at"`
		} `json:"limits"`
		FiveHour     *claudeWindow `json:"five_hour"`
		SevenDay     *claudeWindow `json:"seven_day"`
		SevenDayOpus *claudeWindow `json:"seven_day_opus"`
	}
	if json.Unmarshal(body, &u) != nil {
		return nil, errors.New("unreadable usage reply")
	}
	ws := []Window{}
	for _, l := range u.Limits {
		if l.Percent == nil {
			continue
		}
		id := windowID(l.Kind)
		used := *l.Percent / 100
		ws = append(ws, Window{ID: id, Label: windowLabel(id), Used: &used, ResetsAt: epoch(l.ResetsAt)})
	}
	if len(ws) == 0 {
		add := func(id string, w *claudeWindow) {
			if w == nil || w.Utilization == nil {
				return
			}
			used := *w.Utilization / 100
			ws = append(ws, Window{ID: id, Label: windowLabel(id), Used: &used, ResetsAt: epoch(w.ResetsAt)})
		}
		add("5h", u.FiveHour)
		add("7d", u.SevenDay)
		add("7d_opus", u.SevenDayOpus)
	}
	if len(ws) == 0 {
		return nil, errors.New("no plan windows reported")
	}
	return ws, nil
}

// windowID is the stable id `--json` carries; the text label is derived from it.
func windowID(kind string) string {
	switch kind {
	case "", "session":
		return "5h"
	case "weekly_all":
		return "7d"
	}
	if rest, ok := strings.CutPrefix(kind, "weekly_"); ok {
		return "7d_" + rest
	}
	return kind
}

func windowLabel(id string) string {
	label := strings.ReplaceAll(id, "_", " ")
	if i := strings.LastIndexByte(label, ' '); i >= 0 && label[i+1:] == "opus" {
		label = label[:i+1] + "Opus"
	}
	return label
}

// epoch is a reply's RFC3339 reset time as a Unix second, nil when absent.
func epoch(s string) *int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	v := t.Unix()
	return &v
}

// claudePlan names the tier Claude Code's own token reply recorded. The tier is
// read, never inferred from usage: a profile with no recorded tier shows none.
func claudePlan(subscriptionType, rateLimitTier string) string {
	switch strings.ToLower(subscriptionType) {
	case "pro":
		return "Pro"
	case "max":
		tier := strings.ToLower(rateLimitTier)
		switch {
		case strings.Contains(tier, "20x"):
			return "Max 20x"
		case strings.Contains(tier, "5x"):
			return "Max 5x"
		}
		return "Max"
	case "team":
		return "Team"
	case "enterprise":
		return "Enterprise"
	}
	return ""
}

// SubscriptionToken is the profile's claude.ai access token and the plan tier
// recorded beside it, from the keychain item Claude Code keeps for that config
// dir (macOS) or its .credentials.json.
func SubscriptionToken(dir string) (string, string, error) {
	raw, err := util.ReadSigninCredentials(dir, readKeychain)
	if err != nil {
		return "", "", errors.New("not signed in")
	}
	var c struct {
		OAuth struct {
			AccessToken      string `json:"accessToken"`
			ExpiresAt        int64  `json:"expiresAt"`
			SubscriptionType string `json:"subscriptionType"`
			RateLimitTier    string `json:"rateLimitTier"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &c) != nil || c.OAuth.AccessToken == "" {
		return "", "", errors.New("not signed in")
	}
	if c.OAuth.ExpiresAt > 0 && now().UnixMilli() >= c.OAuth.ExpiresAt {
		// The recorded plan still names the account the user has; only the read
		// is refused, so the row keeps its tier beside the refusal.
		return "", claudePlan(c.OAuth.SubscriptionType, c.OAuth.RateLimitTier),
			errors.New("sign-in expired; start a session on it to refresh")
	}
	return c.OAuth.AccessToken, claudePlan(c.OAuth.SubscriptionType, c.OAuth.RateLimitTier), nil
}

// dialContext is the quota transport's dialer. A package var so a test can
// read the address a probe routes to without a listening port, the way the
// shim's route tests record their dials.
var dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// httpClient is one profile's client: the route the profile itself takes. A
// non-empty via is the profile's env.CCMORPH_UPSTREAM_PROXY, decided by the
// one resolver the shims, the launch and the reach probe use (#580, #773):
// the proxy it names, or a direct dial where NO_PROXY or loopback exempts the
// gateway. An empty or unusable knob keeps the environment's own resolution,
// and the extra CA a Claude Code session trusts (NODE_EXTRA_CA_CERTS) rides
// on every route, so quota also works inside one.
func httpClient(via string) *http.Client {
	if transport != nil {
		return &http.Client{Transport: transport, Timeout: 15 * time.Second}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg := netroute.ExtraCAs(); cfg != nil {
		tr.TLSClientConfig = cfg
	}
	tr.DialContext = dialContext
	proxy := netroute.Parse(via)
	tr.Proxy = func(req *http.Request) (*url.URL, error) { return netroute.Proxy(proxy, req) }
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}
