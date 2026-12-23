package cli

import "strings"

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
