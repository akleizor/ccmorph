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
	// Give the hangup probe a known non-terminal. The test runner's stdin
	// may be a device that rejects termios with an error other than ENOTTY.
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	oldInput := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldInput })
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
		tail, done, s := k.seqTail(stop)
		if tail != c.in || done != c.done || s != nil {
			t.Errorf("seqTail(%q) = %q, %v, %v; want %q, %v, nil", c.in, tail, done, s, c.in, c.done)
		}
	}
}

func TestSeqTailHandsBackASignalMidSequenceIssue388(t *testing.T) {
	stop := make(chan os.Signal, 1)
	k := &keys{in: &tailReader{data: []byte("1"), stop: stop, sig: syscall.SIGTERM}}
	tail, done, s := k.seqTail(stop)
	if tail != "1" || done || s != syscall.SIGTERM {
		t.Fatalf("seqTail = %q, %v, %v; want \"1\", false, terminated", tail, done, s)
	}
}

// signalTailReader hands out its bytes one per read, then raises sig on stop
// once it has nothing left: a signal that lands in Esc's lookahead or tail.
type signalTailReader struct {
	data []byte
	stop chan os.Signal
	sig  os.Signal
	sent bool
}

func (r *signalTailReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		p[0], r.data = r.data[0], r.data[1:]
		return 1, nil
	}
	if !r.sent && r.sig != nil {
		r.stop <- r.sig
		r.sent = true
	}
	time.Sleep(time.Millisecond)
	return 0, nil
}

// GH-1611 / GH-1612: a hangup landing inside readKeyLine's Esc lookahead or
// tail keeps its signal status so add names the ended input; other signals
// keep their status and a bare Esc timeout stays the ordinary cancel.
func TestReadKeyLinePreservesSignalFromEscWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		sig  os.Signal
		want int
	}{
		{"lookahead SIGHUP", "\x1b", syscall.SIGHUP, 129},
		{"tail SIGHUP", "\x1b[1", syscall.SIGHUP, 129},
		{"lookahead SIGTERM", "\x1b", syscall.SIGTERM, 143},
		{"bare Esc timeout", "\x1b", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := make(chan os.Signal, 1)
			k := &keys{in: &signalTailReader{data: []byte(tc.in), stop: stop, sig: tc.sig}}
			if _, rc := readKeyLine(k, stop, true, nil); rc != tc.want {
				t.Fatalf("readKeyLine(%q) rc = %d, want %d", tc.in, rc, tc.want)
			}
		})
	}
}

// eofReader answers each read with io.EOF (as a raw terminal's zero-length
// VTIME read reaches Go), waiting `wait` first, until it hands out its bytes.
// A read that waited the window is the idle tick; one that came back at once
// is the stream ending.
type eofReader struct {
	data  []byte
	eofs  int
	wait  time.Duration
	reads int
}

func (r *eofReader) Read(p []byte) (int, error) {
	r.reads++
	if r.eofs > 0 || len(r.data) == 0 {
		r.eofs--
		time.Sleep(r.wait)
		return 0, io.EOF
	}
	p[0], r.data = r.data[0], r.data[1:]
	return 1, nil
}

// waitsReader answers every read with io.EOF after that read's own wait, the
// last one repeating: idle windows and a final immediate close in one stream.
type waitsReader struct {
	waits []time.Duration
	at    int
}

func (r *waitsReader) Read(p []byte) (int, error) {
	w := r.waits[len(r.waits)-1]
	if r.at < len(r.waits) {
		w = r.waits[r.at]
		r.at++
	}
	time.Sleep(w)
	return 0, io.EOF
}

type errReader struct{ err error }

func (r errReader) Read(p []byte) (int, error) { return 0, r.err }

// eioThenByteReader returns EIO on its first read, after firstWait, and a
// readable byte on any later read. an ended wait must stop on the EIO without
// reading that follow-on byte.
type eioThenByteReader struct {
	firstWait time.Duration
	calls     int
}

func (r *eioThenByteReader) Read(p []byte) (int, error) {
	r.calls++
	if r.calls == 1 {
		time.Sleep(r.firstWait)
		return 0, syscall.EIO
	}
	p[0] = 'x'
	return 1, nil
}

// idleWindowTest shortens rawTTY's VTIME so the window tests do not sit in a
// real terminal's clock: the idle reader then waits longer than the window and
// the closed one comes back at once.
func idleWindowTest(t *testing.T) {
	t.Helper()
	old := ttyIdleWindow
	ttyIdleWindow = 50 * time.Millisecond
	t.Cleanup(func() { ttyIdleWindow = old })
}

func TestAnIdleTerminalIsNotAClosedOneIssue1030(t *testing.T) {
	// The nine red CI jobs and the five red jobs on PR #1042 were this: the
	// idle VTIME read and a closed pty both reach the reader as io.EOF, and
	// treating the EOF itself as the input ending cancelled a person who
	// paused. A read that waited out the window is the idle tick; the key
	// after several of them still arrives (#1030).
	idleWindowTest(t)
	k := &keys{in: &eofReader{data: []byte("x"), eofs: 3, wait: 60 * time.Millisecond}}
	c, s, ok := k.next(0, make(chan os.Signal, 1), nil)
	if !ok || s != nil || c != 'x' {
		t.Fatalf("next through idle reads = %d, %v, %v; want 'x', nil, true", c, s, ok)
	}
}

func TestAClosedTerminalEndsAtOnceIssue1030(t *testing.T) {
	// A zero-length read that came back before the window is the stream
	// ending, not an idle tick: it ends the wait at once, without spinning
	// through the reads a still-open stream would have answered with a key.
	idleWindowTest(t)
	r := &eofReader{data: []byte("x"), eofs: 10000}
	k := &keys{in: r}
	c, s, ok := k.next(0, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 {
		t.Fatalf("next on an immediately ended stream = %d, %v, %v; want 0, nil, false", c, s, ok)
	}
	if r.reads > 1 {
		t.Fatalf("an ended stream was read %d times; want the wait to end at once", r.reads)
	}
}

func TestANonEOFTerminalErrorEndsTheWait(t *testing.T) {
	// EIO from a pty whose other end closed is the input ending, as before.
	k := &keys{in: errReader{err: syscall.EIO}}
	c, s, ok := k.next(0, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 {
		t.Fatalf("next on immediate EIO = %d, %v, %v; want 0, nil, false", c, s, ok)
	}
	// A delayed EIO is still the input ending: elapsed time must never turn
	// a non-EOF terminal error into a wait (#1611, refusal C4).
	idleWindowTest(t)
	r := &eioThenByteReader{firstWait: 60 * time.Millisecond}
	k = &keys{in: r}
	c, s, ok = k.next(0, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 || r.calls != 1 {
		t.Fatalf("next on delayed EIO = %d, %v, %v, calls=%d; want 0, nil, false, 1", c, s, ok, r.calls)
	}
	// A readable byte after the EIO is never consumed: the wait ends on the
	// error, not on whatever the stream offers next.
	r = &eioThenByteReader{}
	k = &keys{in: r}
	c, s, ok = k.next(0, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 || r.calls != 1 {
		t.Fatalf("next on EIO with a follow-on byte = %d, %v, %v, calls=%d; want 0, nil, false, 1", c, s, ok, r.calls)
	}
}

func TestIdleReadsThenACloseEndsTheWaitIssue1030(t *testing.T) {
	// A person waits a few idle windows and then the terminal closes: the idle
	// reads keep the prompt open and the immediate EOF ends it.
	idleWindowTest(t)
	k := &keys{in: &waitsReader{waits: []time.Duration{
		60 * time.Millisecond, 60 * time.Millisecond, 0,
	}}}
	c, s, ok := k.next(0, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 {
		t.Fatalf("next through idle reads then a close = %d, %v, %v; want 0, nil, false", c, s, ok)
	}
}

func TestAnEscWindowStillEndsAfterIdleReads(t *testing.T) {
	// The 80 ms Esc window (shorter than the VTIME read) still ends at its
	// timeout when every read inside it is an idle tick: an unfinished
	// sequence is answered as the bare Esc it began as, never by waiting
	// forever.
	idleWindowTest(t)
	k := &keys{in: &waitsReader{waits: []time.Duration{60 * time.Millisecond}}}
	c, s, ok := k.next(80*time.Millisecond, make(chan os.Signal, 1), nil)
	if ok || s != nil || c != 0 {
		t.Fatalf("next in an Esc window = %d, %v, %v; want 0, nil, false", c, s, ok)
	}
}

// A terminal whose other end closed and a stream that was never a terminal
// are different answers: a closed pty is gone on every platform (Darwin's
// TIOCGETA still succeeds on it, so poll must see the hangup; Linux and
// FreeBSD answer the termios call with EIO and ENXIO), while a pipe and a
// regular file answer their ioctl with ENOTTY, meaning no terminal at all.
// /dev/null keeps the existing per-OS answer: Darwin's ENODEV counts as gone
// as it always has, while Linux's ENOTTY does not.
func TestTTYGoneClosedPTYAndDevNull(t *testing.T) {
	master, slave, err := openTestPTY()
	if err != nil {
		if os.IsPermission(err) {
			t.Skipf("pty not permitted here: %v", err)
		}
		t.Fatalf("open pty: %v", err)
	}
	defer slave.Close()
	if ttyGone(slave) {
		t.Fatalf("ttyGone(open pty slave) = true, want false")
	}
	if err := master.Close(); err != nil {
		t.Fatalf("close pty master: %v", err)
	}
	if !ttyGone(slave) {
		t.Fatalf("ttyGone(pty slave after its master closed) = false, want true")
	}

	// The hangup seen from the other end: a master whose slave closed still
	// answers its termios ioctl, so only poll can see it.
	otherMaster, otherSlave, err := openTestPTY()
	if err != nil {
		t.Fatalf("open second pty: %v", err)
	}
	defer otherMaster.Close()
	if err := otherSlave.Close(); err != nil {
		t.Fatalf("close second pty slave: %v", err)
	}
	if !ttyGone(otherMaster) {
		t.Fatalf("ttyGone(pty master after its slave closed) = false, want true")
	}

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	_, nullErr := ioctlTermios(int(devNull.Fd()))
	switch nullErr {
	case syscall.ENODEV:
		// Darwin answers /dev/null with ENODEV: the old probe counted that
		// as gone and the fix keeps it so.
		if !ttyGone(devNull) {
			t.Fatalf("ttyGone(%s) with ENODEV = false, want true", os.DevNull)
		}
	case syscall.ENOTTY:
		if ttyGone(devNull) {
			t.Fatalf("ttyGone(%s) with ENOTTY = true, want false", os.DevNull)
		}
	default:
		t.Fatalf("ioctlTermios(%s) = %v, want ENODEV (Darwin) or ENOTTY", os.DevNull, nullErr)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	if ttyGone(r) {
		t.Fatalf("ttyGone(pipe with its writer open) = true, want false")
	}
	w.Close()
	if ttyGone(r) {
		t.Fatalf("ttyGone(pipe with its writer closed) = true, want false")
	}

	regular, err := os.OpenFile(filepath.Join(t.TempDir(), "input"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open regular file: %v", err)
	}
	defer regular.Close()
	if ttyGone(regular) {
		t.Fatalf("ttyGone(regular file) = true, want false")
	}

	// A character device that is no terminal answers the termios ioctl with
	// an error that is not a terminal hangup.
	urandom, err := os.Open("/dev/urandom")
	if err != nil {
		t.Fatalf("open /dev/urandom: %v", err)
	}
	defer urandom.Close()
	if ttyGone(urandom) {
		t.Fatalf("ttyGone(/dev/urandom) = true, want false")
	}

	if ttyGone(strings.NewReader("")) {
		t.Fatalf("ttyGone(non-file reader) = true, want false")
	}
}

// Each platform answers the termios call on a hung-up terminal its own way,
// and the verdict must follow the answer, not the host the test runs on. The
// answers are handed to a real descriptor here so Linux CI exercises the
// branches only Darwin and FreeBSD reach: Darwin's TIOCGETA succeeds on a pty
// whose master closed, so only poll's hangup says it is gone; FreeBSD answers
// ENXIO there; /dev/null answers ENODEV on Darwin, which counts as gone as it
// always has; ENOTTY is no terminal at all, whatever poll would say of the
// stream.
func TestTTYGoneAnswersByPlatformTermiosResult(t *testing.T) {
	answer := func(err error) func(int) (syscall.Termios, error) {
		return func(int) (syscall.Termios, error) { return syscall.Termios{}, err }
	}

	master, slave, err := openTestPTY()
	if err != nil {
		if os.IsPermission(err) {
			t.Skipf("pty not permitted here: %v", err)
		}
		t.Fatalf("open pty: %v", err)
	}
	defer slave.Close()
	defer master.Close()
	if ttyGoneWith(slave, answer(nil)) {
		t.Fatalf("Darwin answer (termios ok) on an open pty slave = gone, want open")
	}
	if err := master.Close(); err != nil {
		t.Fatalf("close pty master: %v", err)
	}
	if !ttyGoneWith(slave, answer(nil)) {
		t.Fatalf("Darwin answer (termios ok) on a pty slave whose master closed = open, want gone by poll hangup")
	}
	if !ttyGoneWith(slave, answer(syscall.ENXIO)) {
		t.Fatalf("FreeBSD answer (ENXIO) on a pty slave whose master closed = open, want gone")
	}
	if !ttyGoneWith(slave, answer(syscall.EIO)) {
		t.Fatalf("Linux answer (EIO) on a pty slave whose master closed = open, want gone")
	}
	if ttyGoneWith(slave, answer(syscall.ENOTTY)) {
		t.Fatalf("ENOTTY on a pty slave = gone, want open: no terminal says nothing of a hangup")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	if !ttyGoneWith(r, answer(syscall.ENODEV)) {
		t.Fatalf("/dev/null's Darwin answer (ENODEV) = open, want gone")
	}
	w.Close()
	if ttyGoneWith(r, answer(syscall.ENOTTY)) {
		t.Fatalf("ENOTTY on a stream poll reports hung up = gone, want open")
	}
	if ttyGoneWith(r, answer(syscall.EPERM)) {
		t.Fatalf("an unrelated refusal (EPERM) = gone, want open")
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
				uiTheme{}.native("Profile", rows, "")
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
