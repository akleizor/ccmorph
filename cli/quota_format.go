package cli

import (
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util"
)

// envCeiling is the profile's hand-set env.CLAUDE_CODE_MAX_CONTEXT_TOKENS read
// the way launch (contextEnv's engineInt) and Claude Code read it: the cap a
// launch keeps instead of deriving the model window, so the count the session
// runs at (#372). false when the key is absent or not a positive count.
func envCeiling(f map[string]string) (int64, bool) {
	v, ok := f["env.CLAUDE_CODE_MAX_CONTEXT_TOKENS"]
	if !ok {
		return 0, false
	}
	return util.EngineInt(v)
}

// contextAnswer is the read form's one line (#372): the count the session will
// use, in tokens, and where it came from — the words the issue asks the answer
// to choose from, so a line copied out of the terminal is clear on its own.
func contextAnswer(name, model string, n int64, label string, unprobed bool) string {
	provenance := "found by ccmorph"
	switch {
	case label == "manual":
		provenance = "set by hand"
	case unprobed:
		provenance = "left at Claude Code's default"
	case label == "catalogue-estimate":
		provenance = "estimated from the model catalogue"
	}
	return name + ": " + model + " context " + ctxwindow.Commas(n) + " tokens · " + provenance
}

// notServedAdvice is the read form's refusal (#268): the model has no size to
// answer because the route does not carry it, so the sentence names the command
// that lists what the route does carry.
func notServedAdvice(model, name, typ string) string {
	return model + " is not served by " + name + ". Run: " + listingAdvice(name, typ)
}

// listingAdvice names the command that answers what a profile's route carries
// (#449). `ccmorph models` refuses a sub or token profile, and so does
// `ccmorph probe` (#390): their model is chosen through set's picker.
// A provider's listing is not readable with the profile's own credentials, so
// its probe — which records what the route serves — is the command that answers.
// noModelList's advice line reads it too (#562), so this policy lives here alone.
func listingAdvice(name, typ string) string {
	switch typ {
	case "provider":
		return "ccmorph models probe " + name
	case "sub", "token":
		return "ccmorph set " + name + " model -i"
	}
	return "ccmorph models " + name
}

// unlistedWarningText is the sentence itself. A provider's listing is not
// readable with the profile's own credentials, so its advice is the probe that
// records what the route serves.
func unlistedWarningText(model, name, typ string) string {
	return "'" + model + "' is not listed by " + name + "; the limit is saved for when it appears. Check the listing with: " + listingAdvice(name, typ)
}

// warnLines is a warning as it prints at width columns: prefixed and wrapped on
// word boundaries, the way help pages wrap (#364), so a terminal never cuts
// inside a word (#370). An empty message prints nothing.
func warnLines(msg string, width int) []string {
	if msg == "" {
		return nil
	}
	return wrapWords("ccmorph: warning: "+msg, width)
}
