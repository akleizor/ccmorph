// Package adapter puts a dialect translator in front of one ccmorph profile's
// endpoint: the Go port of libexec/ccmorph-adapter.
//
// Claude Code speaks exactly one request dialect, Anthropic /v1/messages. A
// gateway fronting several vendors often does not: models may answer only the
// OpenAI /responses dialect, or only /v1/chat/completions, and some reject
// parameters Claude Code always sends. cliproxyapi is the translator. It runs one
// instance per credential domain because its config has no way to reference a credential
// (a shared instance would let any profile spend any other profile's key), with
// its config rendered at launch and removed on exit. Which dialect a model serves
// is probed, never written down, and the verdicts are cached per endpoint at
// <state>/profiles/.adapter-cache/<sha256(base_url)[:16]>.json; delete that file
// to force re-probing after a gateway changes.
//
// Contract with ccmorph (unchanged from the Python adapter):
//
//	ccmorph-core adapter <profile> [flags]
//
// prints exactly one line to stdout when ready ("PORT=<n>", preceded by
// "TOKEN=<t>" only for a minted --inbound-token), after its own health check
// passes, then stays in the foreground supervising the translator. Anything else
// goes to stderr. It exits non-zero without printing PORT if it cannot serve. It
// terminates the translator and removes the rendered config when signalled or
// when --parent-pid disappears, or, with --shared <base>, when no session holds
// the users file <base>.users any more (one adapter per key, util.AcquireAdapter).
package adapter

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

// Timings, overridable for tests (the Python tests rewrote the constants in a
// copy of the script).
var (
	readyTimeout  = timeoutEnv("CCMORPH_ADAPTER_READY_TIMEOUT", 90)
	selectTimeout = timeoutEnv("CCMORPH_ADAPTER_SELECT_DEADLINE", 30)
	parentPoll    = 2 * time.Second
)

// timeoutEnv applies the adapter's error policy to util.EnvSeconds: an
// unusable timeout keeps the documented default rather than stopping a launch.
// Parsing and the range check belong to that owner (#770).
func timeoutEnv(name string, def float64) time.Duration {
	if d, err := util.EnvSeconds(os.Getenv, name, def); err == nil {
		return d
	}
	return time.Duration(def * float64(time.Second))
}

// Seams for the unit tests.
var (
	profileEnvFn     = profileEnv
	classifyFn       = classify
	frontDirectlyFn  = frontDirectly
	servingFn        = serving
	answeredFn       = answered
	freePortFn       = freePort
	detachStdin      = true
	profileDirs      = defaultProfileDirs()
	translatorBinary = findTranslator
	spawnShim        = start
	cloakNeverFn     = func() bool { return cloakNeverFor(translatorBinary()) }
)

func selfPath() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return exe
}

func defaultProfileDirs() string {
	return filepath.Join(paths.ProfileRoot(), "profiles")
}

func executable(p string) bool { return syscall.Access(p, 1) == nil }

// findTranslator discovers cliproxyapi from PATH first because a hardcoded path
// is only correct on one machine shape: /opt/homebrew is Apple-Silicon Homebrew,
// while Intel Macs and Linux use other locations. $HOME is honored — and with
// HOME unset the account's own, as every path here is (#138) — so a per-user
// install is found where the caller says.
func findTranslator() string {
	if p, err := exec.LookPath("cliproxyapi"); err == nil {
		return p
	}
	for _, c := range []string{"/opt/homebrew/opt/cliproxyapi/bin/cliproxyapi",
		"/usr/local/opt/cliproxyapi/bin/cliproxyapi",
		"/usr/local/bin/cliproxyapi",
		"/usr/bin/cliproxyapi",
		filepath.Join(paths.Home(), ".local/bin/cliproxyapi")} {
		if executable(c) {
			return c
		}
	}
	// Nothing found: the conventional path, so the not-executable check produces
	// one clear, actionable error.
	return "/opt/homebrew/opt/cliproxyapi/bin/cliproxyapi"
}

// TranslatorVerdict reports whether a launch against this endpoint would start
// the translator, read from what an automatic launch consults without
// inference: the classification cache, and the per-model protocol declarations
// in the endpoint's model listing (listing is that JSON, or "" when doctor read
// none). Nothing is probed, so doctor stays read-only. model is the id launch
// classifies, so only ccmorph's own trailing [1m] marker is stripped here — a
// mapped id may carry any other bracket and launch keeps it whole. With a model
// set, that model is the one launch classifies: cached, else declared; a model
// that is neither is undecided, and the answer then rests on the cached rows
// alone (known only when they already need the translator, since the undecided
// model could only add to that). Without a model every listed, declared model
// counts. needed is serve()'s own native test over the usable rows, read from
// the one fold both share (usableNative). known is false when no usable row
// decides it, in which case there is no honest verdict.
func TranslatorVerdict(base, cacheDir, model, listing string) (needed, known bool) {
	upstream := strings.TrimRight(base, "/")
	rows := cachedRows(upstream, cachePath(cacheDir, upstream))
	var doc map[string]any
	_ = json.Unmarshal([]byte(listing), &doc)
	data, verdict := ctxwindow.ListingShape(doc)
	if verdict == ctxwindow.ListingNotAListing {
		// A 200 that is not a listing declares nothing; only the cached rows
		// decide the answer, and an uncached model stays undecided (#767).
		data = nil
	}
	cachedIndex := func(m string) int {
		for i, r := range rows {
			if r.Model == m {
				return i
			}
		}
		return -1
	}
	applyDeclared := func(m string) bool {
		idx := cachedIndex(m)
		if idx < 0 {
			if d := declaredDialect(data, m); d != "" {
				rows = append(rows, Row{Model: m, Dialect: d})
				return true
			}
			return false
		}
		if rows[idx].staleFallback {
			if d := declaredDialect(data, m); declaredUpgrades(d) {
				rows[idx].Dialect = d
				rows[idx].staleFallback = false
			}
		}
		return true
	}
	model = modelid.TrimWindowMarker(strings.TrimSpace(model))
	undecided := false
	if model != "" {
		if !applyDeclared(model) {
			undecided = true
		}
	} else {
		for _, id := range listedModels(data, false) {
			applyDeclared(id)
		}
	}
	usable, native, _ := usableNative(rows)
	if len(usable) == 0 {
		return false, false
	}
	if undecided && native {
		return false, false
	}
	return !native, true
}

// TranslatorInstalled reports whether the translator can be found and run, by
// the same discovery a launch uses.
func TranslatorInstalled() bool { return executable(translatorBinary()) }

// runCommand runs cmd to its end or the timeout: stdout, stderr, exit code.
var runCommand = func(timeout time.Duration, cmd *exec.Cmd) (string, string, int) {
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if cmd.Start() != nil {
		return "", "", -1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		cmd.Process.Kill()
		<-done
		return stdout.String(), "timed out", -1
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

// profileEnv returns the endpoint and credential, from the profile and nowhere
// else: the `ccmorph _env` command, the profile name one argument of it.
func profileEnv(profile string) map[string]string {
	cmd := paths.Ccmorph(context.Background(), "_env", profile)
	cmd.Env = util.WithoutTicketBudget(cmd.Environ())
	out, errText, code := runCommand(90*time.Second, cmd)
	if code != 0 {
		die("ccmorph _env %s failed: %s", profile, strings.TrimSpace(errText))
	}
	env := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "="); ok {
			env[k] = v
		}
	}
	return env
}

// cachePath is the classification cache of one endpoint under a profiles dir.
func cachePath(dir, upstream string) string {
	return filepath.Join(dir, ".adapter-cache", hashHex(upstream)[:16]+".json")
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func kvs(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// environWith is a spawned process's environment: the adapter's own plus extra.
// CCMORPH_UPSTREAM_PROXY is the profile conf's route knob, so an inherited
// spelling -- the launcher's shell exporting one -- is dropped unless extra
// carries the profile's own: the probes and the translator read the profile
// conf alone, and a child fed the shell's spelling would take a route they
// ignored, the split GH-580 ended, mirrored (GH-773).
func environWith(extra map[string]string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(extra))
	for _, kv := range env {
		if strings.HasPrefix(kv, "CCMORPH_UPSTREAM_PROXY=") || util.IsTicketBudgetEnv(kv) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, kvs(extra)...)
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		die("cannot encode route: %v", err)
	}
	return string(raw)
}

type cliArgs struct {
	profile        string
	parentPID      int
	shared         string // the shared-adapter base: lives while any session holds its users file
	printConfig    bool
	auto           bool
	model          string
	inboundToken   bool
	tokenFile      *string
	ensureConfig   string
	ensurePort     int
	ensureIdentity string
	port           *int

	// resolved during startup
	token       string
	reserved    int // fd of the held --port, or -1
	budget      *util.TicketBudget
	probeFailed bool // --print-config only: classify failed, rows are the cache's (GH-592)
}

const usage = "usage: ccmorph-adapter [-h] [--parent-pid PARENT_PID] [--shared BASE] [--print-config] [--auto]\n" +
	"                       [--model MODEL] [--inbound-token | --inbound-token-file FILE]\n" +
	"                       [--port PORT] profile\n"

// parseArgs is argparse for the adapter's flags: options anywhere, --opt=value
// or --opt value, one positional, exit 2 on misuse.
func parseArgs(argv []string) *cliArgs {
	fail := func(msg string) {
		fmt.Fprint(os.Stderr, usage)
		fmt.Fprintf(os.Stderr, "ccmorph-adapter: error: %s\n", msg)
		os.Exit(2)
	}
	a := &cliArgs{reserved: -1}
	var positional []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			if arg == "-h" {
				fmt.Print(usage)
				os.Exit(0)
			}
			positional = append(positional, arg)
			continue
		}
		name, val, hasVal := strings.Cut(arg, "=")
		value := func() string {
			if hasVal {
				return val
			}
			if i+1 >= len(argv) {
				fail(fmt.Sprintf("argument %s: expected one argument", name))
			}
			i++
			return argv[i]
		}
		number := func() int {
			n, err := strconv.Atoi(value())
			if err != nil {
				fail(fmt.Sprintf("argument %s: invalid int value", name))
			}
			return n
		}
		switch name {
		case "--parent-pid":
			a.parentPID = number()
		case "--shared":
			a.shared = value()
		case "--print-config":
			a.printConfig = true
		case "--auto":
			a.auto = true
		case "--model":
			a.model = value()
		case "--inbound-token":
			a.inboundToken = true
		case "--inbound-token-file":
			v := value()
			a.tokenFile = &v
		case "--ensure-config":
			a.ensureConfig = value()
		case "--ensure-port":
			a.ensurePort = number()
		case "--ensure-identity":
			a.ensureIdentity = value()
		case "--port":
			n := number()
			a.port = &n
		case "--help":
			fmt.Print(usage)
			os.Exit(0)
		default:
			fail("unrecognized arguments: " + arg)
		}
	}
	if len(positional) != 1 {
		if len(positional) == 0 {
			fail("the following arguments are required: profile")
		}
		fail("unrecognized arguments: " + strings.Join(positional[1:], " "))
	}
	if a.inboundToken && a.tokenFile != nil {
		fail("argument --inbound-token-file: not allowed with argument --inbound-token")
	}
	a.profile = positional[0]
	return a
}

func (a *cliArgs) releasePort() {
	if a.reserved >= 0 {
		syscall.Close(a.reserved)
		a.reserved = -1
	}
}

func (a *cliArgs) checkParent(shutdown func(int)) {
	if a.parentPID != 0 && pidstate.Probe(a.parentPID) != pidstate.Alive {
		logf("parent gone, shutting down")
		shutdown(0)
	}
	// A shared adapter outlives the launch that started it: it ends when no
	// session holds its users file, which also reaps the one left by a last
	// session that was killed without a chance to release it.
	if a.shared != "" && util.SharedAdapterIdle(a.shared, os.Getpid()) {
		logf("no session uses this adapter, shutting down")
		shutdown(0)
	}
}

// watchSignals runs shutdown(0) on TERM, INT or HUP. HUP matters as much as
// TERM: closing a terminal or killing a tmux session hangs up the process
// group, and without this the rendered credential is left on disk.
func watchSignals(shutdown func(int)) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() { <-ch; shutdown(0) }()
}

// The shim launch ritual, spelled once for the two paths out of Main (#480):
// the direct route and the translator route differ in what they probe and
// what they watch, not in how a shim is launched, pronounced ready and kept.
// launchShim is the one owner of that order; the pieces below are its parts.

// modelNames is the usable rows' wire ids: the models the shim's route offers.
func modelNames(usable []Row) []string {
	models := make([]string, len(usable))
	for i, r := range usable {
		models[i] = r.Model
	}
	return models
}

// shimEnv is the environment the shim launches with: its model route, the
// profile's request quirks folded over it — env, never new shim flags — any
// entries only one path sets, and the inbound credential that swaps a minted
// token for the endpoint key. The route's own fields stay each path's: the
// direct route names the gateway's model list, the translator route the
// adapter the shim calls back for a model selected mid-session.
func shimEnv(route map[string]any, extras map[string]string, a *cliArgs, key string, routeEnv ...map[string]string) map[string]string {
	env := map[string]string{"CCMORPH_MODEL_ROUTE": mustJSON(route)}
	for k, v := range extras {
		env[k] = v
	}
	for _, more := range routeEnv {
		for k, v := range more {
			env[k] = v
		}
	}
	if a.token != "" {
		env["CCMORPH_INBOUND"] = mustJSON(map[string]any{"sha256": hashHex(a.token), "key": key})
	}
	return env
}

// waitReady is the readiness wait every shim launch runs: one deadline, the
// parent check, the child's exit, a 400 ms probe cadence. The child is
// checked before the probe, never after: a listener that may not be our own
// must not be vouched for by this loop. probe asks only our own endpoint;
// fail words the failure — exited distinguishes a child that died from a
// deadline that passed — and the wait follows it with the shutdown, so
// anything short of an answer ends the launch non-zero.
func waitReady(a *cliArgs, shutdown func(int), p *proc, probe func() bool, fail func(exited bool)) {
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		a.checkParent(shutdown)
		if p.exited() {
			fail(true)
			shutdown(1)
		}
		if probe() {
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
	// Never served: a failure. Exiting 0 here made a timed-out launch look
	// successful to ccmorph, which then ran Claude Code against a dead port.
	fail(false)
	shutdown(1)
}

// printContract prints the contract only after the health check passed: the
// TOKEN a minted --inbound-token stands for — never a file token's, a
// long-lived credential whose stdout may be redirected to a file — then the
// PORT the client points at.
func printContract(a *cliArgs, port int) {
	if a.inboundToken {
		fmt.Printf("TOKEN=%s\n", a.token)
	}
	fmt.Printf("PORT=%d\n", port)
}

// supervised is one process the launch keeps watching, by the name its exit
// is reported as.
type supervised struct {
	p    *proc
	name string
}

// supervise is the loop every shim launch ends in: supervise rather than
// exec, so an orphan can notice its parent is gone — no trap fires when the
// wrapper is SIGKILLed.
func supervise(a *cliArgs, shutdown func(int), watched ...supervised) {
	for {
		for _, w := range watched {
			if w.p.exited() {
				logf("%s exited %d", w.name, w.p.code())
				shutdown(1)
			}
		}
		a.checkParent(shutdown)
		time.Sleep(parentPoll)
	}
}

// shimLaunch is the one ritual's inputs: a route's answer per field. The two
// paths out of Main differ only here — the binary and streams the shim starts
// with, its options, the model route its env carries (and any entry only that
// route sets), the readiness wait for a process that must answer first (the
// translator), the probe and failure wording of the shim's own wait, the two
// log lines an operator reads, and the extra processes the supervisor keeps.
// The order they run in belongs to launchShim alone.
type shimLaunch struct {
	bin        string
	opts       shim.Options
	route      map[string]any
	extras     map[string]string
	routeEnv   map[string]string
	key        string
	stdout     *os.File
	stderr     *os.File
	shutdown   func(int)
	shim       *atomic.Pointer[proc]
	before     func()
	probe      func() bool
	fail       func(p *proc, exited bool)
	interposed string
	serving    string
	watched    []supervised
}

// launchShim is the ritual both paths out of Main run (#480): the caller's
// shutdown is armed, the route's earlier wait (the translator's) runs, the
// held port is released, the shim starts with the environment this route
// builds, it is waited for with the route's probe and failure wording, the
// contract is printed, the route's two lines are logged, and the shim plus
// the route's other processes are supervised. It never returns: supervise
// ends the loop only through a child's exit or the shutdown it calls.
func launchShim(a *cliArgs, l shimLaunch) {
	watchSignals(l.shutdown)
	if l.before != nil {
		l.before()
	}
	a.releasePort()
	p, err := startShim(l.bin, l.opts, shimEnv(l.route, l.extras, a, l.key, l.routeEnv), l.stdout, l.stderr)
	if err != nil {
		logf("cannot start the gateway shim: %v", err)
		l.shutdown(1)
	}
	l.shim.Store(p)
	waitReady(a, l.shutdown, p, l.probe, func(exited bool) { l.fail(p, exited) })
	logf("%s", l.interposed)
	printContract(a, l.opts.Port)
	logf("%s", l.serving)
	supervise(a, l.shutdown, append(append([]supervised{}, l.watched...), supervised{p, "shim"})...)
}

// frontDirectly serves an Anthropic-native gateway through the shim
// alone: no translator and no rendered credential, since the shim relays the
// client's own key. Same contract as the translator path.
func frontDirectly(a *cliArgs, upstream, key, routeIdentity string, usable []Row,
	extras map[string]string, randomDeviceID bool, modelMap map[string]any) int {
	port := 0
	if a.port != nil {
		port = *a.port
	} else {
		var err error
		if port, err = freePortFn(); err != nil {
			die("no free port: %v", err)
		}
	}
	// No translator here, so the shim owns transport retries; behind cliproxyapi
	// its request-retry does, and a second layer would multiply attempts.
	hooksBin := strings.TrimSpace(extras["CCMORPH_SHIM_HOOKS"])
	if modelMap == nil {
		modelMap = map[string]any{}
	}
	var shimProc atomic.Pointer[proc]
	shutdown := func(status int) {
		stopProcesses(shimProc.Load())
		exit(status)
	}
	hooks := ""
	if extras["CCMORPH_SHIM_HOOKS"] != "" {
		hooks = "; profile request hooks"
	}
	launchShim(a, shimLaunch{
		bin: hooksBin,
		opts: shim.Options{Port: port, Target: upstream, PreserveIDs: true, RetryTransport: true,
			RandomDeviceID: randomDeviceID, Budget: a.budget},
		route: map[string]any{
			"profile": a.profile, "identity": routeIdentity, "upstream": upstream,
			"models_url": ctxwindow.APIURL(upstream, "/v1/models"), "models": modelNames(usable),
			"model_map": modelMap, "timeout": int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key)},
		extras:   extras,
		key:      key,
		stderr:   os.Stderr,
		shutdown: shutdown,
		shim:     &shimProc,
		// The probe is bodiless and carries no credential, and asks only whether
		// our shim answers — a gateway with no model list is ready too.
		probe:      func() bool { return answeredFn(port) },
		fail:       func(*proc, bool) { logf("shim did not serve on :%d", port) },
		interposed: "shim interposed (Anthropic model ids; readable gateway errors" + hooks + ")",
		serving:    fmt.Sprintf("serving profile %s on :%d -> %s (no translator)", a.profile, port, upstream),
	})
	return 0 // launchShim never returns: the loop ends only through shutdown
}

// translatorChatModels is the ids of the rows the translator serves on its
// chat-completions path ("chat" and "chat-noreason", as render lists them), in
// row order: the routes on which the translator hands Claude Code a reasoning
// carrier and reads it back (#646).
func translatorChatModels(rows []Row) []string {
	var ids []string
	for _, r := range rows {
		if r.Dialect == "chat" || r.Dialect == "chat-noreason" {
			ids = append(ids, r.Model)
		}
	}
	return ids
}

// chatModelsFile is the file beside the rendered translator config that names
// the models its chat path serves, so the shim can read the list when a 400
// needs the carrier decision (#646).
func chatModelsFile(conf string) string { return conf + ".chat-models" }

// writeChatModels records that list beside the config. It is rewritten on every
// render and every mid-session prepare, so a model selected after the shim
// started is seen by it.
func writeChatModels(conf string, rows []Row) error {
	ids := translatorChatModels(rows)
	data := []byte(strings.Join(ids, "\n"))
	if len(data) > 0 {
		data = append(data, '\n')
	}
	return shim.AtomicWrite(chatModelsFile(conf), data, 0o600, ".chat-")
}

// activeRowsFile is the sidecar beside the rendered translator config holding
// the rows currently active in that config. ensureConfig merges it into its
// fresh classification so preparing a second model never evicts a provisional
// model that shim.ModelRoutes already marked known.
func activeRowsFile(conf string) string { return conf + ".rows" }

func writeActiveRows(conf string, rows []Row) error {
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return shim.AtomicWrite(activeRowsFile(conf), data, 0o600, ".rows-")
}

func parseActiveRows(data []byte) []Row {
	if len(data) == 0 {
		return nil
	}
	var rows []Row
	if json.Unmarshal(data, &rows) != nil {
		return nil
	}
	return rows
}

// mergeActiveRows combines freshly classified rows with rows already active in
// the running translator config. Active rows win for every model except
// required so preparing a second model never evicts a provisional model or
// flips another live model's dialect mid-session.
func mergeActiveRows(rows, active []Row, required string) []Row {
	if len(active) == 0 {
		return rows
	}
	byModel := make(map[string]Row, len(rows)+len(active))
	for _, r := range rows {
		byModel[r.Model] = r
	}
	for _, r := range active {
		if r.Model == "" || r.Dialect == "" || r.Dialect == "unusable" {
			continue
		}
		if r.Model == required {
			if _, hasFresh := byModel[r.Model]; hasFresh {
				continue
			}
		}
		byModel[r.Model] = r
	}
	merged := make([]Row, 0, len(byModel))
	for _, r := range byModel {
		merged = append(merged, r)
	}
	sortRows(merged)
	return merged
}

func newToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// LaunchModel is the model a launch classifies and serves: the wire id with
// ccmorph's own [1m] marker removed, translated once through the profile's
// model_map — keyed by the wire id, never by the spelling the caller used, and
// never chained — and stripped of the marker again on the mapped id. A map
// entry that is not a string yields the empty model, as it always has. Doctor
// asks its translator verdict about this same id, so the row it prints is the
// one a launch would reach (#412).
func LaunchModel(model string, modelMap map[string]any) string {
	required := modelid.TrimWindowMarker(strings.TrimSpace(model))
	if model == "" {
		return required
	}
	if mapped, ok := modelMap[required]; ok {
		required, _ = mapped.(string)
	}
	return modelid.TrimWindowMarker(required)
}

func processBudget() (*util.TicketBudget, error) {
	return util.ParseTicketBudget(os.LookupEnv)
}

func guardedLaunch() bool {
	budget, _ := processBudget()
	return budget != nil
}

// Main runs the adapter and returns its exit status.
func Main(argv []string) int {
	a := parseArgs(argv)
	budget, err := processBudget()
	if err != nil {
		fmt.Printf("EXIT=%v\n", err)
		return 1
	}
	a.budget = budget
	if budget != nil && (!a.auto || a.printConfig || a.shared != "" || a.ensureConfig != "") {
		fmt.Println("EXIT=a guarded adapter requires a private automatic launch; reconcile the allowance and resume to change models or routes")
		return 1
	}

	// The long-lived endpoint form (--port with --inbound-token-file, for a
	// non-Claude client such as Hermes) validates everything up front, before the
	// stdin detach, the profile lookup or any serving: a launch caller aborts on
	// a dead port, and a service caller must never start half-configured. The
	// credential is judged before the port: its checks are purely local.
	a.reserved = -1
	if a.tokenFile != nil {
		a.token = readInboundToken(*a.tokenFile)
	} else if a.inboundToken {
		a.token = newToken()
	}
	if a.port != nil {
		if *a.port < 1024 || *a.port > 65535 {
			die("--port %d: must be 1024-65535", *a.port)
		}
		fd, err := reservePort(*a.port)
		if err != nil {
			die("--port %d: is in use", *a.port)
		}
		a.reserved = fd
	}

	// ccmorph's own [1m] marker (a context-window variant, not a distinct model id
	// on the gateway) is the shell layer's concern; strip only that exact suffix.
	required := modelid.TrimWindowMarker(strings.TrimSpace(a.model))

	// Detach stdin from whatever the launcher handed us: it is inherited straight
	// from Claude Code's tty, and a foreground process that merely holds the tty
	// open races Claude Code's raw-mode reader for every keystroke (observed
	// 2026-08-06). fd 0 on /dev/null removes this process, and by inheritance the
	// translator child, from the tty entirely.
	if detachStdin {
		if fd, err := syscall.Open(os.DevNull, syscall.O_RDONLY, 0); err == nil {
			dup2(fd, 0)
			if fd > 0 {
				syscall.Close(fd)
			}
		}
	}

	env := profileEnvFn(a.profile)
	modelMap := map[string]any{}
	if raw := env["CCMORPH_MODEL_MAP"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &modelMap); err != nil {
			die("profile %s: CCMORPH_MODEL_MAP is not a JSON object: %v", a.profile, err)
		}
	}
	// Preparation keys the map by the wire model id, like the shim's request-side
	// lookup: never by the spelling the caller used.
	if a.model != "" && a.ensureConfig == "" {
		required = LaunchModel(a.model, modelMap)
	}
	key := env["ANTHROPIC_API_KEY"]
	if key == "" {
		die("profile %s has no key", a.profile)
	}
	upstream := strings.TrimRight(env["ANTHROPIC_BASE_URL"], "/")
	if upstream == "" {
		die("profile %s has no base_url to front", a.profile)
	}
	upstreamProxy := strings.TrimSpace(env["CCMORPH_UPSTREAM_PROXY"])
	// An unparsable proxy leaves probes on the environment's proxy, as before;
	// never echo it here, it may carry a password.
	probeVia = netroute.Parse(upstreamProxy)
	// Profile request quirks ride as CCMORPH_* env to the shim, not as shim flags.
	// CCMORPH_SHIM_HOOKS names a shim binary built with the profile's own hooks,
	// run in place of the stock one; validated before anything is spawned, so a
	// stale profile fails loudly at launch instead of inside the shim.
	extras := map[string]string{}
	for k, v := range env {
		if strings.HasPrefix(k, "CCMORPH_") && k != util.RemainingBudgetEnv && k != util.MaxAttemptBudgetEnv {
			extras[k] = v
		}
	}
	hooksPath := strings.TrimSpace(extras["CCMORPH_SHIM_HOOKS"])
	if hooksPath != "" {
		if a.budget != nil {
			fmt.Println("EXIT=a guarded launch cannot use a custom shim; remove CCMORPH_SHIM_HOOKS or relaunch without the budget knobs")
			return 1
		}
		if st, err := os.Stat(hooksPath); err != nil || !st.Mode().IsRegular() || !executable(hooksPath) {
			die("profile %s points CCMORPH_SHIM_HOOKS at a missing or non-executable file: %s", a.profile, hooksPath)
		}
	}
	shimBinary := hooksPath // "": the stock shim, served inside this process

	// Dialect classification is a property of the ENDPOINT, not the profile, so
	// the cache is keyed by base_url in a shared dir: a second profile on a gateway
	// another already classified starts instantly. The stored endpoint is still
	// checked on load, so a hash collision or a moved URL is never mis-served.
	routeIdentity := hashHex("[" + q(upstream) + ", " + q(key) + "]")
	cacheFile := cachePath(profileDirs, upstream)

	if a.ensureConfig != "" {
		return ensureConfig(a, required, upstream, key, routeIdentity, cacheFile, upstreamProxy, shimBinary, extras)
	}

	// A launch is bounded end to end: it must fail fast rather than sit through a
	// lock wait plus probes on top of Claude Code's own launch timeout. The
	// launcher always passes --auto and adds --model only for a picked model, so
	// both forms arm it; neither flag keeps the old, unbounded diagnostic sweep.
	stop := func() {}
	if required != "" || a.auto {
		stop = abortAfter(selectTimeout, fmt.Sprintf("classifying %s on %s exceeded %ds",
			shim.PyRepr(required), upstream, int(selectTimeout.Seconds())))
	}
	classifyFallback = nil // a stale fallback from an earlier pass never reaches this print
	rows, err := classifyFn(upstream, key, cacheFile, required, a.auto)
	stop()
	// The --print-config contract (GH-592): --print-config is how a person
	// confirms masking without a live session (#47, #65, #139, #164), so a
	// failed compatibility probe -- the profile's upstream proxy not
	// listening, the endpoint unreachable -- never preempts the print. The
	// probe still takes the profile's proxy exactly as a launch's does (#580);
	// only the consequence differs: the redacted config is printed from the
	// classification cache, empty or not, the failure is named on stderr, and
	// the exit is 0. A failed inventory that fell back to a cache of settled
	// unusable rows is the same failure arriving with no error, so its cause
	// is read from classifyFallback and treated identically. Every launch still
	// fails on the error below, and a reachable endpoint where nothing is
	// usable still refuses.
	probeErr, fellBack := err, false
	if probeErr == nil && classifyFallback != nil {
		probeErr, fellBack = classifyFallback, true
	}
	classifyFallback = nil
	if probeErr != nil && a.printConfig {
		if !fellBack { // a fallback already holds the cache's rows, fresh probes included
			rows = cachedRows(upstream, cacheFile)
		}
		logf("--print-config: compatibility probes failed (%v); printing the redacted config with %d cached model(s) instead", probeErr, len(rows))
		a.probeFailed = true
		err = nil
	}
	if err != nil {
		// A launch with no model can discover one only from a listing; a
		// refusal the endpoint answered must reach the ready-file reader as
		// its true cause and the one step that repairs it — never a bare
		// process death, and never a cause that is not what happened (#357).
		// A rejected key is dead whatever model is named, so its refusal needs
		// no model to be actionable (#374); the other refusals are about the
		// listing itself, where no model named means no launch can pick one.
		var refused refusingStatus
		if a.auto && errors.As(err, &refused) {
			if refused.code == 401 || refused.code == 403 {
				fmt.Printf("EXIT=the endpoint rejected the API key (HTTP %d); replace it: ccmorph config %s\n",
					refused.code, a.profile)
				return 1
			}
			if required == "" {
				switch refused.code {
				case 404:
					fmt.Printf("EXIT=the endpoint offers no model list (HTTP 404) and no model is set; set a model with ccmorph set %s model <model-id> and retry (the compatibility check may incur a small charge)\n",
						a.profile)
				default:
					fmt.Printf("EXIT=the endpoint answered HTTP %d when asked for its model list; check the endpoint, or change it: ccmorph config %s\n",
						refused.code, a.profile)
				}
				return 1
			}
		}
		// A gateway that answered the launch's message with a refusal — an
		// empty balance, a rate limit, its own failure — has named the launch's
		// true cause: the reader sees the status and the gateway's own words,
		// never an adapter problem (#375).
		var refusal messageRefusal
		if a.auto && required != "" && errors.As(err, &refusal) {
			// The launcher passes a REFUSED line through untouched, so this
			// line is the whole message: the repair its siblings carry has to
			// be on it too (#448). An empty balance or a rate limit is the
			// provider's own account, not this route, so it says so and names
			// the command that shows or changes the endpoint this profile
			// reaches; any other refusal is the gateway's own failure, where
			// doctor is the one command that checks the route.
			repair := "retry, or check the route: ccmorph doctor " + a.profile
			switch refusal.status {
			case 402:
				repair = "top up the provider account, then retry; or change the route: ccmorph config " + a.profile
			case 429:
				repair = "wait for the provider's rate limit to reset, then retry; or change the route: ccmorph config " + a.profile
			}
			logf("%v", refusal)
			fmt.Printf("EXIT=%v; %s\n", refusal, repair)
			return 1
		}
		if a.budget != nil {
			fmt.Printf("EXIT=%v\n", err)
			return 1
		}
		die("%v", err)
	}
	return serve(a, rows, required, upstream, key, routeIdentity, upstreamProxy, shimBinary, extras, env, modelMap)
}

func ensureConfig(a *cliArgs, required, upstream, key, routeIdentity, cacheFile, upstreamProxy, shimBinary string,
	extras map[string]string) int {
	if a.ensureIdentity != routeIdentity {
		die("profile endpoint or credentials changed; resume the session to use the new route")
	}
	st, err := os.Lstat(a.ensureConfig)
	if required == "" || a.ensurePort == 0 || err != nil || !st.Mode().IsRegular() {
		die("invalid live model routing request")
	}
	conf := a.ensureConfig
	stop := abortAfter(selectTimeout, "selected model routing timed out")
	defer stop()
	_, advertised, err := inventoryFn(upstream, key, nil)
	if err != nil {
		die("%v", err)
	}
	if !slices.Contains(advertised, required) {
		die("model %s is not advertised by this gateway", shim.PyRepr(required))
	}
	rows, err := classifyFn(upstream, key, cacheFile, required, true)
	if err != nil {
		die("%v", err)
	}
	previous, err := os.ReadFile(conf)
	if err != nil {
		die("%v", err)
	}
	prevChat, chatErr := os.ReadFile(chatModelsFile(conf))
	prevActive, activeErr := os.ReadFile(activeRowsFile(conf))
	rows = mergeActiveRows(rows, parseActiveRows(prevActive), required)
	rendered := render(rows, key, a.ensurePort, upstream, filepath.Join(filepath.Dir(conf), "auth"),
		upstreamProxy, shimBinary, environWith(extras), cloakNeverFn())
	replace := func(data []byte) error {
		return shim.AtomicWrite(conf, data, 0o600, ".route-")
	}
	// Any failure or timeout from here, the chat model list's own write among
	// them, restores the previous config and sidecars. It is armed before
	// either write, so no exit leaves the running translator on the new config
	// (#646). A sidecar that was absent is removed; one that could not be read
	// is left alone.
	restore := func() {
		replace(previous)
		switch {
		case chatErr == nil:
			shim.AtomicWrite(chatModelsFile(conf), prevChat, 0o600, ".chat-")
		case errors.Is(chatErr, os.ErrNotExist):
			os.Remove(chatModelsFile(conf))
		}
		switch {
		case activeErr == nil:
			shim.AtomicWrite(activeRowsFile(conf), prevActive, 0o600, ".rows-")
		case errors.Is(activeErr, os.ErrNotExist):
			os.Remove(activeRowsFile(conf))
		}
	}
	atExit(restore)
	if err := replace([]byte(rendered)); err != nil {
		die("%v", err)
	}
	if err := writeChatModels(conf, rows); err != nil {
		die("cannot write the translator's chat model list: %v", err)
	}
	if err := writeActiveRows(conf, rows); err != nil {
		die("cannot write the translator's active row list: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, ids, err := inventoryFn("http://127.0.0.1:"+strconv.Itoa(a.ensurePort), key, loopback)
		if err != nil {
			die("%v", err)
		}
		if slices.Contains(ids, required) {
			break
		}
		if !time.Now().Before(deadline) {
			die("translator has not activated the selected model")
		}
		time.Sleep(200 * time.Millisecond)
		now := time.Now()
		os.Chtimes(conf, now, now) // Watcher startup can lag HTTP readiness.
	}
	exitMu.Lock()
	cleanups = cleanups[:len(cleanups)-1] // success: keep the new config
	exitMu.Unlock()
	return 0
}

func serve(a *cliArgs, rows []Row, required, upstream, key, routeIdentity, upstreamProxy, shimBinary string,
	extras map[string]string, env map[string]string, modelMap map[string]any) int {
	usable, native, recyclesIDs := usableNative(rows)
	// A degraded --print-config (Main's GH-592 branch: the probe failed and
	// stderr named it) prints even an empty classification. A reachable
	// endpoint with nothing usable still refuses, --print-config or not, and
	// so does every launch.
	if len(usable) == 0 && !a.probeFailed {
		if a.budget != nil {
			fmt.Println("EXIT=no model has a known dialect; choose a model with declared endpoints or relaunch without the budget knobs")
			return 1
		}
		if a.auto && required == "" {
			fmt.Printf("EXIT=%s\n", util.NoModelReason(a.profile))
			return 1
		}
		die("no usable models on this endpoint; refusing to start")
	}

	// Identifier handling is a per-profile opt-in; without it the shim forwards
	// the client's metadata and headers as sent.
	randomDeviceID := env["CCMORPH_RANDOM_DEVICE_ID"] == "1"
	if stall := strings.TrimSpace(env["CCMORPH_STALL_TIMEOUT"]); stall != "" {
		os.Setenv("CCMORPH_STALL_TIMEOUT", stall)
	}
	// Every route goes through the gateway edge (shim): Anthropic model
	// ids in and out, a moving catalogue, readable errors, stall deadlines. A
	// gateway that already speaks Anthropic needs no translator.
	// Native is a hard fast path: do not require cliproxyapi, create temp state,
	// or probe workaround behavior when every usable row is plain Anthropic.
	if a.auto && native && !a.printConfig {
		return frontDirectlyFn(a, upstream, key, routeIdentity, usable, extras, randomDeviceID, modelMap)
	}

	tmpRoot := os.Getenv("TMPDIR")
	if tmpRoot == "" {
		tmpRoot = "/tmp"
	}
	state, err := os.MkdirTemp(tmpRoot, fmt.Sprintf("ccmorph-adapter-%d-", os.Getuid()))
	if err != nil {
		die("cannot create state directory: %v", err)
	}
	os.Chmod(state, 0o700)
	atExit(func() { os.RemoveAll(state) })

	port, err := freePortFn()
	if err != nil {
		die("no free port: %v", err)
	}
	conf := filepath.Join(state, "config.yaml")
	authdir := filepath.Join(state, "auth")
	if err := os.Mkdir(authdir, 0o700); err != nil {
		die("%v", err)
	}
	os.Remove(conf)

	syscall.Umask(0o077)
	renderBase, renderProxy := upstream, upstreamProxy
	if a.budget != nil {
		renderBase, err = startPaidForwarder(upstream, upstreamProxy, key, env, a.budget)
		if err != nil {
			_ = os.RemoveAll(state)
			fmt.Println("EXIT=cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs")
			return 1
		}
		renderProxy = ""
	}
	text := render(rows, key, port, renderBase, authdir, renderProxy, shimBinary, environWith(extras), cloakNeverFn())
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		die("%v", err)
	}
	os.Chmod(conf, 0o600)
	if err := writeChatModels(conf, rows); err != nil {
		os.Remove(conf)
		die("cannot write the translator's chat model list: %v", err)
	}
	if !a.printConfig {
		if err := writeActiveRows(conf, rows); err != nil {
			os.Remove(conf)
			os.Remove(chatModelsFile(conf))
			die("cannot write the translator's active row list: %v", err)
		}
	}

	if a.printConfig {
		// The proxy goes first: its raw spelling can hold a character the key
		// replace would rewrite (a key of "k" inside "token=qq"), and a spelling
		// already cut in two no longer matches, leaving the proxy's own secret in
		// the text. Redact the whole URL while it is still whole.
		if upstreamProxy != "" {
			// The translator is rendered the resolver's spelling, not the raw
			// knob (a pasted password arrives re-encoded), so the whole URL the
			// file holds is replaced while it is still whole.
			spelled := upstreamProxy
			if u := netroute.Parse(upstreamProxy); u != nil {
				spelled = u.String()
			}
			text = strings.ReplaceAll(text, q(spelled), q(profile.RedactURL(spelled)))
		}
		// Redact both spellings: the key is on disk as a YAML scalar, so one with a
		// quote or backslash is in its escaped form and a raw replace alone would
		// walk straight past it.
		quoted := q(key)
		for _, spelling := range []string{quoted[1 : len(quoted)-1], key} {
			text = strings.ReplaceAll(text, spelling, "<redacted>")
		}
		os.Remove(conf)
		fmt.Println(text)
		return 0
	}

	translator := translatorBinary()
	if !executable(translator) {
		os.Remove(conf)
		// Name the command, not just the concept: this fires on a first run against
		// a copied profile, where the reader has never heard of the translator.
		// The step is the machine's own (#369): brew's command, or the project
		// page where there is no brew.
		die("translator not found or not executable: %s\nThis endpoint needs cliproxyapi for automatic protocol compatibility.\n  %s\nPut cliproxyapi on PATH and try again.", translator, util.ClipInstallStep())
	}

	logPath := filepath.Join(state, "translator.log")
	logfile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		die("%v", err)
	}
	atExit(func() { logfile.Close() })
	// stdin is /dev/null deliberately: the translator is an HTTP server that never
	// reads stdin, and it must not inherit (and thus hold open) the controlling
	// terminal, which would steal keystrokes from Claude Code's TUI.
	cmd := exec.Command(translator, "-config", conf)
	if a.budget != nil {
		cmd.Env = util.WithoutTicketBudget(os.Environ())
	}
	cmd.Stdout, cmd.Stderr = logfile, logfile
	child, err := start(cmd)
	if err != nil {
		die("cannot start translator %s: %v", translator, err)
	}
	tether(selfPath(), child, state)

	var shimProc atomic.Pointer[proc]
	// shutdown stops the children, removes the credential and exits with status.
	// Signal handlers exit 0 -- an orderly stop we were told to make. Failure
	// paths pass 1: anything short of "printed PORT and served" exits non-zero, so
	// the caller can abort the launch instead of pointing Claude Code at a dead
	// port.
	shutdown := func(status int) {
		stopProcesses(shimProc.Load(), child)
		os.Remove(conf)
		exit(status)
	}

	// failFor words this route's readiness failures — the exit code, the log
	// file — where the direct route has neither to name; exited tells a child
	// that died from a deadline that passed.
	failFor := func(what string, port int) func(p *proc, exited bool) {
		return func(p *proc, exited bool) {
			if exited {
				logf("%s exited %d; see %s", what, p.code(), logPath)
			} else {
				logf("%s did not serve on :%d within %ds; see %s", what, port, int(readyTimeout.Seconds()), logPath)
			}
		}
	}
	// probeFor asks an endpoint with the credential it will serve: the
	// translator the profile's key, the shim the token the client holds (the key
	// when none was minted).
	probeFor := func(port int, auth string) func() bool {
		if auth == "" {
			auth = key
		}
		return func() bool { return servingFn(port, auth) }
	}
	waitEndpoint := func(p *proc, port int, what, auth string) {
		waitReady(a, shutdown, p, probeFor(port, auth), func(exited bool) { failFor(what, port)(p, exited) })
	}

	// The stable request shim prepares newly selected models before forwarding;
	// response-id recycling and the profile's request hooks are gated in the
	// shim's own env, not in flags.
	shimPort := 0
	if a.port != nil {
		shimPort = *a.port
	} else if shimPort, err = freePortFn(); err != nil {
		die("no free port: %v", err)
	}
	why := []string{"prepare models selected mid-session"}
	if recyclesIDs {
		why = append(why, "upstream recycles tool_use ids")
	}
	if extras["CCMORPH_SHIM_HOOKS"] != "" {
		why = append(why, "profile request hooks")
	}
	launchShim(a, shimLaunch{
		bin: shimBinary,
		opts: shim.Options{Port: shimPort, Target: "http://127.0.0.1:" + strconv.Itoa(port),
			PreserveIDs: !recyclesIDs, RandomDeviceID: randomDeviceID, Guarded: a.budget != nil},
		route: map[string]any{
			"adapter": selfPath(), "adapter_args": []string{"adapter"}, "guarded": a.budget != nil,
			"profile": a.profile, "config": conf, "port": port, "identity": routeIdentity, "upstream": upstream,
			"models": modelNames(usable), "model_map": modelMap, "timeout": int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key)},
		extras: extras,
		// The 400 resend keeps the translator's reasoning carrier on the models
		// its chat path serves: their next request needs it back (#646). The
		// list is a file the adapter rewrites whenever it prepares a model, so
		// one selected mid-session is seen by this shim too. A direct route
		// never sets it.
		routeEnv:   map[string]string{"CCMORPH_TRANSLATOR_CHAT_MODELS_FILE": chatModelsFile(conf)},
		key:        key,
		stdout:     logfile,
		stderr:     logfile,
		shutdown:   shutdown,
		shim:       &shimProc,
		before:     func() { waitEndpoint(child, port, "translator", "") },
		probe:      probeFor(shimPort, a.token),
		fail:       failFor("shim", shimPort),
		interposed: "shim interposed (" + strings.Join(why, "; ") + ")",
		serving:    fmt.Sprintf("serving %d model(s) for profile %s on :%d (translator :%d)", len(usable), a.profile, shimPort, port),
		watched:    []supervised{{child, "translator"}},
	})
	return 0 // launchShim never returns: the loop ends only through shutdown
}
