package ui

func UnsavedModelWords(askAtLaunch bool) string {
	if askAtLaunch {
		return "ccmorph asks which model at each launch"
	}
	return "Claude Code picks the model"
}

const UnsavedEffortWords = "Claude Code's own default"

func unsavedWords(slot string, askAtLaunch bool) string {
	if slot == "model" {
		return UnsavedModelWords(askAtLaunch)
	}
	return UnsavedEffortWords
}

func ValueOrUnsaved(v, slot string, askAtLaunch bool) string {
	if v == "" {
		return unsavedWords(slot, askAtLaunch)
	}
	return v
}

func UnsavedLabel(slot string, askAtLaunch bool) string {
	return "none — " + unsavedWords(slot, askAtLaunch)
}
