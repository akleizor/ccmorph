package ctxwindow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// skipRefused reports a conf the launch syntax refuses and says whether err
// was that refusal. One hand-edited conf must not stop every other profile's
// migration, nor every verb behind it: that profile's legacy data stays where
// it is until its conf is fixed and the migration runs again.
func skipRefused(stderr io.Writer, err error) bool {
	var refused *profile.Error
	if !errors.As(err, &refused) {
		return false
	}
	fmt.Fprintf(stderr, "ccmorph: %s; its context data is kept for the next migration\n", err)
	return true
}

// confScan lists dir's *.conf files as paths; ReadDir returns them sorted by name.
func confScan(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".conf") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func stem(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	return strings.TrimSuffix(name, ".conf")
}

func legacyPath(state string) string {
	legacy := filepath.Join(state, "model-registry")
	if !paths.Exists(legacy) && paths.Exists(filepath.Join(state, "model-registry.conf")) {
		legacy = filepath.Join(state, "model-registry.conf")
	}
	return legacy
}

func cacheRoot() string {
	root := filepath.Join(StateDir(), "profiles")
	home := paths.Home()
	// Pre-migration cache recovery: an unmoved legacy home (a real directory,
	// not the link the move leaves) still holds the caches, even once a
	// models.json has created the new root.
	if legacy := filepath.Join(home, ".claude-profiles"); !paths.Exists(root) || (paths.IsDir(legacy) && !paths.IsSymlink(legacy)) {
		root = legacy
	}
	return root
}

type cacheEntry struct {
	model string
	value int64
}

func cacheEntries(lines []string) []cacheEntry {
	var out []cacheEntry
	for _, line := range lines {
		model, value, ok := strings.Cut(line, "\t")
		if !ok || !ValidModel(model) {
			continue
		}
		if n, ok := Positive(value); ok {
			out = append(out, cacheEntry{modelid.TrimWindowMarker(model), n})
		}
	}
	return out
}

func archive(path string) error {
	backup := path + ".migrated"
	for n := 1; paths.Exists(backup); n++ {
		backup = fmt.Sprintf("%s.migrated.%d", path, n)
	}
	return os.Rename(path, backup)
}

func readLegacy(legacy string) ([]cacheEntry, error) {
	if paths.IsSymlink(legacy) {
		return nil, errors.New("legacy registry is a symlink; migration refused")
	}
	text, err := readText(legacy)
	if err != nil {
		return nil, err
	}
	var out []cacheEntry
	for _, line := range strings.Split(text, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		if n, ok := Positive(value); ok {
			out = append(out, cacheEntry{key, n})
		}
	}
	return out, nil
}

// MigrationPreview is `--migrate --check`: what a migration would attribute.
func MigrationPreview() (string, error) {
	state := StateDir()
	legacy := legacyPath(state)
	type counts struct{ scoped, cached int }
	profiles := map[string]*counts{}
	var names []string
	for _, p := range confScan(state) {
		if s := stem(p); !paths.IsSymlink(p) && ValidProfileName(s) {
			profiles[s] = &counts{}
			names = append(names, s)
		}
	}
	attributed := map[string]bool{}
	root := cacheRoot()
	for _, profile := range names {
		cache := filepath.Join(root, profile, "cache/context-window")
		if paths.IsFile(cache) && !paths.IsSymlink(cache) {
			text, err := readText(cache)
			if err != nil {
				return "", err
			}
			for _, e := range cacheEntries(strings.Split(text, "\n")) {
				profiles[profile].cached++
				attributed[e.model] = true
			}
		}
	}
	unresolved := 0
	if paths.Exists(legacy) {
		entries, err := readLegacy(legacy)
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			scope, _, _ := strings.Cut(e.model, ":")
			if _, ok := profiles[scope]; ok && strings.HasPrefix(e.model, scope+":") {
				profiles[scope].scoped++
			} else if !attributed[e.model] {
				unresolved++
			}
		}
	}
	ps := map[string]any{}
	for _, n := range names {
		ps[n] = map[string]int{"scoped": profiles[n].scoped, "cached": profiles[n].cached}
	}
	return jsonString(map[string]any{"source": legacy, "profiles": ps, "unattributed_entries": unresolved}), nil
}

// MigrateTimeout bounds both `model-window --migrate` and the launcher's
// automatic context-state migration so a held lock cannot stall startup.
const MigrateTimeout = 30 * time.Second

// Migrate folds the legacy registry and per-profile caches into each profile's conf.
func Migrate(stderr io.Writer) (int, error) {
	return MigrateCtx(context.Background(), stderr)
}

// MigrateCtx is Migrate honouring ctx across lock waits and per-profile writes.
func MigrateCtx(ctx context.Context, stderr io.Writer) (int, error) {
	state := StateDir()
	if !paths.IsDir(state) {
		return 0, nil
	}
	lock, err := os.OpenFile(filepath.Join(state, ".context-migration.lock"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err := flockCtx(ctx, lock); err != nil {
		return 0, wrapMigrateErr(err)
	}
	code, err := migrateLocked(ctx, state, stderr)
	return code, wrapMigrateErr(err)
}

func wrapMigrateErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("context migration exceeded 30 seconds; retry to finish from retained backups")
	}
	return err
}

func migrateLocked(ctx context.Context, state string, stderr io.Writer) (int, error) {
	legacy := legacyPath(state)
	root := cacheRoot()
	var caches []string
	if dirs, err := os.ReadDir(root); err == nil {
		for _, d := range dirs {
			c := filepath.Join(root, d.Name(), "cache/context-window")
			if paths.Lexists(c) {
				caches = append(caches, c)
			}
		}
	}
	moved, err := moveInlineDiscovered(ctx, state, stderr)
	if err != nil {
		return 0, err
	}
	if !paths.Exists(legacy) && len(caches) == 0 {
		if moved > 0 {
			fmt.Fprintf(stderr, "Moved discovered context limits of %d profile(s) to profiles/<name>/models.json.\n", moved)
		}
		return 0, nil
	}
	var entries []cacheEntry
	if paths.Exists(legacy) {
		if entries, err = readLegacy(legacy); err != nil {
			return 0, err
		}
	}
	var profiles []string
	refused := false
	for _, conf := range confScan(state) {
		if conf[strings.LastIndex(conf, "/")+1:] == "model-registry.conf" || paths.IsSymlink(conf) || !ValidProfileName(stem(conf)) {
			continue
		}
		_, fields, err := ReadConf(conf)
		if skipRefused(stderr, err) {
			refused = true
			continue
		}
		if err != nil {
			return 0, err
		}
		switch fields["type"] {
		case "apikey", "proxy", "provider", "token", "sub":
			profiles = append(profiles, stem(conf))
		}
	}
	var handled []string
	attributed := map[string]bool{}
	for _, c := range caches {
		if paths.IsSymlink(c) {
			return 0, fmt.Errorf("legacy context cache is a symlink; migration refused: %s", c)
		}
	}
	for _, profile := range profiles {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		expected := ProfileIdentity(profile)
		cache := filepath.Join(root, profile, "cache/context-window")
		values := map[string]int64{}
		if paths.IsFile(cache) && !paths.IsSymlink(cache) {
			text, err := readText(cache)
			if err != nil {
				return 0, err
			}
			for _, e := range cacheEntries(strings.Split(text, "\n")) {
				values[e.model] = e.value
				attributed[e.model] = true
			}
			handled = append(handled, cache)
		}
		// A legacy bare row has no route provenance. Only the profile's own cache
		// can attribute it; scoped rows supersede that profile-local fallback.
		for _, e := range entries {
			if strings.HasPrefix(e.model, profile+":") {
				values[e.model[len(profile)+1:]] = e.value
				attributed[e.model] = true
			}
		}
		if len(values) > 0 {
			saved, err := SaveDiscoveredCtx(ctx, profile, values, expected, false, nil, nil)
			if err != nil {
				return 0, err
			}
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if !saved {
				fmt.Fprintf(stderr, "Migration paused: profile '%s' changed. Legacy files retained; retry migration.\n", profile)
				return 1, nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	unresolved := 0
	for _, e := range entries {
		if !attributed[e.model] {
			unresolved++
		}
	}
	if unresolved > 0 {
		fmt.Fprintf(stderr, "%d legacy context entries have no profile attribution; retained in backup, not applied.\n", unresolved)
	}
	for _, c := range handled {
		if err := archive(c); err != nil {
			return 0, err
		}
	}
	// A refused profile's rows may be in the legacy registry: it stays live
	// so the next migration, after the conf is fixed, can still apply them.
	if paths.Exists(legacy) && !refused {
		if err := archive(legacy); err != nil {
			return 0, err
		}
	}
	fmt.Fprintf(stderr, "Context migration complete: %d profile(s) checked. Originals retained as .migrated backups.\n", len(profiles))
	return 0, nil
}

// RecoverCacheBackups is explicit recovery only: old backups never become an automatic live source.
func RecoverCacheBackups(stderr io.Writer) (int, error) {
	root := cacheRoot()
	for _, conf := range confScan(StateDir()) {
		s := stem(conf)
		if paths.IsSymlink(conf) || !ValidProfileName(s) {
			continue
		}
		cache := filepath.Join(root, s, "cache/context-window.migrated")
		if !paths.IsFile(cache) || paths.IsSymlink(cache) {
			continue
		}
		text, err := readText(cache)
		if err != nil {
			return 0, err
		}
		values := map[string]int64{}
		for _, e := range cacheEntries(strings.Split(text, "\n")) {
			values[e.model] = e.value
		}
		if len(values) > 0 {
			saved, err := SaveDiscovered(s, values, ProfileIdentity(s), false, nil, nil)
			if skipRefused(stderr, err) {
				continue
			}
			if err != nil {
				return 0, err
			}
			if !saved {
				return 1, nil
			}
		}
		fmt.Fprintf(stderr, "%s: processed %d backup entries; existing limits and backup retained.\n", s, len(values))
	}
	return 0, nil
}

// moveInlineDiscovered moves each conf's inline context_discovered line to its
// models.json and removes the retired <name>.conf.lock files. It returns how
// many profiles moved.
func moveInlineDiscovered(ctx context.Context, state string, stderr io.Writer) (int, error) {
	moved := 0
	for _, conf := range confScan(state) {
		if err := ctx.Err(); err != nil {
			return moved, err
		}
		s := stem(conf)
		if paths.IsSymlink(conf) || !ValidProfileName(s) {
			continue
		}
		os.Remove(conf + ".lock")
		_, err := ProfileLockCtx(ctx, s, func() error {
			// One read inside the lock carries the identity to check, the
			// fields to move and the text to rewrite: text read before the
			// lock can be older than a writer that held it meanwhile, and
			// the rewrite would erase that writer's lines (GH-485).
			snap, serr := snapshotOf(conf)
			if serr != nil {
				if os.IsNotExist(serr) {
					return nil // the conf vanished mid-migration; nothing to move
				}
				if skipRefused(stderr, serr) {
					return nil
				}
				return serr
			}
			text, fields := snap.Text, snap.Fields
			if !strings.Contains(text, "context_discovered=") {
				return nil
			}
			if doc := discoveredDoc(fields); doc != nil {
				ok, err := writeDiscovered(conf, text, doc, snap.ID)
				if ok {
					moved++
				}
				return err
			}
			// Bound to a route this profile no longer has: every read already ignores it.
			_, err := replaceFields(conf, text, []Field{{Key: "context_discovered"}}, snap.ID)
			return err
		})
		if err != nil {
			return moved, err
		}
		if err := ctx.Err(); err != nil {
			return moved, err
		}
	}
	return moved, nil
}
