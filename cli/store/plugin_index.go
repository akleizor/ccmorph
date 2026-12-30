package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// NormalizePluginIndexIn repairs plugin index paths under claudeHome/plugins
// made stale by the shared-plugins topology; false when an existing index
// could not be read, parsed, or rewritten.
// A non-absolute claudeHome (empty or relative) resolves through
// paths.ClaudeHome so callers never rewrite an index in cwd (#1065).
func NormalizePluginIndexIn(claudeHome, profileDir string) bool {
	claude, profileRoot := filepath.Clean(claudeHome), filepath.Clean(profileDir)
	if !filepath.IsAbs(claude) {
		claude = filepath.Clean(paths.ClaudeHome())
	}
	plugins := filepath.Join(claude, "plugins")
	okMarket := normalizeKnownMarketplaces(plugins, profileRoot)
	okInstalled := normalizeInstalledPlugins(plugins, profileRoot)
	return okMarket && okInstalled
}

func readPluginIndex(path string) (*ordjson.Obj, bool, bool) {
	b, err := paths.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, lerr := os.Lstat(path); errors.Is(lerr, os.ErrNotExist) {
				return nil, false, true
			}
		}
		return nil, false, false
	}
	v, err := ordjson.Parse(b)
	if err != nil {
		return nil, false, false
	}
	o := ordjson.AsObj(v)
	if o == nil {
		return nil, false, false
	}
	return o, true, true
}

func normalizeKnownMarketplaces(plugins, profileRoot string) bool {
	known := filepath.Join(plugins, "known_marketplaces.json")
	o, exists, ok := readPluginIndex(known)
	if !ok || !exists {
		return ok
	}
	changed := false
	for _, k := range o.Keys() {
		rv, _ := o.Get(k)
		rec := ordjson.AsObj(rv)
		if rec == nil {
			continue
		}
		loc, _ := rec.Get("installLocation")
		if t, match := canonicalPluginPath(loc, "marketplaces", plugins, profileRoot); match && loc != t {
			rec.Set("installLocation", t)
			changed = true
		}
	}
	if changed {
		return writePluginIndex(known, o) == nil
	}
	return true
}

func normalizeInstalledPlugins(plugins, profileRoot string) bool {
	installed := filepath.Join(plugins, "installed_plugins.json")
	root, exists, ok := readPluginIndex(installed)
	if !ok || !exists {
		return ok
	}
	raw, hasPlugins := root.Get("plugins")
	if !hasPlugins {
		return true
	}
	recs := ordjson.AsObj(raw)
	if recs == nil {
		return false
	}
	changed := false
	for _, k := range recs.Keys() {
		vv, _ := recs.Get(k)
		versions, _ := vv.([]any)
		for _, rv := range versions {
			rec := ordjson.AsObj(rv)
			if rec == nil {
				continue
			}
			loc, _ := rec.Get("installPath")
			if t, match := canonicalPluginPath(loc, "cache", plugins, profileRoot); match && loc != t {
				rec.Set("installPath", t)
				changed = true
			}
		}
	}
	if changed {
		return writePluginIndex(installed, root) == nil
	}
	return true
}

func canonicalPluginPath(v any, kind, plugins, profileRoot string) (string, bool) {
	s, ok := v.(string)
	if !ok || !filepath.IsAbs(s) {
		return "", false
	}
	p := filepath.Clean(s)
	rest, ok := strings.CutPrefix(p, strings.TrimRight(profileRoot, "/")+"/")
	if !ok {
		return "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[1] != "plugins" || parts[2] != kind {
		return "", false
	}
	target := filepath.Join(append([]string{plugins}, parts[2:]...)...)
	return target, paths.Exists(target)
}

func writePluginIndex(path string, data any) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{Path: target, Temp: "." + filepath.Base(target) + ".*",
		Data: []byte(string(ordjson.Marshal(data, true)) + "\n"), Mode: fi.Mode().Perm(), Sync: true})
}
