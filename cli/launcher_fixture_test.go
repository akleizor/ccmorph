package cli

import (
	"io"
	"sync"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/budget"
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
		logPath: l.logPath, version: l.version, launcherPID: l.launcherPID, env: l.env, colors: l.colors, claudeHelpMemo: l.claudeHelpMemo}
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
		cache: *env.profiles.cache, claudeHelpMemo: env.claudeHelpMemo, run: *c.session.run}
}

func (l *launcher) adder() *addWizard     { return &addWizard{env: l.runtimeEnv()} }
func (l *launcher) doctor() *doctorRunner { return &doctorRunner{env: l.runtimeEnv()} }

type testVerbs struct {
	*runtimeEnv
	*verbCLI
	*configFlow
	*contextProjector
	controller *launchController
}

func (l *launcher) verbs() *testVerbs {
	c := l.controller()
	return &testVerbs{c.env, &verbCLI{env: c.env}, &configFlow{env: c.env}, &contextProjector{env: c.env}, c}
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
	return settingsArgv(s.env, s.routes.providerSnapshot().usageHook, verb, name, rest...)
}

func (s *sessionState) launch(name string, interactive, native bool, argv []string) (*relayNext, int) {
	return (&launchController{env: s.env, session: s}).launch(name, interactive, native, argv)
}

func (s *sessionState) resolveLaunch(name string, interactive, native bool, argv []string) (*launchPlan, int) {
	return (&launchController{env: s.env, session: s}).resolveLaunch(name, interactive, native, argv)
}

func (s *sessionState) prelaunch(name string) { prelaunch(s.routes.prepCtx(), s.env, name) }

func (l *launcher) conf(name string) string { return l.runtimeEnv().conf(name) }

func (l *launcher) readActiveFile() (string, bool) { return l.runtimeEnv().profiles.readActiveFile() }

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
	return l.runtimeEnv().hasClaudeSubcommand(args)
}

func (l *launcher) envVerb(args []string) int { return l.controller().envVerb(args) }

func (l *launcher) routeEnv(args []string) int { return l.controller().routeEnv(args) }

func (l *launcher) routeStop(args []string) int { return l.controller().routeStop(args) }

func (s *sessionState) keyApproval(name, key string) bool { return keyApproval(s.env, name, key) }

func (l *launcher) runLaunchMain(args []string, ticket *budget.TicketBudget) int {
	return l.controller().runLaunchMain(args, ticket)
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

func (l *launcher) configStore(verb, name, key string) (string, int) {
	return l.runtimeEnv().profiles.configStore(verb, name, key)
}

func (l *launcher) configStoreQ(verb, name, key string) (string, int) {
	return l.runtimeEnv().profiles.configStoreQ(verb, name, key)
}

func (s *sessionState) usageHookFor(name, typ, usageRoute string) string {
	return usageHookFor(s.env, name, typ, usageRoute)
}

func (s *sessionState) nestedEdgeEnv(keys ...string) []string { return nestedEdgeEnv(keys...) }

func (s *sessionState) modelKnown(name, want string) int { return modelKnown(s.env, name, want) }

func (s *sessionState) personAnswers(name string, warn bool) bool {
	return personAnswers(s.env, name, warn)
}

func (s *sessionState) prepare(name, cmd string) bool {
	return prepare(s.routes.prepCtx(), s.env, name, cmd)
}

func (l *launcher) dispatch(args []string) int { return l.controller().dispatch(args) }

func (l *launcher) secureDirs(allowInvalidActive bool) bool {
	return secureDirs(l.runtimeEnv(), allowInvalidActive)
}

func (s *sessionState) modelWindow(name, model string) ctxwindow.Record {
	return modelWindow(s.env, name, model)
}

func (s *sessionState) launchWindow(name, model string, withModelWindows bool) ([]string, map[string]int64) {
	return launchWindow(s.env, name, model, withModelWindows)
}
