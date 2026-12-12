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
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/argparse"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// The metadata-only ccusage export: `ccmorph-core usage-export`, which
// share/usage-export runs. It reads the receipt store through shim's reader,
// the one quota's month read and the report use, and counts a response by
// util.ResponseKey and prices it by priceOf, the rules quota counts with, so a
// turn is one turn in every reader.
//
// Where the export is stricter than quota: a complete receipt that is not
// schema 1 or carries no response id, a stamp with no zone, a missing model or
// a bad token count refuses the whole export, naming the receipt, where quota
// skips or counts such a row by its content. A reader of money fails loudly on
// a row it cannot place; a status line skips it.

const exportHelp = `Export metadata-only ccmorph receipts for ccusage, one project per profile.

Usage: usage-export --output ROOT [--since YYYYMMDD]
Then, with ccusage installed (https://github.com/ccusage/ccusage):
CLAUDE_CONFIG_DIR=ROOT ccusage claude daily --instances --config ROOT/ccusage.json

Before the first session there is no receipt to export: such a run exports
nothing, says that no session has written a receipt yet, and ccusage has no
usage data of this store's to price until one has — launch a session with
ccmorph run <profile> and run the export again.

A turn the gateway billed carries that cost; a turn the shim priced itself carries
usage.estimated_cost, a models.dev list price without context tiers, and is marked
costSource "estimate"; ccusage prices every other turn at its list price (a model
ccusage has no price for shows as missingPricing there). Days are local-time days.
Omit --since for a complete historical export: each run is a snapshot of its range, so an
owned daily file no receipt supports any more is removed, while earlier days and other
files stay; the receipts themselves are never touched. No transcript or credential is read.
`

const (
	exportUsageLine = "usage: usage-export [-h] --output ROOT [--source ROOT] [--since YYYYMMDD]"
	// exportMarker marks a projects/ folder as this exporter's own: the folder
	// name is the profile alone (#383), so ownership cannot be read from the
	// name, and the output is a ccusage config dir a live Claude Code may write
	// its own project folders into — those are never reconciled. ccusage reads
	// day files only, so a file with another name is invisible to it.
	exportMarker = ".ccmorph-export"
	// exportLockWait bounds the wait for the store's shared lock: a compaction
	// holds the exclusive lock across its whole run, and an export queued
	// behind it is the hang INTENT 8 forbids.
	exportLockWait = paths.UsageLockWait
)

var (
	// exportUnsafe is what a profile name may not carry into a folder name and
	// the project label ccusage prints (#383).
	exportUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	exportDay    = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}\.jsonl$`)
	exportSince  = regexp.MustCompile(`^[0-9]{8}$`)
)

// exportBuckets are the token counts a record carries, in the order written.
var exportBuckets = [4]string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens"}

// exportFault is a refusal told as `usage-export: <message>` with exit 1.
type exportFault struct{ msg string }

func (e *exportFault) Error() string { return e.msg }

func faultf(format string, a ...any) error { return &exportFault{fmt.Sprintf(format, a...)} }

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

// exportHook is armed by a test to act between two steps of a run: "listed"
// after the receipts are read and before the first is converted, and "owned"
// after the owned day files are listed. nil in production.
var exportHook func(step string)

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
	bare := func(v any) (string, bool) {
		s, ok := v.(string)
		return modelid.TrimWindowMarker(s), ok
	}
	// A mapped profile answers with the picker's alias while the recorded
	// served id is what actually ran: only when those differ past one trailing
	// [1m] either side does the served model carry the cost and the grouping.
	// Every other row keeps the response/requested identity it has always
	// exported with.
	var model any
	servedBare, sok := bare(served)
	requestedBare, rok := bare(requested)
	if sok && servedBare != "" && rok && requestedBare != "" && servedBare != requestedBare {
		model = servedBare
	} else if ordjson.Truthy(answered) {
		model = answered
	} else {
		model = requested
	}
	modelName, ok := str(model)
	if !ok || modelName == "" {
		return stamp, nil, false, errors.New("receipt model is missing")
	}
	if p := row["profile"]; p != nil {
		if _, ok := p.(string); !ok {
			return stamp, nil, false, errors.New("receipt profile is not a name")
		}
	}
	var usage map[string]any
	if ordjson.Truthy(row["usage"]) {
		var isMap bool
		if usage, isMap = row["usage"].(map[string]any); !isMap {
			return stamp, nil, false, errors.New("receipt usage is not an object")
		}
	}
	var buckets [4]json.Number
	for i, name := range exportBuckets {
		v := usage[name]
		if !ordjson.Truthy(v) {
			buckets[i] = "0"
			continue
		}
		f, ok := number(v)
		if !ok || f < 0 {
			return stamp, nil, false, errors.New("invalid token count")
		}
		buckets[i] = v.(json.Number)
	}
	// Pricing is the rule quota counts with: the billed cost when billable,
	// else the estimate when that is, else unpriced. A price that is there and
	// not billable — too large for a float, past the shim writer's bound, not a
	// number, negative, a bare NaN — was damaged after the fact: the turn is
	// reported unpriced, never billed and never fatal. No price at all is left
	// for ccusage to price at its own list.
	var cost, estimate *float64
	damaged := false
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
	value, kind := priceOf(cost, estimate)
	for _, p := range []*float64{cost, estimate} {
		damaged = damaged || (p != nil && !billable(p))
	}
	if kind == unpriced && damaged {
		return stamp, nil, true, nil
	}
	turn, _ := str(row["turn_id"])
	// The identity is util.ResponseKey's: id, stamp as written and, when it has
	// one, the turn, so a response the store holds under two names counts once,
	// the way quota counts it, while a recycled id's other turn stays its own.
	sum := sha256.Sum256([]byte(util.ResponseKey(rid, rawStamp, turn)))
	key := hex.EncodeToString(sum[:])
	source := "list"
	switch kind {
	case billed:
		source = "gateway"
	case estimated:
		source = "estimate"
	}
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
			CostSource: source, RequestedModel: strPtr(requested), ServedModel: strPtr(served),
			ResponseModel: strPtr(answered)},
	}
	if kind != unpriced {
		rec.CostUSD = &value
	}
	return stamp, rec, true, nil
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
	return &exportFault{exportPlain(err)}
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

// exportReceipts reads the store under its shared lock: every receipt from the
// UTC day of since on, through shim's one reader. A store folder that does not
// exist is an empty store, not an error.
func exportReceipts(root string, since time.Time, notes shim.ReceiptNotes) ([]shim.UsageReceipt, error) {
	first := ""
	if !since.IsZero() {
		first = since.UTC().Format(paths.DayLayout)
	}
	lock, err := paths.UsageStoreLockWithin(root, false, exportLockWait)
	switch {
	case errors.Is(err, paths.ErrUsageStoreBusy):
		return nil, faultf("usage store busy; retry after compaction finishes")
	case errors.Is(err, fs.ErrNotExist):
		// Before the first session the store folder itself does not exist
		// (#647): nothing to read, and a reader leaves no trace.
		return nil, nil
	case err != nil:
		return nil, err
	}
	if lock != nil {
		defer lock.Close()
	}
	return shim.ReadUsageReceipts(root, first, "9999-12-31", notes)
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

// runExport is one export of the store at root into output.
func runExport(root, output string, since time.Time) (exportStats, error) {
	var stats exportStats
	seen := map[string]bool{}
	var order []dayKey
	days := map[dayKey][]exportRecord{}
	// The days this rerun reconciles are the ones already exported when it
	// started, each with the stamp it had then: a day another run writes while
	// this one reads receipts belongs to that run's snapshot.
	projects := output + "/projects"
	marked := ownedDays(projects)
	if exportHook != nil {
		exportHook("owned")
	}
	readRoot := root
	if slicesContainsDotDot(root) {
		// shim joins lexically; a `..` that follows a symlink must be walked, not collapsed.
		if real, err := filepath.EvalSymlinks(root); err == nil {
			readRoot = real
		}
	}
	notes := shim.ReceiptNotes{
		Unreadable: func(path string, err error) {
			// A receipt still there that this run cannot read is named and left
			// out of every count, the reading quota and the report give (#654).
			stats.Unreadable = append(stats.Unreadable, exportPlain(&fs.PathError{Path: path, Err: unwrapPath(err)}))
		},
		// The listing named this receipt and the store moved it before its
		// read: a relocation, not damage, counted and skipped (#583).
		Moved: func(string) { stats.Moved++ },
	}
	receipts, err := exportReceipts(readRoot, since, notes)
	if err != nil {
		return stats, exportErr(err)
	}
	if exportHook != nil {
		exportHook("listed")
	}
	cleanRoot := filepath.Clean(readRoot)
	for _, rc := range receipts {
		row, ok := readExportRow(rc.Raw)
		if !ok {
			continue
		}
		stamp, rec, counts, err := convertReceipt(row) // every receipt in range is parsed: its own stamp decides the range
		if err != nil {
			rel, rerr := filepath.Rel(cleanRoot, rc.Path)
			if rerr != nil {
				rel = rc.Path
			}
			return stats, faultf("%s: %v", rel, err)
		}
		if !counts {
			continue
		}
		// The requested range is a property of the receipt, so it is applied to
		// every outcome before any statistic counts it.
		if !since.IsZero() && stamp.Before(since) {
			continue
		}
		if rec == nil {
			stats.Unpriced++ // a damaged price: no record to export, only a count
			continue
		}
		if seen[rec.RequestID] {
			continue
		}
		seen[rec.RequestID] = true
		// The profile name is the whole label, so nothing constant eats the
		// width a narrow terminal leaves it (#383); a profile that is no folder
		// lands with the profile-less.
		folder := "unknown"
		if rec.Meta.Profile != nil && *rec.Meta.Profile != "" {
			folder = exportUnsafe.ReplaceAllString(*rec.Meta.Profile, "_")
		}
		if folder == "." || folder == ".." {
			folder = "unknown"
		}
		key := dayKey{folder, stamp.In(time.Local).Format(paths.DayLayout)}
		if _, there := days[key]; !there {
			order = append(order, key)
		}
		days[key] = append(days[key], *rec)
	}
	// Validate the whole input before replacing any prior export — and the
	// output too: a destination folder that is already there and not this
	// exporter's is never taken over by being written into, because the marker
	// the write leaves would make a later run remove that folder's other day
	// files too (#383). The collision fails the whole export before anything is
	// written, naming the folder as a malformed receipt is named.
	checked := map[string]bool{}
	for _, k := range order {
		if checked[k.folder] {
			continue
		}
		checked[k.folder] = true
		target := projects + "/" + k.folder
		info, lerr := os.Lstat(target)
		if lerr == nil && (info.Mode()&os.ModeSymlink != 0 || !exportClaimed(target)) {
			return stats, faultf("projects/%s already exists and is not this exporter's", k.folder)
		}
	}
	distinct := map[string]bool{}
	for _, k := range order {
		distinct[k.day] = true
		for _, r := range days[k] {
			switch r.Meta.CostSource {
			case "gateway":
				stats.GatewayRows++
				stats.USD += *r.CostUSD
			case "estimate":
				stats.EstimatedRows++
				stats.EstimatedUSD += *r.CostUSD
			default:
				stats.ListRows++
			}
		}
	}
	stats.Rows, stats.Days = len(seen), len(distinct)
	if len(stats.Unreadable) > 0 {
		// A day file is rewritten whole and a day no receipt supports is
		// removed, so a run that could not read every receipt would drop the
		// unread turns from the export already there. It writes nothing: that
		// export stands, and the counts are what this run could read (#654).
		return stats, nil
	}
	for _, k := range order {
		if err := ownFolder(projects + "/" + k.folder); err != nil {
			return stats, exportErr(err)
		}
		records := days[k]
		sort.SliceStable(records, func(i, j int) bool { return records[i].Timestamp < records[j].Timestamp })
		var body bytes.Buffer
		enc := json.NewEncoder(&body)
		enc.SetEscapeHTML(false)
		for _, r := range records {
			if err := enc.Encode(r); err != nil {
				return stats, exportErr(err)
			}
		}
		if err := exportWrite(projects+"/"+k.folder+"/"+k.day+".jsonl", body.Bytes()); err != nil {
			return stats, exportErr(err)
		}
	}
	// A snapshot of this run's range: an owned day no usable receipt supports
	// any more goes, so the summary and what the consumer reads agree. Earlier
	// days, days another run has written since, and every file this exporter
	// does not own are left alone.
	firstDay := ""
	if !since.IsZero() {
		firstDay = since.Format(paths.DayLayout)
	}
	for k, stamp := range marked {
		if _, wrote := days[k]; wrote || k.day < firstDay {
			continue
		}
		path := projects + "/" + k.folder + "/" + k.day + ".jsonl"
		if info, err := os.Lstat(path); err == nil && info.ModTime().UnixNano() == stamp {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return stats, exportErr(err)
			}
		}
	}
	// ccusage refuses a config dir without projects/, even for an empty range.
	if err := os.MkdirAll(projects, 0o700); err != nil {
		return stats, exportErr(err)
	}
	// mode auto: a billed or estimated cost is used as is, every other turn is
	// priced by ccusage.
	config := "{\n  \"defaults\": {\n    \"mode\": \"auto\",\n    \"breakdown\": true\n  }\n}\n"
	if err := exportWrite(output+"/ccusage.json", []byte(config)); err != nil {
		return stats, exportErr(err)
	}
	return stats, nil
}

func slicesContainsDotDot(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// unwrapPath is the error under a path error, so a name is told once.
func unwrapPath(err error) error {
	var perr *fs.PathError
	if errors.As(err, &perr) {
		return perr.Err
	}
	return err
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

func exportCount(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// shellQuote is Python's shlex.quote: a word is left bare only when it is made
// of characters no shell treats specially.
var safeWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if safeWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// exportReport is the end of an export, for the person who ran it: which
// folder was read and where the files went, every count by a name that adds
// up, money at cents, and the exact command that reads the result (#382). The
// source is printed beside the destination (GH-843). When ccusage is not on
// PATH the summary says it is missing and names where it comes from (GH-1081).
// firstSession marks the state GH-1033 named: the store folder does not exist
// because no session has ever run.
func exportReport(stats exportStats, output, source string, firstSession bool) string {
	root, _ := filepath.Abs(output)
	// The source is resolved by following symlinks, not collapsed lexically:
	// the printed folder must name the very store the run read (GH-843).
	read := source
	if real, err := filepath.EvalSymlinks(source); err == nil {
		read = real
	} else if abs, err := filepath.Abs(source); err == nil {
		read = abs
	}
	unreadable := stats.Unreadable
	// GH-1033: the never-launched machine, and only it. A present store that
	// reads empty (or empties out under --since) keeps GH-843's zero report.
	firstSession = firstSession && len(unreadable) == 0 && stats.Rows == 0 && stats.Days == 0
	var head []string
	switch {
	case len(unreadable) > 0:
		head = []string{
			fmt.Sprintf("Nothing written from %s to %s: %s not readable, so the export already there stands",
				read, root, exportCount(len(unreadable), "receipt")),
			fmt.Sprintf("Read %s over %s; fix the receipts' permissions and run it again",
				exportCount(stats.Rows, "turn"), exportCount(stats.Days, "day"))}
	case firstSession:
		head = []string{
			fmt.Sprintf("Nothing exported from %s to %s: no session has written a receipt there yet", read, root),
			"launch one: ccmorph run <profile>, then run this export again",
			"one folder per profile under projects/, ccusage.json beside it"}
	default:
		head = []string{
			fmt.Sprintf("Exported %s over %s from %s to %s",
				exportCount(stats.Rows, "turn"), exportCount(stats.Days, "day"), read, root),
			"one folder per profile under projects/, ccusage.json beside it"}
		if stats.Days > 0 {
			// The one place a person reconciles the two stores: a receipt sits
			// under its UTC day and the day file under the local one (GH-971).
			head = append(head, "day files are named by local date, the receipt folders by UTC date: "+
				"a turn near midnight can sit under a different date in each")
		}
	}
	// Both paths shell-quoted, so a folder with spaces in its name does not
	// tear the command apart at the first space (#382).
	ccusageCmd := fmt.Sprintf("CLAUDE_CONFIG_DIR=%s ccusage claude daily --instances --config %s",
		shellQuote(root), shellQuote(root+"/ccusage.json"))
	var tail []string
	if _, err := exec.LookPath("ccusage"); err != nil {
		tail = []string{"ccusage is not installed: no ccmorph install provides it; get it from " +
			"https://github.com/ccusage/ccusage, and --help prints the command to run"}
	} else if firstSession {
		// The sentence is scoped to what this run exported, because --output may
		// still hold days an earlier export wrote (GH-971); the command stays
		// whole: it is the one line a person copies.
		tail = []string{"ccusage has no data from this run: no session has written a receipt yet",
			"launch one: ccmorph run <profile>, then run this export again", ccusageCmd}
	} else {
		tail = []string{"Then, with ccusage installed:", ccusageCmd}
	}
	lines := append(head,
		fmt.Sprintf("%s the gateway billed, $%.2f", exportCount(stats.GatewayRows, "turn"), stats.USD),
		fmt.Sprintf("%s ccmorph estimated, $%.2f", exportCount(stats.EstimatedRows, "turn"), stats.EstimatedUSD),
		fmt.Sprintf("%s left for ccusage to price at its list price", exportCount(stats.ListRows, "turn")),
		fmt.Sprintf("%s unpriced (a damaged cost, not exported)", exportCount(stats.Unpriced, "turn")),
		fmt.Sprintf("%s moved by the store mid-run, skipped", exportCount(stats.Moved, "receipt")))
	return strings.Join(append(lines, tail...), "\n")
}

// exportDefaultSource is the store a run reads when --source is not given: the
// XDG state root's ccmorph/usage, the folder paths.StateDir names. It is
// spelled by concatenation, not joined: a `..` that follows a symlink in
// XDG_STATE_HOME must be walked, and a lexical clean would collapse it (#731).
func exportDefaultSource() string {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, _ := os.UserHomeDir()
		root = home + "/.local/state"
	}
	return root + "/ccmorph/usage"
}

// exportExporter is the exporter this install runs, spelled for --help's line
// naming it: share/usage-export beside the install's lib/. The installer copies
// lib/, libexec/ and share/ as siblings under the config root, and the Homebrew
// formula places share/ and libexec/ inside its prefix (naming lib/ through
// CCMORPH_LIB_DIR), so one rule spells both routes. A session can carry a
// CCMORPH_LIB_DIR whose tree an upgrade removed: the running core's own
// directory still names the install it belongs to, so that one is tried too
// rather than naming nothing. "" when neither holds a runnable exporter: a bare
// core must name no path at all.
func exportExporter() string {
	roots := []string{filepath.Dir(filepath.Clean(paths.LibDir()))}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		// The core sits in libexec/, one level below the install root.
		if own := filepath.Dir(filepath.Dir(exe)); own != roots[0] {
			roots = append(roots, own)
		}
	}
	for _, root := range roots {
		exporter := filepath.Join(root, "share", "usage-export")
		if st, err := os.Stat(exporter); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return exporter
		}
	}
	return ""
}

// ExportMain is `ccmorph-core usage-export --output ROOT [--source ROOT]
// [--since YYYYMMDD]`; share/usage-export execs it.
func ExportMain(argv []string, stdout, stderr io.Writer) int {
	defaultSource := exportDefaultSource()
	usageErr := func(msg string) int {
		fmt.Fprintf(stderr, "%s\nusage-export: error: %s\n", exportUsageLine, msg)
		return 2
	}
	var output, source, since string
	var haveOutput, haveSource, haveSince bool
	options := []string{"--help", "--output", "--source", "--since"}
	var extra []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-h" {
			arg = "--help"
		}
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			extra = append(extra, argv[i])
			continue
		}
		name, value, inline := strings.Cut(arg, "=")
		match := argparse.Matches(name, options)
		if len(match) == 0 {
			extra = append(extra, argv[i])
			continue
		}
		if len(match) > 1 {
			return usageErr(fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(match, ", ")))
		}
		if match[0] == "--help" {
			fmt.Fprintf(stdout, "%s\n\n", exportUsageLine)
			// The one in-product pointer to the exporter: the path this install
			// really holds, quoted so a folder with a space stays one word.
			if exporter := exportExporter(); exporter != "" {
				fmt.Fprintf(stdout, "Run it with the exporter of this install:\n  %s --output ROOT\n\n",
					shellQuote(exporter))
			}
			fmt.Fprintf(stdout, "%s\nDefault --source: %s\n\noptions:\n"+
				"  -h, --help        show this help message and exit\n"+
				"  --output ROOT     directory the export lands in\n"+
				"  --source ROOT     ccmorph receipt store to read; the default folder is named above\n"+
				"  --since YYYYMMDD  first local date to export; default all history\n",
				exportHelp, defaultSource)
			return 0
		}
		if !inline {
			if i+1 >= len(argv) || argparse.OptionLike(argv[i+1]) {
				return usageErr("argument " + match[0] + ": expected one argument")
			}
			i++
			value = argv[i]
		}
		switch match[0] {
		case "--output":
			output, haveOutput = value, true
		case "--source":
			source, haveSource = value, true
		case "--since":
			since, haveSince = value, true
		}
	}
	if len(extra) > 0 {
		return usageErr("unrecognized arguments: " + strings.Join(extra, " "))
	}
	if !haveOutput {
		return usageErr("the following arguments are required: --output")
	}
	fail := func(msg string) int {
		fmt.Fprintf(stderr, "usage-export: %s\n", msg)
		return 1
	}
	var sinceTime time.Time
	if haveSince {
		// Exactly eight digits before the calendar is read, so an unpadded
		// date and an explicitly empty value are refused as one (#382).
		t, err := time.ParseInLocation("20060102", since, time.Local)
		if !exportSince.MatchString(since) || err != nil {
			return fail(fmt.Sprintf("--since '%s' must be a date as YYYYMMDD, for example 20261110", since))
		}
		sinceTime = t
	}
	firstSession := false
	if !haveSource {
		source = defaultSource
		// An absent default is the empty store of #647, and its cause is that
		// no session has ever run (GH-1033). Only true when the default is
		// simply not a folder: a file there, or an unsearchable parent, keeps
		// the named refusal.
		info, err := os.Stat(source)
		firstSession = err == nil && !info.IsDir() || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	} else {
		// A source named on the command line that is not a folder is a wrong
		// path, not an empty store (GH-843).
		info, err := os.Stat(source)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			return fail(exportPlain(err))
		case err != nil || !info.IsDir():
			return fail("no receipts folder at " + source)
		}
	}
	stats, err := runExport(source, output, sinceTime)
	if err != nil {
		return fail(err.Error())
	}
	fmt.Fprintln(stdout, exportReport(stats, output, source, firstSession))
	if len(stats.Unreadable) > 0 {
		for _, name := range stats.Unreadable {
			fmt.Fprintf(stderr, "usage-export: %s\n", name) // each receipt by name (#647)
		}
		return 1
	}
	return 0
}
