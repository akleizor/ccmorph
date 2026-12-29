package cli

import (
	"os"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/ui"
)

// The words and prompts around a config run: the flag word that opens a
// picker, the one terminal-identity question, the row count a folded value
// line takes, the setting-word and explicit-key predicates the get/set
// shorthand reads, the leading --json mover, and the prompt family that
// lets `config` answer line by line and end with a named cause when stdin
// closes first. Moved verbatim from config.go (GH-1729); behavior
// unchanged.

func interactive(a string) bool { return a == "-i" || a == "--interactive" }

// sameTerminal reports whether a and b are one terminal: the screen a person
// reads both on.
func sameTerminal(a, b *os.File) bool {
	if !isTTY(int(a.Fd())) || !isTTY(int(b.Fd())) {
		return false
	}
	sa, errA := a.Stat()
	sb, errB := b.Stat()
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// valueRows is how many terminal rows a value line took, columns wide: a line
// that exactly fills a row does not wrap, and the newline moves on (#361).
func valueRows(value string, columns int) int {
	return (max(ui.Cells(value), 1)-1)/columns + 1
}

// settingWord reports whether word is a settable profile setting that the
// shorthand lets lead a command when the profile is left out (#788).
func settingWord(word string) bool {
	return word == "model" || word == "effort" || word == "monthly_budget_usd"
}

// explicitKey reports whether word is a key the command reads or writes right
// after the profile. A key there means the word before it is the profile, never
// the shorthand: `get model base_url` reads the endpoint of a profile named
// model, the explicit form this change must keep.
func explicitKey(verb, word string) bool {
	switch word {
	case "model", "effort", "monthly_budget_usd":
		return true
	case "base_url", "api_key", "--json":
		return verb == "get"
	}
	return false
}

// jsonLast moves a get's leading --json behind the profile slot: the flag reads
// the same wherever it stands (#788). The word after it, if any, is the profile;
// "" when it was left out. moved reports a leading --json.
func jsonLast(args []string) (out []string, moved bool) {
	if len(args) == 0 || args[0] != "--json" {
		return args, false
	}
	name := ""
	if len(args) > 1 {
		name = args[1]
	}
	return []string{name, "--json"}, true
}

// promptDefault asks for a default value, with the current value as the default
// answer.
// It accepts a custom model ID when the catalogue is unavailable and explains
// what happens at launch if no value is saved.
// The kept result reports whether Enter or the menu's keep option kept the
// current value (#862).
func (flow *configFlow) promptDefault(slot, name, current, typ, base string, preview []string) (value string, kept, ok bool) {
	shown := current
	if shown == "" {
		shown = ui.UnsavedLabel(slot, ops.Maskable(typ, base))
	}
	if !isTTY(0) {
		answer, rc := ui.Input("Default "+slot+" ["+shown+"]: ", false)
		if rc != 0 {
			return "", false, false
		}
		if answer == "" {
			return current, true, true
		}
		return answer, false, true
	}
	return flow.valueMenu(slot, name, current, typ, base, flow.defaultRows(slot, name, typ, preview...), true)
}

// configNeedsTerminal is the one sentence a config run ends with when its
// stdin closes before every prompt is answered (GH-971). The prompts are a
// sequence — an endpoint, a credential, a model, an effort — so a person who
// pipes fewer answers than there are questions gets the rest of the questions
// unanswered; the run then used to stop on a bare prompt with no word about
// why, leaving a shell that looked like it had hung and then exited.
const configNeedsTerminal = "config needs a terminal, or one answer per prompt on stdin; input ended, nothing saved"

// configInputEnded names the cause when no terminal will answer and stdin ran
// out. A terminal's own Esc is a cancel with its picker's line, never this.
func (flow *configFlow) configInputEnded() {
	if !isTTY(0) {
		flow.env.err(configNeedsTerminal)
	}
}

// configAsk is one config prompt whose answer a stdin that ended cannot give.
// A hidden answer's prompt closes its own line; a visible one is closed by
// ui.Input's EOF, so the message always stands alone under the question.
func (flow *configFlow) configAsk(prompt string, secret bool) (string, bool) {
	answer, rc := ui.Input(prompt, secret)
	if rc != 0 {
		flow.configInputEnded()
		return "", false
	}
	return answer, true
}

// configAskShown is configAsk with a display rule for the answered line: the
// receipt names the value through shown while the answer returned — and the
// value saved when the person just presses Enter — stays exactly what was
// typed (GH-1038).
func (flow *configFlow) configAskShown(prompt string, shown func(string) string) (string, bool) {
	answer, rc := ui.InputShown(prompt, false, shown)
	if rc != 0 {
		flow.configInputEnded()
		return "", false
	}
	return answer, true
}

// configConfirm asks a yes/no question the same way: an unanswered stdin is
// named, a terminal's cancel is not.
func (flow *configFlow) configConfirm(prompt string) (bool, bool) {
	switch ui.Confirm(prompt) {
	case 0:
		return true, true
	case 1:
		return false, true
	}
	flow.configInputEnded()
	return false, false
}
