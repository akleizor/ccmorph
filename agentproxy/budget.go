package agentproxy

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
)

// BudgetGate enforces per-profile monthly_budget_usd caps at inference entry.
// The cap is read live from the profile's .conf on every inference request so a
// change takes effect immediately without restarting a running session. Spend
// combines the local usage store's calendar-month total with in-process
// response usage that has not flushed to disk yet (for example, mid-turn tool
// loops on native token/subscription profiles whose Stop hook writes at turn
// end), reconciling without double-counting once disk totals advance.
type BudgetGate struct {
	ConfDir   string
	ReadLimit func(confDir, name string) (float64, bool)
	ReadSpend func(name string) (float64, error)
	Estimate  func(model string, in, cacheRead, cacheWrite, out int64) (float64, bool)
	Now       func() time.Time

	mu    sync.Mutex
	state map[string]*budgetState
}

type budgetState struct {
	month        string
	lastDiskUSD  float64
	pendingDelta float64
}

// NewBudgetGate builds a gate reading live confs under confDir (defaulting to
// paths.ProfileRoot()) and local month spend via quota.MonthSpendUSD.
func NewBudgetGate(confDir string) *BudgetGate {
	return &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: quota.MonthSpendUSD,
		Estimate: func(model string, in, cacheRead, cacheWrite, out int64) (float64, bool) {
			return shim.CachedOwnedPriceBook("").EstimateTokens(model, in, cacheRead, cacheWrite, out)
		},
		Now:   time.Now,
		state: map[string]*budgetState{},
	}
}

func (g *BudgetGate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *BudgetGate) confDir() string {
	if g.ConfDir != "" {
		return g.ConfDir
	}
	return paths.ProfileRoot()
}

func (g *BudgetGate) readLimit(name string) (float64, bool) {
	fn := g.ReadLimit
	if fn == nil {
		fn = readConfBudget
	}
	return fn(g.confDir(), name)
}

func (g *BudgetGate) readSpend(name string) (float64, error) {
	fn := g.ReadSpend
	if fn == nil {
		fn = quota.MonthSpendUSD
	}
	return fn(name)
}

func (g *BudgetGate) estimate(model string, in, cacheRead, cacheWrite, out int64) (float64, bool) {
	fn := g.Estimate
	if fn == nil {
		return shim.CachedOwnedPriceBook("").EstimateTokens(model, in, cacheRead, cacheWrite, out)
	}
	return fn(model, in, cacheRead, cacheWrite, out)
}

// Check reports whether profile has a monthly_budget_usd cap and whether its
// current calendar-month spend has reached or exceeded it.
func (g *BudgetGate) Check(name string) (limit, spent float64, exceeded bool, err error) {
	if g == nil || !profile.ValidName(name) {
		return 0, 0, false, nil
	}
	lim, ok := g.readLimit(name)
	if !ok || lim <= 0 || math.IsNaN(lim) || math.IsInf(lim, 0) {
		return 0, 0, false, nil
	}
	diskUSD, rerr := g.readSpend(name)
	total := g.recordSpend(name, diskUSD, rerr)
	return lim, total, total >= lim, rerr
}

// Warm primes the calendar-month spend cache asynchronously for a capped
// profile so first-pass usage-store maintenance runs off the first turn's
// critical path and a later transient read error degrades to last-known spend
// rather than zero. Returns nil without spawning a goroutine when the profile
// has no positive monthly_budget_usd cap.
func (g *BudgetGate) Warm(name string) <-chan struct{} {
	if g == nil || !profile.ValidName(name) {
		return nil
	}
	lim, ok := g.readLimit(name)
	if !ok || lim <= 0 || math.IsNaN(lim) || math.IsInf(lim, 0) {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		diskUSD, rerr := g.readSpend(name)
		g.recordSpend(name, diskUSD, rerr)
	}()
	return done
}

func (g *BudgetGate) recordSpend(name string, diskUSD float64, rerr error) float64 {
	month := g.now().Format("2006-01")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == nil {
		g.state = map[string]*budgetState{}
	}
	st := g.state[name]
	if st == nil || st.month != month {
		st = &budgetState{month: month}
		g.state[name] = st
	}
	if rerr == nil {
		if diskUSD > st.lastDiskUSD {
			caughtUp := diskUSD - st.lastDiskUSD
			st.pendingDelta = math.Max(0, st.pendingDelta-caughtUp)
		}
		st.lastDiskUSD = diskUSD
	}
	return st.lastDiskUSD + st.pendingDelta
}

// AddPending records an estimated response cost before the session's Stop hook
// or receipt writer flushes it to disk.
func (g *BudgetGate) AddPending(name, model string, in, cacheRead, cacheWrite, out int64) {
	if g == nil || !profile.ValidName(name) || model == "" {
		return
	}
	if in+cacheRead+cacheWrite+out <= 0 {
		return
	}
	cost, ok := g.estimate(model, in, cacheRead, cacheWrite, out)
	if !ok || cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return
	}
	month := g.now().Format("2006-01")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == nil {
		g.state = map[string]*budgetState{}
	}
	st := g.state[name]
	if st == nil || st.month != month {
		st = &budgetState{month: month}
		g.state[name] = st
	}
	st.pendingDelta += cost
}

// readConfBudget reads monthly_budget_usd from <confDir>/<name>.conf.
func readConfBudget(confDir, name string) (float64, bool) {
	if !profile.ValidName(name) {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(confDir, name+".conf"))
	if err != nil {
		return 0, false
	}
	var raw string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "monthly_budget_usd" {
			raw = strings.TrimSpace(v)
		}
	}
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false
	}
	return v, true
}

// tapUsage sends the wire observer's estimates to the monthly gate and settles
// a per-attempt lease independently when one was acquired.
func (g *BudgetGate) tapUsage(r *http.Response, lease *shim.Lease, track bool, profile string) {
	var pending func(string, int64, int64, int64, int64)
	if track && g != nil && profile != "" {
		pending = func(model string, in, cacheRead, cacheWrite, out int64) {
			g.AddPending(profile, model, in, cacheRead, cacheWrite, out)
		}
	}
	shim.TapUsage(r, lease, pending)
}

// budgetErrorResponse builds the 429 response for an over-budget inference
// request in Anthropic's error shape with x-should-retry: false so SDK clients
// stop immediately instead of retrying a hard spend cap.
func budgetErrorResponse(r *http.Request, name string, spent, limit float64) (*http.Response, []byte) {
	msg := fmt.Sprintf("monthly budget cap reached for profile '%s' ($%.2f / $%.2f); raise monthly_budget_usd with 'ccmorph set %s monthly_budget_usd <amount>' to continue",
		name, spent, limit, name)
	b := compactErrorJSON("rate_limit_error", msg)
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set(shim.ShouldRetryHeader, "false")
	return &http.Response{
		StatusCode:    http.StatusTooManyRequests,
		Status:        "429 Too Many Requests",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(b)),
		ContentLength: int64(len(b)),
		Request:       r,
	}, b
}

func writeBudgetError(w http.ResponseWriter, name string, spent, limit float64) {
	resp, b := budgetErrorResponse(nil, name, spent, limit)
	for k, vals := range resp.Header {
		w.Header()[k] = vals
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(b)
}
