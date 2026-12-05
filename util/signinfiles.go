package util

import (
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// signInPatterns is the one spelling of where a CLIProxyAPI sign-in sits in its
// auth dir: an account's *.json at the top, or one account directory down.
// Every reader that discovers sign-ins — the bridge's Antigravity-only guard,
// the login credential finder, the quota readers — goes through SignInFiles, so
// the list is written once and the readers cannot drift apart (#1204: the guard
// scanned the top level only while the other two globbed one level down).
var signInPatterns = []string{"*.json", "*/*.json"}

// authJSONPatterns is signInPatterns plus the third depth the login's umask
// repair tightens: any JSON CLIProxyAPI left one more directory down keeps its
// owner-only mode. No reader discovers a sign-in that deep, so only the repair
// walks it.
var authJSONPatterns = []string{"*.json", "*/*.json", "*/*/*.json"}

// SignInFiles is every sign-in candidate in a CLIProxyAPI auth dir, in glob
// order with the top level first: the paths matching signInPatterns. Dot
// entries at either level are runtime records, not sign-ins, and are skipped;
// the SQLite kv.db beside them is not JSON, so no pattern reads it. The dir is
// quoted before globbing: the state root is user-settable and must stay a
// literal path (paths.GlobQuote, #852).
func SignInFiles(dir string) []string {
	return authJSONFiles(dir, signInPatterns, true)
}

// AuthJSONFiles is every JSON file in a CLIProxyAPI auth dir to the depth the
// login repair tightens (three levels), in glob order. It shares its first two
// patterns with SignInFiles, so discovery and the repair cannot disagree; the
// repair keeps tightening dot entries, as it always has.
func AuthJSONFiles(dir string) []string {
	return authJSONFiles(dir, authJSONPatterns, false)
}

func authJSONFiles(dir string, patterns []string, skipDots bool) []string {
	q := paths.GlobQuote(dir)
	var files []string
	for _, pat := range patterns {
		m, _ := filepath.Glob(filepath.Join(q, pat))
		files = append(files, m...)
	}
	if !skipDots {
		return files
	}
	kept := files[:0]
	for _, p := range files {
		rel, err := filepath.Rel(dir, p)
		if err != nil || strings.Contains("/"+rel, "/.") {
			continue // not under the dir, or a dot entry at some level
		}
		kept = append(kept, p)
	}
	return kept
}
