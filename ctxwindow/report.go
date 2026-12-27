package ctxwindow

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// reportWidth is the width the probe's report wraps to. ccmorph-core has no
// terminal to ask, and 80 is the narrowest terminal a reader is likely to use,
// so every line fits there and on any wider one.
const reportWidth = 80

// plural is "1 model" and "3 models".
func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// wideRanges are the East Asian Wide (W) and Fullwidth (F) code points, which
// take two terminal cells each: the scripts and forms a model id, a profile
// name or a report sentence can carry.
var wideRanges = [][2]rune{
	{0x1100, 0x115F},   // Hangul Jamo initial consonants
	{0x2E80, 0x303E},   // CJK radicals, Kangxi, CJK symbols and punctuation
	{0x3041, 0x33FF},   // Hiragana, Katakana, Bopomofo, CJK compatibility
	{0x3400, 0x4DBF},   // CJK Unified Ideographs Extension A
	{0x4E00, 0x9FFF},   // CJK Unified Ideographs
	{0xA000, 0xA4CF},   // Yi
	{0xA960, 0xA97F},   // Hangul Jamo Extended-A
	{0xAC00, 0xD7A3},   // Hangul Syllables
	{0xF900, 0xFAFF},   // CJK Compatibility Ideographs
	{0xFE10, 0xFE19},   // Vertical forms
	{0xFE30, 0xFE6F},   // CJK Compatibility Forms, Small Form Variants
	{0xFF00, 0xFF60},   // Fullwidth Forms
	{0xFFE0, 0xFFE6},   // Fullwidth signs
	{0x16FE0, 0x16FE4}, // Ideographic symbols and punctuation
	{0x17000, 0x18CFF}, // Tangut
	{0x1B000, 0x1B2FF}, // Kana Supplement and Kana Extended-A
	{0x1F004, 0x1F004}, // Mahjong tile red dragon
	{0x1F0CF, 0x1F0CF}, // playing card black joker
	{0x1F18E, 0x1F18E},
	{0x1F191, 0x1F19A},
	{0x1F200, 0x1F2FF}, // Enclosed Ideographic Supplement
	{0x1F300, 0x1F64F}, // Misc Symbols and Pictographs, Emoticons
	{0x1F680, 0x1F6FF}, // Transport and Map Symbols
	{0x1F900, 0x1F9FF}, // Supplemental Symbols and Pictographs
	{0x1FA70, 0x1FAFF},
	{0x20000, 0x2FFFD}, // CJK Unified Ideographs Extension B-F
	{0x30000, 0x3FFFD}, // CJK Unified Ideographs Extension G-H
}

func wide(r rune) bool {
	for _, rg := range wideRanges {
		if r < rg[0] {
			return false
		}
		if r <= rg[1] {
			return true
		}
	}
	return false
}

// cells is how many terminal cells s takes: an East Asian wide or fullwidth
// rune takes two, a combining mark none, every other rune one. The report's
// wrapping and columns measure this, so a CJK model id keeps them aligned; a
// rune count made such a line twice as wide as the terminal (#449).
func cells(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r):
		case wide(r):
			n += 2
		default:
			n++
		}
	}
	return n
}

// wrapLine writes text as lines no wider than reportWidth cells. It breaks
// only at spaces, so no word is split, and starts continuations with cont. A
// word longer than the line stays whole on a line of its own.
func wrapLine(w io.Writer, text, first, cont string) {
	words := strings.Fields(text)
	if len(words) == 0 {
		fmt.Fprintln(w, strings.TrimRight(first, " "))
		return
	}
	line := first + words[0]
	for _, word := range words[1:] {
		if cells(line)+1+cells(word) <= reportWidth {
			line += " " + word
			continue
		}
		fmt.Fprintln(w, line)
		line = cont + word
	}
	fmt.Fprintln(w, line)
}

// ReportUnresolved says, under the profile's name, what the run looked for and
// did not find, then how to give those models a window. A model with no size
// still runs at Claude Code's default, so this is a result, not a failure.
func ReportUnresolved(w io.Writer, profile string, models []string) {
	wrapLine(w, fmt.Sprintf("%s: looked for context window sizes for %s and found none:",
		profile, plural(len(models), "model")), "", "  ")
	wrapLine(w, strings.Join(models, ", "), "  ", "  ")
	wrapLine(w, "Neither the gateway nor the model catalogue publishes a size.", "  ", "  ")
	wrapLine(w, fmt.Sprintf("The profile still works: Claude Code runs a model with no size at its %s-token default.",
		Commas(CCDefaultWindow)), "  ", "  ")
	wrapLine(w, "To set a size (free):", "  ", "  ")
	// Name the one model when the whole command still fits; otherwise keep the
	// placeholder, so the line teaches the shape without wrapping mid-command.
	model := "<model>"
	if len(models) == 1 {
		free := "    ccmorph models context " + profile + " " + models[0] + " <tokens>"
		if cells(free) <= reportWidth {
			model = models[0]
		}
	}
	wrapLine(w, "ccmorph models context "+profile+" "+model+" <tokens>", "    ", "      ")

}

// reportNotes prints the notes every tried profile collected, in the report's
// per-profile words. It is for an exit that never reaches reportProfiles: a
// cancelled or timed-out run still names what it had found so far (#554). A
// note about the whole run was printed as it happened and is not repeated.
func reportNotes(w io.Writer, tried []string, notes []Note) {
	for _, profile := range tried {
		printProfileNotes(w, profile, notes)
	}
}

// printProfileNotes prints one profile's notes, grouped by reason, then the
// models it could not size and how to size them. It reports whether it printed
// anything.
func printProfileNotes(w io.Writer, profile string, notes []Note) bool {
	printed := false
	var order []string
	subjects := map[string][]string{}
	for _, n := range notes {
		if n.Profile != profile || n.Reason == Unresolved {
			continue
		}
		if _, ok := subjects[n.Reason]; !ok {
			order = append(order, n.Reason)
		}
		subjects[n.Reason] = append(subjects[n.Reason], n.Subject)
	}
	for _, reason := range order {
		names := subjects[reason]
		switch {
		case len(names) > 1:
			sorted := append([]string(nil), names...)
			sort.Strings(sorted)
			shown := strings.Join(sorted[:min(4, len(sorted))], ", ")
			if len(sorted) > 4 {
				shown += fmt.Sprintf(", and %d more", len(sorted)-4)
			}
			wrapLine(w, fmt.Sprintf("%s: %s (%d): %s", profile, reason, len(sorted), shown), "", "  ")
		case names[0] == profile:
			wrapLine(w, profile+": "+reason, "", "  ")
		default:
			wrapLine(w, profile+": "+names[0]+": "+reason, "", "  ")
		}
		printed = true
	}
	var unknown []string
	seen := map[string]bool{}
	for _, n := range notes {
		if n.Profile == profile && n.Reason == Unresolved && !seen[n.Subject] {
			seen[n.Subject] = true
			unknown = append(unknown, n.Subject)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		ReportUnresolved(w, profile, unknown)
		printed = true
	}
	return printed
}

// reportProfiles prints one result group per profile, in the order the run
// tried them, each starting with the profile's name. Notes about the whole run
// (no profile) were printed as they happened and are not repeated here.
//
// sized counts the profile's models with a window. checked is nil for a run
// that saved its values (Commit already gave each profile its summary) and
// holds, per profile, how many values would change for --check, which saves
// nothing and so must say its own result.
func reportProfiles(w io.Writer, tried []string, notes []Note, sized, checked map[string]int) {
	for _, profile := range tried {
		printed := printProfileNotes(w, profile, notes)
		if n := sized[profile]; n > 0 {
			// --check writes nothing, so its per-profile result is this line,
			// printed even beside a note; the save path has already said the
			// same thing in Commit (#449).
			if checked == nil {
				continue
			}
			if changed := checked[profile]; changed > 0 {
				wrapLine(w, fmt.Sprintf("%s: found context window sizes for %s; %d would change.",
					profile, plural(n, "model"), changed), "", "  ")
			} else {
				wrapLine(w, fmt.Sprintf("%s: found context window sizes for %s; no changes.",
					profile, plural(n, "model")), "", "  ")
			}
			continue
		}
		if printed {
			// Notes already say what this profile's run was; there is no result
			// line left to print.
			continue
		}
		wrapLine(w, profile+": found no models to look up.", "", "  ")
	}
}

// NoProfilesMsg is shared by discovery and other profile commands.
const NoProfilesMsg = "No profiles yet — run: ccmorph add <name>"

// Finish reports the result and saves it unless this is a check. The save
// shares the discovery deadline, including time waiting on profile locks.
func (result Run) Finish(sigctx context.Context, checkOnly bool, stdout, errw io.Writer) int {
	tried, notes := result.Profiles, result.Notes
	if len(tried) == 0 {
		if len(confScan(StateDir())) == 0 {
			fmt.Fprintln(errw, NoProfilesMsg)
		} else {
			fmt.Fprintln(errw, "Nothing to probe.")
		}
		return 0
	}
	if sigctx.Err() != nil {
		reportNotes(errw, tried, notes)
		return 130
	}
	baseline := result.Baseline
	unknown := slices.ContainsFunc(notes, func(n Note) bool { return n.Reason == Unresolved })

	// A profile is sized when it has at least one window to save; one with none
	// still gets its own group in the report.
	sized := map[string]int{}
	for scoped := range result.Values {
		profile, _, _ := strings.Cut(scoped, ":")
		sized[profile]++
	}

	if len(result.Values) == 0 {
		reportProfiles(errw, tried, notes, sized, nil)
		// A model with no size is a result: it runs at Claude Code's default.
		// A note that Failed means the lookup itself broke, and that is exit 1.
		for _, n := range notes {
			if n.Failed {
				return 1
			}
		}
		return 0
	}

	if checkOnly {
		changed := map[string]int{}
		for _, k := range slices.Sorted(maps.Keys(result.Values)) {
			v := result.Values[k]
			if b, ok := baseline[k]; !ok || b != v {
				before := "None"
				if ok {
					before = fmt.Sprint(b)
				}
				fmt.Fprintf(stdout, "DRIFT %s: %s -> %d\n", k, before, v)
				profile, _, _ := strings.Cut(k, ":")
				changed[profile]++
			}
		}
		if len(changed) == 0 && !unknown {
			fmt.Fprintln(stdout, "No context-limit changes found.")
		}
		reportProfiles(errw, tried, notes, sized, changed)
		switch {
		case len(changed) > 0:
			return 2
		case unknown:
			return 1
		}
		return 0
	}

	remaining := result.deadline - time.Since(result.started).Seconds()
	if remaining <= 0 {
		reportNotes(errw, tried, notes)
		fmt.Fprintln(errw, "deadline reached before profile write; existing values left unchanged")
		return 1
	}
	ctx, cancel := context.WithTimeout(sigctx, time.Duration(remaining*float64(time.Second)))
	defer cancel()
	committed, cut := Commit(ctx, result.Values, baseline, result.Identities, result.Sources)
	if sigctx.Err() != nil {
		reportNotes(errw, tried, notes)
		fmt.Fprintln(errw, "interrupted; completed profile updates were kept")
		return 130
	}
	if cut {
		reportNotes(errw, tried, notes)
		fmt.Fprintln(errw, "Save deadline reached; completed profile updates were kept, and no partial files were written.")
		return 1
	}
	// What happened, THEN what is still open and how to close it.
	reportProfiles(errw, tried, notes, sized, nil)
	// A run that sized something keeps the exit it had: unsized models are
	// reported, but only a run that found no sizes at all (above) treats them
	// as the result rather than an unfinished lookup. A failed save is a
	// failure either way.
	if committed != 0 || unknown {
		return 1
	}
	return 0
}
