package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// costLimit matches shim/sidecar.go: a price at or past it is damage, not a
// bill, and is never counted.
const costLimit = (1 << 53) / 100.0

// tokenLimit is the matching bound for a token count: a count at or past it is
// damage, not use, and is never summed.
const tokenLimit = 1 << 53

type receipt struct {
	Complete bool   `json:"complete"`
	Profile  string `json:"profile"`
	// ResponseID and TurnID are the row's identity. They are any, not string,
	// so a row whose id is not a string still decodes and still counts.
	ResponseID any          `json:"response_id"`
	TurnID     any          `json:"turn_id"`
	Timestamp  string       `json:"timestamp"`
	Usage      receiptUsage `json:"usage"`
}

// receiptUsage is what a receipt's usage carries that this view counts: the
// cost a gateway billed (or a list price estimated for it) and the tokens the
// response served, which stay countable when no price was known.
type receiptUsage struct {
	Cost          *float64 `json:"cost"`
	EstimatedCost *float64 `json:"estimated_cost"`
	// Tokens arrive as the shim's whitelisted buckets; a float spelling is as
	// readable as an integer one, so both decode here.
	InputTokens              *float64 `json:"input_tokens"`
	CacheCreationInputTokens *float64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *float64 `json:"cache_read_input_tokens"`
	OutputTokens             *float64 `json:"output_tokens"`
}

// tokens is every token bucket the response carried: the use a profile served,
// visible whether or not any price was known for it. A bucket that is not a
// plain non-negative count below tokenLimit is not use and adds nothing.
func (u receiptUsage) tokens() int64 {
	var n int64
	for _, v := range []*float64{u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens} {
		if v != nil && *v >= 0 && *v < tokenLimit {
			n += int64(*v)
		}
	}
	return n
}

func billable(v *float64) bool {
	return v != nil && !math.IsInf(*v, 0) && !math.IsNaN(*v) && *v >= 0 && *v < costLimit
}

// priceKind is how a receipt's turn was priced.
type priceKind int

const (
	unpriced  priceKind = iota // no billable price in the receipt
	billed                     // the gateway's own cost
	estimated                  // the shim's models.dev list price, never billed
)

// priceOf is the one pricing rule of every reader of a receipt: the billed
// cost when it is billable, else the estimate when that is, else the turn is
// unpriced. quota's month read and share/usage-export both take it from here,
// so a turn is billed, estimated or unpriced the same way in each.
func priceOf(cost, estimate *float64) (float64, priceKind) {
	switch {
	case billable(cost):
		return *cost, billed
	case billable(estimate):
		return *estimate, estimated
	}
	return 0, unpriced
}

// TaskSpendUSD sums complete, priced receipts across profiles and all retained
// days. Read under the same shared lock as export, without refreshing prices.
func TaskSpendUSD(task string) (float64, error) {
	if !wire.ValidTaskTag(task) {
		return 0, errors.New("invalid task tag: use 1-64 letters, digits, dots, underscores or hyphens")
	}
	var unreadable bool
	seen := make(map[string]bool)
	taskNeedle := []byte(task)
	unicodeEscape := []byte(`\u`)
	// Add decimal amounts before rounding once: ten $0.10 turns exhaust $1.
	var total, amount big.Rat
	err := visitExportReceipts(filepath.Join(paths.StateDir(), "usage"), time.Time{}, shim.ReceiptNotes{
		Unreadable: func(string, error) { unreadable = true },
	}, func(item shim.UsageReceipt) error {
		// ValidTaskTag restricts task to ASCII [A-Za-z0-9._-], so a receipt
		// whose raw bytes contain neither task nor a JSON \u escape cannot
		// match tagged.Task == task.
		if !bytes.Contains(item.Raw, taskNeedle) && !bytes.Contains(item.Raw, unicodeEscape) {
			return nil
		}
		var tagged struct {
			receipt
			Task string `json:"task"`
		}
		if json.Unmarshal(paths.NonFiniteToNull(item.Raw), &tagged) != nil || tagged.Task != task {
			return nil
		}
		row := tagged.receipt.spendRow()
		if row == nil || !row.Priced || seen[row.Key] {
			return nil
		}
		seen[row.Key] = true
		amount.SetString(strconv.FormatFloat(row.Cost, 'g', -1, 64))
		total.Add(&total, &amount)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if unreadable {
		return 0, errUsageStoreUnreadable
	}
	usd, _ := total.Float64()
	return usd, nil
}

func readMonthTallies() (map[string]tally, error) {
	dir := filepath.Join(paths.StateDir(), "usage")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}
	tallies, err := defaultSpendReader().monthTallies(dir, now())
	var gaps *unreadableReceipts
	if err != nil && !errors.As(err, &gaps) {
		return nil, err
	}
	return tallies, nil
}

// MonthSpends returns every profile's billed or estimated spend in the current
// local calendar month in one pass over the usage store and cache.
func MonthSpends() (map[string]float64, error) {
	tallies, err := readMonthTallies()
	if err != nil || len(tallies) == 0 {
		return nil, err
	}
	out := make(map[string]float64, len(tallies))
	for name, t := range tallies {
		out[name] = t.MonthUSD
	}
	return out, nil
}

// MonthSpendUSD is one profile's billed or estimated spend in the current local
// calendar month, read from the same usage store and cache as `ccmorph quota`.
func MonthSpendUSD(name string) (float64, error) {
	tallies, err := readMonthTallies()
	if err != nil {
		return 0, err
	}
	return tallies[name].MonthUSD, nil
}

// spendEntry reports partial receipts with their error, never a healthy zero.
func (obs spendReader) spendEntry(name, budgetRaw string) Entry {
	e := Entry{Profile: name, Kind: "gateway", Windows: []Window{}}
	s := &Spend{}
	var budget *float64
	if v, err := profile.ParseMonthlyBudget(strings.TrimSpace(budgetRaw)); err == nil {
		budget = &v
		s.BudgetUSD = budget
		e.Kind = "budget"
	}
	e.Spend = s

	today := now()
	dir := filepath.Join(paths.StateDir(), "usage")
	tallies, err := obs.monthTallies(dir, today)
	var gaps *unreadableReceipts
	if errors.As(err, &gaps) {
		e.Error = err.Error()
		s.UnreadableReceipts = len(gaps.paths)
	} else if err != nil {
		e.Spend = nil
		if errors.Is(err, paths.ErrUsageStoreBusy) {
			e.Error = "usage store busy — retry after compaction finishes"
		} else {
			e.Error = err.Error()
		}
		return e
	}
	// Only an absent store means no receipts yet (#1033).
	if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
		s.NoReceiptsYet = true
	}
	t := tallies[name]
	s.TodayUSD, s.MonthUSD, s.Estimated = t.TodayUSD, t.MonthUSD, t.Estimated
	s.TodayTurns, s.MonthTurns, s.UnpricedTurns = t.TodayTurns, t.MonthTurns, t.UnpricedTurns
	s.TodayTokens, s.MonthTokens = t.TodayTokens, t.MonthTokens
	if budget != nil {
		resets := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, time.Local).Unix()
		win := Window{ID: "month", Label: "month", ResetsAt: &resets}
		// A wholly unpriced month has no share, not zero share (#795).
		if !s.AllUnpriced() {
			used := s.MonthUSD / *budget
			win.Used = &used
		}
		e.Windows = []Window{win}
	}
	return e
}

// tally is the counts one profile's receipts add up to.
type tally struct {
	TodayUSD, MonthUSD                    float64
	Estimated                             bool
	TodayTurns, MonthTurns, UnpricedTurns int
	TodayTokens, MonthTokens              int64
}

// A receipt contributes only when complete and timestamped. Whole-second
// timestamps suffice because the accounting edges are local midnights.
type spendRow struct {
	Profile   string  `json:"p"`
	When      int64   `json:"w"`
	Key       string  `json:"k,omitempty"`
	Tokens    int64   `json:"n,omitempty"`
	Cost      float64 `json:"c,omitempty"`
	Priced    bool    `json:"pr,omitempty"`
	Estimated bool    `json:"e,omitempty"`
}

// keyID is a compact, 128-bit response identity.
type keyID [16]byte

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func parseKey(s string) (keyID, bool) {
	var k keyID
	if len(s) != 32 {
		return k, false
	}
	if _, err := hex.Decode(k[:], []byte(s)); err != nil {
		return k, false
	}
	return k, true
}

// A closed base looks up identities in a sorted, packed index.
type keyIndex []keyID

// Use the same ordering to write and search the compact dedupe index (#546).
func compareKeys(a, b keyID) int { return bytes.Compare(a[:], b[:]) }

func (ix keyIndex) has(k keyID) bool {
	_, ok := slices.BinarySearchFunc(ix, k, compareKeys)
	return ok
}

func encodeKeyIndex(seen map[keyID]struct{}) string {
	keys := slices.SortedFunc(maps.Keys(seen), compareKeys)
	b := make([]byte, 0, len(keys)*len(keyID{}))
	for _, k := range keys {
		b = append(b, k[:]...)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeKeyIndex(s string) keyIndex {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	ix := make(keyIndex, 0, len(b)/len(keyID{}))
	for len(b) >= len(keyID{}) {
		var k keyID
		copy(k[:], b[:len(k)])
		ix = append(ix, k)
		b = b[len(k):]
	}
	return ix
}

func (obs spendReader) decodeRow(raw []byte) *spendRow {
	obs.countRows(1)
	var r receipt
	// A Python NaN or Infinity unprices a turn rather than dropping it (#654).
	if json.Unmarshal(paths.NonFiniteToNull(raw), &r) != nil {
		return nil
	}
	return r.spendRow()
}

func (r *receipt) spendRow() *spendRow {
	if !r.Complete {
		return nil
	}
	ts, err := time.Parse(time.RFC3339, r.Timestamp)
	if err != nil {
		return nil
	}
	out := &spendRow{Profile: r.Profile, When: ts.Unix(), Tokens: r.Usage.tokens()}
	// Deduplicate copies across store surfaces, even without a response ID.
	if id, ok := r.ResponseID.(string); ok && id != "" {
		turn, _ := r.TurnID.(string)
		out.Key = hashKey(wire.ResponseKey(id, r.Timestamp, turn))
	} else {
		out.Key = hashKey(r.contentKey())
	}
	if cost, kind := priceOf(r.Usage.Cost, r.Usage.EstimatedCost); kind != unpriced {
		out.Cost, out.Priced, out.Estimated = cost, true, kind == estimated
	}
	return out
}

// Canonical decoded fields preserve distinctions between otherwise ID-less rows.
func (r *receipt) contentKey() string {
	b, _ := json.Marshal(r) // a decoded receipt is plain JSON values: no error
	sum := sha256.Sum256(b)
	return "row\x00" + hex.EncodeToString(sum[:])
}

func addRow(r *spendRow, todayUnix int64, out map[string]tally) {
	t := out[r.Profile]
	todayTurn := r.When >= todayUnix
	t.MonthTurns++
	t.MonthTokens += r.Tokens
	if todayTurn {
		t.TodayTurns++
		t.TodayTokens += r.Tokens
	}
	if r.Priced {
		t.Estimated = t.Estimated || r.Estimated
		t.MonthUSD += r.Cost
		if todayTurn {
			t.TodayUSD += r.Cost
		}
	} else {
		// No price was known for this turn: its cost is unknown, not zero.
		t.UnpricedTurns++
	}
	out[r.Profile] = t
}

// mergeRows adds this month's rows to out, each response once: one a closed day
// already counted (base) or one seen earlier in this merge adds nothing. The
// rows arrive day folders first and the flat store last, so a copy left under
// both names counts where the day folder holds it (#298, #514).
func mergeRows(rows []*spendRow, monthUnix, todayUnix int64, base keyIndex, seen map[keyID]struct{}, out map[string]tally) {
	for _, r := range rows {
		if r == nil || r.When < monthUnix {
			continue
		}
		if k, ok := parseKey(r.Key); ok {
			if base.has(k) {
				continue
			}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
		}
		addRow(r, todayUnix, out)
	}
}

var errUsageStoreUnreadable = errors.New("usage store not readable — cost unknown; check permissions")

// Individual gaps are reported alongside the readable subtotal (#654).
type unreadableReceipts struct{ paths []string }

func (u *unreadableReceipts) Error() string {
	n := len(u.paths)
	more := ""
	if n > 1 {
		more = fmt.Sprintf(" and %d more", n-1)
	}
	return fmt.Sprintf("usage store not readable — %d %s skipped, cost unknown; check permissions: %s%s",
		n, plural(int64(n), "receipt"), u.paths[0], more)
}

// Defer to the report reader to name gaps and never cache its partial result.
func (obs spendReader) receiptGapMonth(usageDir, first, last string, monthUnix, todayUnix int64) (out map[string]tally, skipped []string, ok bool) {
	raw, err := shim.ReadUsageWindow(usageDir, first, last, func(path string, _ error) {
		skipped = append(skipped, path)
	})
	if err != nil {
		return nil, nil, false
	}
	rows := make([]*spendRow, 0, len(raw))
	for _, data := range raw {
		rows = append(rows, obs.decodeRow(data))
	}
	out = map[string]tally{}
	mergeRows(rows, monthUnix, todayUnix, nil, map[keyID]struct{}{}, out)
	return out, skipped, true
}
