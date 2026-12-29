package ctxwindow

import (
	"cmp"
	"slices"
	"strconv"
)

// ClosestMatch is difflib.get_close_matches(word, models, n=1) with its default
// cutoff of 0.6: the best-scoring candidate, ties going to the larger string.
func ClosestMatch(word string, models []string) string {
	if best := ClosestMatches(word, models, 1); len(best) == 1 {
		return best[0]
	}
	return ""
}

// ClosestMatches is difflib.get_close_matches(word, models, n) with its default
// cutoff of 0.6: up to n candidates, best score first, ties to the larger string.
func ClosestMatches(word string, models []string, n int) []string {
	if n <= 0 {
		return nil
	}
	type scored struct {
		id    string
		score float64
	}
	var rows []scored
	b := []rune(word)
	positions := map[rune][]int{}
	for j, r := range b {
		positions[r] = append(positions[r], j)
	}
	for _, m := range models {
		a := []rune(m)
		score := 1.0
		if total := len(a) + len(b); total > 0 {
			score = 2 * float64(matchingRunes(a, positions, 0, len(b))) / float64(total)
		}
		if score >= 0.6 {
			rows = append(rows, scored{m, score})
		}
	}
	slices.SortFunc(rows, func(a, b scored) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.id, a.id))
	})
	rows = rows[:min(n, len(rows))]
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.id
	}
	return out
}

// matchingRunes counts matches by splitting around the longest common run, as
// Python's SequenceMatcher does. Ties go to the earliest start in a, then b.
// The same index for b is reused for every subrange.
func matchingRunes(a []rune, positions map[rune][]int, lo, hi int) int {
	if len(a) == 0 || lo >= hi {
		return 0
	}
	var ai, bj, best int
	prev := map[int]int{}
	for i, r := range a {
		next := map[int]int{}
		for _, j := range positions[r] {
			if j >= hi {
				break
			}
			if j >= lo {
				n := prev[j-1] + 1
				next[j] = n
				if n > best {
					ai, bj, best = i-n+1, j-n+1, n
				}
			}
		}
		prev = next
	}
	if best == 0 {
		return 0
	}
	return best + matchingRunes(a[:ai], positions, lo, bj) + matchingRunes(a[ai+best:], positions, bj+best, hi)
}

// gFormat is Python's "{:g}" for a float.
func gFormat(f float64) string { return strconv.FormatFloat(f, 'g', 6, 64) }
