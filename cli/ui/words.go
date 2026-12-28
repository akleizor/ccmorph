package ui

// The words for a profile with nothing saved, shared by every screen that
// names the state (#381): config, inspect, get and doctor once each worded it
// their own way, and none of the five wordings said what a launch does. Each
// screen keeps its own framing — get's "no model saved — ", the picker's
// "Keep none — ", doctor's "(no saved model)" — around the same words.

// UnsavedModelWords is what a launch does when no model is saved: a gateway
// (an API key on another endpoint) is asked which model at every launch, a
// plain run too (#360); everywhere else no --model is passed, so Claude Code
// picks the model itself.
func UnsavedModelWords(askAtLaunch bool) string {
	if askAtLaunch {
		return "ccmorph asks which model at each launch"
	}
	return "Claude Code picks the model"
}

// UnsavedEffortWords is what a launch does when no effort is saved: no level
// is passed, so the session starts at Claude Code's own default.
const UnsavedEffortWords = "Claude Code's own default"

// unsavedWords is the dispatch behind the unsaved state's words, without a
// screen's own lead-in: a model answers what a launch does with it, an effort
// names the level a session starts at.
func unsavedWords(slot string, askAtLaunch bool) string {
	if slot == "model" {
		return UnsavedModelWords(askAtLaunch)
	}
	return UnsavedEffortWords
}

// ValueOrUnsaved is a value as a summary shows it: the value itself when set,
// the unsaved words for its slot when nothing is saved.
func ValueOrUnsaved(v, slot string, askAtLaunch bool) string {
	if v == "" {
		return unsavedWords(slot, askAtLaunch)
	}
	return v
}

// UnsavedLabel is the unsaved state as a picker shows it: the none it keeps,
// then what that means at launch.
func UnsavedLabel(slot string, askAtLaunch bool) string {
	return "none — " + unsavedWords(slot, askAtLaunch)
}
