// Package util holds the small shell-facing helpers behind `ccmorph-core util <verb>`:
// the JSON, context-window and process readers the zsh library used to run through
// python3. Each verb keeps the stdout, stderr and exit status its python program had.
package util

import (
	"fmt"
	"github.com/akleizor/ccmorph/ctxwindow"
	"io"
	"os"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

type verb func(args []string, in io.Reader, out, errw io.Writer) int

var verbs map[string]verb

func init() {
	verbs = map[string]verb{
		"bridge-start":           bridgeStart,
		"route-hold":             routeHold,
		"adapter-start":          adapterStart,
		"launch-env":             launchEnv,
		"claude-session":         claudeSession,
		"profile-read":           profileRead,
		"profile-env":            profileEnv,
		"normalize-plugin-index": normalizePluginIndexVerb,
		"compinit-runs":          compinitRunsVerb,
		"fpath-bound":            fpathBoundVerb,
		"rc-conf":                rcConf,
		"rc-probe":               rcProbe,
	}
	// The shapes a v0.4.6 launcher still execs on the on-disk core (#162).
	for name, v := range v046Verbs {
		verbs[name] = v
	}
}

// Register adds verbs this package cannot reach itself. `util` sits above
// `profile`, `ctxwindow` and `settingscompose` and below `agentproxy`, which
// imports it, so a rule agentproxy owns cannot be spelled here without copying
// it. cmd/ccmorph-core, which imports both, registers those words instead: the
// rule keeps its one home and `util <verb>` keeps its one verb surface (ADR
// 0001). A name already taken is a programming error and panics at start-up.
func Register(more map[string]func(args []string, in io.Reader, out, errw io.Writer) int) {
	for name, v := range more {
		if verbs[name] != nil {
			panic("util: verb " + name + " is registered twice")
		}
		verbs[name] = v
	}
}

// Main runs `util <verb> args...` and returns its exit status.
func Main(args []string, in io.Reader, out, errw io.Writer) int {
	if len(args) == 0 || verbs[args[0]] == nil {
		fmt.Fprintln(errw, "usage: ccmorph-core util <verb> ...")
		return 2
	}
	return verbs[args[0]](args[1:], in, out, errw)
}

// jsonOut is the compact JSON a shell caller parses.
func jsonOut(v any) string { return string(ordjson.Marshal(v, false)) }

func readAll(r io.Reader) []byte { b, _ := io.ReadAll(r); return b }

func asObj(v any) *ordjson.Obj { o, _ := v.(*ordjson.Obj); return o }

func str(v any) (string, bool) { s, ok := v.(string); return s, ok }

// AtomicWrite replaces path through a same-dir temp file, renamed into place:
// prefix is the temp's name prefix, mode the replaced file's mode, and sync
// fsyncs the temp before the rename. The dance itself is paths.AtomicWrite's;
// this is the shape util's callers keep.
func AtomicWrite(path, prefix string, data []byte, mode os.FileMode, sync bool) error {
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: prefix + "*", Data: data, Mode: mode, Sync: sync})
}

// loadJSON reads and decodes a file like json.load(open(path)).
func loadJSON(path string) (any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ordjson.Parse(b)
}

// readConf is a profile conf's fields, read the one way ctxwindow does.
func readConf(path string) (map[string]string, error) {
	_, fields, err := ctxwindow.ReadConf(path)
	return fields, err
}
