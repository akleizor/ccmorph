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

// KeychainMigrateProfile stores one newly written profile's plain api_key and
// token in the login keychain and rewrites that conf to the reference, if the
// machine has a login keychain. Only <name>.conf — a valid name, a regular non-symlinked file — is touched, so one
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
	text, before, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return nil // leave a refused conf unchanged
	}
	return keychainMoveFields(conf, name, path, text, before)
}

func keychainMoveFields(conf, name, path, text string, before map[string]string) error {
	// Derive the written route from the parsed fields and the refs below,
	// without depending on another read after the write (GH-1163).
	after := make(map[string]string, len(before))
	for k, v := range before {
		after[k] = v
	}
	lines := strings.Split(text, "\n")
	var created []string
	committed := false
	defer func() {
		if !committed {
			for _, ref := range created {
				deleteKeychainItem(ref, path)
			}
		}
	}()
	for i, line := range lines {
		key, material, err := keychainMoveValue(name, line)
		if err != nil {
			return err
		}
		if key == "" {
			continue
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
	return nil
}

// keychainMoveValue selects a nonempty, plain credential.
func keychainMoveValue(name, line string) (string, string, error) {
	key, value, err := profile.ParseConfLine(name, line)
	if err != nil {
		return "", "", err
	}
	if (key != "api_key" && key != "token") || value == "" || profile.IsKeychainRef(value) {
		return "", "", nil
	}
	return key, value, nil
}
