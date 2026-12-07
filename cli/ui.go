package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/util"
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

var fzfTheme = "fg:-1,bg:-1,hl:#b1b9f9,fg+:#b1b9f9,bg+:-1,hl+:#b1b9f9,pointer:#b1b9f9,marker:#b1b9f9,prompt:#d77757,header:#999999,info:#999999,border:#888888"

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

// fitKeysHint is a picker's promise line under its question at the width it
// has. fit cuts from the tail, and the line's tail is the Esc word — the one
// promise telling Back from Cancel, which a person must not have to guess at
// 60 columns (#1245 review). So a tight width drops the line's earlier
// segments first, and only a width that cannot hold the Esc segment alone
// still fits it away.
func fitKeysHint(hint string, width int) string {
	if cells(hint) <= width {
		return hint
	}
	segs := strings.Split(hint, " · ")
	for i := 1; i < len(segs); i++ {
		if t := strings.Join(segs[i:], " · "); cells(t) <= width {
			return t
		}
	}
	return fit(hint, width)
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

// cutIDs is each id as it shows in a column of width cells, the ids that do
// not fit cut so the part that tells them from every other id stays in sight
// (#385), and the column's width. An id that fits stays whole. A cut id is its
// head, one "…" and its tail — each side taken in cells, a CJK rune two — when
// such a cut parts every two ids and keeps every place that tells the cut id
// from another, the ids shown whole included; else it is cut at its
// differences by cutAtDifferences when the places that part the ids fit the
// column; else each id keeps a head and a tail of its own and the characters
// that tell it from another, by cutOneEach, as many repeats of one id need.
// Each cut is only taken when no
// two ids then read alike. The column grows only when none of these fits, to
// the fewest marks cutAtDifferences needs, which parts every two ids by
// construction, even one id and the same id repeated; the ids stay whole only
// when a cut id would read as an id shown whole, which takes an id with an "…"
// of its own: two rows never read alike.
func cutIDs(ids []string, width int) ([]string, int) {
	out := make([]string, len(ids))
	runes := make([][]rune, len(ids))
	var cut []int
	widest := width
	for i, id := range ids {
		out[i] = noCntrl(id)
		runes[i] = []rune(out[i])
		if c := cells(out[i]); c > width {
			cut = append(cut, i)
			widest = max(widest, c)
		}
	}
	if len(cut) == 0 {
		return out, width
	}
	whole := map[string]bool{}
	for i := range ids {
		if cells(out[i]) <= width {
			whole[out[i]] = true
		}
	}
	// parts is whether forms, the cut ids in order, fit w cells and no two
	// different ids then read alike.
	parts := func(forms []string, w int) bool {
		seen := map[string]string{}
		for k, i := range cut {
			if cells(forms[k]) > w || whole[forms[k]] {
				return false
			}
			if id, ok := seen[forms[k]]; ok && id != out[i] {
				return false
			}
			seen[forms[k]] = out[i]
		}
		return true
	}
	cutRunes := make([][]rune, len(cut))
	for k, i := range cut {
		cutRunes[k] = runes[i]
	}
	set := func(forms []string, w int) ([]string, int) {
		for k, i := range cut {
			out[i] = forms[k]
		}
		return out, w
	}
	// own is, for each id, the places where its text tells it from another id,
	// a copy of itself no other id. It is taken over every id, not only the
	// ones cut: beside an id shown whole, a cut id that hid its difference
	// showed nothing that told the two rows apart (#385).
	own := ownPlaces(runes)
	cutOwn := make([][]int, len(cut))
	for k, i := range cut {
		cutOwn[k] = own[i]
	}
	keep := width - 1 // cells the head and the tail take beside the "…"
	// headTail is r with the runes that fit hc cells from its start and tc
	// cells from its end, one "…" between, when that keeps every own place;
	// false when a side is empty or the two overlap. Each side is taken in
	// cells, so a CJK rune costs its two (#385).
	headTail := func(r []rune, own []int, hc, tc int) (string, bool) {
		h, hcells := 0, 0
		for h < len(r) {
			w := cells(string(r[h]))
			if hcells+w > hc {
				break
			}
			hcells += w
			h++
		}
		t, tcells := 0, 0
		for t < len(r) && h+t < len(r) {
			w := cells(string(r[len(r)-1-t]))
			if tcells+w > tc {
				break
			}
			tcells += w
			t++
		}
		if h < 1 || t < 1 || h+t >= len(r) {
			return "", false
		}
		for _, at := range own {
			if at >= h && at < len(r)-t {
				return "", false
			}
		}
		return string(r[:h]) + "…" + string(r[len(r)-t:]), true
	}
	if keep >= 2 {
		half := keep - keep/2
		// The head that reaches past the first difference comes first, then
		// the heads nearest an even split, in cells.
		heads := []int{}
		first := 0
		for _, i := range cut {
			reach := 0
			for j := range ids {
				// A copy of this id is no other id: counting it would put the
				// first difference past the id's own length (#385).
				if j != i && out[j] != out[i] {
					reach = max(reach, min(len(runes[i]), commonPrefix(runes[i], runes[j])+1))
				}
			}
			first = max(first, cells(string(runes[i][:reach])))
		}
		if first > 0 && first < keep {
			heads = append(heads, max(half, first))
		}
		for d := 0; d < keep; d++ {
			for _, h := range []int{half - d, half + d} {
				if h >= 1 && h < keep {
					heads = append(heads, h)
				}
			}
		}
		for _, hc := range heads {
			forms := make([]string, len(cut))
			ok := true
			for k, r := range cutRunes {
				forms[k], ok = headTail(r, cutOwn[k], hc, keep-hc)
				if !ok {
					break
				}
			}
			if ok && parts(forms, width) {
				return set(forms, width)
			}
		}
	}
	diffs, diffsW := cutAtDifferences(cutRunes, cutOwn, width)
	if diffsW <= width && parts(diffs, diffsW) {
		return set(diffs, diffsW)
	}
	if forms := cutOneEach(cutRunes, cutOwn, width); forms != nil && parts(forms, width) {
		return set(forms, width)
	}
	if parts(diffs, diffsW) {
		return set(diffs, diffsW)
	}
	return out, widest
}

// cutOneEach is ids, each wider than width cells, each cut to its head, one
// "…" and its tail, a head and a tail of its own so that no two forms are the
// same, in a column of width cells (#385). It is for ids that few places part,
// as one id repeated 20 to 74 times, which cutAtDifferences parts only by
// widening the column. A head and a tail of its own parts ids that only a
// length tells apart; an id that differs from another by a character also
// keeps that character in sight, with one on each side where they fit, so it
// never differs only in where its "…" falls (own). own holds the places each
// id differs at, taken over every id — the ones cut here and the ones shown
// whole — so a cut id keeps what tells it from both. The same id twice gets
// the same form. Each id takes the widest form, the nearest an even split,
// that no id before it took. It is nil when an id has no form left that fits.
func cutOneEach(ids [][]rune, own [][]int, width int) []string {
	for _, reach := range []int{1, 0} {
		if forms := cutOneEachShowing(ids, own, reach, width); forms != nil {
			return forms
		}
	}
	return nil
}

// cutOneEachShowing is cutOneEach with each id's own places kept, and reach
// characters on each side of them.
func cutOneEachShowing(ids [][]rune, own [][]int, reach, width int) []string {
	forms := make([]string, len(ids))
	used := map[string]bool{}
	byID := map[string]string{}
	for k, r := range ids {
		if f, ok := byID[string(r)]; ok {
			forms[k] = f
			continue
		}
		window := make([]bool, len(r))
		for _, at := range own[k] {
			for i := max(0, at-reach); i <= min(len(r)-1, at+reach); i++ {
				window[i] = true
			}
		}
		draw := func(h, t int) string {
			var s strings.Builder
			gap := false
			for i, c := range r {
				switch kept := window[i] || i < h || i >= len(r)-t; {
				case !kept:
					gap = true
				default:
					if gap {
						s.WriteString("…")
					}
					s.WriteRune(c)
					gap = false
				}
			}
			if gap {
				s.WriteString("…")
			}
			return s.String()
		}
		for total := min(width-1, len(r)-1); total >= 2 && forms[k] == ""; total-- {
			half := total - total/2
			for d := 0; d < total && forms[k] == ""; d++ {
				for _, h := range []int{half - d, half + d} {
					if h < 1 || h >= total {
						continue
					}
					f := draw(h, total-h)
					if cells(f) <= width && !used[f] {
						used[f], forms[k] = true, f
						break
					}
				}
			}
		}
		if forms[k] == "" {
			return nil
		}
		byID[string(r)] = forms[k]
	}
	return forms
}

// ownPlaces is, for each id, the places where it differs from another id by a
// character, not by where one of the two ends, and holds there a character no
// more ids share than hold the other's (#385). Two ids are compared at the
// first place they differ from the start, or, when one begins the other, at
// the first from the end; the ids counted are the distinct ids that read the
// same up to that place, a row repeated counting once. So a copy of an id with
// one character changed owns the changed character, and the many ids it was
// copied beside own nothing there.
func ownPlaces(ids [][]rune) [][]int {
	own := make([][]int, len(ids))
	add := func(i, at int) {
		for _, p := range own[i] {
			if p == at {
				return
			}
		}
		own[i] = append(own[i], at)
	}
	// distinct is each id once: a gateway can list one model on many rows, and
	// a row repeated is not another id to outvote the distinct ones (#385).
	distinct := make([][]rune, 0, len(ids))
	seen := map[string]bool{}
	for _, r := range ids {
		if k := string(r); !seen[k] {
			seen[k] = true
			distinct = append(distinct, r)
		}
	}
	// holding is how many distinct ids read as r up to its place at, from the
	// start or the end, and hold r's character there: how many begin with
	// r[:at+1], or end with r[at:].
	starts, ends := map[string]int{}, map[string]int{}
	holding := func(r []rune, at int, fromEnd bool) int {
		key, seen := string(r[:at+1]), starts
		if fromEnd {
			key, seen = string(r[at:]), ends
		}
		if n, ok := seen[key]; ok {
			return n
		}
		n := 0
		for _, o := range distinct {
			if fromEnd && strings.HasSuffix(string(o), key) || !fromEnd && strings.HasPrefix(string(o), key) {
				n++
			}
		}
		seen[key] = n
		return n
	}
	for a := range ids {
		for b := a + 1; b < len(ids); b++ {
			ra, rb := ids[a], ids[b]
			if string(ra) == string(rb) {
				continue
			}
			p := commonPrefix(ra, rb)
			atA, atB, fromEnd := p, p, false
			if atA >= len(ra) || atA >= len(rb) {
				s := commonSuffix(ra, rb)
				if s >= len(ra) || s >= len(rb) {
					continue
				}
				atA, atB, fromEnd = len(ra)-1-s, len(rb)-1-s, true
			}
			na, nb := holding(ra, atA, fromEnd), holding(rb, atB, fromEnd)
			if na <= nb {
				add(a, atA)
			}
			if nb <= na {
				add(b, atB)
			}
		}
	}
	return own
}

// cutAtDifferences is ids, each wider than width cells, cut at the places
// where they differ — and the places own gives where an id tells itself from
// one shown whole too — and the width they take: width, or more when the
// places that part the ids do not fit it (#385). Each id is read between two edges,
// one before its first character and one after its last, so two different
// ids always differ first at a place p counted from the start and at a place
// s counted from the end: where one id ends and the other goes on counts too,
// so an id and the same id repeated, as "aa" and "aaa", differ at the end of
// the shorter. Every id keeps each place p it has up to its own depth front,
// with nothing from its end before it, and each place s up to its depth back,
// with nothing from its start after it; everything else is the same for two
// ids up to a place they share. So two ids read alike up to the place where
// they differ and differently there, or the one that ends there is the
// shorter: no two ids read alike, by construction. An edge shows nothing and
// hides nothing. Room left in the column goes to the head, to a window at
// each place and to the tail, a character to each in turn.
func cutAtDifferences(ids [][]rune, own [][]int, width int) ([]string, int) {
	// edge is the place before an id's first character and after its last;
	// no character is a negative rune.
	const edge = -1
	edged := make([][]rune, len(ids))
	for i, r := range ids {
		edged[i] = append(append([]rune{edge}, r...), edge)
	}
	ids = edged
	type pair struct{ a, b, p, s int }
	var pairs []pair
	longest := 0
	for a := range ids {
		longest = max(longest, len(ids[a]))
		for b := a + 1; b < len(ids); b++ {
			if string(ids[a]) != string(ids[b]) {
				pairs = append(pairs, pair{a, b, commonPrefix(ids[a], ids[b]), commonSuffix(ids[a], ids[b])})
			}
		}
	}
	// draw is the ids with their first h places, their last t, c places at
	// each place where they differ, one before it and the rest after it (from
	// the start) or before it (from the end), and each of their own places
	// with one rune on each side where they fit.
	draw := func(front, back []int, h, c, t int) []string {
		forms := make([]string, len(ids))
		lead := min(c, 1)
		for i, r := range ids {
			keep := make([]bool, len(r))
			mark := func(lo, hi, floor, ceil int) {
				for k := max(lo, floor); k <= min(hi, ceil); k++ {
					keep[k] = true
				}
			}
			ahead, behind := len(r)-2-back[i], front[i]+1
			mark(0, h-1, 0, ahead)
			mark(len(r)-t, len(r)-1, behind, len(r)-1)
			for _, pr := range pairs {
				if pr.a != i && pr.b != i {
					continue
				}
				if pr.p <= front[i] {
					mark(pr.p-lead, pr.p+c-lead, 0, ahead)
				}
				if pr.s <= back[i] {
					e := len(r) - 1 - pr.s
					mark(e-c+lead, e+lead, behind, len(r)-1)
				}
			}
			// An own place is where this id tells itself from another, one
			// shown whole too: it stays in sight whatever the pairs say.
			for _, at := range own[i] {
				mark(at, at+2, 1, len(r)-2)
			}
			var s strings.Builder
			gap := false
			for k, kept := range keep {
				switch {
				case r[k] == edge:
				case !kept:
					gap = true
				default:
					if gap {
						s.WriteString("…")
					}
					s.WriteRune(r[k])
					gap = false
				}
			}
			if gap {
				s.WriteString("…")
			}
			forms[i] = s.String()
		}
		return forms
	}
	widest := func(forms []string) int {
		w := 0
		for _, f := range forms {
			w = max(w, cells(f))
		}
		return w
	}
	// A pair parts from the start when its place p is up to x, else from the
	// end. Of every x, the one whose bare places are narrowest is taken, the
	// deepest x first; the deepest parts every pair from the start, and
	// always fits.
	var front, back []int
	least := -1
	for x := longest - 1; x >= 0; x-- {
		f, b := make([]int, len(ids)), make([]int, len(ids))
		for i := range ids {
			f[i], b[i] = -1, -1
		}
		for _, pr := range pairs {
			if pr.p <= x {
				f[pr.a], f[pr.b] = max(f[pr.a], pr.p), max(f[pr.b], pr.p)
			} else {
				b[pr.a], b[pr.b] = max(b[pr.a], pr.s), max(b[pr.b], pr.s)
			}
		}
		ok := true
		for i, r := range ids {
			ok = ok && f[i]+b[i]+2 <= len(r)
		}
		if !ok {
			continue
		}
		if w := widest(draw(f, b, 0, 0, 0)); least < 0 || w < least {
			front, back, least = f, b, w
		}
	}
	w := max(width, least)
	size := []int{0, 0, 0}
	for grows := []bool{true, true, true}; grows[0] || grows[1] || grows[2]; {
		for g := range size {
			if !grows[g] {
				continue
			}
			size[g]++
			if widest(draw(front, back, size[0], size[1], size[2])) > w || size[g] > longest {
				size[g]--
				grows[g] = false
			}
		}
	}
	return draw(front, back, size[0], size[1], size[2]), w
}

// commonPrefix is how many runes a and b have in common from the start.
func commonPrefix(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// commonSuffix is how many runes a and b have in common from the end.
func commonSuffix(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] {
		n++
	}
	return n
}

// idColumn is each row's visible part with its label cut by cutIDs to width
// cells (#385) and its description beside it unchanged.
func idColumn(rows []string, display string, width int) ([]string, int) {
	var ids []string
	for _, r := range rows {
		ids = append(ids, noCntrl(rowID(visible(r, display))))
	}
	out, width := cutIDs(ids, width)
	for i, r := range rows {
		if _, detail, has := strings.Cut(visible(r, display), "\t"); has {
			out[i] += "\t" + detail
		}
	}
	return out, width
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

// label is _ccm_ui_label: ROW is label[<TAB>description].
func (t uiTheme) label(row string, width int, focused bool, rowWidth int) string {
	lab, detail, has := strings.Cut(row, "\t")
	lab = fit(lab, width)
	pad := ""
	if has {
		if rowWidth > 0 {
			detail = fit(detail, rowWidth-width-uiGap)
		}
		if detail != "" {
			pad = strings.Repeat(" ", max(0, width-cells(lab)+uiGap))
		}
	}
	out := lab
	if focused {
		out = t.focus + lab + t.reset
	}
	if has && detail != "" {
		out += pad + t.gray + noCntrl(detail) + t.reset
	}
	return out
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

// uiBack is the answer a picker under the wizard's Back policy gives for a bare
// Esc: go back one screen, keeping what was already confirmed. It is neither a
// cancellation (no Cancelled line is printed) nor an exit status — callers
// translate it — and it is never inferred from a generic non-zero status: a
// signal, a closed terminal, q/Q or a failed exec cancels or errors as before
// (#1245).
const uiBack = -1

// uiSelect is ccm_ui_select: the chosen ID, or rc 1 cancelled, 2 invalid or no
// terminal to pick with, 128+n signal. An optional footer is the one non-row
// line a menu prints under its rows; existing callers omit it and get none.
func uiSelect(mode, title, rows, display string, footer ...string) (string, int) {
	return uiSelectBack(false, mode, title, rows, display, footer...)
}

// uiSelectBack is uiSelect under one per-call escBack policy: with it on, a
// bare Esc on a child screen answers uiBack with no Cancelled line and no
// receipt, and the menu's own hints say "Esc Back". Every other answer —
// Ctrl+C, Ctrl+D, q, a signal, a read error — keeps the contract uiSelect has
// always kept (#1245).
func uiSelectBack(escBack bool, mode, title, rows, display string, footer ...string) (string, int) {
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
		return t.native(title, list, display, escBack)
	case "search":
		if display == "all" {
			for i, r := range list {
				list[i] = rowID(r) + "\t" + r
			}
		}
		return t.search(title, list, escBack)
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

// numberWindow is how the numbered menu fits a screen h rows tall (#387):
// every row while the whole block fits — heading, blank, rows and the three
// prompt lines, plus the standing line a failed answer's message takes — else
// the first h-7, leaving room beside that chrome for the "N more" line and the
// line under it, so the title and the first rows stay on screen while the
// person chooses, between retries as at the first question. One row shows even
// on a screen too short for all the chrome: a window that showed nothing could
// not be answered.
func numberWindow(rows, h int, noted bool) (shown int, cut bool) {
	fit := 5
	if noted {
		fit = 6 // the message a failed answer leaves standing under the list
	}
	if rows+fit <= h {
		return rows, false
	}
	return max(1, h-7), true
}

// numberMode is where the numbered menu paints: a pipe takes data — every row,
// nothing under it; a dumb terminal is a screen that must not see cursor codes;
// a full terminal folds its answered rounds away (#361).
type numberMode int

const (
	numberPipe numberMode = iota
	numberDumb
	numberFold
)

// numberList paints the numbered menu's rows: no more than fit the screen, the
// rest named by a "N more" line (#387, #278), and — a long list being exactly
// where not knowing hurts — the one line under it saying fzf adds search and
// how to get it, the step this machine's own installer would name. A failed
// answer's NOTE takes that line's place, so a retry keeps the block's height
// and the title stays in view. It returns the lines it printed, the count the
// answer's fold erases.
func (t uiTheme) numberList(prompt string, rows []string, display string, mode numberMode, note string) int {
	shown := rows
	more := 0
	if mode != numberPipe {
		height, columns := termSize()
		if t.footer != "" {
			height-- // the footer's one line comes out of the list's room
		}
		// The list is cut by the lines its wrapped rows take, so a detail
		// that wraps stays on screen instead of crowding the rest out.
		index := len(strconv.Itoa(len(rows)))
		rowWidth := columns - len(uiMargin) - index - 2
		width := columnWidth(labelWidth(rows, display), rowWidth)
		heights := make([]int, len(rows))
		total := 0
		for i, r := range rows {
			heights[i] = rowHeight(visible(r, display), width, rowWidth)
			total += heights[i]
		}
		fitBudget := height - 5
		if note != "" {
			fitBudget = height - 6
		}
		budget := fitBudget
		if total > fitBudget {
			budget = max(1, height-7)
		}
		end, used := 0, 0
		for end < len(rows) && used+heights[end] <= budget {
			used += heights[end]
			end++
		}
		if end == 0 {
			end = 1
		}
		if end < len(rows) {
			more = 1
		}
		shown = rows[:end]
	}
	lines := t.list(prompt, shown, display)
	if mode == numberPipe {
		return lines // data, not display: every row, no chrome
	}
	_, columns := termSize()
	extra := 0
	if more > 0 {
		if mode == numberFold {
			fmt.Fprintln(os.Stderr, t.moreLine("↓", len(rows)-len(shown)))
		} else {
			// A dumb terminal sees no cursor codes: the same line, unarmed.
			fmt.Fprintf(os.Stderr, "%s↓ %d more\n", uiMargin, len(rows)-len(shown))
		}
		extra++
	}
	// The line under the list: the fzf hint, unless a failed answer left its
	// message, which takes the hint's place.
	below := ""
	if note != "" {
		below = note
	} else if more > 0 {
		below = "fzf adds search: " + util.FzfInstallStep()
	}
	if below != "" {
		fmt.Fprintln(os.Stderr, uiMargin+t.gray+fit(below, columns-len(uiMargin))+t.reset)
		extra++
	}
	// The caller's one footer line sits under the list's own chrome and above
	// the question. It is not a row and answers nothing.
	if t.footer != "" {
		fmt.Fprintln(os.Stderr, t.footLine(columns))
		extra++
	}
	return lines + extra
}

// numberPrompt is the numbered menu's question: a row number, or a typed name
// (#387) — the id, or any part of one — so a long list needs no counting.
func numberPrompt(n int) string {
	return fmt.Sprintf("Select [1-%d] or type a name (q to cancel): ", n)
}

// numberMiss is what an answer that matches no row hears: both ways the menu
// takes, named together.
const numberMiss = "Please choose a number or part of a name."

// matchRows is the typed half of the numbered menu (#387): the rows whose id
// or visible text contains the fragment, case folded.
func matchRows(rows []string, fragment, display string) []string {
	needle := strings.ToLower(fragment)
	var out []string
	for _, r := range rows {
		if strings.Contains(strings.ToLower(rowID(r)), needle) ||
			strings.Contains(strings.ToLower(visible(r, display)), needle) {
			out = append(out, r)
		}
	}
	return out
}

func (t uiTheme) numbered(prompt string, rows []string, display string, escBack bool) (string, int) {
	if len(rows) == 0 {
		uiErr(t, "no available choices")
		return "", 1
	}
	// A dumb terminal is a screen too: the list must fit it and name the fzf
	// search it lacks — only the cursor codes are barred there (#387).
	mode := numberPipe
	if isTTY(2) {
		mode = numberDumb
		if os.Getenv("TERM") != "dumb" {
			mode = numberFold
		}
	}
	// Where keys can be read one at a time — a terminal on both streams —
	// the menu answers every key its prompt prints (#840); a pipe or a
	// stdin it cannot put in raw mode keeps the line loop below.
	if mode != numberPipe && isTTY(0) {
		if v, rc, ok := t.numberedKeys(prompt, rows, display, mode == numberDumb, escBack); ok {
			return v, rc
		}
		// raw mode refused this terminal before anything was printed: the
		// line loop answers it exactly as it always did.
	}
	lines := t.numberList(prompt, rows, display, mode, "")
	if mode != numberFold {
		// A pipe or a dumb terminal keeps the plain loop: no cursor codes, so
		// nothing folds — a dumb screen repaints the cut list on a miss instead.
		for {
			choice, rc := uiInputPolicy(numberPrompt(len(rows)), false, escBack)
			if rc == uiBack {
				// A bare Esc at the line is a Back the menu answers itself:
				// the input printed nothing on it, and this menu prints
				// neither Cancelled nor a receipt (#1245).
				return "", uiBack
			}
			if rc != 0 || choice == "q" || choice == "Q" {
				if rc == 0 {
					// uiInput has already answered its own cancels; q is a
					// line only this menu knows means leave.
					t.cancelled()
				}
				return "", 1
			}
			if n, err := strconv.Atoi(choice); err == nil && n >= 1 && n <= len(rows) && choice == strconv.Itoa(n) {
				return rowID(rows[n-1]), 0
			}
			if choice != "" {
				if matches := matchRows(rows, choice, display); len(matches) == 1 {
					return rowID(matches[0]), 0
				} else if len(matches) > 1 {
					rows = matches
					t.numberList(prompt, rows, display, mode, "")
					continue
				}
			}
			if mode == numberDumb {
				// A dumb terminal cannot erase the failed round, and a bare
				// message plus the next question push the title off a full
				// screen by the second miss: the cut list repaints under
				// them, the message in the hint's line, so the newest screen
				// opens on the title and the first rows again (#387).
				t.numberList(prompt, rows, display, mode, numberMiss)
				continue
			}
			fmt.Fprintln(os.Stderr, numberMiss)
		}
	}
	// On a terminal the answered list folds like every picker: one receipt
	// line names the choice, and the rows and the dead key hint do not stay
	// above it (#361). Each uiInput round has already folded itself to one
	// line, so one line per round is what adds to the list.
	for {
		choice, rc := uiInputPolicy(numberPrompt(len(rows)), false, escBack)
		// uiInput folded its round to the line it left: a cancel leaves the one
		// Cancelled row, an answer the receipt — which is two rows when the
		// question and the answer do not share a line. The erase below counts
		// what is actually there (#449). A Back leaves zero rows — the input
		// folds its round and says nothing — so it erases only what was there
		// before the round and returns without a line of its own (#1245).
		if rc == uiBack {
			eraseLines(lines)
			return "", uiBack
		}
		if rc != 0 {
			lines++
		} else {
			_, columns := termSize()
			lines += t.receiptHeight(prompt, choice, columns)
		}
		if rc != 0 || choice == "q" || choice == "Q" {
			// A leave answers with the one Cancelled line, not the list above
			// it: uiInput's own Cancelled is erased with the rest.
			eraseLines(lines)
			t.cancelled()
			return "", 1
		}
		if n, err := strconv.Atoi(choice); err == nil && n >= 1 && n <= len(rows) && choice == strconv.Itoa(n) {
			eraseLines(lines)
			t.receipt(prompt, rowID(visible(rows[n-1], display)))
			return rowID(rows[n-1]), 0
		}
		if choice != "" {
			matches := matchRows(rows, choice, display)
			if len(matches) == 1 {
				eraseLines(lines)
				t.receipt(prompt, rowID(visible(matches[0], display)))
				return rowID(matches[0]), 0
			}
			if len(matches) > 1 {
				// Several rows carry the name: narrow the list to those and
				// ask again — the shorter question the answer made.
				eraseLines(lines)
				rows = matches
				lines = t.numberList(prompt, rows, display, numberFold, "")
				continue
			}
		}
		// The answer matched nothing. Leaving the message under the round would
		// grow the block past the screen on the second try, so the round folds
		// with the list and the message takes the hint's line under it: the
		// block keeps its height, and the title and the first rows stay in view
		// while the next question waits (#387).
		eraseLines(lines)
		lines = t.numberList(prompt, rows, display, numberFold, numberMiss)
	}
}

// numberKeysHint names every key the numbered menu answers, printed under the
// question: q, the arrows and j/k are promises the loop now keeps itself (#840).
const numberKeysHint = "Type to filter · j/k or ↑/↓ Move · Enter Select · q/Esc Cancel"

// numberKeysBackHint is that promise in the wizard's child screens, where q
// still cancels but a bare Esc steps one screen back (#1245). The fold and the
// dumb-terminal line count price the hint the painter actually shows.
const numberKeysBackHint = "Type to filter · j/k or ↑/↓ Move · Enter Select · q Cancel · Esc Back"

// numberedKeys is the numbered menu where keys can be read one at a time: the
// loop drives the same raw terminal the native menu and readKeyLine use, so a
// lone q or a bare Esc leaves once, arrows and j/k move a pointer down the
// list, typed letters edit into the same match the line loop matched (#387),
// and Enter takes what was typed — or what the pointer stands on. j/k move
// while nothing is typed, and the run is kept: a printable key after it, at
// any pace, makes it the first letters of a name, so a row whose own name
// starts with j or k stays typeable and no clock decides which (#840). And the
// pointer shows only while nothing is typed — while letters decide the answer,
// ❯ never stands on a row other than the one Enter submits (#840). The
// terminal is restored on every exit path. dumb names a terminal barred from
// cursor codes: nothing erases or refolds there, each round appends as plain
// text (#387). ok false means raw mode was refused before anything printed;
// the caller's line loop answers that terminal instead.
func (t uiTheme) numberedKeys(prompt string, rows []string, display string, dumb, escBack bool) (string, int, bool) {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", 0, false
	}
	defer restore()
	k := readKeys()
	hint := numberKeysHint
	if escBack {
		hint = numberKeysBackHint
	}
	sel, start, note := -1, 0, ""
	var buf []byte
	// pending is the j/k run that moved the pointer while nothing was typed.
	// It is not echoed — the pointer shows what it did — but a printable key
	// after it, however late, makes it the first letters of a name (#840).
	var pending []byte
	// blockLines and echoLines count what is on screen: the list block (with
	// its "N more" and hint lines) and the question above the next key. A
	// fold terminal erases exactly that before every redraw.
	blockLines, echoLines := 0, 0
	painted, echoOpen := false, false
	// recount prices the echoed question in screen rows: its heading and
	// hint, plus the rows the ❯ line takes as the answer wraps (#361).
	recount := func() {
		_, columns := termSize()
		if dumb {
			echoLines = cells(numberPrompt(len(rows))+" ("+hint+") ")/max(1, columns) + 1
			return
		}
		echoLines = 2 + typedLines(cells(string(buf)), columns)
	}
	// closeEcho ends the echoed question line before any fold or new round,
	// as every answered question did under uiInput.
	closeEcho := func() {
		if echoOpen {
			fmt.Fprintln(os.Stderr)
			echoOpen = false
		}
	}
	fold := func() {
		if painted && !dumb {
			eraseLines(blockLines + echoLines)
		}
	}
	// paint draws the whole round: heading, the windowed rows with the
	// pointer on the selected one, the one line under the list (a failed
	// answer's message, else the fzf hint when rows are cut — #387), and the
	// question with whatever has been typed.
	paint := func() {
		closeEcho()
		fold()
		painted = true
		height, columns := termSize()
		if t.footer != "" {
			height-- // the footer's one line comes out of the list's room
		}
		// The list is measured in the lines its wrapped rows take, not in
		// rows: a detail that wraps still fits the screen, and the more line
		// and hint keep their room (#1210 review).
		index := len(strconv.Itoa(len(rows)))
		rowWidth := columns - len(uiMargin) - index - 2
		width := columnWidth(labelWidth(rows, display), rowWidth)
		heights := make([]int, len(rows))
		total := 0
		for i, r := range rows {
			heights[i] = rowHeight(visible(r, display), width, rowWidth)
			total += heights[i]
		}
		fitBudget := height - 5
		if note != "" {
			fitBudget = height - 6
		}
		budget := fitBudget
		cut := total > fitBudget
		if cut {
			budget = max(1, height-7)
		}
		anchor := sel
		if anchor < 0 {
			anchor = min(max(start, 0), len(rows)-1)
		}
		var end int
		start, end, _ = visibleWindow(heights, anchor, max(1, budget))
		if !cut {
			start, end = 0, len(rows)
		}
		window := rows[start:end]
		// The number column is as wide as the largest number shown, exactly
		// as the whole-list window always padded it.
		index = len(strconv.Itoa(end))
		rowWidth = columns - len(uiMargin) - index - 2
		width = columnWidth(labelWidth(window, display), rowWidth)
		fmt.Fprintln(os.Stderr, t.heading(prompt, columns))
		fmt.Fprintln(os.Stderr)
		printed := 0
		indent := strings.Repeat(" ", len(uiMargin)+index+2)
		for i, r := range window {
			n := start + i
			// The pointer shows only while nothing is typed: from the first
			// letter on, Enter submits the name, and a ❯ standing elsewhere
			// would promise an answer the key would not give (#840).
			focused := sel >= 0 && len(buf) == 0 && start+i == sel
			ptr := uiMargin
			if focused {
				ptr = "❯ "
			}
			lines := t.rowLines(visible(r, display), width, focused, rowWidth)
			fmt.Fprintf(os.Stderr, "%s%*d) %s\n", ptr, index, n+1, lines[0])
			printed++
			for _, cont := range lines[1:] {
				fmt.Fprintf(os.Stderr, "%s%s\n", indent, cont)
				printed++
			}
		}
		blockLines = printed + 2
		if cut {
			above, below := start, len(rows)-end
			more := fmt.Sprintf("↓ %d more", below)
			switch {
			case above > 0 && below > 0:
				more = fmt.Sprintf("↑ %d · ↓ %d more", above, below)
			case above > 0:
				more = fmt.Sprintf("↑ %d more", above)
			}
			if dumb {
				fmt.Fprintf(os.Stderr, "%s%s\n", uiMargin, more)
			} else {
				fmt.Fprintln(os.Stderr, uiMargin+t.gray+more+t.reset)
			}
			blockLines++
		}
		below := note
		if below == "" && cut {
			below = "fzf adds search: " + util.FzfInstallStep()
		}
		if below != "" {
			fmt.Fprintln(os.Stderr, uiMargin+t.gray+fit(below, columns-len(uiMargin))+t.reset)
			blockLines++
		}
		// The caller's one footer line sits under the list's own chrome and
		// above the question. It is not a row and answers nothing.
		if t.footer != "" {
			fmt.Fprintln(os.Stderr, t.footLine(columns))
			blockLines++
		}
		// The question names the list as numberPrompt always did: the rows a
		// narrowed round leaves renumber it ("the shorter question the answer
		// made"). The block above keeps the menu's own title.
		question := numberPrompt(len(rows))
		if dumb {
			fmt.Fprint(os.Stderr, question+" ("+hint+") ")
		} else {
			fmt.Fprint(os.Stderr, t.heading(question, columns)+"\n"+uiMargin+t.gray+fitKeysHint(hint, columns-len(uiMargin))+t.reset+"\n"+t.focus+"❯"+t.reset+" ")
			if len(buf) > 0 {
				fmt.Fprint(os.Stderr, string(buf))
			}
		}
		echoOpen = true
		recount()
	}
	// priced re-prices the echoed question after an edit: back to an empty
	// buffer, a pointer a move left over is the selection again, and only a
	// repaint brings it back (#840).
	priced := func() {
		if sel >= 0 && len(buf) == 0 {
			paint()
		} else {
			recount()
		}
	}
	// leave and pick are the loop's only endings, so every terminal — fold
	// or dumb — answers a leave with exactly one Cancelled line (#840) and
	// an answer with the one receipt line every picker leaves (#361).
	leave := func() (string, int, bool) {
		closeEcho()
		fold()
		t.cancelled()
		return "", 1, true
	}
	pick := func(r string) (string, int, bool) {
		closeEcho()
		fold()
		if !dumb {
			t.receipt(prompt, rowID(visible(r, display)))
		}
		return rowID(r), 0, true
	}
	// back is the wizard child's ending: the same fold a leave performs, but
	// no Cancelled line — the screen above still stands, and going back is not
	// a cancellation (#1245).
	back := func() (string, int, bool) {
		closeEcho()
		fold()
		return "", uiBack, true
	}

	paint()
	for {
		c, s, ok := k.next(0, sigs, winch)
		if c == keyResize {
			paint()
			continue
		}
		if s != nil || !ok {
			// A signal or a closed terminal leaves as Esc does: one Cancelled
			// line and status 1, the answer the line loop gave.
			return leave()
		}
		// Only another j/k extends the run and only a printable key takes it
		// into a name; any other key ends it (#840).
		run := pending
		pending = nil
		switch {
		case c == '\r' || c == '\n':
			if len(buf) == 0 {
				if sel >= 0 {
					return pick(rows[sel])
				}
				note = numberMiss
				paint()
				continue
			}
			answer := string(buf)
			buf = nil
			if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(rows) && answer == strconv.Itoa(n) {
				return pick(rows[n-1])
			}
			matches := matchRows(rows, answer, display)
			switch {
			case len(matches) == 1:
				return pick(matches[0])
			case len(matches) > 1:
				// Several rows carry the name: narrow and renumber (#387).
				rows, sel, start, note = matches, -1, 0, ""
				paint()
			default:
				note = numberMiss
				paint()
			}
		case c == 3 || c == 4:
			return leave()
		case c == 27:
			// A bare Esc is the leave — the wizard's Back under the Back
			// policy (#1245); an arrow, Home or End moves the pointer —
			// every terminal's spelling, as the native menu reads them
			// (#278, #388). Only the window passing says bare Esc: a signal, a
			// failed reader, or the Ctrl+C/Ctrl+D bytes raw mode delivers
			// behind the Esc are the leave they always were, never a Back
			// (#1245 review).
			n, s, ok := k.next(80*time.Millisecond, sigs, nil)
			if s != nil {
				return leave()
			}
			if n != keyTimeout && (!ok || n == 3 || n == 4) {
				return leave()
			}
			if n == keyTimeout || (n != '[' && n != 'O') {
				if escBack {
					return back()
				}
				return leave()
			}
			tail, done, s, eof := k.seqTail(sigs)
			if s != nil || eof {
				return leave()
			}
			if !done && tail == "" {
				if escBack {
					return back()
				}
				return leave()
			}
			if len(buf) > 0 {
				// The typed name decides what Enter submits; moving now would
				// only paint a second selection the key will not take (#840).
				continue
			}
			switch tail {
			case "A":
				sel = max(sel-1, 0)
			case "B":
				sel = min(sel+1, len(rows)-1)
			case "H", "1~", "7~":
				sel = 0
			case "F", "4~", "8~":
				sel = len(rows) - 1
			default:
				continue
			}
			paint()
		case len(buf) == 0 && (c == 'q' || c == 'Q'):
			// The leave the prompt prints. Alone it leaves at once (#840);
			// after other letters it is ordinary input, so a name carrying
			// one stays typeable.
			return leave()
		case len(buf) == 0 && (c == 'j' || c == 'k'):
			// j/k move while nothing is typed, and are kept: j2 is a model,
			// not a move and a row number, however long the hand pauses
			// between the two keys (#840).
			pending = append(run, byte(c))
			if c == 'j' {
				sel = min(sel+1, len(rows)-1)
			} else {
				sel = max(sel-1, 0)
			}
			paint()
		case c == 127 || c == 8:
			if len(buf) > 0 {
				_, n := utf8.DecodeLastRune(buf)
				fmt.Fprint(os.Stderr, strings.Repeat("\b \b", cells(string(buf[len(buf)-n:]))))
				buf = buf[:len(buf)-n]
				priced()
			}
		case c == 21:
			fmt.Fprint(os.Stderr, strings.Repeat("\b \b", cells(string(buf))))
			buf = nil
			priced()
		case c == 23:
			full := string(buf)
			rest := strings.TrimRight(full, " \t")
			if i := strings.LastIndexAny(rest, " \t"); i >= 0 {
				rest = rest[:i+1]
			} else {
				rest = ""
			}
			fmt.Fprint(os.Stderr, strings.Repeat("\b \b", cells(full)-cells(rest)))
			buf = []byte(rest)
			priced()
		case c < 32:
		default:
			if len(buf) == 0 && len(run) > 0 {
				// The j/k run was a name's first letters: the name takes them
				// back, and the repaint folds the pointer away so the screen
				// shows only what Enter submits (#840).
				buf = append(append([]byte{}, run...), byte(c))
				paint()
				break
			}
			typing := len(buf) == 0
			buf = append(buf, byte(c))
			if typing && sel >= 0 {
				// The first letter after a move: repaint folds the pointer
				// away, so the screen Enter answers shows only the name
				// it will submit (#840).
				paint()
			} else {
				fmt.Fprint(os.Stderr, string(byte(c)))
				recount()
			}
		}
	}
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

// keyTimeout answers that next's waiting window passed with no key. It is how
// a bare Esc tells itself apart from a failed reader: a read error — a
// terminal whose other end went away — answers ok false with another code, so
// the short wait behind an Esc never forges a Back out of the terminal going
// away; that ends the menu the way the same failure always ended it (#1245
// review). An idle raw tty read is neither: Go hands it as io.EOF, which is
// the no-byte beat of the window itself.
const keyTimeout = -3

// next waits for one key; timeout 0 waits forever. ok false is a read failure
// or the window passing — only the last one answers keyTimeout; a resize
// answers keyResize.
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
		n, err := k.in.Read(b)
		if n == 1 {
			return int(b[0]), nil, true
		}
		if err != nil && err != io.EOF {
			// A real read failure — a terminal whose other end went away —
			// ends the reader at once. io.EOF here is only Go's shape for a
			// raw tty's 0-byte VTIME read: the window keeps counting.
			return 0, nil, false
		}
		if timeout > 0 && time.Since(start) >= timeout {
			return keyTimeout, nil, false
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
// eof true says a window never came: the reader failed mid sequence, which is
// the leave it always was and never a Back (#1245 review).
// A termination signal answers s: the sequence's reader hands it back, so
// the menu ends with the signal's own exit status instead of waiting out a
// key its sender already interrupted.
func (k *keys) seqTail(stop <-chan os.Signal) (tail string, done bool, s os.Signal, eof bool) {
	var b []byte
	for len(b) < 16 {
		n, sig, ok := k.next(80*time.Millisecond, stop, nil)
		if !ok {
			return string(b), false, sig, sig == nil && n != keyTimeout
		}
		b = append(b, byte(n))
		if n == '~' || unicode.IsLetter(rune(n)) {
			return string(b), true, nil, false
		}
	}
	return string(b), false, nil, false
}

// native is _ccm_ui_native: an inline ↑/↓ menu on the terminal.
func (t uiTheme) native(prompt string, rows []string, display string, escBack bool) (string, int) {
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
		return t.numbered(prompt, rows, display, escBack)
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
	back := false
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
			leave := "Esc Cancel"
			if escBack {
				leave = "Esc Back"
			}
			foot := "↑/↓ Move · Home/End Jump · Enter Select · " + leave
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
				// Only the window passing says bare Esc; a failed reader and
				// the Ctrl+C/Ctrl+D bytes raw mode delivers behind the Esc
				// end the menu as the same terminal and bytes do in the loop
				// — a Back is never forged from them (#1245 review).
				n, s, ok := k.next(80*time.Millisecond, sigs, nil)
				switch {
				case s != nil:
					rc = sigRC(s)
					return
				case n == keyTimeout:
				case !ok:
					return // result stands at its cancel: the leave a failed reader gives
				case n == 3 && escBack:
					rc = 130 // Ctrl+C's own answer, as the loop's case 3 gives
					return
				case n == 4 && escBack:
					return // Ctrl+D's own answer: result stands at the cancel
				}
				if n == keyTimeout || (n != '[' && n != 'O') {
					back = escBack
					return
				}
				tail, done, s, eof := k.seqTail(sigs)
				if s != nil {
					rc = sigRC(s)
					return
				}
				if eof {
					return // the leave it always was, never a Back (#1245)
				}
				if !done && tail == "" {
					back = escBack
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
	if back {
		// The wizard's Back: the menu folded away with the deferred cleanup
		// and says nothing — the screen above it stands, and going back is
		// not a cancellation (#1245).
		return "", uiBack
	}
	if result != 0 {
		t.cancelled()
		return "", 1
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

// receiptHeight is the rows an answered question leaves: the one receipt line,
// or the two it folds to when the question and the choice cannot share a line.
// An empty answer leaves the question's heading alone: one row. The numbered
// menu erases a round before it redraws, and a two-row receipt counted as one
// leaves the list's heading above the redrawn block (#449).
func (t uiTheme) receiptHeight(title, choice string, columns int) int {
	if choice == "" {
		return 1
	}
	return 1 + strings.Count(t.receiptLine(title, choice, columns), "\n")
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
	return fzfArgsBack(false, version, n, lines, prompt, theme)
}

// fzfArgsBack is fzfArgs under one per-call escBack policy: the header names
// Esc as Back, and only then does the call append --expect=esc — the marker
// that makes fzf report a bare Esc instead of aborting. A Back-disabled call
// is byte-identical to what fzfArgs always built (#1245).
func fzfArgsBack(escBack bool, version string, n, lines int, prompt string, theme []string) []string {
	height := "45%"
	if fzfAtLeast(version, 71) {
		height = "~-1"
	}
	hint := "↑/↓ Move"
	if fzfAtLeast(version, 36) {
		hint += " · Home/End Jump"
	} else {
		room := max(1, lines-1)
		height = strconv.Itoa(min(n+fzfChrome, room))
		if n+fzfChrome > room {
			hint = "More rows than fit here: ↑/↓ scroll"
		}
	}
	hint += " · Type to filter · Enter Select"
	header := hint + " · Esc Cancel"
	if escBack {
		// fzf clips the right edge of a long header, including on resize.
		header = "Esc Back · " + hint
	}
	args := append([]string{"--height", height, "--reverse", "--border=rounded", "--pointer=❯", "--marker=✓",
		"--no-multi", "--no-print-query", "--ansi", "--cycle", "--no-hscroll"}, theme...)
	if fzfAtLeast(version, 36) {
		args = append(args, "--scrollbar", "--bind", "home:first,end:last")
	}
	args = append(args, "--delimiter", "\t", "--with-nth=2..", "--prompt", prompt+"> ", "--header", header)
	if escBack {
		args = append(args, "--expect=esc")
	}
	return args
}

// fzfVersion is the installed fzf's --version line, empty when it cannot run.
func fzfVersion(bin string) string {
	out, err := exec.Command(bin, "--version").CombinedOutput()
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
		if id := noCntrl(rowID(visible(rows[i], "labels"))); rowID(r) != id {
			line += strings.Repeat(" ", max(uiGap, columns-cells((uiTheme{}).label(r, width, false, 0)))) + id
		}
		rendered = append(rendered, rowID(rows[i])+"\t"+line)
	}
	return rendered
}

// search is _ccm_ui_search: fzf when present, else the numbered list.
func (t uiTheme) search(prompt string, rows []string, escBack bool) (string, int) {
	if len(rows) == 0 {
		uiErr(t, "no available choices")
		return "", 1
	}
	fzf, ferr := exec.LookPath("fzf")
	if os.Getenv("TERM") != "dumb" && ferr == nil {
		// A list longer than its window must be reachable end to end and say
		// that rows are hidden: --cycle wraps the ends together, and a new
		// enough fzf adds the scrollbar and the Home/End jump. Its window also
		// grows to the list itself, so a list that fits the terminal is never
		// cut at all (#278).
		lines, columns := termSize()
		rendered := t.searchRows(rows, columns)
		theme := []string{"--color", fzfTheme}
		if os.Getenv("NO_COLOR") != "" {
			theme = []string{"--no-color"}
		}
		args := fzfArgsBack(escBack, fzfVersion(fzf), len(rows), lines, prompt, theme)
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
		out, err := cmd.Output()
		payload := string(out)
		if escBack {
			// The --expect=esc protocol: the raw first line names the key
			// that ended the pick — Enter answers with an empty one, a bare
			// Esc with "esc" (an older fzf still emits the key and exits 1
			// when no row matched). Only the marker means Back, and only on
			// those exits: a 130 without it — an interrupt, a failed exec,
			// EOF — stays the cancellation it has always been, so nothing
			// reopens a screen on transient evidence (#1245).
			first, rest, _ := strings.Cut(payload, "\n")
			code := 0
			if err != nil {
				code = -1
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					code = ee.ExitCode()
				}
			}
			if first == "esc" && (code == 0 || code == 1) {
				return "", uiBack
			}
			payload = rest
		}
		choice := strings.TrimRight(payload, "\n")
		if err != nil || choice == "" {
			// fzf answers Esc with exit 130 and no choice: a leave, like any picker.
			t.cancelled()
			return "", 1
		}
		if i := strings.IndexByte(choice, '\n'); i >= 0 {
			choice = choice[:i]
		}
		value := rowID(choice)
		for _, r := range rows {
			if rowID(r) == value {
				// The receipt names the row's own label, not the line fzf
				// printed back — that one carries the description again, and
				// it is the picker's job to have shown it (#361).
				t.receipt(prompt, rowID(visible(r, "labels")))
				return value, 0
			}
		}
		uiErr(t, "invalid selection")
		return "", 1
	}
	if isTTY(0) {
		return t.numbered(prompt, rows, "labels", escBack)
	}
	// Neither stdin nor /dev/tty answers this call, and there is no fzf that
	// could answer without one (or a dumb terminal that forbids it).
	t.refuseNoTerminal(rows, false)
	// rc 2, not a cancel: no picker ran, so the caller needs the direct
	// command, not a Cancelled line.
	return "", 2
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
		if id := rowID(r); !strings.HasPrefix(id, "@") {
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

// uiInput is ccm_ui_input: one line, hidden when secret. rc 1 cancelled or EOF.
func uiInput(prompt string, secret bool) (string, int) {
	return uiInputShown(prompt, secret, nil)
}

// uiInputShown asks one question and returns exactly what was typed; shown,
// when set, is how the answered question names that answer on the line it
// leaves behind. The endpoint questions pass the masking rule every endpoint
// line already uses: the erased typing took the password off the screen, so
// the receipt must not put it back (GH-1038). A secret echoes nothing and
// leaves no answer line, so shown belongs to visible answers only.
func uiInputShown(prompt string, secret bool, shown func(string) string) (string, int) {
	return inputPolicy(prompt, secret, shown, false)
}

// uiInputBack asks a wizard child's question: a bare Esc answers uiBack with
// no Cancelled line, while Ctrl+C, Ctrl+D, a signal and a closed terminal keep
// the cancellation contract. Piped stdin keeps reading lines — a pipe carries
// answers, not keys, so an Esc byte there is ordinary input (#1245).
func uiInputBack(prompt string, secret bool) (string, int) {
	return inputPolicy(prompt, secret, nil, true)
}

// uiInputShownBack is uiInputShown under the wizard's Back policy.
func uiInputShownBack(prompt string, secret bool, shown func(string) string) (string, int) {
	return inputPolicy(prompt, secret, shown, true)
}

// uiInputPolicy is uiInput under an explicit Back policy, read by the
// numbered menu's line loop, whose own Esc branch must back with its input.
func uiInputPolicy(prompt string, secret bool, escBack bool) (string, int) {
	return inputPolicy(prompt, secret, nil, escBack)
}

func inputPolicy(prompt string, secret bool, shown func(string) string, escBack bool) (string, int) {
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
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", 1
	}
	_, columns := termSize()
	fold := isTTY(2) && os.Getenv("TERM") != "dumb"
	leave := "Esc Cancel"
	if escBack {
		leave = "Esc Back"
	}
	if fold {
		// The hint is fitted like the heading, so the block is always two
		// lines plus the answer: the fold's erase counts what was printed.
		fmt.Fprint(w, t.heading(prompt, columns)+"\n"+uiMargin+t.gray+fitKeysHint("Enter Submit · "+leave, columns-len(uiMargin))+t.reset+"\n"+t.focus+"❯"+t.reset+" ")
	} else {
		fmt.Fprint(w, prompt+" (Enter Submit · "+leave+") ")
	}
	value, rc := readKeyLine(readKeys(), sigs, secret, w, escBack)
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
		eraseLines(2 + typedLines(cells(echoed), columns))
	}
	if rc == uiBack {
		// The round folded away and nothing replaces it: the screen above
		// still stands, and the partial text a Back carries is discarded (#1245).
		return "", uiBack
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
// line; callers ignore the value when rc is not 0. Under the wizard's Back
// policy a bare Esc answers uiBack instead — but Ctrl+C, Ctrl+D, EOF and a
// signal, including one read mid escape-sequence, keep their own answers, so
// Back is never forged from transient evidence (#1245).
func readKeyLine(k *keys, sigs <-chan os.Signal, secret bool, w *os.File, escBack bool) (string, int) {
	var value []byte
	erase := func(removed []byte) {
		if !secret {
			fmt.Fprint(w, strings.Repeat("\b \b", cells(string(removed))))
		}
	}
	for {
		c, s, ok := k.next(0, sigs, nil)
		if s != nil {
			return string(value), sigRC(s)
		}
		if !ok {
			return string(value), 1
		}
		switch {
		case c == '\r' || c == '\n':
			return string(value), 0
		case c == 3:
			return string(value), 130
		case c == 4:
			return string(value), 1
		case c == 27:
			// Only the window passing says bare Esc (#1245): a signal keeps
			// its own status, a failed reader keeps the cancel it was, and
			// behind the Esc the Ctrl+C/Ctrl+D bytes raw mode delivers answer
			// what the same bytes answer unadorned — a Back is never forged
			// from transient evidence (#1245 review).
			n, s, ok := k.next(80*time.Millisecond, sigs, nil)
			if s != nil {
				if escBack {
					return string(value), sigRC(s)
				}
				return string(value), 1
			}
			if n != keyTimeout && !ok {
				return string(value), 1
			}
			if escBack && (n == 3 || n == 4) {
				if n == 3 {
					return string(value), 130
				}
				return string(value), 1
			}
			if n == keyTimeout || (n != '[' && n != 'O') {
				if escBack {
					return string(value), uiBack
				}
				return string(value), 1
			}
			for {
				n, s, ok = k.next(80*time.Millisecond, sigs, nil)
				if escBack && s != nil {
					return string(value), sigRC(s)
				}
				if !ok || unicode.IsLetter(rune(n)) || n == '~' {
					break
				}
			}
		case c == 127 || c == 8:
			if len(value) > 0 {
				_, n := utf8.DecodeLastRune(value)
				erase(value[len(value)-n:])
				value = value[:len(value)-n]
			}
		case c == 21:
			erase(value)
			value = nil
		case c == 23:
			rest := bytes.TrimRight(value, " \t")
			if i := bytes.LastIndexAny(rest, " \t"); i >= 0 {
				rest = rest[:i+1]
			} else {
				rest = nil
			}
			erase(value[len(rest):])
			value = append([]byte(nil), rest...)
		case c < 32:
		default:
			value = append(value, byte(c))
			if !secret {
				w.Write([]byte{byte(c)})
			}
		}
	}
}

// uiConfirm is ccm_ui_confirm: 0 yes, 1 no, 2 cancelled; defaults to No.
func uiConfirm(prompt string) int {
	var answer string
	if isTTY(0) && isTTY(2) && os.Getenv("TERM") != "dumb" {
		a, rc := uiSelect("native", prompt, "n\tNo\ny\tYes", "")
		if rc != 0 {
			return 2
		}
		answer = a
	} else {
		a, rc := uiInput(prompt+" [y/N] ", false)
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
		answer, rc = themeFor(2).numbered(a[1], splitRows(a[2]), a[3], false)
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
