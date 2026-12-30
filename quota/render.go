package quota

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// maxWidth is a phone-width terminal: 60 columns, so no line wraps.
const maxWidth = 60

// barCells is how much of the width a bar takes; 16 leaves room for the label,
// the percent and a reset time in 60 columns.
const barCells = 16

var groups = []struct{ kind, title string }{
	{"claude", "Claude accounts and tokens"},
	{"codex", "Codex subscriptions"},
	{"antigravity", "Google AI plans"},
	{"agy", "Antigravity CLI plans"},
	{"budget", "Budget accounts"},
	{"gateway", "API key and provider profiles"},
}

// renderText prints the whole view: one group per kind, one entry per profile,
// header line then one bar line per window.
func renderText(w io.Writer, entries []Entry, color bool) {
	first := true
	for _, g := range groups {
		rows := []Entry{}
		for _, e := range entries {
			if e.Kind == g.kind {
				rows = append(rows, e)
			}
		}
		if len(rows) == 0 {
			continue
		}
		if !first {
			fmt.Fprintln(w)
		}
		first = false
		emit(w, g.title, color, "bold")
		for _, e := range rows {
			renderEntry(w, e, color)
		}
	}
	receiptsFooter(w, entries, color)
}

// receiptsFooter is the view's last line once any row was read from the
// receipts: the folder this run read, resolved (#731). Debugging cost starts by
// finding the receipts, and only the tool knows which folder its reader used —
// the profile root moves with CCMORPH_STATE_DIR while the receipts resolve
// against the XDG state root (paths.StateDir) — so the view names the path it
// actually read instead of one a document remembered. A view that read no
// receipts says nothing. Since #1033 that covers an absent folder outright:
// a run that found no store read nothing from it, and naming the path as if
// it were there sent fresh installs chasing a folder find could not see —
// the cause line on the row says what is missing instead. The folder is
// spelled ~/… under the home, as the help pages spell the state root, so a
// default install prints the README's own ~/.local/state/ccmorph/usage
// within the 60 columns; when "receipts: <folder>" would pass the width, the
// folder takes its own line. The folder is never cut — a cut name leads to no
// folder — so only a folder whose own path is wider than 60 columns can wrap.
func receiptsFooter(w io.Writer, entries []Entry, color bool) {
	read := false
	for _, e := range entries {
		if e.Kind == "gateway" || e.Kind == "budget" {
			read = true
		}
	}
	if !read {
		return
	}
	dir := filepath.Join(paths.StateDir(), "usage")
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		// The store is known to be absent: this view read nothing from it, and
		// the row says why (#1033). Any other answer — a present folder, or a
		// path whose existence permissions hide — keeps the footer, because it
		// names the folder the reader tried, which is the diagnostic when the
		// read was refused (#545, #731).
		return
	}
	folder := paths.SpelledFromHome(dir)
	fmt.Fprintln(w)
	lines := []string{"receipts: " + folder}
	if len([]rune(lines[0])) > maxWidth {
		lines = []string{"receipts:", folder}
	}
	for _, line := range lines {
		if color {
			line = "\033[2m" + line + "\033[0m"
		}
		fmt.Fprintln(w, line)
	}
}

func renderEntry(w io.Writer, e Entry, color bool) {
	style := ""
	if e.Stale {
		style = "dim"
	}
	head := e.Profile
	if e.Plan != "" {
		head += "  " + e.Plan
	}
	reason := e.Error
	if e.Stale {
		if e.AgeSeconds != nil {
			head += "  " + ageText(*e.AgeSeconds) + ", " + reason
			reason = ""
		}
	}
	emit(w, head, color, style)
	for _, win := range e.Windows {
		if e.Kind == "agy" {
			// The provider names each pool, and the longest name must not push
			// the bar, percentage or reset off the view. The JSON keeps the
			// full name; only this line's local copy is cut.
			win.Label = agyTextLabel(win.Label)
		}
		emit(w, windowLine(win, e.Spend), color, style)
	}
	renderSpend(w, e, color, style)
	if e.Balance != "" {
		emit(w, "  balance "+e.Balance, color, style)
	}
	// A gateway whose endpoint answered with a refusal or a server error says
	// what it heard and the command that changes the state (#1213): the reason
	// and the next step are one line while they fit, and the command takes its
	// own line past the width so a long profile name never cuts it. The
	// diagnostic comes first so an HTTP refusal never renders as the silence
	// the unreachable pair describes.
	if pe := e.GatewayProbeError; pe != nil {
		if line := "  " + pe.Reason + " — " + pe.NextStep; len([]rune(line)) <= maxWidth {
			emitWhole(w, line, color, style)
		} else {
			emit(w, "  "+pe.Reason, color, style)
			emitWhole(w, "  "+pe.NextStep, color, style)
		}
	} else if e.Checked != nil && !*e.Checked {
		// A gateway whose endpoint answered nothing says what its numbers are
		// made of before the reason line: the zero above is local receipts, not
		// a reading that found no spend, and doctor is the command that checks
		// the endpoint (#726). The hint is whole, as every command this view
		// prints is: a cut command runs as nothing.
		emit(w, "  gateway not reachable — spend from local receipts only", color, style)
		emitWhole(w, "  check it: ccmorph doctor "+e.Profile, color, style)
	}
	if reason != "" {
		emit(w, "  "+reason, color, style)
	}
}

func renderSpend(w io.Writer, e Entry, color bool, style string) {
	if e.Spend != nil {
		// #1033: a zero over a store that does not exist is not a month used
		// for free. Two lines, the #726 pair's shape: the cause, then the
		// command that changes the state — whole, like the receipts folder
		// of #731, because a cut command launches nothing. The prompt and the
		// command share a line while they fit the width and the command takes
		// its own line past it: neither is cut, and a long profile name never
		// pushes the command off the view.
		if e.Spend.NoReceiptsYet && e.Spend.MonthTurns == 0 {
			emit(w, "  no session has written a receipt yet", color, style)
			const prompt = "  launch one:"
			cmd := "ccmorph run " + e.Profile
			if len([]rune(prompt+" "+cmd)) <= maxWidth {
				emitWhole(w, prompt+" "+cmd, color, style)
			} else {
				emit(w, prompt, color, style)
				emitWhole(w, "  "+cmd, color, style)
			}
		} else {
			emit(w, spendLine(e.Spend), color, style)
		}
		if l := unpricedLine(e.Spend); l != "" {
			emit(w, l, color, style)
		}
	}
}

// agyLabelCells is the room an agy pool's name gets in the text view: with the
// 2-space indent, 16 bar cells, the 4-column percentage and the reset, 24
// runes keep the line within the 60 columns even at the longest reset wording.
const agyLabelCells = 24

// agyTextLabel bounds an agy window label to agyLabelCells runes, the
// ellipsis included. The JSON keeps the provider's full name.
func agyTextLabel(label string) string {
	r := []rune(label)
	if len(r) <= agyLabelCells {
		return label
	}
	return string(r[:agyLabelCells-1]) + "…"
}

// windowLine is "  5h       ██░░░░░░░░░░░░░░  12%  in 4h 10m". A budget window
// is the month's priced spend over the budget; when no turn this month was
// priced there is no share to show, so the window carries none (Used nil) and
// the bar stays empty and says the cost is unknown — never 0%, the picture of a
// month with no spend (#301).
func windowLine(win Window, s *Spend) string {
	used := 0.0
	if win.Used != nil {
		used = *win.Used
	}
	share := percent(used)
	if win.Used == nil || s.AllUnpriced() {
		share = "cost unknown"
	}
	return fmt.Sprintf("  %-8s %s %4s  %s", win.Label, bar(used), share, resetText(win.ResetsAt))
}

// spendLine is a gateway or budget profile's use. A price turns into money;
// without one the turns and tokens still show and the cost says it is unknown,
// never $0.00; no turn this month, in a store that exists, says the profile
// was not used. A store that does not exist is not this line's case: #1033
// moved it to the cause pair in renderEntry, above the store's own zeros.
func spendLine(s *Spend) string {
	if s.MonthTurns == 0 {
		if s.UnreadableReceipts > 0 {
			return "  no readable turn this month" // the reason line names what could not be read
		}
		return "  not used this month"
	}
	if s.AllUnpriced() {
		return fmt.Sprintf("  %d %s · %d %s this month · cost unknown",
			s.MonthTurns, plural(int64(s.MonthTurns), "turn"), s.MonthTokens, plural(s.MonthTokens, "token"))
	}
	line := fmt.Sprintf("  today $%.2f · month $%.2f", s.TodayUSD, s.MonthUSD)
	if s.BudgetUSD != nil {
		line += " of $" + trimFloat(*s.BudgetUSD)
	}
	if s.Estimated {
		line += " (est.)"
	}
	return line
}

// unpricedLine is the mixed case: some of the month's turns were priced and some
// were not. It sits on its own line so the money line stays within the width and
// the note is never truncated away. Empty otherwise.
func unpricedLine(s *Spend) string {
	if s.UnpricedTurns == 0 || s.UnpricedTurns >= s.MonthTurns {
		return ""
	}
	return fmt.Sprintf("  %d %s with no price · cost unknown", s.UnpricedTurns, plural(int64(s.UnpricedTurns), "turn"))
}

// plural is the word for n of it: one turn, two turns.
func plural(n int64, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func trimFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// bar is barCells cells: rounded, clamped, so a spent window is a full bar.
func bar(used float64) string {
	filled := int(math.Round(used * barCells))
	if filled < 0 {
		filled = 0
	}
	if filled > barCells {
		filled = barCells
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", barCells-filled)
}

func percent(used float64) string { return fmt.Sprintf("%.0f%%", used*100) }

// resetText is when a window resets, in local time: "in 2h 14m" under a day,
// "Tue 09:00" under a week, a date beyond that.
func resetText(at *int64) string {
	if at == nil {
		return ""
	}
	t := time.Unix(*at, 0)
	d := t.Sub(now())
	switch {
	case d <= 0:
		return "reset"
	case d < 24*time.Hour:
		h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if h == 0 {
			return fmt.Sprintf("in %dm", m)
		}
		if m == 0 {
			return fmt.Sprintf("in %dh", h)
		}
		return fmt.Sprintf("in %dh %dm", h, m)
	case d < 7*24*time.Hour:
		return t.Local().Format("Mon 15:04")
	}
	return t.Local().Format("Jan 2")
}

// styleLine is one line with its style applied when the terminal supports
// colour. It cuts nothing: emit makes the width cut before it gets here, and
// emitWhole makes none on purpose.
func styleLine(s string, color bool, style string) string {
	switch {
	case !color:
	case style == "bold":
		s = "\033[1m" + s + "\033[0m"
	case style == "dim":
		s = "\033[2m" + s + "\033[0m"
	}
	return s
}

// emit writes one line: truncated to maxWidth runes so it never wraps, then
// styled only when the terminal supports colour.
func emit(w io.Writer, s string, color bool, style string) {
	r := []rune(s)
	if len(r) > maxWidth {
		s = string(r[:maxWidth-1]) + "…"
	}
	fmt.Fprintln(w, styleLine(s, color, style))
}

// emitWhole writes a line that must reach the person complete: like emit,
// minus the cut. A line this view sends as a command or a path is worth more
// wrapped than shortened — a cut command runs as nothing, and a cut folder
// leads to no folder (#731, #1033).
func emitWhole(w io.Writer, s string, color bool, style string) {
	fmt.Fprintln(w, styleLine(s, color, style))
}
