package util

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// ValidConfs is every profile conf under dir, in Glob order: one whose name
// profile's one gate accepts, and not a symlink. The keychain migration and
// the router's profile list shared this rule as two hand-written copies under
// two spellings of the same gate (ctxwindow.ValidProfileName, profile.ValidName);
// one scan holds it now, so the two lists cannot drift (#848). The cli's
// confNames is deliberately unfiltered (zsh parity, cli/verbs.go) and keeps
// its own scan.
func ValidConfs(dir string) []string {
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(dir), "*.conf"))
	var valid []string
	for _, conf := range confs {
		if profile.ValidProfileName(strings.TrimSuffix(filepath.Base(conf), ".conf")) && !paths.IsSymlink(conf) {
			valid = append(valid, conf)
		}
	}
	return valid
}

// ProfileEnv reads, validates and builds the profile's launch environment, one
// VAR=value per entry, with its type. A refusal is the error; removed-key notices
// go to notice.
func ProfileEnv(state, profiles, name string, notice func(string)) (typ string, env []string, err error) {
	f, err := profile.Read(state, name, true, profile.Defaults(), notice)
	if err == nil {
		err = profile.Validate(name, f)
	}
	if err == nil {
		env, err = profile.Env(name, profiles, f)
	}
	if err != nil {
		return "", nil, err
	}
	return f["type"], env, nil
}

// GatewayHooks are the backend facts the gateway tier (adapter) supplies to
// util's generic bridge lifecycle and managed-bridge driver. adapter registers
// them in init so util never imports adapter, keeping the engine tier generic
// (docs/ARCHITECTURE.md "Import boundaries"). Tests and tools that link util
// without the gateway tier leave them unset: an unreadable banner then counts as
// a current bridge, and no install step is named.
type GatewayHooks struct {
	Banner      func(path string) string
	Below       func(out string, major, minor, patch int) bool
	InstallStep func() string
}

var gateway GatewayHooks

// RegisterGateway installs the gateway tier's hooks. adapter calls it from init.
func RegisterGateway(h GatewayHooks) { gateway = h }

// gatewayBanner reads path's version banner; an unset hook reads as empty.
func gatewayBanner(path string) string {
	if gateway.Banner == nil {
		return ""
	}
	return gateway.Banner(path)
}

// gatewayBelow reports whether out names a version older than major.minor.patch;
// an unset hook counts the bridge as current (false).
func gatewayBelow(out string, major, minor, patch int) bool {
	if gateway.Below == nil {
		return false
	}
	return gateway.Below(out, major, minor, patch)
}

// gatewayInstallStep is the gateway backend's install command on this machine.
func gatewayInstallStep() string {
	if gateway.InstallStep == nil {
		return ""
	}
	return gateway.InstallStep()
}

// ListingHasUnsized reports whether the /v1/models listing names a chat model the
// profile (its conf file) has no size, pin or recent miss for, so the sizer is
// worth starting. A conf or listing that cannot be read says yes: the sizer
// decides.
func ListingHasUnsized(conf, listing string) bool {
	_, fields, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return true
	}
	var top map[string]any
	if json.Unmarshal([]byte(listing), &top) != nil || top == nil {
		return true
	}
	data, verdict := ctxwindow.ListingShape(top)
	if verdict == ctxwindow.ListingNotAListing {
		// A 200 that is not a listing is a listing that cannot be read, not an
		// endpoint's empty one: the sizer decides (#767).
		return true
	}
	// One parse of the record serves both tables, where the two wrappers would
	// parse it twice (GH-561).
	d := ctxwindow.ParseDiscovered(fields)
	known, misses := d.Values, d.Misses
	pins := ctxwindow.ManualValues(fields)
	for _, row := range ctxwindow.ListingRows(data) {
		s, _ := row["id"].(string)
		_, pinned := pins[s]
		_, isKnown := known[s]
		_, missed := misses[s]
		if ctxwindow.IsExcluded(fields, s) || isKnown || missed || pinned {
			continue
		}
		return true
	}
	return false
}

// EffortRow is one model's effort override.
type EffortRow struct{ Model, Effort string }

// EffortRows are the per-model effort overrides of a projected model-settings
// document (JSON), by model name.
func EffortRows(doc string) []EffortRow {
	v, err := ordjson.Parse([]byte(doc))
	d := asObj(v)
	if err != nil || d == nil {
		return nil
	}
	rows := asObj(getKey(d, "modelSettings"))
	if rows == nil {
		return nil
	}
	keys := rows.Keys()
	sort.Strings(keys)
	var out []EffortRow
	for _, k := range keys {
		rv, _ := rows.Get(k)
		out = append(out, EffortRow{k, pyStr(getKey(asObj(rv), "effortLevel"))})
	}
	return out
}

// SavedProviderModels are the picker values saved in a provider's .claude.json.
func SavedProviderModels(claudeJSON string) (values []string) {
	var rows []any
	if v, err := loadJSON(claudeJSON); err == nil {
		rows, _ = getKey(asObj(v), "additionalModelOptionsCache").([]any)
	}
	for _, r := range rows {
		if value, ok := getKey(asObj(r), "value").(string); ok && value != "" && !hasSpace(value) {
			values = append(values, value)
		}
	}
	return values
}

// SettingsValid reports whether every existing file named is a JSON object.
func SettingsValid(paths ...string) bool {
	for _, p := range paths {
		v, err := loadJSON(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if asObj(v) == nil {
			return false
		}
	}
	return true
}

// UnwireStatusline drops the statusLine of the settings file at path when its
// command is one ccmorph itself once wired (one of owned).
func UnwireStatusline(path string, owned ...string) error {
	v, err := loadJSON(path)
	if err != nil {
		return nil
	}
	doc := asObj(v)
	if doc == nil {
		return nil
	}
	cmd, _ := getKey(asObj(getKey(doc, "statusLine")), "command").(string)
	if cmd == "" || !slices.Contains(owned, cmd) {
		return nil
	}
	doc.Delete("statusLine")
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".sl.*", Data: []byte(string(ordjson.Marshal(doc, true)) + "\n"), Mode: 0o600})
}

// Test seams: the two calls whose failures the migration tests must provoke.
var (
	rename  = os.Rename
	symlink = os.Symlink
)

// MigrateProfileHome moves a legacy ~/.claude-profiles into the state root under a
// lock. moved reports a move, which the caller announces; the error is the
// message to show.
func MigrateProfileHome(legacy, target string) (moved bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("ccmorph: profile directory migration incomplete: %v", err)
		}
	}()
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return false, err
	}
	if paths.IsSymlink(parent) {
		return false, errors.New("refusing symlinked state root")
	}
	lock := filepath.Join(parent, ".profile-home-migration.lock")
	fd, err := syscall.Open(lock, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: lock, Err: err}
	}
	defer syscall.Close(fd)
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := flockFile(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK {
			return false, err
		}
		if !time.Now().Before(deadline) {
			return false, errors.New("another profile migration is still running; retry shortly")
		}
		time.Sleep(50 * time.Millisecond)
	}
	switch {
	case paths.IsSymlink(legacy):
		if paths.Resolve(legacy) != paths.Resolve(target) || !paths.IsDir(target) || paths.IsSymlink(target) {
			return false, errors.New("legacy profile link points elsewhere; nothing moved")
		}
	case paths.Exists(legacy):
		if !paths.IsDir(legacy) || paths.Exists(target) || paths.IsSymlink(target) {
			return false, errors.New("both profile locations exist or are not directories; nothing moved")
		}
		// Rename on the same filesystem: never copy credentials or merge homes.
		if err := rename(legacy, target); err != nil {
			return false, err
		}
		if err := symlink(target, legacy); err != nil {
			if !paths.Exists(legacy) && !paths.IsSymlink(legacy) {
				rename(target, legacy)
			}
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// ReadSigninKeychain reads the specified Claude Code keychain item.
func ReadSigninKeychain(service, account string) ([]byte, error) {
	return exec.Command("/usr/bin/security", "find-generic-password", "-a", account, "-s", service, "-w").Output()
}

// ReadSigninCredentials reads Claude Code's credential storage for a profile.
func ReadSigninCredentials(dir string, readKeychain func(string, string) ([]byte, error)) ([]byte, error) {
	if runtime.GOOS == "darwin" {
		account := ""
		for _, k := range []string{"LOGNAME", "USER", "LNAME", "USERNAME"} {
			if account = os.Getenv(k); account != "" {
				break
			}
		}
		if account == "" {
			if u, err := user.Current(); err == nil {
				account = u.Username
			}
		}
		sum := sha256.Sum256([]byte(dir))
		return readKeychain("Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8], account)
	}
	return os.ReadFile(filepath.Join(dir, ".credentials.json"))
}

// ReadPrivateRegular reads path only when it names a regular file this
// account wrote, and never waits on what it finds: a FIFO in a directory
// another account can write, or a device that never ends, is refused rather
// than read, and so is a symlink at the final name (nothing ccmorph writes
// there is one), so a planted one cannot send the read somewhere else; a file
// owned by another account, or group and others can write, is not this
// account's record at all (#410). A positive limit also bounds the read, for a
// file whose whole body is one small message at a name anyone can plant.
func ReadPrivateRegular(path string, limit int64, owner int) ([]byte, bool) {
	return readRegular(path, limit, owner, true)
}

// readOwnedRegular reads path only when it names a regular file this account
// owns. The transcript reader follows ccmorph's own carried-session link to
// the file first, and requires the bytes to be this account's; it does not
// apply a shared-TMPDIR record's group/other policy, because a transcript's
// bits are the writer's umask and Claude Code may leave them group-writable —
// such a transcript is still a valid conversation for a hop or a model
// recovery (#410). The read is whole: a conversation's length is the user's.
func readOwnedRegular(path string, limit int64, owner int) ([]byte, bool) {
	return readRegular(path, limit, owner, false)
}

func openOwnedRegular(path string, owner int, private bool) (*os.File, int64, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != owner || (private && fi.Mode().Perm()&0o022 != 0) {
		f.Close()
		return nil, 0, false
	}
	return f, fi.Size(), true
}

func readRegular(path string, limit int64, owner int, private bool) ([]byte, bool) {
	f, size, ok := openOwnedRegular(path, owner, private)
	if !ok {
		return nil, false
	}
	defer f.Close()
	if limit > 0 && size > limit {
		return nil, false
	}
	var r io.Reader = f
	if limit > 0 {
		r = io.LimitReader(f, limit)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, false
	}
	return b, true
}
