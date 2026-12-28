package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/argparse"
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
)

var (
	// exportLockWait bounds the wait for the store's shared lock: a compaction
	// holds the exclusive lock across its whole run, and an export queued
	// behind it is the hang INTENT 8 forbids.
	exportLockWait = paths.UsageLockWait
	// exportUnsafe is what a profile name may not carry into a folder name and
	// the project label ccusage prints (#383).
	exportUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	exportDay    = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}\.jsonl$`)
	exportSince  = regexp.MustCompile(`^[0-9]{8}$`)
)

// exportHook is armed by a test to act between two steps of a run: "listed"
// after the receipts are read and before the first is converted, and "owned"
// after the owned day files are listed. nil in production.
var exportHook func(step string)

type exportBatch struct {
	days          map[dayKey][]exportRecord
	order         []dayKey
	seen          map[string]bool
	stats         exportStats
	conversionErr error
}

func exportFolderFor(profile *string) string {
	// The profile name is the whole label, so nothing constant eats the
	// width a narrow terminal leaves it (#383); a profile that is no folder
	// lands with the profile-less.
	folder := "unknown"
	if profile != nil && *profile != "" {
		folder = exportUnsafe.ReplaceAllString(*profile, "_")
	}
	if folder == "." || folder == ".." {
		return "unknown"
	}
	return folder
}

func (b *exportBatch) addReceipt(rc shim.UsageReceipt, cleanRoot string, since time.Time) {
	if b.conversionErr != nil {
		return
	}
	row, ok := readExportRow(rc.Raw)
	if !ok {
		return
	}
	stamp, rec, counts, err := convertReceipt(row) // every receipt in range is parsed: its own stamp decides the range
	if err != nil {
		rel, rerr := filepath.Rel(cleanRoot, rc.Path)
		if rerr != nil {
			rel = rc.Path
		}
		b.conversionErr = faultf("%s: %v", rel, err)
		return
	}
	if !counts {
		return
	}
	// The requested range is a property of the receipt, so it is applied to
	// every outcome before any statistic counts it.
	if !since.IsZero() && stamp.Before(since) {
		return
	}
	if rec == nil {
		b.stats.Unpriced++ // a damaged price: no record to export, only a count
		return
	}
	if b.seen[rec.RequestID] {
		return
	}
	b.seen[rec.RequestID] = true
	key := dayKey{exportFolderFor(rec.Meta.Profile), stamp.In(time.Local).Format(paths.DayLayout)}
	if _, there := b.days[key]; !there {
		b.order = append(b.order, key)
	}
	b.days[key] = append(b.days[key], *rec)
}

func collectExportBatch(root string, since time.Time) (*exportBatch, error) {
	readRoot := root
	if slices.Contains(strings.Split(root, "/"), "..") {
		// shim joins lexically; a `..` that follows a symlink must be walked, not collapsed.
		if real, err := filepath.EvalSymlinks(root); err == nil {
			readRoot = real
		}
	}
	b := &exportBatch{
		days: map[dayKey][]exportRecord{},
		seen: map[string]bool{},
	}
	notes := shim.ReceiptNotes{
		Unreadable: func(path string, err error) {
			// A receipt still there that this run cannot read is named and left
			// out of every count, the reading quota and the report give (#654).
			b.stats.Unreadable = append(b.stats.Unreadable, exportPlain(&fs.PathError{Path: path, Err: unwrapPath(err)}))
		},
		// The listing named this receipt and the store moved it before its
		// read: a relocation, not damage, counted and skipped (#583).
		Moved: func(string) { b.stats.Moved++ },
	}
	cleanRoot := filepath.Clean(readRoot)
	// Finish reading even after a conversion fault: read errors take precedence,
	// and the listed hook runs after a successful snapshot, as before streaming.
	err := visitExportReceipts(readRoot, since, notes, func(rc shim.UsageReceipt) error {
		b.addReceipt(rc, cleanRoot, since)
		return nil
	})
	if err != nil {
		return b, exportErr(err)
	}
	return b, nil
}

// validateExportFolders refuses destination folders that already exist and do
// not belong to this exporter before writing any files (#383).
func validateExportFolders(projects string, order []dayKey) error {
	checked := map[string]bool{}
	for _, k := range order {
		if checked[k.folder] {
			continue
		}
		checked[k.folder] = true
		target := projects + "/" + k.folder
		info, lerr := os.Lstat(target)
		if lerr == nil && (info.Mode()&os.ModeSymlink != 0 || !exportClaimed(target)) {
			return faultf("projects/%s already exists and is not this exporter's", k.folder)
		}
	}
	return nil
}

func (b *exportBatch) tallyStats() {
	distinct := map[string]bool{}
	for _, k := range b.order {
		distinct[k.day] = true
		for _, r := range b.days[k] {
			switch r.Meta.CostSource {
			case "gateway":
				b.stats.GatewayRows++
				b.stats.USD += *r.CostUSD
			case "estimate":
				b.stats.EstimatedRows++
				b.stats.EstimatedUSD += *r.CostUSD
			default:
				b.stats.ListRows++
			}
		}
	}
	b.stats.Rows, b.stats.Days = len(b.seen), len(distinct)
}

func writeExportDays(projects string, order []dayKey, days map[dayKey][]exportRecord) error {
	for _, k := range order {
		if err := ownFolder(projects + "/" + k.folder); err != nil {
			return exportErr(err)
		}
		records := days[k]
		sort.SliceStable(records, func(i, j int) bool { return records[i].Timestamp < records[j].Timestamp })
		var body bytes.Buffer
		enc := json.NewEncoder(&body)
		enc.SetEscapeHTML(false)
		for _, r := range records {
			if err := enc.Encode(r); err != nil {
				return exportErr(err)
			}
		}
		if err := exportWrite(projects+"/"+k.folder+"/"+k.day+".jsonl", body.Bytes()); err != nil {
			return exportErr(err)
		}
	}
	return nil
}

func pruneExportDays(projects string, since time.Time, marked map[dayKey]int64, days map[dayKey][]exportRecord) error {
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
				return exportErr(err)
			}
		}
	}
	return nil
}

// runExport is one export of the store at root into output.
func runExport(root, output string, since time.Time) (exportStats, error) {
	// The days this rerun reconciles are the ones already exported when it
	// started, each with the stamp it had then: a day another run writes while
	// this one reads receipts belongs to that run's snapshot.
	projects := output + "/projects"
	marked := ownedDays(projects)
	if exportHook != nil {
		exportHook("owned")
	}
	b, err := collectExportBatch(root, since)
	if err != nil {
		return b.stats, err
	}
	if exportHook != nil {
		exportHook("listed")
	}
	if b.conversionErr != nil {
		return b.stats, b.conversionErr
	}
	if err := validateExportFolders(projects, b.order); err != nil {
		return b.stats, err
	}
	b.tallyStats()
	if len(b.stats.Unreadable) > 0 {
		// A day file is rewritten whole and a day no receipt supports is
		// removed, so a run that could not read every receipt would drop the
		// unread turns from the export already there. It writes nothing: that
		// export stands, and the counts are what this run could read (#654).
		return b.stats, nil
	}
	if err := writeExportDays(projects, b.order, b.days); err != nil {
		return b.stats, err
	}
	if err := pruneExportDays(projects, since, marked, b.days); err != nil {
		return b.stats, err
	}
	// ccusage refuses a config dir without projects/, even for an empty range.
	if err := os.MkdirAll(projects, 0o700); err != nil {
		return b.stats, exportErr(err)
	}
	// mode auto: a billed or estimated cost is used as is, every other turn is
	// priced by ccusage.
	config := "{\n  \"defaults\": {\n    \"mode\": \"auto\",\n    \"breakdown\": true\n  }\n}\n"
	if err := exportWrite(output+"/ccusage.json", []byte(config)); err != nil {
		return b.stats, exportErr(err)
	}
	return b.stats, nil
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

type exportOptions struct {
	output, source, since             string
	haveOutput, haveSource, haveSince bool
}

func parseExportArgs(argv []string) (o exportOptions, help bool, usageMsg string) {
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
			return o, false, fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(match, ", "))
		}
		if match[0] == "--help" {
			return o, true, ""
		}
		if !inline {
			if i+1 >= len(argv) || argparse.OptionLike(argv[i+1]) {
				return o, false, "argument " + match[0] + ": expected one argument"
			}
			i++
			value = argv[i]
		}
		o.set(match[0], value)
	}
	if len(extra) > 0 {
		return o, false, "unrecognized arguments: " + strings.Join(extra, " ")
	}
	if !o.haveOutput {
		return o, false, "the following arguments are required: --output"
	}
	return o, false, ""
}

func (o *exportOptions) set(name, value string) {
	switch name {
	case "--output":
		o.output, o.haveOutput = value, true
	case "--source":
		o.source, o.haveSource = value, true
	case "--since":
		o.since, o.haveSince = value, true
	}
}

func resolveExportSource(o exportOptions, defaultSource string) (source string, firstSession bool, errMsg string) {
	if !o.haveSource {
		source = defaultSource
		// An absent default is the empty store of #647, and its cause is that
		// no session has ever run (GH-1033). Only true when the default is
		// simply not a folder: a file there, or an unsearchable parent, keeps
		// the named refusal.
		_, err := os.Stat(source)
		return source, errors.Is(err, fs.ErrNotExist), ""
	}
	// A source named on the command line that is not a folder is a wrong
	// path, not an empty store (GH-843).
	info, err := os.Stat(o.source)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
		return "", false, exportPlain(err)
	case err != nil || !info.IsDir():
		return "", false, "no receipts folder at " + o.source
	}
	return o.source, false, ""
}

// ExportMain is `ccmorph-core usage-export --output ROOT [--source ROOT]
// [--since YYYYMMDD]`; share/usage-export execs it.
func ExportMain(argv []string, stdout, stderr io.Writer) int {
	defaultSource := exportDefaultSource()
	o, help, usageMsg := parseExportArgs(argv)
	if help {
		fmt.Fprintf(stdout, "%s\n\n%s\nDefault --source: %s\n\noptions:\n"+
			"  -h, --help        show this help message and exit\n"+
			"  --output ROOT     directory the export lands in\n"+
			"  --source ROOT     ccmorph receipt store to read; the default folder is named above\n"+
			"  --since YYYYMMDD  first local date to export; default all history\n",
			exportUsageLine, exportHelp, defaultSource)
		return 0
	}
	if usageMsg != "" {
		fmt.Fprintf(stderr, "%s\nusage-export: error: %s\n", exportUsageLine, usageMsg)
		return 2
	}
	fail := func(msg string) int {
		fmt.Fprintf(stderr, "usage-export: %s\n", msg)
		return 1
	}
	var sinceTime time.Time
	if o.haveSince {
		// Exactly eight digits before the calendar is read, so an unpadded
		// date and an explicitly empty value are refused as one (#382).
		t, err := time.ParseInLocation("20060102", o.since, time.Local)
		if !exportSince.MatchString(o.since) || err != nil {
			return fail(fmt.Sprintf("--since '%s' must be a date as YYYYMMDD, for example 20261110", o.since))
		}
		sinceTime = t
	}
	source, firstSession, errMsg := resolveExportSource(o, defaultSource)
	if errMsg != "" {
		return fail(errMsg)
	}
	stats, err := runExport(source, o.output, sinceTime)
	if err != nil {
		return fail(err.Error())
	}
	fmt.Fprintln(stdout, exportReport(stats, o.output, source, firstSession))
	if len(stats.Unreadable) > 0 {
		for _, name := range stats.Unreadable {
			fmt.Fprintf(stderr, "usage-export: %s\n", name) // each receipt by name (#647)
		}
		return 1
	}
	return 0
}
