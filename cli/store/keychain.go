package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// A credential held in a keychain is written in the conf as a keychain reference,
// a generic password under service ccmorph. Legacy accounts use the profile
// name; new writes allocate a fresh login account even for same-named profiles.
const keychainService = profile.KeychainService

func keychainRef(name, key string) string { return profile.KeychainPrefix + name + "." + key }

// keychainPut stores secret under ref. The secret goes through security's
// stdin script, never argv, so ps never shows it.
func keychainPut(ref, secret, path string) error {
	if strings.ContainsAny(secret, "\x00\r\n") {
		return errors.New("a credential cannot contain NUL or CR/LF")
	}
	q := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	script := "add-generic-password -s " + keychainService + " -a " +
		q(strings.TrimPrefix(ref, profile.KeychainPrefix)) + " -w " + q(secret) + " " + q(path)
	ctx, cancel := context.WithTimeout(context.Background(), profile.KeychainTimeout)
	defer cancel()
	cmd := proc.BoundedCmd(ctx, "security", "-i")
	cmd.Stdin = strings.NewReader(script + "\n")
	out, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		proc.DrainGroup(cmd.Process.Pid, 0)
	}
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		// The tool can echo its input, which includes the secret.
		return errors.New("security add-generic-password failed")
	}
	return nil
}

// KeychainDelete removes the items actually referenced by the removed conf.
// A plain or missing conf does not establish ownership of a legacy account.
func KeychainDelete(name string, raw map[string]string) {
	if profile.ValidProfileName(name) && runtime.GOOS == "darwin" {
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
	args := []string{"delete-generic-password", "-s", keychainService, "-a", strings.TrimPrefix(ref, profile.KeychainPrefix)}
	if path != "" {
		args = append(args, path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), profile.KeychainTimeout)
	defer cancel()
	_ = proc.Run(ctx, "security", args...)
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
	if !profile.ValidProfileName(name) {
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
		return nil // no usable login keychain; keep the mode-0600 conf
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
		return nil // no usable login keychain; keep the mode-0600 confs
	}
	var errs []error
	for _, conf := range util.ValidConfs(state) {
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
		key, material, err := keychainMoveValue(name, old, line)
		if err != nil {
			return err
		}
		if key == "" {
			continue
		}
		if old != "" {
			replaced = append(replaced, keychainRef(old, key))
		}
		if path == "" {
			if path, err = profile.LoginKeychainPath(); err != nil {
				return err
			}
		}
		ref := profile.KeychainPrefix + profile.LoginKeychainAccountPrefix + rand.Text() + "." + name + "." + key
		if err := keychainPut(ref, material, path); err != nil {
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
	if err := paths.AtomicWrite(paths.WriteIn{Path: conf, Temp: ".keychain-tmp.*", Data: []byte(strings.Join(lines, "\n")), Mode: fi.Mode().Perm(), Sync: true}); err != nil {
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

// keychainMoveValue identifies a credential to move and resolves an existing reference.
func keychainMoveValue(name, old, line string) (string, string, error) {
	key, value, err := profile.ParseConfLine(name, line)
	if err != nil {
		return "", "", err
	}
	if (key != "api_key" && key != "token") || value == "" {
		return "", "", nil
	}
	if old == "" {
		if profile.IsKeychainRef(value) {
			return "", "", nil
		}
		return key, value, nil
	}
	if value != keychainRef(old, key) {
		return "", "", nil
	}
	material, err := profile.KeychainGet(value)
	if err != nil {
		return "", "", fmt.Errorf("ccmorph: %s: %s is missing from the keychain", name, value)
	}
	return key, material, nil
}
