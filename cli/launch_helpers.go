package cli

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// libexecForExecutable maps a resolved binary path to the install's libexec/
// directory. When bin/ccmorph is hard-linked to libexec/ccmorph-core, exe sits
// in <root>/bin; otherwise it sits directly in <root>/libexec.
func libexecForExecutable(exe string) string {
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == "bin" {
		return filepath.Join(filepath.Dir(dir), "libexec")
	}
	return dir
}

// storeSaves names the ops that write the store's files: set, configure,
// seed-model-defaults, prepare-launch and migrate-native (util/store.go).
func storeSaves(op string) bool {
	return slices.Contains([]string{"set", "configure", "seed-model-defaults", "prepare-launch", "migrate-native"}, op)
}

var digits = regexp.MustCompile(`^[0-9]+$`)

func posInt(s string) (int64, bool) {
	if !digits.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// envGet is the last value of key in an env list, as the zsh loops kept it.
func envGet(env []string, key string) (string, bool) {
	v, ok := "", false
	for _, e := range env {
		if k, val, found := strings.Cut(e, "="); found && k == key {
			v, ok = val, true
		}
	}
	return v, ok
}

func envHas(env []string, key string) bool { _, ok := envGet(env, key); return ok }

func envDrop(env []string, key string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool { return strings.HasPrefix(e, key+"=") })
}
