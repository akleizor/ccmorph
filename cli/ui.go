package cli

import (
	"bytes"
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
	"unicode/utf8"
)

// The terminal UI that lib/ccmorph-ui.zsh was: ROWS are ID<TAB>label[<TAB>description];
// `all` shows the ID as the label. Menus paint on stderr; only IDs go to stdout.

const uiMargin = "  "
const uiGap = 4

type uiTheme struct {
	bold, dim, reset, accent, focus, gray, red string
	// footer is the one non-row line this invocation's picker prints under its
	// rows, when the caller asked for one. It lives on the invocation's theme,
	// never in a global renderer, so no other picker inherits it.
	footer string
}

func rgb(hex string) string {
	r, _ := strconv.ParseUint(hex[0:2], 16, 8)
	g, _ := strconv.ParseUint(hex[2:4], 16, 8)
	b, _ := strconv.ParseUint(hex[4:6], 16, 8)
	return fmt.Sprintf("\033[38;2;%d;%d;%dm", r, g, b)
}

// themeFor is _ccm_ui_theme for one stream.
func themeFor(fd int) uiTheme {
	if !isTTY(fd) || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return uiTheme{}
	}
	return uiTheme{bold: "\033[1m", dim: "\033[2m", reset: "\033[0m", accent: rgb("d77757"),
		focus: rgb("b1b9f9"), gray: rgb("999999"), red: rgb("ff6b80")}
}

func uiErr(t uiTheme, msg string) { fmt.Fprintf(os.Stderr, "%sccmorph:%s %s\n", t.red, t.reset, msg) }

// cells is the terminal width of s.
// shortcut: wide ranges are CJK/Hangul/fullwidth/emoji only, no full East Asian Width table; add one if a picker misaligns.
func cells(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200d:
		case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
			r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60,
			r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
			n += 2
		default:
			n++
		}
	}
	return n
}

func noCntrl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// fit is _ccm_ui_fit: cut to width cells with an ellipsis. The cut lands on a
// whole word when one fits before the width (#369), so a row never ends in
// half a word; a single long word still hard-cuts, and the space before the
// ellipsis stays.
func fit(s string, width int) string {
	s = noCntrl(s)
	if width < 1 {
		return ""
	}
	if cells(s) <= width {
		return s
	}
	for cells(s) >= width {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	if i := strings.LastIndexByte(s, ' '); i > 0 {
		s = strings.TrimRight(s[:i], " ") + " "
	}
	return s + "…"
}

func visible(row, display string) string {
	if display == "labels" {
		if i := strings.IndexByte(row, '\t'); i >= 0 {
			return row[i+1:]
		}
	}
	return row
}

func rowID(row string) string {
	if i := strings.IndexByte(row, '\t'); i >= 0 {
		return row[:i]
	}
	return row
}

func labelWidth(rows []string, display string) int {
	w := 0
	for _, r := range rows {
		if c := cells(noCntrl(rowID(visible(r, display)))); c > w {
			w = c
		}
	}
	return w
}

// columnWidth is a label column's width in a row of room cells: the widest
// label, unless one outlier would take more than the row's half — the
// description beside it must still fit, so only the outlier is cut (#385).
func columnWidth(widest, room int) int {
	return min(widest, max(1, (room-uiGap)/2))
}

// typedLines is how many terminal lines an answered prompt's last line
// occupies: "❯ " plus ECHOED cells, wrapping at COLUMNS. Reaching the last
// column is not a wrap — the next character is — so folding the question
// away erases every line the answer touched (#361).
func typedLines(echoed, columns int) int {
	return (1+echoed)/columns + 1
}

// termSize is _ccm_ui_size: rows, columns of stderr's terminal.
func termSize() (int, int) {
	if !isTTY(2) {
		return 24, 32767
	}
	r, c := winsize(2)
	if r < 1 {
		r = 24
	}
	if c < 1 {
		c = 80
	}
	return r, c
}

func (t uiTheme) heading(title string, columns int) string {
	return uiMargin + t.accent + t.bold + fit(title, columns-len(uiMargin)) + t.reset
}

// wrapDetail breaks a row's detail into lines of at most width cells, at a
// word boundary when one fits, so a narrow menu can show every word instead of
// cutting the method, the side effect or the account away.
func wrapDetail(s string, width int) []string {
	s = noCntrl(s)
	if s == "" {
		return nil
	}
	width = max(1, width)
	var out []string
	for cells(s) > width {
		end, space, used := 0, -1, 0
		for i, r := range s {
			w := cells(string(r))
			if used+w > width {
				break
			}
			used += w
			end = i + len(string(r))
			if r == ' ' {
				space = i
			}
		}
		if end == 0 {
			// One rune wider than the column: keep it whole on its own line.
			_, size := utf8.DecodeRuneInString(s)
			end = size
		}
		if space > 0 {
			out = append(out, strings.TrimRight(s[:space], " "))
			s = strings.TrimLeft(s[space+1:], " ")
			continue
		}
		out = append(out, s[:end])
		s = s[end:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

// visibleWindow fills a line budget from the selected row outward: the
// selected row stays on screen, rows above it keep the list's place while it
// scrolls, and as many rows below as the budget allows. A row taller than the
// whole budget is shown alone, never cut.
func visibleWindow(heights []int, selected, budget int) (start, end, used int) {
	if len(heights) == 0 {
		return 0, 0, 0
	}
	selected = min(max(selected, 0), len(heights)-1)
	start, end = selected, selected+1
	used = heights[selected]
	for start > 0 && used+heights[start-1] <= budget {
		start--
		used += heights[start]
	}
	for end < len(heights) && used+heights[end] <= budget {
		used += heights[end]
		end++
	}
	if used > budget {
		return selected, selected + 1, heights[selected]
	}
	return start, end, used
}

// rowHeight is rowLines' line count without the styling, read by the window
// fit before anything is painted.
func rowHeight(row string, labelWidth, rowWidth int) int {
	_, detail, has := strings.Cut(row, "\t")
	if !has || detail == "" {
		return 1
	}
	return max(1, len(wrapDetail(detail, rowWidth-labelWidth-uiGap)))
}

// rowLines lays one menu row out as one or more terminal lines: the label
// keeps its column and a detail too wide for the row continues under that
// detail's own column. The first line carries the label; continuation lines
// are indented to it, and every detail chunk keeps its gray. A caller puts
// its pointer or row number in front of the first line and the same number of
// spaces in front of the rest.
func (t uiTheme) rowLines(row string, labelWidth int, focused bool, rowWidth int) []string {
	lab, detail, has := strings.Cut(row, "\t")
	lab = fit(lab, labelWidth)
	first := lab
	if focused {
		first = t.focus + lab + t.reset
	}
	if !has || detail == "" {
		return []string{first}
	}
	pad := strings.Repeat(" ", max(0, labelWidth-cells(lab)+uiGap))
	chunks := wrapDetail(detail, rowWidth-labelWidth-uiGap)
	if len(chunks) == 0 {
		return []string{first}
	}
	indent := strings.Repeat(" ", labelWidth+uiGap)
	out := []string{first + pad + t.gray + chunks[0] + t.reset}
	for _, chunk := range chunks[1:] {
		out = append(out, indent+t.gray+chunk+t.reset)
	}
	return out
}

func splitRows(rows string) []string {
	var out []string
	for _, r := range strings.Split(rows, "\n") {
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}

// cancelled is the one line every picker answers with when the person leaves it
// without choosing, so Esc means the same thing in every command.
func (t uiTheme) cancelled() {
	fmt.Fprintln(os.Stderr, uiMargin+t.gray+"Cancelled"+t.reset)
}

// eraseLines folds away the last n printed lines: cursor up n, column 0, erase
// to the end of the screen. A screen that scrolled past its top erases from
// the top, so the fold still ends one line.
func eraseLines(n int) {
	if n > 0 {
		fmt.Fprintf(os.Stderr, "\033[%dA\r\033[J", n)
	}
}

// footLine is the optional non-row line under a menu's rows, in the same
// margin and gray as the hints around it. It returns "" when this invocation
// carries no footer, so callers never print a blank line in its place.
func (t uiTheme) footLine(columns int) string {
	if t.footer == "" {
		return ""
	}
	return uiMargin + t.gray + fit(t.footer, columns-len(uiMargin)) + t.reset
}

// uiInputEnded is the status uiSelect and uiInput answer when the input itself
// ended — the terminal closed or its read failed — not when a person left with
// Esc, q or ^C. Every other status is unchanged, so a caller that only asks
// "was there an answer" treats it as the cancel it used to be; a wizard that
// names the cause reads it apart from a deliberate leave (#1030).
const uiInputEnded = 3

// ttyGone reports a terminal whose other end has closed. A pty in that state
// answers a read with the same zero length an idle raw read does — Go reports
// either as io.EOF — so the read result cannot say which happened; the
// terminal's own termios can, because a closed one answers no ioctl (EIO) and
// an idle one still does (#1030, #1042). A stream that is no terminal at all
// answers ENOTTY, which says nothing about a terminal closing: tests hand the
// key reader their own stream, and a pipe feeding fzf is not the closed pty.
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
			return false
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.ENOTTY):
			return false
		default:
			return true
		}
	}
}

// gone is ttyGone for this key reader's own stream.
func (k *keys) gone() bool { return ttyGone(k.in) }

// uiSelect is ccm_ui_select: the chosen ID, or rc 1 cancelled, 2 invalid or no
// terminal to pick with, uiInputEnded when the terminal's input ended, 128+n
// signal. An optional footer is the one non-row line a menu prints under its
// rows; existing callers omit it and get none.
func uiSelect(mode, title, rows, display string, footer ...string) (string, int) {
	if display == "" {
		display = "labels"
	}
	t := themeFor(2)
	if len(footer) > 0 {
		t.footer = footer[0]
	}
	list := splitRows(rows)
	for _, r := range list {
		id := rowID(r)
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
				list[i] = rowID(r) + "\t" + r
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
	_, columns := termSize()
	index := len(strconv.Itoa(len(rows)))
	rowWidth := columns - len(uiMargin) - index - 2
	labels, width := idColumn(rows, display, columnWidth(labelWidth(rows, display), rowWidth))
	fmt.Fprintln(os.Stderr, t.heading(prompt, columns))
	fmt.Fprintln(os.Stderr)
	indent := strings.Repeat(" ", len(uiMargin)+index+2)
	printed := 0
	for i, r := range labels {
		lines := t.rowLines(r, width, false, rowWidth)
		fmt.Fprintf(os.Stderr, "%s%*d) %s\n", uiMargin, index, i+1, lines[0])
		printed++
		for _, cont := range lines[1:] {
			fmt.Fprintf(os.Stderr, "%s%s\n", indent, cont)
			printed++
		}
	}
	return 2 + printed // heading, blank, every row line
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

const keyResize = -2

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
			// A terminal that closed answers no ioctl, and a zero-length read
			// that came back before the VTIME window is no idle tick: either
			// way the input ended. An idle one has answered here and the wait
			// goes on (#1030, #1042).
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

// native is _ccm_ui_native: an inline ↑/↓ menu on the terminal.
func (t uiTheme) native(prompt string, rows []string, display string) (string, int) {
	if len(rows) == 0 {
		uiErr(t, "no available choices")
		return "", 1
	}
	if !isTTY(0) || !isTTY(2) {
		// Real values first, and only real values: one bare ID a line, never
		// the menu's row format and never its @-records, so the refusal ends
		// at its help line over a list a person can pass back (#840, GH-971).
		if rows := publicRows(rows); len(rows) > 0 {
			fmt.Fprintln(os.Stderr, strings.Join(rows, "\n"))
		}
		uiErr(t, "selection needs a terminal; pass the value directly")
		// rc 2, not a cancel: no picker ran, so the caller needs the direct
		// command, not a Cancelled line.
		return "", 2
	}
	if os.Getenv("TERM") == "dumb" {
		return t.numbered(prompt, rows, display)
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(sigs)
	defer signal.Stop(winch)
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", 1
	}
	k := readKeys()
	width := labelWidth(rows, display)
	selected, drawn, result, rc := 0, 0, 1, 0
	var heading string
	var height, rowWidth, lw, columns int
	var heights []int
	var hidden, cut bool
	resize := func() {
		r, c := termSize()
		columns = c
		foot := 0
		if t.footer != "" {
			foot = 1 // the one non-row line under the rows
		}
		rowWidth = columns - len(uiMargin)
		// An outlier label takes no more than half the row: the detail beside
		// it carries the method and the side effect, and the widest label must
		// not be the reason a narrow screen drops them (#1210 review).
		lw = max(1, columnWidth(width, rowWidth))
		// A row too wide for its detail column wraps under that column rather
		// than dropping the tail, so the window is measured in the terminal
		// lines the rows actually take.
		heights = heights[:0]
		total := 0
		for _, row := range rows {
			h := rowHeight(visible(row, display), lw, rowWidth)
			heights = append(heights, h)
			total += h
		}
		height = max(1, r-5-foot)
		// Rows the window cuts off are named by an "N more" line at each edge.
		// They come out of the item window, so the menu still fits the terminal.
		// Below eight rows — one more when a footer is owed — there is no room
		// for the edge lines, so the key-controls line carries the position
		// instead (see counted): a cut list never stops silently (#278).
		cut = total > height
		hidden = cut && r >= 8+foot
		if hidden {
			height = max(1, r-7-foot)
		}
		heading = t.heading(prompt, columns)
	}
	resize()
	w := os.Stderr
	fmt.Fprint(w, "\033[?25l\033[?7l")
	func() {
		defer func() {
			restore()
			if drawn > 0 {
				fmt.Fprintf(w, "\033[%dA\r\033[J", drawn)
			}
			fmt.Fprint(w, t.reset+"\033[?7h\033[?25h")
		}()
		for {
			if drawn > 0 {
				fmt.Fprintf(w, "\033[%dA\r", drawn)
			}
			first, last, _ := visibleWindow(heights, selected, height)
			var b bytes.Buffer
			b.WriteString("\033[2K" + heading + "\n\033[2K\n")
			if hidden {
				b.WriteString(t.moreLine("↑", first) + "\n")
			}
			printed := 0
			for i := first; i < last && printed < height; i++ {
				lines := t.rowLines(visible(rows[i], display), lw, i == selected, rowWidth)
				ptr := "  "
				if i == selected {
					ptr = t.focus + "❯" + t.reset + " "
				}
				for j, line := range lines {
					if printed >= height {
						break
					}
					if j == 0 {
						b.WriteString("\033[2K" + ptr + line + "\n")
					} else {
						b.WriteString("\033[2K  " + line + "\n")
					}
					printed++
				}
			}
			if hidden {
				b.WriteString(t.moreLine("↓", len(rows)-last) + "\n")
			}
			// The caller's one footer line sits under the rows and edge hints,
			// above the key controls. Not a row: Enter never takes it.
			if t.footer != "" {
				b.WriteString("\033[2K" + t.footLine(columns) + "\n")
			}
			foot := "↑/↓ Move · Home/End Jump · Enter Select · Esc Cancel"
			if cut && !hidden {
				foot = fmt.Sprintf("%d/%d · %s", selected+1, len(rows), foot)
			}
			b.WriteString("\033[2K\n\033[2K" + uiMargin + t.gray + foot + t.reset + "\n")
			w.Write(b.Bytes())
			drawn = printed + 4
			if hidden {
				drawn += 2
			}
			if t.footer != "" {
				drawn++
			}
			c, s, ok := k.next(0, sigs, winch)
			if c == keyResize {
				resize()
				continue
			}
			if s != nil {
				rc = sigRC(s)
				return
			}
			if !ok {
				// The terminal's input ended: the cancel line stays, and the
				// status carries the result to a wizard that names the cause
				// (#1030).
				result = uiInputEnded
				return
			}
			switch c {
			case '\r', '\n':
				result = 0
				return
			case 3:
				rc = 130
				return
			case 4:
				return
			case 27:
				// A signal read inside the sequence's windows is not part of
				// the key: it ends the menu with its own exit status, the
				// same answer the wait at the top of the loop would give.
				n, s, ok := k.next(80*time.Millisecond, sigs, nil)
				if s != nil {
					rc = sigRC(s)
					return
				}
				if !ok {
					// A bare Esc leaves; a terminal that closed inside the
					// window is the input ending (#1030).
					if k.gone() {
						result = uiInputEnded
					}
					return
				}
				if n != '[' && n != 'O' {
					return
				}
				tail, done, s := k.seqTail(sigs)
				if s != nil {
					rc = sigRC(s)
					return
				}
				if !done && tail == "" {
					// An unfinished sequence on an open terminal is the bare
					// Esc it began as; on a terminal that closed mid-way it is
					// the input ending (#1030).
					if k.gone() {
						result = uiInputEnded
					}
					return
				}
				// ↑/↓ stop at the ends as they always did; Home/End put either
				// end one key away (#278), in every terminal's spelling of
				// them: xterm and application mode end the key with a letter,
				// tmux, screen and rxvt with digits and ~ (#388).
				switch tail {
				case "A":
					selected = max(selected-1, 0)
				case "B":
					selected = min(selected+1, len(rows)-1)
				case "H", "1~", "7~":
					selected = 0
				case "F", "4~", "8~":
					selected = len(rows) - 1
				}
			}
		}
	}()
	if rc != 0 {
		return "", rc
	}
	if result != 0 {
		t.cancelled()
		return "", result
	}
	t.receipt(prompt, rowID(visible(rows[selected], display)))
	return rowID(rows[selected]), 0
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

// receipt is _ccm_ui_receipt: Title › choice.
func (t uiTheme) receipt(title, choice string) {
	_, columns := termSize()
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
	w := columns - cells(choice) - 3
	if w-len(uiMargin) < receiptTitleFloor {
		if len(uiMargin)+cells(choice) <= columns {
			// The choice fits a line of its own: the line breaks before it, so
			// no line outgrows the terminal and the choice is still whole.
			return t.heading(title, columns-2) + " " + t.focus + "›" + t.reset + "\n" + uiMargin + t.gray + choice + t.reset
		}
		w = columns
	}
	return t.heading(title, w) + " " + t.focus + "›" + t.reset + " " + t.gray + choice + t.reset
}

// uiVerb exposes the menus to the tests: select MODE TITLE ROWS [DISPLAY],
// numbered|list TITLE ROWS [DISPLAY], input PROMPT [secret], confirm PROMPT,
// rows|pick SLOT PROFILE, default SLOT PROFILE CURRENT. The answer goes to
// stdout, so it is never wired to a real credential prompt.
func (l *launcher) uiVerb(args []string) int {
	a := append(args, "", "", "", "", "")
	answer, rc := "", 0
	switch a[0] {
	case "select":
		answer, rc = uiSelect(a[1], a[2], a[3], a[4])
	case "numbered":
		answer, rc = themeFor(2).numbered(a[1], splitRows(a[2]), a[3])
	case "list":
		themeFor(2).list(a[1], splitRows(a[2]), a[3])
		return 0
	case "input":
		answer, rc = uiInput(a[1], a[2] == "secret")
	case "confirm":
		return uiConfirm(a[1])
	case "rows", "pick", "default":
		var ok bool
		switch a[0] {
		case "rows":
			answer, ok = l.valueRows(a[1], a[2])
		case "pick":
			answer, ok = l.pickValue(a[1], a[2])
		default:
			f, _ := l.readRaw(a[2])
			answer, _, ok = l.promptDefault(a[1], a[2], a[3], f["type"], f["base_url"], nil)
		}
		if !ok {
			rc = 1
		}
	default:
		return 2
	}
	if rc == 0 {
		fmt.Println(answer)
	}
	return rc
}
