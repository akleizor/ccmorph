package store

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// NormalizePluginIndex repairs plugin index paths made stale by the shared-plugins
// topology; false when a rewrite failed. homeDir is the caller's own home when it
// names one: a value that does not — empty, as install.sh's uninstall spells
// "$HOME" with HOME unset, or relative — resolves through paths.Home, because
// joined it would name the cwd and rewrite the index found there (#1065).
func NormalizePluginIndex(homeDir, profileDir string) bool {
	home := filepath.Clean(homeDir)
	if !filepath.IsAbs(home) {
		home = filepath.Clean(paths.Home())
	}
	return NormalizePluginIndexIn(paths.ClaudeHomeFor(home), profileDir)
}

// NormalizePluginIndexIn repairs plugin index paths under claudeHome/plugins
// (paths.ClaudeHome() for live launches, honoring CCMORPH_HOME).
func NormalizePluginIndexIn(claudeHome, profileDir string) bool {
	claude, profileRoot := filepath.Clean(claudeHome), filepath.Clean(profileDir)
	if !filepath.IsAbs(claude) {
		claude = filepath.Clean(paths.ClaudeHome())
	}
	plugins := filepath.Join(claude, "plugins")
	return normalizeKnownMarketplaces(plugins, profileRoot) && normalizeInstalledPlugins(plugins, profileRoot)
}

func normalizeKnownMarketplaces(plugins, profileRoot string) bool {
	known := filepath.Join(plugins, "known_marketplaces.json")
	if v, err := ordjson.ReadFile(known); err == nil {
		if o := ordjson.AsObj(v); o != nil {
			changed := false
			for _, k := range o.Keys() {
				rv, _ := o.Get(k)
				rec := ordjson.AsObj(rv)
				if rec == nil {
					continue
				}
				loc, _ := rec.Get("installLocation")
				if t, ok := canonicalPluginPath(loc, "marketplaces", plugins, profileRoot); ok && loc != t {
					rec.Set("installLocation", t)
					changed = true
				}
			}
			if changed {
				if err := writePluginIndex(known, o); err != nil {
					return false
				}
			}
		}
	}
	return true
}

func normalizeInstalledPlugins(plugins, profileRoot string) bool {
	installed := filepath.Join(plugins, "installed_plugins.json")
	if v, err := ordjson.ReadFile(installed); err == nil {
		if root := ordjson.AsObj(v); root != nil {
			if recs := ordjson.AsObj(ordjson.GetKey(root, "plugins")); recs != nil {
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
						if t, ok := canonicalPluginPath(loc, "cache", plugins, profileRoot); ok && loc != t {
							rec.Set("installPath", t)
							changed = true
						}
					}
				}
				if changed {
					if err := writePluginIndex(installed, root); err != nil {
						return false
					}
				}
			}
		}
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
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: "." + filepath.Base(path) + ".*",
		Data: []byte(string(ordjson.Marshal(data, true)) + "\n"), Mode: fi.Mode().Perm(), Sync: true})
}
