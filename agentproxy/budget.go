package agentproxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/budget"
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
	total := st.lastDiskUSD + st.pendingDelta
	return lim, total, total >= lim, rerr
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
	// The same numeric parse the store's write requires, so a value one
	// accepts as a cap is one this gate enforces (GH-1378).
	return budget.ParseAmount(raw)
}

// budgetErrorResponse builds the 429 response for an over-budget inference
// request in Anthropic's error shape with x-should-retry: false so SDK clients
// stop immediately instead of retrying a hard spend cap.
func budgetErrorResponse(r *http.Request, name string, spent, limit float64) (*http.Response, []byte) {
	msg := fmt.Sprintf("monthly budget cap reached for profile '%s' ($%.2f / $%.2f); raise monthly_budget_usd with 'ccmorph set %s monthly_budget_usd <amount>' to continue",
		name, spent, limit, name)
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "rate_limit_error", "message": msg},
	})
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("x-should-retry", "false")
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

// usageTapReader passes every response byte straight through untouched while
// extracting Anthropic SSE or JSON token usage so BudgetGate tracks spend
// mid-turn before a Stop hook runs.
type usageTapReader struct {
	rc       io.ReadCloser
	isSSE    bool
	isGzip   bool
	onDone   func(model string, in, cacheRead, cacheWrite, out int64)
	once     sync.Once
	lineBuf  []byte
	jsonBuf  bytes.Buffer
	model    string
	in       int64
	cacheR   int64
	cacheW   int64
	out      int64
	overflow bool
}

const maxJSONCapture = 4 << 20

func newUsageTapReader(rc io.ReadCloser, contentType, contentEncoding string, onDone func(model string, in, cacheRead, cacheWrite, out int64)) io.ReadCloser {
	ct := strings.ToLower(contentType)
	return &usageTapReader{
		rc:     rc,
		isSSE:  strings.Contains(ct, "text/event-stream"),
		isGzip: strings.Contains(strings.ToLower(contentEncoding), "gzip"),
		onDone: onDone,
	}
}

func (u *usageTapReader) Read(p []byte) (int, error) {
	n, err := u.rc.Read(p)
	if n > 0 {
		u.observe(p[:n])
	}
	if err == io.EOF {
		u.finish()
	}
	return n, err
}

func (u *usageTapReader) Close() error {
	u.finish()
	return u.rc.Close()
}

func (u *usageTapReader) observe(chunk []byte) {
	if u.isGzip {
		if !u.overflow {
			if u.jsonBuf.Len()+len(chunk) > maxJSONCapture {
				u.overflow = true
				u.jsonBuf.Reset()
				return
			}
			u.jsonBuf.Write(chunk)
		}
		return
	}
	if u.isSSE {
		u.scanSSE(chunk)
		return
	}
	if !u.overflow {
		if u.jsonBuf.Len()+len(chunk) > maxJSONCapture {
			u.overflow = true
			u.jsonBuf.Reset()
			return
		}
		u.jsonBuf.Write(chunk)
	}
}

func (u *usageTapReader) scanSSE(chunk []byte) {
	u.lineBuf = append(u.lineBuf, chunk...)
	for {
		idx := bytes.IndexByte(u.lineBuf, '\n')
		if idx < 0 {
			// Guard against pathological unbounded lines without newlines.
			if len(u.lineBuf) > maxJSONCapture {
				u.lineBuf = nil
			}
			return
		}
		line := bytes.TrimRight(u.lineBuf[:idx], "\r")
		u.lineBuf = u.lineBuf[idx+1:]
		u.parseSSELine(line)
	}
}

func (u *usageTapReader) parseSSELine(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[5:])
	if len(payload) == 0 || payload[0] != '{' {
		return
	}
	if !bytes.Contains(payload, []byte(`"message_start"`)) && !bytes.Contains(payload, []byte(`"message_delta"`)) {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
			Usage struct {
				Input      int64 `json:"input_tokens"`
				CacheRead  int64 `json:"cache_read_input_tokens"`
				CacheWrite int64 `json:"cache_creation_input_tokens"`
				Output     int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Usage struct {
			Input      int64 `json:"input_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
			Output     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(payload, &ev) != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		if ev.Message.Model != "" {
			u.model = ev.Message.Model
		}
		u.in = ev.Message.Usage.Input
		u.cacheR = ev.Message.Usage.CacheRead
		u.cacheW = ev.Message.Usage.CacheWrite
		if ev.Message.Usage.Output > u.out {
			u.out = ev.Message.Usage.Output
		}
	case "message_delta":
		if ev.Usage.Input > 0 {
			u.in = ev.Usage.Input
		}
		if ev.Usage.CacheRead > 0 {
			u.cacheR = ev.Usage.CacheRead
		}
		if ev.Usage.CacheWrite > 0 {
			u.cacheW = ev.Usage.CacheWrite
		}
		if ev.Usage.Output > u.out {
			u.out = ev.Usage.Output
		}
	}
}

func (u *usageTapReader) parseJSONBody(raw []byte) {
	var resp struct {
		Model string `json:"model"`
		Usage struct {
			Input      int64 `json:"input_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
			Output     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return
	}
	if resp.Model != "" {
		u.model = resp.Model
	}
	u.in = resp.Usage.Input
	u.cacheR = resp.Usage.CacheRead
	u.cacheW = resp.Usage.CacheWrite
	u.out = resp.Usage.Output
}

func (u *usageTapReader) finish() {
	u.once.Do(func() {
		if u.isGzip && !u.overflow && u.jsonBuf.Len() > 0 {
			if gr, err := gzip.NewReader(&u.jsonBuf); err == nil {
				raw, err := io.ReadAll(io.LimitReader(gr, maxJSONCapture))
				gr.Close()
				if err == nil {
					if u.isSSE {
						u.scanSSE(raw)
						if len(u.lineBuf) > 0 {
							u.parseSSELine(bytes.TrimRight(u.lineBuf, "\r"))
						}
					} else {
						u.parseJSONBody(raw)
					}
				}
			}
		} else if u.isSSE {
			if len(u.lineBuf) > 0 {
				u.parseSSELine(bytes.TrimRight(u.lineBuf, "\r"))
			}
		} else if !u.overflow && u.jsonBuf.Len() > 0 {
			u.parseJSONBody(u.jsonBuf.Bytes())
		}
		if u.onDone != nil && u.model != "" {
			u.onDone(u.model, u.in, u.cacheR, u.cacheW, u.out)
		}
	})
}
