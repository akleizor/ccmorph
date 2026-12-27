package rc

import (
	"fmt"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
)

// Profile is the non-secret projection of one ccmorph profile conf that
// Remote Control reads. It carries only the fields the add-on's decisions
// need: the profile type, its model, its bridge provider and the provider
// driver's core-stamp capability. Credentials (api_key, token) are never
// fields here and can never be projected through any exported value.
type Profile struct {
	Type              string
	Model             string
	Provider          string
	BridgeCoreStamped bool
}

// ProfileError is the only refusal this package hands out for a profile it
// could not read. It names the profile and nothing the reader said: the
// launch's reader interpolates conf text into its refusals (an api_key or
// token keychain reference, an unknown key, an effort value), so its message
// is never passed on, and a caller printing, logging or wrapping this error
// cannot carry a credential out of the conf. It deliberately has no Unwrap.
type ProfileError struct {
	Name string
}

func (e *ProfileError) Error() string {
	return fmt.Sprintf("profile '%s' is missing, unreadable or damaged; fix %s.conf, or delete it: ccmorph rm %s",
		e.Name, e.Name, e.Name)
}

// ReadProfile reads stateDir/<name>.conf through the launch's own reader
// (profile.Read) without securing or writing it, and projects only its
// non-secret fields. BridgeCoreStamped is derived from the validated provider
// through util.BridgeDriverForIn, exactly as `ccmorph-core util rc-conf`
// derives it; it is false for every non-provider profile. A refusal is always
// a *ProfileError, never the reader's own message.
func ReadProfile(stateDir, name string) (Profile, error) {
	conf, err := profile.Read(stateDir, name, false, profile.Defaults(), func(string) {})
	if err != nil {
		return Profile{}, &ProfileError{Name: name}
	}
	p := Profile{
		Type:     conf["type"],
		Model:    conf["model"],
		Provider: conf["provider"],
	}
	if p.Type == "provider" {
		p.BridgeCoreStamped = util.BridgeDriverForIn(stateDir, p.Provider).CoreStamped
	}
	return p, nil
}

// LookupProfile is ReadProfile for callers that must not fail on a damaged or
// unreadable conf (GH-845). A refused profile yields the zero Profile and the
// cause is handed to report as one "ccmorph-rc: ..." line, matching the
// add-on's nonfatal profile_fields reader; the refused conf is never modified
// and no credential value can appear in the cause. A nil report discards the
// line.
func LookupProfile(stateDir, name string, report func(string)) Profile {
	p, err := ReadProfile(stateDir, name)
	if err != nil {
		if report != nil {
			report("ccmorph-rc: " + err.Error())
		}
		return Profile{}
	}
	return p
}

// ProviderStartRefusal returns why the bridge for profile cannot start in the
// words its own launch would say, "" when it may start, and "" when the
// profile is not a readable provider profile. It applies the same
// qualification as `ccmorph-core util rc-bridge-refusal`: only a readable
// provider conf produces a bridge refusal; another type, a missing conf or a
// conf the launch refuses is not a bridge refusal.
func ProviderStartRefusal(stateDir, name string) string {
	p, err := ReadProfile(stateDir, name)
	if err != nil || p.Type != "provider" {
		return ""
	}
	return util.BridgeRefusal(stateDir, name)
}
