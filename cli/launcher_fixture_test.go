package cli

import (
	"io"
	"os"
	"sync"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
)

// launcher is the legacy fixture shape used by the unchanged launch_test.go.
// It borrows the same cache and session state for every call, so assertions
// after a pass and helpers running during a pass see the production state.
type launcher struct {
	dir, libDir, libexec, profileDirs, logPath, version string
	launcherPID                                         int
	env                                                 envCfg
	colors                                              palette
	cache                                               cacheState
	mu                                                  sync.Mutex
	adapter                                             adapterState
	proxy                                               proxyState
	claudeHelpMemo                                      *string
	provider                                            providerState
	run                                                 sessionRunState
}

func (l *launcher) runtimeEnv() *runtimeEnv {
	e := &runtimeEnv{dir: l.dir, libDir: l.libDir, libexec: l.libexec, profileDirs: l.profileDirs,
		logPath: l.logPath, version: l.version, launcherPID: l.launcherPID, env: l.env, colors: l.colors, claudeArgs: claudeSyntax{help: l.claudeHelpMemo}}
	e.profiles = profileStore{env: e, cache: &l.cache}
	return e
}

func (l *launcher) runner() *sessionState {
	return bindSession(l.runtimeEnv(), &l.mu, &l.adapter, &l.provider, &l.run, &l.proxy)
}

func (l *launcher) controller() *launchController {
	session := l.runner()
	return &launchController{env: session.env, session: session}
}

func fromEnv() *launcher {
	c := newLauncherFromEnv()
	env := c.env
	return &launcher{dir: env.dir, libDir: env.libDir, libexec: env.libexec, profileDirs: env.profileDirs,
		logPath: env.logPath, version: env.version, launcherPID: env.launcherPID, env: env.env, colors: env.colors,
		cache: *env.profiles.cache, claudeHelpMemo: env.claudeArgs.help, run: *c.session.run}
}

func (l *launcher) adder() *addWizard     { return &addWizard{env: l.runtimeEnv()} }
func (l *launcher) doctor() *doctorRunner { return &doctorRunner{env: l.runtimeEnv()} }

type testVerbs struct {
	*runtimeEnv
	*verbCLI
	*liveSessions
	*configFlow
	*contextProjector
	controller *launchController
}

func (l *launcher) verbs() *testVerbs {
	c := l.controller()
	return &testVerbs{c.env, &verbCLI{env: c.env}, &liveSessions{env: c.env}, &configFlow{env: c.env}, &contextProjector{env: c.env}, c}
}

func (v *testVerbs) verb(args []string) int { return v.controller.verb(args) }

type testContext struct {
	*contextProjector
	session *sessionState
}

func (l *launcher) ctx() *testContext {
	s := l.runner()
	return &testContext{&contextProjector{env: s.env}, s}
}

func (c *testContext) contextEnv(name string, penv []string, explicit, defaultModel, launchModel string,
	resumeCarried, needsAdapter, isProvider, subcommand, userAutoCompact bool) ([]string, bool) {
	return c.contextProjector.contextEnv(name, penv, explicit, defaultModel, launchModel,
		resumeCarried, needsAdapter, isProvider, subcommand, userAutoCompact, c.session.contextProjection())
}

func (s *sessionState) settingsArgv(verb, name string, rest ...string) []string {
	return (profileSetup{env: s.env}).settingsArgv(s.routes.providerSnapshot().usageHook, verb, name, rest...)
}

func (l *launcher) conf(name string) string { return l.runtimeEnv().conf(name) }

func (l *launcher) readActiveFile() (string, error) { return l.runtimeEnv().profiles.readActiveFile() }

func (l *launcher) readActive() (string, bool) { return l.runtimeEnv().profiles.readActive() }

func (l *launcher) readRaw(name string) (map[string]string, bool) {
	return l.runtimeEnv().profiles.readRaw(name)
}

func (l *launcher) readQuiet(name string) (map[string]string, bool) {
	return l.runtimeEnv().profiles.readQuiet(name)
}

func (l *launcher) writeConf(name, content string) error {
	return l.runtimeEnv().profiles.writeConf(name, content)
}

func (l *launcher) read(name string) (map[string]string, bool) {
	return l.runtimeEnv().profiles.read(name)
}

func (l *launcher) storeArgs(verb, name, key string) store.StoreArgs {
	return l.runtimeEnv().profiles.storeArgs(verb, name, key)
}

func (l *launcher) hasClaudeSubcommand(args []string) bool {
	return l.runtimeEnv().claudeArgs.hasClaudeSubcommand(args)
}

func (s *sessionState) keyApproval(name, key string) bool {
	return (profileSetup{env: s.env}).keyApproval(name, key)
}

func (l *launcher) stopHelpers() { l.runner().stopHelpers() }

func (l *launcher) swapAgents(h *agentHop) *agentHop { return l.runner().proxy.swapAgents(h) }

func (l *launcher) noteUnservedMappings(name, listing string) {
	l.runtimeEnv().noteUnservedMappings(name, listing)
}

func (l *launcher) log(msg string) { l.runtimeEnv().log(msg) }

func (l *launcher) runStore(a store.StoreArgs, errw io.Writer) (string, int) {
	return l.runtimeEnv().profiles.runStore(a, errw)
}

// configStore and configStoreQ are the fixture's verb-worded store calls: the
// memo tests name a store call by verb, while production reaches the store
// through its typed helpers, so the switch lives here and not in production.
func (l *launcher) configStore(verb, name, key string) (string, int) {
	e := l.runtimeEnv()
	switch verb {
	case "get":
		return e.profiles.storeGet(name, key, os.Stderr)
	case "model-settings":
		return e.profiles.storeModelSettings(name, os.Stderr)
	case "snapshot":
		return e.profiles.storeSnapshot(name, os.Stderr)
	}
	return e.profiles.runStore(e.profiles.storeArgs(verb, name, key), os.Stderr)
}

func (l *launcher) configStoreQ(verb, name, key string) (string, int) {
	e := l.runtimeEnv()
	switch verb {
	case "get":
		return e.profiles.storeGet(name, key, io.Discard)
	case "model-settings":
		return e.profiles.storeModelSettings(name, io.Discard)
	case "snapshot":
		return e.profiles.storeSnapshot(name, io.Discard)
	}
	return e.profiles.runStore(e.profiles.storeArgs(verb, name, key), io.Discard)
}

func (s *sessionState) usageHookFor(name, typ, usageRoute string) string {
	return (routeInspector{env: s.env}).usageHookFor(name, typ, usageRoute)
}

func (l *launcher) dispatch(args []string) int { return l.controller().dispatch(args) }

func (l *launcher) secureDirs(allowInvalidActive bool) bool {
	return (cliDispatcher{env: l.runtimeEnv()}).secureDirs(allowInvalidActive)
}

func (s *sessionState) modelWindow(name, model string) ctxwindow.Record {
	return (windowReader{env: s.env}).modelWindow(name, model)
}

func (s *sessionState) launchWindow(name, model string, withModelWindows bool) ([]string, map[string]int64) {
	return (windowReader{env: s.env}).launchWindow(name, model, withModelWindows)
}
