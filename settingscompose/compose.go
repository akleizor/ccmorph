// Package settingscompose projects native settings and folds live edits back into the profile layer.
package settingscompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/argparse"
	"github.com/akleizor/ccmorph/util/paths"
)

// Test hooks: the two reads whose failures the policy tests must provoke.
var (
	readFile     = paths.ReadRegularFile
	readPolicyFn = readPolicy
)

func load(path string) *obj {
	_, doc := readCurrent(path)
	if doc == nil {
		return ordjson.New()
	}
	return doc
}

func readPolicy(profileDir string) *obj {
	policy := join(profileDir, PolicyFile)
	b, err := readFile(policy)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Only an absent entry is optional, not a replaced link.
			if _, lerr := os.Lstat(policy); lerr != nil {
				if errors.Is(lerr, fs.ErrNotExist) {
					return ordjson.New()
				}
				policyFail("%s: %s", policy, lerr.Error())
			}
			policyFail("%s: missing file during policy read", policy)
		}
		policyFail("%s: %s", policy, err.Error())
	}
	doc := decode(ordjson.StripBOM(b), policy+": ", policy+": root is not a JSON object", true)

	doc.Delete(unsetKey) // tombstones belong to profile layers, not to a shared policy
	return doc
}

func canonicalFor(profileDir, canonicalPath string) *obj {
	doc := readPolicyFn(profileDir)
	base := load(canonicalPath)
	mergeInto(base, doc, nil)
	return base
}

func readBytes(path string) []byte {
	b, err := readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		require(err)
	}
	if b == nil {
		b = []byte{}
	}
	return b
}

func encode(doc *obj) []byte {
	return append(ordjson.Marshal(doc, true), '\n')
}

func writeBytes(path string, data []byte) {
	require(paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".settings.", Data: data, Mode: 0o600, Mkdir: 0o700}))
}

func promote(profileDir string) {
	require(os.Rename(join(profileDir, pendingFile), join(profileDir, BaseFile)))
}

// settle only promotes a pending base if the live file reached disk too.
func settle(profileDir string) {
	pending := join(profileDir, pendingFile)
	if data := readBytes(pending); data != nil {
		if bytes.Equal(readBytes(join(profileDir, GeneratedFile)), data) {
			promote(profileDir)
		} else {
			require(os.Remove(pending))
		}
	}
}

func saveBase(profileDir string, data, cur []byte) {
	data = ordjson.StripBOM(data)
	if cur == nil {
		cur = readBytes(join(profileDir, BaseFile))
	}
	if cur == nil || !bytes.Equal(cur, data) {
		writeBytes(join(profileDir, BaseFile), data)
	}
}

// statusLineFor names the profile in the default line; only a valid name can be quoted here.
func statusLineFor(name string) *obj {
	if !profile.ValidName(name) {
		return nil
	}
	line := ordjson.New()
	line.Set("type", "command")
	line.Set("command", "printf 'profile: "+name+"'")
	return line
}

func isProjectedLine(v value) bool {
	o, ok := v.(*obj)
	if !ok {
		return false
	}
	c, _ := getObj(o, "command").(string)
	name, found := strings.CutPrefix(c, "printf 'profile: ")
	name, closed := strings.CutSuffix(name, "'")
	line := statusLineFor(name)
	return found && closed && line != nil && ordjson.Equal(o, line)
}

func backup(profileDir string, content []byte) {
	folder := join(profileDir, backupsDir)
	require(os.MkdirAll(folder, 0o700))
	now := time.Now()
	stamp := now.Format("20060102T150405") + fmt.Sprintf(".%06d", now.UnixNano()%1_000_000)
	target := join(folder, "settings."+stamp+".json")
	require(paths.AtomicWrite(paths.WriteIn{Path: target, Temp: ".settings.", Data: content, Mode: 0o600}))
	old, _ := filepath.Glob(join(paths.GlobQuote(folder), "settings.*.json"))
	sort.Strings(old)
	if len(old) > keepBackups {
		for _, stale := range old[:len(old)-keepBackups] {
			os.Remove(stale)
		}
	}
}

// LockPath names the settings projection lock for a profile.
func LockPath(profileDir string) string { return join(profileDir, lockFile) }

func locked(profileDir string, fn func()) {
	path := LockPath(profileDir)
	require(os.MkdirAll(filepath.Dir(path), 0o700))
	f, err := paths.OpenRegularFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	require(err)
	defer f.Close()
	if !paths.FlockWithin(f, syscall.LOCK_EX) {
		require(fmt.Errorf("%s: lock busy", path))
	}
	fn()
}

var errLiveBusy = errors.New("another session or launch of the profile holds its live lock")

func liveLockFor(profileDir string) string {
	return paths.LiveLockPath(filepath.Dir(profileDir), filepath.Base(profileDir))
}

// Upgrade an already-held description without waiting on our own flock (#939).
// Otherwise open the lock and wait up to wait.
func takeLiveLock(profileDir string, held *os.File, wait time.Duration) (func(), error) {
	path := liveLockFor(profileDir)
	if held != nil {
		if upgraded, restored := paths.TryUpgradeLive(held); !upgraded {
			if !restored {
				return nil, fmt.Errorf("%s: %w, and this launch's shared lock was lost", path, errLiveBusy)
			}
			return nil, fmt.Errorf("%s: %w", path, errLiveBusy)
		}
		return func() { _ = paths.FlockWithin(held, syscall.LOCK_SH) }, nil
	}
	f, err := paths.TakeLiveWithin(path, syscall.LOCK_EX, wait, nil, nil)
	if errors.Is(err, paths.ErrLiveHeld) {
		return nil, fmt.Errorf("%s: %w", path, errLiveBusy)
	}
	if errors.Is(err, paths.ErrLiveIsLink) || errors.Is(err, paths.ErrLiveReplaced) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err != nil {
		return nil, err // the open or mkdir error already names the path
	}
	return func() { f.Close() }, nil
}

func readCurrent(target string) ([]byte, *obj) {
	raw := readBytes(target)
	if raw == nil {
		return nil, nil
	}
	return raw, decode(ordjson.StripBOM(raw), target+": ", target+": root is not a JSON object", false)
}

func refuseSymlinks(profileDir string) {
	for _, name := range []string{GeneratedFile, LayerFile} {
		if paths.IsSymlink(join(profileDir, name)) {
			valueFail("profile settings must be regular files")
		}
	}
}

func saveLayer(profileDir string, layer *obj) {
	path := join(profileDir, LayerFile)
	if !paths.Exists(path) || !ordjson.Equal(load(path), layer) {
		writeBytes(path, encode(layer))
	}
}

// project is nil for fold-only: capture the layer and advance an existing base,
// without writing or backing up settings.json.
type project func(canonical, layer, current *obj, loadBase func() *obj) *obj

func commitProjection(profileDir, target string, raw, baseBytes []byte, current, next *obj) {
	if raw != nil && ordjson.Equal(next, current) {
		saveBase(profileDir, raw, baseBytes)
		return
	}
	if raw != nil {
		backup(profileDir, raw)
	}
	data := encode(next)
	writeBytes(join(profileDir, pendingFile), data)
	writeBytes(target, data)
	promote(profileDir)
}

func compose(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, wait time.Duration, afterRead func(), project project) {
	refuseSymlinks(profileDir)
	release, err := takeLiveLock(profileDir, live, wait)
	if release != nil {
		defer release()
	} else if project == nil {
		valueFail("%s: %v; the settings layer was left as it was", join(profileDir, LayerFile), err)
	}
	// A busy live lock forbids the layer write, not a policy-required projection.
	locked(profileDir, func() {
		settle(profileDir)
		target, basePath := join(profileDir, GeneratedFile), join(profileDir, BaseFile)
		for range 3 {
			raw, current := readCurrent(target)
			canonical := canonicalFor(profileDir, canonicalPath)
			var base *obj
			var baseBytes []byte
			loadBase := func() *obj {
				if base == nil {
					baseBytes, base = readCurrent(basePath)
					if base == nil {
						base = ordjson.New()
					}
				}
				return base
			}
			layer := capture(profileDir, current, canonical, mapping, loadBase)
			var next *obj
			if project != nil {
				next = project(canonical, layer, current, loadBase)
				// Do not replace a live edit that arrived while we read the inputs.
				if disk := readBytes(target); !bytes.Equal(disk, raw) || (disk == nil) != (raw == nil) {
					continue
				}
			}
			if afterRead != nil {
				afterRead()
			}
			if release != nil {
				saveLayer(profileDir, layer)
			}
			if project != nil {
				commitProjection(profileDir, target, raw, baseBytes, current, next)
			} else if raw != nil && paths.Exists(basePath) {
				saveBase(profileDir, raw, nil)
			}
			return
		}
		valueFail("%s kept changing while it was being regenerated", target)
	})
}

// Fold captures live edits under the exclusive live lock. afterRead runs before
// any save, within the locked window; live is the caller's existing shared lock.
func Fold(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, afterRead func()) error {
	return FoldWithin(profileDir, canonicalPath, mapping, live, paths.LockWait, afterRead)
}

// FoldWithin captures live edits within the caller's lock wait budget.
func FoldWithin(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, wait time.Duration, afterRead func()) error {
	if fail := catch(func() { compose(profileDir, canonicalPath, mapping, live, wait, afterRead, nil) }); fail != nil {
		return errors.New(fail.msg)
	}
	return nil
}

type options struct {
	command    string
	profileDir string
	canonical  string
	saved      string
	strip      []string
	mapping    []string
	acw        *string
	modelACW   *string
	usageHook  string
}

const usageLine = "usage: settings-compose [-h] {materialize,fold} ..."

func checkShortFlag(a string) string {
	if !strings.HasPrefix(a, "-") || len(a) <= 1 {
		return ""
	}
	if a == "-h" {
		return "help"
	}
	if _, err := strconv.ParseFloat(a, 64); err != nil {
		return fmt.Sprintf("unrecognized arguments: %s", a)
	}
	return ""
}

func (o *options) setFlag(name, val string) {
	switch name {
	case "--canonical":
		o.canonical = val
	case "--saved":
		o.saved = val
	case "--strip":
		o.strip = append(o.strip, val)
	case "--mapping":
		o.mapping = append(o.mapping, val)
	case "--acw":
		o.acw = &val
	case "--model-acw":
		o.modelACW = &val
	case "--usage-hook":
		o.usageHook = val
	}
}

func parseLongFlag(rest []string, i int, flags []string, o *options) (int, string) {
	a := rest[i]
	name, val, hasVal := strings.Cut(a, "=")
	match := argparse.Matches(name, flags)
	if len(match) != 1 {
		if name == "--help" {
			return i, "help"
		}
		return i, fmt.Sprintf("unrecognized arguments: %s", a)
	}
	name = match[0]
	if !hasVal {
		if i+1 >= len(rest) || argparse.OptionLike(rest[i+1]) {
			return i, fmt.Sprintf("argument %s: expected one argument", name)
		}
		i++
		val = rest[i]
	}
	o.setFlag(name, val)
	return i, ""
}

// parseArgs is a small argparse: --opt value, --opt=value, unique prefixes.
func parseArgs(args []string) (*options, string) {
	if len(args) == 0 {
		return nil, "the following arguments are required: command"
	}
	o := &options{command: args[0], saved: "{}"}
	o.canonical = pyPath(join(paths.ClaudeHome(), GeneratedFile))
	flags := []string{"--canonical", "--mapping", "--usage-hook"}
	switch o.command {
	case "materialize":
		flags = append(flags, "--saved", "--strip", "--acw", "--model-acw")
	case "fold":
	default:
		return nil, fmt.Sprintf("argument command: invalid choice: '%s' (choose from 'materialize', 'fold')", o.command)
	}
	var positionals []string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if a == "--" {
			positionals = append(positionals, rest[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") || len(a) == 2 {
			if bad := checkShortFlag(a); bad != "" {
				return nil, bad
			}
			positionals = append(positionals, a)
			continue
		}
		var bad string
		if i, bad = parseLongFlag(rest, i, flags, o); bad != "" {
			return nil, bad
		}
	}
	if len(positionals) < 1 {
		return nil, "the following arguments are required: profile_dir"
	}
	if len(positionals) > 1 {
		return nil, fmt.Sprintf("unrecognized arguments: %s", strings.Join(positionals[1:], " "))
	}
	o.profileDir, o.canonical = pyPath(positionals[0]), pyPath(o.canonical)
	return o, ""
}

// Main runs `settings-compose <materialize|fold> ...` and returns its exit code.
func Main(args []string, stderr io.Writer) int {
	return MainWithLive(args, stderr, nil)
}

// MainWithLive upgrades the launch's existing lock rather than opening a second one.
func MainWithLive(args []string, stderr io.Writer, live *os.File) int {
	return MainWithLiveWait(args, stderr, live, paths.LockWait)
}

// MainWithLiveWait runs settings-compose within the caller's live-lock wait budget.
func MainWithLiveWait(args []string, stderr io.Writer, live *os.File, wait time.Duration) int {
	o, bad := parseArgs(args)
	if bad != "" {
		fmt.Fprintln(stderr, usageLine)
		if bad == "help" {
			return 0
		}
		fmt.Fprintf(stderr, "settings-compose: error: %s\n", bad)
		return 2
	}
	fail := catch(func() {
		mapping := profile.SetOf(o.mapping)
		if o.command == "fold" {
			compose(o.profileDir, o.canonical, mapping, live, wait, nil, nil)
			return
		}
		saved := decode([]byte(o.saved), "--saved: ", "--saved must be a JSON object", false)
		var acw *int64
		if o.acw != nil && *o.acw != "none" {
			if !ordjson.IsDigits(*o.acw) {
				valueFail("--acw must be a token count or none")
			}
			n, _ := strconv.ParseInt(*o.acw, 10, 64)
			acw = &n
		}
		var modelACW map[string]int64
		if o.modelACW != nil && *o.modelACW != "none" {
			modelACW = parseModelACW(*o.modelACW)
		}
		strip := profile.SetOf(o.strip)
		compose(o.profileDir, o.canonical, mapping, live, wait, nil, func(canonical, layer, current *obj, loadBase func() *obj) *obj {
			top, models := acw, modelACW
			if o.acw == nil {
				if prev := getObj(loadBase(), "autoCompactWindow"); ACWValid(prev) {
					f, _ := prev.(json.Number).Float64()
					n := int64(f)
					top = &n
				}
			}
			if o.modelACW == nil {
				models = prevModelACW(loadBase(), current)
			}
			return build(filepath.Base(o.profileDir), canonical, layer, saved, strip, mapping, top, models, o.usageHook)
		})
	})
	if fail == nil {
		return 0
	}
	fmt.Fprintf(stderr, "settings-compose: %s\n", fail.msg)
	if fail.policy {
		return 3
	}
	return fallbackOrRefuse(o.command, o.profileDir, stderr)
}
