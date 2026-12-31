package cli

import (
	"errors"
	"path/filepath"

	"github.com/akleizor/ccmorph/cli/store"
)

// keyQuestionHint is what a person is told when ccmorph could not record the
// answer for them: Claude Code's first-launch question defaults to No, which
// turns the profile's key off for good.
const keyQuestionHint = `Claude Code will ask "Do you want to use this API key?": choose Yes — the highlighted No turns this profile's key off.`

// keyRefusedMsg is the refusal a stored No answer earns, in the launch's own
// words: neither a launch nor a hop that checks one overrides the person's
// answer behind their back.
func keyRefusedMsg(name string) string {
	return "Claude Code was told not to use the API key of '" + name + "' (the No answer to \"Do you want to use this API key?\"), so it would open its login menu instead; nothing started. Fix: ccmorph login " + name
}

// keyApproval makes sure Claude Code will use the profile's key before it
// starts, so a first launch never reaches the question whose default turns the
// key off. A key the person refused earlier is not overridden behind their
// back: the launch stops and names the one command that records a new answer —
// unless that answer is already saved, waiting for the profile's open session
// or launch to end (#299), in which case it is recorded here, before Claude
// Code starts. A saved approval that cannot be recorded — the profile is in
// use, or the file refuses a safe rewrite — stays saved whatever the file
// holds for the key, and the launch stops rather than ask the person the
// question ccmorph already holds the answer to.
func (s profileSetup) keyApproval(name, key string) bool {
	flow := s.env
	home := filepath.Join(flow.profileDirs, name)
	saved := store.ApprovalSaved(flow.profileDirs, name, key)
	state := store.KeyResponse(home, key)
	if state == store.KeyRefused && !saved {
		flow.err(keyRefusedMsg(name))
		return false
	}
	if state == store.KeyApproved {
		store.DropApproval(flow.profileDirs, name, key)
		return true
	}
	var err error
	if s.liveWait > 0 {
		err = store.ApproveKeyWithin(flow.profileDirs, name, key, s.liveWait)
	} else {
		err = store.ApproveKey(flow.profileDirs, name, key)
	}
	if err != nil && saved {
		// The saved approval could not be recorded, whether the file holds a
		// refusal or no answer yet. It stays saved for the launch that follows,
		// and nothing starts under it (#299).
		if errors.Is(err, store.ErrProfileInUse) {
			would := "open its login menu"
			if state == store.KeyUnanswered {
				would = "ask \"Do you want to use this API key?\" — the highlighted No turns the key off"
			}
			flow.err("the approval `ccmorph login " + name + "` saved for the API key of '" + name + "' waits for the open session or launch of '" + name + "' to end; until it is recorded Claude Code would " + would + ", so nothing started. Close that session, then: ccmorph run " + name)
		} else {
			flow.err("could not record the approval `ccmorph login " + name + "` saved for the API key of '" + name + "': " + err.Error() + "; nothing started.")
		}
		return false
	}
	// Recorded, or Claude Code will ask and the person's own answer is final;
	// either way nothing is left waiting (#299).
	store.DropApproval(flow.profileDirs, name, key)
	if err != nil {
		flow.err(keyQuestionHint)
	}
	return true
}
