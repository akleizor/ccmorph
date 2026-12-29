package cli

import (
	"slices"
	"strings"
)

// cutIDs prefers a balanced head/tail cut, then cuts around distinguishing
// characters. Widen only when no distinct forms fit (#385).
func cutIDs(ids []string, width int) ([]string, int) {
	out := make([]string, len(ids))
	runes := make([][]rune, len(ids))
	whole := map[string]bool{}
	var cut []int
	widest := width
	for i, id := range ids {
		out[i] = noCntrl(id)
		runes[i] = []rune(out[i])
		if c := cells(out[i]); c > width {
			cut = append(cut, i)
			widest = max(widest, c)
		} else {
			whole[out[i]] = true
		}
	}
	if len(cut) == 0 {
		return out, width
	}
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
	set := func(forms []string, w int) ([]string, int) {
		for k, i := range cut {
			out[i] = forms[k]
		}
		return out, w
	}
	// Include whole IDs when locating each ID's distinguishing characters.
	own := ownPlaces(runes)
	// Deduplicate identical over-width IDs so repeated rows do not multiply
	// pair work (#385).
	var uniqIdx []int
	uniqPos := map[string]int{}
	cutToUniq := make([]int, len(cut))
	for k, i := range cut {
		if u, ok := uniqPos[out[i]]; ok {
			cutToUniq[k] = u
			continue
		}
		u := len(uniqIdx)
		uniqPos[out[i]] = u
		uniqIdx = append(uniqIdx, i)
		cutToUniq[k] = u
	}
	cutRunes, cutOwn := make([][]rune, len(uniqIdx)), make([][]int, len(uniqIdx))
	for u, i := range uniqIdx {
		cutRunes[u], cutOwn[u] = runes[i], own[i]
	}
	expand := func(uForms []string) []string {
		forms := make([]string, len(cut))
		for k, u := range cutToUniq {
			forms[k] = uForms[u]
		}
		return forms
	}
	keep := width - 1 // cells the head and the tail take beside the "…"
	headTail := func(r []rune, own []int, hc, tc int) (string, bool) {
		h := edgeRunes(r, hc, false)
		t := edgeRunes(r[h:], tc, true)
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
		for _, i := range uniqIdx {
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
		for h := range balancedHeads(keep) {
			heads = append(heads, h)
		}
		for _, hc := range heads {
			uForms := make([]string, len(uniqIdx))
			ok := true
			for k, r := range cutRunes {
				uForms[k], ok = headTail(r, cutOwn[k], hc, keep-hc)
				if !ok {
					break
				}
			}
			if ok {
				if forms := expand(uForms); parts(forms, width) {
					return set(forms, width)
				}
			}
		}
	}
	uDiffs, diffsW := cutAtDifferences(cutRunes, cutOwn, width)
	diffs := expand(uDiffs)
	if diffsW <= width && parts(diffs, diffsW) {
		return set(diffs, diffsW)
	}
	if uForms := cutOneEach(cutRunes, cutOwn, width); uForms != nil {
		if forms := expand(uForms); parts(forms, width) {
			return set(forms, width)
		}
	}
	if parts(diffs, diffsW) {
		return set(diffs, diffsW)
	}
	return out, widest
}

// cutOneEach gives length-only differences distinct forms without widening.
// Prefer one rune of context on both sides of each distinguishing character.
func cutOneEach(ids [][]rune, own [][]int, width int) []string {
	for _, reach := range []int{1, 0} {
		if forms := cutOneEachShowing(ids, own, reach, width); forms != nil {
			return forms
		}
	}
	return nil
}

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
		for total := min(width-1, len(r)-1); total >= 2 && forms[k] == ""; total-- {
			for h := range balancedHeads(total) {
				f := markedID(r, func(i int) bool { return window[i] || i < h || i >= len(r)-(total-h) })
				if cells(f) <= width && !used[f] {
					used[f], forms[k] = true, f
					break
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

func edgeRunes(r []rune, budget int, tail bool) int {
	for n := range r {
		i := n
		if tail {
			i = len(r) - 1 - n
		}
		budget -= runeCells(r[i])
		if budget < 0 {
			return n
		}
	}
	return len(r)
}

func balancedHeads(total int) func(func(int) bool) {
	return func(yield func(int) bool) {
		half := total - total/2
		for d := 0; d < half; d++ {
			if !yield(half-d) || d > 0 && half+d < total && !yield(half+d) {
				return
			}
		}
	}
}

// markedID replaces each contiguous run of hidden runes with one ellipsis.
func markedID(runes []rune, keep func(int) bool) string {
	var s strings.Builder
	gap := false
	for i, r := range runes {
		if !keep(i) {
			gap = true
			continue
		}
		if gap {
			s.WriteString("…")
			gap = false
		}
		s.WriteRune(r)
	}
	if gap {
		s.WriteString("…")
	}
	return s.String()
}

// ownPlaces assigns a distinguishing rune to the rarer side of a pair (both
// sides on ties). Repeated rows do not vote twice for the same ID.
func ownPlaces(ids [][]rune) [][]int {
	own := make([][]int, len(ids))
	// distinct is each id once: a gateway can list one model on many rows, and
	// a row repeated is not another id to outvote the distinct ones (#385).
	distinct := make([][]rune, 0, len(ids))
	distinctStr := make([]string, 0, len(ids))
	seen := map[string]int{}
	rowToDistinct := make([]int, len(ids))
	for i, r := range ids {
		k := string(r)
		idx, ok := seen[k]
		if !ok {
			idx = len(distinct)
			seen[k] = idx
			distinct = append(distinct, r)
			distinctStr = append(distinctStr, k)
		}
		rowToDistinct[i] = idx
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
		for _, o := range distinctStr {
			if fromEnd && strings.HasSuffix(o, key) || !fromEnd && strings.HasPrefix(o, key) {
				n++
			}
		}
		seen[key] = n
		return n
	}
	distinctOwn := make([][]int, len(distinct))
	addDistinct := func(i, at int) {
		for _, p := range distinctOwn[i] {
			if p == at {
				return
			}
		}
		distinctOwn[i] = append(distinctOwn[i], at)
	}
	for a := range distinct {
		for b := a + 1; b < len(distinct); b++ {
			ra, rb := distinct[a], distinct[b]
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
				addDistinct(a, atA)
			}
			if nb <= na {
				addDistinct(b, atB)
			}
		}
	}
	for i := range ids {
		own[i] = distinctOwn[rowToDistinct[i]]
	}
	return own
}

// cutAtDifferences keeps the first differing place from one edge for each
// pair, treating the end of an ID as a place. First find the cheapest split
// between front and back differences, then spend remaining cells on context.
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
	adj := make([][]pair, len(ids))
	longest := 0
	for a := range ids {
		longest = max(longest, len(ids[a]))
		for b := a + 1; b < len(ids); b++ {
			if string(ids[a]) != string(ids[b]) {
				pr := pair{a, b, commonPrefix(ids[a], ids[b]), commonSuffix(ids[a], ids[b])}
				pairs = append(pairs, pr)
				adj[a] = append(adj[a], pr)
				adj[b] = append(adj[b], pr)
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
			for _, pr := range adj[i] {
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
			forms[i] = markedID(r[1:len(r)-1], func(k int) bool { return keep[k+1] })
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
	// end. Only x = longest-1 and x = pr.p-1 change which side each pair takes,
	// so evaluating those thresholds in descending order gives the exact same
	// deepest-first minimum without scanning unchanged x values.
	var front, back []int
	least := -1
	if longest > 0 {
		xs := []int{longest - 1}
		seenX := map[int]bool{longest - 1: true}
		for _, pr := range pairs {
			if x := pr.p - 1; x >= 0 && x < longest-1 && !seenX[x] {
				seenX[x] = true
				xs = append(xs, x)
			}
		}
		slices.Sort(xs)
		slices.Reverse(xs)
		for _, x := range xs {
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
		ids = append(ids, rowID(visible(r, display)))
	}
	out, width := cutIDs(ids, width)
	for i, r := range rows {
		if _, detail, has := strings.Cut(visible(r, display), "\t"); has {
			out[i] += "\t" + detail
		}
	}
	return out, width
}
