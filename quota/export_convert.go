package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// exportBuckets are the token counts a record carries, in the order written.
var exportBuckets = [4]string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens"}

// exportFault is a refusal told as `usage-export: <message>` with exit 1.
type exportFault struct {
	msg string
	err error
}

func (e *exportFault) Error() string { return e.msg }
func (e *exportFault) Unwrap() error { return e.err }

func faultf(format string, a ...any) error { return &exportFault{msg: fmt.Sprintf(format, a...)} }

// exportStats is what one run counts; the report prints it.
type exportStats struct {
	Rows, Days, Unpriced, Moved          int
	Unreadable                           []string
	USD, EstimatedUSD                    float64
	GatewayRows, EstimatedRows, ListRows int
}

type exportUsage struct {
	Input         json.Number `json:"input_tokens"`
	CacheCreation json.Number `json:"cache_creation_input_tokens"`
	CacheRead     json.Number `json:"cache_read_input_tokens"`
	Output        json.Number `json:"output_tokens"`
}

type exportMessage struct {
	Role  string      `json:"role"`
	ID    string      `json:"id"`
	Model string      `json:"model"`
	Usage exportUsage `json:"usage"`
}

type exportMeta struct {
	Profile        *string `json:"profile"`
	Task           any     `json:"task"`
	Attempt        any     `json:"attempt"`
	CostSource     string  `json:"costSource"`
	RequestedModel *string `json:"requestedModel"`
	ServedModel    *string `json:"servedModel"`
	ResponseModel  *string `json:"responseModel"`
}

// exportRecord is one line of a day file, in the order ccusage's own
// transcript lines carry their members.
type exportRecord struct {
	Timestamp string        `json:"timestamp"`
	SessionID any           `json:"sessionId"`
	RequestID string        `json:"requestId"`
	Type      string        `json:"type"`
	Message   exportMessage `json:"message"`
	Meta      exportMeta    `json:"ccmorph"`
	CostUSD   *float64      `json:"costUSD,omitempty"`
}

func str(v any) (string, bool) { s, ok := v.(string); return s, ok }

func strPtr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

// number is a JSON number as a float; ok is false for anything that is not a
// finite number (a bool, a string, or an int too large for a float).
func number(v any) (float64, bool) {
	n, isNum := v.(json.Number)
	if !isNum {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

func bareModel(v any) (string, bool) {
	s, ok := v.(string)
	return modelid.TrimWindowMarker(s), ok
}

// resolveReceiptModel picks the exported model identity. A mapped profile
// answers with the picker's alias while the recorded served id is what actually
// ran: only when those differ past one trailing [1m] either side does the
// served model carry the cost and the grouping.
func resolveReceiptModel(requested, served, answered any) (string, error) {
	var model any
	servedBare, sok := bareModel(served)
	requestedBare, rok := bareModel(requested)
	switch {
	case sok && servedBare != "" && rok && requestedBare != "" && servedBare != requestedBare:
		model = servedBare
	case ordjson.Truthy(answered):
		model = answered
	default:
		model = requested
	}
	modelName, ok := str(model)
	if !ok || modelName == "" {
		return "", errors.New("receipt model is missing")
	}
	return modelName, nil
}

func parseReceiptBuckets(usage map[string]any) ([4]json.Number, error) {
	var buckets [4]json.Number
	for i, name := range exportBuckets {
		v := usage[name]
		if !ordjson.Truthy(v) {
			buckets[i] = "0"
			continue
		}
		f, ok := number(v)
		if !ok || f < 0 {
			return buckets, errors.New("invalid token count")
		}
		buckets[i] = v.(json.Number)
	}
	return buckets, nil
}

// parseReceiptPrice applies quota's pricing rule and reports whether a present
// price field was damaged so unpriced turns with damaged prices are excluded.
func parseReceiptPrice(usage map[string]any) (value float64, kind priceKind, damaged bool) {
	var cost, estimate *float64
	for _, f := range []struct {
		field string
		into  **float64
	}{{"cost", &cost}, {"estimated_cost", &estimate}} {
		v := usage[f.field]
		if v == nil {
			continue
		}
		if x, ok := number(v); ok {
			*f.into = &x
		} else {
			damaged = true
		}
	}
	value, kind = priceOf(cost, estimate)
	for _, p := range []*float64{cost, estimate} {
		damaged = damaged || (p != nil && !billable(p))
	}
	return value, kind, damaged
}

func costSourceLabel(kind priceKind) string {
	switch kind {
	case billed:
		return "gateway"
	case estimated:
		return "estimate"
	default:
		return "list"
	}
}

// convertReceipt turns one decoded receipt into its export record. A nil record
// with a nil error is a receipt that never counts (incomplete); a record whose
// pointer is nil but stamp is set is a damaged price, counted unpriced.
func convertReceipt(row map[string]any) (stamp time.Time, rec *exportRecord, counts bool, err error) {
	if !ordjson.Truthy(row["complete"]) {
		return stamp, nil, false, nil
	}
	rid, _ := str(row["response_id"])
	if f, ok := number(row["schema"]); !ok || f != 1 || rid == "" {
		return stamp, nil, false, errors.New("invalid complete receipt")
	}
	rawStamp, ok := str(row["timestamp"])
	if !ok {
		return stamp, nil, false, errors.New("receipt timestamp is missing")
	}
	stamp, perr := time.Parse(time.RFC3339Nano, rawStamp)
	if perr != nil {
		return stamp, nil, false, fmt.Errorf("invalid receipt timestamp %q", rawStamp)
	}
	requested, served, answered := row["requested_model"], row["served_model"], row["response_model"]
	modelName, err := resolveReceiptModel(requested, served, answered)
	if err != nil {
		return stamp, nil, false, err
	}
	usage, err := exportReceiptUsage(row)
	if err != nil {
		return stamp, nil, false, err
	}
	buckets, err := parseReceiptBuckets(usage)
	if err != nil {
		return stamp, nil, false, err
	}
	value, kind, damaged := parseReceiptPrice(usage)
	if kind == unpriced && damaged {
		return stamp, nil, true, nil
	}
	turn, _ := str(row["turn_id"])
	// The identity is util.ResponseKey's: id, stamp as written and, when it has
	// one, the turn, so a response the store holds under two names counts once,
	// the way quota counts it, while a recycled id's other turn stays its own.
	sum := sha256.Sum256([]byte(wire.ResponseKey(rid, rawStamp, turn)))
	key := hex.EncodeToString(sum[:])
	session := row["task"]
	if !ordjson.Truthy(session) {
		session = "unknown"
	}
	rec = &exportRecord{
		// ccusage reads only a UTC `Z` stamp; an offset spelling drops the row unread.
		Timestamp: stamp.UTC().Format("2006-01-02T15:04:05.000Z"),
		SessionID: session,
		RequestID: key, Type: "assistant",
		Message: exportMessage{Role: "assistant", ID: key, Model: modelName,
			Usage: exportUsage{buckets[0], buckets[1], buckets[2], buckets[3]}},
		// The recorded identities are copied verbatim, so a mapped row keeps
		// the picker's id next to what actually answered.
		Meta: exportMeta{Profile: strPtr(row["profile"]), Task: row["task"], Attempt: row["attempt"],
			CostSource: costSourceLabel(kind), RequestedModel: strPtr(requested), ServedModel: strPtr(served),
			ResponseModel: strPtr(answered)},
	}
	if kind != unpriced {
		rec.CostUSD = &value
	}
	return stamp, rec, true, nil
}

func exportReceiptUsage(row map[string]any) (map[string]any, error) {
	if p := row["profile"]; p != nil {
		if _, ok := p.(string); !ok {
			return nil, errors.New("receipt profile is not a name")
		}
	}
	var usage map[string]any
	if ordjson.Truthy(row["usage"]) {
		var isMap bool
		if usage, isMap = row["usage"].(map[string]any); !isMap {
			return nil, errors.New("receipt usage is not an object")
		}
	}
	return usage, nil
}

// exportPlain is an error as a person reads it: the path and what is wrong
// with it, never the program's own errno spelling (#647). A move names both
// paths, and the destination is the one that blocked the write.
func exportPlain(err error) string {
	var perr *fs.PathError
	var lerr *os.LinkError
	var what, where, dest string
	switch {
	case errors.As(err, &lerr):
		where, dest, err = lerr.Old, lerr.New, lerr.Err
	case errors.As(err, &perr):
		where, err = perr.Path, perr.Err
	default:
		return err.Error()
	}
	if errors.Is(err, fs.ErrNotExist) && dest == "" {
		return where + " is missing"
	}
	what = err.Error()
	var errno syscall.Errno
	if errors.As(err, &errno) && what != "" {
		what = strings.ToUpper(what[:1]) + what[1:] // libc spells it "Permission denied"
	}
	if dest != "" {
		return where + " -> " + dest + ": " + what
	}
	return where + ": " + what
}

func exportErr(err error) error {
	var f *exportFault
	if errors.As(err, &f) {
		return err
	}
	return &exportFault{msg: exportPlain(err)}
}

// unwrapPath is the error under a path error, so a name is told once.
func unwrapPath(err error) error {
	var perr *fs.PathError
	if errors.As(err, &perr) {
		return perr.Err
	}
	return err
}

// exportClaimed is whether a projects/ folder is this exporter's to reconcile:
// it carries its marker, or is named `ccmorph-<profile>` as an export before
// #383 wrote it. The folders a run may write into are exactly the folders it
// would reconcile, so a live Claude Code's own project folder, or anything a
// hand placed there, is never written into either (#383).
func exportClaimed(folder string) bool {
	if strings.HasPrefix(filepath.Base(folder), "ccmorph-") {
		return true
	}
	info, err := os.Lstat(folder + "/" + exportMarker) // a symlinked marker is not read
	return err == nil && info.Mode().IsRegular()
}

type dayKey struct{ folder, day string }

// ownedDays is the day files this exporter owns, each with the stamp it had: a
// regular file named YYYY-MM-DD.jsonl for a real calendar date, directly in a
// folder this exporter claims, so a rerun reconciles what earlier naming left
// behind. A symlink, another name or another folder is never ours.
func ownedDays(projects string) map[dayKey]int64 {
	days := map[dayKey]int64{}
	folders, err := os.ReadDir(projects)
	if err != nil {
		return days // no projects dir yet, or one this run cannot read: nothing to reconcile
	}
	for _, f := range folders {
		path := projects + "/" + f.Name()
		if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !exportClaimed(path) {
			continue
		}
		entries, _ := os.ReadDir(path)
		for _, e := range entries {
			if !exportDay.MatchString(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			if _, err := time.Parse(paths.DayLayout, e.Name()[:10]); err != nil {
				continue // not a calendar date
			}
			if info, err := e.Info(); err == nil {
				days[dayKey{f.Name(), e.Name()[:10]}] = info.ModTime().UnixNano()
			}
		}
	}
	return days
}

// visitExportReceipts visits the store under its shared lock: every receipt from the
// UTC day of since on, through shim's one reader. A store folder that does not
// exist is an empty store, not an error.
func visitExportReceipts(root string, since time.Time, notes shim.ReceiptNotes, visit func(shim.UsageReceipt) error) error {
	first := ""
	if !since.IsZero() {
		first = since.UTC().Format(paths.DayLayout)
	}
	lock, err := paths.UsageStoreLockWithin(root, false, exportLockWait)
	switch {
	case errors.Is(err, paths.ErrUsageStoreBusy):
		return &exportFault{msg: "usage store busy; retry after compaction finishes", err: err}
	case errors.Is(err, fs.ErrNotExist):
		// Before the first session the store folder itself does not exist
		// (#647): nothing to read, and a reader leaves no trace.
		return nil
	case err != nil:
		return err
	}
	if lock != nil {
		defer lock.Close()
	}
	return shim.VisitUsageReceiptsUncached(root, first, "9999-12-31", notes, visit)
}

func readExportRow(data []byte) (map[string]any, bool) {
	// A bare NaN/Infinity token is a price no writer stores; it reads as a
	// string no price or count accepts, so the turn is counted unpriced instead
	// of the parser refusing the token and the run with it (#654).
	dec := json.NewDecoder(bytes.NewReader(paths.NonFiniteTo(data, `"NaN"`)))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false // truncated, zero-byte or otherwise unparseable: one row, never the run
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	row, ok := v.(map[string]any) // a bare scalar is not a receipt (#804)
	return row, ok
}

// ownFolder marks a profile folder as this exporter's before its first day
// file lands: the marker, not the name, is what a later run reconciles by.
func ownFolder(folder string) error {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(folder+"/"+exportMarker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		return f.Close()
	}
	if errors.Is(err, fs.ErrExist) {
		return nil // ours already, or another run marked it first
	}
	return err
}

func exportWrite(path string, data []byte) error {
	// A folder where the file belongs is the destination's own fault, named as
	// such: Go's rename onto a folder says "file exists" of the temp file.
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return &fs.PathError{Op: "write", Path: path, Err: syscall.EISDIR}
	}
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".usage-*", Data: data, Mode: 0o600, Mkdir: 0o700})
}
