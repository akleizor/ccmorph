package cli

import (
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/util"
)

// inputEndedStatus reports the picker statuses that mean the input itself
// ended: the closed-terminal result and SIGHUP, the hangup a terminal sends
// when it closes while output still reaches a reader. Every picker path hands
// these back unchanged so a caller that names the cause can read them apart
// from a deliberate leave.
func inputEndedStatus(rc int) bool {
	return rc == uiInputEnded || rc == sigRC(syscall.SIGHUP)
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

func (t uiTheme) numbered(prompt string, rows []string, display string) (string, int) {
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
		if v, rc, ok := t.numberedKeys(prompt, rows, display, mode == numberDumb); ok {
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
			choice, rc := uiInput(numberPrompt(len(rows)), false)
			if rc != 0 {
				if inputEndedStatus(rc) {
					return "", rc
				}
				return "", 1
			}
			if choice == "q" || choice == "Q" {
				// uiInput has already answered its own cancels; q is a line
				// only this menu knows means leave.
				t.cancelled()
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
		choice, rc := uiInput(numberPrompt(len(rows)), false)
		// uiInput folded its round to the line it left: a cancel leaves the one
		// Cancelled row, an answer the receipt — which is two rows when the
		// question and the answer do not share a line. The erase below counts
		// what is actually there (#449).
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
			if rc != 0 && inputEndedStatus(rc) {
				return "", rc
			}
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
func (t uiTheme) numberedKeys(prompt string, rows []string, display string, dumb bool) (string, int, bool) {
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
			echoLines = cells(numberPrompt(len(rows))+" ("+numberKeysHint+") ")/max(1, columns) + 1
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
			fmt.Fprint(os.Stderr, question+" ("+numberKeysHint+") ")
		} else {
			fmt.Fprint(os.Stderr, t.heading(question, columns)+"\n"+uiMargin+t.gray+fit(numberKeysHint, columns-len(uiMargin))+t.reset+"\n"+t.focus+"❯"+t.reset+" ")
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
	// ended is the input itself ending: the terminal closed (or its read
	// failed) with no answer in. The screen keeps the one line every leave
	// prints; the status carries the input-ended result to the wizard, which
	// names the cause (#1030).
	ended := func() (string, int, bool) {
		closeEcho()
		fold()
		t.cancelled()
		return "", uiInputEnded, true
	}
	// leaveForSignal keeps a hangup as the input ending, while every other
	// signal keeps the ordinary leave it always was (#1611, refusal C3).
	leaveForSignal := func(s os.Signal) (string, int, bool) {
		if s == syscall.SIGHUP {
			return ended()
		}
		return leave()
	}
	pick := func(r string) (string, int, bool) {
		closeEcho()
		fold()
		if !dumb {
			t.receipt(prompt, rowID(visible(r, display)))
		}
		return rowID(r), 0, true
	}

	paint()
	for {
		c, s, ok := k.next(0, sigs, winch)
		if c == keyResize {
			paint()
			continue
		}
		if s != nil {
			// A signal leaves as Esc does: one Cancelled line and its status.
			return leaveForSignal(s)
		}
		if !ok {
			// A closed terminal is not a person's leave: same screen, but the
			// status says the input ended so the wizard can name it (#1030).
			return ended()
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
			// A bare Esc is the leave; an arrow, Home or End moves the
			// pointer — every terminal's spelling, as the native menu reads
			// them (#278, #388).
			n, s, ok := k.next(80*time.Millisecond, sigs, nil)
			if s != nil {
				return leaveForSignal(s)
			}
			if !ok {
				// A terminal that closed inside Esc's window is the input
				// ending, not the bare Esc it looks like (#1030).
				if k.gone() {
					return ended()
				}
				return leave()
			}
			if n != '[' && n != 'O' {
				return leave()
			}
			tail, done, s := k.seqTail(sigs)
			if s != nil {
				return leaveForSignal(s)
			}
			if !done && tail == "" {
				if k.gone() {
					return ended()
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
