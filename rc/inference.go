package rc

import "strings"

// InferencePath returns the shared inference word file beneath bridgeDir,
// matching the Python RC's INFERENCE = STATE / "inference".
func InferencePath(bridgeDir string) string {
	return newLogicalPath(bridgeDir).join("inference").String()
}

// SessionInferencePath returns the per-session override file beneath
// bridgeDir, matching the Python RC's STATE / "sessions" / session. It
// validates session first so an id can never name a path outside sessions/.
func SessionInferencePath(bridgeDir, session string) (string, error) {
	if err := ValidateSessionID(session); err != nil {
		return "", err
	}
	return newLogicalPath(bridgeDir).join("sessions", session).String(), nil
}

// WriteInference is the one writer of an inference word file: it replaces path
// with word + "\n" through a unique same-directory temp and atomic rename,
// creating a missing parent directory owner-only. The newline and 0600 mode
// match the Python RC's write_inference/_atomic_write_text.
func WriteInference(path, word string) error {
	return AtomicWrite(path, []byte(word+"\n"), AtomicWriteOptions{
		MkdirMode: PrivateDirMode,
	})
}

// ReadInference returns the trimmed word in path and true, or "" and false
// when path is absent, unreadable, not a regular file, or empty. It mirrors
// the Python RC's read_inference, whose None covers all four cases, while
// reading through rc's bounded, nonblocking regular-file reader.
func ReadInference(path string) (string, bool) {
	data, err := ReadRecordBytes(path, MaxRecordBytes)
	if err != nil {
		return "", false
	}
	word := strings.TrimSpace(string(data))
	if word == "" {
		return "", false
	}
	return word, true
}

// ChainTargets returns the non-builtin profile names carried by a switch word
// or comma-separated fallback chain, deduplicated in order. The Python
// rules are preserved exactly: "account" and "route" are skipped wherever
// they appear, while any profile on either side remains in order rather than
// the loop stopping at "route" as InferenceWord does.
func ChainTargets(word string) []string {
	if word == "" || word == "account" || word == "route" {
		return []string{}
	}
	out := []string{}
	seen := map[string]struct{}{}
	for _, raw := range strings.Split(word, ",") {
		profile := strings.TrimSpace(raw)
		if profile == "" || profile == "account" || profile == "route" {
			continue
		}
		if _, ok := seen[profile]; ok {
			continue
		}
		seen[profile] = struct{}{}
		out = append(out, profile)
	}
	return out
}

// singleInferenceWord resolves one profile name to its inference word: the
// account profile is "account", a profile served by a live edge is "route",
// and any other profile keeps its name. The account check comes first, as in
// Python, so a live edge on the account profile never changes its word.
func singleInferenceWord(profile, account string, liveEdge func(string) bool) string {
	if profile == account {
		return "account"
	}
	if liveEdge != nil && liveEdge(profile) {
		return "route"
	}
	return profile
}

// InferenceWord is the single canonical rule for what a profile name or
// comma-separated fallback chain becomes in an inference word file.
//
// A standalone account profile is "account" and a standalone profile with a
// live edge is "route"; otherwise it is the profile name itself. In a chain,
// empty segments are ignored, "account" entries are omitted (fallback never
// moves to first-party), a "route" entry terminates the chain (the live
// edge's own route is the implicit final fallback), duplicates are removed in
// order, and an empty result is "route". liveEdge reports whether profile
// currently has a serving shared edge; nil means no profile has one.
func InferenceWord(profile, account string, liveEdge func(string) bool) string {
	if !strings.Contains(profile, ",") {
		return singleInferenceWord(strings.TrimSpace(profile), account, liveEdge)
	}
	out := []string{}
	seen := map[string]struct{}{}
	for _, raw := range strings.Split(profile, ",") {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		word := singleInferenceWord(p, account, liveEdge)
		if word == "account" {
			continue
		}
		if word == "route" {
			break
		}
		if _, ok := seen[word]; ok {
			continue
		}
		seen[word] = struct{}{}
		out = append(out, word)
	}
	if len(out) == 0 {
		return "route"
	}
	return strings.Join(out, ",")
}
