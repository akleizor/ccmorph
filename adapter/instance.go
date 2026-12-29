package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/quirks"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/translator"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// RefusalError carries an actionable launch refusal worded by the adapter
// itself, so callers print it verbatim without appending a generic route guess.
type RefusalError struct {
	Message string
	Refused bool
}

func (e *RefusalError) Error() string { return e.Message }

// InstanceOptions configures an in-process gateway route (shim + optional
// in-process translator) managed inside a single daemon process.
type InstanceOptions struct {
	Profile     string
	Model       string
	StateDir    string
	ProfileDirs string
	Port        int
	Token       string
	Budget      *budget.TicketBudget
	Logf        func(format string, args ...any)
}

// Instance is one running in-process gateway route: an in-process shim
// fronting either the native upstream or an in-process translator.Handler,
// with zero child translator/tether processes and zero temp config files on
// disk.
type Instance struct {
	Profile string
	Port    int

	mu            sync.Mutex
	ensureMu      sync.Mutex
	closed        atomic.Bool
	rows          []Row
	upstream      string
	key           string
	upstreamProxy string
	cacheFile     string
	extras        map[string]string
	logf          func(format string, args ...any)

	shimProc        *proc
	translation     instanceTranslator
	shutdownTimeout time.Duration
}

type instanceTranslator struct {
	prober      *prober
	renderBase  string
	renderProxy string
	handler     *translator.Handler
	server      *http.Server
	serveDone   chan struct{}
	listener    net.Listener
	port        int
	paidStop    func()
	lifeCtx     context.Context
	lifeCancel  context.CancelFunc
}

func newInstanceTranslator(p *prober, base, proxy string) instanceTranslator {
	ctx, cancel := context.WithCancel(context.Background())
	return instanceTranslator{prober: p, renderBase: base, renderProxy: proxy, lifeCtx: ctx, lifeCancel: cancel}
}

func newRouteMap(profileName, routeIdentity, upstream, key string, usable []Row, modelMap map[string]any, native, guarded bool) map[string]any {
	route := map[string]any{
		"profile":    profileName,
		"identity":   routeIdentity,
		"upstream":   upstream,
		"models":     modelNames(usable),
		"model_map":  modelMap,
		"timeout":    int(selectTimeout.Seconds()),
		"key_sha256": hashHex(key),
	}
	if native {
		route["models_url"] = ctxwindow.APIURL(upstream, "/v1/models")
	} else {
		route["guarded"] = guarded
	}
	return route
}

const defaultInstanceShutdownTimeout = 5 * time.Second

func shutdownServer(srv *http.Server, timeout time.Duration) {
	if srv == nil {
		return
	}
	if timeout <= 0 {
		timeout = defaultInstanceShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

func (inst *Instance) bringUpTranslator(env map[string]string, budget *budget.TicketBudget) error {
	inst.mu.Lock()
	err := inst.startTranslatorLocked(env, budget)
	inst.mu.Unlock()
	if err != nil {
		inst.Close()
	}
	return err
}

func (inst *Instance) startTranslatorLocked(env map[string]string, budget *budget.TicketBudget) error {
	if inst.closed.Load() {
		return errors.New("adapter instance closed during startup")
	}
	if budget != nil {
		base, stop, err := startPaidForwarderOwned(inst.upstream, inst.upstreamProxy, inst.key, env, budget)
		if err != nil {
			return &RefusalError{
				Message: "cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs",
				Refused: true,
			}
		}
		inst.translation.renderBase, inst.translation.renderProxy, inst.translation.paidStop = base, "", stop
	}
	trLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("translator listen: %w", err)
	}
	inst.translation.listener = trLn
	inst.translation.port = trLn.Addr().(*net.TCPAddr).Port
	cfg := renderConfig(inst.rows, inst.key, inst.translation.port, inst.translation.renderBase, inst.translation.renderProxy, environWith(inst.extras))
	tr, err := translator.NewHandler(cfg)
	if err != nil {
		return fmt.Errorf("translator init: %w", err)
	}
	inst.translation.handler = tr
	trSrv := &http.Server{Handler: tr, ReadHeaderTimeout: 10 * time.Second}
	inst.translation.server = trSrv
	done := make(chan struct{})
	inst.translation.serveDone = done
	go func() {
		err := func() error {
			defer close(done)
			return trSrv.Serve(trLn)
		}()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			if inst.logf != nil {
				inst.logf("translator serve failed for profile %s: %v", inst.Profile, err)
			}
			inst.Close()
		}
	}()
	return nil
}

func (p *prober) classifyInProcess(ctx context.Context, upstream, key, cacheFile, required, proxy string, timeout time.Duration) ([]Row, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return p.classifyInProcessContext(ctx, upstream, key, cacheFile, required, proxy, nil)
}

func (p *prober) classifyInProcessContext(ctx context.Context, upstream, key, cacheFile, required, proxy string, listing []any) ([]Row, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = withProbeVia(ctx, netroute.Parse(proxy))
	var fallback error
	return p.classifyContext(ctx, upstream, key, cacheFile, required, true, listing, &fallback)
}

func classifyRefusal(profileName, required string, budget *budget.TicketBudget, err error) error {
	var refused refusingStatus
	if errors.As(err, &refused) {
		if refused.code == 401 || refused.code == 403 {
			return &RefusalError{
				Message: fmt.Sprintf("the endpoint rejected the API key (HTTP %d); replace it: ccmorph config %s",
					refused.code, profileName),
				Refused: true,
			}
		}
		if required == "" {
			switch refused.code {
			case 404:
				return &RefusalError{
					Message: fmt.Sprintf("the endpoint offers no model list (HTTP 404) and no model is set; set a model with ccmorph set %s model <model-id> and retry (the compatibility check may incur a small charge)",
						profileName),
					Refused: true,
				}
			default:
				return &RefusalError{
					Message: fmt.Sprintf("the endpoint answered HTTP %d when asked for its model list; check the endpoint, or change it: ccmorph config %s",
						refused.code, profileName),
					Refused: true,
				}
			}
		}
	}
	var refusal messageRefusal
	if required != "" && errors.As(err, &refusal) {
		repair := "retry, or check the route: ccmorph doctor " + profileName
		switch refusal.status {
		case 402:
			repair = "top up the provider account, then retry; or change the route: ccmorph config " + profileName
		case 429:
			repair = "wait for the provider's rate limit to reset, then retry; or change the route: ccmorph config " + profileName
		}
		return &RefusalError{
			Message: fmt.Sprintf("%v; %s", refusal, repair),
			Refused: true,
		}
	}
	if budget != nil {
		return &RefusalError{Message: err.Error(), Refused: true}
	}
	return err
}

func envLinesToMap(lines []string) map[string]string {
	env := make(map[string]string, len(lines))
	for _, line := range lines {
		if k, v, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "="); ok {
			env[k] = v
		}
	}
	return env
}

type routeSpec struct {
	modelMap      map[string]any
	required      string
	key           string
	upstream      string
	upstreamProxy string
	extras        map[string]string
	routeIdentity string
	cacheFile     string
}

func prepareRouteSpec(profileName, model string, env map[string]string, pdirs string, budget *budget.TicketBudget, mapModel bool) (routeSpec, error) {
	modelMap := map[string]any{}
	if raw := env["CCMORPH_MODEL_MAP"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &modelMap); err != nil {
			return routeSpec{}, fmt.Errorf("profile %s: CCMORPH_MODEL_MAP is not a JSON object: %w", profileName, err)
		}
	}
	required := modelid.TrimWindowMarker(strings.TrimSpace(model))
	if model != "" && mapModel {
		required = LaunchModel(model, modelMap)
	}
	key := env["ANTHROPIC_API_KEY"]
	if key == "" {
		return routeSpec{}, fmt.Errorf("profile %s has no key", profileName)
	}
	upstream := strings.TrimRight(env["ANTHROPIC_BASE_URL"], "/")
	if upstream == "" {
		return routeSpec{}, fmt.Errorf("profile %s has no base_url to front", profileName)
	}
	upstreamProxy := strings.TrimSpace(env["CCMORPH_UPSTREAM_PROXY"])
	extras := adapterExtras(env)
	return routeSpec{
		modelMap:      modelMap,
		required:      required,
		key:           key,
		upstream:      upstream,
		upstreamProxy: upstreamProxy,
		extras:        extras,
		routeIdentity: hashHex("[" + q(upstream) + ", " + q(key) + "]"),
		cacheFile:     cachePath(pdirs, upstream),
	}, nil
}

// StartInstance classifies opts.Profile and starts its shim (and in-process
// translator when translation is needed) inside the current process.
func StartInstance(ctx context.Context, opts InstanceOptions) (*Instance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return startInstance(ctx, opts, defaultProber())
}

// startInstance classifies on the given prober: StartInstance hands in the
// real probes; a test hands in one standing a gateway in their place, and the
// same prober stays on the Instance for ensureModel.
func startInstance(ctx context.Context, opts InstanceOptions, p *prober) (*Instance, error) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = paths.ProfileRoot()
	}
	pdirs := opts.ProfileDirs
	if pdirs == "" {
		pdirs = filepath.Join(stateDir, "profiles")
	}

	_, envLines, err := util.ProfileEnv(stateDir, pdirs, opts.Profile, func(string) {})
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", opts.Profile, err)
	}
	env := envLinesToMap(envLines)

	spec, err := prepareRouteSpec(opts.Profile, opts.Model, env, pdirs, opts.Budget, true)
	if err != nil {
		return nil, err
	}
	modelMap, required, key, upstream, upstreamProxy := spec.modelMap, spec.required, spec.key, spec.upstream, spec.upstreamProxy
	extras, routeIdentity, cacheFile := spec.extras, spec.routeIdentity, spec.cacheFile

	rows, err := p.classifyInProcess(ctx, upstream, key, cacheFile, required, upstreamProxy, selectTimeout)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, classifyRefusal(opts.Profile, required, opts.Budget, err)
	}

	usable, native, recyclesIDs := usableNative(rows)
	if len(usable) == 0 {
		return nil, noUsableModels(opts.Profile, required, opts.Budget != nil)
	}

	randomDeviceID := env["CCMORPH_RANDOM_DEVICE_ID"] == "1"
	inst := &Instance{
		Profile:       opts.Profile,
		rows:          rows,
		upstream:      upstream,
		key:           key,
		upstreamProxy: upstreamProxy,
		translation:   newInstanceTranslator(p, upstream, upstreamProxy),
		cacheFile:     cacheFile,
		extras:        extras,
		logf:          opts.Logf,
	}

	var shimOpts shim.Options
	if native {
		shimOpts = shim.Options{
			Port:           opts.Port,
			Target:         upstream,
			PreserveIDs:    true,
			RetryTransport: true,
			RandomDeviceID: randomDeviceID,
			Budget:         opts.Budget,
		}
	} else {
		if err := inst.bringUpTranslator(env, opts.Budget); err != nil {
			return nil, err
		}
		shimOpts = shim.Options{
			Port:           opts.Port,
			Target:         "http://127.0.0.1:" + strconv.Itoa(inst.translation.port),
			PreserveIDs:    !recyclesIDs,
			RandomDeviceID: randomDeviceID,
			Guarded:        opts.Budget != nil,
			EnsureModel:    inst.ensureModel,
		}
	}
	route := newRouteMap(opts.Profile, routeIdentity, upstream, key, usable, modelMap, native, opts.Budget != nil)

	senv := shimEnv(route, extras, opts.Token, key)

	if err := inst.startInstanceShim(shimOpts, senv); err != nil {
		inst.Close()
		return nil, err
	}

	if native {
		opts.Logf("serving profile %s on :%d -> %s (in-process, no translator)", opts.Profile, inst.Port, upstream)
	} else {
		opts.Logf("serving %d model(s) for profile %s on :%d (in-process translator :%d)", len(usable), opts.Profile, inst.Port, inst.translation.port)
	}
	return inst, nil
}

func noUsableModels(profileName, required string, guarded bool) error {
	if guarded {
		return &RefusalError{
			Message: "no model has a known dialect; choose a model with declared endpoints or relaunch without the budget knobs",
			Refused: true,
		}
	}
	if required == "" {
		return &RefusalError{Message: util.NoModelReason(profileName), Refused: true}
	}
	return errors.New("no usable models on this endpoint; refusing to start")
}

func (inst *Instance) startInstanceShim(shimOpts shim.Options, senv map[string]string) error {
	getenv := shimGetenv(senv)
	h, err := quirks.FromGetenv(getenv)
	if err != nil {
		return err
	}
	srv, ln, err := shim.Listen(h, shimOpts, getenv)
	if err != nil {
		return err
	}
	shim.MoveFlatRowsAsync()
	inst.Port = ln.Addr().(*net.TCPAddr).Port
	p := serveShim(srv, ln, func() time.Duration {
		inst.mu.Lock()
		defer inst.mu.Unlock()
		if inst.shutdownTimeout > 0 {
			return inst.shutdownTimeout
		}
		return defaultInstanceShutdownTimeout
	}, func(err error) { inst.logf("shim serve failed for profile %s: %v", inst.Profile, err) })
	inst.mu.Lock()
	inst.shimProc = p
	alreadyClosed := inst.closed.Load()
	inst.mu.Unlock()
	if alreadyClosed {
		stopProcesses(p)
		return errors.New("adapter instance closed during startup")
	}
	return nil
}

// ensureModel classifies a newly requested model mid-session and atomically
// updates the in-process translator without spawning any subprocess or writing
// a config file to disk. Network I/O runs outside inst.mu so Close can cancel
// the probe before joining it.
func (inst *Instance) ensureModel(ctx context.Context, model string) error {
	ctx, cancel := context.WithTimeout(ctx, selectTimeout)
	defer cancel()
	model = modelid.TrimWindowMarker(strings.TrimSpace(model))
	if model == "" {
		return errors.New("empty model id")
	}
	inst.ensureMu.Lock()
	defer inst.ensureMu.Unlock()

	if inst.closed.Load() {
		return errors.New("adapter instance closed")
	}
	inst.mu.Lock()
	tr := inst.translation.handler
	upstream, key, proxy, cacheFile := inst.upstream, inst.key, inst.upstreamProxy, inst.cacheFile
	p := inst.translation.prober
	inst.mu.Unlock()
	if tr == nil {
		return errors.New("adapter instance closed")
	}

	stop := context.AfterFunc(inst.translation.lifeCtx, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = withProbeVia(ctx, netroute.Parse(proxy))
	listing, advertised, err := p.inventory(ctx, upstream, key, nil)
	if err != nil {
		return err
	}
	if !slices.Contains(advertised, model) {
		return fmt.Errorf("model %s is not advertised by this gateway", shim.PyRepr(model))
	}

	rows, err := p.classifyInProcessContext(ctx, upstream, key, cacheFile, model, proxy, listing)
	if err != nil {
		return err
	}

	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.closed.Load() || inst.translation.handler == nil {
		return errors.New("adapter instance closed")
	}
	merged := mergeActiveRows(rows, inst.rows, model)
	cfg := renderConfig(merged, inst.key, inst.translation.port, inst.translation.renderBase, inst.translation.renderProxy, environWith(inst.extras))
	if err := inst.translation.handler.Update(cfg); err != nil {
		return err
	}
	inst.rows = merged
	return nil
}

// Alive reports whether the instance's shim is still running.
func (inst *Instance) Alive() bool {
	if inst == nil || inst.closed.Load() {
		return false
	}
	inst.mu.Lock()
	p := inst.shimProc
	inst.mu.Unlock()
	return p == nil || !p.exited()
}

// Close shuts down the in-process shim, translator, and any paid forwarder.
func (inst *Instance) Close() {
	if inst == nil {
		return
	}
	closeResources := inst.closed.CompareAndSwap(false, true)
	if inst.translation.lifeCancel != nil {
		inst.translation.lifeCancel()
	}
	inst.ensureMu.Lock()
	inst.ensureMu.Unlock()
	if !closeResources {
		return
	}
	inst.mu.Lock()
	p := inst.shimProc
	trSrv := inst.translation.server
	serveDone := inst.translation.serveDone
	timeout := inst.shutdownTimeout
	trLn := inst.translation.listener
	tr := inst.translation.handler
	paidStop := inst.translation.paidStop
	inst.mu.Unlock()

	if p != nil {
		stopProcesses(p)
	}
	if trSrv != nil {
		shutdownServer(trSrv, timeout)
	}
	if trLn != nil {
		_ = trLn.Close()
	}
	if serveDone != nil {
		<-serveDone
	}
	if tr != nil {
		tr.Close()
	}
	if paidStop != nil {
		paidStop()
	}
}

type inProcessSpec struct {
	rows           []Row
	usable         []Row
	recyclesIDs    bool
	upstream       string
	key            string
	routeIdentity  string
	upstreamProxy  string
	extras         map[string]string
	env            map[string]string
	modelMap       map[string]any
	randomDeviceID bool
}

// serveInProcess runs the standalone `ccmorph-core adapter <profile>` translated
// path with both the translator and the shim in-process: zero child translator,
// zero tether, and zero config file on disk.
func (run *adapterRun) serveInProcess(a *cliArgs, spec inProcessSpec) int {
	inst := &Instance{
		Profile:       a.profile,
		rows:          spec.rows,
		upstream:      spec.upstream,
		key:           spec.key,
		upstreamProxy: spec.upstreamProxy,
		translation:   newInstanceTranslator(defaultProber(), spec.upstream, spec.upstreamProxy),
		cacheFile:     cachePath(activeProfileDirs(), spec.upstream),
		extras:        spec.extras,
		logf:          logf,
	}
	var shimProc atomic.Pointer[proc]
	shutdown := run.shutdown(func() {
		stopProcesses(shimProc.Load())
		inst.Close()
	})
	if run.signalContext().Err() != nil {
		shutdown(0)
	}

	if err := inst.bringUpTranslator(spec.env, a.budget); err != nil {
		var refusal *RefusalError
		if errors.As(err, &refusal) {
			fmt.Println("EXIT=" + refusal.Message)
			return 1
		}
		run.die("%v", err)
	}

	var err error
	shimPort := 0
	if a.port != nil {
		shimPort = *a.port
	} else if shimPort, err = freePortFn(); err != nil {
		inst.Close()
		run.die("no free port: %v", err)
	}
	why := []string{"prepare models selected mid-session"}
	if spec.recyclesIDs {
		why = append(why, "upstream recycles tool_use ids")
	}
	probeAuth := a.token
	if probeAuth == "" {
		probeAuth = spec.key
	}
	run.launchShim(a, shimLaunch{
		opts: shim.Options{
			Port:           shimPort,
			Target:         "http://127.0.0.1:" + strconv.Itoa(inst.translation.port),
			PreserveIDs:    !spec.recyclesIDs,
			RandomDeviceID: spec.randomDeviceID,
			Guarded:        a.budget != nil,
			EnsureModel:    inst.ensureModel,
		},
		route:      newRouteMap(a.profile, spec.routeIdentity, spec.upstream, spec.key, spec.usable, spec.modelMap, false, a.budget != nil),
		extras:     spec.extras,
		key:        spec.key,
		shutdown:   shutdown,
		shim:       &shimProc,
		probe:      func() bool { return servingFn(shimPort, probeAuth) },
		fail:       func(*proc, bool) { logf("shim did not serve on :%d", shimPort) },
		interposed: "shim interposed (" + strings.Join(why, "; ") + ")",
		serving:    fmt.Sprintf("serving %d model(s) for profile %s on :%d (in-process translator :%d)", len(spec.usable), a.profile, shimPort, inst.translation.port),
	})
	return 0
}
