package cli

// Profile state on disk: where a profile's conf sits, whether the file that
// answers to a spelled name really is that profile's, which profile the active
// file points at and what its spelling is worth, the conf reads and the one
// write that carry a conf through a command — the memoized parse every reader
// shares — the settings sources a launch projects, the environment the readers
// that take their state from it see, and the store args a store verb runs.
// Moved verbatim from launch.go (GH-1724); behavior unchanged.

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/paths"
)

func owned(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func (l *runtimeEnv) conf(name string) string { return filepath.Join(l.dir, name+".conf") }

// exists reports whether name is a profile spelled exactly as stored. On a
// volume that ignores letter case com/Tok.conf opens tok.conf, so the conf is
// only this profile's when a directory entry names it as typed.
func (l *runtimeEnv) exists(name string) bool {
	fi, err := os.Lstat(l.conf(name))
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return true
	}
	for _, e := range entries {
		if e.Name() == name+".conf" && e.Type().IsRegular() {
			return true
		}
	}
	return false
}

// caseTwin is the profile whose name differs from name only by letter case, or
// "" when there is none. An exact match always wins. A candidate may carry the
// legacy length too — a conf that long can still be on disk, and rm still
// addresses it (#449, #551).
func (l *profileStore) caseTwin(name string) string {
	entries, err := os.ReadDir(l.env.dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		stem, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok || stem == name || !strings.EqualFold(stem, name) {
			continue
		}
		if e.Type().IsRegular() && profile.RemovableName(stem) {
			return stem
		}
	}
	return ""
}

// resolveActiveName recovers a legacy case spelling when it identifies a live profile.
func (l *profileStore) resolveActiveName(name string) (string, bool) {
	// An older ccmorph wrote the spelling the person typed; read it as the
	// profile that is really there. The file is only rewritten by use or mv.
	// Only a spelling that is itself a name is rescued: case folding maps
	// invalid ones (the Kelvin sign, U+212A, folds to k) onto valid names, and
	// each reader refuses an invalid spelling as written.
	if !profile.ValidName(name) {
		return name, false
	}
	if l.env.exists(name) {
		return name, true
	}
	if twin := l.caseTwin(name); twin != "" {
		return twin, true
	}
	return name, false
}

// readActiveFile reads the default pointer without changing it. Only an
// absent file is os.ErrNotExist; an unusable pointer is never absence.
func (l *profileStore) readActiveFile() (string, error) {
	path := filepath.Join(l.env.dir, "active")
	f, err := paths.OpenRegularFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if paths.IsLinkErr(err) {
		return "", fmt.Errorf("invalid active-profile file: %v: %w", symlinkedConfig(path), err)
	}
	if err != nil {
		return "", fmt.Errorf("invalid active-profile file: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("invalid active-profile file: %w", err)
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// readActiveSpelling validates the pointer's name but does not require a
// matching profile, so a stale default keeps its original spelling.
func (l *profileStore) readActiveSpelling() (string, bool, error) {
	name, err := l.readActiveFile()
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !profile.ValidName(name) {
		return "", false, errors.New("invalid active profile '" + name + "'")
	}
	name, found := l.resolveActiveName(name)
	return name, found, nil
}

func (l *profileStore) readActive() (string, bool) {
	name, _, err := l.readActiveSpelling()
	if err != nil {
		l.env.err(err.Error())
		return "", false
	}
	return name, true
}

// resolveDefault requires the stored name to identify a live profile.
func (l *profileStore) resolveDefault() (string, error) {
	name, found, err := l.readActiveSpelling()
	if err != nil || name == "" {
		return "", err
	}
	if !found {
		return "", errors.New(profileGuard{env: l.env}.noProfileMsg(name))
	}
	return name, nil
}

// readRaw loads the profile fields and prints an error before returning false
// if the profile cannot be read.
func (l *profileStore) readRaw(name string) (map[string]string, bool) {
	f, err := l.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if err != nil {
		l.env.err(err.Error())
		return nil, false
	}
	return f, true
}

// readQuiet loads the profile fields without printing diagnostics.
func (l *profileStore) readQuiet(name string) (map[string]string, bool) {
	f, err := l.readProfile(name, func(string) {})
	return f, err == nil
}

// confMemo is one profile's conf as this command read it: its fields, the
// refusal a broken conf gave, and the removed-key notices it printed — held
// until a write drops it. A command stacks several reads of one profile —
// read, readQuiet, modelKnown, listingKnown — and all but the first are
// answered here (GH-561). The fields can sit beside an error: profile.Read
// returns what it parsed before checkType refused.
type confMemo struct {
	fields  map[string]string
	err     error
	notices []string
}

// readProfile is the profile's conf, memoized per profile: one read and parse
// serves every readRaw, readQuiet and read a command makes. The notices replay
// on every replayed read, worded as profile.Read words them, and the fields are
// returned as a copy — the fresh map profile.Read hands each caller, which some
// of them then edit.
func (l *profileStore) readProfile(name string, warn func(string)) (map[string]string, error) {
	m := l.cache.confReads[name]
	if m == nil {
		m = l.loadProfile(name)
		l.memoProfile(name, m)
	}
	for _, line := range m.notices {
		warn(line)
	}
	return maps.Clone(m.fields), m.err
}

func (l *profileStore) loadProfile(name string) *confMemo {
	m := &confMemo{}
	m.fields, m.err = profile.Read(l.env.dir, name, true, profile.Defaults(), func(line string) {
		m.notices = append(m.notices, line)
	})
	return m
}

func (l *profileStore) memoProfile(name string, m *confMemo) {
	if l.cache.confReads == nil {
		l.cache.confReads = map[string]*confMemo{}
	}
	l.cache.confReads[name] = m
}

// writeConf is one profile's conf written the way every verb writes it, and the
// one place the read memo for that name drops: what a verb writes, its own next
// read must see (GH-561).
func (l *profileStore) writeConf(name, content string) error {
	err := atomicWrite(l.env.conf(name), content)
	delete(l.cache.confReads, name)
	return err
}

// read loads and validates a profile, printing an error if either step fails.
func (l *profileStore) read(name string) (map[string]string, bool) {
	fields, ok := l.readRaw(name)
	if !ok {
		return nil, false
	}
	if err := profile.Validate(name, fields); err != nil {
		l.env.err(err.Error())
		return nil, false
	}
	return fields, true
}

func (l *runtimeEnv) profileLayer(name string) string {
	return settingscompose.ProfileLayer(filepath.Join(l.profileDirs, name))
}

func (l *runtimeEnv) canonical() string {
	return filepath.Join(paths.ClaudeHome(), settingscompose.GeneratedFile)
}

// settingsSources returns the canonical settings, optional policy, and profile
// layer in that order.
func (l *runtimeEnv) settingsSources(name string) []string {
	s := []string{l.canonical()}
	if p := filepath.Join(l.profileDirs, name, settingscompose.PolicyFile); paths.Exists(p) {
		s = append(s, p)
	}
	return append(s, l.profileLayer(name))
}

// withEnv runs f with the KEY=VALUE entries of set in the process environment and
// the names in drop unset, then puts the environment back. For the readers that
// take their state from the environment (the window resolver).
func withEnv(set, drop []string, f func()) {
	defer holdEnv(set, drop)()
	f()
}

// holdEnv applies set (KEY=VALUE) and drop (KEY) to the process environment
// and returns a restore function that puts every touched key back.
func holdEnv(set, drop []string) func() {
	type old struct {
		v   string
		had bool
	}
	saved := map[string]old{}
	remember := func(k string) {
		if _, done := saved[k]; !done {
			v, had := os.LookupEnv(k)
			saved[k] = old{v, had}
		}
	}
	for _, k := range drop {
		remember(k)
		os.Unsetenv(k)
	}
	for _, kv := range set {
		k, v, _ := strings.Cut(kv, "=")
		remember(k)
		os.Setenv(k, v)
	}
	return func() {
		for k, o := range saved {
			if o.had {
				os.Setenv(k, o.v)
			} else {
				os.Unsetenv(k)
			}
		}
	}
}

func (l *profileStore) storeArgs(verb, name, key string) store.StoreArgs {
	return store.StoreArgs{Op: verb, Conf: l.env.conf(name), Settings: l.env.profileLayer(name), Key: key, Shared: l.env.canonical(),
		Mapping: l.env.env.mapping, Live: store.LiveFile(l.env.profileDirs, name)}
}
