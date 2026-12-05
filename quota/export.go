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
	"github.com/akleizor/ccmorph/util/argparse"
	"github.com/akleizor/ccmorph/util/paths"
)

// The metadata-only ccusage export: `ccmorph-core usage-export`, which
// share/usage-export runs. It reads the receipt store through shim's reader,
// the one quota's month read and the report use, and reads each row through
// parseReceipt and prices it by priceOf — the rules quota counts with — so a
// turn is one turn, billed, estimated or unpriced, in every reader (#1214).
//
// Where a damaged row leaves the export: a row the shared parse refuses is
// named on stderr with the reason the parse gave, counted as malformed, and
// skipped — one damaged file stops neither the store's report nor a single
// day of it. A damaged price is counted unpriced and warned about beside its
// file's name, the same reading quota gives. Only unreadable input, an output
// this run may not write, and damage that leaves nothing to export fail the
// run; the last writes nothing and leaves the export already there whole.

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
A row that is not a receipt (no schema 1, no complete flag, a stamp with no zone, a
count that is no count) is named on stderr with its reason, skipped and counted apart
from every other skip; the valid turns still export. Receipt damage alone exits 0 when
at least one turn is published, and exits 1 when it leaves nothing to export: such a
run writes nothing and leaves the export already there untouched.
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

// exportStats is what one run counts; the report prints it. Diagnostics names
// every receipt the run skipped as malformed or damaged-priced, file first, so
// a person can find the culprit beside its count (#1214). Damage is the run's
// reason for writing nothing when damage is all the store held: non-empty
// marks the failed no-write run, and no other failure sets it.
type exportStats struct {
	Rows, Days, Unpriced, Moved, Malformed int
	Unreadable                             []string
	Diagnostics                            []string
	Damage                                 string
	USD, EstimatedUSD                      float64
	GatewayRows, EstimatedRows, ListRows   int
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

// exportRecordFor turns the shared parse's answer into one day line. The
// identity is the parse's key — util.ResponseKey's spelling for a row that
// carries a usable response id, the row's own accounting for one that carries
// none (#536) — hashed to the width this export has always written. Pricing is
// the rule quota counts with, applied in the run: `value` and `kind` are
// priceOf's answer for the row, and an unpriced kind leaves the cost out for
// ccusage to price at its own list.
func exportRecordFor(p parsedReceipt, value float64, kind priceKind) *exportRecord {
	source := "list"
	switch kind {
	case billed:
		source = "gateway"
	case estimated:
		source = "estimate"
	}
	session := p.Task
	if !ordjson.Truthy(session) {
		session = "unknown"
	}
	sum := sha256.Sum256([]byte(p.key()))
	key := hex.EncodeToString(sum[:])
	rec := &exportRecord{
		// ccusage reads only a UTC `Z` stamp; an offset spelling drops the row unread.
		Timestamp: p.Stamp.UTC().Format("2006-01-02T15:04:05.000Z"),
		SessionID: session,
		RequestID: key, Type: "assistant",
		Message: exportMessage{Role: "assistant", ID: key, Model: p.Model,
			Usage: exportUsage{json.Number(p.Buckets[0]), json.Number(p.Buckets[1]),
				json.Number(p.Buckets[2]), json.Number(p.Buckets[3])}},
		// The recorded identities are copied verbatim, so a mapped row keeps
		// the picker's id next to what actually answered.
		Meta: exportMeta{Profile: strPtr(p.Profile), Task: p.Task, Attempt: p.Attempt,
			CostSource: source, RequestedModel: strPtr(p.Requested), ServedModel: strPtr(p.Served),
			ResponseModel: strPtr(p.Answered)},
	}
	if kind != unpriced {
		rec.CostUSD = &value
	}
	return rec
}

// sourceName is where a receipt was read from, spelled for the person who can
// open it: the label the store gave the row, shortened to the source root's own
// spelling, and quoted only when a hand-made name would otherwise break the
// warning's line. A folded row names its archive, line and original name; an
// overlay the archive had to key under another name still names the receipt it
// was written as, never the name the merge invented (#1214).
func sourceName(root string, rc shim.UsageReceipt) string {
	name := rc.Label()
	if rel, err := filepath.Rel(root, name); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		name = rel
	}
	if strings.ContainsAny(name, "\"\\") || strings.IndexFunc(name, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	}) >= 0 {
		return strconv.Quote(name)
	}
	return name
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

// runExport is one export of the store at root into output.
func runExport(root, output string, since time.Time) (exportStats, error) {
	var stats exportStats
	seen := map[string]bool{}        // turns published as records
	damagedKeys := map[string]bool{} // turns counted unpriced for a damaged price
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
	for _, rc := range receipts { // every receipt in range is parsed: its own stamp decides the range
		p := parseReceipt(rc.Raw)
		if p.Reason != "" {
			// A row the range asked for that is not a receipt is named with the
			// reason the parse gave, counted and left (#1214): one damaged file
			// neither stops the store's report nor passes silently. A damaged
			// row the range excludes is not this run's to warn about; one no
			// date places stands in the range the walk was asked for, so it is.
			if p.HasStamp && !since.IsZero() && p.Stamp.Before(since) {
				continue
			}
			stats.Malformed++
			stats.Diagnostics = append(stats.Diagnostics,
				fmt.Sprintf("%s: skipped, malformed receipt: %s", sourceName(cleanRoot, rc), p.Reason))
			continue
		}
		if p.Incomplete {
			continue // the writer's unfinished row: the ordinary skip it has always been
		}
		// The requested range is a property of the receipt, so it is applied to
		// every outcome before any statistic counts it.
		if !since.IsZero() && p.Stamp.Before(since) {
			continue
		}
		value, kind := priceOf(p.Cost, p.Estimate)
		key := p.key()
		if kind == unpriced && p.PriceDamaged() {
			// A damaged price is damage to the turn's cost, not to the turn:
			// counted unpriced, warned beside its file's name, exported as
			// nothing. Identity first: a copy of a turn already counted or
			// published adds neither a turn nor a warning (#1214).
			if seen[key] || damagedKeys[key] {
				continue
			}
			damagedKeys[key] = true
			stats.Unpriced++
			stats.Diagnostics = append(stats.Diagnostics,
				fmt.Sprintf("%s: skipped, damaged cost: %s", sourceName(cleanRoot, rc), p.PriceReason))
			continue
		}
		if seen[key] {
			continue
		}
		if damagedKeys[key] {
			// A usable copy of a turn an earlier copy reported damaged is
			// published: the turn stands, and its one price with it. The
			// damaged copy's count goes back.
			delete(damagedKeys, key)
			stats.Unpriced--
		}
		seen[key] = true
		rec := exportRecordFor(p, value, kind)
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
		dk := dayKey{folder, p.Stamp.In(time.Local).Format(paths.DayLayout)}
		if _, there := days[dk]; !there {
			order = append(order, dk)
		}
		days[dk] = append(days[dk], *rec)
	}
	// Validate the whole input before replacing any prior export — and the
	// output too: a destination folder that is already there and not this
	// exporter's is never taken over by being written into, because the marker
	// the write leaves would make a later run remove that folder's other day
	// files too (#383). The collision fails the whole export before anything
	// is written, naming the folder.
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
	if stats.Rows == 0 && (stats.Malformed > 0 || stats.Unpriced > 0) {
		// Damage alone left nothing to publish. The run names the damage and
		// fails; it writes and reconciles nothing, because the export already
		// there is the last reading that spoke the store whole (#1214). A run
		// with no damage and nothing to export — empty, filtered, incomplete
		// only — is the ordinary zero report and stays a success.
		var why []string
		if stats.Malformed > 0 {
			why = append(why, exportCount(stats.Malformed, "malformed receipt"))
		}
		if stats.Unpriced > 0 {
			why = append(why, exportCount(stats.Unpriced, "damaged cost"))
		}
		stats.Damage = "damage left no turn to export (" + strings.Join(why, ", ") + ")"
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
	// reads empty (or empties out under --since) keeps GH-843's zero report;
	// one whose only rows were damage gets the failed no-write report (#1214).
	firstSession = firstSession && len(unreadable) == 0 && stats.Rows == 0 && stats.Days == 0 && stats.Damage == ""
	var head []string
	switch {
	case len(unreadable) > 0:
		head = []string{
			fmt.Sprintf("Nothing written from %s to %s: %s not readable, so the export already there stands",
				read, root, exportCount(len(unreadable), "receipt")),
			fmt.Sprintf("Read %s over %s; fix the receipts' permissions and run it again",
				exportCount(stats.Rows, "turn"), exportCount(stats.Days, "day"))}
	case stats.Damage != "":
		// The export already there stands: it was the last reading that spoke
		// the store whole, and this run has nothing true to add to it.
		head = []string{fmt.Sprintf("Nothing written from %s to %s: %s", read, root, stats.Damage)}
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
	// A failed no-write run prints no next step: the export already there is
	// what ccusage would read, and this run added nothing to it (#1214).
	if stats.Damage != "" {
		// no tail
	} else if _, err := exec.LookPath("ccusage"); err != nil {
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
		fmt.Sprintf("%s malformed, skipped", exportCount(stats.Malformed, "receipt")),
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
			fmt.Fprintf(stdout, "%s\n\n%s\nDefault --source: %s\n\noptions:\n"+
				"  -h, --help        show this help message and exit\n"+
				"  --output ROOT     directory the export lands in\n"+
				"  --source ROOT     ccmorph receipt store to read; the default folder is named above\n"+
				"  --since YYYYMMDD  first local date to export; default all history\n",
				exportUsageLine, exportHelp, defaultSource)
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
	// Every receipt the run rejected is told by name and reason before any
	// summary or refusal, so the culprit is named even when a later fault ends
	// the run (#1214).
	for _, d := range stats.Diagnostics {
		fmt.Fprintf(stderr, "usage-export: %s\n", d)
	}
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
	if stats.Damage != "" {
		return 1 // damage left nothing to export: the report named it and wrote nothing (#1214)
	}
	return 0
}
