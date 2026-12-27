// Package ctxwindow is a model's context window: resolving it and storing it.
// Manual context_window.<model> entries beat context_discovered metadata bound
// to the profile's route. Resolvers and setters send no network request;
// discovery reads gateway-declared limits from /v1/models and falls back to the
// models.dev catalogue.
package ctxwindow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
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

// ValidProfileName reports whether s may name a profile. The rule is profile's
// one gate (#638): a name the launcher refuses is refused here too.
func ValidProfileName(s string) bool { return profile.ValidProfileName(s) }

// StateDir is where ccmorph keeps profile configuration.
func StateDir() string {
	return paths.ProfileRoot()
}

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
	if paths.IsSymlink(path) {
		return "", nil, errors.New("profile configuration must not be a symlink")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	return decodeConf(path, b, func() []byte { return readSidecar(path) })
}

// decodeConf decodes UTF-8 conf bytes, parses them with the launch syntax, and
// merges loadSidecar() into context_discovered when the conf has no inline
// context_discovered line.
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
	if _, inline := fields["context_discovered"]; !inline && loadSidecar != nil {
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

// parseConf is conf text as key=value fields, read by profile.ParseConf, the
// syntax a launch reads: a conf it refuses is refused here too. This reader
// stores every parsed key, removed ones included, so its callback refuses any
// repeated key: a launch-only warning keeps a real field here, and two values
// for one field must not silently pick the later line (GH-1090).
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

// IsExcluded reports whether excluded_models names this model, directly or
// through the tier alias it maps.
func IsExcluded(fields map[string]string, modelID string) bool {
	excluded := map[string]bool{}
	for _, m := range strings.Split(fields["excluded_models"], ",") {
		if m != "" {
			excluded[m] = true
		}
	}
	bare := modelid.TrimWindowMarker(RealID(modelID))
	mapped, ok := fields["env."+modelid.TierEnvKey(bare)]
	if !ok {
		mapped = bare
	}
	return excluded[bare] || excluded[modelid.TrimWindowMarker(mapped)]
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
	text := fields["model_map"]
	if text == "" {
		text = "{}"
	}
	v, err := parseJSON([]byte(text))
	if err != nil {
		return nil
	}
	mapping, _ := v.(obj)
	return mapping
}

// mappedTarget is mappedTargetFromFields over an already-parsed mapping.
func mappedTarget(fields map[string]string, mapping obj, bare string) string {
	base := strings.TrimRight(fields["base_url"], "/")
	if base == "" || base == "https://api.anthropic.com" {
		return bare
	}
	if mapping == nil {
		return bare
	}
	target := mapping[bare]
	s, ok := target.(string)
	if !ok || s == "" {
		return bare
	}
	return modelid.TrimWindowMarker(s)
}

// Canonical layout of a <profile>.conf: connection, model choice, behaviour,
// context, then machine-written state. A comment block travels with the key
// line below it.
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

// errConfChanged is the sentinel replaceFields' guard returns when the conf
// changed under the rewrite: the write gives up with no error, and the caller
// learns the file was not its to replace.
var errConfChanged = errors.New("conf changed since it was read")

// replaceFields rewrites path with fields over conf text the caller already
// read and lays it out canonically; it reads the conf's mode and re-checks its
// identity, giving up (false) if the file changed since expected.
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
		now, _, err := identityOf(cur)
		cur.Close()
		if err != nil {
			return err
		}
		now.models = expected.models // ReplaceFields guards the conf only
		if *now != *expected {
			return errConfChanged
		}
		return nil
	}
	if err := paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".context-", Data: []byte(updated), Mode: mode, Guard: recheck}); err != nil {
		if errors.Is(err, errConfChanged) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
