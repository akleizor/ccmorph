package rc

import (
	"errors"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Default numeric settings matching ccmorph-rc-hosts.
const (
	DefaultIdleDays  = 1.0
	DefaultPurgeDays = 7.0
	DefaultParkHours = 6.0
)

// SettingID identifies a registered hosts-config setting in SettingsRegistry.
type SettingID int

const (
	SettingIdleDays SettingID = iota + 1
	SettingPurgeDays
	SettingParkHours
	SettingPermission
	SettingInference
	SettingRetire
	SettingTier
)

// SettingsEntry binds one line-start prefix to its logical setting reader.
type SettingsEntry struct {
	Prefix string
	ID     SettingID
}

// SettingsRegistry is the single source of truth for rc-hosts settings lines
// (everything except `route=`, which ParseHostsConfig handles directly). Every
// reader looks up its prefix here, and ParseHostsConfig skips every registered
// prefix so a documented setting can never become a ghost folder (GH-655).
func SettingsRegistry() []SettingsEntry {
	return []SettingsEntry{
		{Prefix: "idle_days=", ID: SettingIdleDays},
		{Prefix: "purge_days=", ID: SettingPurgeDays},
		{Prefix: "park_hours=", ID: SettingParkHours},
		{Prefix: "permission=", ID: SettingPermission},
		{Prefix: "inference=", ID: SettingInference},
		{Prefix: "retire=", ID: SettingRetire},
		{Prefix: "tier.", ID: SettingTier},
	}
}

// SettingsPrefixes returns the line-start prefixes skipped by ParseHostsConfig,
// derived directly from SettingsRegistry.
func SettingsPrefixes() []string {
	reg := SettingsRegistry()
	out := make([]string, len(reg))
	for i, e := range reg {
		out[i] = e.Prefix
	}
	return out
}

// SettingsKey returns the registered prefix for id, or ("", false) if absent.
func SettingsKey(id SettingID) (string, bool) {
	for _, e := range SettingsRegistry() {
		if e.ID == id {
			return e.Prefix, true
		}
	}
	return "", false
}

// PermissionModes returns the valid values for `permission=<mode>`.
func PermissionModes() []string {
	return []string{"default", "acceptEdits", "auto", "bypassPermissions", "dontAsk", "plan"}
}

// ConfigLine holds a raw line alongside its comment-stripped, whitespace-trimmed
// form under the single rc-hosts line rule (GH-847).
type ConfigLine struct {
	Raw   string
	Clean string
}

// ConfigLines applies the one rc-hosts line rule: split using Python's
// str.splitlines(), cut at the first `#`, and trim using Python's str.strip().
func ConfigLines(text string) []ConfigLine {
	raws := pySplitLines(text)
	out := make([]ConfigLine, len(raws))
	for i, raw := range raws {
		head, _, _ := strings.Cut(raw, "#")
		out[i] = ConfigLine{Raw: raw, Clean: pyStrip(head)}
	}
	return out
}

// SettingText returns the stripped remainder of an already-cleaned config line
// when it begins with prefix, or "" otherwise.
func SettingText(line, prefix string) string {
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	return pyStrip(line[len(prefix):])
}

// SettingValues returns every non-empty value for setting id under ConfigLines.
func SettingValues(text string, id SettingID) []string {
	prefix, ok := SettingsKey(id)
	if !ok {
		return nil
	}
	var values []string
	for _, cl := range ConfigLines(text) {
		if v := SettingText(cl.Clean, prefix); v != "" {
			values = append(values, v)
		}
	}
	return values
}

// SettingValue returns the first non-empty value for setting id, or ("", false).
func SettingValue(text string, id SettingID) (string, bool) {
	values := SettingValues(text, id)
	if len(values) == 0 {
		return "", false
	}
	return values[0], true
}

func emitConfigLog(logf func(string, ...any), format string, args ...any) {
	if logf != nil {
		logf(format, args...)
	}
}

// PermissionMode reads `permission=<mode>`. Absent returns ""; an unrecognized
// mode logs a single refusal line and returns "".
func PermissionMode(text string, logf func(string, ...any)) string {
	val, ok := SettingValue(text, SettingPermission)
	if !ok {
		return ""
	}
	modes := PermissionModes()
	if slices.Contains(modes, val) {
		return val
	}
	prefix, _ := SettingsKey(SettingPermission)
	emitConfigLog(logf, "config: %s%s is not one of %s; ignoring the line", prefix, val, strings.Join(modes, ", "))
	return ""
}

// InferenceName returns the literal profile named by `inference=<profile>`, or
// ("", false) when absent.
func InferenceName(text string) (string, bool) {
	return SettingValue(text, SettingInference)
}

// Inference returns the literal `inference=<profile>` value or "" when absent.
func Inference(text string) string {
	v, _ := InferenceName(text)
	return v
}

func isASCIIFloatChars(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

// DaysSetting reads a non-negative floating-point setting under ConfigLines,
// falling back to def (and logging once) when malformed.
func DaysSetting(text string, id SettingID, def float64, logf func(string, ...any)) float64 {
	val, ok := SettingValue(text, id)
	if !ok {
		return def
	}
	if isASCIIFloatChars(val) {
		if parsed, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
			return parsed
		}
	}
	prefix, _ := SettingsKey(id)
	emitConfigLog(logf, "config: %s%s is not a number; using the default %g", prefix, val, def)
	return def
}

// IdleDays reads `idle_days=` or returns DefaultIdleDays.
func IdleDays(text string, logf func(string, ...any)) float64 {
	return DaysSetting(text, SettingIdleDays, DefaultIdleDays, logf)
}

// PurgeDays reads `purge_days=` or returns DefaultPurgeDays.
func PurgeDays(text string, logf func(string, ...any)) float64 {
	return DaysSetting(text, SettingPurgeDays, DefaultPurgeDays, logf)
}

// ParkHours reads `park_hours=` or returns DefaultParkHours (0 keeps all idle processes).
func ParkHours(text string, logf func(string, ...any)) float64 {
	return DaysSetting(text, SettingParkHours, DefaultParkHours, logf)
}

func expandUserPath(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	sep := strings.IndexByte(p, '/')
	var userPart, rest string
	if sep < 0 {
		userPart = p[1:]
	} else {
		userPart = p[1:sep]
		rest = p[sep:]
	}
	var home string
	if userPart == "" {
		if env := os.Getenv("HOME"); env != "" {
			home = env
		} else if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	} else if u, err := user.Lookup(userPart); err == nil {
		home = u.HomeDir
	}
	if home == "" {
		return p
	}
	if rest == "" {
		return home
	}
	return strings.TrimRight(home, "/") + rest
}

// resolveStrictFalse mirrors Python's Path(path).resolve(strict=False):
// resolves every symlink encountered along existing prefixes (rejecting cycles
// past maxSymlinkHops), while normalizing remaining missing components.
func resolveStrictFalse(path string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", errors.New("embedded null byte")
	}
	if path == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd
	}
	var cur string
	var rest string
	if strings.HasPrefix(path, "/") {
		cur = "/"
		rest = strings.TrimLeft(path, "/")
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		resolvedCwd, err := resolveStrictFalse(cwd)
		if err != nil {
			return "", err
		}
		cur = resolvedCwd
		rest = path
	}
	hops := 0
	for rest != "" {
		var comp string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			comp = rest[:i]
			rest = rest[i+1:]
		} else {
			comp = rest
			rest = ""
		}
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		var next string
		if cur == "/" {
			next = "/" + comp
		} else {
			next = cur + "/" + comp
		}
		fi, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				cur = next
				continue
			}
			// Non-ENOENT stat errors (e.g. ENOTDIR when a non-dir parent is traversed):
			// continue lexically unless an OS error prevents symlink inspection.
			cur = next
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", &SymlinkLoopError{Path: next}
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if strings.HasPrefix(target, "/") {
				cur = "/"
				target = strings.TrimLeft(target, "/")
			}
			if rest == "" {
				rest = target
			} else if target != "" {
				rest = target + "/" + rest
			}
			continue
		}
		cur = next
	}
	return cur, nil
}

// ResolveConfigPath canonicalizes a config path like Python's
// `str(Path(os.path.expanduser(path)).resolve())`, logging and returning
// ("", false) when the path cannot be resolved (symlink loop, NUL byte, etc.).
func ResolveConfigPath(path string, logf func(string, ...any)) (string, bool) {
	if strings.ContainsRune(path, 0) {
		emitConfigLog(logf, "config: cannot resolve %q (embedded null byte)", path)
		return "", false
	}
	expanded := expandUserPath(path)
	resolved, err := resolveStrictFalse(expanded)
	if err != nil {
		emitConfigLog(logf, "config: cannot resolve %q (%v)", path, err)
		return "", false
	}
	return resolved, true
}

// RetireSet returns the canonical paths listed under `retire=` lines.
func RetireSet(text string, logf func(string, ...any)) map[string]struct{} {
	out := make(map[string]struct{})
	for _, raw := range SettingValues(text, SettingRetire) {
		if resolved, ok := ResolveConfigPath(raw, logf); ok {
			out[resolved] = struct{}{}
		}
	}
	return out
}

// HostSpec is one parsed folder entry in rc-hosts config.
type HostSpec struct {
	Route string
	Args  []string
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// pyFields splits s on runs of Python whitespace (matching str.split()).
func pyFields(s string) []string {
	var fields []string
	start := -1
	for i, r := range s {
		if isPySpace(r) {
			if start >= 0 {
				fields = append(fields, s[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		fields = append(fields, s[start:])
	}
	return fields
}

// extractInlineRoute mirrors Python `re.search(r"route=(\S+)", rest)`.
func extractInlineRoute(rest string) string {
	idx := strings.Index(rest, "route=")
	if idx < 0 {
		return ""
	}
	tail := rest[idx+len("route="):]
	if tail == "" {
		return ""
	}
	end := len(tail)
	for i, r := range tail {
		if isPySpace(r) {
			end = i
			break
		}
	}
	return tail[:end]
}

// ParseHostsConfig parses rc-hosts config text into {canonical folder: HostSpec},
// excluding retired folders, unresolvable paths, settings lines, entries pinning
// `--session-id`, and entries without an effective route.
func ParseHostsConfig(text string, logf func(string, ...any)) map[string]HostSpec {
	defaultRoute := ""
	prefixes := SettingsPrefixes()
	retired := RetireSet(text, logf)
	type pendingHost struct {
		ownRoute string
		args     []string
	}
	parsed := make(map[string]pendingHost)
	for _, cl := range ConfigLines(text) {
		line := cl.Clean
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "route=") {
			defaultRoute = pyStrip(line[len("route="):])
			continue
		}
		if hasAnyPrefix(line, prefixes) {
			continue
		}
		head, args, _ := strings.Cut(line, " -- ")
		rawPath, rest, _ := strings.Cut(head, " ")
		folder, ok := ResolveConfigPath(rawPath, logf)
		if !ok {
			continue
		}
		if _, isRetired := retired[folder]; isRetired {
			continue
		}
		argv := pyFields(args)
		if slices.Contains(argv, "--session-id") {
			emitConfigLog(logf, "%s: refused, pinned --session-id hosts are not supported in rc-hosts (use ccmorph-rc directly)", folder)
			continue
		}
		parsed[folder] = pendingHost{
			ownRoute: extractInlineRoute(rest),
			args:     argv,
		}
	}
	out := make(map[string]HostSpec, len(parsed))
	for folder, item := range parsed {
		route := item.ownRoute
		if route == "" {
			route = defaultRoute
		}
		if route == "" {
			continue
		}
		out[folder] = HostSpec{Route: route, Args: item.args}
	}
	return out
}
