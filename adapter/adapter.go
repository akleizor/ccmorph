// Package adapter puts a dialect translator in front of one ccmorph profile's
// endpoint: the Go port of libexec/ccmorph-adapter.
//
// Claude Code speaks exactly one request dialect, Anthropic /v1/messages. A
// gateway fronting several vendors often does not: models may answer only the
// OpenAI /responses dialect, or only /v1/chat/completions, and some reject
// parameters Claude Code always sends. The built-in translator (`ccmorph-core
// translator`) runs one instance per credential domain, with its JSON config
// rendered at launch and removed on exit. Which dialect a model serves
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
// when --parent-pid disappears.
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
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	pidstate "github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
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
	if d, err := wire.EnvSeconds(os.Getenv, name, def); err == nil {
		return d
	}
	return time.Duration(def * float64(time.Second))
}

// Seams for the unit tests.
var (
	profileEnvFn    = (*adapterRun).profileEnv
	frontDirectlyFn = (*adapterRun).frontDirectly
	servingFn       = serving
	answeredFn      = answered
	freePortFn      = freePort
	detachStdin     = true
	profileDirs     string // empty means defaultProfileDirs(); tests may override
	startShimFn     = startShim
)

func activeProfileDirs() string {
	if profileDirs != "" {
		return profileDirs
	}
	return defaultProfileDirs()
}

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

// translatorCommand returns the executable and arguments for the translator.
// By default it invokes the built-in `translator` subcommand on selfPath().
// CCMORPH_TRANSLATOR overrides the binary path for test stubs.
func translatorCommand(conf string) (string, []string) {
	if p := strings.TrimSpace(os.Getenv("CCMORPH_TRANSLATOR")); p != "" {
		return p, []string{"-config", conf}
	}
	return selfPath(), []string{"translator", "-config", conf}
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
	rowIndex := make(map[string]int, len(rows))
	for i, r := range rows {
		if _, exists := rowIndex[r.Model]; !exists {
			rowIndex[r.Model] = i
		}
	}
	applyDeclared := func(m, dialect string) bool {
		idx, found := rowIndex[m]
		prev := Row{Model: m}
		if found {
			prev = rows[idx]
			if prev.origin != expiredFallback {
				return true
			}
		}
		if row, ok := upgradeDeclaredRow(prev, dialect); ok {
			if !found {
				rowIndex[m] = len(rows)
				rows = append(rows, row)
			} else {
				rows[idx] = row
			}
			return true
		}
		return found
	}
	model = modelid.TrimWindowMarker(strings.TrimSpace(model))
	undecided := false
	if model != "" {
		if !applyDeclared(model, declaredDialect(data, model)) {
			undecided = true
		}
	} else {
		dialects := declaredDialects(data)
		for _, id := range listedModels(data, false) {
			applyDeclared(id, dialects[id])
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

// commandTermGrace bounds how long runCommandContext waits for a canceled or
// timed-out command group to run SIGTERM cleanup before escalating to SIGKILL.
const commandTermGrace = 2 * time.Second

// runCommandContext runs cmd to its end, ctx cancellation, or timeout: stdout,
// stderr, exit code.
var runCommandContext = func(ctx context.Context, timeout time.Duration, cmd *exec.Cmd) (string, string, int) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return "", "timed out", -1
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond
	if cmd.Start() != nil {
		return "", "", -1
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	select {
	case <-done:
		// WaitDelay can release the output pipes before a descendant exits.
		pidstate.DrainGroup(cmd.Process.Pid, 0)
	case <-ctx.Done():
		pidstate.StopGroup(cmd.Process.Pid, done, commandTermGrace)
		return stdout.String(), "timed out", -1
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

// profileEnv returns the endpoint and credential, from the profile and nowhere
// else: the `ccmorph _env` command, the profile name one argument of it.
func (run *adapterRun) profileEnv(ctx context.Context, profile string) map[string]string {
	cmd := paths.Ccmorph(context.Background(), "_env", profile)
	cmd.Env = budget.WithoutTicketBudget(cmd.Environ())
	out, errText, code := runCommandContext(ctx, 90*time.Second, cmd)
	run.checkEnsureContext(ctx)
	if code != 0 {
		run.die("ccmorph _env %s failed: %s", profile, strings.TrimSpace(errText))
	}
	return envLinesToMap(strings.Split(out, "\n"))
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
		if strings.HasPrefix(kv, "CCMORPH_UPSTREAM_PROXY=") || budget.IsTicketBudgetEnv(kv) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, kvs(extra)...)
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Errorf("cannot encode route: %w", err))
	}
	return string(raw)
}

type cliArgs struct {
	profile        string
	parentPID      int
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
	budget      *budget.TicketBudget
	probeFailed bool // --print-config only: classify failed, rows are the cache's (GH-592)
}

const usage = "usage: ccmorph-adapter [-h] [--parent-pid PARENT_PID] [--print-config] [--auto]\n" +
	"                       [--model MODEL] [--inbound-token | --inbound-token-file FILE]\n" +
	"                       [--port PORT] profile\n"

// parseArgs is argparse for the adapter's flags: options anywhere, --opt=value
// or --opt value, one positional, exit 2 on misuse. A nil return means exit
// immediately with the returned status (0 for -h/--help, 2 on misuse).
func parseArgs(argv []string) (*cliArgs, int) {
	fail := func(msg string) (*cliArgs, int) {
		fmt.Fprint(os.Stderr, usage)
		fmt.Fprintf(os.Stderr, "ccmorph-adapter: error: %s\n", msg)
		return nil, 2
	}
	a := &cliArgs{reserved: -1}
	var positional []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			if arg == "-h" {
				fmt.Print(usage)
				return nil, 0
			}
			positional = append(positional, arg)
			continue
		}
		name, val, hasVal := strings.Cut(arg, "=")
		value := func() (string, bool) {
			if hasVal {
				return val, true
			}
			if i+1 >= len(argv) {
				return "", false
			}
			i++
			return argv[i], true
		}
		switch name {
		case "--print-config":
			a.printConfig = true
		case "--auto":
			a.auto = true
		case "--inbound-token":
			a.inboundToken = true
		case "--help":
			fmt.Print(usage)
			return nil, 0
		default:
			if msg := a.parseValueOption(arg, name, value); msg != "" {
				return fail(msg)
			}
		}
	}
	if msg := a.validateArgs(positional); msg != "" {
		return fail(msg)
	}
	a.profile = positional[0]
	return a, 0
}

func (a *cliArgs) validateArgs(positional []string) string {
	if len(positional) != 1 {
		if len(positional) == 0 {
			return "the following arguments are required: profile"
		}
		return "unrecognized arguments: " + strings.Join(positional[1:], " ")
	}
	if a.inboundToken && a.tokenFile != nil {
		return "argument --inbound-token-file: not allowed with argument --inbound-token"
	}
	return ""
}

func parseIntOption(name string, value func() (string, bool)) (int, string) {
	v, ok := value()
	if !ok {
		return 0, fmt.Sprintf("argument %s: expected one argument", name)
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Sprintf("argument %s: invalid int value", name)
	}
	return n, ""
}

func (a *cliArgs) parseValueOption(arg, name string, value func() (string, bool)) string {
	number := func() (int, string) { return parseIntOption(name, value) }
	switch name {
	case "--parent-pid":
		n, errMsg := number()
		if errMsg != "" {
			return errMsg
		}
		a.parentPID = n
	case "--model":
		v, ok := value()
		if !ok {
			return fmt.Sprintf("argument %s: expected one argument", name)
		}
		a.model = v
	case "--inbound-token-file":
		v, ok := value()
		if !ok {
			return fmt.Sprintf("argument %s: expected one argument", name)
		}
		a.tokenFile = &v
	case "--ensure-config":
		v, ok := value()
		if !ok {
			return fmt.Sprintf("argument %s: expected one argument", name)
		}
		a.ensureConfig = v
	case "--ensure-port":
		n, errMsg := number()
		if errMsg != "" {
			return errMsg
		}
		a.ensurePort = n
	case "--ensure-identity":
		v, ok := value()
		if !ok {
			return fmt.Sprintf("argument %s: expected one argument", name)
		}
		a.ensureIdentity = v
	case "--port":
		n, errMsg := number()
		if errMsg != "" {
			return errMsg
		}
		a.port = &n
	default:
		return "unrecognized arguments: " + arg
	}
	return ""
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
}

// watchSignals runs shutdown(0) on TERM, INT, HUP or QUIT. HUP matters as much
// as TERM: closing a terminal or killing a tmux session hangs up the process
// group, and without this the rendered credential is left on disk.
func watchSignals(shutdown func(int)) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, pidstate.TermSignals()...)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			shutdown(0)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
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

// adapterExtras extracts the CCMORPH_* shim environment keys from a profile's
// env.* map, plus CCMORPH_KEEP_ADVISOR=1 when the profile explicitly opts into
// native Advisor pass-through via env.CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0.
func adapterExtras(env map[string]string) map[string]string {
	extras := map[string]string{}
	for k, v := range env {
		if strings.HasPrefix(k, "CCMORPH_") && !budget.IsTicketBudgetEnv(k) {
			extras[k] = v
		}
	}
	if _, explicit := extras["CCMORPH_KEEP_ADVISOR"]; !explicit {
		if v, ok := env["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"]; ok && strings.TrimSpace(v) != "" && !wire.EngineBool(v) {
			extras["CCMORPH_KEEP_ADVISOR"] = "1"
		}
	}
	return extras
}

// shimEnv is the environment the shim launches with: its model route, the
// profile's request quirks folded over it — env, never new shim flags — any
// entries only one path sets, and the inbound credential that swaps a minted
// token for the endpoint key. The route's own fields stay each path's: the
// direct route names the gateway's model list, the translator route the
// adapter the shim calls back for a model selected mid-session.
func shimEnv(route map[string]any, extras map[string]string, token, key string) map[string]string {
	env := map[string]string{"CCMORPH_MODEL_ROUTE": mustJSON(route)}
	for k, v := range extras {
		env[k] = v
	}
	if token != "" {
		env["CCMORPH_INBOUND"] = mustJSON(map[string]any{"sha256": hashHex(token), "key": key})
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
// paths out of Main differ only here — its options, the model route its env
// carries (and any entry only that route sets), the readiness wait for a
// process that must answer first (the translator), the probe and failure
// wording of the shim's own wait, the two log lines an operator reads, and the
// extra processes the supervisor keeps. The order they run in belongs to
// launchShim alone.
type shimLaunch struct {
	opts       shim.Options
	route      map[string]any
	extras     map[string]string
	key        string
	shutdown   func(int)
	shim       *atomic.Pointer[proc]
	before     func()
	probe      func() bool
	fail       func(p *proc, exited bool)
	interposed string
	serving    string
	watched    []supervised
}

// launchShim is the ritual both paths out of Main run (#480): callers arm
// watchSignals before allocating temp state or children; launchShim runs the
// route's earlier wait (the translator's), releases the held port, starts the
// shim with the environment this route builds, waits for it with the route's
// probe and failure wording, prints the contract, logs the route's two lines,
// and supervises the shim plus the route's other processes. It never returns:
// supervise ends the loop only through a child's exit or the shutdown it calls.
func launchShim(a *cliArgs, l shimLaunch) {
	if l.before != nil {
		l.before()
	}
	a.releasePort()
	p, err := startShimFn(l.opts, shimEnv(l.route, l.extras, a.token, l.key))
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
func (run *adapterRun) frontDirectly(a *cliArgs, upstream, key, routeIdentity string, usable []Row,
	extras map[string]string, randomDeviceID bool, modelMap map[string]any) int {
	port := 0
	if a.port != nil {
		port = *a.port
	} else {
		var err error
		if port, err = freePortFn(); err != nil {
			run.die("no free port: %v", err)
		}
	}
	// No translator here, so the shim owns transport retries; behind the
	// translator its request_retry does, and a second layer would multiply attempts.
	if modelMap == nil {
		modelMap = map[string]any{}
	}
	var shimProc atomic.Pointer[proc]
	shutdown := func(status int) {
		stopProcesses(shimProc.Load())
		run.exit(status)
	}
	defer watchSignals(shutdown)()
	launchShim(a, shimLaunch{
		opts: shim.Options{Port: port, Target: upstream, PreserveIDs: true, RetryTransport: true,
			RandomDeviceID: randomDeviceID, Budget: a.budget},
		route: map[string]any{
			"profile": a.profile, "identity": routeIdentity, "upstream": upstream,
			"models_url": ctxwindow.APIURL(upstream, "/v1/models"), "models": modelNames(usable),
			"model_map": modelMap, "timeout": int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key)},
		extras:   extras,
		key:      key,
		shutdown: shutdown,
		shim:     &shimProc,
		// The probe is bodiless and carries no credential, and asks only whether
		// our shim answers — a gateway with no model list is ready too.
		probe:      func() bool { return answeredFn(port) },
		fail:       func(*proc, bool) { logf("shim did not serve on :%d", port) },
		interposed: "shim interposed (Anthropic model ids; readable gateway errors)",
		serving:    fmt.Sprintf("serving profile %s on :%d -> %s (no translator)", a.profile, port, upstream),
	})
	return 0 // launchShim never returns: the loop ends only through shutdown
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
	return paths.AtomicWrite(paths.WriteIn{Path: activeRowsFile(conf), Temp: ".rows-", Data: data, Mode: 0o600})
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
			if byModel[r.Model].canReplaceWorking() {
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

func processBudget() (*budget.TicketBudget, error) {
	return budget.ParseTicketBudget(os.LookupEnv)
}

func guardedLaunch() bool {
	budget, _ := processBudget()
	return budget != nil
}

// Main runs the adapter, executes registered cleanups before returning, and
// returns its exit status.
func Main(argv []string) int {
	run := &adapterRun{exitCh: make(chan int, 1)}
	defer run.runCleanups()
	type result struct {
		code     int
		panicked bool
		val      any
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil {
				r.panicked = true
				r.val = p
				done <- r
			}
		}()
		r.code = run.runMain(argv)
		done <- r
	}()
	select {
	case r := <-done:
		if r.panicked {
			panic(r.val)
		}
		return r.code
	case code := <-run.exitCh:
		return code
	}
}

func (run *adapterRun) runMain(argv []string) int {
	a, code := parseArgs(argv)
	if a == nil {
		return code
	}
	budget, err := processBudget()
	if err != nil {
		fmt.Printf("EXIT=%v\n", err)
		return 1
	}
	a.budget = budget
	if budget != nil && (!a.auto || a.printConfig || a.ensureConfig != "") {
		fmt.Println("EXIT=a guarded adapter requires a private automatic launch; reconcile the allowance and resume to change models or routes")
		return 1
	}

	run.prepareEndpoint(a)
	detachAdapterStdin()

	ctx, stopSignals := signal.NotifyContext(context.Background(), pidstate.TermSignals()...)
	defer stopSignals()
	if a.ensureConfig != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, selectTimeout)
		defer cancel()
	}
	env := profileEnvFn(run, ctx, a.profile)
	run.checkEnsureContext(ctx)
	if a.ensureConfig == "" {
		stopSignals()
	}
	spec, err := prepareRouteSpec(a.profile, a.model, env, activeProfileDirs(), a.budget, a.ensureConfig == "")
	if err != nil {
		var ref *RefusalError
		if errors.As(err, &ref) {
			fmt.Printf("EXIT=%s\n", ref.Message)
			return 1
		}
		run.die("%v", err)
	}
	required := spec.required
	if a.ensureConfig != "" {
		return run.ensureConfig(ctx, a, required, spec.upstream, spec.key, spec.routeIdentity, spec.cacheFile, spec.upstreamProxy, spec.extras)
	}
	return run.classifyAndServe(a, spec, env)
}

func (run *adapterRun) prepareEndpoint(a *cliArgs) {
	// The long-lived endpoint form (--port with --inbound-token-file, for a
	// non-Claude client such as Hermes) validates everything up front, before the
	// stdin detach, the profile lookup or any serving: a launch caller aborts on
	// a dead port, and a service caller must never start half-configured. The
	// credential is judged before the port: its checks are purely local.
	a.reserved = -1
	if a.tokenFile != nil {
		a.token = run.readInboundToken(*a.tokenFile)
	} else if a.inboundToken {
		a.token = newToken()
	}
	if a.port != nil {
		if *a.port < 1024 || *a.port > 65535 {
			run.die("--port %d: must be 1024-65535", *a.port)
		}
		fd, err := reservePort(*a.port)
		if err != nil {
			run.die("--port %d: is in use", *a.port)
		}
		a.reserved = fd
	}
}

func detachAdapterStdin() {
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
}

func (run *adapterRun) classifyAndServe(a *cliArgs, spec routeSpec, env map[string]string) int {
	modelMap, required, key, upstream, upstreamProxy := spec.modelMap, spec.required, spec.key, spec.upstream, spec.upstreamProxy
	extras, routeIdentity, cacheFile := spec.extras, spec.routeIdentity, spec.cacheFile
	// A launch is bounded end to end: it must fail fast rather than sit through a
	// lock wait plus probes on top of Claude Code's own launch timeout. The
	// launcher always passes --auto and adds --model only for a picked model, so
	// both forms arm it; neither flag keeps the old, unbounded diagnostic sweep.
	stop := func() {}
	if required != "" || a.auto {
		stop = run.abortAfter(selectTimeout, fmt.Sprintf("classifying %s on %s exceeded %ds",
			shim.PyRepr(required), profile.RedactURL(upstream), int(selectTimeout.Seconds())))
	}
	var fallback error
	ctx := withProbeVia(context.Background(), netroute.Parse(upstreamProxy))
	rows, err := classifyContext(ctx, upstream, key, cacheFile, required, a.auto, nil, &fallback)
	stop()
	var fatal classifyFatalError
	if errors.As(err, &fatal) {
		run.die("%s", fatal.msg)
	}
	// The --print-config contract (GH-592): --print-config is how a person
	// confirms masking without a live session (#47, #65, #139, #164), so a
	// failed compatibility probe -- the profile's upstream proxy not
	// listening, the endpoint unreachable -- never preempts the print. The
	// probe still takes the profile's proxy exactly as a launch's does (#580);
	// only the consequence differs: the redacted config is printed from the
	// classification cache, empty or not, the failure is named on stderr, and
	// the exit is 0. A failed inventory that fell back to a cache of settled
	// unusable rows is the same failure arriving with no error, so its cause
	// is read from fallback and treated identically. Every launch still
	// fails on the error below, and a reachable endpoint where nothing is
	// usable still refuses.
	probeErr, fellBack := err, false
	if probeErr == nil && fallback != nil {
		probeErr, fellBack = fallback, true
	}
	if probeErr != nil && a.printConfig {
		if !fellBack { // a fallback already holds the cache's rows, fresh probes included
			rows = cachedRows(upstream, cacheFile)
		}
		logf("--print-config: compatibility probes failed (%v); printing the redacted config with %d cached model(s) instead", probeErr, len(rows))
		a.probeFailed = true
		err = nil
	}
	if err != nil {
		if a.auto {
			var refusal messageRefusal
			if required != "" && errors.As(err, &refusal) {
				logf("%v", refusal)
			}
			var ref *RefusalError
			if errors.As(classifyRefusal(a.profile, required, a.budget, err), &ref) {
				fmt.Printf("EXIT=%s\n", ref.Message)
				return 1
			}
		} else if a.budget != nil {
			fmt.Printf("EXIT=%v\n", err)
			return 1
		}
		run.die("%v", err)
	}
	return run.serve(a, rows, required, upstream, key, routeIdentity, upstreamProxy, extras, env, modelMap)
}

func (run *adapterRun) ensureConfig(ctx context.Context, a *cliArgs, required, upstream, key, routeIdentity, cacheFile, upstreamProxy string,
	extras map[string]string) int {
	if a.ensureIdentity != routeIdentity {
		run.die("profile endpoint or credentials changed; resume the session to use the new route")
	}
	st, err := os.Lstat(a.ensureConfig)
	if required == "" || a.ensurePort == 0 || err != nil || !st.Mode().IsRegular() {
		run.die("invalid live model routing request")
	}
	conf := a.ensureConfig
	ctx = withProbeVia(ctx, netroute.Parse(upstreamProxy))
	_, advertised, err := inventoryListing(ctx, upstream, key, nil)
	run.checkEnsureContext(ctx)
	if err != nil {
		run.die("%v", err)
	}
	if !slices.Contains(advertised, required) {
		run.die("model %s is not advertised by this gateway", shim.PyRepr(required))
	}
	rows, err := classifyContext(ctx, upstream, key, cacheFile, required, true, nil, nil)
	run.checkEnsureContext(ctx)
	if err != nil {
		run.die("%v", err)
	}
	previous, err := os.ReadFile(conf)
	if err != nil {
		run.die("%v", err)
	}
	prevActive, activeErr := os.ReadFile(activeRowsFile(conf))
	rows = mergeActiveRows(rows, parseActiveRows(prevActive), required)
	rendered := render(rows, key, a.ensurePort, upstream, upstreamProxy, environWith(extras))
	replace := func(data []byte) error {
		return paths.AtomicWrite(paths.WriteIn{Path: conf, Temp: ".route-", Data: data, Mode: 0o600})
	}
	// Any failure or timeout from here restores the previous config and active
	// rows sidecar so no exit leaves the running translator on the new config.
	// A sidecar that was absent is removed; one that could not be read is left
	// alone.
	restore := func() {
		replace(previous)
		switch {
		case activeErr == nil:
			paths.AtomicWrite(paths.WriteIn{Path: activeRowsFile(conf), Temp: ".rows-", Data: prevActive, Mode: 0o600})
		case errors.Is(activeErr, os.ErrNotExist):
			os.Remove(activeRowsFile(conf))
		}
	}
	run.checkEnsureContext(ctx)
	run.atExit(restore)
	if err := replace([]byte(rendered)); err != nil {
		run.die("%v", err)
	}
	if err := writeActiveRows(conf, rows); err != nil {
		run.die("cannot write the translator's active row list: %v", err)
	}
	err = waitActiveTranslatorModel(ctx, a.ensurePort, key, required)
	run.checkEnsureContext(ctx)
	if err != nil {
		run.die("%v", err)
	}
	run.discardLastCleanup()
	return 0
}

func (run *adapterRun) checkEnsureContext(ctx context.Context) {
	switch ctx.Err() {
	case context.Canceled:
		run.exit(0)
	case context.DeadlineExceeded:
		run.die("selected model routing timed out")
	}
}

func waitActiveTranslatorModel(ctx context.Context, port int, key, required string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	notActive := errors.New("translator has not activated the selected model")
	for {
		_, ids, err := inventoryListing(ctx, base, key, loopback)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return notActive
			}
			return err
		}
		if slices.Contains(ids, required) {
			return nil
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return notActive
		case <-timer.C:
		}
	}
}

func (run *adapterRun) serve(a *cliArgs, rows []Row, required, upstream, key, routeIdentity, upstreamProxy string,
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
		run.die("no usable models on this endpoint; refusing to start")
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
	// Native is a hard fast path: do not start the translator or create temp state
	// when every usable row is plain Anthropic.
	if a.auto && native && !a.printConfig {
		return frontDirectlyFn(run, a, upstream, key, routeIdentity, usable, extras, randomDeviceID, modelMap)
	}
	if !a.printConfig && strings.TrimSpace(os.Getenv("CCMORPH_TRANSLATOR")) == "" {
		return run.serveInProcess(a, inProcessSpec{
			rows:           rows,
			usable:         usable,
			recyclesIDs:    recyclesIDs,
			upstream:       upstream,
			key:            key,
			routeIdentity:  routeIdentity,
			upstreamProxy:  upstreamProxy,
			extras:         extras,
			env:            env,
			modelMap:       modelMap,
			randomDeviceID: randomDeviceID,
		})
	}

	return run.serveExternalTranslator(a, inProcessSpec{
		rows: rows, usable: usable, recyclesIDs: recyclesIDs,
		upstream: upstream, key: key, routeIdentity: routeIdentity, upstreamProxy: upstreamProxy,
		extras: extras, env: env, modelMap: modelMap, randomDeviceID: randomDeviceID,
	})
}

func (run *adapterRun) serveExternalTranslator(a *cliArgs, spec inProcessSpec) int {
	var (
		startupMu    sync.Mutex
		shuttingDown bool
		child        *proc
		shimProc     atomic.Pointer[proc]
		stop         sync.Once
	)
	// Shutdown must not exit until startup either publishes the child or
	// observes that shutdown won and skips creating state and processes.
	shutdown := func(status int) {
		stop.Do(func() {
			startupMu.Lock()
			shuttingDown = true
			startupMu.Unlock()
			stopProcesses(shimProc.Load(), child)
		})
		run.exit(status)
	}
	defer watchSignals(shutdown)()

	var conf, logPath string
	var port int
	rc := func() int {
		startupMu.Lock()
		defer startupMu.Unlock()
		if shuttingDown {
			return 0
		}
		state := run.externalTranslatorState()
		var err error
		port, err = freePortFn()
		if err != nil {
			run.die("no free port: %v", err)
		}
		conf = filepath.Join(state, "config.json")
		if rc, done := run.writeExternalTranslatorConfig(a, spec, state, conf, port); done {
			return rc
		}
		child, logPath = run.startExternalTranslator(conf, state, a.budget != nil)
		return 0
	}()
	if child == nil {
		return rc
	}
	var err error

	shimPort := 0
	if a.port != nil {
		shimPort = *a.port
	} else if shimPort, err = freePortFn(); err != nil {
		logf("no free port: %v", err)
		shutdown(1)
	}
	why := []string{"prepare models selected mid-session"}
	if spec.recyclesIDs {
		why = append(why, "upstream recycles tool_use ids")
	}
	ready := translatorReadiness{key: spec.key, logPath: logPath}
	launchShim(a, shimLaunch{
		opts: shim.Options{Port: shimPort, Target: "http://127.0.0.1:" + strconv.Itoa(port),
			PreserveIDs: !spec.recyclesIDs, RandomDeviceID: spec.randomDeviceID, Guarded: a.budget != nil},
		route: map[string]any{
			"adapter": selfPath(), "adapter_args": []string{"adapter"}, "guarded": a.budget != nil,
			"profile": a.profile, "config": conf, "port": port, "identity": spec.routeIdentity, "upstream": spec.upstream,
			"models": modelNames(spec.usable), "model_map": spec.modelMap, "timeout": int(selectTimeout.Seconds()),
			"key_sha256": hashHex(spec.key)},
		extras:   spec.extras,
		key:      spec.key,
		shutdown: shutdown,
		shim:     &shimProc,
		before: func() {
			waitReady(a, shutdown, child, ready.probe(port, ""), func(exited bool) {
				ready.failure("translator", port)(child, exited)
			})
		},
		probe:      ready.probe(shimPort, a.token),
		fail:       ready.failure("shim", shimPort),
		interposed: "shim interposed (" + strings.Join(why, "; ") + ")",
		serving:    fmt.Sprintf("serving %d model(s) for profile %s on :%d (translator :%d)", len(spec.usable), a.profile, shimPort, port),
		watched:    []supervised{{child, "translator"}},
	})
	return 0 // launchShim never returns: the loop ends only through shutdown
}

func (run *adapterRun) writeExternalTranslatorConfig(a *cliArgs, spec inProcessSpec, state, conf string, port int) (int, bool) {
	syscall.Umask(0o077)
	renderBase, renderProxy := spec.upstream, spec.upstreamProxy
	if a.budget != nil {
		var err error
		renderBase, err = run.startPaidForwarder(spec.upstream, spec.upstreamProxy, spec.key, spec.env, a.budget)
		if err != nil {
			_ = os.RemoveAll(state)
			fmt.Println("EXIT=cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs")
			return 1, true
		}
		renderProxy = ""
	}
	cfg := renderConfig(spec.rows, spec.key, port, renderBase, renderProxy, environWith(spec.extras))
	if a.printConfig {
		fmt.Print(marshalConfig(redactConfig(cfg)))
		return 0, true
	}
	if err := os.WriteFile(conf, []byte(marshalConfig(cfg)), 0o600); err != nil {
		run.die("%v", err)
	}
	os.Chmod(conf, 0o600)
	if err := writeActiveRows(conf, spec.rows); err != nil {
		os.Remove(conf)
		run.die("cannot write the translator's active row list: %v", err)
	}
	return 0, false
}

type translatorReadiness struct {
	key, logPath string
}

// failure words this route's readiness failures — the exit code, the log
// file — where the direct route has neither to name; exited tells a child
// that died from a deadline that passed.
func (ready translatorReadiness) failure(what string, port int) func(p *proc, exited bool) {
	return func(p *proc, exited bool) {
		if exited {
			logf("%s exited %d; see %s", what, p.code(), ready.logPath)
		} else {
			logf("%s did not serve on :%d within %ds; see %s", what, port, int(readyTimeout.Seconds()), ready.logPath)
		}
	}
}

// probe asks an endpoint with the credential it will serve: the
// translator the profile's key, the shim the token the client holds (the key
// when none was minted).
func (ready translatorReadiness) probe(port int, auth string) func() bool {
	if auth == "" {
		auth = ready.key
	}
	return func() bool { return servingFn(port, auth) }
}

func (run *adapterRun) externalTranslatorState() string {
	tmpRoot := os.Getenv("TMPDIR")
	if tmpRoot == "" {
		tmpRoot = "/tmp"
	}
	state, err := os.MkdirTemp(tmpRoot, fmt.Sprintf("ccmorph-adapter-%d-", os.Getuid()))
	if err != nil {
		run.die("cannot create state directory: %v", err)
	}
	os.Chmod(state, 0o700)
	run.atExit(func() { os.RemoveAll(state) })
	return state
}

func (run *adapterRun) startExternalTranslator(conf, state string, guarded bool) (*proc, string) {
	translator, translatorArgs := translatorCommand(conf)
	if !executable(translator) {
		os.Remove(conf)
		run.die("translator not found or not executable: %s", translator)
	}

	logPath := filepath.Join(state, "translator.log")
	logfile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		run.die("%v", err)
	}
	run.atExit(func() { logfile.Close() })
	// stdin is /dev/null deliberately: the translator is an HTTP server that never
	// reads stdin, and it must not inherit (and thus hold open) the controlling
	// terminal, which would steal keystrokes from Claude Code's TUI.
	cmd := exec.Command(translator, translatorArgs...)
	if guarded {
		cmd.Env = budget.WithoutTicketBudget(os.Environ())
	}
	cmd.Stdout, cmd.Stderr = logfile, logfile
	child, err := start(cmd)
	if err != nil {
		run.die("cannot start translator %s: %v", translator, err)
	}
	tether(selfPath(), child, state)
	return child, logPath
}
