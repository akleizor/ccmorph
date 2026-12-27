package rc

import (
	"encoding/json"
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

// decodeProfileJSON parses a `cli get --json` document, accepting only a
// JSON object and returning nil for malformed JSON or any other JSON value.
func decodeProfileJSON(stdout string) map[string]any {
	var parsed any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		return nil
	}
	doc, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	return doc
}

// ProfileSnapshot is an invocation-scoped cache of the non-secret
// `cli get <profile> --json` document. Each profile is fetched at most once,
// including failed reads (which are remembered as nil for this snapshot),
// mirroring the Python RC's _PROFILE_JSON_CACHE; no state is shared between
// snapshots.
type ProfileSnapshot struct {
	runner   CoreExecutor
	corePath string
	docs     map[string]map[string]any
}

// NewProfileSnapshot builds a snapshot that invokes corePath through run (nil
// selects RunCore).
func NewProfileSnapshot(run CoreExecutor, corePath string) *ProfileSnapshot {
	return &ProfileSnapshot{
		runner:   run,
		corePath: corePath,
		docs:     map[string]map[string]any{},
	}
}

// GetProfileJSON returns the cached document for profileName or fetches it
// with `cli get <profile> --json` (30s timeout, stdin closed). It returns nil
// when the command fails or its output is not a JSON object; that nil result
// is cached for the rest of the snapshot's life.
func (s *ProfileSnapshot) GetProfileJSON(profileName string) map[string]any {
	if s.docs == nil {
		s.docs = map[string]map[string]any{}
	}
	if doc, ok := s.docs[profileName]; ok {
		return doc
	}
	run := s.runner
	if run == nil {
		run = RunCore
	}
	result, err := run(CoreCall{
		Path:    s.corePath,
		Args:    []string{"cli", "get", profileName, "--json"},
		Timeout: profileJSONTimeout,
	})
	var doc map[string]any
	if err == nil && result.ExitCode == 0 {
		doc = decodeProfileJSON(result.Stdout)
	}
	s.docs[profileName] = doc
	return doc
}

// GetTiers returns profileName's pinned tiers from the `cli get` document.
// It returns nil when the document is nil, has no tiers object or its tiers
// value is not an object; a present empty tiers object yields a non-nil empty
// map. String values are kept and the exact lowercase [1m] marker trimmed;
// other values are dropped.
func (s *ProfileSnapshot) GetTiers(profileName string) map[string]string {
	doc := s.GetProfileJSON(profileName)
	if doc == nil {
		return nil
	}
	raw, ok := doc["tiers"].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for alias, value := range raw {
		if model, ok := value.(string); ok && model != "" {
			out[alias] = trimWindowMarker(model)
		}
	}
	return out
}

// GetModelMap returns profileName's cleaned exact-match model map from the
// `cli get` document. A nil document yields nil; a readable document with no
// or malformed model_map yields a non-nil empty map.
func (s *ProfileSnapshot) GetModelMap(profileName string) map[string]string {
	doc := s.GetProfileJSON(profileName)
	if doc == nil {
		return nil
	}
	return CleanModelMap(doc["model_map"])
}

// GetTiers is a one-shot GetTiers that creates a fresh ProfileSnapshot.
func GetTiers(run CoreExecutor, corePath, profileName string) map[string]string {
	return NewProfileSnapshot(run, corePath).GetTiers(profileName)
}

// GetModelMap is a one-shot GetModelMap that creates a fresh
// ProfileSnapshot.
func GetModelMap(run CoreExecutor, corePath, profileName string) map[string]string {
	return NewProfileSnapshot(run, corePath).GetModelMap(profileName)
}
