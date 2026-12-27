// Package ctxwindow resolves, discovers and stores per-model context windows.
package ctxwindow

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	// CCDefaultWindow is Claude Code's own window for a model nothing sized.
	CCDefaultWindow = 200_000
	// UnknownBudget is the compaction budget for a routed model nothing could
	// size: Claude Code's 200,000 sits above real walls, and compacting early on a
	// big model is recoverable.
	UnknownBudget = 128_000
	oneM          = 1_000_000
)

// DeclaredFields are the listing fields a gateway may use to state a window.
var DeclaredFields = []string{"max_input_tokens", "max_context_length", "context_length", "context_window"}

// ValidProfileName uses the same profile-name gate as launch.
func ValidProfileName(s string) bool { return profile.ValidProfileName(s) }

// StateDir is where ccmorph keeps profile configuration.
func StateDir() string { return paths.ProfileRoot() }

// ProfilePath is the conf file for a profile (MODEL_WINDOW_PROFILE_CONF overrides).
func ProfilePath(profile string) (string, error) {
	if !ValidProfileName(profile) {
		return "", errors.New("invalid profile name")
	}
	return profilePath(profile), nil
}

// profilePath is the conf path both name gates share.
func profilePath(name string) string {
	if v := os.Getenv("MODEL_WINDOW_PROFILE_CONF"); v != "" {
		return filepath.Clean(v)
	}
	return filepath.Join(StateDir(), name+".conf")
}

// ReadConf returns the conf text and its key=value fields, merging the
// profile's models.json sidecar into context_discovered when not inline.
func ReadConf(path string) (string, map[string]string, error) {
	f, err := openConf(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return "", nil, err
	}
	return decodeConf(path, b, func() []byte { return readSidecar(path) })
}

func openConf(path string) (*os.File, error) {
	if paths.IsSymlink(path) {
		return nil, errors.New("profile configuration must not be a symlink")
	}
	return os.Open(path)
}

// decodeConf uses the launch syntax and prefers an inline record to the sidecar.
func decodeConf(path string, data []byte, loadSidecar func() []byte) (string, map[string]string, error) {
	text, err := textOf(data, path)
	if err != nil {
		return "", nil, err
	}
	fields, err := parseConf(path, text)
	if err != nil {
		return "", nil, err
	}
	// Machine-written windows live beside the profile; a conf that still carries
	// the old inline record wins until the next save moves it out.
	if _, inline := fields["context_discovered"]; !inline {
		if sidecar := loadSidecar(); sidecar != nil {
			fields["context_discovered"] = string(sidecar)
		}
	}
	return text, fields, nil
}

// readSidecar reads the conf's models.json sidecar, returning nil when absent
// or unreadable.
func readSidecar(path string) []byte {
	data, err := os.ReadFile(DiscoveredPath(path))
	if err != nil {
		return nil
	}
	return data
}

// textOf is bytes as a conf's text, unchanged: a carriage return is a fault
// profile.ParseConf names, never read as a newline the launch would refuse.
var textOf = func(b []byte, path string) (string, error) {
	if !utf8.Valid(b) {
		return "", fmt.Errorf("%s is not valid UTF-8", path)
	}
	return string(b), nil
}

// parseConf uses launch syntax but rejects duplicate keys even for keys launch ignores.
func parseConf(path, text string) (map[string]string, error) {
	name := strings.TrimSuffix(filepath.Base(path), ".conf")
	fields := map[string]string{}
	err := profile.ParseConf(name, text, func(k, v string) error {
		if _, twice := fields[k]; twice {
			return profile.DuplicateKeyError(name, k)
		}
		fields[k] = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// glob is fnmatch's `*` and `?`: a model id may hold "/" and "[1m]", which are plain characters here.
func glob(name, pattern string) bool {
	if !strings.ContainsAny(pattern, "*?") {
		return name == pattern
	}
	var re strings.Builder
	re.WriteString("(?s)^")
	for _, r := range pattern {
		switch r {
		case '*':
			re.WriteString(".*")
		case '?':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String()).MatchString(name)
}

// Positive is positive(value) for a string: up to ten ASCII digits, above zero.
func Positive(value string) (int64, bool) {
	if value == "" || len(value) > 10 {
		return 0, false
	}
	var n int64
	for _, c := range value {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, n > 0
}

// ParseTokens is Positive with the k/m scale people type: "100k" and "2m" are
// the token counts they mean, resolved to plain digits. The scaled value keeps
// Positive's ten-digit bound.
func ParseTokens(value string) (int64, bool) {
	if n, ok := Positive(value); ok {
		return n, true
	}
	if len(value) < 2 {
		return 0, false
	}
	var scale int64
	switch value[len(value)-1] {
	case 'k', 'K':
		scale = 1_000
	case 'm', 'M':
		scale = 1_000_000
	default:
		return 0, false
	}
	n, ok := Positive(value[:len(value)-1])
	if !ok || n > (9_999_999_999/scale) {
		return 0, false
	}
	return n * scale, true
}

// RealID undoes the translator disguise: claude-<cover>-dd-<reversed id> -> the true id.
func RealID(modelID string) string {
	head, tail, ok := strings.Cut(modelID, "-dd-")
	if ok && strings.HasPrefix(head, "claude-") && tail != "" {
		r := []rune(tail)
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return string(r)
	}
	return modelID
}

// IsExcluded checks both the real model ID and its configured tier target.
func IsExcluded(fields map[string]string, modelID string) bool {
	bare := modelid.TrimWindowMarker(RealID(modelID))
	mapped := modelid.TrimWindowMarker(fields["env."+modelid.TierEnvKey(bare)])
	excluded := excludedIDs(fields)
	return bare != "" && excluded[bare] || mapped != "" && excluded[mapped]
}

func excludedIDs(fields map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, id := range strings.Split(fields["excluded_models"], ",") {
		out[id] = true
	}
	return out
}

// ValidModel rejects empty ids and ids with whitespace or "=".
func ValidModel(model string) bool {
	if model == "" {
		return false
	}
	for _, c := range model {
		if unicode.IsSpace(c) || (c >= 0x1c && c <= 0x1f) || c == '=' {
			return false
		}
	}
	return true
}

// mappedTargetFromFields is the id the shim serves for bare, or bare when nothing rewrites
// it: the map's target is final, so it sizes the session.
func mappedTargetFromFields(fields map[string]string, bare string) string {
	return mappedTarget(fields, parseModelMap(fields), bare)
}

// parseModelMap is the conf's model_map as a JSON object; nil when absent or
// not one, which mappedTarget reads as "no mapping".
func parseModelMap(fields map[string]string) obj {
	return parseDict([]byte(fields["model_map"]))
}

// mappedTarget is mappedTargetFromFields over an already-parsed mapping.
func mappedTarget(fields map[string]string, mapping obj, bare string) string {
	base := strings.TrimRight(fields["base_url"], "/")
	if base == "" || base == "https://api.anthropic.com" {
		return bare
	}
	s, _ := mapping[bare].(string)
	if s == "" {
		return bare
	}
	return modelid.TrimWindowMarker(s)
}

// Conf sections keep keys and their preceding comments in canonical order.
var confSections = [][]string{
	{"type", "provider", "email", "token", "base_url", "api_key", "adapter", "tag"},
	slices.Concat([]string{"model", "model_map", "effort", "effort.*"}, tierConfKeys(),
		[]string{"env.ANTHROPIC_SMALL_FAST_MODEL", "env.CLAUDE_CODE_SUBAGENT_MODEL", "excluded_models"}),
	{"private", "usage_route", "prepare_cmd", "env.*"},
	{"window_sources", "context_window.*"},
	{"model_defaults", "model_source", "context_discovered"},
}

// tierConfKeys is each tier word's env key as a conf key, in the word order;
// opus's glob also places its display name and description lines.
func tierConfKeys() []string {
	var keys []string
	for _, w := range modelid.TierWords {
		k := "env." + modelid.TierEnvKey(w)
		if w == "opus" {
			k += "*"
		}
		keys = append(keys, k)
	}
	return keys
}

type rank struct {
	section, position int
	key               string
}

func confRank(key string) rank {
	for s, patterns := range confSections {
		for p, pattern := range patterns {
			if glob(key, pattern) {
				r := rank{section: s, position: p}
				if strings.Contains(pattern, "*") {
					r.key = key
				}
				return r
			}
		}
	}
	return rank{section: len(confSections)}
}

func (a rank) less(b rank) bool {
	if a.section != b.section {
		return a.section < b.section
	}
	if a.position != b.position {
		return a.position < b.position
	}
	return a.key < b.key
}

// CanonicalConf lays out conf text in canonical order.
func CanonicalConf(text string) string {
	type entry struct {
		rank  rank
		lines []string
	}
	var entries []entry
	var pending []string
	for _, line := range strings.Split(text, "\n") {
		bare := strings.Trim(line, " \t\r")
		if bare == "" {
			continue
		}
		if strings.HasPrefix(bare, "#") {
			pending = append(pending, line)
			continue
		}
		key, _, _ := strings.Cut(bare, "=")
		entries = append(entries, entry{confRank(key), append(pending, line)})
		pending = nil
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].rank.less(entries[j].rank) })
	var out []string
	last := -1
	for _, e := range entries {
		if last >= 0 && e.rank.section != last {
			out = append(out, "")
		}
		out = append(out, e.lines...)
		last = e.rank.section
	}
	if len(pending) > 0 {
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, pending...)
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// Field is one key to write; a nil Value removes the key.
type Field struct {
	Key   string
	Value *string
}

func str(s string) *string { return &s }

// errConfChanged signals that a concurrent editor won the atomic replace.
var errConfChanged = errors.New("conf changed since it was read")

// replaceFields preserves the conf mode and checks its identity before replacing it.
func replaceFields(path, text string, fields []Field, expected *Identity) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	mode := fi.Mode().Perm() | fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	names := map[string]bool{}
	for _, f := range fields {
		names[f.Key] = true
	}
	var rows []string
	for _, line := range strings.Split(text, "\n") {
		key, _, _ := strings.Cut(strings.Trim(line, " \t\r"), "=")
		if !names[key] {
			rows = append(rows, line)
		}
	}
	updated := strings.Join(rows, "\n")
	for _, f := range fields {
		if f.Value != nil {
			if updated != "" && !strings.HasSuffix(updated, "\n") {
				updated += "\n"
			}
			updated += f.Key + "=" + *f.Value + "\n"
		}
	}
	updated = CanonicalConf(updated)
	if updated == text {
		return true, nil
	}
	recheck := func() error {
		if expected == nil {
			return nil
		}
		// Also protects against non-locking editors before the atomic replace.
		cur, err := os.Open(path)
		if err != nil {
			return err
		}
		defer cur.Close()
		now, _, err := identityOf(cur)
		if err != nil {
			return err
		}
		now.models = expected.models // ReplaceFields guards the conf only
		if *now != *expected {
			return errConfChanged
		}
		return nil
	}
	err = paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".context-", Data: []byte(updated), Mode: mode, Guard: recheck})
	if errors.Is(err, errConfChanged) {
		return false, nil
	}
	return err == nil, err
}

// Identity pins a conf file's inode, mtime and content so a writer can tell
// the file changed under it.
type Identity struct {
	dev, ino    uint64
	mtimeNs     int64
	sum, models [32]byte
}

func identityOf(f *os.File) (*Identity, []byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	id := &Identity{mtimeNs: fi.ModTime().UnixNano(), sum: sha256.Sum256(data)}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		id.dev, id.ino = uint64(st.Dev), uint64(st.Ino) //nolint: portable across the unix targets
	}
	return id, data, nil
}

// Snapshot is one profile read, including the sidecar in both identity and fields.
type Snapshot struct {
	ID     *Identity
	Text   string
	Fields map[string]string
}

func profileSnapshot(profile string) (*Snapshot, error) {
	path, err := ProfilePath(profile)
	if err != nil {
		return nil, err
	}
	return snapshotOf(path)
}

// snapshotOf pins both files, even if the conf fails syntax validation.
func snapshotOf(path string) (*Snapshot, error) {
	f, err := openConf(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	id, data, err := identityOf(f)
	if err != nil {
		return nil, err
	}
	sidecar := readSidecar(path)
	if sidecar != nil {
		id.models = sha256.Sum256(sidecar)
	}
	text, fields, err := decodeConf(path, data, func() []byte { return sidecar })
	return &Snapshot{ID: id, Text: text, Fields: fields}, err
}

// ProfileIdentity is nil for a symlink or an unreadable conf. It also pins the
// profile's models.json, so a writer sees a discovery saved since it read.
func ProfileIdentity(profile string) *Identity {
	snap, _ := profileSnapshot(profile)
	if snap == nil {
		return nil
	}
	return snap.ID
}

// ManualValues are the user's context_window.<model> pins.
func ManualValues(fields map[string]string) map[string]int64 {
	const prefix = "context_window."
	out := map[string]int64{}
	for k, v := range fields {
		id, found := strings.CutPrefix(k, prefix)
		if !found || !ValidModel(id) {
			continue
		}
		if n, ok := Positive(v); ok {
			out[id] = n
		}
	}
	return out
}

// ProfileWindows is the profile's discovered and manual windows, manual winning.
func ProfileWindows(profile string) (map[string]int64, error) {
	path, err := ProfilePath(profile)
	if err != nil {
		return nil, err
	}
	return LoadInputs(path).Windows(), nil
}

// SetContext pins model's window, or clears the pin with "auto".
func SetContext(profile, model, value string) error {
	if !ValidModel(model) {
		return errors.New("context model id is invalid")
	}
	parsed, ok := ParseTokens(value)
	if value != "auto" && !ok {
		return errors.New("context tokens must be a positive integer of at most 10 digits, with an optional k or m suffix (for example 100000, 100k or 2m), or auto")
	}
	_, err := ProfileLockCtx(context.Background(), profile, func() error {
		path, err := ProfilePath(profile)
		if err != nil {
			return err
		}
		snap, err := snapshotOf(path)
		if err != nil {
			return err
		}
		if !routed(snap.Fields) {
			return errors.New("context overrides apply to routed profiles")
		}
		f := Field{Key: "context_window." + model}
		if ok {
			f.Value = str(strconv.FormatInt(parsed, 10))
		}
		replaced, err := replaceFields(path, snap.Text, []Field{f}, snap.ID)
		if err == nil && !replaced {
			err = errors.New("profile changed while setting context; retry")
		}
		return err
	})
	return err
}
