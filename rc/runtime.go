package rc

import (
	"io"
	"os"
	"time"
)

// runtimeInstall holds the executable and installation paths for one RC invocation.
type runtimeInstall struct {
	Executable   string
	Here         string
	InstallRoot  string
	LibDir       string
	ResolvedCore string
}

// Runtime is the per-invocation dependency surface for the optional RC
// extension. One Runtime is built per RC invocation: it snapshots the logical
// install paths and state/config/edges/logs roots, and carries the output
// writers, clock and environment lookup future RC code uses instead of
// process globals. The package has no init or mutable package state, so
// ordinary ccmorph commands are unaffected.
type Runtime struct {
	Stdout io.Writer
	Stderr io.Writer
	Now    func() time.Time
	Getenv func(string) string

	install     runtimeInstall
	CorePath    string
	CoreVersion string

	StateRoot  func() string
	ConfigRoot func() string
	ConfigPath func() string
	EdgesRoot  func() string
	LogRoot    func() string
}

// NewRuntime builds a Runtime for executable from the process environment,
// writing to stdout and stderr and reading the wall clock from time.Now.
func NewRuntime(executable string, stdout, stderr io.Writer) (*Runtime, error) {
	return newRuntime(executable, stdout, stderr, os.Getenv, time.Now)
}

// newRuntime is the injection seam used by NewRuntime and tests. Nil writers
// become io.Discard, nil getenv becomes os.Getenv and nil now becomes
// time.Now. Path resolvers are captured at construction so later environment
// changes do not move an in-flight invocation.
func newRuntime(executable string, stdout, stderr io.Writer, getenv func(string) string, now func() time.Time) (*Runtime, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if now == nil {
		now = time.Now
	}
	install, err := ResolveInstall(executable, getenv)
	if err != nil {
		return nil, err
	}
	state, err := ResolveState(getenv)
	if err != nil {
		return nil, err
	}
	stateRoot := state.StateRoot
	configRoot := state.StateRoot
	configPath := state.Config
	edgesRoot := state.Edges
	logRoot := state.Logs
	return &Runtime{
		Stdout: stdout,
		Stderr: stderr,
		Now:    now,
		Getenv: getenv,

		install: runtimeInstall{
			Executable:   executable,
			Here:         install.Here,
			InstallRoot:  install.InstallRoot,
			LibDir:       install.LibDir,
			ResolvedCore: install.ResolvedCore(),
		},
		CorePath: install.CorePath,

		StateRoot:  func() string { return stateRoot },
		ConfigRoot: func() string { return configRoot },
		ConfigPath: func() string { return configPath },
		EdgesRoot:  func() string { return edgesRoot },
		LogRoot:    func() string { return logRoot },
	}, nil
}
