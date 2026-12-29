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

// readActiveFile is the one read of the active file: the name a regular,
// un-symlinked active file spells — trimmed, an older ccmorph's valid wrong-case
// spelling rescued to the profile that is really there, "" when the file is
// empty — and whether such a file answered at all: missing, a symlink, a
// directory and an unreadable file all answer no. What the name is worth is
// each reader's own judgment: readActive refuses the invalid spellings and
// re-tightens the file to 0600; doctor reads an empty default as no profile
// selected and never writes.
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

func (l *profileStore) readActiveFile() (string, bool) {
	f := filepath.Join(l.env.dir, "active")
	if !paths.IsRegular(f) {
		return "", false
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return "", false
	}
	name, _ := l.resolveActiveName(strings.TrimRight(string(b), "\n"))
	return name, true
}

// readActiveSpelling is the one validation of the active file's spelling: the
// name a regular, un-symlinked active file spells, whether a live profile
// already answered to it during that read, or ("", false, nil) only when no
// active file exists. A file that exists but cannot be read or tightened is
// invalid, never absent, so no caller launches bare on evidence it could not
// gather. The name is the spelling alone: resolveDefault is the reader that
// requires a live profile to answer to it.
func (l *profileStore) readActiveSpelling() (string, bool, error) {
	f := filepath.Join(l.env.dir, "active")
	fi, err := os.Lstat(f)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, errors.New("invalid active-profile file")
	}
	if !fi.Mode().IsRegular() {
		return "", false, errors.New("invalid active-profile file")
	}
	if os.Chmod(f, 0o600) != nil {
		return "", false, errors.New("invalid active-profile file")
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return "", false, errors.New("invalid active-profile file")
	}
	name, found := l.resolveActiveName(strings.TrimRight(string(b), "\n"))
	if !profile.ValidName(name) {
		return "", false, errors.New("invalid active profile '" + name + "'")
	}
	return name, found, nil
}

// readActive is _ccm_read_active: the default profile, "" when none is set.
// It validates the stored spelling only — a name that is valid but matches no
// conf is still the stored default, as rm and mv need while they clear or move
// it — and takes no existence requirement, as its diagnostic callers need.
func (l *profileStore) readActive() (string, bool) {
	name, _, err := l.readActiveSpelling()
	if err != nil {
		l.env.err(err.Error())
		return "", false
	}
	return name, true
}

// resolveDefault is the one answer to "which profile runs by default?": the
// live profile the active file names, ("", nil) when no active file exists, or
// the refusal the pointer earns — an invalid spelling, an unreadable file, or
// a name no profile in this state root answers to. Callers pass the returned
// name on, so a launch that crosses an exec never reads the pointer again.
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

// readRaw is _ccm_read: the profile's fields, or false after the refusal has
// been printed.
func (l *profileStore) readRaw(name string) (map[string]string, bool) {
	f, err := l.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if err != nil {
		l.env.err(err.Error())
		return nil, false
	}
	return f, true
}

// readQuiet is `_ccm_read 2>/dev/null`.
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

// read is _ccm_read + _ccm_validate_loaded.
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

// settingsSources is _ccm_settings_sources: canon, policy when present, profile layer.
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
