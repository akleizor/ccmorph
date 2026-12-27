package rc

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// SettingReader identifies one rc-hosts settings reader. A reader only sees a
// line through the prefix the active Settings registry registers it under, so
// removing the registry entry silences the reader and its parse skip together.
type SettingReader int

const (
	ReaderIdleDays SettingReader = iota
	ReaderPurgeDays
	ReaderParkHours
	ReaderPermission
	ReaderInference
	ReaderRetire
	ReaderTierMap
)

// TierPrefix is the settings prefix for explicit tier overrides.
const TierPrefix = "tier."

// Numeric setting defaults, matching the Python RC's documented limits.
const (
	DefaultIdleDays  = 1.0
	DefaultPurgeDays = 7.0
	DefaultParkHours = 6.0
)

// SettingEntry pairs one settings prefix with its explicit reader.
type SettingEntry struct {
	Prefix string
	Reader SettingReader
}

// Settings is one immutable settings registry. The Python RC keeps the
// registry in a module global; Go callers construct one per use so the package
// has no mutable global state. Dropping an entry from the slice passed to
// NewSettings silences that reader and stops Parse skipping its lines.
type Settings struct {
	entries []SettingEntry
}

// NewSettings builds a Settings registry from entries.
func NewSettings(entries []SettingEntry) Settings {
	return Settings{entries: append([]SettingEntry(nil), entries...)}
}

// SettingsRegistry returns a fresh copy of the default settings registry, in
// the order parse uses for its skip prefixes.
func SettingsRegistry() []SettingEntry {
	return []SettingEntry{
		{Prefix: "idle_days=", Reader: ReaderIdleDays},
		{Prefix: "purge_days=", Reader: ReaderPurgeDays},
		{Prefix: "park_hours=", Reader: ReaderParkHours},
		{Prefix: "permission=", Reader: ReaderPermission},
		{Prefix: "inference=", Reader: ReaderInference},
		{Prefix: "retire=", Reader: ReaderRetire},
		{Prefix: TierPrefix, Reader: ReaderTierMap},
	}
}

// DefaultSettings returns a Settings built from the default registry.
func DefaultSettings() Settings {
	return NewSettings(SettingsRegistry())
}

// Entries returns a copy of the registry entries in order.
func (s Settings) Entries() []SettingEntry {
	return append([]SettingEntry(nil), s.entries...)
}

// Prefixes returns the registered settings prefixes in order, the tuple Parse
// skips as "settings, not folders".
func (s Settings) Prefixes() []string {
	out := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e.Prefix)
	}
	return out
}

func (s Settings) prefix(reader SettingReader) (string, bool) {
	for _, e := range s.entries {
		if e.Reader == reader {
			return e.Prefix, true
		}
	}
	return "", false
}

// SettingsPrefixes returns the default registry's prefixes in order.
func SettingsPrefixes() []string {
	return DefaultSettings().Prefixes()
}

// ConfigLine is one config line under Python's config_lines rule: Raw is the
// split line, Text is cut at the first '#' and stripped.
type ConfigLine struct {
	Raw  string
	Text string
}

// ConfigLines splits text with Python splitlines semantics and applies the
// one line rule every reader and Parse share.
func ConfigLines(text string) []ConfigLine {
	rawLines := pySplitLines(text)
	lines := make([]ConfigLine, 0, len(rawLines))
	for _, raw := range rawLines {
		head, _, _ := strings.Cut(raw, "#")
		lines = append(lines, ConfigLine{Raw: raw, Text: pyStrip(head)})
	}
	return lines
}

// SettingText returns the stripped value a line under the line rule names for
// prefix, or "" when the line does not start with prefix.
func SettingText(line, prefix string) string {
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	return pyStrip(line[len(prefix):])
}

// Values returns every non-empty value of the lines reader reads, under its
// registered prefix. An unmapped reader reads nothing.
func (s Settings) Values(text string, reader SettingReader) []string {
	prefix, ok := s.prefix(reader)
	if !ok {
		return nil
	}
	var values []string
	for _, cl := range ConfigLines(text) {
		if value := SettingText(cl.Text, prefix); value != "" {
			values = append(values, value)
		}
	}
	return values
}

// Value returns the first non-empty value reader reads, or ("", false) when
// the line or registry entry is absent.
func (s Settings) Value(text string, reader SettingReader) (string, bool) {
	values := s.Values(text, reader)
	if len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// Values returns every value of the lines reader reads under the default
// registry.
func SettingValues(text string, reader SettingReader) []string {
	return DefaultSettings().Values(text, reader)
}

// Value returns the first value reader reads under the default registry.
func SettingValue(text string, reader SettingReader) (string, bool) {
	return DefaultSettings().Value(text, reader)
}

// PermissionModes returns the permission modes a session accepts, in Python's
// order.
func PermissionModes() []string {
	return []string{"default", "acceptEdits", "auto", "bypassPermissions", "dontAsk", "plan"}
}

func validPermissionMode(value string) bool {
	for _, mode := range PermissionModes() {
		if value == mode {
			return true
		}
	}
	return false
}

// PermissionMode returns permission=<mode>, or ("", false) when absent or not
// one of PermissionModes. An invalid value is named on one log line so an
// operator cannot believe a mode is in force when it was ignored.
func (s Settings) PermissionMode(text string, log func(string)) (string, bool) {
	prefix, registered := s.prefix(ReaderPermission)
	if !registered {
		return "", false
	}
	value, ok := s.Value(text, ReaderPermission)
	if !ok {
		return "", false
	}
	if validPermissionMode(value) {
		return value, true
	}
	logLine(log, "config: "+prefix+value+" is not one of "+strings.Join(PermissionModes(), ", ")+"; ignoring the line")
	return "", false
}

// PermissionMode reads permission= under the default registry.
func PermissionMode(text string, log func(string)) (string, bool) {
	return DefaultSettings().PermissionMode(text, log)
}

// InferenceName returns the profile a line-start-anchored inference=<profile>
// names, or ("", false) when the config carries none.
func (s Settings) InferenceName(text string) (string, bool) {
	return s.Value(text, ReaderInference)
}

// InferenceName reads inference= under the default registry.
func InferenceName(text string) (string, bool) {
	return DefaultSettings().InferenceName(text)
}

// Inference returns the literal inference profile as written, or "" with no
// line.
func (s Settings) Inference(text string) string {
	value, _ := s.InferenceName(text)
	return value
}

// Inference reads inference= under the default registry.
func Inference(text string) string {
	value, _ := InferenceName(text)
	return value
}

func isNumericSetting(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if (value[i] < '0' || value[i] > '9') && value[i] != '.' {
			return false
		}
	}
	return true
}

// DaysSetting reads a numeric setting reader reads, or fallback when the line
// is absent, malformed, or no longer registered. A malformed value is logged
// with the default it fell back to instead of crashing supervision.
func (s Settings) DaysSetting(text string, reader SettingReader, fallback float64, log func(string)) float64 {
	prefix, registered := s.prefix(reader)
	if !registered {
		return fallback
	}
	value, ok := s.Value(text, reader)
	if !ok {
		return fallback
	}
	if isNumericSetting(value) {
		parsed, err := strconv.ParseFloat(value, 64)
		if err == nil || errors.Is(err, strconv.ErrRange) {
			return parsed
		}
	}
	logLine(log, "config: "+prefix+value+" is not a number; using the default "+
		strconv.FormatFloat(fallback, 'g', -1, 64))
	return fallback
}

// DaysSetting reads a numeric setting under the default registry.
func DaysSetting(text string, reader SettingReader, fallback float64, log func(string)) float64 {
	return DefaultSettings().DaysSetting(text, reader, fallback, log)
}

// IdleDays returns idle_days, defaulting to DefaultIdleDays.
func (s Settings) IdleDays(text string, log func(string)) float64 {
	return s.DaysSetting(text, ReaderIdleDays, DefaultIdleDays, log)
}

// IdleDays reads idle_days under the default registry.
func IdleDays(text string, log func(string)) float64 {
	return DefaultSettings().IdleDays(text, log)
}

// PurgeDays returns purge_days, defaulting to DefaultPurgeDays.
func (s Settings) PurgeDays(text string, log func(string)) float64 {
	return s.DaysSetting(text, ReaderPurgeDays, DefaultPurgeDays, log)
}

// PurgeDays reads purge_days under the default registry.
func PurgeDays(text string, log func(string)) float64 {
	return DefaultSettings().PurgeDays(text, log)
}

// ParkHours returns park_hours, defaulting to DefaultParkHours.
func (s Settings) ParkHours(text string, log func(string)) float64 {
	return s.DaysSetting(text, ReaderParkHours, DefaultParkHours, log)
}

// ParkHours reads park_hours under the default registry.
func ParkHours(text string, log func(string)) float64 {
	return DefaultSettings().ParkHours(text, log)
}

func logLine(log func(string), message string) {
	if log != nil {
		log(message)
	}
}

func pySplitFields(s string) []string {
	var fields []string
	start := -1
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isPySpace(r) {
			if start >= 0 {
				fields = append(fields, s[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
		i += size
	}
	if start >= 0 {
		fields = append(fields, s[start:])
	}
	return fields
}

func expandUserPath(path string, getenv func(string) string) string {
	if path == "" || path[0] != '~' {
		return path
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home := getenv("HOME")
		if home == "" {
			if u, err := user.Current(); err == nil {
				home = u.HomeDir
			}
		}
		if home == "" {
			return path
		}
		return home + path[1:]
	}
	slash := strings.IndexByte(path, '/')
	name, suffix := path[1:], ""
	if slash >= 0 {
		name, suffix = path[1:slash], path[slash:]
	}
	if name == "" {
		return path
	}
	u, err := user.Lookup(name)
	if err != nil || u.HomeDir == "" {
		return path
	}
	return u.HomeDir + suffix
}

func symlinkLoopErr(path string) error {
	if _, err := filepath.EvalSymlinks(path); err != nil && errors.Is(err, syscall.ELOOP) {
		return err
	}
	if _, err := os.Stat(path); err != nil && errors.Is(err, syscall.ELOOP) {
		return err
	}
	return nil
}

func resolveConfigPath(path string, getenv func(string) string, log func(string)) (string, bool) {
	expanded := expandUserPath(path, getenv)
	if strings.IndexByte(expanded, 0) >= 0 {
		logLine(log, "config: cannot resolve "+strconv.Quote(path)+" (embedded null byte)")
		return "", false
	}
	if err := symlinkLoopErr(expanded); err != nil {
		logLine(log, "config: cannot resolve "+strconv.Quote(path)+" ("+err.Error()+")")
		return "", false
	}
	resolved, err := resolveLogicalPath(expanded)
	if err != nil {
		logLine(log, "config: cannot resolve "+strconv.Quote(path)+" ("+err.Error()+")")
		return "", false
	}
	return resolved, true
}

// ResolveConfigPath expands a config path and returns the canonical absolute
// form every comparison uses, logging and answering false for a path that
// cannot be canonicalised (an embedded NUL byte or a symlink loop).
func ResolveConfigPath(path string, log func(string)) (string, bool) {
	return resolveConfigPath(path, os.Getenv, log)
}

// RetireSet returns the canonical folders retire= lines retire from hosting.
// Unresolvable markers are dropped because they can match no folder.
func (s Settings) RetireSet(text string, log func(string)) map[string]struct{} {
	retired := make(map[string]struct{})
	for _, value := range s.Values(text, ReaderRetire) {
		folder, ok := resolveConfigPath(value, os.Getenv, log)
		if !ok {
			continue
		}
		retired[folder] = struct{}{}
	}
	return retired
}

// RetireSet reads retire= under the default registry.
func RetireSet(text string, log func(string)) map[string]struct{} {
	return DefaultSettings().RetireSet(text, log)
}

func routeOverride(rest string) string {
	for offset := 0; offset < len(rest); {
		index := strings.Index(rest[offset:], "route=")
		if index < 0 {
			return ""
		}
		start := offset + index + len("route=")
		if start < len(rest) {
			r, _ := utf8.DecodeRuneInString(rest[start:])
			if !isPySpace(r) {
				end := start
				for end < len(rest) {
					rr, size := utf8.DecodeRuneInString(rest[end:])
					if isPySpace(rr) {
						break
					}
					end += size
				}
				return rest[start:end]
			}
		}
		offset = start
	}
	return ""
}

func hasAnyPrefix(line string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// HostEntry is one hosted folder: its canonical absolute path, route and
// remote-control arguments.
type HostEntry struct {
	Folder string
	Route  string
	Args   []string
}

type pendingHost struct {
	folder   string
	ownRoute string
	args     []string
}

// Parse returns {absolute folder: (route, args)} in config order, excluding
// retired hosts, using the settings registry's prefixes as the settings skip
// list so settings lines never become folders.
func (s Settings) Parse(text string, log func(string)) []HostEntry {
	route := ""
	retired := s.RetireSet(text, log)
	prefixes := s.Prefixes()
	order := make([]string, 0)
	folders := make(map[string]pendingHost)

	for _, cl := range ConfigLines(text) {
		line := cl.Text
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "route=") {
			route = pyStrip(line[len("route="):])
			continue
		}
		if hasAnyPrefix(line, prefixes) {
			continue
		}
		head, args, _ := strings.Cut(line, " -- ")
		path, rest, _ := strings.Cut(head, " ")
		folder, ok := resolveConfigPath(path, os.Getenv, log)
		if !ok {
			continue
		}
		if _, isRetired := retired[folder]; isRetired {
			continue
		}
		argv := pySplitFields(args)
		refused := false
		for _, arg := range argv {
			if arg == "--session-id" {
				refused = true
				break
			}
		}
		if refused {
			logLine(log, folder+": refused, pinned --session-id hosts are not supported in rc-hosts (use ccmorph-rc directly)")
			continue
		}
		if _, exists := folders[folder]; !exists {
			order = append(order, folder)
		}
		folders[folder] = pendingHost{folder: folder, ownRoute: routeOverride(rest), args: argv}
	}

	out := make([]HostEntry, 0, len(order))
	for _, folder := range order {
		pending := folders[folder]
		hostRoute := pending.ownRoute
		if hostRoute == "" {
			hostRoute = route
		}
		if hostRoute == "" {
			continue
		}
		out = append(out, HostEntry{Folder: pending.folder, Route: hostRoute, Args: pending.args})
	}
	return out
}

// ParseConfig parses rc-hosts config text under the default settings registry.
func ParseConfig(text string, log func(string)) []HostEntry {
	return DefaultSettings().Parse(text, log)
}
