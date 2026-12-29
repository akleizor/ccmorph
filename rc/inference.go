package rc

import (
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/paths"
)

// InferencePath returns the shared switch-word file under bridge without
// lexically collapsing ".." components before symlink resolution.
func InferencePath(bridge string) string {
	return filepath.Join(paths.AnchorPath(bridge), "inference")
}

// SessionInferencePath returns the per-session switch-word file under
// bridge/sessions/<session> after validating session with ValidateSessionID.
func SessionInferencePath(bridge, session string) (string, error) {
	if err := ValidateSessionID(session); err != nil {
		return "", err
	}
	return filepath.Join(paths.AnchorPath(bridge), "sessions", session), nil
}

// SwitchLockPath returns the interprocess handoff/switch lock file under bridge.
func SwitchLockPath(bridge string) string {
	return filepath.Join(paths.AnchorPath(bridge), ".switch.lock")
}

// WriteInference atomically writes the switch word followed by a trailing
// newline, creating parent directories privately if absent. Concurrent callers
// write through unique temp files so no reader sees a torn word (#596).
func WriteInference(word, path string) error {
	return AtomicWrite(path, []byte(word+"\n"), AtomicWriteOptions{
		MkdirMode: PrivateDirMode,
	})
}

// ReadInference reads the switch word from path, trimmed of surrounding
// whitespace. Returns "" when path is missing, unreadable, non-regular, or
// blank.
func ReadInference(path string) string {
	data, err := ReadRecordBytes(path, MaxRecordBytes)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

const (
	wordAccount = "account"
	wordRoute   = "route"
)

func splitChain(word string) []string {
	var parts []string
	for _, raw := range strings.Split(word, ",") {
		if p := strings.TrimSpace(raw); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// ChainTargets returns the non-builtin profile names carried by a switch word
// or comma-separated fallback chain, deduplicated in order.
func ChainTargets(word string) []string {
	if word == "" || word == wordAccount || word == wordRoute {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, p := range splitChain(word) {
		if p == wordAccount || p == wordRoute {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func singleInferenceWord(profile, account string, hasLiveEdge func(string) bool) string {
	if profile == account {
		return wordAccount
	}
	if hasLiveEdge != nil && hasLiveEdge(profile) {
		return wordRoute
	}
	return profile
}

func resolveInferenceWord(profile, account string, hasLiveEdge func(string) bool) string {
	if !strings.Contains(profile, ",") {
		return singleInferenceWord(strings.TrimSpace(profile), account, hasLiveEdge)
	}
	var out []string
	seen := make(map[string]struct{})
	for _, p := range splitChain(profile) {
		w := singleInferenceWord(p, account, hasLiveEdge)
		if w == wordAccount {
			continue
		}
		if w == wordRoute {
			break
		}
		if _, dup := seen[w]; dup {
			continue
		}
		seen[w] = struct{}{}
		out = append(out, w)
	}
	if len(out) == 0 {
		return wordRoute
	}
	return strings.Join(out, ",")
}

// InferenceWord maps a profile name or comma-separated fallback chain into the
// switch-file word shared by launcher and supervisor (#595):
//   - "account" for a standalone account profile,
//   - "route" when a live edge under edgesDir serves that profile,
//   - otherwise the profile name itself.
//
// In a multi-profile chain, "account" is omitted (fail-closed: never
// auto-fallback to first-party) and any "route" terminates the chain (omitted
// when profiles precede it, since the edge's own route is the implicit final
// fallback).
func InferenceWord(edgesDir, profile, account string) string {
	return resolveInferenceWord(profile, account, func(p string) bool {
		return agentproxy.RouteEdge(edgesDir, p) != nil
	})
}
