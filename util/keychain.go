package util

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
)

// A credential held in a keychain is written in the conf as "keychain:<account>",
// a generic password under service ccmorph. Legacy accounts use the profile
// name; new writes allocate a fresh login account even for same-named profiles.
const keychainService = profile.KeychainService

func keychainRef(profile, key string) string { return "keychain:" + profile + "." + key }

// keychainPut stores secret under ref. The secret goes through security's
// stdin script, never argv, so ps never shows it.
func keychainPut(ref, secret, path string) error {
	if strings.ContainsAny(secret, "\x00\r\n") {
		return errors.New("a credential cannot contain NUL or CR/LF")
	}
	q := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	script := "add-generic-password -s " + keychainService + " -a " +
		q(strings.TrimPrefix(ref, "keychain:")) + " -w " + q(secret) + " " + q(path)
	cmd := exec.Command("security", "-i")
	cmd.Stdin = strings.NewReader(script + "\n")
	if out, err := cmd.CombinedOutput(); err != nil || len(strings.TrimSpace(string(out))) > 0 {
		// The tool can echo its input, which includes the secret.
		return errors.New("security add-generic-password failed")
	}
	return nil
}

// KeychainDelete removes the items actually referenced by the removed conf.
// A plain or missing conf does not establish ownership of a legacy account.
func KeychainDelete(name string, raw map[string]string) {
	if ctxwindow.ValidProfileName(name) && runtime.GOOS == "darwin" {
		keychainDeleteFields(name, raw)
	}
}

func keychainDeleteFields(name string, raw map[string]string) {
	for _, key := range []string{"api_key", "token"} {
		ref := raw[key]
		if ref == keychainRef(name, key) || profile.IsLoginKeychainRef(ref) {
			keychainDeleteRef(ref)
		}
	}
}

func keychainDeleteRef(ref string) {
	var path string
	if profile.IsLoginKeychainRef(ref) {
		var err error
		if path, err = profile.LoginKeychainPath(); err != nil {
			return
		}
	}
	deleteKeychainItem(ref, path)
}

func deleteKeychainItem(ref, path string) {
	args := []string{"delete-generic-password", "-s", keychainService, "-a", strings.TrimPrefix(ref, "keychain:")}
	if path != "" {
		args = append(args, path)
	}
	_ = exec.Command("security", args...).Run()
}

// KeychainRename moves a renamed profile's items and rewrites its conf references.
// The conf is already at <renamed>.conf.
func KeychainRename(state, old, renamed string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	conf := filepath.Join(state, renamed+".conf")
	// New references travel with the conf unchanged. Convert only legacy
	// name-based references, as those were tied to the previous profile name.
	return keychainMove(conf, renamed, "", old)
}

// KeychainMigrate moves every plain api_key and token under state into the login
// keychain, macOS only. A profile whose secret cannot be stored keeps its plain
// value: nothing is lost.
func KeychainMigrate(state string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return keychainWalk(state)
}

// KeychainMigrateProfile stores one newly written profile's plain api_key and
// token in the login keychain and rewrites that conf to the reference, if the
// machine has a login keychain. It is add's own step for a profile the
// state-wide migration cannot have seen: secureDirs migrates before add writes,
// so without this the new key would stay plain until the next launch. Only
// <name>.conf — a valid name, a regular non-symlinked file — is touched, so one
// add never rewrites a sibling. A key that cannot be stored keeps its plain
// value: the conf stays 0600 and nothing is lost. The OS gate is the caller's
// (add asks on darwin); this preflight is what answers whether a keychain is
// actually usable, so the same code runs against a test's fake on any host.
func KeychainMigrateProfile(conf, name string) error {
	if !ctxwindow.ValidProfileName(name) {
		return fmt.Errorf("ccmorph: invalid profile name")
	}
	if filepath.Base(conf) != name+".conf" {
		return fmt.Errorf("ccmorph: %s is not '%s' profile file", conf, name)
	}
	fi, err := os.Lstat(conf)
	if err != nil {
		return fmt.Errorf("ccmorph: %s: %v", name, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("ccmorph: %s is not a regular profile file", conf)
	}
	path, err := profile.LoginKeychainPath()
	if err != nil {
		return nil // no usable login keychain: keep the mode-0600 conf
	}
	return keychainMove(conf, name, path, "")
}

// keychainWalk migrates every valid, non-symlinked conf under state. Split from
// KeychainMigrate so the walk itself (GH-848: the root must reach the glob
// quoted) is testable where no security(1) binary answers; the fake on PATH
// stands in for it there.
func keychainWalk(state string) error {
	path, err := profile.LoginKeychainPath()
	if err != nil {
		return nil // no usable login keychain: keep the mode-0600 confs
	}
	var errs []error
	for _, conf := range ValidConfs(state) {
		name := strings.TrimSuffix(filepath.Base(conf), ".conf")
		text, before, err := ctxwindow.ReadConf(conf)
		if err != nil {
			errs = append(errs, fmt.Errorf("ccmorph: skipping keychain migration for '%s': %w; %s", name, err, profile.Repair(err, name)))
			continue
		}
		if err := keychainMoveFields(conf, name, path, "", text, before); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// keychainMove is the best-effort single-profile path for add and rename.
func keychainMove(conf, name, path, old string) error {
	text, before, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return nil // a refused read does not establish a legacy item to move
	}
	return keychainMoveFields(conf, name, path, old, text, before)
}

// keychainMoveFields stores plain credentials or converts legacy references
// from old on rename. New items use fresh, create-only accounts.
func keychainMoveFields(conf, name, path, old, text string, before map[string]string) error {
	// Derive the written route from the parsed fields and the refs below,
	// without depending on another read after the write (GH-1163).
	after := make(map[string]string, len(before))
	for k, v := range before {
		after[k] = v
	}
	lines := strings.Split(text, "\n")
	var created, replaced []string
	committed := false
	defer func() {
		if !committed {
			for _, ref := range created {
				deleteKeychainItem(ref, path)
			}
		}
	}()
	for i, line := range lines {
		key, value, ok := strings.Cut(line, "=")
		if !ok || (key != "api_key" && key != "token") || value == "" {
			continue
		}
		secret := value
		var err error
		if old != "" {
			if value != keychainRef(old, key) {
				continue
			}
			if secret, err = profile.KeychainGet(value); err != nil {
				return fmt.Errorf("ccmorph: %s: %s is missing from the keychain", name, value)
			}
			replaced = append(replaced, value)
		} else if strings.HasPrefix(value, "keychain:") {
			continue
		}
		if path == "" {
			if path, err = profile.LoginKeychainPath(); err != nil {
				return err
			}
		}
		ref := "keychain:" + profile.LoginKeychainAccountPrefix + rand.Text() + "." + name + "." + key
		if err := keychainPut(ref, secret, path); err != nil {
			return fmt.Errorf("ccmorph: %s keeps its existing %s: %v", name, key, err)
		}
		created = append(created, ref)
		lines[i] = key + "=" + ref
		after[key] = ref
	}
	if len(created) == 0 {
		return nil
	}
	fi, err := os.Stat(conf)
	if err != nil {
		return fmt.Errorf("ccmorph: %s: %v", name, err)
	}
	if err := AtomicWrite(conf, ".keychain-tmp.", []byte(strings.Join(lines, "\n")), fi.Mode().Perm(), true); err != nil {
		return fmt.Errorf("ccmorph: %s: %v", name, err)
	}
	committed = true
	// The key is part of the route fingerprint; the same key under a new
	// spelling must not orphan the profile's discovered windows.
	ctxwindow.Restamp(conf, ctxwindow.RouteFingerprint(before), ctxwindow.RouteFingerprint(after))
	for _, ref := range replaced {
		deleteKeychainItem(ref, "")
	}
	return nil
}

// profileRead: profile-read <state> <name> <secure 0|1> [<profile env> <mapping env>]
// prints the profile's fields as NUL-separated key/value pairs for _ccm_read,
// or the refusal on stdout with exit 1. Removed-key notices go to stderr.
// The two trailing operands are the env-key lists a v0.4.3 launcher still passes
// when it outlives an update (#137); the lists live in Go now (#130), so they
// are accepted and ignored.
func profileRead(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 3 && len(args) != 5 {
		return 2
	}
	fields, err := profile.Read(args[0], args[1], args[2] == "1",
		profile.Defaults(),
		func(line string) { fmt.Fprintln(errw, line) })
	if err != nil {
		io.WriteString(out, err.Error())
		return 1
	}
	var b strings.Builder
	for k, v := range fields {
		b.WriteString(k + "\x00" + v + "\x00")
	}
	io.WriteString(out, b.String()+".") // $(…) strips trailing NULs; the dot keeps the last empty value
	return 0
}

// ProfileEnv reads, validates and builds the profile's launch environment, one
// VAR=value per entry, with its type. A refusal is the error; removed-key notices
// go to notice.
func ProfileEnv(state, profiles, name string, notice func(string)) (typ string, env []string, err error) {
	typ, _, env, err = ProfileEnvWithProvider(state, profiles, name, notice)
	return
}

// ProfileEnvWithProvider also returns the configured provider from the same
// validated profile as the launch environment.
func ProfileEnvWithProvider(state, profiles, name string, notice func(string)) (typ, provider string, env []string, err error) {
	f, err := profile.Read(state, name, true, profile.Defaults(), notice)
	if err == nil {
		err = profile.Validate(name, f)
	}
	if err == nil {
		env, err = profile.Env(name, profiles, f)
	}
	if err != nil {
		return "", "", nil, err
	}
	return f["type"], f["provider"], env, nil
}

// profileEnv is `util profile-env <state dir> <profiles dir> <name>`: ProfileEnv as
// text, one VAR=value per line after a first `type=<type>` line. A refusal goes to
// stdout with exit 1. A v0.4.3 launcher's two trailing env-key list operands are
// accepted and ignored (#137, tests/old_launcher_contract_test.py).
func profileEnv(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 3 && len(args) != 5 {
		return 2
	}
	typ, env, err := ProfileEnv(args[0], args[1], args[2], func(line string) { fmt.Fprintln(errw, line) })
	if err != nil {
		io.WriteString(out, err.Error())
		return 1
	}
	fmt.Fprintln(out, "type="+typ)
	for _, l := range env {
		fmt.Fprintln(out, l)
	}
	return 0
}
