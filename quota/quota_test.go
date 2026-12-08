package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/profile"
)

// roundTrip is an in-process upstream: quota never needs a listening port to be
// verified, and a test that tried to bind one fails in a sandbox.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func useTransport(t *testing.T, f roundTrip) {
	t.Helper()
	old := transport
	// Profiles are read at once; the stand-in upstream serves one request at a
	// time, so a test's handler may record into plain slices and maps.
	var mu sync.Mutex
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		return f(r)
	})
	t.Cleanup(func() { transport = old })
}

func reply(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// useClock pins the clock and the zone: reset times are formatted in local time.
func useClock(t *testing.T, at time.Time) {
	t.Helper()
	old := now
	oldCompact := compactUsage
	compactUsage = func(string, time.Time, int) (int, error) { return 0, nil }
	t.Cleanup(func() { compactUsage = oldCompact })
	now = func() time.Time { return at }
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { now = old; time.Local = local })
}

func ptr[T any](v T) *T { return &v }

func liveReply() string {
	return `{"five_hour":{"utilization":3.0},"limits":[` +
		`{"kind":"session","percent":12,"resets_at":"2026-10-29T19:10:00+00:00"},` +
		`{"kind":"weekly_all","percent":40,"resets_at":"2026-11-03T01:00:00+00:00"},` +
		`{"kind":"weekly_opus","percent":5,"resets_at":"2026-11-03T01:00:00+00:00"},` +
		`{"kind":"weekly_oauth_apps","percent":null}]}`
}

func claudeCreds(token, subscription, tier string) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":1893456000000,`+
		`"subscriptionType":%q,"rateLimitTier":%q}}`, token, subscription, tier)
}

// writeCreds lays a credential out where this platform can find it.
func writeCreds(t *testing.T, home, name, raw string) string {
	t.Helper()
	dir := filepath.Join(home, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// keychainFrom makes SubscriptionToken see creds[dir] on macOS.
func keychainFrom(t *testing.T, creds map[string]string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	t.Setenv("LOGNAME", "quota-user")
	readKeychain = func(service, account string) ([]byte, error) {
		if account != "quota-user" {
			return nil, os.ErrNotExist
		}
		for dir, raw := range creds {
			if service == "Claude Code-credentials-"+hashOf(dir) {
				return []byte(raw), nil
			}
		}
		return nil, os.ErrNotExist
	}
}

func hashOf(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:8]
}

// row is one expected text line: the label, the filled cells of its bar, the
// percent and the reset text.
func row(label string, filled int, pct, reset string) string {
	return fmt.Sprintf("  %-8s %s%s %4s  %s",
		label, strings.Repeat("█", filled), strings.Repeat("░", barCells-filled), pct, reset)
}

func run(t *testing.T, argv []string, stdin string) (string, string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	code := Main(argv, strings.NewReader(stdin), &out, &errw)
	return out.String(), errw.String(), code
}

func TestQuota(t *testing.T) {
	at := time.Date(2026, 10, 29, 15, 0, 0, 0, time.UTC)
	useClock(t, at)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var auth []string
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		auth = append(auth, r.Header.Get("Authorization"))
		switch r.Header.Get("Authorization") {
		case "Bearer live":
			return reply(200, liveReply()), nil
		case "Bearer qt":
			// The answer a token profile's repeated reads earn once the endpoint
			// tires of refusing them (#270): the row must not change with it.
			return reply(429, ""), nil
		default:
			return reply(403, ""), nil
		}
	})

	home := t.TempDir()
	creds := map[string]string{
		"live":    claudeCreds("live", "max", "default_claude_max_20x"),
		"expired": `{"claudeAiOauth":{"accessToken":"old","expiresAt":1000,"subscriptionType":"pro","rateLimitTier":"default_claude_pro"}}`,
		// An account sign-in the usage endpoint refuses (403): its row keeps the
		// account wording, unlike a token's refusal (#270).
		"refused": claudeCreds("refused", "pro", "default_claude_pro"),
	}
	dirs := map[string]string{}
	for name, raw := range creds {
		dirs[name] = writeCreds(t, home, name, raw)
	}
	keychainFrom(t, map[string]string{
		dirs["live"]: creds["live"], dirs["expired"]: creds["expired"], dirs["refused"]: creds["refused"]})

	in := strings.Join([]string{
		"live\tsub\t" + dirs["live"],
		"expired\tsub\t" + dirs["expired"],
		"refused\tsub\t" + dirs["refused"],
		"none\tsub\t" + filepath.Join(home, "none"),
		"tk\ttoken\t" + home + "\ttk",
		"qt\ttoken\t" + home + "\tqt",
	}, "\n")
	out, errOut, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := strings.Join([]string{
		"Claude accounts and tokens",
		"live  Max 20x",
		row("5h", 2, "12%", "in 4h 10m"),
		row("7d", 6, "40%", "Tue 01:00"),
		row("7d Opus", 1, "5%", "Tue 01:00"),
		"expired  Pro",
		"  sign-in expired; start a session on it to refresh",
		"refused  Pro",
		"  sign-in refused; start a session on it to sign in",
		"none",
		"  not signed in — sign in again: ccmorph login none",
		"tk",
		"  plan usage needs a Claude account profile (ccmorph add)",
		"qt",
		"  plan usage needs a Claude account profile (ccmorph add)",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
	// Every sign-in that can be sent is, both tokens included: an expired or
	// missing sign-in is never sent. Whatever the endpoint answers a token, a
	// refusal (tk) or the rate limit repeated reads earn (qt), its row is the
	// one explanation above (#270).
	sort.Strings(auth) // profiles are read at once: the set is sent, in no order
	if strings.Join(auth, ",") != "Bearer live,Bearer qt,Bearer refused,Bearer tk" {
		t.Fatalf("sent %v", auth)
	}
	// A refused read must not overwrite the cache; a good one does.
	if _, ok := load("refused"); ok {
		t.Fatal("a refused read must not be cached")
	}
	if _, ok := load("tk"); ok {
		t.Fatal("a refused read must not be cached")
	}
	if r, ok := load("live"); !ok || r.ReadAt != at.Unix() || len(r.Windows) != 3 {
		t.Fatalf("cached %+v %v", r, ok)
	}

	// --json carries the same readings for tools such as the model router.
	jout, _, code := run(t, []string{"--json"}, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	if len(doc.Profiles) != 6 {
		t.Fatalf("%d entries in %s", len(doc.Profiles), jout)
	}
	live := doc.Profiles[0]
	if live.Profile != "live" || live.Kind != "claude" || live.Plan != "Max 20x" {
		t.Fatalf("live entry %+v", live)
	}
	if len(live.Windows) != 3 || live.Windows[0].ID != "5h" || live.Windows[0].Used == nil || *live.Windows[0].Used != 0.12 {
		t.Fatalf("windows %+v", live.Windows)
	}
	if live.Windows[1].ID != "7d" || live.Windows[2].ID != "7d_opus" {
		t.Fatalf("windows %+v", live.Windows)
	}
	if want := time.Date(2026, 10, 29, 19, 10, 0, 0, time.UTC).Unix(); live.Windows[0].ResetsAt == nil || *live.Windows[0].ResetsAt != want {
		t.Fatalf("reset %v, want %d", live.Windows[0].ResetsAt, want)
	}
	if live.ReadAt == nil || *live.ReadAt != at.Unix() || live.AgeSeconds == nil || *live.AgeSeconds != 0 || live.Stale {
		t.Fatalf("fresh entry %+v", live)
	}
	// The refusal path an account hits: its plan stays, its wording names the
	// fix, and the read happened (the auth assertion above).
	refused := doc.Profiles[2]
	if refused.Profile != "refused" || refused.Plan != "Pro" ||
		refused.Error != "sign-in refused; start a session on it to sign in" || refused.Windows == nil {
		t.Fatalf("refused entry %+v", refused)
	}
	// A token profile's explanation is one wording, in both views, whatever the
	// endpoint would answer for the token: a refusal (tk) or the rate limit its
	// repeated reads earn (qt) — #270.
	for _, p := range doc.Profiles[4:6] {
		if p.Error != "plan usage needs a Claude account profile (ccmorph add)" || p.Windows == nil {
			t.Fatalf("token entry %+v", p)
		}
	}
}

func TestRenderPieces(t *testing.T) {
	at := time.Date(2026, 10, 29, 15, 0, 0, 0, time.UTC)
	useClock(t, at)
	unix := func(s string) *int64 {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return ptr(ts.Unix())
	}
	for _, c := range []struct {
		name string
		at   *int64
		want string
	}{
		{"none", nil, ""},
		{"past", unix("2026-10-29T14:00:00Z"), "reset"},
		{"minutes", unix("2026-10-29T15:14:00Z"), "in 14m"},
		{"hours", unix("2026-10-29T17:14:00Z"), "in 2h 14m"},
		{"hour", unix("2026-10-29T16:00:00Z"), "in 1h"},
		{"days", unix("2026-11-01T09:00:00Z"), "Sun 09:00"},
		{"weeks", unix("2026-11-18T09:00:00Z"), "Nov 18"},
	} {
		if got := resetText(c.at); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		used   float64
		filled int
		pct    string
	}{
		{0, 0, "0%"},
		{0.5, 8, "50%"},
		{1, 16, "100%"},
		{1.4, 16, "140%"},
		{-0.2, 0, "-20%"},
	} {
		if got, want := bar(c.used), strings.Repeat("█", c.filled)+strings.Repeat("░", barCells-c.filled); got != want {
			t.Errorf("bar(%v) %q, want %q", c.used, got, want)
		}
		if got := percent(c.used); got != c.pct {
			t.Errorf("percent(%v) %q, want %q", c.used, got, c.pct)
		}
	}
	for _, c := range []struct {
		seconds int64
		want    string
	}{
		{0, "1 min old"},
		{720, "12 min old"},
		{3 * 3600, "3 h old"},
		{50 * 3600, "2 d old"},
	} {
		if got := ageText(c.seconds); got != c.want {
			t.Errorf("ageText(%d) %q, want %q", c.seconds, got, c.want)
		}
	}
}

func TestQuotaStale(t *testing.T) {
	at := time.Date(2026, 10, 29, 15, 0, 0, 0, time.UTC)
	useClock(t, at)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		return reply(429, ""), nil
	})
	home := t.TempDir()
	slow := writeCreds(t, home, "slow", claudeCreds("tok-slow", "pro", "default_claude_pro"))
	fresh := writeCreds(t, home, "fresh", claudeCreds("tok-fresh", "pro", "default_claude_pro"))
	keychainFrom(t, map[string]string{
		slow:  claudeCreds("tok-slow", "pro", "default_claude_pro"),
		fresh: claudeCreds("tok-fresh", "pro", "default_claude_pro"),
	})
	save("slow", Reading{
		Plan:    "Pro",
		Windows: []Window{{ID: "5h", Label: "5h", Used: ptr(0.2), ResetsAt: ptr(at.Add(time.Hour).Unix())}},
		ReadAt:  at.Add(-12 * time.Minute).Unix(),
	})
	in := "slow\tsub\t" + slow + "\nfresh\tsub\t" + fresh + "\n"

	out, _, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	want := strings.Join([]string{
		"Claude accounts and tokens",
		"slow  Pro  12 min old, rate-limited",
		row("5h", 3, "20%", "in 1h"),
		"fresh  Pro",
		"  not read yet: usage endpoint is rate-limiting",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}

	colored, _, _ := run(t, []string{"--color"}, in)
	if !strings.Contains(colored, "\033[2mslow  Pro  12 min old, rate-limited\033[0m") {
		t.Fatalf("stale entry not dimmed: %q", colored)
	}
	if strings.Contains(colored, "\033[2mfresh") {
		t.Fatalf("a never-read entry is not stale, must not be dimmed: %q", colored)
	}

	jout, _, _ := run(t, []string{"--json"}, in)
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Profiles[0]
	if !s.Stale || s.Error != "rate-limited" || s.AgeSeconds == nil || *s.AgeSeconds != 720 {
		t.Fatalf("stale entry %+v", s)
	}
	if s.Plan != "Pro" || len(s.Windows) != 1 || s.Windows[0].Used == nil || *s.Windows[0].Used != 0.2 {
		t.Fatalf("cached reading %+v", s)
	}
	if doc.Profiles[1].Stale || doc.Profiles[1].Error == "" {
		t.Fatalf("never-read entry %+v", doc.Profiles[1])
	}

	// A cache written before Window.Used could say "no share" carries the share
	// as a plain JSON number; it still decodes to the same 0.2, so a stored
	// reading keeps answering across the shape change (#795).
	old := `{"plan":"Pro","windows":[{"id":"5h","label":"5h","used":0.2,` +
		`"resets_at":` + strconv.FormatInt(at.Add(time.Hour).Unix(), 10) + `}],` +
		`"read_at":` + strconv.FormatInt(at.Add(-12*time.Minute).Unix(), 10) + `}`
	if err := os.WriteFile(cachePath("old"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, ok := load("old"); !ok || len(r.Windows) != 1 || r.Windows[0].ID != "5h" ||
		r.Windows[0].Used == nil || *r.Windows[0].Used != 0.2 {
		t.Fatalf("old numeric cache reading %+v, ok=%v", r, ok)
	}
}

func TestQuotaSpend(t *testing.T) {
	at := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	useClock(t, at)
	// Spending is local-day money and the day folders are UTC days: a zone east
	// of UTC puts local midnight on the previous UTC day, so a folder walk that
	// steps local midnights as instants stops before today's folder. HKT is the
	// machine ccmorph is measured on.
	time.Local = time.FixedZone("HKT", 8*3600)
	// #731: a short non-default root under HOME, so the receipts footer is the
	// ~/… spelling the docs carry and fits the 60 columns checkWidth holds
	// every line to — and so a reader that ignored XDG_STATE_HOME and used the
	// ~/.local/state fallback would find no receipts, failing the budget
	// lines below.
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "xdg")
	t.Setenv("XDG_STATE_HOME", state)
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("a gateway or budget entry must not reach the network: %s", r.URL)
		return nil, nil
	})
	usage := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	receipt := func(n, profile, stamp string, u map[string]any, complete bool, day ...string) {
		raw, _ := json.Marshal(map[string]any{
			"complete": complete, "profile": profile, "timestamp": stamp, "usage": u,
		})
		folder := usage
		if len(day) > 0 {
			folder = filepath.Join(usage, day[0])
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(folder, n+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	receipt("1", "gw", "2026-10-20T09:00:00Z", map[string]any{"cost": 1.2}, true)           // today, billed
	receipt("2", "gw", "2026-10-02T00:00:00Z", map[string]any{"cost": 3.3}, true)           // earlier this month
	receipt("3", "gw", "2026-10-20T10:00:00Z", map[string]any{"estimated_cost": 0.5}, true) // today, estimated
	receipt("4", "gw", "2026-09-15T00:00:00Z", map[string]any{"cost": 9.9}, true)           // last month
	receipt("5", "other", "2026-10-20T09:00:00Z", map[string]any{"cost": 7.0}, true)        // another profile
	receipt("6", "gw", "2026-10-20T09:30:00Z", map[string]any{"cost": 4.0}, false)          // incomplete
	receipt("7", "cap", "2026-10-05T00:00:00Z", map[string]any{"cost": 100.0}, true)        // a budget account
	// Turns no price covered (#234): tokens but no cost, one on gw among priced
	// turns, a profile whose every turn is unpriced, and one never launched.
	receipt("8", "gw", "2026-10-20T11:00:00Z", map[string]any{"input_tokens": 120, "output_tokens": 14}, true)
	receipt("9", "gw2", "2026-10-20T09:30:00Z", map[string]any{"input_tokens": 100, "cache_read_input_tokens": 20, "output_tokens": 14}, true)
	receipt("10", "gw2", "2026-10-05T08:00:00Z", map[string]any{"input_tokens": 100, "output_tokens": 20}, true)
	// A budget account whose every turn this month is unpriced (#301): its bar
	// must say the cost is unknown, never 0% — the picture of no spend.
	receipt("15", "capu", "2026-10-20T09:00:00Z", map[string]any{"input_tokens": 200, "output_tokens": 30}, true)
	receipt("16", "capu", "2026-10-06T09:00:00Z", map[string]any{"input_tokens": 50}, true)
	// A budget with some priced and some unpriced turns keeps the share of the
	// money it could price: only an all-unpriced month has none (#795).
	receipt("17", "capm", "2026-10-08T00:00:00Z", map[string]any{"cost": 20.0}, true)
	receipt("18", "capm", "2026-10-09T00:00:00Z", map[string]any{"input_tokens": 40}, true)
	// The same store sharded by day: a row lands in the day folder of its UTC
	// stamp, and the spend still reads it beside the flat rows (#227).
	receipt("11", "gw", "2026-10-20T08:00:00Z", map[string]any{"cost": 0.25}, true, "2026-10-20")           // today, sharded
	receipt("12", "gw", "2026-10-02T00:00:00Z", map[string]any{"estimated_cost": 0.25}, true, "2026-10-02") // this month
	receipt("13", "gw", "2026-09-15T00:00:00Z", map[string]any{"cost": 50.0}, true, "2026-09-15")           // last month
	receipt("14", "other", "2026-10-20T07:00:00Z", map[string]any{"cost": 6.0}, true, "2026-10-20")         // another profile

	in := "gw\tgateway\t\t\ncap\tgateway\t\t500\ncapu\tgateway\t\t40\ncap0\tgateway\t\t40\ncapm\tgateway\t\t40\ngw2\tgateway\t\t\nwork\tgateway\t\t\n"
	out, _, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	want := strings.Join([]string{
		"Budget accounts",
		"cap",
		row("month", 3, "20%", "Nov 1"),
		"  today $0.00 · month $100.00 of $500",
		// A budget whose turns are all unpriced has no share to show: an empty
		// bar labelled cost unknown, not the 0% of a month with no spend, which
		// cap0 — never launched — still shows (#301).
		"capu",
		row("month", 0, "cost unknown", "Nov 1"),
		"  2 turns · 280 tokens this month · cost unknown",
		"cap0",
		row("month", 0, "0%", "Nov 1"),
		"  not used this month",
		"capm",
		row("month", 8, "50%", "Nov 1"),
		"  today $0.00 · month $20.00 of $40",
		"  1 turn with no price · cost unknown",
		"",
		"API key and provider profiles",
		"gw",
		"  today $1.95 · month $5.50 (est.)",
		"  1 turn with no price · cost unknown",
		"gw2",
		"  2 turns · 254 tokens this month · cost unknown",
		"work",
		"  not used this month",
		"",
		"receipts: ~/xdg/ccmorph/usage",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
	checkWidth(t, out)

	jout, _, _ := run(t, []string{"--json"}, in)
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatal(err)
	}
	gw := doc.Profiles[0]
	if gw.Kind != "gateway" || gw.Spend == nil || gw.Spend.TodayUSD != 1.95 || gw.Spend.MonthUSD != 5.5 || !gw.Spend.Estimated {
		t.Fatalf("gw entry %+v", gw)
	}
	// The same turn and token counts the text shows, per window (#234), with
	// the sharded rows' turns counted beside the flat ones (#227).
	if gw.Spend.TodayTurns != 4 || gw.Spend.MonthTurns != 6 || gw.Spend.TodayTokens != 134 || gw.Spend.MonthTokens != 134 || gw.Spend.UnpricedTurns != 1 {
		t.Fatalf("gw counts %+v", gw.Spend)
	}
	cap := doc.Profiles[1]
	if cap.Kind != "budget" || cap.Spend == nil || cap.Spend.BudgetUSD == nil || *cap.Spend.BudgetUSD != 500 {
		t.Fatalf("cap entry %+v", cap)
	}
	if len(cap.Windows) != 1 || cap.Windows[0].ID != "month" || cap.Windows[0].Used == nil || *cap.Windows[0].Used != 0.2 {
		t.Fatalf("budget window %+v", cap.Windows)
	}
	// The all-unpriced budget carries no share on the tool surface: the month
	// window is there, `used` is null — never the confident 0% of a month whose
	// cost is unknown (#301, #795) — beside the spend counts that say why, and
	// the text view carries the unknown.
	capu := doc.Profiles[2]
	if capu.Kind != "budget" || capu.Spend == nil || capu.Spend.BudgetUSD == nil || *capu.Spend.BudgetUSD != 40 {
		t.Fatalf("capu entry %+v", capu)
	}
	if len(capu.Windows) != 1 || capu.Windows[0].Used != nil ||
		capu.Spend.MonthTurns != 2 || capu.Spend.MonthTokens != 280 || capu.Spend.UnpricedTurns != 2 {
		t.Fatalf("capu unknown-cost entry %+v", capu)
	}
	// The raw tool surface: no numeric share may be encoded for a month whose
	// cost is unknown. `used` absent or null both say "no share"; a number —
	// 0 above all — is the picture #301 forbids (#795).
	var rawDoc struct {
		Profiles []struct {
			Profile string           `json:"profile"`
			Windows []map[string]any `json:"windows"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &rawDoc); err != nil {
		t.Fatal(err)
	}
	if len(rawDoc.Profiles) != 7 || len(rawDoc.Profiles[2].Windows) != 1 {
		t.Fatalf("raw profiles %+v", rawDoc.Profiles)
	}
	if used, ok := rawDoc.Profiles[2].Windows[0]["used"]; ok && used != nil {
		t.Fatalf("all-unpriced month window used = %v, want null or absent", used)
	}
	cap0 := doc.Profiles[3]
	if cap0.Kind != "budget" || cap0.Spend == nil || cap0.Spend.MonthTurns != 0 || len(cap0.Windows) != 1 {
		t.Fatalf("cap0 entry %+v", cap0)
	}
	// A month with no turns at all is a month with no spend: its share stays the
	// numeric 0, unlike the unknown cost above (#301).
	if cap0.Windows[0].Used == nil || *cap0.Windows[0].Used != 0 {
		t.Fatalf("cap0 month window %+v", cap0.Windows[0])
	}
	// Some unpriced turns beside priced ones still price the month: the share is
	// the priced money over the budget (#795).
	capm := doc.Profiles[4]
	if capm.Kind != "budget" || capm.Spend == nil || capm.Spend.MonthUSD != 20 ||
		capm.Spend.MonthTurns != 2 || capm.Spend.UnpricedTurns != 1 ||
		len(capm.Windows) != 1 || capm.Windows[0].Used == nil || *capm.Windows[0].Used != 0.5 {
		t.Fatalf("capm mixed-cost entry %+v", capm)
	}
	gw2 := doc.Profiles[5]
	if gw2.Spend == nil || gw2.Spend.TodayUSD != 0 || gw2.Spend.MonthUSD != 0 ||
		gw2.Spend.TodayTurns != 1 || gw2.Spend.MonthTurns != 2 ||
		gw2.Spend.TodayTokens != 134 || gw2.Spend.MonthTokens != 254 || gw2.Spend.UnpricedTurns != 2 {
		t.Fatalf("gw2 entry %+v", gw2.Spend)
	}
	work := doc.Profiles[6]
	if work.Spend == nil || work.Spend.MonthTurns != 0 || work.Spend.MonthTokens != 0 || work.Spend.UnpricedTurns != 0 {
		t.Fatalf("work entry %+v", work.Spend)
	}
}

// #731: debugging cost starts by finding the receipts, and no command printed
// where they live — the README's path is a default install's, because a
// CCMORPH_STATE_DIR run keeps profiles under its root while the receipts stay
// under the XDG state root. A text view that read receipts names the folder the
// read actually used; a view that read none names nothing (TestQuota's exact
// view, all accounts and tokens, is that case), and --json keeps its machine
// shape. The folder is spelled ~/… under the home, as the help pages spell the
// state root, and moves to its own line rather than pass the 60 columns, so
// checkWidth holds every line as on main.
func TestQuotaTextNamesTheReceiptsFolder(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("a gateway entry must not reach the network: %s", r.URL)
		return nil, nil
	})
	view := func(argv ...string) string {
		t.Helper()
		out, errOut, code := run(t, argv, "gw\tgateway\t\t\n")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		return out
	}
	// seed lays one priced turn in root's receipts, so the spend line proves
	// the reader opened that root — not the fallback, not CCMORPH_STATE_DIR.
	seed := func(root, id string) {
		t.Helper()
		usage := filepath.Join(root, "ccmorph", "usage")
		if err := os.MkdirAll(usage, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{
			"complete": true, "profile": "gw", "timestamp": "2026-10-20T09:00:00Z",
			"usage": map[string]any{"cost": 2.5},
		})
		if err := os.WriteFile(filepath.Join(usage, id+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A default install: the folder is under the home, spelled as README and
	// guide spell it (tests/docs_claims_test.py RECEIPTS_DEFAULT), the reader
	// opens it rather than the CCMORPH_STATE_DIR profile root set here, and
	// CCMORPH_STATE_DIR does not move the footer.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	seed(filepath.Join(home, ".local", "state"), "1")
	out := view()
	if !strings.Contains(out, "  today $2.50 · month $2.50\n") {
		t.Fatalf("the default root's receipt was not read:\n%s", out)
	}
	if !strings.HasSuffix(out, "\n\nreceipts: ~/.local/state/ccmorph/usage\n") {
		t.Fatalf("default folder not named as the docs spell it:\n%s", out)
	}
	checkWidth(t, out)
	colored := view("--color")
	if !strings.HasSuffix(colored, "\x1b[2mreceipts: ~/.local/state/ccmorph/usage\x1b[0m\n") {
		t.Fatalf("colour footer %q", colored)
	}
	checkWidth(t, colored)

	// Drop the fallback tree: from here only the XDG override holds receipts,
	// so a reader that ignores it reads none.
	if err := os.RemoveAll(filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}

	// An XDG root under the home whose one-line form passes 60 columns: the
	// folder takes its own line, whole, and every line still fits. A reader
	// that ignored XDG_STATE_HOME would read no receipt here.
	long := strings.Repeat("s", 39) // ~/ + 39 + /ccmorph/usage = 55 runes; with "receipts: " 65
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, long))
	seed(filepath.Join(home, long), "1")
	out = view()
	if !strings.Contains(out, "  today $2.50 · month $2.50\n") {
		t.Fatalf("the XDG root's receipt was not read:\n%s", out)
	}
	if want := "\n\nreceipts:\n~/" + long + "/ccmorph/usage\n"; !strings.HasSuffix(out, want) {
		t.Fatalf("want suffix %q in:\n%s", want, out)
	}
	checkWidth(t, out)

	// An XDG root outside the home is the absolute path it is.
	// (#1033: before the seed the folder does not exist, and this view names no
	// receipts folder at all and says the store is empty for the one reason it
	// is — no session has run; after the seed it names the absolute path.)
	state := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", state)
	fresh := view()
	if strings.Contains(fresh, "receipts:") || !strings.Contains(fresh, "no session has written a receipt yet") {
		t.Fatalf("a store that does not exist was named as read:\n%s", fresh)
	}
	seed(state, "1")
	out = view()
	if !strings.Contains(out, "\nreceipts:") || !strings.HasSuffix(out, filepath.Join(state, "ccmorph", "usage")+"\n") {
		t.Fatalf("absolute folder not named:\n%s", out)
	}

	if jout := view("--json"); strings.Contains(jout, "receipts:") {
		t.Fatalf("--json carries the person's footer: %s", jout)
	}
}

// #1033: on a fresh install no session has ever written a receipt, and every
// usage screen read that absence as a month used for free. A zero-spend
// gateway or budget row whose receipts folder does not exist says the cause
// and names the next step; the zero word stays for the states where a store
// exists and this month simply holds no turn of this profile.
func TestQuotaFreshInstallNamesTheLaunchStep(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "xdg")
	t.Setenv("XDG_STATE_HOME", state)
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("a gateway or budget entry must not reach the network: %s", r.URL)
		return nil, nil
	})
	usage := filepath.Join(state, "ccmorph", "usage")
	receipt := func(name, profile string, cost float64, complete bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"complete": complete, "profile": profile, "timestamp": "2026-10-20T09:00:00Z",
			"usage": map[string]any{"cost": cost},
		})
		if err := os.WriteFile(filepath.Join(usage, name+".json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	in := "gw\tgateway\t\t\ncap\tgateway\t\t500\n"
	fresh := strings.Join([]string{
		"Budget accounts",
		"cap",
		row("month", 0, "0%", "Nov 1"),
		"  no session has written a receipt yet",
		"  launch one: ccmorph run cap",
		"",
		"API key and provider profiles",
		"gw",
		"  no session has written a receipt yet",
		"  launch one: ccmorph run gw",
		"",
	}, "\n")
	if strings.Contains(fresh, "receipts:") {
		t.Fatal("the view advertised a receipts folder it did not read")
	}
	for _, pass := range []string{"first", "second"} {
		out, errOut, code := run(t, nil, in)
		if code != 0 {
			t.Fatalf("%s run exit %d: %s", pass, code, errOut)
		}
		if out != fresh {
			t.Fatalf("%s run:\n got %q\nwant %q", pass, out, fresh)
		}
		checkWidth(t, out)
	}

	// The machine shape keeps every reading an absent store leaves: the spend
	// object with its zeros, the budget window at zero, and no error — the
	// cause is the text view's, and the router paces on these numbers.
	jout, _, code := run(t, []string{"--json"}, in)
	if code != 0 {
		t.Fatalf("--json exit %d", code)
	}
	var doc struct {
		Profiles []struct {
			Profile string           `json:"profile"`
			Error   string           `json:"error"`
			Spend   map[string]any   `json:"spend"`
			Windows []map[string]any `json:"windows"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatal(err)
	}
	for _, e := range doc.Profiles {
		if e.Error != "" {
			t.Errorf("%s: an absent store became an error: %q", e.Profile, e.Error)
		}
		if e.Spend == nil {
			t.Fatalf("%s: an absent store dropped the spend object: %s", e.Profile, jout)
		}
		if e.Spend["month_turns"] != float64(0) {
			t.Errorf("%s: spend not zero: %v", e.Profile, e.Spend)
		}
	}

	// The store appears, empty: #647's used-and-free zero returns, and the
	// footer may name the folder because this run read it.
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	tallyMemo.key = ""
	out, _, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	want := strings.Join([]string{
		"Budget accounts",
		"cap",
		row("month", 0, "0%", "Nov 1"),
		"  not used this month",
		"",
		"API key and provider profiles",
		"gw",
		"  not used this month",
		"",
		"receipts: ~/xdg/ccmorph/usage",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
	// Receipts exist and hold no countable turn of this profile — another
	// profile's month, an incomplete row, and an explicitly billed $0.00 —
	// and every one of them keeps the zero word, never the launch hint.
	for _, body := range []struct {
		name, profile string
		cost          float64
		complete      bool
	}{
		{"a", "other", 1, true},
		{"b", "gw", 2, false},
	} {
		tallyMemo.key = ""
		receipt(body.name, body.profile, body.cost, body.complete)
		out, _, _ = run(t, nil, in)
		if !strings.Contains(out, "  not used this month") || strings.Contains(out, "no session") {
			t.Fatalf("receipt %s did not keep the zero word:\n%q", body.name, out)
		}
	}
	tallyMemo.key = ""
	receipt("c", "gw", 0, true)
	out, _, _ = run(t, nil, in)
	if !strings.Contains(out, "  today $0.00 · month $0.00") || strings.Contains(out, "no session") {
		t.Fatalf("a billed $0.00 did not keep the money line:\n%q", out)
	}
}

// #1033 review edges: the launch command is a command, so the 60-column cut
// never eats the profile's name (the receipts folder set the same precedent
// in #731), and the reader's own root answers whether the store exists — a
// CCMORPH_STATE_DIR that carries a usage folder the reader never opens keeps
// the first-session rows.
func TestQuotaAbsentStoreWideNameAndMovedRoots(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("a gateway entry must not reach the network: %s", r.URL)
		return nil, nil
	})
	wide := strings.Repeat("w", 200) // profile.MaxNameLen
	out, _, code := run(t, nil, wide+"\tgateway\t\t\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	// Past the width the prompt and the command take a line each, and the
	// command still carries the whole name.
	if !strings.Contains(out, "  launch one:\n  ccmorph run "+wide+"\n") {
		t.Fatalf("the launch line did not carry the whole name:\n%q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "ccmorph run ") && strings.Contains(line, "…") {
			t.Fatalf("the launch command was cut: %q", line)
		}
	}

	// A name long enough to pass the combined line but short enough for the
	// command alone: the split keeps every line inside the 60 columns.
	name := strings.Repeat("n", 40) // "  launch one: ccmorph run " + 40 = 66
	tallyMemo.key = ""
	out, _, code = run(t, nil, name+"\tgateway\t\t\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "  launch one:\n  ccmorph run "+name+"\n") {
		t.Fatalf("a 40-column name did not move the command to its own line:\n%q", out)
	}
	checkWidth(t, out)
	// A short name keeps the single line: the split is the width's answer,
	// not the command's shape.
	tallyMemo.key = ""
	out, _, code = run(t, nil, "gw\tgateway\t\t\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "  launch one: ccmorph run gw\n") {
		t.Fatalf("a short name lost the one-line prompt:\n%q", out)
	}

	// A usage folder under the profile root is not the receipts root: the
	// reader resolves $XDG_STATE_HOME or ~/.local/state, and its absence is
	// still the first session.
	csd := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", filepath.Join(csd, "profiles"))
	if err := os.MkdirAll(filepath.Join(csd, "profiles", "usage"), 0o700); err != nil {
		t.Fatal(err)
	}
	tallyMemo.key = ""
	out, _, code = run(t, nil, "gw\tgateway\t\t\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "  no session has written a receipt yet\n") {
		t.Fatalf("the reader's root was not the one consulted:\n%q", out)
	}
}

// #1033 review edge: the cause line sits where the spend line sat and pushes
// out nothing — a balance read beside an absent store still shows, a refused
// balance keeps its own reason and the run's exit, and a silent endpoint
// still says its zero came from local receipts.
func TestQuotaAbsentStoreKeepsBalanceAndReachabilityLines(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "xdg"))
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "openrouter.ai/api/v1/credits":
			return reply(200, `{"data":{"total_credits":100,"total_usage":25.5}}`), nil
		case "open.bigmodel.cn/api/biz/account/query-customer-account-report":
			return reply(200, `{"success":false,"msg":"token expired or incorrect"}`), nil
		case "gw-down.example/v1/models":
			return nil, fmt.Errorf("dial gw-down.example: no answer")
		case "openrouter.ai/api/v1/models", "open.bigmodel.cn/api/anthropic/v1/models":
			return reply(200, `{"data":[]}`), nil
		}
		t.Errorf("unexpected request %s", r.URL)
		return reply(404, ""), nil
	})
	out, errOut, code := run(t, nil, "or\tgateway\thttps://openrouter.ai/api\t\tsk-or\n"+
		"glmno\tgateway\thttps://open.bigmodel.cn/api/anthropic\t\trefused\n"+
		"down\tgateway\thttps://gw-down.example\t\tk")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := strings.Join([]string{
		"API key and provider profiles",
		"or",
		"  no session has written a receipt yet",
		"  launch one: ccmorph run or",
		"  balance $74.50",
		"glmno",
		"  no session has written a receipt yet",
		"  launch one: ccmorph run glmno",
		"  balance: key refused: token expired or incorrect",
		"down",
		"  no session has written a receipt yet",
		"  launch one: ccmorph run down",
		"  gateway not reachable — spend from local receipts only",
		"  check it: ccmorph doctor down",
		"",
	}, "\n")
	if out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
	checkWidth(t, out)
}

// #1033 review: only a store known to be absent loses the footer. When
// permissions hide the folder, the view cannot know it is absent — main
// printed the folder beside the named refusal, and that diagnostic must stay:
// the path is how a person finds what to chmod (#545, #731).
func TestQuotaUnreadableStoreStillNamesTheFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "state")
	t.Setenv("XDG_STATE_HOME", state)
	parent := filepath.Join(state, "ccmorph")
	if err := os.MkdirAll(filepath.Join(parent, "usage"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	out, _, code := run(t, nil, "work\tgateway\t\t\n")
	if code == 0 {
		t.Fatal("a run that could not read the store exited zero")
	}
	if !strings.Contains(out, "usage store not readable") {
		t.Fatalf("the run did not name the unreadable store: %q", out)
	}
	if !strings.HasSuffix(out, "\nreceipts: ~/state/ccmorph/usage\n") {
		t.Fatalf("the refusal lost the folder it was about: %q", out)
	}
	if strings.Contains(out, "no session has written a receipt yet") {
		t.Fatalf("a store permissions hid was called a first session: %q", out)
	}
}

// A response the store holds under two names (the flat copy and the day
// folder's, left by a move that stopped halfway) is one turn: the spend counts
// it once, while a recycled id's other turn at the same stamp is still its own
// (#298).
func TestQuotaSpendCountsAResponseInBothStoresOnce(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	day := filepath.Join(usage, "2026-10-20")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	body := func(turn, cost string) []byte {
		return []byte(`{"response_id":"resp_1","turn_id":"` + turn + `","profile":"gw",` +
			`"timestamp":"2026-10-20T09:00:00Z","usage":{"cost":` + cost + `},"complete":true}`)
	}
	for _, path := range []string{filepath.Join(usage, "resp_1.json"), filepath.Join(day, "resp_1.json")} {
		if err := os.WriteFile(path, body("turn_a", "1.5"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(day, "resp_1.turn_b.json"), body("turn_b", "0.5"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := spendEntry("gw", "").Spend
	if s.MonthUSD != 2 || s.MonthTurns != 2 || s.TodayUSD != 2 || s.TodayTurns != 2 {
		t.Fatalf("cause: a response the store holds under two names was counted twice, or a distinct recycled-id turn was folded away. fix: name each row by the response identity its writer and reader share, and dedupe that identity across the flat store and every day folder. observed: month %d turns/$%.2f, today %d turns/$%.2f; want month 2 turns/$2.00, today 2 turns/$2.00",
			s.MonthTurns, s.MonthUSD, s.TodayTurns, s.TodayUSD)
	}
}

// The same both-names state with no response id: the move's two names are
// hardlinks to one file, so the row's own content is the identity the id would
// have carried and the spend still counts it once (#536). With the day copy
// gone the flat row's turn is still counted, and a different id-less response
// is still a turn of its own.
func TestQuotaSpendCountsAnIDLessResponseInBothStoresOnce(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	day := filepath.Join(usage, "2026-10-20")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"profile":"gw","timestamp":"2026-10-20T09:00:00Z",` +
		`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`)
	flat, dup := filepath.Join(usage, "resp_1.json"), filepath.Join(day, "resp_1.json")
	for _, path := range []string{flat, dup} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spend := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := spend(); s.MonthUSD != 1.5 || s.MonthTurns != 1 || s.MonthTokens != 15 ||
		s.TodayUSD != 1.5 || s.TodayTurns != 1 || s.TodayTokens != 15 {
		t.Fatalf("an id-less response in both stores was not counted exactly once: %+v", s)
	}
	if err := os.Remove(dup); err != nil {
		t.Fatal(err)
	}
	if s := spend(); s.MonthUSD != 1.5 || s.MonthTurns != 1 || s.MonthTokens != 15 ||
		s.TodayUSD != 1.5 || s.TodayTurns != 1 || s.TodayTokens != 15 {
		t.Fatalf("the flat copy alone was not counted exactly once: %+v", s)
	}
	// Another id-less response — a different stamp, cost and token count — is
	// not the same row by content, so it adds its own turn.
	distinct := []byte(`{"profile":"gw","timestamp":"2026-10-20T10:00:00Z",` +
		`"usage":{"cost":0.5,"output_tokens":5},"complete":true}`)
	if err := os.WriteFile(filepath.Join(usage, "resp_2.json"), distinct, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := spend(); s.MonthUSD != 2 || s.MonthTurns != 2 || s.MonthTokens != 20 ||
		s.TodayUSD != 2 || s.TodayTurns != 2 || s.TodayTokens != 20 {
		t.Fatalf("a different id-less response was not counted on its own: %+v", s)
	}
}

// Two id-less receipts that share a stamp and a token total are still two
// responses when their turn or their input/output split differs: the writer
// records both, so the content key must not fold them into one turn (#536).
func TestQuotaSpendCountsDifferentIDLessResponsesApart(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	cases := []struct{ name, a, b string }{
		{
			name: "different turns",
			a: `{"response_id":"","turn_id":"turn_a","profile":"gw","timestamp":"2026-10-20T09:00:00Z",` +
				`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`,
			b: `{"response_id":"","turn_id":"turn_b","profile":"gw","timestamp":"2026-10-20T09:00:00Z",` +
				`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`,
		},
		{
			name: "different token split",
			a: `{"response_id":"","profile":"gw","timestamp":"2026-10-20T09:00:00Z",` +
				`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`,
			b: `{"response_id":"","profile":"gw","timestamp":"2026-10-20T09:00:00Z",` +
				`"usage":{"cost":1.5,"input_tokens":5,"output_tokens":10},"complete":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			usage := filepath.Join(state, "ccmorph", "usage")
			if err := os.MkdirAll(usage, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{"a": tc.a, "b": tc.b} {
				if err := os.WriteFile(filepath.Join(usage, name+".json"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := spendEntry("gw", "").Spend
			if s.MonthUSD != 3 || s.MonthTurns != 2 || s.MonthTokens != 30 {
				t.Fatalf("cause: the reader's id-less key ignores the turn or token-bucket fields that tell two responses apart, so distinct responses collapsed into one. fix: derive the id-less key from the whole decoded receipt, so any field the reader counts keeps two rows distinct. observed: month %d turns, %d tokens, $%.2f; want month 2 turns, 30 tokens, $3.00",
					s.MonthTurns, s.MonthTokens, s.MonthUSD)
			}
		})
	}
}

// A kept day's cache written before #536 holds an id-less row with no key; the
// reader does not trust that shape, re-reads the folder, and the flat copy
// beside it still counts as the same response.
func TestQuotaSpendRereadsACacheFromBeforeTheContentKey(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	day := filepath.Join(usage, "2026-10-18")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"profile":"gw","timestamp":"2026-10-18T09:00:00Z",` +
		`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`)
	for _, path := range []string{filepath.Join(usage, "resp_1.json"), filepath.Join(day, "resp_1.json")} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// #514's reader kept this folder's row with the fields but no key: its
	// receipt has no id to name it by.
	info, err := os.Stat(day)
	if err != nil {
		t.Fatal(err)
	}
	cache := fmt.Sprintf(`{"mtime":%d,"month":%d,"rows":[{"p":"gw",`+
		`"t":"2026-10-18T09:00:00Z","n":15,"c":1.5,"pr":true}]}`,
		info.ModTime().UnixNano(), time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local).Unix())
	cachePath := filepath.Join(state, "ccmorph", "quota", "spend", "2026-10-18.json")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := spendEntry("gw", "").Spend; s.MonthTurns != 1 || s.MonthUSD != 1.5 || s.MonthTokens != 15 {
		t.Fatalf("an id-less row from a kept cache was not named by its content: %+v", s)
	}
}

// writeReceipt lays one completed response's receipt at path, its mtime forced
// to when: the move picks a flat row's day folder by its mtime, never its
// stamp, so a test chooses the folder a flat row points at.
func writeReceipt(t *testing.T, path, responseID, turn, stamp string, cost float64, when time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"response_id":%q,"turn_id":%q,"profile":"gw",`+
		`"timestamp":%q,"usage":{"cost":%g},"complete":true}`, responseID, turn, stamp, cost)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

// A flat row the move leaves in place is still its turn: the day folder of its
// mtime already holds another row under the same name — a recycled id whose
// other row was sharded first — and the move's contract says the flat one
// stays and a reader reads the top level too (#514, shim/report.go).
func TestQuotaSpendCountsAFlatRowTheMoveLeavesInPlace(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "resp_1.json"),
		"resp_1", "turn_a", "2026-10-18T09:00:00Z", 1.5, time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "resp_1.json"),
		"resp_1", "turn_b", "2026-10-18T10:00:00Z", 0.5, time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	s := spendEntry("gw", "").Spend
	if s.MonthUSD != 2 || s.MonthTurns != 2 || s.TodayUSD != 0 || s.TodayTurns != 0 {
		t.Fatalf("cause: the reader skipped a flat row because a day folder held another row under the same name, though the move leaves that flat row in place (a recycled id sharded first, or a filesystem without hardlinks). fix: read the flat store and every day folder and count each response by its identity, never by the basename it happens to share. observed: month %d turns/$%.2f, today %d turns/$%.2f; want month 2 turns/$2.00, today 0 turns/$0.00",
			s.MonthTurns, s.MonthUSD, s.TodayTurns, s.TodayUSD)
	}
}

// One response the store holds in two closed day folders — the move places a
// row by its mtime day while the writers place it by its stamp day — is one
// turn: the month counts it once (#514).
func TestQuotaSpendCountsAResponseInTwoClosedDaysOnce(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	writeReceipt(t, filepath.Join(usage, "2026-10-16", "resp_9.json"),
		"resp_9", "turn_c", "2026-10-16T09:00:00Z", 1.5, time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "resp_9.json"),
		"resp_9", "turn_c", "2026-10-16T09:00:00Z", 1.5, time.Date(2026, 10, 18, 8, 0, 0, 0, time.UTC))
	s := spendEntry("gw", "").Spend
	if s.MonthUSD != 1.5 || s.MonthTurns != 1 || s.TodayUSD != 0 || s.TodayTurns != 0 {
		t.Fatalf("cause: the reader deduped only within one day folder, so a response the move placed in two closed days (mtime day and stamp day) counted twice. fix: dedupe each response's identity across every day folder and the flat store, not inside one folder. observed: month %d turns/$%.2f, today %d turns/$%.2f; want month 1 turn/$1.50, today 0 turns/$0.00",
			s.MonthTurns, s.MonthUSD, s.TodayTurns, s.TodayUSD)
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

func checkWidth(t *testing.T, out string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		plain := []rune(ansi.ReplaceAllString(line, ""))
		if len(plain) > maxWidth {
			t.Errorf("%d runes: %q", len(plain), line)
		}
	}
}

func TestQuotaFixtureHomes(t *testing.T) {
	at := time.Date(2026, 10, 29, 15, 0, 0, 0, time.UTC)
	useClock(t, at)
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	state := filepath.Join(userHome, "xdg") // #731: short, non-default, under HOME
	t.Setenv("XDG_STATE_HOME", state)
	var seen []string
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.Header.Get("Authorization") {
		case "Bearer pro-secret":
			return reply(200, `{"limits":[{"kind":"session","percent":10,"resets_at":"2026-10-29T19:10:00+00:00"},{"kind":"weekly_all","percent":20,"resets_at":"2026-11-03T01:00:00+00:00"}]}`), nil
		case "Bearer max-secret":
			return reply(429, ""), nil
		case "Bearer codex-secret":
			return reply(200, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":35,"limit_window_seconds":18000,"reset_at":`+
				fmt.Sprint(at.Add(2*time.Hour+14*time.Minute).Unix())+`},"secondary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":`+
				fmt.Sprint(at.Add(72*time.Hour).Unix())+`}}}`), nil
		}
		return reply(403, ""), nil
	})

	home := t.TempDir()
	pro := writeCreds(t, home, "pro", claudeCreds("pro-secret", "pro", "default_claude_pro"))
	maxd := writeCreds(t, home, "max", claudeCreds("max-secret", "max", "default_claude_max_5x"))
	keychainFrom(t, map[string]string{
		pro:  claudeCreds("pro-secret", "pro", "default_claude_pro"),
		maxd: claudeCreds("max-secret", "max", "default_claude_max_5x"),
	})
	codexDir := filepath.Join(home, "auth", "cx")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	codexCred := `{"type":"codex","access_token":"codex-secret","account_id":"acct-1","expired":"2030-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(codexDir, "codex-a@b.c.json"), []byte(codexCred), 0o600); err != nil {
		t.Fatal(err)
	}
	// The Max profile was read twelve minutes ago and now answers 429.
	save("max", Reading{
		Plan: "Max 5x",
		Windows: []Window{
			{ID: "5h", Label: "5h", Used: ptr(0.55), ResetsAt: ptr(at.Add(90 * time.Minute).Unix())},
			{ID: "7d", Label: "7d", Used: ptr(0.7), ResetsAt: ptr(at.Add(48 * time.Hour).Unix())},
		},
		ReadAt: at.Add(-12 * time.Minute).Unix(),
	})
	usage := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("gw", 35) // 70 characters: forces the 60-column truncation
	gwReceipt, _ := json.Marshal(map[string]any{
		"complete": true, "profile": long, "timestamp": "2026-10-29T09:00:00Z",
		"usage": map[string]any{"cost": 2.5},
	})
	if err := os.WriteFile(filepath.Join(usage, "1.json"), gwReceipt, 0o600); err != nil {
		t.Fatal(err)
	}

	in := strings.Join([]string{
		"pro\tsub\t" + pro,
		"max\tsub\t" + maxd,
		"cx\tcodex\t" + codexDir,
		long + "\tgateway\t\t",
	}, "\n")
	out, errOut, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"Claude accounts and tokens", "Codex subscriptions", "API key and provider profiles",
		"pro  Pro", row("5h", 2, "10%", "in 4h 10m"),
		"max  Max 5x  12 min old, rate-limited", row("5h", 9, "55%", "in 1h 30m"),
		"cx  Plus", row("5h", 6, "35%", "in 2h 14m"), row("7d", 10, "60%", "Sun 15:00"),
		"  today $2.50 · month $2.50",
		string([]rune(long)[:maxWidth-1]) + "…",
		"receipts: ~/xdg/ccmorph/usage",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	checkWidth(t, out)
	colored, _, _ := run(t, []string{"--color"}, in)
	checkWidth(t, colored)
	if strings.Contains(out, "\x1b") {
		t.Errorf("no-colour output carries escapes: %q", out)
	}

	jout, _, _ := run(t, []string{"--json"}, in)
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Profiles) != 4 {
		t.Fatalf("%d entries", len(doc.Profiles))
	}
	if p := doc.Profiles[1]; !p.Stale || p.AgeSeconds == nil || *p.AgeSeconds != 720 || len(p.Windows) != 2 || p.Windows[0].Used == nil || *p.Windows[0].Used != 0.55 {
		t.Fatalf("stale fixture %+v", p)
	}
	if c := doc.Profiles[2]; c.Plan != "Plus" || len(c.Windows) != 2 || c.Windows[0].Used == nil || *c.Windows[0].Used != 0.35 || c.Windows[1].ID != "7d" {
		t.Fatalf("codex fixture %+v", c)
	}
	if g := doc.Profiles[3]; g.Profile != long || g.Spend == nil || g.Spend.MonthUSD != 2.5 || g.Spend.BudgetUSD != nil {
		t.Fatalf("gateway fixture %+v", g)
	}

	// Never billable: every request is a usage read, none an inference call.
	if len(seen) != 9 {
		t.Fatalf("requests %v", seen)
	}
	for _, r := range seen {
		if r != "GET /api/oauth/usage" && r != "GET /backend-api/wham/usage" {
			t.Errorf("a request outside the usage endpoints: %s", r)
		}
	}

	// Credentials never reach output or the cache.
	secrets := []string{"pro-secret", "max-secret", "codex-secret", "acct-1", "Bearer"}
	for _, secret := range secrets {
		for _, blob := range []string{out, jout, colored} {
			if strings.Contains(blob, secret) {
				t.Errorf("%q reached the output", secret)
			}
		}
	}
	filepath.Walk(state, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(path)
		for _, secret := range secrets {
			if strings.Contains(string(b), secret) {
				t.Errorf("%q reached %s", secret, path)
			}
		}
		return nil
	})
}

// The service name is shared with an MCP-only keychain item under another
// account, so the lookup must name the user's account (as
// addons/remote-control/ccmorph-rc-hosts does).
func TestSubscriptionTokenNamesTheKeychainAccount(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the keychain is macOS")
	}
	t.Setenv("LOGNAME", "quota-user")
	orig := readKeychain
	t.Cleanup(func() { readKeychain = orig })
	var gotService, gotAccount string
	readKeychain = func(service, account string) ([]byte, error) {
		gotService, gotAccount = service, account
		return []byte(`{"claudeAiOauth":{"accessToken":"live","expiresAt":1893456000000}}`), nil
	}
	dir := filepath.Join(t.TempDir(), "live")
	tok, plan, err := SubscriptionToken(dir)
	if err != nil || tok != "live" || plan != "" {
		t.Fatalf("%q %q %v", tok, plan, err)
	}
	if gotAccount != "quota-user" {
		t.Fatalf("account %q", gotAccount)
	}
	if want := "Claude Code-credentials-" + hashOf(dir); gotService != want {
		t.Fatalf("service %q, want %q", gotService, want)
	}
}

func TestQuotaBalance(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	// #731: a short non-default root under HOME — not the ~/.local/state
	// fallback — so the footer can spell it ~/… and a reader that ignored
	// XDG_STATE_HOME would read no receipts at all.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "xdg"))
	// #1033: the store stays absent, as main ran this: the balance read must
	// keep its place beside the first-session rows, and only the absent-tree
	// text and footer move.
	replies := map[string]string{
		"api.deepseek.com/user/balance":                                  `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"0.00"},{"currency":"CNY","total_balance":"40.75"}]}`,
		"openrouter.ai/api/v1/credits":                                   `{"data":{"total_credits":100,"total_usage":25.5}}`,
		"api.moonshot.ai/v1/users/me/balance":                            `{"code":0,"data":{"available_balance":12.3}}`,
		"api.siliconflow.cn/v1/user/info":                                `{"code":20000,"data":{"totalBalance":"8.5"}}`,
		"api.stepfun.ai/v1/accounts":                                     `{"balance":3}`,
		"api.z.ai/api/biz/account/query-customer-account-report":         `{"success":true,"data":{"availableBalance":7}}`,
		"open.bigmodel.cn/api/biz/account/query-customer-account-report": `{"success":false,"msg":"token expired or incorrect"}`,
	}
	// #726: each gateway line's own endpoint is also asked for its model
	// listing. Those probes are named here host by host and logged apart, so
	// sent below still holds the balance requests alone and every check made
	// on it reads a balance request, never a probe.
	probes := map[string]bool{
		"api.deepseek.com/anthropic/v1/models":     true,
		"openrouter.ai/api/v1/models":              true,
		"api.moonshot.ai/anthropic/v1/models":      true,
		"api.siliconflow.cn/v1/models":             true,
		"api.z.ai/api/anthropic/v1/models":         true,
		"open.bigmodel.cn/api/anthropic/v1/models": true,
		"api.stepfun.ai/step_plan/v1/models":       true,
		"api.deepseek.com/v1/models":               true,
		"gateway.example/v1/models":                true,
	}
	var sent, probed []string
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		if probes[r.URL.Host+r.URL.Path] {
			probed = append(probed, r.URL.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
			return reply(200, `{"data":[]}`), nil
		}
		sent = append(sent, r.URL.Host+" "+r.Header.Get("Authorization"))
		if strings.HasSuffix(r.Header.Get("Authorization"), "bad") {
			return reply(401, ""), nil
		}
		body, ok := replies[r.URL.Host+r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s", r.URL)
			return reply(404, ""), nil
		}
		return reply(200, body), nil
	})
	in := strings.Join([]string{
		"ds\tgateway\thttps://api.deepseek.com/anthropic\t\tsk-ds",
		"or\tgateway\thttps://openrouter.ai/api\t\tsk-or",
		"kimi\tgateway\thttps://api.moonshot.ai/anthropic\t\tsk-k",
		"sf\tgateway\thttps://api.siliconflow.cn\t\tsk-sf",
		"glm\tgateway\thttps://api.z.ai/api/anthropic\t\tzk",
		"glmno\tgateway\thttps://open.bigmodel.cn/api/anthropic\t\trefused",
		"step\tgateway\thttps://api.stepfun.ai/step_plan\t\tsk-st",
		"badkey\tgateway\thttps://api.deepseek.com\t\tbad",
		"gw\tgateway\thttps://gateway.example\t\tsk-gw",
	}, "\n")
	jout, _, code := run(t, []string{"--json"}, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range doc.Profiles {
		got[e.Profile] = e.Balance + "|" + e.Error
	}
	want := map[string]string{
		"ds": "¥40.75|", "or": "$74.50|", "kimi": "$12.30|", "sf": "¥8.50|",
		"glm": "$7.00|", "glmno": "|balance: key refused: token expired or incorrect",
		"step": "$3.00|", "badkey": "|balance: key refused by api.deepseek.com", "gw": "|",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
	// Zhipu takes the bare key, the rest a Bearer token; an unknown host is never sent a key.
	joined := strings.Join(sent, ",")
	if strings.Contains(joined, "sk-gw") || !strings.Contains(joined, "api.z.ai zk") || !strings.Contains(joined, "Bearer sk-ds") {
		t.Fatalf("sent %v", sent)
	}
	// #726: each profile's listing probe went once to its own base URL's host,
	// carrying that profile's own key, and nowhere else.
	wantProbes := []string{
		"api.deepseek.com/anthropic/v1/models Bearer sk-ds",
		"openrouter.ai/api/v1/models Bearer sk-or",
		"api.moonshot.ai/anthropic/v1/models Bearer sk-k",
		"api.siliconflow.cn/v1/models Bearer sk-sf",
		"api.z.ai/api/anthropic/v1/models Bearer zk",
		"open.bigmodel.cn/api/anthropic/v1/models Bearer refused",
		"api.stepfun.ai/step_plan/v1/models Bearer sk-st",
		"api.deepseek.com/v1/models Bearer bad",
		"gateway.example/v1/models Bearer sk-gw",
	}
	sort.Strings(probed)
	sort.Strings(wantProbes)
	if strings.Join(probed, ",") != strings.Join(wantProbes, ",") {
		t.Fatalf("probes\n got %v\nwant %v", probed, wantProbes)
	}
	// #1033: the store was never written, so the row names that cause and
	// the launch; the balance read is still the row's, and the footer has no
	// folder to name because this run read none.
	out, _, _ := run(t, nil, "ds\tgateway\thttps://api.deepseek.com/anthropic\t\tsk-ds\n")
	if want := "API key and provider profiles\nds\n  no session has written a receipt yet\n" +
		"  launch one: ccmorph run ds\n  balance ¥40.75\n"; out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
}

// #726: an endpoint that answered nothing must not print as a month with no
// spend. A gateway whose endpoint is silent says its spend is from local
// receipts only and names the command that checks the endpoint; a reachable
// gateway with no spend keeps the bare row. In JSON the two rows carry the
// same difference through one field: checked.
func TestQuotaUnreachableGatewayIsNotAZeroMonth(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	// #1033: no receipts folder, as main ran this test — the JSON reading of
	// reachability must be exercised in the fresh store too, not only beside
	// a present one; only the absent-tree text expectations move.
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "gw-down.example" {
			return nil, fmt.Errorf("dial gw-down.example: no answer")
		}
		return reply(200, `{"data":[]}`), nil
	})
	in := "gw-down\tgateway\thttps://gw-down.example\t\tk1\n" +
		"gw-up\tgateway\thttps://gw-up.example\t\tk2"
	out, errOut, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	down := "gw-down\n  no session has written a receipt yet\n" +
		"  launch one: ccmorph run gw-down\n" +
		"  gateway not reachable — spend from local receipts only\n" +
		"  check it: ccmorph doctor gw-down\n"
	up := "gw-up\n  no session has written a receipt yet\n" +
		"  launch one: ccmorph run gw-up\n"
	if !strings.Contains(out, down) || !strings.Contains(out, up) {
		t.Fatalf("the two rows do not differ as promised:\n%q", out)
	}
	jout, _, code := run(t, []string{"--json"}, in)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var doc struct {
		Profiles []struct {
			Profile string `json:"profile"`
			Checked *bool  `json:"checked"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	checked := map[string]*bool{}
	for _, p := range doc.Profiles {
		checked[p.Profile] = p.Checked
	}
	if c := checked["gw-down"]; c == nil || *c {
		t.Fatalf("gw-down checked %v, want false: %s", c, jout)
	}
	if c := checked["gw-up"]; c == nil || !*c {
		t.Fatalf("gw-up checked %v, want true: %s", c, jout)
	}
}

// GH-1082: the guide promises every row carries plan, error, spend and
// balance, so a tool that reads a key by name never gets a KeyError on the row
// a dead gateway leaves. checked stays the one key only a gateway row with an
// endpoint carries.
func TestQuotaJSONRowsCarryTheDocumentedKeys(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "gw-down.example" {
			return nil, fmt.Errorf("dial gw-down.example: no answer")
		}
		return reply(200, `{"data":[]}`), nil
	})
	in := "gw-down\tgateway\thttps://gw-down.example\t\tk1\n" +
		"gw-up\tgateway\thttps://gw-up.example\t\tk2\n" +
		"gw-none\tgateway\t\t"
	jout, errOut, code := run(t, []string{"--json"}, in)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var doc struct {
		Profiles []map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	if len(doc.Profiles) != 3 {
		t.Fatalf("rows %d: %s", len(doc.Profiles), jout)
	}
	checked := map[string]string{`"gw-down"`: "false", `"gw-up"`: "true", `"gw-none"`: ""}
	for _, row := range doc.Profiles {
		for _, k := range []string{"profile", "kind", "windows", "read_at", "age_seconds", "stale", "spend"} {
			if _, ok := row[k]; !ok {
				t.Errorf("row %s lacks %q: %s", row["profile"], k, jout)
			}
		}
		for _, k := range []string{"plan", "error", "balance"} {
			if got := string(row[k]); got != `""` {
				t.Errorf("row %s %s = %q, want empty JSON string", row["profile"], k, got)
			}
		}
		name := string(row["profile"])
		if want, ok := checked[name]; !ok || string(row["checked"]) != want {
			t.Errorf("row %s checked = %q, want %q", name, row["checked"], want)
		}
		delete(checked, name)
	}
	for _, tc := range []struct {
		entry Entry
		want  map[string]string
	}{
		{Entry{Profile: "p", Kind: "claude", Plan: "Pro"}, map[string]string{
			"plan": `"Pro"`, "error": `""`, "spend": "null", "balance": `""`, "checked": "",
		}},
		{Entry{Profile: "gw", Kind: "gateway", Error: "partial receipts", Spend: &Spend{MonthUSD: 5}, Balance: "¥40.75"}, map[string]string{
			"plan": `""`, "error": `"partial receipts"`, "balance": `"¥40.75"`,
		}},
	} {
		b, err := json.Marshal(tc.entry)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for k, want := range tc.want {
			if got := string(m[k]); got != want {
				t.Errorf("%s: %s = %q, want %q", tc.entry.Profile, k, got, want)
			}
		}
		if tc.entry.Spend != nil {
			var spend Spend
			if err := json.Unmarshal(m["spend"], &spend); err != nil || spend.MonthUSD != tc.entry.Spend.MonthUSD {
				t.Errorf("spend = %s, want month_usd 5: %v", m["spend"], err)
			}
		}
	}
}

// #726: the reachability probe answers once and goes nowhere else. Go drops
// Authorization across a cross-host redirect but not a custom x-api-key, so
// following a gateway's redirect would hand the profile's credential to the
// host the endpoint names. The key stays on the host the profile's own base URL
// names, and the redirect still counts as the answer it is: the row is not
// marked unchecked.
func TestQuotaProbeCarriesTheKeyOnlyToItsOwnHost(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var hosts []string
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host+" "+r.Header.Get("x-api-key"))
		if r.URL.Host != "gw-302.example" {
			return reply(200, `{"data":[]}`), nil
		}
		moved := reply(302, "")
		moved.Header.Set("Location", "https://elsewhere.example/v1/models")
		return moved, nil
	})
	jout, _, code := run(t, []string{"--json"}, "gw\tgateway\thttps://gw-302.example\t\tsk-secret\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.Join(hosts, ",") != "gw-302.example sk-secret" {
		t.Fatalf("the probe left its own host: %v", hosts)
	}
	var doc struct {
		Profiles []struct {
			Profile           string          `json:"profile"`
			Checked           *bool           `json:"checked"`
			GatewayProbeError json.RawMessage `json:"gateway_probe_error"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	if len(doc.Profiles) != 1 || doc.Profiles[0].Checked == nil || !*doc.Profiles[0].Checked {
		t.Fatalf("a redirect is an answer, so the row is not unchecked: %s", jout)
	}
	// #1213: a redirect is no refusal and no server error, so the diagnostic
	// stays absent — only the statuses that name a broken state carry it.
	if len(doc.Profiles[0].GatewayProbeError) != 0 {
		t.Fatalf("a redirect earned a gateway_probe_error: %s", jout)
	}
}

// #1213: a gateway that answers 401 or a 5xx used to read as an idle but
// healthy profile — checked:true claimed health on a refused key, and only
// silence changed the wording. The probe now names the refusal and the server
// error with the command that changes the state, in text and in JSON, while
// the receipts, the budget, the balance and the receipt-store failure keep
// their own meanings. A 403, 404 or 405 stays a plain answer: a listing can be
// denied or absent for a credential that works.
func TestQuotaGatewayHTTPVerdicts(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "xdg")
	t.Setenv("XDG_STATE_HOME", state)
	// One priced receipt of this month and day: the 401 row's spend and its
	// budget bar must survive the verdict beside them.
	writeReceipt(t, filepath.Join(state, "ccmorph", "usage", "2026-10-20", "resp_1.json"),
		"resp_1", "turn_a", "2026-10-20T09:00:00Z", 2, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))

	const bodyCanary = "secret"
	var reqs, versioned []string
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		reqs = append(reqs, r.URL.Host+r.URL.RequestURI()+" "+r.Header.Get("x-api-key"))
		if v := r.Header.Get("anthropic-version"); v != "" {
			versioned = append(versioned, r.URL.Host+" "+v)
		}
		switch r.URL.Host {
		case "gw-401.example":
			return reply(401, `{"error":"refused `+bodyCanary+`"}`), nil
		case "gw-500.example":
			return reply(500, `{"error":"broken `+bodyCanary+`"}`), nil
		case "openrouter.ai":
			if r.URL.Path == "/api/v1/credits" {
				return reply(200, `{"data":{"total_credits":10,"total_usage":3}}`), nil
			}
			return reply(503, `{"error":"`+bodyCanary+`"}`), nil
		case "gw-down.example":
			return nil, fmt.Errorf("dial gw-down.example: no answer")
		}
		return reply(200, `{"data":[]}`), nil
	})

	long := strings.Repeat("a", profile.MaxNameLen)
	in := "gw\tgateway\thttps://gw-401.example\t50\tsk-401\n" +
		"gw500\tgateway\thttps://gw-500.example\t\tsk-500\n" +
		"gw503\tgateway\thttps://openrouter.ai\t\tsk-503\n" +
		"gw200\tgateway\thttps://gw-200.example\t\tsk-200\n" +
		"gw403\tgateway\thttps://gw-403.example\t\tsk-403\n" +
		"gw404\tgateway\thttps://gw-404.example\t\tsk-404\n" +
		"gw405\tgateway\thttps://gw-405.example\t\tsk-405\n" +
		"gwdown\tgateway\thttps://gw-down.example\t\tsk-down\n" +
		long + "\tgateway\thttps://gw-401.example\t\tsk-long\n"

	out, errOut, code := run(t, nil, in)
	if code != 0 {
		t.Fatalf("a refusal alone failed the report: exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		// 401: the reason and a working next step on one line, the receipt
		// total and the budget still beside it.
		"  today $2.00 · month $2.00 of $50\n" +
			"  sign-in refused — replace it: ccmorph config gw\n",
		// 500: a plain row beside the verdict, not silence.
		"gw500\n  not used this month\n" +
			"  gateway answered 500 — check it: ccmorph doctor gw500\n",
		// 503 keeps its own status, and the balance read beside it survives.
		"  balance $7.00\n  gateway answered 503 — check it: ccmorph doctor gw503\n",
		// Unreachable keeps today's pair and earns no new diagnostic.
		"  gateway not reachable — spend from local receipts only\n" +
			"  check it: ccmorph doctor gwdown\n",
		// A name past the width splits the reason from the command rather
		// than cutting the command: the full name is still there to copy.
		"  sign-in refused\n  replace it: ccmorph config " + long + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// A 200 and a listing denial or absence are answers, not verdicts: no
	// replacement hint, no server-error line.
	for _, name := range []string{"gw200", "gw403", "gw404", "gw405"} {
		for _, bad := range []string{"ccmorph config " + name, "ccmorph doctor " + name} {
			if strings.Contains(out, bad) {
				t.Errorf("%s earned a diagnostic meant for a broken state: %q", name, bad)
			}
		}
	}
	if strings.Contains(out, "gateway answered 200") {
		t.Errorf("a 200 was reported as a failure:\n%s", out)
	}
	// INTENT 5: the response body and the keys never reach either stream.
	for _, stream := range []string{out, errOut} {
		for _, canary := range []string{bodyCanary, "sk-401", "sk-500", "sk-503", "sk-long"} {
			if strings.Contains(stream, canary) {
				t.Errorf("%q leaked into the report:\n%s", canary, stream)
			}
		}
	}

	// Every live probe went once, with its own key, and nowhere else.
	counts := map[string]int{}
	for _, r := range reqs {
		counts[r]++
	}
	// The credits read carries the profile's own key in Authorization, not
	// x-api-key, so its recorded line names no key.
	for want, n := range map[string]int{
		// gw and the max-length name share the 401 endpoint.
		"gw-401.example/v1/models?limit=1 sk-401":   1,
		"gw-401.example/v1/models?limit=1 sk-long":  1,
		"gw-500.example/v1/models?limit=1 sk-500":   1,
		"openrouter.ai/v1/models?limit=1 sk-503":    1,
		"openrouter.ai/api/v1/credits ":             1,
		"gw-200.example/v1/models?limit=1 sk-200":   1,
		"gw-403.example/v1/models?limit=1 sk-403":   1,
		"gw-404.example/v1/models?limit=1 sk-404":   1,
		"gw-405.example/v1/models?limit=1 sk-405":   1,
		"gw-down.example/v1/models?limit=1 sk-down": 1,
	} {
		if counts[want] != n {
			t.Errorf("request %q went %d times, want %d: %v", want, counts[want], n, reqs)
		}
	}
	if len(reqs) != 10 {
		t.Errorf("%d requests were sent, want 10: %v", len(reqs), reqs)
	}
	// The Anthropic version header belongs to the native check alone: a
	// custom gateway's listing never receives it.
	if len(versioned) != 0 {
		t.Errorf("a custom gateway received anthropic-version: %v", versioned)
	}

	jout, _, jcode := run(t, []string{"--json"}, in)
	if jcode != 0 {
		t.Fatalf("json exit %d", jcode)
	}
	type probeErr struct {
		Status   int    `json:"status"`
		Reason   string `json:"reason"`
		NextStep string `json:"next_step"`
	}
	var doc struct {
		Profiles []struct {
			Profile           string    `json:"profile"`
			Checked           *bool     `json:"checked"`
			GatewayProbeError *probeErr `json:"gateway_probe_error"`
			Spend             *struct {
				MonthUSD  float64  `json:"month_usd"`
				BudgetUSD *float64 `json:"budget_usd"`
			} `json:"spend"`
			Balance string `json:"balance"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	rows := map[string]struct {
		checked *bool
		pe      *probeErr
		month   float64
		budget  *float64
		balance string
	}{}
	for _, p := range doc.Profiles {
		var month float64
		var budget *float64
		if p.Spend != nil {
			month, budget = p.Spend.MonthUSD, p.Spend.BudgetUSD
		}
		rows[p.Profile] = struct {
			checked *bool
			pe      *probeErr
			month   float64
			budget  *float64
			balance string
		}{p.Checked, p.GatewayProbeError, month, budget, p.Balance}
	}
	if len(rows) != 9 {
		t.Fatalf("rows %d: %s", len(rows), jout)
	}
	// 401: the diagnostic and the local spend do not replace each other.
	if r := rows["gw"]; r.checked == nil || *r.checked || r.pe == nil ||
		r.pe.Status != 401 || r.pe.Reason != "sign-in refused" ||
		r.pe.NextStep != "replace it: ccmorph config gw" ||
		r.month != 2 || r.budget == nil || *r.budget != 50 {
		t.Errorf("gw row = %+v: %s", r, jout)
	}
	// 500: the actual status, and the receipts' semantic is untouched.
	if r := rows["gw500"]; r.checked == nil || *r.checked || r.pe == nil ||
		r.pe.Status != 500 || r.pe.Reason != "gateway answered 500" ||
		r.pe.NextStep != "check it: ccmorph doctor gw500" || r.month != 0 {
		t.Errorf("gw500 row = %+v: %s", r, jout)
	}
	// 503 keeps its own status, and the balance read is still its own result.
	if r := rows["gw503"]; r.checked == nil || *r.checked || r.pe == nil ||
		r.pe.Status != 503 || r.pe.Reason != "gateway answered 503" || r.balance != "$7.00" {
		t.Errorf("gw503 row = %+v: %s", r, jout)
	}
	// Other answers and the transport failure carry no diagnostic.
	for _, name := range []string{"gw200", "gw403", "gw404", "gw405"} {
		if r := rows[name]; r.checked == nil || !*r.checked || r.pe != nil {
			t.Errorf("%s row = %+v, want checked true and no probe error: %s", name, r, jout)
		}
	}
	if r := rows["gwdown"]; r.checked == nil || *r.checked || r.pe != nil {
		t.Errorf("gwdown row = %+v, want unchecked with no probe error: %s", r, jout)
	}
	if r := rows[long]; r.checked == nil || *r.checked || r.pe == nil ||
		r.pe.NextStep != "replace it: ccmorph config "+long {
		t.Errorf("the max-length row lost its command: %+v: %s", r, jout)
	}
	if strings.Contains(jout, bodyCanary) {
		t.Errorf("the response body reached --json: %s", jout)
	}
	// The diagnostic is additive: every row keeps the keys #1082 documents,
	// and a probe-only row's error stays the empty string.
	var raw struct {
		Profiles []map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(jout), &raw); err != nil {
		t.Fatalf("%v: %s", err, jout)
	}
	for _, row := range raw.Profiles {
		for _, key := range []string{"profile", "kind", "plan", "windows", "read_at",
			"age_seconds", "stale", "error", "spend", "balance"} {
			if _, ok := row[key]; !ok {
				t.Errorf("%s lacks the documented key %q: %s", row["profile"], key, jout)
			}
		}
		if got := string(row["error"]); got != `""` {
			t.Errorf("%s error = %s, want the empty string: %s", row["profile"], got, jout)
		}
	}

	// A skipped probe — no key on a gateway or on Anthropic's own base —
	// sends nothing and carries neither field.
	reqs = nil
	skipIn := "nokey\tgateway\thttps://gw-none.example\t\t\n" +
		"nobase\tgateway\t\t\t\n" +
		"native\tgateway\thttps://api.anthropic.com\t\t\n"
	sout, _, scode := run(t, nil, skipIn)
	if scode != 0 {
		t.Fatalf("skipped probes exit %d", scode)
	}
	if len(reqs) != 0 {
		t.Fatalf("a skipped probe sent %v", reqs)
	}
	for _, line := range []string{"sign-in refused", "gateway answered", "not reachable"} {
		if strings.Contains(sout, line) {
			t.Errorf("a skipped probe earned %q:\n%s", line, sout)
		}
	}
	sjson, _, _ := run(t, []string{"--json"}, skipIn)
	var skipped struct {
		Profiles []map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(sjson), &skipped); err != nil {
		t.Fatalf("%v: %s", err, sjson)
	}
	if len(skipped.Profiles) != 3 {
		t.Fatalf("skipped rows %d: %s", len(skipped.Profiles), sjson)
	}
	for _, row := range skipped.Profiles {
		for _, key := range []string{"checked", "gateway_probe_error"} {
			if _, ok := row[key]; ok {
				t.Errorf("%s carries %q with no probe: %s", row["profile"], key, sjson)
			}
		}
	}

	// A receipt store the run cannot read keeps its own refusal and exit,
	// beside the 5xx verdict rather than hidden by it.
	bad := t.TempDir()
	t.Setenv("XDG_STATE_HOME", bad)
	if err := os.MkdirAll(filepath.Join(bad, "ccmorph"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "ccmorph", "usage"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := "gw500\tgateway\thttps://gw-500.example\t\tsk-500\n"
	bout, _, bcode := run(t, nil, broken)
	if bcode != 1 {
		t.Fatalf("an unreadable store beside a 500 exited %d: %s", bcode, bout)
	}
	if !strings.Contains(bout, "  gateway answered 500 — check it: ccmorph doctor gw500\n") ||
		!strings.Contains(bout, "usage store not readable") {
		t.Fatalf("the two failures did not both report:\n%s", bout)
	}
	bjson, _, jcode := run(t, []string{"--json"}, broken)
	if jcode != 1 {
		t.Fatalf("json unreadable store exit %d", jcode)
	}
	var bdoc struct {
		Profiles []struct {
			Error             string    `json:"error"`
			Checked           *bool     `json:"checked"`
			GatewayProbeError *probeErr `json:"gateway_probe_error"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(bjson), &bdoc); err != nil {
		t.Fatalf("%v: %s", err, bjson)
	}
	if len(bdoc.Profiles) != 1 || !strings.Contains(bdoc.Profiles[0].Error, "usage store not readable") ||
		bdoc.Profiles[0].Checked == nil || *bdoc.Profiles[0].Checked ||
		bdoc.Profiles[0].GatewayProbeError == nil || bdoc.Profiles[0].GatewayProbeError.Status != 500 {
		t.Fatalf("the receipt-store error and the 5xx verdict did not both survive: %s", bjson)
	}
}

// A native Anthropic API key is asked about its listing too: the screen and
// --json name a refused key (401) with the command that replaces it, while an
// accepted listing, a 403 listing denial, a server error, a transport failure
// and a skipped probe keep their own meanings. The probe stays one GET to
// api.anthropic.com, with doctor's version header, and neither the key nor the
// endpoint's body reaches either stream.
func TestQuotaNativeAPIKeyVerdicts(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "xdg")
	t.Setenv("XDG_STATE_HOME", state)

	const bodyCanary = "secret"
	type sent struct {
		method, host, path, query, version, key, auth string
		bounded                                       bool
	}
	var (
		reqs    []sent
		status  = 401
		dialErr = false
		moved   = false
	)
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		_, bounded := r.Context().Deadline()
		reqs = append(reqs, sent{
			method: r.Method, host: r.URL.Host, path: r.URL.Path,
			query: r.URL.RawQuery, version: r.Header.Get("anthropic-version"),
			key: r.Header.Get("x-api-key"), auth: r.Header.Get("Authorization"),
			bounded: bounded,
		})
		if dialErr {
			return nil, fmt.Errorf("dial api.anthropic.com: no answer")
		}
		if moved {
			resp := reply(302, "")
			resp.Header.Set("Location", "https://elsewhere.example/v1/models")
			return resp, nil
		}
		return reply(status, `{"error":"refused `+bodyCanary+`"}`), nil
	})

	type nativeProbeErr struct {
		Status   int    `json:"status"`
		Reason   string `json:"reason"`
		NextStep string `json:"next_step"`
	}
	type nativeRow struct {
		Profile           string          `json:"profile"`
		Error             string          `json:"error"`
		Checked           *bool           `json:"checked"`
		GatewayProbeError *nativeProbeErr `json:"gateway_probe_error"`
		Spend             *struct {
			MonthUSD      float64  `json:"month_usd"`
			BudgetUSD     *float64 `json:"budget_usd"`
			NoReceiptsYet bool     `json:"no_receipts_yet"`
		} `json:"spend"`
	}
	readRow := func(t *testing.T, out string) nativeRow {
		t.Helper()
		var doc struct{ Profiles []nativeRow }
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if len(doc.Profiles) != 1 {
			t.Fatalf("rows %d: %s", len(doc.Profiles), out)
		}
		return doc.Profiles[0]
	}
	assertProbe := func(t *testing.T, key string) {
		t.Helper()
		if len(reqs) != 1 {
			t.Fatalf("%d requests, want exactly one: %+v", len(reqs), reqs)
		}
		got := reqs[0]
		if got.method != "GET" || got.host != "api.anthropic.com" ||
			got.path != "/v1/models" || got.query != "limit=1" {
			t.Errorf("request = %+v, want GET https://api.anthropic.com/v1/models?limit=1", got)
		}
		if got.version != "2023-06-01" {
			t.Errorf("anthropic-version = %q, want 2023-06-01", got.version)
		}
		if got.key != key || got.auth != "Bearer "+key {
			t.Errorf("credential headers = %q/%q, want the fixture key", got.key, got.auth)
		}
		if !got.bounded {
			t.Error("the probe request carried no deadline")
		}
	}
	assertNoCanary := func(t *testing.T, key string, streams ...string) {
		t.Helper()
		for _, s := range streams {
			for _, canary := range []string{key, bodyCanary} {
				if strings.Contains(s, canary) {
					t.Errorf("%q leaked into %q", canary, s)
				}
			}
		}
	}
	invoke := func(t *testing.T, argv []string, name, base, budget, key string) (string, string, int) {
		t.Helper()
		reqs = nil
		return run(t, argv, name+"\tgateway\t"+base+"\t"+budget+"\t"+key+"\n")
	}

	// The three spellings of Anthropic's own base: omitted, canonical, and a
	// trailing slash. Each carries its own key and records exactly one GET.
	for _, tc := range []struct{ label, base, key string }{
		{"omitted", "", "sk-native-omitted"},
		{"explicit", "https://api.anthropic.com", "sk-native-explicit"},
		{"slash", "https://api.anthropic.com/", "sk-native-slash"},
	} {
		t.Run("401 "+tc.label, func(t *testing.T) {
			status, dialErr, moved = 401, false, false
			out, errOut, code := invoke(t, nil, "broken", tc.base, "", tc.key)
			if code != 0 {
				t.Fatalf("a refusal alone failed the report: exit %d: %s", code, errOut)
			}
			for _, want := range []string{
				"broken\n  no session has written a receipt yet\n  launch one: ccmorph run broken\n",
				"  sign-in refused — replace it: ccmorph config broken\n",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}
			assertProbe(t, tc.key)
			assertNoCanary(t, tc.key, out, errOut)

			jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", tc.base, "", tc.key)
			if jcode != 0 {
				t.Fatalf("json exit %d: %s", jcode, jerr)
			}
			got := readRow(t, jout)
			if got.Error != "" || got.Spend == nil || !got.Spend.NoReceiptsYet {
				t.Errorf("the no-receipts report changed: %+v: %s", got, jout)
			}
			if got.Checked == nil || *got.Checked {
				t.Errorf("checked = %v, want false: %s", got.Checked, jout)
			}
			want := nativeProbeErr{401, "sign-in refused", "replace it: ccmorph config broken"}
			if got.GatewayProbeError == nil || *got.GatewayProbeError != want {
				t.Errorf("gateway_probe_error = %+v, want %+v: %s", got.GatewayProbeError, want, jout)
			}
			assertProbe(t, tc.key)
			assertNoCanary(t, tc.key, jout, jerr)
		})
	}

	// A 403 on the listing is no verdict on the key, on Anthropic's own
	// endpoint as on a gateway: the listing is what the rule denies, and a
	// network policy can answer 403 too, so no key is replaced. add's own key
	// check reads the same status the same way.
	t.Run("403 listing denial", func(t *testing.T) {
		key := "sk-native-403"
		status, dialErr, moved = 403, false, false
		out, errOut, code := invoke(t, nil, "broken", "https://api.anthropic.com", "", key)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if !strings.Contains(out, "broken\n  no session has written a receipt yet\n  launch one: ccmorph run broken\n") {
			t.Errorf("the receipt report changed:\n%s", out)
		}
		for _, bad := range []string{"sign-in refused", "replace it: ccmorph config", "gateway answered", "not reachable"} {
			if strings.Contains(out, bad) {
				t.Errorf("a listing 403 earned %q:\n%s", bad, out)
			}
		}
		assertProbe(t, key)
		assertNoCanary(t, key, out, errOut)

		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "https://api.anthropic.com", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.Checked == nil || !*got.Checked || got.GatewayProbeError != nil {
			t.Errorf("a listing 403 must stay checked with no diagnostic: %+v: %s", got, jout)
		}
		if got.Error != "" {
			t.Errorf("a listing 403 changed the row error: %q: %s", got.Error, jout)
		}
		assertProbe(t, key)
		assertNoCanary(t, key, jout, jerr)
	})

	// A server error keeps its own status and names doctor.
	t.Run("503 server error", func(t *testing.T) {
		key := "sk-native-503"
		status, dialErr, moved = 503, false, false
		out, _, code := invoke(t, nil, "broken", "", "", key)
		if code != 0 || !strings.Contains(out, "  gateway answered 503 — check it: ccmorph doctor broken\n") {
			t.Fatalf("exit %d, no 503 verdict:\n%s", code, out)
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		want := nativeProbeErr{503, "gateway answered 503", "check it: ccmorph doctor broken"}
		if got.Checked == nil || *got.Checked || got.GatewayProbeError == nil || *got.GatewayProbeError != want {
			t.Errorf("503 row = %+v, want %+v: %s", got, want, jout)
		}
		assertProbe(t, key)
	})

	// An accepted listing is health with no diagnostic.
	t.Run("200 accepted listing", func(t *testing.T) {
		key := "sk-native-200"
		status, dialErr, moved = 200, false, false
		out, _, code := invoke(t, nil, "broken", "", "", key)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		for _, bad := range []string{"sign-in refused", "gateway answered", "not reachable"} {
			if strings.Contains(out, bad) {
				t.Errorf("a 200 earned %q:\n%s", bad, out)
			}
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.Checked == nil || !*got.Checked || got.GatewayProbeError != nil {
			t.Errorf("200 row = %+v, want checked true and no probe error: %s", got, jout)
		}
		assertProbe(t, key)
	})

	// No answer keeps the unreachable pair and no HTTP diagnostic.
	t.Run("transport failure", func(t *testing.T) {
		key := "sk-native-down"
		dialErr, moved = true, false
		out, _, code := invoke(t, nil, "broken", "", "", key)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		want := "  gateway not reachable — spend from local receipts only\n" +
			"  check it: ccmorph doctor broken\n"
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.Checked == nil || *got.Checked || got.GatewayProbeError != nil {
			t.Errorf("unreachable row = %+v, want unchecked with no probe error: %s", got, jout)
		}
		assertProbe(t, key)
	})

	// A profile with no key sends nothing and carries neither field.
	for _, base := range []string{"", "https://api.anthropic.com"} {
		t.Run("no key "+base, func(t *testing.T) {
			dialErr, moved = false, false
			out, _, code := invoke(t, nil, "broken", base, "", "")
			if code != 0 {
				t.Fatalf("exit %d", code)
			}
			if len(reqs) != 0 {
				t.Fatalf("a keyless profile sent %+v", reqs)
			}
			for _, bad := range []string{"sign-in refused", "gateway answered", "not reachable"} {
				if strings.Contains(out, bad) {
					t.Errorf("a skipped probe earned %q:\n%s", bad, out)
				}
			}
			jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", base, "", "")
			if jcode != 0 {
				t.Fatalf("json exit %d: %s", jcode, jerr)
			}
			if len(reqs) != 0 {
				t.Fatalf("a keyless profile sent %+v in json mode", reqs)
			}
			var raw struct {
				Profiles []map[string]json.RawMessage `json:"profiles"`
			}
			if err := json.Unmarshal([]byte(jout), &raw); err != nil || len(raw.Profiles) != 1 {
				t.Fatalf("%v: %s", err, jout)
			}
			for _, k := range []string{"checked", "gateway_probe_error"} {
				if _, ok := raw.Profiles[0][k]; ok {
					t.Errorf("a skipped probe carries %q: %s", k, jout)
				}
			}
		})
	}

	// A redirect is refused, so the key stays on its own host; the answer is
	// still an answer, with no diagnostic and no second request.
	t.Run("redirect stays one answer", func(t *testing.T) {
		key := "sk-native-302"
		dialErr, moved = false, true
		out, _, code := invoke(t, nil, "broken", "", "", key)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		if strings.Contains(out, "sign-in refused") || strings.Contains(out, "gateway answered") {
			t.Errorf("a redirect earned a diagnostic:\n%s", out)
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.Checked == nil || !*got.Checked || got.GatewayProbeError != nil {
			t.Errorf("redirect row = %+v, want checked true and no probe error: %s", got, jout)
		}
		assertProbe(t, key)
	})

	// The verdict does not replace the spend beside it: a same-day receipt and
	// a budget survive a refused key.
	t.Run("refusal beside spend", func(t *testing.T) {
		key := "sk-native-spend"
		status, dialErr, moved = 401, false, false
		writeReceipt(t, filepath.Join(state, "ccmorph", "usage", "2026-10-20", "resp_1.json"),
			"resp_1", "turn_a", "2026-10-20T09:00:00Z", 2, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
		out, _, code := invoke(t, nil, "gw", "", "50", key)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		want := "  today $2.00 · month $2.00 of $50\n" +
			"  sign-in refused — replace it: ccmorph config gw\n"
		if !strings.Contains(out, want) {
			t.Fatalf("the receipt report and verdict did not both print:\n%s", out)
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "gw", "", "50", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.Spend == nil || got.Spend.MonthUSD != 2 || got.Spend.BudgetUSD == nil || *got.Spend.BudgetUSD != 50 {
			t.Errorf("the spend did not survive the verdict: %+v: %s", got, jout)
		}
		assertProbe(t, key)
	})

	// A name at the maximum length keeps its whole config command.
	t.Run("max-length name", func(t *testing.T) {
		key := "sk-native-long"
		long := strings.Repeat("a", profile.MaxNameLen)
		status, dialErr, moved = 401, false, false
		out, _, code := invoke(t, nil, long, "", "", key)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		if !strings.Contains(out, "replace it: ccmorph config "+long) {
			t.Fatalf("the max-length row lost its command:\n%s", out)
		}
		jout, jerr, jcode := invoke(t, []string{"--json"}, long, "", "", key)
		if jcode != 0 {
			t.Fatalf("json exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if got.GatewayProbeError == nil || got.GatewayProbeError.NextStep != "replace it: ccmorph config "+long {
			t.Errorf("the max-length row lost its command: %+v: %s", got, jout)
		}
		assertProbe(t, key)
	})

	// An unreadable receipt store keeps its refusal and exit beside the
	// endpoint's verdict.
	t.Run("unreadable store", func(t *testing.T) {
		key := "sk-native-store"
		bad := t.TempDir()
		t.Setenv("XDG_STATE_HOME", bad)
		if err := os.MkdirAll(filepath.Join(bad, "ccmorph"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bad, "ccmorph", "usage"), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		status, dialErr, moved = 401, false, false
		out, _, code := invoke(t, nil, "broken", "", "", key)
		if code != 1 {
			t.Fatalf("an unreadable store beside a refusal exited %d: %s", code, out)
		}
		if !strings.Contains(out, "  sign-in refused — replace it: ccmorph config broken\n") ||
			!strings.Contains(out, "usage store not readable") {
			t.Fatalf("the two failures did not both report:\n%s", out)
		}
		assertProbe(t, key)
		jout, jerr, jcode := invoke(t, []string{"--json"}, "broken", "", "", key)
		if jcode != 1 {
			t.Fatalf("json unreadable store exit %d: %s", jcode, jerr)
		}
		got := readRow(t, jout)
		if !strings.Contains(got.Error, "usage store not readable") ||
			got.Checked == nil || *got.Checked || got.GatewayProbeError == nil ||
			got.GatewayProbeError.Status != 401 ||
			got.GatewayProbeError.NextStep != "replace it: ccmorph config broken" {
			t.Errorf("the store error and the verdict did not both survive: %+v: %s", got, jout)
		}
		assertProbe(t, key)
		t.Setenv("XDG_STATE_HOME", state)
	})
}

// The router's pacing read must not ask a native key's listing: a refresh adds
// no credential request, and the local spend it paces on is unchanged.
func TestQuotaRouterDoesNotProbeNativeKeys(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, "xdg")
	t.Setenv("XDG_STATE_HOME", state)
	writeReceipt(t, filepath.Join(state, "ccmorph", "usage", "2026-10-20", "resp_1.json"),
		"resp_1", "turn_a", "2026-10-20T09:00:00Z", 2, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))

	calls := 0
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		calls++
		return reply(401, `{"error":"refused"}`), nil
	})
	var out bytes.Buffer
	if code := MainForRouter(strings.NewReader("gw\tgateway\t\t50\tsk-native-router\n"), &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if calls != 0 {
		t.Fatalf("the router's read sent %d requests, want none", calls)
	}
	var doc struct {
		Profiles []map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if len(doc.Profiles) != 1 {
		t.Fatalf("rows %d: %s", len(doc.Profiles), out.String())
	}
	for _, k := range []string{"checked", "gateway_probe_error"} {
		if _, ok := doc.Profiles[0][k]; ok {
			t.Errorf("the router's read carries %q: %s", k, out.String())
		}
	}
	var spend struct {
		MonthUSD  float64  `json:"month_usd"`
		BudgetUSD *float64 `json:"budget_usd"`
	}
	if err := json.Unmarshal(doc.Profiles[0]["spend"], &spend); err != nil {
		t.Fatal(err)
	}
	if spend.MonthUSD != 2 || spend.BudgetUSD == nil || *spend.BudgetUSD != 50 {
		t.Errorf("the router's month total changed: %+v: %s", spend, out.String())
	}
}

// The shared reader must answer exactly as the hand-written struct decoders
// did: json matches struct tags without case, skips fields the reader does not
// name, and merges a repeated object key into the field already decoded.
func TestBalanceFieldAnswersLikeTheStructReaders(t *testing.T) {
	readers := map[string]func([]byte) (string, error){
		"moonshot":    balanceField("data.available_balance", "USD"),
		"siliconflow": balanceField("data.totalBalance", "CNY"),
		"stepfun":     balanceField("balance", "USD"),
	}
	cases := []struct {
		gateway, body, want string
		unreadable          bool
	}{
		{"moonshot", `{"Data":{"Available_Balance":12.3}}`, "$12.30", false},
		{"siliconflow", `{"DATA":{"TOTALBALANCE":"8.5"}}`, "¥8.50", false},
		{"stepfun", `{"Balance":3}`, "$3.00", false},
		{"stepfun", `{"balance":3,"unused":1e400}`, "$3.00", false},
		{"moonshot", `{"data":{"available_balance":12.3},"data":{"unused":1}}`, "$12.30", false},
		{"moonshot", `{"data":{"available_balance":12.3},"data":null}`, "$12.30", false},
		{"moonshot", `{"data":[]}`, "", true},
		{"siliconflow", `{"data":{"totalBalance":true}}`, "", true},
		{"stepfun", `{}`, "", true},
	}
	for _, c := range cases {
		got, err := readers[c.gateway]([]byte(c.body))
		if c.unreadable {
			if err == nil {
				t.Errorf("%s %s: got %q, want unreadable", c.gateway, c.body, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s %s: got %q %v, want %q", c.gateway, c.body, got, err, c.want)
		}
	}
}

func TestDeepseekShowsEmptyWalletsOnlyWhenAllAreEmpty(t *testing.T) {
	got, err := deepseekBalance([]byte(`{"balance_infos":[{"currency":"USD","total_balance":"0.00"},{"currency":"CNY","total_balance":0}]}`))
	if err != nil || got != "$0.00 ¥0.00" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := deepseekBalance([]byte(`{"balance_infos":[]}`)); err == nil {
		t.Fatal("an empty wallet list is unreadable, not zero")
	}
}

// A past day folder's tally is kept and reused, and counted again once a row
// lands in it; today's folder is always read.
func TestQuotaSpendKeepsPastDaysUntilTheyChange(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	write := func(day, n, stamp string) {
		dir := filepath.Join(usage, day)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw := `{"profile":"gw","timestamp":"` + stamp + `","usage":{"cost":1},"complete":true}`
		if err := os.WriteFile(filepath.Join(dir, n+".json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	write("2026-10-05", "a", "2026-10-05T01:00:00Z")
	write("2026-10-20", "b", "2026-10-20T09:00:00Z")
	if s := read(); s.MonthTurns != 2 || s.TodayTurns != 1 {
		t.Fatalf("first read %+v", s)
	}
	cache := filepath.Join(state, "ccmorph", "quota", "spend", "2026-10-05.json")
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("past day not kept: %v", err)
	}
	// A kept tally is used as is: a row removed behind the folder's back
	// (mtime restored) still counts, which proves the files were not read.
	info, _ := os.Stat(filepath.Join(usage, "2026-10-05"))
	os.Remove(filepath.Join(usage, "2026-10-05", "a.json"))
	os.Chtimes(filepath.Join(usage, "2026-10-05"), info.ModTime(), info.ModTime())
	if s := read(); s.MonthTurns != 2 {
		t.Fatalf("kept tally not reused: %+v", s)
	}
	// A row linked into the past day changes the folder: it is counted again.
	write("2026-10-05", "c", "2026-10-05T02:00:00Z")
	write("2026-10-05", "d", "2026-10-05T03:00:00Z")
	write("2026-10-20", "e", "2026-10-20T10:00:00Z")
	if s := read(); s.MonthTurns != 4 || s.TodayTurns != 2 || s.MonthUSD != 4 {
		t.Fatalf("changed day not recounted: %+v", s)
	}
	// Today's receipts are re-read when they change and dropped when gone.
	today := filepath.Join(usage, "2026-10-20")
	raw := `{"profile":"gw","timestamp":"2026-10-20T09:00:00Z","usage":{"cost":5.5},"complete":true}`
	if err := os.WriteFile(filepath.Join(today, "b.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(today, "e.json"))
	if s := read(); s.TodayTurns != 1 || s.TodayUSD != 5.5 || s.MonthTurns != 3 {
		t.Fatalf("today's change not seen: %+v", s)
	}
}

// The invariants every spend read keeps (#538), written down before the cache
// shape changed so the tests below could be checked against them:
//
//   - One response counts once wherever the store holds it: a flat copy and a
//     day folder's, or copies in two day folders, are one turn (#298, #514).
//   - A receipt is parsed only when its file or folder changed. An unchanged
//     store is answered from what the last read kept.
//   - A closed day is reused until its folder's mtime changes, the mtime is
//     taken before the files are read, and only a closed read that read every
//     receipt validates the snapshot: a row linked in during the read recounts
//     on the next call, and a receipt rewritten in place while the day was open
//     is read again once it closes.
//   - Today's folder is statted per file, never by folder mtime alone: a
//     writer's in-place rewrite changes a file and not the folder.
//   - An unchanged store decodes no row: the memo check stats the flat
//     receipts, then lists and stats the day folders, and loads no cache that
//     keeps rows.
//   - A rebuild reads the flat receipts before it lists the day folders and
//     samples their mtimes: a move links the day name first (making the folder
//     if it must) and removes the flat name after, so one of the two reads
//     holds the row whatever moment the move lands in.
//   - A receipt that could not be read is left out of every index and retried
//     on the next read, never remembered as an absent row.
//   - The day folders read are the month window's, and a read that touched
//     only today reads only today's folder.

// An unchanged store is answered from what the last read kept: no receipt is
// parsed again (#538). Every receipt is rewritten in place with a different
// cost, keeping each file's size and its mtime, so the store looks unchanged
// and a read that opens any receipt charges the new price.
func TestQuotaSpendAnUnchangedStoreParsesNoReceipt(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "a.json"),
		"resp_a", "turn_a", "2026-10-18T09:00:00Z", 1, closed)
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "b.json"),
		"resp_b", "turn_b", "2026-10-20T09:00:00Z", 2, today)
	writeReceipt(t, filepath.Join(usage, "c.json"),
		"resp_c", "turn_c", "2026-10-18T10:00:00Z", 4, closed)
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 7 || s.MonthTurns != 3 || s.TodayUSD != 2 || s.TodayTurns != 1 {
		t.Fatalf("cold read %+v", s)
	}
	// Same sizes, same mtimes, different numbers: only a read that parses a
	// receipt can tell the difference.
	for path, cost := range map[string][2]string{
		filepath.Join(usage, "2026-10-18", "a.json"): {"1", "9"},
		filepath.Join(usage, "2026-10-20", "b.json"): {"2", "8"},
		filepath.Join(usage, "c.json"):               {"4", "6"},
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.Replace(raw, []byte(`"cost":`+cost[0]), []byte(`"cost":`+cost[1]), 1)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	if s := read(); s.MonthUSD != 7 || s.MonthTurns != 3 || s.TodayUSD != 2 || s.TodayTurns != 1 {
		t.Fatalf("an unchanged store was read again: %+v", s)
	}
	// A closed day keeps its rows in one cache: the per-file index that used to
	// sit beside them as <day>.open.json is the same store now (#538).
	if old, _ := filepath.Glob(filepath.Join(state, "ccmorph", "quota", "spend", "*.open.json")); len(old) != 0 {
		t.Fatalf("redundant open-day index left behind: %v", old)
	}
}

// A flat receipt is read once and kept with its size and mtime, like a day
// folder's: an unchanged flat row is not parsed again when another day
// changes (#538).
func TestQuotaSpendAnUnchangedFlatRowIsNotParsedAgain(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	flat := filepath.Join(usage, "resp_flat.json")
	writeReceipt(t, flat, "resp_flat", "turn_a", "2026-10-18T09:00:00Z", 1,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 1 {
		t.Fatalf("cold read %+v", s)
	}
	info, err := os.Stat(flat)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(flat)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"cost":1`), []byte(`"cost":9`), 1)
	if err := os.WriteFile(flat, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(flat, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A new receipt in today's folder changes the store, so the read rebuilds;
	// the flat row's file still looks unchanged and keeps its first price.
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "b.json"),
		"resp_b", "turn_b", "2026-10-20T09:00:00Z", 2, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	if s := read(); s.MonthUSD != 3 || s.MonthTurns != 2 {
		t.Fatalf("an unchanged flat row was parsed again: %+v", s)
	}
}

// The totals a cold store reports are the totals every later read reports:
// the shapes #514 counts stay counted once, whether the read built its caches
// or reused them (#538).
func TestQuotaSpendColdAndSteadyReadsAgree(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	// One response in two closed folders, one response flat and in its day
	// folder, a flat row a move left behind, an unpriced turn, a prior month.
	writeReceipt(t, filepath.Join(usage, "2026-10-05", "resp_1.json"),
		"resp_1", "turn_a", "2026-10-05T09:00:00Z", 1, time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-06", "resp_1.json"),
		"resp_1", "turn_a", "2026-10-05T09:00:00Z", 1, time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "resp_2.json"),
		"resp_2", "turn_b", "2026-10-04T09:00:00Z", 2, time.Date(2026, 10, 4, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "resp_3.json"),
		"resp_3", "turn_c", "2026-10-20T09:00:00Z", 0.5, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "resp_4.json"),
		"resp_4", "turn_d", "2026-10-20T08:00:00Z", 4, time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "resp_4.json"),
		"resp_4", "turn_d", "2026-10-20T08:00:00Z", 4, time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC))
	unpriced := []byte(`{"response_id":"resp_5","turn_id":"turn_e","profile":"gw",` +
		`"timestamp":"2026-10-20T10:00:00Z","usage":{"input_tokens":100},"complete":true}`)
	if err := os.WriteFile(filepath.Join(usage, "2026-10-20", "resp_5.json"), unpriced, 0o600); err != nil {
		t.Fatal(err)
	}
	writeReceipt(t, filepath.Join(usage, "2026-09-15", "resp_6.json"),
		"resp_6", "turn_f", "2026-09-15T09:00:00Z", 8, time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC))
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	cold := *read()
	if cold.MonthUSD != 7.5 || cold.MonthTurns != 5 || cold.TodayUSD != 4.5 ||
		cold.TodayTurns != 3 || cold.UnpricedTurns != 1 || cold.MonthTokens != 100 {
		t.Fatalf("cold read %+v", cold)
	}
	// A process starting with no cache answers the same, and so does one that
	// reuses the cache the first read left.
	if err := os.RemoveAll(filepath.Join(state, "ccmorph", "quota", "spend")); err != nil {
		t.Fatal(err)
	}
	if got := *read(); got != cold {
		t.Fatalf("a cold read with no cache %+v, with a cache %+v", got, cold)
	}
	if got := *read(); got != cold {
		t.Fatalf("steady read %+v, cold read %+v", got, cold)
	}
}

// A folder that was open when an earlier build last read it left its per-file
// index as <day>.open.json and no day cache: closing the day must not rescan
// every receipt. The old index's rows are reused, and the old store retired
// (#538).
func TestQuotaSpendReusesTheOldOpenDayIndex(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	receiptPath := filepath.Join(usage, "2026-10-19", "a.json")
	writeReceipt(t, receiptPath, "resp_a", "turn_a", "2026-10-19T09:00:00Z", 9,
		time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC))
	info, err := os.Stat(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	spend := filepath.Join(state, "ccmorph", "quota", "spend")
	if err := os.MkdirAll(spend, 0o700); err != nil {
		t.Fatal(err)
	}
	// The index #536 kept while the folder was open: the row it read then cost
	// 1, and the file is unchanged since.
	row, err := json.Marshal(legacyRow{Profile: "gw", Stamp: "2026-10-19T09:00:00Z",
		Key: "resp_a\x002026-10-19T09:00:00Z\x00turn_a", Cost: 1, Priced: true})
	if err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf(`{"a.json":{"v":1,"s":%d,"m":%d,"r":%s}}`,
		info.Size(), info.ModTime().UnixNano(), row)
	if err := os.WriteFile(filepath.Join(spend, "2026-10-19.open.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := spendEntry("gw", "").Spend
	if s.MonthUSD != 1 || s.MonthTurns != 1 {
		t.Fatalf("the old per-file index was not reused: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(spend, "2026-10-19.open.json")); !os.IsNotExist(err) {
		t.Fatalf("the redundant per-file index is still on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spend, "2026-10-19.json")); err != nil {
		t.Fatalf("the one day cache was not written: %v", err)
	}
}

// The spend read opens only the day folders its month window touches: a folder
// for a day this month has not reached, and one from an earlier month, are not
// read even when they hold a row whose stamp would count — the window is the
// month, and the folder names are its index (#227, #538).
func TestQuotaSpendReadsOnlyItsWindow(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	// Outside the window by name, in it by stamp: only a reader that opened the
	// folder could count either.
	writeReceipt(t, filepath.Join(usage, "2026-10-21", "later.json"),
		"resp_later", "turn_l", "2026-10-21T09:00:00Z", 5,
		time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-09-15", "before.json"),
		"resp_before", "turn_b", "2026-10-05T09:00:00Z", 7,
		time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-05", "inside.json"),
		"resp_inside", "turn_i", "2026-10-05T09:00:00Z", 1,
		time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC))
	if s := spendEntry("gw", "").Spend; s.MonthUSD != 1 || s.MonthTurns != 1 ||
		s.TodayUSD != 0 || s.TodayTurns != 0 || s.UnpricedTurns != 0 {
		t.Fatalf("a folder outside the month window was read: %+v", s)
	}
}

func TestQuotaSpendFiltersMonthFirstReceipts(t *testing.T) {
	// Same fixed instant and stamps as the Python FIFO fixture regression.
	hkt := time.FixedZone("HKT", 8*3600)
	useClock(t, time.Date(2026, 12, 4, 0, 58, 0, 0, hkt))
	time.Local = hkt
	for _, tc := range []struct {
		name, stamp string
		turns       int
	}{
		{"before", "2026-11-30T09:00:00Z", 0},
		{"inside", "2026-11-30T17:00:00Z", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			stamp, err := time.Parse(time.RFC3339, tc.stamp)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(state, "ccmorph", "usage", "2026-11-30", "row.json")
			writeReceipt(t, path, "response", "turn", tc.stamp, 0.01, stamp)
			out, stderr, code := run(t, []string{"--json"}, "gw\tgateway\t\t\n")
			if code != 0 {
				t.Fatalf("quota exit %d: %s", code, stderr)
			}
			var doc struct {
				Profiles []Entry `json:"profiles"`
			}
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Profiles) != 1 || doc.Profiles[0].Spend == nil || doc.Profiles[0].Spend.MonthTurns != tc.turns {
				t.Fatalf("stamp %s: want %d month turns, got %s", tc.stamp, tc.turns, out)
			}
		})
	}
}

// A new day moves yesterday's folder into the closed set and resets today's
// counts — on the process that kept yesterday's answer, on a fresh one, and
// with a row of the new day beside the old ones (#538).
func TestQuotaSpendDoesNotKeepYesterdaysTodayCounts(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	writeReceipt(t, filepath.Join(usage, "2026-10-19", "old.json"),
		"r_old", "t_old", "2026-10-19T09:00:00Z", 1, time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC))
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "today.json"),
		"r_today", "t_today", "2026-10-20T09:00:00Z", 2, time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	read := func() *Spend { return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 3 || s.TodayUSD != 2 || s.TodayTurns != 1 || s.MonthTurns != 2 {
		t.Fatalf("first day %+v", s)
	}
	// The next day both rows are the month's, neither is today's.
	now = func() time.Time { return time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC) }
	if s := read(); s.MonthUSD != 3 || s.TodayUSD != 0 || s.TodayTurns != 0 || s.MonthTurns != 2 {
		t.Fatalf("a kept answer still called yesterday today: %+v", s)
	}
	// A process starting on the new day agrees.
	tallyMemo.key = ""
	if s := read(); s.MonthUSD != 3 || s.TodayUSD != 0 || s.TodayTurns != 0 || s.MonthTurns != 2 {
		t.Fatalf("a fresh process kept yesterday's today: %+v", s)
	}
	// A row of the new day is today and counts once beside the old ones.
	writeReceipt(t, filepath.Join(usage, "2026-10-21", "new.json"),
		"r_new", "t_new", "2026-10-21T09:00:00Z", 4, time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC))
	tallyMemo.key = ""
	if s := read(); s.MonthUSD != 7 || s.TodayUSD != 4 || s.TodayTurns != 1 || s.MonthTurns != 3 {
		t.Fatalf("the new day's row was not counted: %+v", s)
	}
}

// The move links a row's day name before it removes the flat name, and the
// read goes flat first: the row counts once at each step, never zero and never
// twice (#298, #514).
func TestQuotaSpendCountsARowOnceAcrossTheMovesSteps(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	flat := filepath.Join(usage, "r1.json")
	dayDir := filepath.Join(usage, "2026-10-18")
	writeReceipt(t, flat, "r1", "t1", "2026-10-18T09:00:00Z", 1.5,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 1.5 || s.MonthTurns != 1 {
		t.Fatalf("flat only %+v", s)
	}
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(flat, filepath.Join(dayDir, "r1.json")); err != nil {
		t.Skipf("the filesystem has no hardlinks: %v", err)
	}
	if s := read(); s.MonthUSD != 1.5 || s.MonthTurns != 1 {
		t.Fatalf("linked, flat name still there %+v", s)
	}
	if err := os.Remove(flat); err != nil {
		t.Fatal(err)
	}
	if s := read(); s.MonthUSD != 1.5 || s.MonthTurns != 1 {
		t.Fatalf("moved %+v", s)
	}
}

// A move lands while the store is read: it links the row's day name and removes
// the flat name. The flat store is read before any closed day's mtime is
// sampled, so a row the flat read no longer holds is still found through the
// day folder the link changed — the base built before the move cannot answer
// (#538).
func TestQuotaSpendCountsARowMovedBeforeTheFlatRead(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "a.json"),
		"resp_a", "turn_a", "2026-10-18T09:00:00Z", 1, closed)
	flat := filepath.Join(usage, "b.json")
	writeReceipt(t, flat, "resp_b", "turn_b", "2026-10-18T10:00:00Z", 1, closed)
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
		"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 3 || s.MonthTurns != 3 {
		t.Fatalf("cold read %+v", s)
	}
	// A new receipt today invalidates the month memo, so the next read rebuilds
	// the closed days instead of answering from the last one.
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t2.json"),
		"resp_t2", "turn_t2", "2026-10-20T10:00:00Z", 1, today)
	var hookErr error
	beforeFlat = func() {
		beforeFlat = nil
		if hookErr = os.Link(flat, filepath.Join(usage, "2026-10-18", "b.json")); hookErr == nil {
			hookErr = os.Remove(flat)
		}
	}
	t.Cleanup(func() { beforeFlat = nil })
	if s := read(); s.MonthUSD != 4 || s.MonthTurns != 4 || s.TodayUSD != 2 || s.TodayTurns != 2 {
		t.Fatalf("a row moved before the flat read was lost: %+v", s)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
}

// A move lands between the flat read's listing and its reads — the link into
// the day folder, then the flat name's remove, as the background move every
// adapter start runs does. A name the listing saw but the reads cannot open is
// gone, not unreadable: the read stays whole with no permission verdict, and
// the row counts through the day name the link made, this same read's day
// listing holding it (#552).
func TestQuotaSpendCountsARowAMoveRelocatesBetweenItsListingAndReads(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "a.json"),
		"resp_a", "turn_a", "2026-10-18T09:00:00Z", 1, closed)
	flat := filepath.Join(usage, "b.json")
	writeReceipt(t, flat, "resp_b", "turn_b", "2026-10-18T10:00:00Z", 2, closed)
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
		"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
	// The move's relocation lands between the flat listing and its reads: the
	// day-folder name is linked, then the flat name removed.
	var hookErr error
	receiptsMarked = func(dir string) {
		if dir != usage {
			return
		}
		receiptsMarked = nil
		if hookErr = os.Link(flat, filepath.Join(usage, "2026-10-18", "b.json")); hookErr == nil {
			hookErr = os.Remove(flat)
		}
	}
	t.Cleanup(func() { receiptsMarked = nil })
	read := func() Entry { tallyMemo.key = ""; return spendEntry("gw", "") }
	e := read()
	if e.Error != "" || e.Spend == nil {
		t.Fatalf("kind 58: a receipt the move relocated between the flat listing and its read was answered as an unreadable store (observed %+v, want no error and a spend): the mover's ENOENT at stat or open is relocation, not a permissions verdict; repair: skip the vanished name without marking the store unreadable or partial, so the day name the move's link made still counts the row", e)
	}
	if s := e.Spend; s.MonthUSD != 4 || s.MonthTurns != 3 || s.TodayUSD != 1 || s.TodayTurns != 1 {
		t.Fatalf("kind 58: a row a move relocated between the listing and the reads was lost or double-counted (observed month $%.2f/%d turns, today $%.2f/%d turns; want month $4.00/3 turns, today $1.00/1 turn): the flat name left after the listing and its day name was created only after it, so a name-keyed read loses the row or counts both names; repair: skip the vanished flat name without a verdict and count the row through the day name the move's link made", s.MonthUSD, s.MonthTurns, s.TodayUSD, s.TodayTurns)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
}

// A name that leaves between the listing and its own stat — the move's remove
// landing inside the listing's step — is skipped the way canRead skips a path
// that is gone: no partial, and the folder's read stays whole (#552).
func TestQuotaSpendSkipsANameThatLeftBeforeItsStat(t *testing.T) {
	dir := t.TempDir()
	writeReceipt(t, filepath.Join(dir, "a.json"), "resp_a", "turn_a",
		"2026-10-18T09:00:00Z", 1, time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	receiptsListed = func(dir string) {
		receiptsListed = nil
		if err := os.Remove(filepath.Join(dir, "a.json")); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { receiptsListed = nil })
	marks, partial, ok := receiptMarks(dir)
	if !ok {
		t.Fatal("kind 58: a folder whose receipt left between the listing and its stat was answered as unreadable (observed ok=false, want ok=true): the mover's remove is relocation, not a permissions fault; repair: treat a name gone at stat as skipped, never as an unreadable folder")
	}
	if partial {
		t.Fatal("kind 58: a name that left before its stat marked the read partial (observed partial=true, want false): the mover's remove is relocation, not an unreadable receipt; repair: skip the vanished name without a partial verdict")
	}
	if len(marks) != 0 {
		t.Fatalf("kind 58: a name that left before its stat was kept as a receipt (observed marks %+v, want none): the listing saw a name the mover removed before its stat; repair: skip it as gone, never as a receipt or an unreadable one", marks)
	}
}

// A writer rewrites a receipt in place while its day is open: the file changes
// and the folder does not, so the first closed read must stat the receipts
// rather than trust the open read's snapshot (#538).
func TestQuotaSpendRereadsAnOpenDayWhenItCloses(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	path := filepath.Join(usage, "2026-10-20", "a.json")
	writeReceipt(t, path, "resp_a", "turn_a", "2026-10-20T09:00:00Z", 1,
		time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 1 || s.TodayUSD != 1 || s.MonthTurns != 1 {
		t.Fatalf("open day %+v", s)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"cost":1`), []byte(`"cost":9`), 1)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rewritten := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, rewritten, rewritten); err != nil {
		t.Fatal(err)
	}
	useClock(t, time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
	if s := read(); s.MonthUSD != 9 || s.MonthTurns != 1 || s.TodayUSD != 0 || s.TodayTurns != 0 {
		t.Fatalf("a closed day kept its open snapshot: %+v", s)
	}
}

// A receipt the read cannot open is not an absent row: a permission error may
// pass. The index leaves it out, and the next read — with the file readable
// again at the same size and mtime — counts it (#538).
func TestQuotaSpendRetriesAFlatReceiptItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	path := filepath.Join(usage, "a.json")
	writeReceipt(t, path, "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	read := func() Entry { tallyMemo.key = ""; return spendEntry("gw", "") }
	// The receipt is skipped and named, never counted and never a healthy zero:
	// the spend is every other receipt's (none here), the total report and the
	// export give the same store (#654).
	if e := read(); !strings.Contains(e.Error, "a.json") || e.Spend == nil ||
		e.Spend.MonthTurns != 0 || e.Spend.UnreadableReceipts != 1 {
		t.Fatalf("kind 58: a genuinely unreadable receipt was not skipped and named (observed entry %+v, spend %+v; want the error to name a.json, 0 month turns and 1 unreadable receipt): a permissions error is a real unreadable receipt, not the mover's ENOENT; repair: skip it, name it, and leave it out of the totals without caching absence", e, e.Spend)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := read().Spend; s.MonthUSD != 2 || s.MonthTurns != 1 {
		t.Fatalf("kind 58: a receipt that could not be read was remembered as absent (observed %+v, want month $2.00/1 turn): an unreadable receipt's absence must not be cached; repair: re-read the name once the permission returns, so its bytes still count", s)
	}
}

// The same retry holds for a name the move took between the listing and the
// read: a vanished receipt is not remembered as absence either, so the name's
// return — same bytes, same size, same mtime — is read again and counts, the
// way a permission that returns is (#552, kin to #538).
func TestQuotaSpendRetriesAFlatReceiptTheMoveTook(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	flat := filepath.Join(usage, "a.json")
	when := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	writeReceipt(t, flat, "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2, when)
	// The move's remove lands between the flat listing and its reads; its link
	// went to a folder outside this month's window, so nothing holds the row.
	receiptsMarked = func(dir string) {
		if dir != usage {
			return
		}
		receiptsMarked = nil
		if err := os.Remove(flat); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { receiptsMarked = nil })
	read := func() Entry { tallyMemo.key = ""; return spendEntry("gw", "") }
	if e := read(); e.Error != "" || e.Spend == nil {
		t.Fatalf("kind 58: a receipt the move took between the flat listing and its read was answered as an unreadable store (observed %+v, want no error and a spend): the mover's ENOENT at open is relocation, not a permissions verdict; repair: skip the vanished name without marking the store unreadable or caching absence", e)
	}
	if s := read().Spend; s.MonthUSD != 0 || s.MonthTurns != 0 {
		t.Fatalf("kind 58: a store whose one receipt a move took mid-read was not empty (observed %+v, want month $0.00/0 turns): the moved name is gone, not unreadable; repair: skip it without a verdict and cache no absence", s)
	}
	// The name returns with the very bytes and times it left with.
	writeReceipt(t, flat, "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2, when)
	if s := read().Spend; s.MonthUSD != 2 || s.MonthTurns != 1 {
		t.Fatalf("kind 58: a receipt that returned after a mid-read move was remembered as absent (observed %+v, want month $2.00/1 turn): a name the move took must not be cached as absent; repair: re-read the name when it returns with the same bytes and times", s)
	}
}

// The same retry holds for a closed day: its cache is keyed by the folder's
// mtime, which a permission change does not touch, so an incomplete read must
// not be kept as the day's answer (#538).
func TestQuotaSpendRetriesAClosedDayReceiptItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	path := filepath.Join(usage, "2026-10-18", "a.json")
	writeReceipt(t, path, "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	read := func() Entry { tallyMemo.key = ""; return spendEntry("gw", "") }
	// The receipt is skipped and named, never counted and never a healthy zero:
	// the spend is every other receipt's (none here), the total report and the
	// export give the same store (#654).
	if e := read(); !strings.Contains(e.Error, "a.json") || e.Spend == nil ||
		e.Spend.MonthTurns != 0 || e.Spend.UnreadableReceipts != 1 {
		t.Fatalf("an unreadable receipt was not skipped and named: %+v %+v", e, e.Spend)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := read().Spend; s.MonthUSD != 2 || s.MonthTurns != 1 {
		t.Fatalf("a closed day remembered an unreadable receipt as absent: %+v", s)
	}
}

// A month whose store could not be read is not an empty month: the run says so
// in one plain line and fails, never a healthy $0.00, and the day folder's
// permissions returning is the only fix the next run needs (#545).
func TestQuotaSpendNamesAMonthWhoseStoreItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	day := filepath.Join(usage, "2026-10-18")
	writeReceipt(t, filepath.Join(day, "a.json"), "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	if err := os.Chmod(day, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(day, 0o700) })
	// A fresh process reads the store again: the tally memo is this process's.
	read := func() (string, int) {
		tallyMemo.key = ""
		out, _, code := run(t, nil, "gw\tgateway\t\t\n")
		return out, code
	}
	out, code := read()
	if code == 0 {
		t.Fatal("a run that could not read the store exited zero")
	}
	if !strings.Contains(out, "usage store not readable") {
		t.Fatalf("the run did not say the store was unreadable: %q", out)
	}
	if strings.Contains(out, "$0.00") || strings.Contains(out, "not used this month") {
		t.Fatalf("the run answered a store it could not read as a healthy zero: %q", out)
	}
	// The read recovers: nothing kept the empty month as the answer.
	if err := os.Chmod(day, 0o700); err != nil {
		t.Fatal(err)
	}
	out, code = read()
	if code != 0 {
		t.Fatalf("exit %d after the store returned", code)
	}
	if !strings.Contains(out, "month $2.00") {
		t.Fatalf("the recovered read did not report the receipt: %q", out)
	}
}

// The whole store unreadable is the same never-a-zero rule at the listing's
// own surface, and it is never remembered as absence: neither the month memo
// nor the closed-days base is kept for a read that could not list the store,
// so the next run retries it instead of serving the cached empty month (#545).
func TestQuotaSpendDoesNotKeepAStoreItCouldNotReadAsTheMonth(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	writeReceipt(t, filepath.Join(usage, "a.json"), "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	if err := os.Chmod(usage, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(usage, 0o700) })
	read := func() (string, int) {
		tallyMemo.key = ""
		out, _, code := run(t, nil, "gw\tgateway\t\t\n")
		return out, code
	}
	out, code := read()
	if code == 0 || !strings.Contains(out, "usage store not readable") {
		t.Fatalf("an unreadable store was answered as a healthy zero (exit %d): %q", code, out)
	}
	for _, cache := range []string{monthMemoPath(), monthBasePath()} {
		if _, err := os.Stat(cache); err == nil {
			t.Fatalf("%s kept a month it could not read as complete", cache)
		}
	}
	// The permissions return and the next run counts the receipt: no cache
	// survives to serve the empty month.
	if err := os.Chmod(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	out, code = read()
	if code != 0 || !strings.Contains(out, "month $2.00") {
		t.Fatalf("the recovered read (exit %d) did not report the receipt: %q", code, out)
	}
}

// A month read in part writes no cache at all, and the closed days' base is a
// cache: a flat receipt this run could not read leaves the month partial, and a
// base kept for it would remember the unread part as absent (#545).
func TestQuotaSpendDoesNotKeepABaseForAMonthItCouldNotReadWhole(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	receipt := filepath.Join(usage, "a.json")
	writeReceipt(t, receipt, "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	if err := os.Chmod(receipt, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(receipt, 0o600) })
	tallyMemo.key = ""
	out, _, code := run(t, nil, "gw\tgateway\t\t\n")
	if code == 0 || !strings.Contains(out, "usage store not readable") {
		t.Fatalf("an unreadable receipt was answered as a healthy zero (exit %d): %q", code, out)
	}
	if _, err := os.Stat(monthBasePath()); err == nil {
		t.Fatal("a base was kept for a month whose flat store could not be read")
	}
}

// A day folder that goes unreadable without changing its mtime — permissions,
// not content — is not still a day the caches may answer from: every path that
// serves a closed day is reached through a listing that asks the folder to be
// readable and searchable, so the run names the store instead of quoting the
// cached month (#545).
func TestQuotaSpendNamesADayWhoseFolderWentUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder with mode 0")
	}
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	day := filepath.Join(usage, "2026-10-18")
	writeReceipt(t, filepath.Join(day, "a.json"), "resp_a", "turn_a", "2026-10-18T09:00:00Z", 2,
		time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC))
	read := func() (string, int) {
		tallyMemo.key = ""
		out, _, code := run(t, nil, "gw\tgateway\t\t\n")
		return out, code
	}
	// The store reads whole first, so the memo, the base and the day cache all
	// hold the day: the next read is every cache-hit path, not a cold one.
	if out, code := read(); code != 0 || !strings.Contains(out, "month $2.00") {
		t.Fatalf("the readable store was not answered (exit %d): %q", code, out)
	}
	if err := os.Chmod(day, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(day, 0o700) })
	out, code := read()
	if code == 0 || !strings.Contains(out, "usage store not readable") {
		t.Fatalf("a day this run cannot read was answered from cache (exit %d): %q", code, out)
	}
	if strings.Contains(out, "month $2.00") {
		t.Fatalf("the caches answered a month whose day folder is unreadable: %q", out)
	}
	if err := os.Chmod(day, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, code := read(); code != 0 || !strings.Contains(out, "month $2.00") {
		t.Fatalf("the recovered read (exit %d) did not report the receipt: %q", code, out)
	}
}

// A permission change moves no size and no mtime, the only things the caches
// compare: whichever cache would answer, a path the run cannot read now is a
// store it could not read, named in one line with a nonzero exit, and nothing is
// kept for it. Each case warms every cache on a readable store, drops the
// caches the variant says are gone, changes one mode and reads again; restoring
// the mode makes the next read the real spend (#545).
func TestQuotaSpendNamesAPermissionChangeUnderEveryCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a path with mode 0")
	}
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name, receipt, stamp, target string
		when                         time.Time
		mode                         os.FileMode
	}{
		{"closed folder unsearchable", "2026-10-18/a.json", "2026-10-18T09:00:00Z", "2026-10-18", closed, 0o400},
		{"closed folder unlistable", "2026-10-18/a.json", "2026-10-18T09:00:00Z", "2026-10-18", closed, 0o300},
		{"closed folder shut", "2026-10-18/a.json", "2026-10-18T09:00:00Z", "2026-10-18", closed, 0},
		{"store unsearchable", "2026-10-18/a.json", "2026-10-18T09:00:00Z", "", closed, 0o400},
		{"today folder unsearchable", "2026-10-20/t.json", "2026-10-20T09:00:00Z", "2026-10-20", today, 0o400},
		{"closed receipt shut", "2026-10-18/a.json", "2026-10-18T09:00:00Z", "2026-10-18/a.json", closed, 0},
		{"flat receipt shut", "a.json", "2026-10-18T09:00:00Z", "a.json", closed, 0},
		{"today receipt shut", "2026-10-20/t.json", "2026-10-20T09:00:00Z", "2026-10-20/t.json", today, 0},
	}
	// drop is what the variant removes before the read; gone is what must still
	// not exist after it: a month the run could not read keeps no cache.
	variants := []struct {
		name       string
		drop, gone func() []string
	}{
		{"memo", func() []string { return nil }, func() []string { return nil }},
		{"base", func() []string { return []string{monthMemoPath()} }, func() []string { return []string{monthMemoPath()} }},
		{"day cache", func() []string { return []string{monthMemoPath(), monthBasePath()} },
			func() []string { return []string{monthMemoPath(), monthBasePath()} }},
		{"cold", func() []string { return []string{spendCacheDir()} },
			func() []string { return []string{monthMemoPath(), monthBasePath()} }},
	}
	for _, c := range cases {
		for _, v := range variants {
			t.Run(c.name+"/"+v.name, func(t *testing.T) {
				useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
				state := t.TempDir()
				t.Setenv("XDG_STATE_HOME", state)
				usage := filepath.Join(state, "ccmorph", "usage")
				writeReceipt(t, filepath.Join(usage, c.receipt), "resp_a", "turn_a", c.stamp, 2, c.when)
				read := func() (string, int) {
					tallyMemo.key = ""
					out, _, code := run(t, nil, "gw\tgateway\t\t\n")
					return out, code
				}
				if out, code := read(); code != 0 || !strings.Contains(out, "month $2.00") {
					t.Fatalf("the readable store was not answered (exit %d): %q", code, out)
				}
				for _, p := range v.drop() {
					if err := os.RemoveAll(p); err != nil {
						t.Fatal(err)
					}
				}
				target := filepath.Join(usage, c.target)
				if err := os.Chmod(target, c.mode); err != nil {
					t.Fatal(err)
				}
				back := os.FileMode(0o700)
				if strings.HasSuffix(c.target, ".json") {
					back = 0o600
				}
				t.Cleanup(func() { _ = os.Chmod(target, back) })
				out, code := read()
				if code == 0 || !strings.Contains(out, "usage store not readable") {
					t.Fatalf("a path this run cannot read was answered (exit %d): %q", code, out)
				}
				if strings.Contains(out, "month $2.00") || strings.Contains(out, "$0.00") {
					t.Fatalf("an unreadable store was answered as money: %q", out)
				}
				for _, cache := range v.gone() {
					if _, err := os.Stat(cache); err == nil {
						t.Fatalf("%s kept a month it could not read", cache)
					}
				}
				if err := os.Chmod(target, back); err != nil {
					t.Fatal(err)
				}
				if out, code := read(); code != 0 || !strings.Contains(out, "month $2.00") {
					t.Fatalf("the recovered read (exit %d) did not report the receipt: %q", code, out)
				}
			})
		}
	}
}

// A permission change that lands after the memo check and before the flat read
// is still seen, whichever cache would answer the closed day — the base, a
// valid day cache, or none. The memo check takes only the closed days' mtimes,
// and a mode moves none: the rebuild's own listing, taken after the flat read,
// is what asks every closed day whether it can be read now, so the run names
// the store instead of quoting the month (#545, #559).
func TestQuotaSpendNamesAPermissionChangeDuringARebuild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a path with mode 0")
	}
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name, target string
		mode         os.FileMode
	}{
		{"closed receipt shut", "2026-10-18/a.json", 0},
		{"closed folder unsearchable", "2026-10-18", 0o400},
	}
	// drop is what the variant removes after the warm read; a new receipt today
	// then makes every variant's next read a rebuild.
	variants := []struct {
		name string
		drop func() []string
	}{
		{"changed today", func() []string { return nil }},
		{"base", func() []string { return []string{monthMemoPath()} }},
		{"day cache", func() []string { return []string{monthMemoPath(), monthBasePath()} }},
		{"cold", func() []string { return []string{spendCacheDir()} }},
	}
	for _, c := range cases {
		for _, v := range variants {
			t.Run(c.name+"/"+v.name, func(t *testing.T) {
				useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
				state := t.TempDir()
				t.Setenv("XDG_STATE_HOME", state)
				usage := filepath.Join(state, "ccmorph", "usage")
				writeReceipt(t, filepath.Join(usage, "2026-10-18", "a.json"),
					"resp_a", "turn_a", "2026-10-18T09:00:00Z", 1, closed)
				writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
					"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
				read := func() (string, int) {
					tallyMemo.key = ""
					out, _, code := run(t, nil, "gw\tgateway\t\t\n")
					return out, code
				}
				if out, code := read(); code != 0 || !strings.Contains(out, "month $2.00") {
					t.Fatalf("the readable store was not answered (exit %d): %q", code, out)
				}
				for _, p := range v.drop() {
					if err := os.RemoveAll(p); err != nil {
						t.Fatal(err)
					}
				}
				writeReceipt(t, filepath.Join(usage, "2026-10-20", "t2.json"),
					"resp_t2", "turn_t2", "2026-10-20T10:00:00Z", 1, today)
				target := filepath.Join(usage, c.target)
				back := os.FileMode(0o700)
				if strings.HasSuffix(c.target, ".json") {
					back = 0o600
				}
				var hookErr error
				beforeFlat = func() {
					beforeFlat = nil
					hookErr = os.Chmod(target, c.mode)
				}
				t.Cleanup(func() { beforeFlat = nil; _ = os.Chmod(target, back) })
				out, code := read()
				if hookErr != nil {
					t.Fatal(hookErr)
				}
				if code == 0 || !strings.Contains(out, "usage store not readable") {
					t.Fatalf("a permission change during the rebuild was answered (exit %d): %q", code, out)
				}
				if strings.Contains(out, "month $3.00") {
					t.Fatalf("the caches answered a month whose closed day went unreadable: %q", out)
				}
				if err := os.Chmod(target, back); err != nil {
					t.Fatal(err)
				}
				if out, code := read(); code != 0 || !strings.Contains(out, "month $3.00") {
					t.Fatalf("the recovered read (exit %d) did not report the receipts: %q", code, out)
				}
			})
		}
	}
}

// An unchanged store's read decodes no row: not a receipt, and not a cache
// that keeps rows — the flat index and the day caches are loaded only when the
// month memo cannot answer. A new receipt today costs the flat index, today's
// cache and the new receipt, never a closed day's rows (#538).
func TestQuotaSpendAnUnchangedStoreDecodesNoRow(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("resp_%d", i)
		writeReceipt(t, filepath.Join(usage, "2026-10-18", id+".json"),
			id, "turn_"+id, fmt.Sprintf("2026-10-18T09:0%d:00Z", i), 1, closed)
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("flat_%d", i)
		writeReceipt(t, filepath.Join(usage, id+".json"),
			id, "turn_"+id, fmt.Sprintf("2026-10-18T10:0%d:00Z", i), 1, closed)
	}
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
		"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
	decoded := 0
	rowsDecoded = func(n int) { decoded += n }
	t.Cleanup(func() { rowsDecoded = nil })
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	cold := *read()
	if cold.MonthTurns != 9 || cold.MonthUSD != 9 || cold.TodayTurns != 1 || cold.TodayUSD != 1 {
		t.Fatalf("cold read %+v", cold)
	}
	if decoded < 9 {
		t.Fatalf("the cold read decoded %d rows: the counter is not wired", decoded)
	}
	decoded = 0
	if got := *read(); got != cold {
		t.Fatalf("steady read %+v, cold read %+v", got, cold)
	}
	if decoded != 0 {
		t.Fatalf("an unchanged store decoded %d rows", decoded)
	}
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t2.json"),
		"resp_t2", "turn_t2", "2026-10-20T10:00:00Z", 1, today)
	decoded = 0
	if s := read(); s.MonthTurns != 10 || s.TodayTurns != 2 || s.MonthUSD != 10 {
		t.Fatalf("today's change %+v", s)
	}
	if decoded != 5 {
		t.Fatalf("a new receipt today decoded %d rows, want 5: the flat index (3), today's cache (1), the new receipt (1)", decoded)
	}
}

// A read sweeps the month window's closed days — lists each folder and asks
// every receipt in it for its readability — once: the unchanged store's memo
// hit pays its one sweep after its marks match, and a store that changed today
// pays its one in the rebuild's listing after the flat read, the memo check
// having taken only the closed days' mtimes (#559).
func TestQuotaSpendSweepsTheClosedDaysOnce(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	writeReceipt(t, filepath.Join(usage, "2026-10-18", "a.json"),
		"resp_a", "turn_a", "2026-10-18T09:00:00Z", 1, closed)
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
		"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 2 || s.MonthTurns != 2 {
		t.Fatalf("cold read %+v", s)
	}
	swept := 0
	daysSwept = func() { swept++ }
	t.Cleanup(func() { daysSwept = nil })
	if s := read(); s.MonthUSD != 2 || s.MonthTurns != 2 {
		t.Fatalf("steady read %+v", s)
	}
	if swept != 1 {
		t.Fatalf("an unchanged store swept the closed days %d times, want 1", swept)
	}
	// One new receipt today makes the next read a rebuild: the check's marks
	// miss, so it sweeps nothing, and the rebuild's listing pays the one sweep.
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t2.json"),
		"resp_t2", "turn_t2", "2026-10-20T10:00:00Z", 1, today)
	swept = 0
	if s := read(); s.MonthUSD != 3 || s.MonthTurns != 3 || s.TodayUSD != 2 || s.TodayTurns != 2 {
		t.Fatalf("changed read %+v", s)
	}
	if swept != 1 {
		t.Fatalf("a changed store swept the closed days %d times, want 1", swept)
	}
}

// A move whose day folder does not exist yet makes it, links the row in and
// removes the flat name. A rebuild lists the day folders after it reads the
// flat store, so a folder the move made during the read is found (#514, #538).
func TestQuotaSpendCountsARowMovedIntoANewFolderBeforeTheFlatRead(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	closed := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	flat := filepath.Join(usage, "b.json")
	writeReceipt(t, flat, "resp_b", "turn_b", "2026-10-18T10:00:00Z", 1, closed)
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t.json"),
		"resp_t", "turn_t", "2026-10-20T09:00:00Z", 1, today)
	read := func() *Spend { tallyMemo.key = ""; return spendEntry("gw", "").Spend }
	if s := read(); s.MonthUSD != 2 || s.MonthTurns != 2 {
		t.Fatalf("cold read %+v", s)
	}
	// A new receipt today makes the next read a rebuild.
	writeReceipt(t, filepath.Join(usage, "2026-10-20", "t2.json"),
		"resp_t2", "turn_t2", "2026-10-20T10:00:00Z", 1, today)
	dayDir := filepath.Join(usage, "2026-10-18")
	var hookErr error
	beforeFlat = func() {
		beforeFlat = nil
		if hookErr = os.MkdirAll(dayDir, 0o700); hookErr != nil {
			return
		}
		if hookErr = os.Link(flat, filepath.Join(dayDir, "b.json")); hookErr == nil {
			hookErr = os.Remove(flat)
		}
	}
	t.Cleanup(func() { beforeFlat = nil })
	if s := read(); s.MonthUSD != 3 || s.MonthTurns != 3 || s.TodayUSD != 2 || s.TodayTurns != 2 {
		t.Fatalf("a row moved into a new folder before the flat read was lost: %+v", s)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
}

// A day cache's rows are answered in receipt-file name order, so a read cannot
// change with the map's iteration order (#449).
func TestQuotaSpendRowsAreInReceiptNameOrder(t *testing.T) {
	files := map[string]seenFile{}
	var want []string
	for _, name := range []string{"d.json", "a.json", "e.json", "b.json", "c.json"} {
		files[name] = seenFile{Row: &spendRow{Key: name}}
		want = append(want, name)
	}
	sort.Strings(want)
	rows := rowsOf(files)
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, r := range rows {
		if r == nil || r.Key != want[i] {
			t.Fatalf("row %d of %v, want %q: rows follow the map, not the file names", i, rows, want[i])
		}
	}
}

// A cache from a version this build does not know is discarded before its body
// is decoded: a future version's shape is not this one's, so none of it is
// read (#449). The version is found wherever the writer spelled it, after the
// body as well as before it: the head's peek walks the body to reach it
// without decoding it (#559). The peek may fast-reject, but a byte shape it
// answers differently than the decoder — a duplicated key, a capital "V" —
// is decided by the version the body decoded as, which contributes nothing
// when it is not this one's (#581).
func TestQuotaSpendDoesNotDecodeAFutureCacheVersion(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := os.MkdirAll(spendCacheDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	files := `"files": {"a.json": {"s": 1, "m": 1, "r": {"p": "gw", "w": 1}}}`
	day := `{"v": 99, "mtime": 1, "valid": true, ` + files + `}`
	if err := os.WriteFile(dayCachePath("2026-10-18"), []byte(day), 0o600); err != nil {
		t.Fatal(err)
	}
	flat := `{"v": 99, ` + files + `}`
	if err := os.WriteFile(flatCachePath(), []byte(flat), 0o600); err != nil {
		t.Fatal(err)
	}
	decoded := 0
	rowsDecoded = func(n int) { decoded += n }
	t.Cleanup(func() { rowsDecoded = nil })
	if got := loadDayFile("2026-10-18"); got.Files != nil {
		t.Fatalf("a future day cache was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a future day cache decoded %d rows", decoded)
	}
	if got := loadFlat(); got != nil {
		t.Fatalf("a future flat cache was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a future flat cache decoded %d rows", decoded)
	}
	// The version spelled after the body is still the version: a peek that
	// stopped at the head's first key would take this cache for versionless.
	late := `{` + files + `, "v": 99}`
	if err := os.WriteFile(dayCachePath("2026-10-19"), []byte(late), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-19"); got.Files != nil {
		t.Fatalf("a future day cache was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a future day cache decoded %d rows", decoded)
	}
	// #581: the peek answers the first top-level "v" and the decoder the last,
	// so a file spelling the version twice is decided by what decoded — a
	// future version hiding behind a current first key contributes nothing,
	// whichever case the second key was spelled in.
	dup := `{"v": ` + strconv.Itoa(spendCacheVersion) + `, "mtime": 1, "valid": true, ` + files + `, "v": 99}`
	if err := os.WriteFile(dayCachePath("2026-10-21"), []byte(dup), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-21"); got.Files != nil {
		t.Fatalf("a day cache decoding as version 99 was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a future version hiding behind a current first key decoded %d rows", decoded)
	}
	dupCase := `{"v": ` + strconv.Itoa(spendCacheVersion) + `, "mtime": 1, "valid": true, ` + files + `, "V": 99}`
	if err := os.WriteFile(dayCachePath("2026-10-22"), []byte(dupCase), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-22"); got.Files != nil {
		t.Fatalf("a day cache decoding as version 99 through the tag's case fold was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a future capital version behind a current first key decoded %d rows", decoded)
	}
	// The cut the other way: a capital "V" the peek does not read marks a file
	// this reader's writer did not write — the peek fast-rejects it, and the
	// miss decodes nothing.
	capital := `{"V": ` + strconv.Itoa(spendCacheVersion) + `, "mtime": 1, "valid": true, ` + files + `}`
	if err := os.WriteFile(dayCachePath("2026-10-23"), []byte(capital), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-23"); got.Files != nil {
		t.Fatalf("a capital-V day cache was kept: %+v", got)
	}
	if decoded != 0 {
		t.Fatalf("a capital-V day cache decoded %d rows", decoded)
	}
	current := `{` + files + `, "v": ` + strconv.Itoa(spendCacheVersion) + `}`
	if err := os.WriteFile(dayCachePath("2026-10-20"), []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-20"); len(got.Files) != 1 {
		t.Fatalf("a current day cache was not kept: %+v", got)
	}
	if decoded != 1 {
		t.Fatalf("a current day cache decoded %d rows, want 1", decoded)
	}
	// The writer's own shape still fast-path-decodes: the recheck asks the
	// version the writer itself wrote (#581).
	written := `{"v": ` + strconv.Itoa(spendCacheVersion) + `, "mtime": 1, "valid": true, ` + files + `}`
	if err := os.WriteFile(dayCachePath("2026-10-24"), []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadDayFile("2026-10-24"); len(got.Files) != 1 {
		t.Fatalf("the writer's own shape was not kept: %+v", got)
	}
	if decoded != 2 {
		t.Fatalf("the current caches decoded %d rows, want 2", decoded)
	}
}

// The cache write never fails on a chmod it does not need (#449): it keeps the
// write-and-rename behaviour every cache write had, which left the temp's own
// mode. A umask tells the two paths apart — a chmod to 0600 ignores it and
// lands 0600, while the temp's own 0600 filtered by umask 0200 lands 0400. On a
// filesystem whose fchmod fails, the chmod path would abort the write and leave
// no cache at all.
func TestQuotaCacheWriteKeepsTheTempsMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(cacheDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o200)
	defer syscall.Umask(old)
	save("gw", Reading{Plan: "Max", ReadAt: 1})
	st, err := os.Stat(cachePath("gw"))
	if err != nil {
		t.Fatalf("a cache write that needs no chmod must still land: %v", err)
	}
	if got := st.Mode().Perm(); got != 0o400 {
		t.Fatalf("the cache landed %o, want the temp's own 0400: the write chmod'd a mode it did not need", got)
	}
	if r, ok := load("gw"); !ok || r.Plan != "Max" {
		t.Fatalf("the cache must read back what was saved, got %+v, %v", r, ok)
	}
}
