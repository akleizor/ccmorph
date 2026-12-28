package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func RGB(hex string) string {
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
	return uiTheme{bold: "\033[1m", dim: "\033[2m", reset: "\033[0m", accent: RGB("d77757"),
		focus: RGB("b1b9f9"), gray: RGB("999999"), red: RGB("ff6b80")}
}

func uiErr(t uiTheme, msg string) { fmt.Fprintf(os.Stderr, "%sccmorph:%s %s\n", t.red, t.reset, msg) }

// Cells counts terminal columns, including wide CJK and zero-width marks.
func Cells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

func runeCells(r rune) int {
	switch {
	case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200d:
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func noCntrl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// Fit is _ccm_ui_fit: cut to width Cells with an ellipsis. The cut lands on a
// whole word when one fits before the width (#369), so a row never ends in
// half a word; a single long word still hard-cuts, and the space before the
// ellipsis stays.
func Fit(s string, width int) string {
	s = noCntrl(s)
	if width < 1 {
		return ""
	}
	n := Cells(s)
	if n <= width {
		return s
	}
	for n >= width {
		r, size := utf8.DecodeLastRuneInString(s)
		n -= runeCells(r)
		s = s[:len(s)-size]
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

func RowID(row string) string {
	if i := strings.IndexByte(row, '\t'); i >= 0 {
		return row[:i]
	}
	return row
}

func labelWidth(rows []string, display string) int {
	w := 0
	for _, r := range rows {
		if c := Cells(noCntrl(RowID(visible(r, display)))); c > w {
			w = c
		}
	}
	return w
}

// columnWidth is a label column's width in a row of room Cells: the widest
// label, unless one outlier would take more than the row's half — the
// description beside it must still Fit, so only the outlier is cut (#385).
func columnWidth(widest, room int) int {
	return min(widest, max(1, (room-uiGap)/2))
}

// typedLines is how many terminal lines an answered prompt's last line
// occupies: "❯ " plus ECHOED Cells, wrapping at COLUMNS. Reaching the last
// column is not a wrap — the next character is — so folding the question
// away erases every line the answer touched (#361).
func typedLines(echoed, columns int) int {
	return (1+echoed)/columns + 1
}

// TermSize is _ccm_ui_size: rows, columns of stderr's terminal.
func TermSize() (int, int) {
	if !isTTY(2) {
		return 24, 32767
	}
	r, c := WindowSize(2)
	if r < 1 {
		r = 24
	}
	if c < 1 {
		c = 80
	}
	return r, c
}

func (t uiTheme) heading(title string, columns int) string {
	return uiMargin + t.accent + t.bold + Fit(title, columns-len(uiMargin)) + t.reset
}

// wrapDetail breaks a row's detail into lines of at most width Cells, at a
// word boundary when one fits, so a narrow menu can show every word instead of
// cutting the method, the side effect or the account away.
func wrapDetail(s string, width int) []string {
	s = noCntrl(s)
	if s == "" {
		return nil
	}
	width = max(1, width)
	var out []string
	for Cells(s) > width {
		end, space, used := 0, -1, 0
		for i, r := range s {
			w := runeCells(r)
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
// Fit before anything is painted.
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
func (t uiTheme) rowLines(row string, labelWidth int, focused bool, rowWidth int, unwrapped ...bool) []string {
	lab, detail, _ := strings.Cut(row, "\t")
	lab = Fit(lab, labelWidth)
	first := lab
	if focused {
		first = t.focus + lab + t.reset
	}
	var chunks []string
	if len(unwrapped) > 0 && unwrapped[0] {
		// fzf needs the full detail to match even beyond its viewport.
		if detail != "" {
			chunks = []string{noCntrl(detail)}
		}
	} else {
		chunks = wrapDetail(detail, rowWidth-labelWidth-uiGap)
	}
	if len(chunks) == 0 {
		return []string{first}
	}
	pad := strings.Repeat(" ", max(0, labelWidth-Cells(lab)+uiGap))
	indent := strings.Repeat(" ", labelWidth+uiGap)
	out := []string{first + pad + t.gray + chunks[0] + t.reset}
	for _, chunk := range chunks[1:] {
		out = append(out, indent+t.gray+chunk+t.reset)
	}
	return out
}

func (t uiTheme) hintLine(text string, columns int) string {
	return uiMargin + t.gray + Fit(text, columns-len(uiMargin)) + t.reset
}

func menuWidths(rows []menuRow, columns, end int, numbered bool) (index, room, width int) {
	room = columns - len(uiMargin)
	if numbered {
		index = len(strconv.Itoa(end))
		room -= index + 2
	}
	for _, r := range rows {
		width = max(width, Cells(noCntrl(RowID(r.text))))
	}
	width = columnWidth(width, room)
	if !numbered {
		width = max(1, width)
	}
	return
}

// menuLayout fits wrapped rows into each mode's chrome. Native can reuse
// its measurements until SIGWINCH; numbered rows can change after Enter.
type menuLayout struct {
	columns, width, budget int
	heights                []int
	cut, edges             bool
}

func (t uiTheme) measureMenu(rows []menuRow, numbered, noted bool) menuLayout {
	height, columns := TermSize()
	if t.footer != "" {
		height--
	}
	_, room, width := menuWidths(rows, columns, len(rows), numbered)
	v := menuLayout{columns: columns, width: width, heights: make([]int, len(rows))}
	total := 0
	for i, r := range rows {
		v.heights[i] = rowHeight(r.text, width, room)
		total += v.heights[i]
	}
	if numbered {
		v.budget, v.cut = numberWindow(total, height, noted)
	} else {
		v.budget = max(1, height-5)
		v.cut = total > v.budget
		v.edges = v.cut && height >= 8
		if v.edges {
			v.budget = height - 7
		}
	}
	return v
}

func (v menuLayout) window(anchor int) (start, end int) {
	if !v.cut {
		return 0, len(v.heights)
	}
	start, end, _ = visibleWindow(v.heights, anchor, v.budget)
	return
}

// paintRows writes one shared row body. Numbered lists may abbreviate IDs;
// native screens clear each line and cap the number of physical lines drawn.
func (t uiTheme) paintRows(w io.Writer, title string, rows []menuRow, columns, start, selected, limit, nativeWidth int, numbered, abbreviate bool, upper func(io.Writer)) int {
	index, room, width := menuWidths(rows, columns, start+len(rows), numbered)
	if !numbered {
		width = nativeWidth
	}
	clear := ""
	if !numbered {
		clear = "\033[2K"
	}
	fmt.Fprint(w, clear+t.heading(title, columns)+"\n"+clear+"\n")
	if upper != nil {
		upper(w)
	}
	var forms []string
	if abbreviate {
		forms = make([]string, len(rows))
		for i, r := range rows {
			forms[i] = r.text
		}
		forms, width = idColumn(forms, "all", width)
	}
	indent := strings.Repeat(" ", columns-room)
	printed := 0
	for i, r := range rows {
		focused := start+i == selected
		prefix := uiMargin
		if focused {
			prefix = "❯ "
			if !numbered {
				prefix = t.focus + "❯" + t.reset + " "
			}
		}
		if numbered {
			prefix += fmt.Sprintf("%*d) ", index, start+i+1)
		}
		text := r.text
		if abbreviate {
			text = forms[i]
		}
		for _, line := range t.rowLines(text, width, focused, room) {
			if !numbered && printed >= limit {
				return 2 + printed
			}
			fmt.Fprint(w, clear+prefix+line+"\n")
			prefix = indent
			printed++
		}
	}
	return 2 + printed
}

func (t uiTheme) paintMenu(title string, m *menuState, v menuLayout, dumb bool) (lines, promptLines int) {
	columns := v.columns
	anchor := m.sel
	if anchor < 0 {
		anchor = m.start
	}
	start, end := v.window(anchor)
	m.start = start
	if m.numbered {
		selected := m.sel
		if len(m.input) > 0 {
			selected = -1
		}
		lines = t.paintRows(os.Stderr, title, m.rows[start:end], columns, start, selected, 0, 0, true, false, nil)
		mode := numberFold
		if dumb {
			mode = numberDumb
		}
		lines += t.numberChrome(columns, start, len(m.rows)-end, v.cut, mode, m.note, true)
		return lines, t.paintPrompt(numberPrompt(len(m.rows)), numberKeysHint, columns, !dumb, m.input)
	}
	var w bytes.Buffer
	var upper func(io.Writer)
	if v.edges {
		upper = func(w io.Writer) { fmt.Fprintln(w, t.moreLine("↑", start)) }
	}
	// Native measures labels over all rows, not just those in the viewport.
	lines = t.paintRows(&w, title, m.rows[start:end], columns, start, m.sel, v.budget, v.width, false, false, upper)
	if v.edges {
		fmt.Fprintln(&w, t.moreLine("↓", len(m.rows)-end))
		lines += 2
	}
	if t.footer != "" {
		fmt.Fprintln(&w, "\033[2K"+t.footLine(columns))
		lines++
	}
	foot := "↑/↓ Move · Home/End Jump · Enter Select · Esc Cancel"
	if v.cut && !v.edges {
		foot = fmt.Sprintf("%d/%d · %s", m.sel+1, len(m.rows), foot)
	}
	fmt.Fprint(&w, "\033[2K\n\033[2K"+uiMargin+t.gray+foot+t.reset+"\n")
	os.Stderr.Write(w.Bytes())
	return lines + 2, 0
}

func SplitRows(rows string) []string {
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

// EraseLines folds away the last n printed lines: cursor up n, column 0, erase
// to the end of the screen. A screen that scrolled past its top erases from
// the top, so the fold still ends one line.
func EraseLines(n int) {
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
	return uiMargin + t.gray + Fit(t.footer, columns-len(uiMargin)) + t.reset
}
