package cli

import (
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
)

func providerLabel(dir, p string) string {
	if driver := bridge.BridgeDriverForIn(dir, p); driver.DisplayName != "" {
		return driver.DisplayName
	}
	return profile.ProviderName(p)
}

// noProfilesMsg is the one sentence a fresh install hears from every command
// that needs a profile, never indented, each command in its own voice. The probe
// core says it too, so the text is owned by ctxwindow.
const noProfilesMsg = ctxwindow.NoProfilesMsg

// caseClashMsg names the profile a new or renamed name collides with on a
// volume that ignores letter case. It never offers rm: that would delete the
// other profile.
func caseClashMsg(name, twin string) string {
	return "'" + name + "' clashes with the existing profile '" + twin + "' (the names differ only by letter case). Choose another name."
}

// existsMsg is what add says for a name already taken (#391), one line per
// l.err. It names config, the command that changes a profile. A browser
// sign-in (a Claude account or a provider) is renewed by login and never
// hears rm; any other kind hears rm only as starting over, with what it deletes.
func existsMsg(name, typ string) []string {
	restart := "To start over instead: ccmorph rm " + name + " deletes the profile and its saved credential for good, then ccmorph add " + name
	switch typ {
	case "sub", "provider":
		return []string{
			"'" + name + "' already exists. Sign in to it again: ccmorph login " + name,
			"To change its model or effort: ccmorph config " + name,
		}
	case "apikey":
		return []string{"'" + name + "' already exists. To change its key, endpoint, model or effort: ccmorph config " + name, restart}
	case "token":
		return []string{"'" + name + "' already exists. To replace its token or change its model or effort: ccmorph config " + name, restart}
	}
	return []string{"'" + name + "' already exists. To change it: ccmorph config " + name, restart}
}
