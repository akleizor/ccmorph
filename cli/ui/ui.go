package ui

import (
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
	"unicode"

	"github.com/akleizor/ccmorph/util/proc"
)

func RGB(hex string) string {
	n, _ := strconv.ParseUint(hex, 16, 24)
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", n>>16, n>>8&255, n&255)
}

type uiTheme struct{ accent, bold, focus, gray, red, reset string }

func theme() uiTheme {
	if !isTTY(int(os.Stderr.Fd())) || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return uiTheme{}
	}
	return uiTheme{RGB("d77757"), "\x1b[1m", RGB("b1b9f9"), RGB("999999"), RGB("ff6b80"), "\x1b[0m"}
}
func (t uiTheme) heading(s string) string { return "  " + t.accent + t.bold + scrub(s) + t.reset }
func (t uiTheme) dim(s string) string     { return t.gray + s + t.reset }
func (t uiTheme) receipt(title, value string) {
	_, w := TermSize()
	title, value = strings.TrimRight(title, " "), scrub(value)
	if Cells(title)+Cells(value)+5 > w && Cells(value)+2 <= w {
		fmt.Fprintln(os.Stderr, t.heading(Fit(title, w-2))+"\n› "+value)
		return
	}
	fmt.Fprintln(os.Stderr, t.heading(Fit(title, w-2))+" › "+value)
}
func Error(msg string) { t := theme(); fmt.Fprintln(os.Stderr, t.red+"ccmorph:"+t.reset+" "+msg) }
func cancelled()       { fmt.Fprintln(os.Stderr, "  "+theme().dim("Cancelled")) }

var ansi = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)

func scrub(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.ReplaceAllString(s, ""))
}
func runeCells(r rune) int {
	switch {
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r), unicode.Is(unicode.Cf, r), unicode.IsControl(r):
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}
func Cells(s string) (n int) {
	for _, r := range ansi.ReplaceAllString(s, "") {
		n += runeCells(r)
	}
	return n
}
func Fit(s string, w int) string {
	s = scrub(s)
	if w < 1 {
		return ""
	}
	if Cells(s) <= w {
		return s
	}
	for i, r := range s {
		w -= runeCells(r)
		if w <= 0 {
			if j := strings.LastIndexByte(s[:i], ' '); j > 0 {
				return strings.TrimRight(s[:j], " ") + " …"
			}
			return s[:i] + "…"
		}
	}
	return s
}
func RowID(row string) string { id, _, _ := strings.Cut(row, "\t"); return id }
func SplitRows(rows string) (out []string) {
	for _, r := range strings.Split(rows, "\n") {
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}
func TermSize() (int, int) {
	h, w := WindowSize(int(os.Stderr.Fd()))
	if !isTTY(int(os.Stderr.Fd())) {
		return 24, 32767
	}
	if h < 1 {
		h = 24
	}
	if w < 1 {
		w = 80
	}
	return h, w
}
func EraseLines(n int) {
	if n > 0 {
		fmt.Fprintf(os.Stderr, "\x1b[%dA\r\x1b[J", n)
	}
}

type row struct{ id, label, detail string }

func parse(rows, display string) (out []row) {
	for _, s := range SplitRows(rows) {
		id, fields, ok := strings.Cut(s, "\t")
		if !ok || display == "all" {
			fields = s
		}
		label, detail, _ := strings.Cut(fields, "\t")
		out = append(out, row{id, scrub(label), scrub(detail)})
	}
	return out
}
func labelWidth(rows []row, room int) (width int) {
	for _, r := range rows {
		width = max(width, Cells(r.label))
	}
	return min(width, max(1, (room-4)/2))
}

// Detail wraps by words so a narrow screen does not hide a login's method or account.
func wrap(s string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		if line != "" && Cells(line)+1+Cells(word) > width {
			lines = append(lines, line)
			line = ""
		}
		line = strings.TrimSpace(line + " " + Fit(word, width))
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func (t uiTheme) printRow(r row, prefix string, width, room, limit int, focused bool) int {
	label := Fit(r.label, room)
	var detail []string
	if r.detail != "" {
		label = Fit(r.label, width)
		detail = wrap(r.detail, room-width-4)
	}
	pad := max(0, width-Cells(label)+4)
	if focused {
		label = t.focus + label + t.reset
	}
	if len(detail) == 0 {
		fmt.Fprintln(os.Stderr, prefix+label)
		return 1
	}
	fmt.Fprintln(os.Stderr, prefix+label+strings.Repeat(" ", pad)+t.dim(detail[0]))
	indent := strings.Repeat(" ", Cells(prefix)+width+4)
	n := min(limit, len(detail))
	for _, line := range detail[1:n] {
		fmt.Fprintln(os.Stderr, indent+t.dim(line))
	}
	return n
}

func List(title, rows, display, footer string) {
	listRows(title, parse(rows, display), footer)
}

func listRows(title string, list []row, footer string) {
	t := theme()
	_, w := TermSize()
	fmt.Fprintln(os.Stderr, t.heading(Fit(title, w-2)))
	room := w - len(strconv.Itoa(len(list))) - 4
	width := labelWidth(list, room)
	for i, r := range list {
		t.printRow(r, fmt.Sprintf("  %*d) ", len(strconv.Itoa(len(list))), i+1), width, room, 32767, false)
	}
	if footer != "" {
		fmt.Fprintln(os.Stderr, t.dim("  "+Fit(footer, w-2)))
	}
}

func Select(mode, title, rows, display string, fzfStep func() string, footer ...string) (string, int) {
	if mode != "native" && mode != "search" && mode != "numbered" {
		Error("unknown UI mode: " + mode)
		return "", 2
	}
	list := parse(rows, display)
	for _, r := range list {
		if r.id == "" || strings.ContainsFunc(r.id, unicode.IsControl) {
			Error("invalid choice ID")
			return "", 2
		}
	}
	if len(list) == 0 {
		Error("no available choices")
		return "", 1
	}
	foot := ""
	if len(footer) > 0 {
		foot = footer[0]
	}
	dumb := os.Getenv("TERM") == "dumb"
	tty := isTTY(int(os.Stdin.Fd()))
	if !tty && ttyGone(os.Stdin) {
		cancelled()
		return "", InputEnded
	}
	t := theme()
	var fzfErr error
	if mode == "search" {
		var bin string
		bin, fzfErr = exec.LookPath("fzf")
		if fzfErr == nil && !dumb && (tty || controllingTTY()) {
			return t.search(bin, title, list)
		}
	}
	if mode != "numbered" && (!tty || mode == "native" && !isTTY(int(os.Stderr.Fd()))) {
		for _, r := range list {
			if !strings.HasPrefix(r.id, "@") {
				fmt.Fprintln(os.Stderr, r.id)
			}
		}
		msg := "selection needs a terminal"
		if mode == "search" && fzfErr != nil {
			msg += " or fzf"
		}
		Error(msg + "; pass the value directly")
		return "", 2
	}
	numbered := mode != "native" || dumb
	if mode != "native" && foot == "" && fzfStep != nil {
		foot = "fzf adds search: " + fzfStep()
	}
	if tty && isTTY(int(os.Stderr.Fd())) {
		return t.pickKeys(title, list, foot, numbered, dumb)
	}
	return lineMenu(title, foot, list, tty)
}

func lineMenu(title, foot string, list []row, tty bool) (string, int) {
	listRows(title, list, foot)
	for {
		s, rc := Input(numberPrompt(len(list)), false)
		if rc != 0 {
			if !tty {
				cancelled()
			}
			return "", rc
		}
		if strings.EqualFold(s, "q") {
			cancelled()
			return "", 1
		}
		matches := match(list, s)
		if len(matches) == 1 {
			return matches[0].id, 0
		}
		if len(matches) > 1 {
			list = matches
		} else {
			fmt.Fprintln(os.Stderr, numberMiss)
		}
	}
}

const numberMiss = "Please choose a number or part of a name."

func numberPrompt(n int) string { return fmt.Sprintf("Select [1-%d]: ", n) }
func match(rows []row, s string) (out []row) {
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= len(rows) && s == strconv.Itoa(n) {
		return rows[n-1 : n]
	}
	for _, r := range rows {
		if s == r.id {
			return []row{r}
		}
	}
	if s != "" {
		for _, r := range rows {
			if strings.Contains(strings.ToLower(r.id+"\t"+r.label), strings.ToLower(s)) {
				out = append(out, r)
			}
		}
	}
	return out
}

func (t uiTheme) pickKeys(title string, rows []row, footer string, numbered, dumb bool) (string, int) {
	sigs, stop := proc.WatchTermSignals()
	defer stop()
	k := readKeys()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	k.winch = winch
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", InputEnded
	}
	defer restore()
	if !dumb {
		fmt.Fprint(os.Stderr, "\x1b[?25l\x1b[?7l")
		defer fmt.Fprint(os.Stderr, "\x1b[?7h\x1b[?25h")
	}
	selected, start, lines := 0, 0, 0
	if numbered {
		selected = -1
	}
	var input, pending []byte
	note := ""
	for {
		if !dumb {
			EraseLines(lines)
		}
		lines, start = t.paint(title, rows, footer, numbered, selected, start, input, note)
		for {
			key, rc := k.next(sigs)
			if rc == 0 && (key == 3 || key == 4 || key == 27 || len(input) == 0 && leaveKey(key)) {
				rc = 1
			}
			if rc != 0 {
				if !dumb {
					EraseLines(lines)
				}
				cancelled()
				return "", rc
			}
			switch key {
			case '\r', '\n':
				matches := match(rows, string(input))
				if len(input) == 0 && selected >= 0 {
					matches = rows[selected : selected+1]
				}
				if len(matches) == 1 {
					if !dumb {
						EraseLines(lines)
						t.receipt(title, matches[0].label)
					}
					return matches[0].id, 0
				}
				note = numberMiss
				if len(matches) > 1 {
					rows, selected, start, note = matches, -1, 0, ""
				}
				input, pending = nil, nil
			case up, down, home, end:
				selected = move(selected, key, len(rows))
				pending = nil
			case resize:
			default:
				if len(input) == 0 && (key == 'j' || key == 'k') {
					pending = append(pending, byte(key))
					if key == 'j' {
						selected = move(selected, down, len(rows))
					} else {
						selected = move(selected, up, len(rows))
					}
					break
				}
				if !numbered || key == unknown {
					continue
				}
				input = edit(append(input, pending...), key)
				pending = nil
				if dumb {
					continue
				}
			}
			break
		}
	}
}
func (t uiTheme) paint(title string, rows []row, footer string, numbered bool, selected, start int, input []byte, note string) (int, int) {
	h, w := TermSize()
	hint := "↑/↓ Move · Home/End Jump · Enter Select · Esc Cancel"
	if Cells(hint) > w-2 {
		hint = "Enter Select · Esc Cancel"
	}
	if numbered {
		hint = "Type to filter · j/k or ↑/↓ Move · Enter Select · q/Esc Cancel"
	}
	if note != "" {
		hint = note
	}
	if numbered {
		hint = hint + "\n  " + strings.TrimSpace(numberPrompt(len(rows))) + " (q to cancel): " + string(input)

	}
	room := max(1, h-4)
	if numbered {
		room = max(1, room-1)
	}
	if footer != "" {
		room = max(1, room-1)
	}
	digits := len(strconv.Itoa(len(rows)))
	rw := w - 2
	if numbered {
		rw -= digits + 2
	}
	width := labelWidth(rows, rw)
	start = visibleStart(rows, start, selected, room, rw-width-4)
	fmt.Fprintln(os.Stderr, t.heading(Fit(title, w-2)))
	last, used := start, 0
	for ; last < len(rows) && used < room; last++ {
		focused := last == selected && len(input) == 0
		prefix := "  "
		if focused {
			prefix = "❯ "
			if !numbered {
				prefix = t.focus + "❯" + t.reset + " "
			}
		}
		if numbered {
			prefix += fmt.Sprintf("%*d) ", digits, last+1)
		}
		used += t.printRow(rows[last], prefix, width, rw, room-used, focused)
	}
	lines := used + 2

	if h > 6 && (start > 0 || last < len(rows)) {
		more := ""
		if start > 0 {
			more = fmt.Sprintf("↑ %d more", start)
		}
		if last < len(rows) {
			more += fmt.Sprintf(" ↓ %d more", len(rows)-last)
		}
		fmt.Fprintln(os.Stderr, t.dim("  "+Fit(strings.TrimSpace(more), w-2)))
		lines++
	} else if last-start < len(rows) {
		hint = fmt.Sprintf("%d/%d · %s", max(0, selected)+1, len(rows), hint)
	}
	if footer != "" {
		fmt.Fprintln(os.Stderr, t.dim("  "+Fit(footer, w-2)))
		lines++
	}
	// The prompt header and its answer fit independently of the help text.
	for _, line := range strings.Split(hint, "\n") {
		fmt.Fprintln(os.Stderr, t.dim("  "+Fit(line, w-2)))
	}
	if numbered {
		lines++
	}
	return lines, start
}

func visibleStart(rows []row, start, selected, room, width int) int {
	if selected < 0 {
		return start
	}
	start = min(start, selected)
	for i := selected - 1; i >= start; i-- {
		room -= max(1, len(wrap(rows[i].detail, width)))
		if room <= 0 {
			return i + 1
		}
	}
	return start
}

func leaveKey(key int) bool { return key == 'q' || key == 'Q' }

func move(i, key, n int) int {
	switch key {
	case up:
		return max(i-1, 0)
	case down:
		return min(i+1, n-1)
	case end:
		return n - 1
	}
	return 0
}

func controllingTTY() bool {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
func (t uiTheme) search(bin, title string, rows []row) (string, int) {
	h, w := TermSize()
	height := min(len(rows)+5, max(1, h-1))
	header := "↑/↓ Move · Type to filter · Enter Select · Esc Cancel"
	if height < len(rows)+5 {
		header = "More rows than fit here: " + header
	}
	color := "--color=prompt:#d77757,pointer:#b1b9f9,header:#999999,hl:#ffc107"
	if os.Getenv("NO_COLOR") != "" {
		color = "--no-color"
	}
	cmd := exec.Command(bin, "--height", strconv.Itoa(height), "--reverse", "--border=rounded", "--prompt", title+"> ", "--ansi", "--with-nth=2..", "--delimiter", "\t", "--pointer=❯", "--cycle", "--no-hscroll", "--header", header, color)
	cmd.Env = append(os.Environ(), "FZF_DEFAULT_OPTS=", "FZF_DEFAULT_OPTS_FILE=")
	var in strings.Builder
	width := labelWidth(rows, w-8)
	for _, r := range rows {
		label := Fit(r.label, width)
		fmt.Fprintf(&in, "%s\t%s", r.id, label)
		if r.detail != "" {
			fmt.Fprint(&in, strings.Repeat(" ", width-Cells(label)+4), t.dim(r.detail))
		}
		if label != r.label {
			fmt.Fprint(&in, strings.Repeat(" ", max(4, w-width-Cells(r.detail))), r.label)
		}
		in.WriteByte('\n')
	}
	cmd.Stdin, cmd.Stderr = strings.NewReader(in.String()), os.Stderr
	sigs, stop := proc.WatchTermSignals()
	defer stop()
	done := make(chan error, 1)
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		cancelled()
		return "", 1
	}
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		rc := InputEnded
		select {
		case err := <-done:
			if err == nil {
				answer := out.String()
				for _, r := range rows {
					if r.id == RowID(strings.SplitN(answer, "\n", 2)[0]) {
						t.receipt(title, r.label)
						return r.id, 0
					}
				}
			}
			cancelled()
			var ee *exec.ExitError
			if ttyGone(os.Stdin) || len(sigs) > 0 {
				return "", InputEnded
			}
			if errors.As(err, &ee) {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGHUP {
					return "", InputEnded
				}
			}
			return "", 1
		case s := <-sigs:
			rc = 128 + int(s.(syscall.Signal))
		case <-tick.C:
			if !ttyGone(os.Stdin) {
				continue
			}
		}
		_ = cmd.Process.Kill()
		<-done
		cancelled()
		return "", rc
	}
}

func Verb(args []string, fzfStep func() string) int {
	a := append(append([]string(nil), args...), "", "", "", "", "")
	var value string
	var rc int
	switch a[0] {
	case "select":
		value, rc = Select(a[1], a[2], a[3], a[4], fzfStep)
	case "numbered":
		value, rc = Select("numbered", a[1], a[2], a[3], fzfStep)
	case "list":
		List(a[1], a[2], a[3], "")
		return 0
	case "input":
		value, rc = Input(a[1], a[2] == "secret")
	case "confirm":
		return Confirm(a[1])
	default:
		return 2
	}
	if rc == 0 {
		fmt.Println(value)
	}
	return rc
}
