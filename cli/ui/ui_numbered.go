package ui

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// InputClosed reports the picker statuses that mean the input itself
// ended: the closed-terminal result and SIGHUP, the hangup a terminal sends
// when it closes while output still reaches a reader. Every picker path hands
// these back unchanged so a caller that names the cause can read them apart
// from a deliberate leave.
func InputClosed(rc int) bool {
	return rc == InputEnded || rc == sigRC(syscall.SIGHUP)
}

// numberedPicker drives the numbered menu and its chrome for a given theme.
type numberedPicker struct{ theme uiTheme }

// receiptHeight is the rows an answered question leaves: the one receipt line,
// or the two it folds to when the question and the choice cannot share a line.
// An empty answer leaves the question's heading alone: one row. The numbered
// menu erases a round before it redraws, and a two-row receipt counted as one
// leaves the list's heading above the redrawn block (#449).
func (p numberedPicker) receiptHeight(title, choice string, columns int) int {
	if choice == "" {
		return 1
	}
	return 1 + strings.Count(p.theme.receiptLine(title, choice, columns), "\n")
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
func (p numberedPicker) numberList(prompt string, rows []string, display string, mode numberMode, note string) int {
	t := p.theme
	_, columns := TermSize()
	end := len(rows)
	if mode != numberPipe {
		v := measureMenu(parseMenuRows(rows, display), true, note != "", t.footer != "")
		_, end = v.window(0)
	}
	lines := t.list(prompt, rows[:end], display)
	if mode == numberPipe {
		return lines
	}
	return lines + p.numberChrome(columns, 0, len(rows)-end, end < len(rows), mode, note, false)
}

func (p numberedPicker) numberChrome(columns, above, below int, cut bool, mode numberMode, note string, keys bool) int {
	t := p.theme
	lines := 0
	if cut {
		switch {
		case !keys && mode == numberFold:
			fmt.Fprintln(os.Stderr, t.moreLine("↓", below))
		case above > 0 && below > 0:
			fmt.Fprintf(os.Stderr, "%s%s↑ %d · ↓ %d more%s\n", uiMargin, t.gray, above, below, t.reset)
		case above > 0:
			fmt.Fprintf(os.Stderr, "%s%s↑ %d more%s\n", uiMargin, t.gray, above, t.reset)
		case mode == numberDumb:
			fmt.Fprintf(os.Stderr, "%s↓ %d more\n", uiMargin, below)
		default:
			fmt.Fprintf(os.Stderr, "%s%s↓ %d more%s\n", uiMargin, t.gray, below, t.reset)
		}
		lines++
		if note == "" {
			note = "fzf adds search"
			if t.fzfStep != nil {
				note += ": " + t.fzfStep()
			}
		}
	}
	if note != "" {
		fmt.Fprintln(os.Stderr, t.hintLine(note, columns))
		lines++
	}
	if t.footer != "" {
		fmt.Fprintln(os.Stderr, t.hintLine(t.footer, columns))
		lines++
	}
	return lines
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

func matchRows(rows []menuRow, fragment string) []menuRow {
	needle := strings.ToLower(fragment)
	var out []menuRow
	for _, r := range rows {
		if strings.Contains(strings.ToLower(r.id), needle) || strings.Contains(strings.ToLower(r.text), needle) {
			out = append(out, r)
		}
	}
	return out
}

func (p numberedPicker) numbered(prompt string, rows []string, display string) (string, int) {
	if len(rows) == 0 {
		uiErr(p.theme, "no available choices")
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
		if v, rc, ok := p.numberedKeys(prompt, rows, display, mode == numberDumb); ok {
			return v, rc
		}
		// raw mode refused this terminal before anything was printed: the
		// line loop answers it exactly as it always did.
	}
	return p.numberedLines(prompt, rows, display, mode)
}

func (p numberedPicker) numberedLines(prompt string, rows []string, display string, mode numberMode) (string, int) {
	t := p.theme
	state := menuState{rows: parseMenuRows(rows, display), sel: -1, numbered: true}
	lines := p.numberList(prompt, rows, display, mode, "")
	for {
		choice, rc := Input(numberPrompt(len(state.rows)), false)
		if mode == numberFold {
			_, columns := TermSize()
			questionLines := 1
			if rc == 0 {
				questionLines = p.receiptHeight(prompt, choice, columns)
			}
			EraseLines(lines + questionLines)
		}
		if rc != 0 || choice == "q" || choice == "Q" {
			if mode == numberFold || rc == 0 {
				t.cancelled()
			}
			if InputClosed(rc) {
				return "", rc
			}
			return "", 1
		}
		if picked, ok := state.submit(choice); ok {
			if mode == numberFold {
				t.receipt(prompt, RowID(picked.text))
			}
			return picked.id, 0
		}
		if mode == numberPipe && state.note != "" {
			fmt.Fprintln(os.Stderr, state.note)
			continue
		}
		rows = rows[:0:0]
		for _, r := range state.rows {
			rows = append(rows, r.raw)
		}
		lines = p.numberList(prompt, rows, display, mode, state.note)
	}
}

const numberKeysHint = "Type to filter · j/k or ↑/↓ Move · Enter Select · q/Esc Cancel"

func (p numberedPicker) numberedKeys(prompt string, rows []string, display string, dumb bool) (string, int, bool) {
	return p.theme.pickKeys(prompt, parseMenuRows(rows, display), true, dumb)
}

// submit is shared by line input and raw keys, so narrowing, numbering and
// the answer always refer to the same rows.
func (m *menuState) submit(answer string) (menuRow, bool) {
	if answer == "" {
		if m.sel >= 0 {
			return m.rows[m.sel], true
		}
	} else {
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(m.rows) && answer == strconv.Itoa(n) {
			return m.rows[n-1], true
		}
		matches := matchRows(m.rows, answer)
		switch len(matches) {
		case 1:
			return matches[0], true
		case 0:
		default:
			m.rows, m.sel, m.start, m.note = matches, -1, 0, ""
			return menuRow{}, false
		}
	}
	m.note = numberMiss
	return menuRow{}, false
}
