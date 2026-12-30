package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/util/proc"
)

// The terminal UI that lib/ccmorph-ui.zsh was: ROWS are ID<TAB>label[<TAB>description];
// `all` shows the ID as the label. Menus paint on stderr; only IDs go to stdout.

const uiMargin = "  "
const uiGap = 4

type uiTheme struct {
	bold, reset, accent, focus, gray, red string
	// footer is the one non-row line this invocation's picker prints under its
	// rows, when the caller asked for one. It lives on the invocation's theme,
	// never in a global renderer, so no other picker inherits it.
	footer  string
	fzfStep func() string
}

// InputEnded is the status Select and Input answer when the input itself
// ended — the terminal closed or its read failed — not when a person left with
// Esc, q or ^C. Every other status is unchanged, so a caller that only asks
// "was there an answer" treats it as the cancel it used to be; a wizard that
// names the cause reads it apart from a deliberate leave (#1030).
const InputEnded = 3

// ttyGone distinguishes a hung-up terminal from an idle terminal or a stream
// that was never a terminal. Linux reports EIO after a PTY master closes;
// Darwin still answers termios, so poll must detect its hangup (#1654).
func ttyGone(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fd := int(f.Fd())
	for {
		_, err := ioctlTermios(fd)
		switch {
		case err == nil:
			return pollHangup(fd)
		case errors.Is(err, syscall.EINTR):
			continue
		default:
			// ENOTTY, ENODEV and other non-terminal refusals are not hangups.
			return errors.Is(err, syscall.EIO)
		}
	}
}

// gone is ttyGone for this key reader's own stream.
func (k *keys) gone() bool { return ttyGone(k.in) }

// Select is ccm_ui_select: the chosen ID, or rc 1 cancelled, 2 invalid or no
// terminal to pick with, InputEnded when the terminal's input ended, 128+n
// signal. An optional footer is the one non-row line a menu prints under its
// rows; existing callers omit it and get none.
func Select(mode, title, rows, display string, fzfStep func() string, footer ...string) (string, int) {
	if display == "" {
		display = "labels"
	}
	t := stderrTheme()
	t.fzfStep = fzfStep
	if len(footer) > 0 {
		t.footer = footer[0]
	}
	list := SplitRows(rows)
	for _, r := range list {
		id := RowID(r)
		if id == "" || strings.IndexFunc(id, unicode.IsControl) >= 0 {
			uiErr(t, "invalid choice ID")
			return "", 2
		}
	}
	switch mode {
	case "native":
		return t.native(title, list, display)
	case "search":
		if display == "all" {
			for i, r := range list {
				list[i] = RowID(r) + "\t" + r
			}
		}
		return t.search(title, list)
	}
	uiErr(t, "unknown UI mode: "+mode)
	return "", 2
}

// list is ccm_ui_list: the numbered rows, painted on stderr. It returns the
// lines it printed, the count a fold over it erases.
func (t uiTheme) list(prompt string, rows []string, display string) int {
	_, columns := TermSize()
	return t.paintRows(os.Stderr, prompt, parseMenuRows(rows, display), columns, 0, -1, 0, 0, true, true, nil)
}

// rawTTY puts the terminal in -echo -icanon -isig min 0 time 1 (reads return within 0.1s) and returns its restore.
func rawTTY(f *os.File) (func(), error) {
	old, err := ioctlTermios(int(f.Fd()))
	if err != nil {
		return nil, err
	}
	raw := old
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 0, 1
	if err := setTermios(int(f.Fd()), &raw); err != nil {
		return nil, err
	}
	return func() { setTermios(int(f.Fd()), &old) }, nil
}

// keys reads the raw terminal on stdin synchronously: rawTTY's VTIME makes
// each read return within 0.1s, so signals and resizes are seen between reads
// and no reader is left behind to take a key meant for fzf or the next prompt.
// in is the terminal; a test hands it a reader of its own.
type keys struct{ in io.Reader }

func readKeys() *keys { return &keys{in: os.Stdin} }

const (
	keyResize = -2 - iota
	keyUp
	keyDown
	keyHome
	keyEnd
	keyUnknown
)

// ttyIdleWindow is rawTTY's VTIME: a zero-length read that waited out this
// window is the terminal's idle tick, and one that came back at once is the
// stream ending. Go reports both as io.EOF, so the wait is what tells them
// apart when there is no termios to ask (#1030, #1042). A test shortens it;
// nothing else does.
var ttyIdleWindow = 100 * time.Millisecond

// next waits for one key; timeout 0 waits forever. ok false is the input
// ending (EOF or a closed terminal), another read error, or a timeout; a
// resize answers keyResize.
func (k *keys) next(timeout time.Duration, stop, winch <-chan os.Signal) (int, os.Signal, bool) {
	start := time.Now()
	b := make([]byte, 1)
	for {
		select {
		case s := <-stop:
			return 0, s, false
		case <-winch:
			return keyResize, nil, true
		default:
		}
		readStart := time.Now()
		n, err := k.in.Read(b)
		if n == 1 {
			return int(b[0]), nil, true
		}
		if err != nil && err != io.EOF {
			// A non-EOF terminal error — EIO from a pty whose other end
			// closed, say — is the input ending at once, whatever the time
			// spent or a byte waiting behind it (#1611, refusal C4).
			return 0, nil, false
		}
		if err == io.EOF && (k.gone() || time.Since(readStart) < ttyIdleWindow/2) {
			// A terminal that hung up, or a zero-length read that came back
			// before the VTIME window, is not an idle tick: either way the input
			// ended. An idle terminal keeps waiting (#1030, #1042).
			return 0, nil, false
		}
		if timeout > 0 && time.Since(start) >= timeout {
			return 0, nil, false
		}
	}
}

func sigRC(s os.Signal) int {
	switch s {
	case syscall.SIGINT:
		return 130
	case syscall.SIGTERM:
		return 143
	case syscall.SIGHUP:
		return 129
	}
	return 1
}

// seqTail reads the rest of an escape sequence whose [ or O introducer was
// just consumed: the bytes through its final one. Xterm's arrows, Home and
// End end in a letter; the Home and End tmux, screen and rxvt send end in
// digits and ~ (#388). done false is a sequence that never finished inside
// Esc's own 80ms window — an empty tail is then the leave a bare Esc asks.
// A termination signal answers s: the sequence's reader hands it back, so
// the menu ends with the signal's own exit status instead of waiting out a
// key its sender already interrupted.
func (k *keys) seqTail(stop <-chan os.Signal) (tail string, done bool, s os.Signal) {
	var b []byte
	for len(b) < 16 {
		n, sig, ok := k.next(80*time.Millisecond, stop, nil)
		if !ok {
			return string(b), false, sig
		}
		b = append(b, byte(n))
		if n == '~' || unicode.IsLetter(rune(n)) {
			return string(b), true, nil
		}
	}
	return string(b), false, nil
}

// native shows an inline terminal menu navigated with the up and down arrow
// keys.
func (t uiTheme) native(prompt string, rows []string, display string) (string, int) {
	if len(rows) == 0 {
		uiErr(t, "no available choices")
		return "", 1
	}
	if !isTTY(0) || !isTTY(2) {
		t.refuseNoTerminal(rows, true)
		return "", 2
	}
	if os.Getenv("TERM") == "dumb" {
		return numberedPicker{theme: t}.numbered(prompt, rows, display)
	}
	value, rc, ok := t.pickKeys(prompt, parseMenuRows(rows, display), false, false)
	if !ok {
		return "", 1
	}
	return value, rc
}

// menuRow keeps the returned ID separate from the text the picker shows.
type menuRow struct{ raw, id, text string }

func parseMenuRows(rows []string, display string) []menuRow {
	out := make([]menuRow, len(rows))
	for i, r := range rows {
		out[i] = menuRow{r, RowID(r), visible(r, display)}
	}
	return out
}

type menuState struct {
	rows           []menuRow
	numbered       bool
	sel, start     int
	note           string
	input, pending []byte
}

// step reduces a decoded key to a selection, repaint, or an inline edit.
// A j/k run moves the pointer until another printable key makes it a name.
func (m *menuState) step(key int) (row menuRow, done, repaint bool, rc int) {
	if key == keyResize {
		return row, false, true, 0
	}
	run := m.pending
	m.pending = nil
	switch key {
	case '\n', '\r':
		row, done = m.submit(string(m.input))
		m.input = nil
		return row, done, !done, 0
	case 3:
		if !m.numbered {
			return row, true, false, 130
		}
		return row, true, false, 1
	case 4, 27:
		return row, true, false, 1
	}
	if len(m.input) == 0 {
		if m.numbered {
			switch key {
			case 'q', 'Q':
				return row, true, false, 1
			case 'j', 'k':
				m.pending = append(run, byte(key))
				if key == 'j' {
					key = keyDown
				} else {
					key = keyUp
				}
			}
		}
		if m.move(key) {
			return row, false, true, 0
		}
	}
	if !m.numbered {
		return row, false, true, 0
	}
	return row, false, m.edit(key, run), 0
}

func (m *menuState) move(key int) bool {
	switch key {
	case keyUp:
		m.sel = max(m.sel-1, 0)
	case keyDown:
		m.sel = min(m.sel+1, len(m.rows)-1)
	case keyHome:
		m.sel = 0
	case keyEnd:
		m.sel = len(m.rows) - 1
	}
	return key <= keyUp && key >= keyEnd
}

func (m *menuState) edit(key int, run []byte) bool {
	before := len(m.input)
	if key >= 32 && key != 127 && before == 0 && len(run) > 0 {
		m.input = append(run, byte(key))
		return true
	}
	m.input = editKeyLine(m.input, key)
	repaint := (before == 0) != (len(m.input) == 0) || key == 21 || key == 23
	return m.sel >= 0 && repaint
}

// escape consumes the introducer shared by menus and the line editor. A
// partial CSI on an open terminal is distinct from a bare Escape.
func (k *keys) escape(stop <-chan os.Signal) int {
	n, s, ok := k.next(80*time.Millisecond, stop, nil)
	switch {
	case s != nil:
		return sigRC(s)
	case !ok && k.gone():
		return InputEnded
	case !ok || n != '[' && n != 'O':
		return 1
	}
	return 0
}

func (k *keys) menuKey(stop, winch <-chan os.Signal) (int, int) {
	key, s, ok := k.next(0, stop, winch)
	if s != nil {
		return 0, sigRC(s)
	}
	if !ok {
		return 0, InputEnded
	}
	if key != 27 {
		return key, 0
	}
	if rc := k.escape(stop); rc != 0 {
		if rc == 1 {
			return 27, 0
		}
		return 0, rc
	}
	tail, done, sig := k.seqTail(stop)
	if sig != nil {
		return 0, sigRC(sig)
	}
	if !done && tail == "" {
		if k.gone() {
			return 0, InputEnded
		}
		return 27, 0
	}
	switch tail {
	case "A":
		return keyUp, 0
	case "B":
		return keyDown, 0
	case "H", "1~", "7~":
		return keyHome, 0
	case "F", "4~", "8~":
		return keyEnd, 0
	}
	return keyUnknown, 0
}

func (t uiTheme) pickKeys(prompt string, rows []menuRow, numbered, dumb bool) (string, int, bool) {
	sigs, stop := proc.WatchTermSignals()
	defer stop()
	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", 0, false
	}
	defer func() {
		if restore != nil {
			restore()
		}
	}()
	k := readKeys()
	m := menuState{rows: rows, numbered: numbered}
	if numbered {
		m.sel = -1
	} else {
		fmt.Fprint(os.Stderr, "\033[?25l\033[?7l")
	}
	picked, rc, lines, promptLines := t.runKeyMenu(prompt, &m, k, sigs, winch, dumb)
	if !numbered {
		restore()
		restore = nil
		EraseLines(lines)
		fmt.Fprint(os.Stderr, t.reset+"\033[?7h\033[?25h")
	} else {
		fmt.Fprintln(os.Stderr)
		if !dumb {
			EraseLines(lines + promptLines)
		}
	}
	if rc != 0 {
		if rc == 1 || rc == InputEnded {
			t.cancelled()
		}
		return "", rc, true
	}
	if !dumb {
		t.receipt(prompt, RowID(picked.text))
	}
	return picked.id, 0, true
}

func (t uiTheme) runKeyMenu(prompt string, m *menuState, k *keys, sigs, winch <-chan os.Signal, dumb bool) (picked menuRow, rc, lines, promptLines int) {
	hasFooter := t.footer != ""
	v := measureMenu(m.rows, m.numbered, false, hasFooter)
	repaint := true
	for {
		if repaint {
			v = prepareMenuRepaint(m, v, dumb, hasFooter, lines, promptLines)
			lines, promptLines = t.paintMenu(prompt, m, v, dumb)
		}
		before := m.input
		key, status := k.menuKey(sigs, winch)
		if status != 0 {
			return menuRow{}, keyMenuStatus(status, m.numbered), lines, promptLines
		}
		if key == keyResize && !m.numbered {
			v = measureMenu(m.rows, false, false, hasFooter)
		}
		var done bool
		picked, done, repaint, rc = m.step(key)
		if done {
			return picked, rc, lines, promptLines
		}
		if m.numbered && key != '\r' && key != '\n' && (!repaint || len(m.input) < len(before)) {
			echoEdit(os.Stderr, before, m.input)
			if !dumb {
				_, columns := TermSize()
				promptLines = 2 + typedLines(Cells(string(m.input)), columns)
			}
		}
	}
}

func prepareMenuRepaint(m *menuState, v menuLayout, dumb, hasFooter bool, lines, promptLines int) menuLayout {
	if lines <= 0 {
		return v
	}
	if !m.numbered {
		fmt.Fprintf(os.Stderr, "\033[%dA\r", lines)
		return v
	}
	fmt.Fprintln(os.Stderr)
	if !dumb {
		EraseLines(lines + promptLines)
	}
	return measureMenu(m.rows, true, m.note != "", hasFooter)
}

func keyMenuStatus(status int, numbered bool) int {
	if !numbered {
		return status
	}
	switch status {
	case sigRC(syscall.SIGHUP):
		return InputEnded
	case InputEnded:
		return status
	default:
		return 1
	}
}

// moreLine is one edge of a native menu's window: how many rows sit beyond it.
// The line is written even when that side cuts nothing, so the menu keeps one
// shape while it scrolls.
func (t uiTheme) moreLine(arrow string, cut int) string {
	if cut < 1 {
		return "\033[2K"
	}
	return "\033[2K" + uiMargin + t.gray + arrow + " " + strconv.Itoa(cut) + " more" + t.reset
}

// receipt prints the menu title and selected choice to standard error.
func (t uiTheme) receipt(title, choice string) {
	_, columns := TermSize()
	fmt.Fprintln(os.Stderr, t.receiptLine(title, choice, columns))
}

// receiptTitleFloor is the least of the question a one-line receipt keeps: an
// answer that would squeeze its question below this wraps beneath the whole
// question instead (#361).
const receiptTitleFloor = 12

// receiptLine is the one line a picker leaves behind: Title › choice, fitted
// to COLUMNS. The choice is what the person picked, so it is never cut — the
// question yields space first, down to receiptTitleFloor. An answer that
// cannot share the line even then keeps its question whole: a choice that fits
// a line of its own breaks onto it, a longer one wraps beneath the question. No
// answer erases the question it answers (#361). A question ends in
// ": " and the receipt adds its own space before ›, so the title's does not
// double it.
func (t uiTheme) receiptLine(title, choice string, columns int) string {
	choice = noCntrl(choice)
	title = strings.TrimRight(title, " ")
	w := columns - Cells(choice) - 3
	if w-len(uiMargin) < receiptTitleFloor {
		if len(uiMargin)+Cells(choice) <= columns {
			// The choice fits a line of its own: the line breaks before it, so
			// no line outgrows the terminal and the choice is still whole.
			return t.heading(title, columns-2) + " " + t.focus + "›" + t.reset + "\n" + uiMargin + t.gray + choice + t.reset
		}
		w = columns
	}
	return t.heading(title, w) + " " + t.focus + "›" + t.reset + " " + t.gray + choice + t.reset
}

// Verb exposes the menus to the tests: select MODE TITLE ROWS [DISPLAY],
// numbered|list TITLE ROWS [DISPLAY], input PROMPT [secret], confirm PROMPT,
// The answer goes to
// stdout, so it is never wired to a real credential prompt.
func Verb(args []string, fzfStep func() string) int {
	a := append(args, "", "", "", "", "")
	answer, rc := "", 0
	switch a[0] {
	case "select":
		answer, rc = Select(a[1], a[2], a[3], a[4], fzfStep)
	case "numbered":
		t := stderrTheme()
		t.fzfStep = fzfStep
		answer, rc = numberedPicker{theme: t}.numbered(a[1], SplitRows(a[2]), a[3])
	case "list":
		stderrTheme().list(a[1], SplitRows(a[2]), a[3])
		return 0
	case "input":
		answer, rc = Input(a[1], a[2] == "secret")
	case "confirm":
		return Confirm(a[1])
	default:
		return 2
	}
	if rc == 0 {
		fmt.Println(answer)
	}
	return rc
}

// isTTY is the terminal probe used by the picker.
var isTTY = func(fd int) bool {
	_, err := ioctlTermios(fd)
	return err == nil
}

// List prints numbered choices and an optional footer without reading input.
func List(title, rows, display, footer string) {
	t := stderrTheme()
	t.footer = footer
	t.list(title, SplitRows(rows), display)
	if footer != "" {
		_, columns := TermSize()
		fmt.Fprintln(os.Stderr, t.hintLine(footer, columns))
	}
}

// Error prints a terminal-themed ccmorph diagnostic.
func Error(msg string) { uiErr(stderrTheme(), msg) }
