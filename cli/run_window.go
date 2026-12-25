package cli

// Context-state migration and in-process model context-window helpers: moving
// legacy context state forward once, and computing the window a model gets at
// launch without spawning ccmorph-core.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// migrateState is _ccm_migrate_state: move legacy context state forward once.
func (l *launcher) migrateState() bool {
	if l.migrated || os.Getenv("CCMORPH_CONTEXT_LOCKED") != "" {
		return true
	}
	l.migrated = l.migrateOnce()
	// Migration can rewrite the confs — a keychain move rewrites them
	// in-process — so the memoized reads read the store's files again (#478)
	// and the conf's (GH-561).
	l.storeReads = nil
	l.confReads = nil
	return l.migrated
}

func (l *launcher) migrateOnce() bool {
	legacy, plain := l.legacyContextState()
	if plain && isDarwin() {
		if err := util.KeychainMigrate(l.dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	return l.migrateContextPaths(legacy)
}

// migrateContextState is the context half of migrateState, for a caller that
// must not also move credentials: doctor stays read-only outside the effort
// row's context read (#556), so it runs the same model-window --migrate the
// launch does and never util.KeychainMigrate, which rewrites every profile's
// plain credentials. The migrate can still rewrite a conf that carries its
// discovered record inline, so the conf's memoized reads drop (GH-561).
func (l *launcher) migrateContextState() bool {
	if os.Getenv("CCMORPH_CONTEXT_LOCKED") != "" {
		return true
	}
	legacy, _ := l.legacyContextState()
	ok := l.migrateContextPaths(legacy)
	l.confReads = nil
	return ok
}

// legacyContextState lists the paths whose presence means legacy context state
// still needs migration, and reports whether a conf also holds a plaintext
// credential that secureDirs moves to the Keychain.
func (l *launcher) legacyContextState() (legacy []string, plain bool) {
	legacy = []string{filepath.Join(l.dir, "model-registry"), filepath.Join(l.dir, "model-registry.conf")}
	g1, _ := filepath.Glob(filepath.Join(paths.GlobQuote(l.profileDirs), "*", "cache", "context-window"))
	g2, _ := filepath.Glob(filepath.Join(paths.GlobQuote(l.dir), "*.conf.lock"))
	legacy = append(append(legacy, g1...), g2...)
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(l.dir), "*.conf"))
	inline := false
	for _, c := range confs {
		b, err := os.ReadFile(c)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "context_discovered=") {
				inline = true
			}
			if (strings.HasPrefix(line, "api_key=") || strings.HasPrefix(line, "token=")) &&
				len(line) > strings.Index(line, "=")+1 && !strings.Contains(line, "=keychain:") {
				plain = true
			}
		}
	}
	if inline {
		legacy = append(legacy, l.dir)
	}
	return legacy, plain
}

// migrateContextPaths runs the context migration in-process when any legacy path remains.
func (l *launcher) migrateContextPaths(legacy []string) bool {
	if !slices.ContainsFunc(legacy, paths.Lexists) {
		return true
	}
	// A migration that ran is silent; one that failed passes on the
	// migration's reason, the one a person needs to fix it.
	var notes bytes.Buffer
	type migrateResult struct {
		code int
		err  error
	}
	res, ok := try(l, "model-window", func() migrateResult {
		ctx, cancel := context.WithTimeout(context.Background(), ctxwindow.MigrateTimeout)
		defer cancel()
		var out migrateResult
		withEnv([]string{"CCMORPH_STATE_DIR=" + l.dir}, []string{"MODEL_WINDOW_PROFILE_CONF"}, func() {
			out.code, out.err = ctxwindow.MigrateCtx(ctx, &notes)
		})
		return out
	})
	l.storeReads = nil
	if !ok || res.err != nil || res.code != 0 {
		io.WriteString(os.Stderr, notes.String())
		if res.err != nil {
			fmt.Fprintf(os.Stderr, "ccmorph: %s\n", res.err)
		}
		l.err("context migration incomplete; original data kept for retry")
		return false
	}
	return true
}

func isDarwin() bool { return strings.HasPrefix(goos, "darwin") }

func (l *launcher) windowEnv(name string) []string {
	return []string{"CCMORPH_STATE_DIR=" + l.dir, "MODEL_WINDOW_PROFILE_CONF=" + l.conf(name)}
}

// windowCall runs an in-process context-window lookup under the profile's
// windowEnv with any ambient CLAUDE_CODE_MAX_CONTEXT_TOKENS ceiling dropped.
func windowCall[T any](l *launcher, what, name string, fn func() T) (T, bool) {
	return try(l, what, func() T {
		var out T
		withEnv(l.windowEnv(name), []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS"}, func() {
			out = fn()
		})
		return out
	})
}

func (l *launcher) modelWindowJSON(name, model string) string {
	if !l.migrateState() {
		return ""
	}
	out, _ := windowCall(l, "model-window", name, func() string {
		return ctxwindow.Resolve(name, model).JSON()
	})
	return out
}

func (l *launcher) modelWindowFields(name, model string) []string {
	if !l.migrateState() {
		return nil
	}
	fields, _ := windowCall(l, "model-window", name, func() []string {
		return ctxwindow.Resolve(name, model).Fields()
	})
	return fields
}

type launchWindowResult struct {
	fields       []string
	modelWindows map[string]int64
}

func (l *launcher) launchWindow(name, model string, withModelWindows bool) ([]string, map[string]int64) {
	if model != "" && !l.migrateState() {
		model = ""
	}
	res, ok := windowCall(l, "launch-window", name, func() launchWindowResult {
		fields, mw := util.LaunchWindow(name, model, l.settingsSources(name), withModelWindows)
		return launchWindowResult{fields: fields, modelWindows: mw}
	})
	if !ok {
		return []string{""}, nil
	}
	return res.fields, res.modelWindows
}

func (l *launcher) tierAlias(name, tier string) (string, bool) {
	v, rc := l.configStore("get", name, "env."+modelid.TierEnvKey(tier))
	return v, rc == 0 && v != ""
}
