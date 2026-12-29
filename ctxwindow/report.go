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

	"github.com/akleizor/ccmorph/util/paths"
)

// reportWidth is the report's terminal-cell budget.
const reportWidth = 80

// plural is "1 model" and "3 models".
func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// wideRanges covers East Asian wide and fullwidth terminal glyphs.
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

// cells counts wide runes twice and combining marks zero times.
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

// wrapLine breaks at spaces and leaves a too-long word on its own line.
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

// ReportUnresolved explains metadata gaps and the manual override.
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

// reportNotes prints partial profile results on an early exit.
func reportNotes(w io.Writer, tried []string, notes []Note) {
	for _, profile := range tried {
		printProfileNotes(w, profile, notes)
	}
}

// printProfileNotes groups a profile's notes by reason and reports if it printed any.
func printProfileNotes(w io.Writer, profile string, notes []Note) bool {
	var order []string
	subjects := map[string][]string{}
	for _, n := range notes {
		if n.Profile != profile {
			continue
		}
		if _, ok := subjects[n.Reason]; !ok && n.Reason != Unresolved {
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
	}
	unknown := subjects[Unresolved]
	if len(unknown) > 0 {
		sort.Strings(unknown)
		ReportUnresolved(w, profile, slices.Compact(unknown))
	}
	return len(subjects) > 0
}

// reportProfiles groups results in attempted order. checked is nil on save
// because Commit printed the sized profiles already.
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
		if !printed {
			wrapLine(w, profile+": found no models to look up.", "", "  ")
		}
	}
}

// NoProfilesMsg is shared by discovery and other profile commands.
const NoProfilesMsg = "No profiles yet — run: ccmorph add <name>"

func (result Run) finishCheckOnly(sized map[string]int, unknown bool, stdout, errw io.Writer) int {
	changed := map[string]int{}
	for _, k := range slices.Sorted(maps.Keys(result.Values)) {
		v := result.Values[k]
		if windowChanged(result.Baseline, k, v) {
			before := "None"
			if b, ok := result.Baseline[k]; ok {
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
	reportProfiles(errw, result.Profiles, result.Notes, sized, changed)
	switch {
	case len(changed) > 0:
		return 2
	case unknown:
		return 1
	}
	return 0
}

// Finish reports the result and saves it unless this is a check. The save
// shares the discovery deadline, including time waiting on profile locks.
func (result Run) Finish(sigctx context.Context, checkOnly bool, stdout, errw io.Writer) int {
	tried, notes := result.Profiles, result.Notes
	if len(tried) == 0 {
		if len(confScan(paths.ProfileRoot())) == 0 {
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
		return result.finishCheckOnly(sized, unknown, stdout, errw)
	}

	remaining := result.deadline - time.Since(result.started).Seconds()
	if remaining <= 0 {
		reportNotes(errw, tried, notes)
		fmt.Fprintln(errw, "deadline reached before profile write; existing values left unchanged")
		return 1
	}
	ctx, cancel := context.WithTimeout(sigctx, time.Duration(remaining*float64(time.Second)))
	defer cancel()
	committed, cut := Commit(ctx, result.Values, result.Baseline, result.Identities, result.Sources)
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

func pad(s string, width int) string {
	if n := cells(s); n < width {
		return s + strings.Repeat(" ", width-n)
	}
	return s
}

func padLeft(s string, width int) string {
	if n := cells(s); n < width {
		return strings.Repeat(" ", width-n) + s
	}
	return s
}

// Commit gives each profile its own write: no shared registry or cross-profile fallback.
func Commit(ctx context.Context, values map[string]int64, baseline map[string]int64, identities map[string]*Identity, sources map[string]obj) (code int, cut bool) {
	type batch struct {
		models, changes map[string]int64
		tags            map[string]obj
	}
	grouped := map[string]*batch{}
	var order []string
	for _, scoped := range slices.Sorted(maps.Keys(values)) {
		value := values[scoped]
		profile, model, _ := strings.Cut(scoped, ":")
		b := grouped[profile]
		if b == nil {
			b = &batch{map[string]int64{}, map[string]int64{}, map[string]obj{}}
			grouped[profile] = b
			order = append(order, profile)
		}
		b.models[model] = value
		if windowChanged(baseline, scoped, value) {
			b.changes[model] = value
		}
		if tag := sources[scoped]; tag != nil {
			b.tags[model] = tag
		}
	}
	failed := false
	for _, profile := range order {
		if ctx.Err() != nil {
			return 1, true
		}
		b := grouped[profile]
		saved, err := SaveDiscoveredCtx(ctx, profile, b.models, identities[profile], true, b.tags, nil)
		if err != nil {
			fmt.Fprintf(stderr, "ccmorph: %s\n", err)
			return 1, false
		}
		if !saved {
			if ctx.Err() != nil {
				return 1, true
			}
			wrapLine(stderr, fmt.Sprintf("%s: changed during discovery; its context window sizes were not saved", profile), "", "  ")
			failed = true
			continue
		}
		// "wrote 1 context entries to gateway.conf" answers a question nobody has;
		// say what is different from before the command ran.
		changed := b.changes
		if len(changed) == 0 {
			wrapLine(stderr, fmt.Sprintf("%s: found context window sizes for %s; all were already saved.",
				profile, plural(len(b.models), "model")), "", "  ")
			continue
		}
		wrapLine(stderr, fmt.Sprintf("%s: found context window sizes for %s; %d saved for new sessions:",
			profile, plural(len(b.models), "model"), len(changed)), "", "  ")
		for _, model := range slices.Sorted(maps.Keys(changed)) {
			note := ""
			if _, tagged := b.tags[model]; tagged {
				note = "  (catalogue estimate)"
			}
			row := fmt.Sprintf("  %s %s%s", pad(model, 30), padLeft(Commas(changed[model]), 11), note)
			if cells(row) <= reportWidth {
				fmt.Fprintln(stderr, row)
				continue
			}
			// A model id too long for the row goes on its own line, with its
			// size and provenance under it, so the id is never split.
			fmt.Fprintln(stderr, "  "+model)
			fmt.Fprintln(stderr, "    "+Commas(changed[model])+note)
		}
	}
	if failed {
		return 1, false
	}
	return 0, false
}

func windowChanged(baseline map[string]int64, key string, value int64) bool {
	old, present := baseline[key]
	return !present || old != value
}
