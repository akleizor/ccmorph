package profile

import (
	"slices"
	"strings"
)

// ChildEnv passes only OS, locale, proxy, CA and explicitly requested variables.
// Backend credentials and session markers never cross this boundary.
func ChildEnv(env, extraKeys, extraPrefixes []string) []string {
	return filterEnv(env, func(k string) bool {
		if ReservedChildKey(k) {
			return false
		}
		return baseChildKey(k) || slices.Contains(extraKeys, k) || slices.ContainsFunc(extraPrefixes, func(prefix string) bool { return prefix != "" && strings.HasPrefix(k, prefix) })
	})
}

// ReservedChildKey reports whether k is a backend credential or session marker
// that must never be forwarded to a child process.
func ReservedChildKey(k string) bool {
	return slices.Contains(BackendEnv(), k) || k == "CLAUDECODE" || k == "CLAUDE_CODE_SIMPLE" || k == "AGENT_DISPATCH_JOB"
}

func filterEnv(env []string, keep func(string) bool) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if ok && keep(k) {
			out = append(out, entry)
		}
	}
	return out
}

func baseChildKey(k string) bool {
	if slices.Contains(SessionProxyEnv(), k) {
		return true
	}
	switch k {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL",
		"TMPDIR", "TEMP", "TMP",
		"TERM", "COLORTERM", "TZ", "LANG", "LANGUAGE", "SYSTEMROOT",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE":
		return true
	}
	return strings.HasPrefix(k, "LC_") ||
		strings.HasPrefix(k, "XDG_")
}
