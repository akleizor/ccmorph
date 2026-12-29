package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

var fzfTheme = "fg:-1,bg:-1,hl:#b1b9f9,fg+:#b1b9f9,bg+:-1,hl+:#b1b9f9,pointer:#b1b9f9,marker:#b1b9f9,prompt:#d77757,header:#999999,info:#999999,border:#888888"

// fzfChrome is the lines an fzf window spends on itself besides the rows: the
// top and bottom border, the prompt, the info line and the header.
const fzfChrome = 5

// fzfRowChrome is the columns an fzf window spends on itself besides a row:
// the borders, the pointer and the marker, the scrollbar — six of a
// 110-column terminal in #385, two spare. The id column takes at most half of
// what is left, so one very long id cannot push every name out of sight.
const fzfRowChrome = 8

// fzfArgs is the fzf command line for a version, a list of n rows and a
// terminal of lines rows. --cycle wraps the ends on every version; 0.36+ adds
// the scrollbar and the Home/End jump, 0.71+ lets the window grow to the list.
// An older fzf has neither, so ccmorph sizes its window itself: the whole list
// when the terminal allows it, otherwise the header says rows are cut. A list
// never stops silently at the window's edge (#278). --no-hscroll keeps a row's
// start in sight on a match past the window's edge (#385).
func fzfArgs(version string, n, lines int, prompt string, theme []string) []string {
	height := "45%"
	if fzfAtLeast(version, 71) {
		height = "~-1"
	}
	header := "↑/↓ Move · Type to filter · Enter Select · Esc Cancel"
	if fzfAtLeast(version, 36) {
		header = "↑/↓ Move · Home/End Jump · Type to filter · Enter Select · Esc Cancel"
	} else {
		room := max(1, lines-1)
		height = strconv.Itoa(min(n+fzfChrome, room))
		if n+fzfChrome > room {
			header = "More rows than fit here: ↑/↓ scroll · Type to filter · Enter Select · Esc Cancel"
		}
	}
	args := append([]string{"--height", height, "--reverse", "--border=rounded", "--pointer=❯", "--marker=✓",
		"--no-multi", "--no-print-query", "--ansi", "--cycle", "--no-hscroll"}, theme...)
	if fzfAtLeast(version, 36) {
		args = append(args, "--scrollbar", "--bind", "home:first,end:last")
	}
	return append(args, "--delimiter", "\t", "--with-nth=2..", "--prompt", prompt+"> ", "--header", header)
}

// fzfVersion is the installed fzf's --version line, empty when it cannot run.
func fzfVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return string(out)
}

var fzfVersionRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// fzfAtLeast reports whether a --version line names MINOR of 0.MINOR or a later
// major. The scrollbar and the first/last jump binds arrived in 0.36, the
// adaptive ~-window in 0.71; an older or unreadable version keeps the menu
// working without them.
func fzfAtLeast(version string, minor int) bool {
	m := fzfVersionRE.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	major, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	return major > 0 || min >= minor
}

// ttyUsable reports whether a terminal answers for this process: /dev/tty
// opens exactly when one is there — for a foreground call with piped stdin
// as for stdin itself being the terminal, the two states where a person
// could press keys and fzf has always drawn and read them (#725). A script,
// pipe or CI job with no controlling terminal gets an error here. The open
// never reads or writes, so it cannot steal input or block a caller.
func ttyUsable() bool {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	tty.Close()
	return true
}

// pickerHasTerminal reports whether this process has a terminal that can
// carry the picker: stdin's own, or the controlling one. It is a variable so
// the tests of the person's own paths — the answer's receipt, fzf's Esc
// cancel — can run in a `go test` process, which has no terminal of its own.
// The no-terminal refusal is tested against the real probe, in a session with
// no controlling terminal at all (#725).
var pickerHasTerminal = func() bool { return isTTY(0) || ttyUsable() }

// label is _ccm_ui_label: ROW is label[<TAB>description].
func (t uiTheme) label(row string, width int, focused bool, rowWidth int) string {
	return t.rowLines(row, width, focused, rowWidth, rowWidth == 0)[0]
}

// searchRows is the lines a search picker feeds fzf, one per row: the row's
// id, a tab fzf keeps out of sight, then the label in a column at most half
// the room a row has inside the window, cut by cutID, and the description
// whole beside it (#385). fzf searches only the text it shows, so nothing a
// person may type is cut away: a description runs past the window's edge
// rather than be cut, and a cut id's whole text follows past the edge.
func (t uiTheme) searchRows(rows []string, columns int) []string {
	room := max(1, columns-fzfRowChrome)
	labels, width := idColumn(rows, "labels", columnWidth(labelWidth(rows, "labels"), room))
	var rendered []string
	for i, r := range labels {
		line := t.label(r, width, false, 0)
		if id := noCntrl(RowID(visible(rows[i], "labels"))); RowID(r) != id {
			line += strings.Repeat(" ", max(uiGap, columns-Cells((uiTheme{}).label(r, width, false, 0)))) + id
		}
		rendered = append(rendered, RowID(rows[i])+"\t"+line)
	}
	return rendered
}

// search is _ccm_ui_search: fzf when present, else the numbered list.
func (t uiTheme) search(prompt string, rows []string) (string, int) {
	if len(rows) == 0 {
		uiErr(t, "no available choices")
		return "", 1
	}
	fzf, ferr := exec.LookPath("fzf")
	if os.Getenv("TERM") != "dumb" && ferr == nil {
		return t.searchFZF(fzf, prompt, rows)
	}
	if isTTY(0) {
		return numberedPicker{theme: t}.numbered(prompt, rows, "labels")
	}
	// Neither stdin nor /dev/tty answers this call, and there is no fzf that
	// could answer without one (or a dumb terminal that forbids it).
	t.refuseNoTerminal(rows, false)
	// rc 2, not a cancel: no picker ran, so the caller needs the direct
	// command, not a Cancelled line.
	return "", 2
}

func (t uiTheme) searchFZF(fzf, prompt string, rows []string) (string, int) {
	// A list longer than its window must be reachable end to end and say
	// that rows are hidden: --cycle wraps the ends together, and a new
	// enough fzf adds the scrollbar and the Home/End jump. Its window also
	// grows to the list itself, so a list that fits the terminal is never
	// cut at all (#278).
	lines, columns := TermSize()
	rendered := t.searchRows(rows, columns)
	theme := []string{"--color", fzfTheme}
	if os.Getenv("NO_COLOR") != "" {
		theme = []string{"--no-color"}
	}
	args := fzfArgs(fzfVersion(fzf), len(rows), lines, prompt, theme)
	cmd := exec.Command(fzf, args...)
	cmd.Env = append(os.Environ(), "FZF_DEFAULT_OPTS=", "FZF_DEFAULT_OPTS_FILE=")
	cmd.Stdin = strings.NewReader(strings.Join(rendered, "\n") + "\n")
	if !pickerHasTerminal() {
		// No terminal answers this call (GH-725): a script, a pipe or a CI
		// job. Real fzf would draw nowhere and wait for keys no script can
		// send, so it is not launched at all, and an answer produced
		// without a terminal is not a person's choice — none is taken.
		// The missing terminal is named instead, with the rows and the
		// direct command; "Cancelled" must never stand in for a hang.
		t.refuseNoTerminal(rows, true)
		return "", 2
	}
	// A terminal answers this call — stdin's own or the controlling one —
	// so the person's picker runs exactly as ever, bound by no clock: a
	// key may take as long as the hand reading the list.
	cmd.Stderr = os.Stderr
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		t.cancelled()
		if ttyGone(os.Stdin) {
			return "", InputEnded
		}
		return "", 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	err, ended := waitForFZF(cmd, done, sigs, ticker.C)
	choice := strings.TrimRight(outBuf.String(), "\n")
	if ended || err != nil || choice == "" {
		t.cancelled()
		if ended || ttyGone(os.Stdin) {
			return "", InputEnded
		}
		return "", 1
	}
	if i := strings.IndexByte(choice, '\n'); i >= 0 {
		choice = choice[:i]
	}
	value := RowID(choice)
	for _, r := range rows {
		if RowID(r) == value {
			// The receipt names the row's own label, not the line fzf
			// printed back — that one carries the description again, and
			// it is the picker's job to have shown it (#361).
			t.receipt(prompt, RowID(visible(r, "labels")))
			return value, 0
		}
	}
	uiErr(t, "invalid selection")
	return "", 1
}

func waitForFZF(cmd *exec.Cmd, done <-chan error, sigs <-chan os.Signal, tick <-chan time.Time) (err error, ended bool) {
waitFZF:
	for {
		select {
		case err = <-done:
			break waitFZF
		case <-sigs:
		case <-tick:
			if !ttyGone(os.Stdin) {
				continue
			}
		}
		ended = true
		_ = cmd.Process.Kill()
		<-done
		break
	}
	// The child may report SIGHUP before the parent sees it.
	select {
	case <-sigs:
		ended = true
	default:
	}
	var ee *exec.ExitError
	if !ended && errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			ended = ws.Signaled() && ws.Signal() == syscall.SIGHUP
		}
	}
	return err, ended
}

// publicRows is what a list becomes when it is printed for someone who cannot
// pick: the bare ID of each row, one per line. The rows' other columns — the
// label, the kind, the endpoint — are the menu's own rendering, and a listing
// that carried them read as a dump of internal format above the line saying
// what to pass (#840, GH-971). The @-prefixed records (@keep, @custom) go
// entirely: they are bookkeeping, never values a direct command takes (#840).
func publicRows(rows []string) []string {
	var out []string
	for _, r := range rows {
		if id := RowID(r); !strings.HasPrefix(id, "@") {
			out = append(out, id)
		}
	}
	return out
}

// refuseNoTerminal prints what there was to choose from and then the named
// cause, so every no-terminal refusal reads the same and ends on the one line
// to act on — a help line with a listing under it reads as an unfinished
// sentence (#840). fzfNamed tells a caller who already has fzf that what is
// missing is the terminal it cannot reach — naming the tool would send them
// after what they hold (#725). The menus' @-records stay out of the listing:
// they are bookkeeping, not values the direct command takes (#840).
func (t uiTheme) refuseNoTerminal(rows []string, fzfNamed bool) {
	if rows := publicRows(rows); len(rows) > 0 {
		fmt.Fprintln(os.Stderr, strings.Join(rows, "\n"))
	}
	if fzfNamed {
		uiErr(t, "selection needs a terminal; pass the value directly")
	} else {
		uiErr(t, "selection needs a terminal or fzf; pass the value directly")
	}
}

// Input is ccm_ui_input: one line, hidden when secret. rc 0 answered, rc 1
// cancelled, InputEnded when a terminal's input ended, 128+n signal; a pipe
// that runs out answers rc 1, the cancel every piped prompt reports.
func Input(prompt string, secret bool) (string, int) {
	return InputShown(prompt, secret, nil)
}

// InputShown asks one question and returns exactly what was typed; shown,
// when set, is how the answered question names that answer on the line it
// leaves behind. The endpoint questions pass the masking rule every endpoint
// line already uses: the erased typing took the password off the screen, so
// the receipt must not put it back (GH-1038). A secret echoes nothing and
// leaves no answer line, so shown belongs to visible answers only.
func InputShown(prompt string, secret bool, shown func(string) string) (string, int) {
	t := themeFor(2)
	w := os.Stderr
	if !isTTY(0) {
		fmt.Fprint(w, prompt)
		line, ok := readLine(os.Stdin)
		if secret {
			fmt.Fprintln(w)
		}
		if !ok && line == "" {
			// A stdin that ended leaves the prompt one whole line, never a
			// half line welded to whatever prints next (GH-971). A secret
			// prompt already closed itself above.
			if !secret {
				fmt.Fprintln(w)
			}
			return "", 1
		}
		return line, 0
	}
	// Signals and raw mode before the prompt: a key typed the moment it shows
	// must not reach a cooked terminal or kill the process unrestored.
	sigs, stop := watchInputSignals()
	defer stop()
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", 1
	}
	_, columns := TermSize()
	fold := isTTY(2) && os.Getenv("TERM") != "dumb"
	t.paintPrompt(prompt, "Enter Submit · Esc Cancel", columns, fold, nil)
	value, rc := readKeyLine(readKeys(), sigs, secret, w)
	restore()
	fmt.Fprintln(w)
	if fold {
		// An answered question leaves one line, like an answered picker: the
		// question with its answer — or without it, when the answer is secret
		// or empty. The hint and the typed line fold away (#361). A secret
		// echoed nothing, so its answer line is the ❯ alone.
		echoed := ""
		if !secret {
			echoed = value
		}
		EraseLines(2 + typedLines(Cells(echoed), columns))
	}
	if rc != 0 {
		t.cancelled()
		return "", rc
	}
	if fold {
		switch {
		case secret || value == "":
			fmt.Fprintln(w, t.heading(prompt, columns))
		case shown != nil:
			t.receipt(prompt, shown(value))
		default:
			t.receipt(prompt, value)
		}
	}
	return value, 0
}

// readLine reads one line byte by byte, so nothing after it is consumed.
func readLine(f *os.File) (string, bool) {
	var b []byte
	c := make([]byte, 1)
	for {
		n, err := f.Read(c)
		if n == 0 || err != nil {
			return string(b), false
		}
		if c[0] == '\n' {
			return string(b), true
		}
		b = append(b, c[0])
	}
}

// readKeyLine is _ccm_ui_readline: Esc cancels at once, ^U/^W/DEL edit. A
// cancel still returns what was typed, so the caller can erase the echoed
// line; callers ignore the value when rc is not 0.
func readKeyLine(k *keys, sigs <-chan os.Signal, secret bool, w *os.File) (string, int) {
	var value []byte
	for {
		c, s, ok := k.next(0, sigs, nil)
		switch {
		case s != nil:
			return string(value), sigRC(s)
		case !ok:
			return string(value), InputEnded
		}
		switch c {
		case '\r', '\n':
			return string(value), 0
		case 3:
			return string(value), 130
		case 4:
			return string(value), 1
		case 27:
			if rc := drainEscapeSeq(k, sigs); rc != 0 {
				return string(value), rc
			}
		default:
			before := value
			value = editKeyLine(value, c)
			if !secret {
				echoEdit(w, before, value)
			}
		}
	}
}

func drainEscapeSeq(k *keys, sigs <-chan os.Signal) int {
	if rc := k.escape(sigs); rc != 0 {
		return rc
	}
	for {
		tail, done, sig := k.seqTail(sigs)
		if sig != nil {
			return sigRC(sig)
		}
		if done || len(tail) < 16 {
			if !done && k.gone() {
				return InputEnded
			}
			return 0
		}
	}
}

func watchInputSignals() (chan os.Signal, func()) {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	return sigs, func() { signal.Stop(sigs) }
}

func (t uiTheme) paintPrompt(prompt, hint string, columns int, fold bool, input []byte) int {
	if !fold {
		line := prompt + " (" + hint + ") "
		fmt.Fprint(os.Stderr, line)
		return Cells(line)/columns + 1
	}
	fmt.Fprint(os.Stderr, t.heading(prompt, columns)+"\n"+t.hintLine(hint, columns)+"\n"+t.focus+"❯"+t.reset+" "+string(input))
	return 2 + typedLines(Cells(string(input)), columns)
}

func editKeyLine(value []byte, key int) []byte {
	switch {
	case key == 127 || key == 8:
		_, n := utf8.DecodeLastRune(value)
		return value[:len(value)-n]
	case key == 21:
		return nil
	case key == 23:
		rest := bytes.TrimRight(value, " \t")
		return rest[:bytes.LastIndexAny(rest, " \t")+1]
	case key >= 32:
		return append(value, byte(key))
	}
	return value
}

func echoEdit(w *os.File, before, after []byte) {
	if len(after) > len(before) {
		w.Write(after[len(before):])
	} else if len(after) < len(before) {
		fmt.Fprint(w, strings.Repeat("\b \b", Cells(string(before[len(after):]))))
	}
}

// Confirm is ccm_ui_confirm: 0 yes, 1 no, 2 cancelled; defaults to No.
func Confirm(prompt string) int {
	var answer string
	if isTTY(0) && isTTY(2) && os.Getenv("TERM") != "dumb" {
		a, rc := Select("native", prompt, "n\tNo\ny\tYes", "", nil)
		if rc != 0 {
			return 2
		}
		answer = a
	} else {
		a, rc := Input(prompt+" [y/N] ", false)
		if rc != 0 {
			return 2
		}
		answer = a
	}
	if a := strings.ToLower(answer); a == "y" || a == "yes" {
		return 0
	}
	return 1
}
