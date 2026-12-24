package cli

// Terminal layout and theme rendering: the theme one stream draws with and
// its error line, the cells a string takes (control folding, the row cut
// that lands on a whole word), the row's visible form and ID, the label and
// column widths a menu measures, the lines an answered prompt occupies and
// the terminal size a picker draws into, the wrap a row's detail takes and
// the window a line budget fills, the height and painted lines a row takes,
// and the theme's heading, cancelled and footer renderings with the row
// splitter and the line eraser between them. Moved verbatim from ui.go
// (GH-1728); behavior unchanged.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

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
