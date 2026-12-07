package cli

import (
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fit cuts on whole characters (valid UTF-8) and marks the cut with an ellipsis.
func TestFitCutsWholeCharacters(t *testing.T) {
	if got := fit("Sign-in method — demo", 18); got != "Sign-in method — …" {
		t.Fatalf("fit = %q", got)
	}
	if got := fit("short", 18); got != "short" {
		t.Fatalf("fit = %q", got)
	}
}

// fit ends on a whole word when one fits before the width, so a cut row never
// ends in half a word (#369); the space before the ellipsis stays, and a single
// long word still hard-cuts, because a narrower lie would be worse.
func TestFitEndsOnAWholeWord(t *testing.T) {
	if got := fit("install cliproxyapi", 12); got != "install …" {
		t.Fatalf("fit = %q", got)
	}
	// The More sign-ins row's detail — the real one, whose names #366 made
	// too long for any 80-column budget — at the native menu's 60-cell detail
	// budget and the numbered list's 57: each cut lands after a whole name,
	// never inside one.
	if got := fit(browserLogins+" (cliproxyapi)", 60); got != "Antigravity, Codex, Devin, Kimi For Coding (global), Kimi …" {
		t.Fatalf("fit = %q", got)
	}
	if got := fit(browserLogins+" (cliproxyapi)", 57); got != "Antigravity, Codex, Devin, Kimi For Coding (global), …" {
		t.Fatalf("fit = %q", got)
	}
	if got := fit("cliproxyapi", 6); got != "clipr…" {
		t.Fatalf("fit = %q", got)
	}
}

// moreLine names the rows a native menu's window cuts, and keeps its line even
// when that side cuts nothing, so the menu keeps one shape while it scrolls.
func TestMoreLineNamesTheCutAndKeepsItsShape(t *testing.T) {
	plain := uiTheme{}
	if got := plain.moreLine("↓", 9); got != "\033[2K"+"  "+"↓ 9 more" {
		t.Fatalf("moreLine = %q", got)
	}
	if got := plain.moreLine("↑", 0); got != "\033[2K" {
		t.Fatalf("blank edge = %q", got)
	}
}

// fzfAtLeast gates the scrollbar, the Home/End jump and the adaptive window on
// the fzf release that added them, and keeps an unreadable version conservative.
func TestFzfAtLeast(t *testing.T) {
	for _, tc := range []struct {
		version    string
		at36, at71 bool
	}{
		{"0.75.0 (brew)\n", true, true},
		{"0.71.0\n", true, true},
		{"0.70.0 (fd)\n", true, false},
		{"0.36.0\n", true, false},
		{"0.35.1 (homebrew)\n", false, false},
		{"0.29.0\n", false, false},
		{"1.2.3\n", true, true},
		{"", false, false},
		{"not a version", false, false},
	} {
		if got := fzfAtLeast(tc.version, 36); got != tc.at36 {
			t.Errorf("fzfAtLeast(%q, 36) = %v, want %v", tc.version, got, tc.at36)
		}
		if got := fzfAtLeast(tc.version, 71); got != tc.at71 {
			t.Errorf("fzfAtLeast(%q, 71) = %v, want %v", tc.version, got, tc.at71)
		}
	}
}

func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// An fzf too old for the scrollbar gets a window sized by ccmorph: the whole
// list when the terminal allows it, and a header that says rows are cut when
// not. Every version cycles; a newer one gets the scrollbar and the Home/End
// jump (#278).
func TestFzfArgsNeverHideRowsSilently(t *testing.T) {
	cut := "More rows than fit here:"
	old := fzfArgs("0.35.1 (homebrew)\n", 19, 45, "Provider", nil)
	if flagValue(old, "--height") != "24" || !strings.HasPrefix(flagValue(old, "--header"), "↑/↓ Move") {
		t.Errorf("a list that fits gets a window of rows+5: %v", old)
	}
	if !strings.Contains(strings.Join(old, " "), "--cycle") || strings.Contains(strings.Join(old, " "), "--scrollbar") ||
		strings.Contains(strings.Join(old, " "), "end:last") {
		t.Errorf("old fzf cycles and gets no flags it lacks: %v", old)
	}
	tight := fzfArgs("0.29.0\n", 19, 24, "Provider", nil)
	if flagValue(tight, "--height") != "23" || !strings.HasPrefix(flagValue(tight, "--header"), cut) {
		t.Errorf("a list the terminal cannot hold must say rows are cut: %v", tight)
	}
	if got := flagValue(fzfArgs("", 3, 24, "P", nil), "--height"); got != "8" {
		t.Errorf("an unreadable version is treated as old: height %q", got)
	}
	mid := fzfArgs("0.40.0\n", 19, 45, "Provider", nil)
	if flagValue(mid, "--height") != "45%" || !strings.Contains(strings.Join(mid, " "), "--scrollbar") ||
		!strings.Contains(strings.Join(mid, " "), "home:first,end:last") {
		t.Errorf("0.40 gets the scrollbar and jump, not the adaptive window: %v", mid)
	}
	if got := flagValue(fzfArgs("0.75.0\n", 19, 45, "P", nil), "--height"); got != "~-1" {
		t.Errorf("0.75 grows the window to the list: %q", got)
	}
	for _, v := range []string{"", "0.29.0\n", "0.40.0\n", "0.75.0\n"} {
		if !strings.Contains(strings.Join(fzfArgs(v, 3, 24, "P", nil), " "), "--no-hscroll") {
			t.Errorf("fzf %q may scroll a row sideways on a match until only its id's tail shows (#385)", v)
		}
	}
	for lines := 6; lines <= 60; lines++ {
		for n := 1; n <= 40; n++ {
			args := fzfArgs("0.29.0\n", n, lines, "P", nil)
			h, _ := strconv.Atoi(flagValue(args, "--height"))
			says := strings.HasPrefix(flagValue(args, "--header"), cut)
			if (n+fzfChrome > h) != says {
				t.Fatalf("n=%d lines=%d: height %d, header says cut = %v", n, lines, h, says)
			}
			if h > lines-1 {
				t.Fatalf("n=%d lines=%d: window %d overflows the terminal", n, lines, h)
			}
		}
	}
}

func TestFzfBackHintSurvivesRightClippingIssue1245(t *testing.T) {
	for _, tc := range []struct {
		name, version, lead string
		n                   int
	}{
		{"modern", "0.36.0", "↑/↓ Move · Home/End Jump", 19},
		{"adaptive", "0.71.0", "↑/↓ Move · Home/End Jump", 19},
		{"old fits", "0.35.1", "↑/↓ Move", 8},
		{"old cut", "0.35.1", "More rows than fit here: ↑/↓ scroll", 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.lead + " · Type to filter · Enter Select"
			ordinary := fzfArgs(tc.version, tc.n, 24, "Model", nil)
			if got, want := flagValue(ordinary, "--header"), body+" · Esc Cancel"; got != want {
				t.Errorf("ordinary header = %q, want %q", got, want)
			}
			back := fzfArgsBack(true, tc.version, tc.n, 24, "Model", nil)
			header := flagValue(back, "--header")
			if got := fit(header, 56); !strings.HasPrefix(got, "Esc Back · "+tc.lead) {
				t.Errorf("visible header in a 60-column terminal with border and padding = %q; want Esc Back and %q", got, tc.lead)
			}
			if strings.Contains(strings.Join(ordinary, " "), "--expect") || back[len(back)-1] != "--expect=esc" {
				t.Errorf("only Back may intercept Escape: ordinary=%v, Back=%v", ordinary, back)
			}
		})
	}
}

// A receipt never cuts its choice, and never squeezes out its question: the
// question yields space first, the choice survives whole. A summary line that
// ellipsizes half of what was picked names less than the picker above it did,
// and one that drops the question names nothing it answered (#361).
func TestReceiptNeverCutsTheChoiceIssue361(t *testing.T) {
	plain := uiTheme{}
	long := "https://a-very-long-endpoint.example.com:8443/v1/messages"
	got := plain.receiptLine("Provider — eps", long, 40)
	if !strings.Contains(got, long) || strings.Contains(got, "…") {
		t.Fatalf("receiptLine = %q, want the whole choice %q", got, long)
	}
	if !strings.HasPrefix(got, "  Provider — eps › ") {
		t.Fatalf("receiptLine = %q, want the question to lead when the choice outgrows the line", got)
	}
	// A 120-cell answer on a 100-column line: the question stays whole and the
	// answer wraps beneath it — cut or question-less are both wrong.
	if got, want := plain.receiptLine("Value: ", strings.Repeat("a", 120), 100), "  Value: › "+strings.Repeat("a", 120); got != want {
		t.Fatalf("receiptLine = %q, want %q", got, want)
	}
	// When the line cannot hold both, the title is what gives way — down to
	// receiptTitleFloor, no further.
	if got := plain.receiptLine("Provider — a-long-name", "eps", 20); got != "  Provider — … › eps" {
		t.Fatalf("narrow receiptLine = %q, want %q", got, "  Provider — … › eps")
	}
	// A choice that fits a line of its own but not beside the question breaks
	// onto it: no line outgrows the terminal, and the choice is whole.
	got = plain.receiptLine("A heading far wider than this pane", "A fairly long option label", 30)
	if want := "  A heading far wider than …" + " ›\n" + "  A fairly long option label"; got != want {
		t.Fatalf("narrow receiptLine = %q, want %q", got, want)
	}
	for _, line := range strings.Split(got, "\n") {
		if cells(line) > 30 {
			t.Fatalf("line %q is %d cells, want at most 30", line, cells(line))
		}
	}
	// A typed question ends in ": ": its space does not double the receipt's.
	if got := plain.receiptLine("Value: ", "an-answer", 100); got != "  Value: › an-answer" {
		t.Fatalf("receiptLine = %q, want %q", got, "  Value: › an-answer")
	}
}

// An answered search picker leaves one line that names the choice: the row's
// own label, not the description fzf padded onto it — the picker already
// showed the description, and the receipt cut it mid-phrase (#361).
func TestSearchReceiptNamesTheLabelNotTheDescriptionIssue361(t *testing.T) {
	// The person's path: a terminal is there to answer, so the picker runs.
	oldProbe := pickerHasTerminal
	pickerHasTerminal = func() bool { return true }
	t.Cleanup(func() { pickerHasTerminal = oldProbe })
	dir := t.TempDir()
	// Pure builtins: PATH holds only this dir, so the fake must not call out
	// to head or cat. It answers fzf by printing stdin's first row.
	fzf := "#!/bin/sh\nIFS= read -r line\nprintf '%s\\n' \"$line\"\n"
	if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(fzf), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TERM", "xterm")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	v, rc := uiSelect("search", "Provider — eps", "custom\tCustom endpoint\tAnthropic or any gateway URL", "")
	os.Stderr = old
	w.Close()
	b, _ := io.ReadAll(r)
	r.Close()
	if rc != 0 || v != "custom" {
		t.Fatalf("uiSelect = (%q, %d), want (\"custom\", 0)", v, rc)
	}
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("the answer is %d lines, want the one receipt line: %q", n, b)
	}
	if !strings.Contains(string(b), "Custom endpoint") || strings.Contains(string(b), "Anthropic or any gateway") {
		t.Fatalf("the receipt must name the label and not the description: %q", b)
	}
}

// One very long model id must not take the width from every row of a search
// picker (#385). The rows were padded to the longest id, so a single outlier
// pushed every name past fzf's window: fzf answered with two dots where the
// name was, and a match typed in a name scrolled the row sideways until only
// the id's tail showed. Now only an id past half the room a row has inside
// the window is cut, keeping what tells it from the others; every name
// reaches fzf whole, and fzf never scrolls a row sideways.
func TestSearchRowsKeepNamesBesideOneLongIDIssue385(t *testing.T) {
	plain := uiTheme{}
	// The gateway of #385: many models whose ids are ~30 cells, one 92.
	long := "anthropic/model-040-instruct-preview-" + strings.Repeat("x", 55)
	rows := []string{
		"@custom\tEnter a custom model ID…",
		"anthropic/model-008-instruct\tanthropic/model-008-instruct\tAnthropic Model 8 Instruct",
		"openai/model-137-instruct\topenai/model-137-instruct\tOpenai/Model 137 Instruct",
		long + "\t" + long + "\tAnthropic Model 40 Preview",
	}
	for _, columns := range []int{110, 80} {
		rendered := plain.searchRows(rows, columns)
		if len(rendered) != len(rows) {
			t.Fatalf("columns %d: searchRows gave %d rows, want %d", columns, len(rendered), len(rows))
		}
		for _, row := range rendered {
			id, display, _ := strings.Cut(row, "\t")
			// fzf draws a row inside its window's borders, behind the pointer
			// and the scrollbar, and with --no-hscroll never scrolls it: a
			// person sees the first columns-6 cells, one a rune here (#385).
			seen := string([]rune(display)[:min(columns-6, len([]rune(display)))])
			switch id {
			case "anthropic/model-008-instruct", "openai/model-137-instruct":
				if !strings.Contains(seen, id) {
					t.Errorf("columns %d: a short id is shortened: %q", columns, seen)
				}
				name := map[string]string{
					"anthropic/model-008-instruct": "Anthropic Model 8 Instruct",
					"openai/model-137-instruct":    "Openai/Model 137 Instruct",
				}[id]
				if !strings.Contains(seen, name) {
					t.Errorf("columns %d: the name is not whole in sight beside a short id: %q", columns, seen)
				}
			case long:
				if strings.Contains(seen, long) {
					t.Errorf("columns %d: the one very long id is not shortened: %q", columns, seen)
				}
				// It parts from anthropic/model-008-instruct at "4".
				if !strings.HasPrefix(seen, "anthropic/model-04") || !strings.Contains(seen, "…") {
					t.Errorf("columns %d: the cut id must keep its head past where it differs and show …: %q", columns, seen)
				}
				if !strings.Contains(display, long) {
					t.Errorf("columns %d: the whole id must stay in the row, past the window's edge, for a search to match: %q", columns, display)
				}
			case "@custom":
				if !strings.Contains(seen, "Enter a custom model ID…") {
					t.Errorf("columns %d: the custom row is cut: %q", columns, seen)
				}
			}
		}
	}
}

// A cut id keeps in sight the part that tells it from the other ids (#385).
// Ids that share a long head and differ only at the end lost their ends to a
// cut that kept the head alone: two rows with the same name beside them read
// the same. Each pair below must read differently at 80 and 110 columns, an
// id that fits must stay whole, and a cut one must show "…".
func TestCutIDKeepsWhatTellsIDsApartIssue385(t *testing.T) {
	head := "gateway/team/" + strings.Repeat("shared-prefix-", 4)
	mid := "vendor/" + strings.Repeat("x", 30)
	k, z := strings.Repeat("k", 40), strings.Repeat("z", 40)
	twin, tail := "gateway/team/"+strings.Repeat("shared-prefix-", 2), strings.Repeat("shared-tail-", 4)
	gate, shared := "gateway/team/"+strings.Repeat("x", 24), strings.Repeat("shared-", 6)
	cases := []struct {
		name string
		ids  []string
	}{
		{"differ at the end", []string{head + "instruct", head + "reasoning"}},
		{"differ at the start", []string{"anthropic/" + strings.Repeat("y", 70) + "-a", "openai/" + strings.Repeat("y", 70) + "-a"}},
		{"differ in the middle", []string{mid + "-alpha-" + strings.Repeat("y", 30), mid + "-gamma-" + strings.Repeat("y", 30)}},
		{"differ past a short twin", []string{"anthropic/model-040-instruct-preview-" + strings.Repeat("x", 55), "anthropic/model-040-instruct"}},
		// Two places no head and tail reach together: the middle (v1 or v2) and
		// the end (instruct or reasoning), or the start and the middle.
		{"differ in the middle and at the end", []string{
			twin + "v1/" + tail + "instruct", twin + "v2/" + tail + "instruct",
			twin + "v1/" + tail + "reasoning", twin + "v2/" + tail + "reasoning"}},
		{"differ at the start and in the middle", []string{
			"anthropic/" + k + "v1/" + z, "openai/" + k + "v1/" + z,
			"anthropic/" + k + "v2/" + z, "openai/" + k + "v2/" + z}},
		// No place tells these two apart but their length.
		{"one the other repeated", []string{strings.Repeat("model-", 20), strings.Repeat("model-", 21)}},
		// Beside them one that differs from the shorter at character 60 alone:
		// cut on its own, it read like a repeated id, and the column grew.
		{"one the other repeated beside one that differs once", []string{
			strings.Repeat("model-", 20), strings.Repeat("model-", 21),
			strings.Repeat("model-", 10) + "Xodel-" + strings.Repeat("model-", 9)}},
		{"three differ in the middle", []string{"a/" + k + "1" + z, "a/" + k + "2" + z, "a/" + k + "3" + z}},
		// The head reaches v1 or v2 only past 38 characters, and the tails are
		// one shared run: no head and tail part these four, and a search for
		// a shape with a window in the middle gave up and cut them alike.
		{"differ in the middle twice past a long head", []string{
			gate + "v1/" + shared + "instruct/" + shared, gate + "v2/" + shared + "instruct/" + shared,
			gate + "v1/" + shared + "reasoning/" + shared, gate + "v2/" + shared + "reasoning/" + shared}},
	}
	for _, c := range cases {
		rows := []string{"anthropic/model-008-instruct\tanthropic/model-008-instruct\tSame Owner"}
		for _, id := range c.ids {
			rows = append(rows, id+"\t"+id+"\tSame Owner")
		}
		for _, columns := range []int{80, 110} {
			given := columnWidth(labelWidth(rows, "labels"), max(1, columns-fzfRowChrome))
			labels, width := idColumn(rows, "labels", given)
			if width != given {
				t.Errorf("%s, %d columns: the column grew from %d to %d cells", c.name, columns, given, width)
			}
			reads := map[string]string{}
			for i, r := range labels {
				id, shown := rowID(rows[i]), rowID(r)
				if cells(shown) > width {
					t.Errorf("%s, %d columns: %q is %d cells, the column %d", c.name, columns, shown, cells(shown), width)
				}
				if cells(id) <= width && shown != id {
					t.Errorf("%s, %d columns: an id that fits is cut: %q", c.name, columns, shown)
				}
				if cells(id) > width && !strings.Contains(shown, "…") {
					t.Errorf("%s, %d columns: a cut id must show …: %q", c.name, columns, shown)
				}
				if other, ok := reads[shown]; ok {
					t.Errorf("%s, %d columns: %q and %q both read %q", c.name, columns, other, id, shown)
				}
				reads[shown] = id
			}
		}
	}
}

// A cut id keeps in sight the text that tells it from an id shown whole
// (#385). At 80 columns, beside a 33-cell "v1" sibling of the same name, a
// 92-cell CJK id lost the "v2" that tells the two apart: the cut was a head
// and a tail in runes, and the marker sat between them. One CJK rune is two
// cells, so the head and tail are taken in cells, and the places a cut id
// differs from every other id — the one shown whole too — stay in sight.
func TestCutIDKeepsWhatTellsItFromAnUncutSiblingIssue385(t *testing.T) {
	for _, c := range []struct{ name, sibling, long string }{
		// The 92-cell model of the report: the marker just past the head the
		// old rune budget chose.
		{"v2 past a short head", "vendor/" + strings.Repeat("日", 4) + "v1" + strings.Repeat("日", 5) + "-chatx",
			"vendor/" + strings.Repeat("日", 4) + "v2" + strings.Repeat("日", 35) + "-chat"},
		// The marker deeper in, where only a window keeps it in sight.
		{"v2 past a long head", "vendor/" + strings.Repeat("日", 9) + "xv1-chat",
			"vendor/" + strings.Repeat("日", 9) + "xv2" + strings.Repeat("日", 29) + "-chat"},
	} {
		ids := []string{"openai/model-137-instruct", c.sibling, c.long}
		rows := make([]string, 0, len(ids))
		for _, id := range ids {
			rows = append(rows, id+"\t"+id+"\tSame Owner")
		}
		for _, columns := range []int{80, 110} {
			given := columnWidth(labelWidth(rows, "labels"), max(1, columns-fzfRowChrome))
			if _, width := idColumn(rows, "labels", given); width != given {
				t.Errorf("%s, %d columns: the column grew from %d to %d cells", c.name, columns, given, width)
			}
			seen := map[string]string{}
			for i, row := range (uiTheme{}).searchRows(rows, columns) {
				_, display, _ := strings.Cut(row, "\t")
				// A person sees the first columns-6 cells, one a rune here.
				shown := string([]rune(display)[:min(columns-6, len([]rune(display)))])
				if other, ok := seen[shown]; ok && other != ids[i] {
					t.Errorf("%s, %d columns: %q and %q both show %q", c.name, columns, other, ids[i], shown)
				}
				seen[shown] = ids[i]
				if !strings.Contains(shown, "Same Owner") {
					t.Errorf("%s, %d columns: the name beside %q is out of sight: %q", c.name, columns, ids[i], shown)
				}
				switch ids[i] {
				case c.sibling:
					if !strings.Contains(shown, c.sibling) {
						t.Errorf("%s, %d columns: the sibling that fits is cut: %q", c.name, columns, shown)
					}
				case c.long:
					if strings.Contains(shown, c.long) || !strings.Contains(shown, "…") {
						t.Errorf("%s, %d columns: the long id is not cut: %q", c.name, columns, shown)
					}
					if !strings.Contains(shown, "v2") {
						t.Errorf("%s, %d columns: the mark that tells it from its v1 sibling is out of sight: %q", c.name, columns, shown)
					}
				}
			}
		}
	}
}

// A search finds what the window cuts (#385). fzf searches only the text it
// shows — never a field --with-nth hides — so a name cut before fzf could not
// be found by its last word, and a cut id not by the part the cut took. Real
// fzf filters the rows of an 80-column terminal; skipped where fzf is absent.
func TestSearchFindsWhatTheWindowCutsIssue385(t *testing.T) {
	fzf, err := exec.LookPath("fzf")
	if err != nil {
		t.Skip("fzf is not installed")
	}
	// fzf must read the fixture as the production call leaves it: the
	// defaults a person set for their own fzf are cleared there
	// (FZF_DEFAULT_OPTS, FZF_DEFAULT_OPTS_FILE), and a --read0 among them
	// would make this fixture one record (#385).
	t.Setenv("FZF_DEFAULT_OPTS", "")
	t.Setenv("FZF_DEFAULT_OPTS_FILE", "")
	long := "anthropic/model-040-instruct-preview-" + strings.Repeat("x", 55)
	rows := []string{
		"@custom\tEnter a custom model ID…",
		"anthropic/model-008-instruct\tanthropic/model-008-instruct\tAnthropic Model 8 Instruct",
		"openai/model-137-instruct\topenai/model-137-instruct\tOpenai Model 137 Instruct specialized",
		long + "\t" + long + "\tAnthropic Model 40 Preview",
	}
	in := strings.Join((uiTheme{}).searchRows(rows, 80), "\n") + "\n"
	for query, want := range map[string]string{"specialized": "openai/model-137-instruct", long: long} {
		cmd := exec.Command(fzf, append(fzfArgs(fzfVersion(fzf), len(rows), 24, "P", nil), "--filter", query)...)
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Errorf("fzf finds no row for %q: %v", query, err)
			continue
		}
		if lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); len(lines) != 1 || rowID(lines[0]) != want {
			t.Errorf("fzf for %q gave %q, want the one row of %s", query, out, want)
		}
	}
}

// The line an answered model pick leaves behind names the id alone: fzf prints
// the chosen row back with the id column's padding and the name beside it, and
// a receipt that echoed that line ended in a stray ellipsis where the name was
// (#385). The receipt names the row's own id — as for every label since #361;
// this pins it for the long-id row that carries the padding.
func TestSearchReceiptNamesTheIDOnALongPaddedRowIssue385(t *testing.T) {
	// The person's path: a terminal is there to answer, so the picker runs.
	oldProbe := pickerHasTerminal
	pickerHasTerminal = func() bool { return true }
	t.Cleanup(func() { pickerHasTerminal = oldProbe })
	dir := t.TempDir()
	// Pure builtins: PATH holds only this dir. The fake answers fzf with the
	// last row on stdin — the long id's, padded the way fzf echoes it.
	fzf := "#!/bin/sh\nwhile IFS= read -r line; do row=$line; done\nprintf '%s\\n' \"$row\"\n"
	if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(fzf), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TERM", "xterm")
	long := "anthropic/model-040-instruct-preview-" + strings.Repeat("x", 55)
	rows := strings.Join([]string{
		"anthropic/model-008-instruct\tanthropic/model-008-instruct\tAnthropic Model 8 Instruct",
		long + "\t" + long + "\tAnthropic Model 40 Preview",
	}, "\n")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	v, rc := uiSelect("search", "Default model — many", rows, "")
	os.Stderr = old
	w.Close()
	b, _ := io.ReadAll(r)
	r.Close()
	if rc != 0 || v != long {
		t.Fatalf("uiSelect = (%q, %d), want (%q, 0)", v, rc, long)
	}
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("the answer is %d lines, want the one receipt line: %q", n, b)
	}
	if !strings.Contains(string(b), "Default model — many › "+long) {
		t.Fatalf("the receipt must name the whole id: %q", b)
	}
	if strings.Contains(string(b), "…") || strings.Contains(string(b), "Anthropic Model 40") {
		t.Fatalf("the receipt must carry no stray ellipsis and no name from the padded echo: %q", b)
	}
	// On the 110-column terminal of #385 the question is what yields space to
	// the 92-cell id — never the id — so the line the person keeps ends in the
	// whole id, no stray ellipsis where the padded echo was cut in 0.5.8.
	if got, want := (uiTheme{}).receiptLine("Default model — many", long, 110), "  Default … › "+long; got != want {
		t.Fatalf("receiptLine = %q, want %q", got, want)
	}
}

// typedLines is the height of an answered prompt's last line: "❯ " plus the
// echoed cells, wrapped at the terminal's width. Reaching the last column is
// not a wrap — the next character is — so the erase that folds the question
// counts every line the answer touched (#361).
func TestTypedLinesCountsTheWrap(t *testing.T) {
	for _, tc := range []struct{ echoed, columns, want int }{
		{0, 100, 1}, {97, 100, 1}, {98, 100, 1}, {99, 100, 2}, {198, 100, 2}, {199, 100, 3},
		{0, 80, 1}, {78, 80, 1}, {79, 80, 2},
	} {
		if got := typedLines(tc.echoed, tc.columns); got != tc.want {
			t.Errorf("typedLines(%d, %d) = %d, want %d", tc.echoed, tc.columns, got, tc.want)
		}
	}
}

// The no-terminal picker path (GH-725): a `go test` process often has no
// terminal, but a developer's machine would let a real fzf find the terminal
// the test process lacks. So each case runs uiSelect in a child that has no
// controlling terminal at all (a session of its own), with a fixture fzf at
// the front of its PATH. In that state the picker must not be launched and an
// answer it could have printed is not a person's choice: every body below
// would answer, wait, fail or cancel if it were run, and the marker proves
// none of them ran — the refusal is the only possible pass.
func TestSearchPickerWithoutTerminalIssue725(t *testing.T) {
	// A version probe answers first: the picker asks fzf for its window size,
	// and a fixture that slept there would fail for the wrong reason. The
	// marker is written by any body that reaches the selection itself.
	mark := "[ \"${1:-}\" = --version ] && exit 0\n[ -n \"${_CCM725_MARKER:-}\" ] && printf invoked > \"$_CCM725_MARKER\""
	cases := []struct{ name, body string }{
		{"a picker that would answer without a terminal", mark + "\nprintf 'demo\\tDemo profile\\n'\n"},
		{"a picker that would wait for a key", mark + "\nexec sleep 30\n"},
		{"a picker that would fail the way fzf fails with no terminal", mark + "\nexit 2\n"},
		{"a picker that would read Esc as a cancel", mark + "\nexit 130\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "invoked")
			fake := "#!/bin/sh\n" + tc.body
			if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			out, stderr, code := runPickerChild(t, dir, marker)
			elapsed := time.Since(start)
			if code != 2 {
				t.Fatalf("uiSelect rc = %d, want 2 (the no-terminal refusal)\nstdout: %s\nstderr: %s", code, out, stderr)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("the picker ran with no terminal to answer it; it must not be launched")
			}
			if !strings.Contains(out+stderr, "ccmorph: selection needs a terminal; pass the value directly") {
				t.Fatalf("want the named refusal in output\nstdout: %s\nstderr: %s", out, stderr)
			}
			if !strings.Contains(out+stderr, "demo") {
				t.Fatalf("want the offered rows in the refusal\nstdout: %s\nstderr: %s", out, stderr)
			}
			if strings.Contains(out+stderr, "Cancelled") {
				t.Fatalf("a refusal is not a cancel\nstdout: %s\nstderr: %s", out, stderr)
			}
			if elapsed > 5*time.Second {
				t.Fatalf("the refusal took %s; no picker may be run or waited on", elapsed)
			}
		})
	}
}

// runPickerChild drives one uiSelect("search") in a child that has no
// controlling terminal (Setsid: the state the issue's scripts, pipes and CI
// jobs are in) and only the fixture fzf on PATH, and returns the child's
// stdout, stderr and exit code — the code uiSelect returned.
func runPickerChild(t *testing.T, pathDir, marker string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestSearchPickerWithoutTerminalChildHelper", "-test.v=false")
	cmd.Env = append(os.Environ(),
		"_CCM725_CHILD=1",
		"PATH="+pathDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"_CCM725_MARKER="+marker,
		"TERM=xterm",
	)
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	cmd.Stdin = devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return stdout.String(), stderr.String(), ee.ExitCode()
		}
		t.Fatalf("child: %v", err)
	}
	return stdout.String(), stderr.String(), 0
}

// TestSearchPickerWithoutTerminalChildHelper is the helper above's child: one
// uiSelect, its answer on stdout, its exit status the picker's rc.
func TestSearchPickerWithoutTerminalChildHelper(t *testing.T) {
	if os.Getenv("_CCM725_CHILD") != "1" {
		t.Skip("helper child: run by TestSearchPickerWithoutTerminalIssue725")
	}
	v, rc := uiSelect("search", "Profile", "demo\tDemo profile", "labels")
	fmt.Printf("choice=%s rc=%d\n", v, rc)
	os.Exit(rc)
}

// A numbered round is left as the receipt uiInput folded it to: one row, or
// two when the question and the answer cannot share a line. The erase before
// the next draw counts those rows, so a two-row receipt must not be taken for
// one — the list's heading would survive above the redrawn block (#449).
func TestReceiptHeightCountsTheFold(t *testing.T) {
	plain := uiTheme{}
	prompt := numberPrompt(2)
	if got := plain.receiptHeight(prompt, "1", 80); got != 1 {
		t.Fatalf("a one-line receipt is %d rows, want 1", got)
	}
	if got := plain.receiptHeight(prompt, strings.Repeat("m", 70), 80); got != 2 {
		t.Fatalf("a receipt that folds onto a second row is %d rows, want 2", got)
	}
	if got := plain.receiptHeight(prompt, "", 80); got != 1 {
		t.Fatalf("an empty answer leaves the question alone, want 1 row, got %d", got)
	}
}

// A search picker the person leaves (fzf answers Esc with exit 130) prints the
// one Cancelled line every picker answers with — not silence, not a usage line.
func TestSearchCancelPrintsTheOneCancelledLineIssue280(t *testing.T) {
	// The person's path: a terminal is there to answer, so the picker runs.
	oldProbe := pickerHasTerminal
	pickerHasTerminal = func() bool { return true }
	t.Cleanup(func() { pickerHasTerminal = oldProbe })
	dir := t.TempDir()
	fzf := "#!/bin/sh\nexit 130\n"
	if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(fzf), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TERM", "xterm")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	v, rc := uiSelect("search", "Profile", "demo\tDemo profile", "labels")
	os.Stderr = old
	w.Close()
	b, _ := io.ReadAll(r)
	r.Close()
	if rc != 1 || v != "" {
		t.Fatalf("uiSelect = (%q, %d), want (\"\", 1)", v, rc)
	}
	if n := strings.Count(string(b), "Cancelled"); n != 1 {
		t.Fatalf("stderr printed Cancelled %d times, want 1: %q", n, b)
	}
	if line := strings.TrimRight(string(b), "\n"); line != "  Cancelled" {
		t.Fatalf("stderr = %q, want the one line \"  Cancelled\"", b)
	}
}

// Issue #1245: a bare Esc on the wizard's child screen goes one screen back
// instead of throwing the whole command away. The fzf protocol behind that is
// --expect=esc: only a Back-enabled call gets the flag, and on those calls the
// raw first output line names the key — Enter answers it empty, Esc answers it
// "esc" (an fzf 0.29 emits the key and exits 1 when no row matched). Only the
// marker on those exits means Back: a 130 without it — an interrupt, a kill,
// a failed exec — stays the cancellation it always was, so no transient
// failure can reopen a screen. The default policy keeps every contract it had.
func TestWizardBackFzfIssue1245(t *testing.T) {
	oldProbe := pickerHasTerminal
	pickerHasTerminal = func() bool { return true }
	t.Cleanup(func() { pickerHasTerminal = oldProbe })
	dir := t.TempDir()
	logPath := filepath.Join(dir, "fzf.log")
	fake := "#!/bin/sh\nprintf '%s\\n' \"ARGS $*\" >> \"" + logPath + "\"\n" +
		"while IFS= read -r line; do :; done\n" +
		"case \"$FAKE_FZF_MODE\" in\n" +
		"  answer)    printf '\\nbeta\\tFake Beta description\\n' ;;\n" +
		"  plain)     printf 'beta\\tFake Beta description\\n' ;;\n" +
		"  esc0)      printf 'esc\\n'; exit 0 ;;\n" +
		"  esc1)      printf 'esc\\n'; exit 1 ;;\n" +
		"  escrow)    printf 'esc\\nbeta\\tFake Beta description\\n'; exit 0 ;;\n" +
		"  marked130) printf 'esc\\n'; exit 130 ;;\n" +
		"  unmarked)  exit 130 ;;\n" +
		"  fail)      printf 'boom\\n'; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TERM", "xterm")
	rows := "alpha\tFake Alpha description\nbeta\tFake Beta description"
	for _, tc := range []struct {
		mode      string
		back      bool
		wantV     string
		wantRc    int
		wantPrint string // "", "cancelled", "receipt" or "invalid"
	}{
		{"answer", true, "beta", 0, "receipt"},  // Enter: empty first line, then the row
		{"esc0", true, "", uiBack, ""},          // bare Esc: back, and nothing printed
		{"esc1", true, "", uiBack, ""},          // 0.29's no-match Esc: key, exit 1
		{"escrow", true, "", uiBack, ""},        // Esc beside a matched row: still Back
		{"marked130", true, "", 1, "cancelled"}, // a 130 is not Back, marked or not
		{"unmarked", true, "", 1, "cancelled"},  // an interrupt: no marker, no Back
		{"fail", true, "", 1, "cancelled"},      // a failed exec is not a Back
		{"plain", false, "beta", 0, "receipt"},  // default policy: unchanged answer
		{"esc0", false, "", 1, "invalid"},       // default policy: "esc" is no row — the unchanged refusal
		{"unmarked", false, "", 1, "cancelled"}, // default policy: the unmarked 130 still cancels
	} {
		t.Run(tc.mode+strconv.FormatBool(tc.back), func(t *testing.T) {
			t.Setenv("FAKE_FZF_MODE", tc.mode)
			os.Remove(logPath)
			var v string
			var rc int
			out := captureStderr(t, func() {
				v, rc = uiSelectBack(tc.back, "search", "Default model", rows, "labels")
			})
			if v != tc.wantV || rc != tc.wantRc {
				t.Fatalf("uiSelectBack(%v) = (%q, %d), want (%q, %d); stderr %q",
					tc.back, v, rc, tc.wantV, tc.wantRc, out)
			}
			switch tc.wantPrint {
			case "":
				if out != "" {
					t.Fatalf("Back prints neither Cancelled nor a receipt, got %q", out)
				}
			case "cancelled":
				if strings.Count(out, "Cancelled") != 1 {
					t.Fatalf("the leave must print the one Cancelled line: %q", out)
				}
			case "receipt":
				if strings.Contains(out, "Cancelled") || strings.Count(out, "\n") != 1 ||
					!strings.Contains(out, "Fake Beta") {
					t.Fatalf("the answer must leave the one receipt line: %q", out)
				}
			case "invalid":
				if strings.Contains(out, "Cancelled") || !strings.Contains(out, "invalid selection") {
					t.Fatalf("a payload naming no row keeps the unchanged refusal: %q", out)
				}
			}
			args := ""
			if b, err := os.ReadFile(logPath); err == nil {
				args = string(b)
			}
			if got := strings.Contains(args, "--expect=esc"); got != tc.back {
				t.Fatalf("--expect=esc present = %v, want %v: %s", got, tc.back, args)
			}
		})
	}
}

// numberWindow is how the numbered menu fits the screen (#387): the whole
// list while heading, blank, rows and the three prompt lines fit; else the
// first rows that leave room for the "N more" line and the fzf hint beside
// that chrome, so the title and the first rows stay in view. One row shows
// even where the screen is too short for all the chrome. Once a failed answer
// has left its message standing under the list, that line counts against the
// fit too: a list that filled the screen cuts rather than push the title off.
func TestNumberWindowFitsTheScreenIssue387(t *testing.T) {
	for _, tc := range []struct {
		rows, height int
		noted        bool
		shown        int
		cut          bool
	}{
		{260, 24, false, 17, true}, // the issue's gateway: 17 rows, 245 more
		{260, 24, true, 17, true},  // the message takes the hint's line, not a row
		{20, 24, false, 17, true},  // one row past fitting cuts, not the whole list
		{19, 24, false, 19, false}, // 19 rows + 5 chrome lines fit a 24-line screen
		{19, 24, true, 17, true},   // beside the standing message they do not
		{18, 24, true, 18, false},  // 18 rows still fit with the message
		{2, 24, false, 2, false},
		{2, 24, true, 2, false},
		{1, 24, false, 1, false},
		{260, 8, false, 1, true}, // a short screen still shows one row
		{260, 8, true, 1, true},
		{2, 6, false, 1, true},
	} {
		shown, cut := numberWindow(tc.rows, tc.height, tc.noted)
		if shown != tc.shown || cut != tc.cut {
			t.Fatalf("numberWindow(%d, %d, %v) = (%d, %v), want (%d, %v)",
				tc.rows, tc.height, tc.noted, shown, cut, tc.shown, tc.cut)
		}
	}
}

// numberList paints a list longer than the screen cut to it, with the "N more"
// line naming the cut and the fzf hint naming the search fzf would add and
// this machine's own step to get it (#387). A dumb terminal gets the same cut
// and hint as plain text, and a failed answer's message takes the hint's line,
// so the retry keeps the block's height. A piped stderr still reports 24 rows
// to termSize, so the cut renders headless too.
func TestNumberListCutsToTheScreenAndNamesTheFzfStepIssue387(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "brew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	rows := []string{"@keep\tKeep native-model"}
	for n := 1; n <= 260; n++ {
		rows = append(rows, fmt.Sprintf("openai/model-%d-instruct\topenai/model-%d-instruct\tfake", n, n))
	}
	rows = append(rows, "@custom\tEnter a custom model ID…")

	render := func(rs []string, mode numberMode, note string) (string, int) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = w
		lines := uiTheme{}.numberList("Default model — many", rs, "labels", mode, note)
		os.Stderr = old
		w.Close()
		b, _ := io.ReadAll(r)
		r.Close()
		return string(b), lines
	}
	cutRender := func(rs []string, mode numberMode, note string) (string, int) {
		out, lines := render(rs, mode, note)
		if lines != 21 {
			t.Fatalf("numberList(%v, %q) reported %d lines, want 21", mode, note, lines)
		}
		if got := strings.Count(out, "\n"); got != 21 {
			t.Fatalf("numberList(%v, %q) painted %d lines, want 21", mode, note, got)
		}
		for _, want := range []string{
			"  Default model — many\n",      // the title leads the block
			"  2) openai/model-1-instruct",  // the catalogue starts in view
			" 17) openai/model-16-instruct", // the last row that fits
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("cut render missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "model-17-instruct") {
			t.Fatalf("cut render shows a row past the window:\n%s", out)
		}
		return out, lines
	}
	// A terminal: heading, blank, 17 rows, the more line, the hint — 21 lines,
	// three left for the question below them.
	out, _ := cutRender(rows, numberFold, "")
	for _, want := range []string{"  ↓ 245 more\n", "  fzf adds search: brew install fzf\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("fold render missing %q:\n%s", want, out)
		}
	}
	// A dumb terminal is a screen without cursor codes: the same cut, the same
	// hint, not one escape (#387).
	out, _ = cutRender(rows, numberDumb, "")
	for _, want := range []string{"  ↓ 245 more\n", "  fzf adds search: brew install fzf\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dumb render missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("dumb render must carry no cursor codes:\n%s", out)
	}
	// A dumb terminal cannot erase a failed round: its retry repaints the same
	// cut block, the message in the hint's line, still without one escape (#387).
	out, _ = cutRender(rows, numberDumb, numberMiss)
	if !strings.Contains(out, "  Please choose a number or part of a name.\n") ||
		strings.Contains(out, "fzf adds search") || strings.Contains(out, "\x1b") {
		t.Fatalf("dumb retry render must give the message the hint's line, plain:\n%s", out)
	}
	// A failed answer's message takes the hint's line, so the block a retry
	// repaints is as tall as the one it answered (#387).
	out, _ = cutRender(rows, numberFold, numberMiss)
	if !strings.Contains(out, "  Please choose a number or part of a name.\n") {
		t.Fatalf("retry render missing the message:\n%s", out)
	}
	if strings.Contains(out, "fzf adds search") {
		t.Fatalf("retry render must give the message the hint's line:\n%s", out)
	}
	// A list that fit the screen whole cuts rather than overflow beside the
	// message: 19 rows fit alone, not with the standing line.
	out, lines := render(rows[:19], numberFold, "")
	if lines != 21 || strings.Contains(out, "more\n") || strings.Contains(out, "fzf adds search") {
		t.Fatalf("19 rows fit alone: %d lines\n%s", lines, out)
	}
	out, _ = cutRender(rows[:19], numberFold, numberMiss)
	if !strings.Contains(out, "  ↓ 2 more\n") {
		t.Fatalf("19 rows beside the message must cut by two:\n%s", out)
	}
	// Without a screen the list is data, not display: every row, no cut, no hint.
	out, lines = render(rows, numberPipe, "")
	if lines != len(rows)+2 {
		t.Fatalf("plain numberList reported %d lines, want %d", lines, len(rows)+2)
	}
	if !strings.Contains(out, "262) Enter a custom model ID…") || strings.Contains(out, "more\n") || strings.Contains(out, "fzf adds search") {
		t.Fatalf("plain render must show every row and no cut or hint:\n%s", out[:2000])
	}
}

// tailReader hands out one byte per Read, then reads nothing, as a raw
// terminal's VTIME read does. After its first byte it raises sig on stop:
// a leave that lands between a sequence's bytes.
type tailReader struct {
	data []byte
	stop chan os.Signal
	sig  os.Signal
}

func (r *tailReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		time.Sleep(time.Millisecond)
		return 0, nil
	}
	p[0], r.data = r.data[0], r.data[1:]
	if r.sig != nil {
		r.stop <- r.sig
		r.sig = nil
	}
	return 1, nil
}

func TestSeqTailReadsEachHomeEndSpellingIssue388(t *testing.T) {
	for _, c := range []struct {
		in   string
		done bool
	}{
		{"H", true}, {"F", true}, {"A", true}, {"B", true},
		{"1~", true}, {"4~", true}, {"7~", true}, {"8~", true},
		{"", false},   // a bare Esc: the leave it asks for
		{"12", false}, // never finished: ignored
	} {
		stop := make(chan os.Signal, 1)
		k := &keys{in: &tailReader{data: []byte(c.in), stop: stop}}
		tail, done, s, eof := k.seqTail(stop)
		if tail != c.in || done != c.done || s != nil || eof {
			t.Errorf("seqTail(%q) = %q, %v, %v, %v; want %q, %v, nil, not eof", c.in, tail, done, s, eof, c.in, c.done)
		}
	}
}

func TestSeqTailHandsBackASignalMidSequenceIssue388(t *testing.T) {
	stop := make(chan os.Signal, 1)
	k := &keys{in: &tailReader{data: []byte("1"), stop: stop, sig: syscall.SIGTERM}}
	tail, done, s, eof := k.seqTail(stop)
	if tail != "1" || done || s != syscall.SIGTERM || eof {
		t.Fatalf("seqTail = %q, %v, %v, %v; want \"1\", false, terminated, not eof", tail, done, s, eof)
	}
}

// keyFailReader hands out its bytes, then reads as a terminal whose other end
// went away: every read after the data fails with a real error (EIO, what a
// closed pty says — io.EOF would only be the raw tty's 0-byte idle beat).
// next must end at once with that read, not keep waiting as if for the rest
// of an escape sequence — the two answers may never look alike, or a wizard
// child's Esc would answer Back over a terminal that went away (#1245 review).
type keyFailReader struct{ data []byte }

func (r *keyFailReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, syscall.EIO
	}
	p[0], r.data = r.data[0], r.data[1:]
	return 1, nil
}

func TestKeyWindowAnswersItsOwnCodeIssue1245(t *testing.T) {
	stop := make(chan os.Signal, 1)
	k := &keys{in: &tailReader{data: []byte("x"), stop: stop}}
	if n, _, ok := k.next(40*time.Millisecond, stop, nil); n != 'x' || !ok {
		t.Fatalf("the fed byte answered %d, %v", n, ok)
	}
	if n, s, ok := k.next(40*time.Millisecond, stop, nil); n != keyTimeout || s != nil || ok {
		t.Fatalf("the keyless window answered %d, %v, %v; want keyTimeout", n, s, ok)
	}
	// A closed reader is told apart from the window at once — a two-second
	// wait returning early is the proof — and seqTail reports it as eof.
	k = &keys{in: &keyFailReader{}}
	if n, s, ok := k.next(2*time.Second, stop, nil); ok || s != nil || n == keyTimeout {
		t.Fatalf("EOF answered %d, %v, %v; want a fast ok false, not keyTimeout", n, s, ok)
	}
	k = &keys{in: &keyFailReader{}}
	if tail, done, s, eof := k.seqTail(stop); tail != "" || done || s != nil || !eof {
		t.Fatalf("seqTail over a closed reader = %q, %v, %v, %v; want eof true", tail, done, s, eof)
	}
}

// Under the Back policy a bare Esc answers Back, but the aborts raw mode
// delivers — Ctrl+C, Ctrl+D, a terminal that closed — keep their own answers
// even when their bytes land behind an Esc inside its 80ms window (#1245
// review: the lookahead consumed them as stray bytes and returned Back, the
// branch that once exited the wizard).
func TestReadKeyLineAbortsKeepTheirOwnUnderTheBackPolicyIssue1245(t *testing.T) {
	stop := make(chan os.Signal, 1)
	for _, c := range []struct {
		name    string
		in      string
		eof     bool // the reader ends rather than idles on
		escBack bool
		want    int
	}{
		{"bare Esc backs", "\x1b", false, true, uiBack},
		{"bare Esc cancels without the policy", "\x1b", false, false, 1},
		{"Esc then Ctrl+C is Ctrl+C", "\x1b\x03", true, true, 130},
		{"Esc then Ctrl+D is Ctrl+D", "\x1b\x04", true, true, 1},
		{"Esc then a closed reader cancels", "\x1b", true, true, 1},
		{"no policy keeps every old answer", "\x1b\x03", true, false, 1},
	} {
		var k *keys
		if c.eof {
			k = &keys{in: &keyFailReader{data: []byte(c.in)}}
		} else {
			k = &keys{in: &tailReader{data: []byte(c.in), stop: stop}}
		}
		_, rc := readKeyLine(k, stop, true, nil, c.escBack)
		if rc != c.want {
			t.Errorf("%s: readKeyLine(%q, escBack=%v) rc = %d, want %d", c.name, c.in, c.escBack, rc, c.want)
		}
	}
}

// The keys promise line under a question ends in the Esc word — the promise
// telling Back from Cancel — so a narrow screen drops its earlier segments
// instead of its tail: at 60 columns the Back label must stay visible
// (#1245 review, where fit cut it away).
func TestKeysHintKeepsTheEscWordWhenCutIssue1245(t *testing.T) {
	if got := fitKeysHint(numberKeysBackHint, 58); !strings.HasSuffix(got, "Esc Back") {
		t.Errorf("the Back promise vanished at 58 cells: %q", got)
	}
	if got := fitKeysHint(numberKeysHint, 58); !strings.HasSuffix(got, "Esc Cancel") {
		t.Errorf("the Cancel promise vanished at 58 cells: %q", got)
	}
	if got := fitKeysHint(numberKeysBackHint, 58); got == numberKeysBackHint {
		t.Errorf("a 68-cell hint must not survive 58 cells whole: %q", got)
	}
	if got := fitKeysHint(numberKeysBackHint, 120); got != numberKeysBackHint {
		t.Errorf("a wide screen shows the whole promise, got %q", got)
	}
	if got := fitKeysHint("Enter Submit · Esc Back", 10); got != "Esc Back" {
		t.Errorf("a width that holds only the Esc segment must keep it, got %q", got)
	}
}

// No list of ids makes two rows read alike, however the ids share their
// parts and however narrow the column (#385). A search for a cut that gave
// up after a budget cut four ids alike; every cut now parts the ids by
// construction, the column grows only past what no cut fits, and an id that
// fits stays whole. Each cut id shows its own characters, in order, with "…"
// for what it hides. A column of 17 cells or more, half what an 80-column
// terminal gives, never grows for these few ids: a grown column pushes every
// name, and the end of a long id, out of sight.
func TestCutIDsNeverReadAlikeIssue385(t *testing.T) {
	parts := []string{"gateway/", "team/", "shared-", "x", "xx", "v1", "v2", "/", "-", "instruct", "reasoning", "a", "日本"}
	rng := rand.New(rand.NewSource(385))
	grew := 0
	for n := 0; n < 3000; n++ {
		var base strings.Builder
		for k := 2 + rng.Intn(14); k > 0; k-- {
			base.WriteString(parts[rng.Intn(len(parts))])
		}
		ids := []string{"anthropic/model-008-instruct"}
		for k := 1 + rng.Intn(6); k > 0; k-- {
			r := []rune(base.String())
			for e := rng.Intn(4); e > 0 && len(r) > 1; e-- {
				at, part := rng.Intn(len(r)), []rune(parts[rng.Intn(len(parts))])
				switch rng.Intn(3) {
				case 0:
					r = append(r[:at], append(part, r[at:]...)...)
				case 1:
					r = append(r[:at], r[at+1:]...)
				default:
					r[at] = part[0]
				}
			}
			ids = append(ids, string(r))
		}
		given := 2 + rng.Intn(60)
		out, width := cutIDs(ids, given)
		if width < given {
			t.Fatalf("%q at %d: the column shrank to %d", ids, given, width)
		}
		if width > given {
			grew++
			if given >= 17 {
				t.Fatalf("%q at %d: the column grew to %d", ids, given, width)
			}
		}
		reads := map[string]string{}
		for i, id := range ids {
			shown := out[i]
			if other, ok := reads[shown]; ok && other != id {
				t.Fatalf("%q at %d: %q and %q both read %q", ids, given, other, id, shown)
			}
			reads[shown] = id
			if cells(shown) > width {
				t.Fatalf("%q at %d: %q is %d cells, the column %d", ids, given, shown, cells(shown), width)
			}
			if cells(id) <= given {
				if shown != id {
					t.Fatalf("%q at %d: %q fits and is cut to %q", ids, given, id, shown)
				}
				continue
			}
			if shown == id {
				continue
			}
			rest := id
			for _, piece := range strings.Split(shown, "…") {
				at := strings.Index(rest, piece)
				if at < 0 {
					t.Fatalf("%q at %d: %q is not %q's own characters in order", ids, given, shown, id)
				}
				rest = rest[at+len(piece):]
			}
		}
	}
	t.Logf("the column grew in %d of 3000 lists", grew)
}

// Every row of the picker reads differently in what fzf shows of it, and
// the name beside a short id stays in sight (#385). fzf never scrolls a row
// (--no-hscroll), so a column grown past the window put every name out of
// sight and left two long ids reading alike up to the window's edge.
func TestSearchRowsShowEveryRowApartIssue385(t *testing.T) {
	a, b := strings.Repeat("model-", 20), strings.Repeat("model-", 21)
	once := []rune(a)
	once[60] = 'X'
	gate, shared := "gateway/team/"+strings.Repeat("x", 24), strings.Repeat("shared-", 6)
	short := "openai/model-137-instruct"
	for _, ids := range [][]string{
		{short, a, b, string(once)},
		{short, a, b},
		{short, gate + "v1/" + shared + "instruct/" + shared, gate + "v2/" + shared + "instruct/" + shared,
			gate + "v1/" + shared + "reasoning/" + shared, gate + "v2/" + shared + "reasoning/" + shared},
	} {
		var rows []string
		for _, id := range ids {
			rows = append(rows, id+"\t"+id+"\tSame Owner")
		}
		for _, columns := range []int{80, 110} {
			seen := map[string]string{}
			for i, row := range (uiTheme{}).searchRows(rows, columns) {
				_, display, _ := strings.Cut(row, "\t")
				// A person sees the first columns-6 cells, one a rune here.
				shown := string([]rune(display)[:min(columns-6, len([]rune(display)))])
				if other, ok := seen[shown]; ok {
					t.Errorf("%d columns: %q and %q both show %q", columns, other, ids[i], shown)
				}
				seen[shown] = ids[i]
				if ids[i] == short && !strings.Contains(shown, short+"  ") {
					t.Errorf("%d columns: the short id is cut: %q", columns, shown)
				}
				if !strings.Contains(shown, "Same Owner") {
					t.Errorf("%d columns: the name beside %q is out of sight: %q", columns, ids[i], shown)
				}
			}
		}
	}
}

// Many ids that only a length tells apart keep the column and read apart in
// what fzf shows (#385): "model-" repeated n times for n from 20 to 55, or to
// 74, beside a short id, all named alike. Parting them where the shorter ends
// took marks wider than any viewport, so the column grew to 71 and 109 cells
// and every name left the window. Each is cut to a head and a tail of its own.
// Beside them a copy of the 20-repeat id with one character changed to "X"
// keeps that X in sight: a head and a tail of its own alone hid it, so the
// copy differed from its siblings only in where its "…" fell.
func TestSearchRowsShowManyRepeatedIDsApartIssue385(t *testing.T) {
	short := "openai/model-137-instruct"
	for _, c := range []struct{ last, x int }{
		{55, -1}, {74, -1}, {44, 60}, {74, 31},
	} {
		ids := []string{short}
		for n := 20; n <= c.last; n++ {
			ids = append(ids, strings.Repeat("model-", n))
		}
		changed := ""
		if c.x >= 0 {
			r := []rune(ids[1])
			r[c.x] = 'X'
			changed = string(r)
			ids = append(ids, changed)
		}
		sort.Strings(ids)
		var rows []string
		for _, id := range ids {
			rows = append(rows, id+"\t"+id+"\tSame Owner")
		}
		for _, columns := range []int{80, 110} {
			given := columnWidth(labelWidth(rows, "labels"), max(1, columns-fzfRowChrome))
			if _, width := idColumn(rows, "labels", given); width != given {
				t.Errorf("%d ids, %d columns: the column grew from %d to %d cells", len(ids), columns, given, width)
			}
			seen := map[string]string{}
			for i, row := range (uiTheme{}).searchRows(rows, columns) {
				_, display, _ := strings.Cut(row, "\t")
				shown := string([]rune(display)[:min(columns-6, len([]rune(display)))])
				if other, ok := seen[shown]; ok {
					t.Errorf("%d ids, %d columns: %q and %q both show %q", len(ids), columns, other, ids[i], shown)
				}
				seen[shown] = ids[i]
				if !strings.Contains(shown, "Same Owner") {
					t.Errorf("%d ids, %d columns: the name beside %q is out of sight: %q", len(ids), columns, ids[i], shown)
				}
				if ids[i] == short && !strings.Contains(shown, short+"  ") {
					t.Errorf("%d ids, %d columns: the short id is cut: %q", len(ids), columns, shown)
				}
				if ids[i] == changed && !strings.Contains(shown, "X") {
					t.Errorf("%d ids, %d columns: %q hides the X that tells it apart: %q", len(ids), columns, changed, shown)
				}
			}
		}
	}
}

// Many rows of one id are one id, not many (#385). A gateway can list the
// same model on many rows; counted per row, one duplicated variant outvoted
// the whole distinct family, the cut fell back to its widest form and left
// the short model's name out of the window. The same duplicate rows also
// pushed the head that reaches past a difference past the id's own length, so
// an id listed twice could be cut differently from the id it repeats.
func TestSearchRowsCountOneIDOnManyRowsOnceIssue385(t *testing.T) {
	short := "openai/model-137-instruct"
	// 日 repeated 40 to 96 times, and one copy of it with an X at index 1
	// listed once more than the whole distinct family together: the duplicate
	// rows outnumber every distinct id.
	ids := []string{short}
	for n := 40; n < 97; n++ {
		ids = append(ids, strings.Repeat("日", n))
	}
	variant := "日X" + strings.Repeat("日", 38)
	for n := 0; n < 58; n++ {
		ids = append(ids, variant)
	}
	sort.Strings(ids)
	rows := make([]string, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, id+"\t"+id+"\tSame Owner")
	}
	const columns = 64
	seen := map[string]string{}
	forms := map[string][]string{}
	for i, row := range (uiTheme{}).searchRows(rows, columns) {
		_, display, _ := strings.Cut(row, "\t")
		// A person sees the first columns-6 cells, one a rune here.
		shown := string([]rune(display)[:min(columns-6, len([]rune(display)))])
		forms[ids[i]] = append(forms[ids[i]], shown)
		if ids[i] == short {
			if !strings.Contains(shown, short) {
				t.Errorf("the short id is cut: %q", shown)
			}
			if !strings.Contains(shown, "Same Owner") {
				t.Errorf("the name beside the short id is out of sight: %q", shown)
			}
		}
		if other, ok := seen[shown]; ok && other != ids[i] {
			t.Errorf("%q and %q both show %q", other, ids[i], shown)
		}
		seen[shown] = ids[i]
	}
	for id, shown := range forms {
		for _, s := range shown[1:] {
			if s != shown[0] {
				t.Errorf("%q, listed %d times, shows %q and %q", id, len(shown), shown[0], s)
			}
		}
	}
	// An id listed twice is cut exactly as with no duplicate beside it: a
	// repeated row must not move the head past where the ids really differ.
	a := strings.Repeat("a", 30) + "X" + strings.Repeat("b", 15)
	b := strings.Repeat("a", 30) + "Y" + strings.Repeat("b", 15)
	want, wantWidth := cutIDs([]string{a, b}, 34)
	got, gotWidth := cutIDs([]string{a, a, b}, 34)
	if gotWidth != wantWidth || got[0] != want[0] || got[1] != want[0] || got[2] != want[1] {
		t.Errorf("a duplicate row changes the cut: %q at %d, want %q at %d",
			got, gotWidth, []string{want[0], want[0], want[1]}, wantWidth)
	}
}

// Ids that only a length tells apart, one id repeated more or fewer times,
// are cut so the shorter ends where the longer goes on: the column keeps its
// width, so the name beside a short id stays in sight, and no two rows read
// alike (#385). Beside them an id that differs from a at one character was
// cut on its own, one repeated id was then cut like it, and the column grew
// to 126 cells.
func TestCutIDsPartIdsOnlyALengthTellsApartIssue385(t *testing.T) {
	a, b := strings.Repeat("model-", 20), strings.Repeat("model-", 21)
	once := []rune(a)
	once[60] = 'X'
	short := "openai/model-137-instruct"
	for _, c := range [][]string{
		{short, a, b},
		{short, a, b, string(once)},
		{short, a, b, strings.Repeat("model-", 22), "gateway/" + strings.Repeat("x", 90) + "v1", "gateway/" + strings.Repeat("x", 90) + "v2"},
		{strings.Repeat("ab", 30), strings.Repeat("ab", 31)},
	} {
		for _, given := range []int{34, 49, 20, 8} {
			out, width := cutIDs(c, given)
			if width != given {
				t.Errorf("%q at %d: the column grew to %d cells", c, given, width)
			}
			reads := map[string]string{}
			for i, id := range c {
				if other, ok := reads[out[i]]; ok {
					t.Errorf("%q at %d: %q and %q both read %q", c, given, other, id, out[i])
				}
				reads[out[i]] = id
				if cells(out[i]) > width || (cells(id) <= given) != (out[i] == id) {
					t.Errorf("%q at %d: %q shows as %q (%d cells)", c, given, id, out[i], cells(out[i]))
				}
			}
		}
	}
	// Four such ids in a column of 3 cells: no cut that parts them fits, so
	// the column grows, only to the fewest marks that part them: "…", "…a…",
	// "…a…a…" and "…a…a…ab".
	many := []string{strings.Repeat("ab", 30), strings.Repeat("ab", 31), strings.Repeat("ab", 32), strings.Repeat("ab", 33)}
	out, width := cutIDs(many, 3)
	if width != 7 {
		t.Errorf("four repeats at 3 cells: the column is %d cells, want 7", width)
	}
	reads := map[string]bool{}
	for _, f := range out {
		if reads[f] || cells(f) > width {
			t.Errorf("four repeats at 3 cells: %q reads like another or overflows: %q", f, out)
		}
		reads[f] = true
	}
}

// captureStderr runs f with os.Stderr swapped for a pipe and returns what it
// printed, including anything f left unterminated.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	f()
	os.Stderr = old
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GH-971: a refusal with no terminal lists the values a direct command takes,
// one bare ID per line. It printed each menu's whole row — id, label, kind and
// endpoint, tab-separated — so a person read the menu's internal format above
// the line telling them what to pass, and the listing named columns no direct
// command takes.
func TestNoTerminalRefusalListsBareIDsOnly(t *testing.T) {
	rows := []string{
		"personal\tpersonal\tAPI key\thttp://127.0.0.1:9\tdefault",
		"@keep\tKeep picker-beta",
		"@custom\tA custom id",
		"work\twork\tAPI key\thttp://127.0.0.1:9\t",
	}
	for _, tc := range []struct {
		name string
		last string
		run  func()
	}{
		{"search with no fzf", "ccmorph: selection needs a terminal or fzf; pass the value directly",
			func() { uiTheme{}.refuseNoTerminal(rows, false) }},
		{"search with fzf", "ccmorph: selection needs a terminal; pass the value directly",
			func() { uiTheme{}.refuseNoTerminal(rows, true) }},
		{"native", "ccmorph: selection needs a terminal; pass the value directly",
			func() {
				old := isTTY
				isTTY = func(int) bool { return false }
				defer func() { isTTY = old }()
				uiTheme{}.native("Profile", rows, "", false)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStderr(t, tc.run)
			if strings.Contains(out, "\t") {
				t.Fatalf("a refusal printed the menu's row format: %q", out)
			}
			lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			if len(lines) < 2 || lines[len(lines)-1] != tc.last {
				t.Fatalf("the refusal is not the last line: %q", out)
			}
			want := []string{"personal", "work", tc.last}
			if got := lines; strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("listing = %q, want %q", got, want)
			}
		})
	}
}
