package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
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
	Budget      *util.TicketBudget
	Logf        func(format string, args ...any)
}

// Instance is one running in-process gateway route: an in-process shim (or
// configured CCMORPH_SHIM_HOOKS executable) fronting either the native upstream
// or an in-process translator.Handler, with zero child translator/tether
// processes and zero temp config files on disk.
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
	renderBase    string
	renderProxy   string
	cacheFile     string
	shimBinary    string
	extras        map[string]string
	logf          func(format string, args ...any)

	tr       *translator.Handler
	trSrv    *http.Server
	trLn     net.Listener
	trPort   int
	shimProc *proc
	paidStop func()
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

func (inst *Instance) bringUpTranslator(env map[string]string, budget *util.TicketBudget) error {
	if budget != nil {
		base, stop, err := startPaidForwarderOwned(inst.upstream, inst.upstreamProxy, inst.key, env, budget)
		if err != nil {
			return &RefusalError{
				Message: "cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs",
				Refused: true,
			}
		}
		inst.renderBase, inst.renderProxy, inst.paidStop = base, "", stop
	}
	trLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		inst.Close()
		return fmt.Errorf("translator listen: %w", err)
	}
	inst.trLn = trLn
	inst.trPort = trLn.Addr().(*net.TCPAddr).Port
	cfg := renderConfig(inst.rows, inst.key, inst.trPort, inst.renderBase, inst.renderProxy, inst.shimBinary, environWith(inst.extras))
	tr, err := translator.NewHandler(cfg)
	if err != nil {
		inst.Close()
		return fmt.Errorf("translator init: %w", err)
	}
	inst.tr = tr
	inst.trSrv = &http.Server{Handler: tr, ReadHeaderTimeout: 10 * time.Second}
	go inst.trSrv.Serve(trLn)
	return nil
}

func classifyInProcess(upstream, key, cacheFile, required, proxy string, timeout time.Duration) ([]Row, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return classifyInProcessContext(ctx, upstream, key, cacheFile, required, proxy, nil)
}

func classifyInProcessContext(ctx context.Context, upstream, key, cacheFile, required, proxy string, listing []any) ([]Row, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = withProbeVia(ctx, netroute.Parse(proxy))
	if sameProbeFunc(classifyFn, classify) {
		var fallback error
		return classifyContext(ctx, upstream, key, cacheFile, required, true, listing, &fallback)
	}
	// Legacy injected classifiers have no context argument. Production classification
	// is synchronous and its HTTP calls and cache lock waits obey ctx.
	type result struct {
		rows []Row
		err  error
	}
	ch := make(chan result, 1)
	go func() { rows, err := classifyFn(upstream, key, cacheFile, required, true); ch <- result{rows, err} }()
	select {
	case r := <-ch:
		return r.rows, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func classifyRefusal(profileName, required string, budget *util.TicketBudget, err error) error {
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
	hooksPath     string
	routeIdentity string
	cacheFile     string
}

func prepareRouteSpec(profileName, model string, env map[string]string, pdirs string, budget *util.TicketBudget, mapModel bool) (routeSpec, error) {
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
	hooksPath := strings.TrimSpace(extras["CCMORPH_SHIM_HOOKS"])
	if hooksPath != "" {
		if budget != nil {
			return routeSpec{}, &RefusalError{
				Message: "a guarded launch cannot use a custom shim; remove CCMORPH_SHIM_HOOKS or relaunch without the budget knobs",
				Refused: true,
			}
		}
		if st, err := os.Stat(hooksPath); err != nil || !st.Mode().IsRegular() || !executable(hooksPath) {
			return routeSpec{}, fmt.Errorf("profile %s points CCMORPH_SHIM_HOOKS at a missing or non-executable file: %s", profileName, hooksPath)
		}
	}
	return routeSpec{
		modelMap:      modelMap,
		required:      required,
		key:           key,
		upstream:      upstream,
		upstreamProxy: upstreamProxy,
		extras:        extras,
		hooksPath:     hooksPath,
		routeIdentity: hashHex("[" + q(upstream) + ", " + q(key) + "]"),
		cacheFile:     cachePath(pdirs, upstream),
	}, nil
}

// StartInstance classifies opts.Profile and starts its shim (and in-process
// translator when translation is needed) inside the current process.
func StartInstance(opts InstanceOptions) (*Instance, error) {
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
	extras, hooksPath, routeIdentity, cacheFile := spec.extras, spec.hooksPath, spec.routeIdentity, spec.cacheFile

	rows, err := classifyInProcess(upstream, key, cacheFile, required, upstreamProxy, selectTimeout)
	if err != nil {
		return nil, classifyRefusal(opts.Profile, required, opts.Budget, err)
	}

	usable, native, recyclesIDs := usableNative(rows)
	if len(usable) == 0 {
		if opts.Budget != nil {
			return nil, &RefusalError{
				Message: "no model has a known dialect; choose a model with declared endpoints or relaunch without the budget knobs",
				Refused: true,
			}
		}
		if required == "" {
			return nil, &RefusalError{Message: util.NoModelReason(opts.Profile), Refused: true}
		}
		return nil, errors.New("no usable models on this endpoint; refusing to start")
	}

	randomDeviceID := env["CCMORPH_RANDOM_DEVICE_ID"] == "1"
	inst := &Instance{
		Profile:       opts.Profile,
		rows:          rows,
		upstream:      upstream,
		key:           key,
		upstreamProxy: upstreamProxy,
		renderBase:    upstream,
		renderProxy:   upstreamProxy,
		cacheFile:     cacheFile,
		shimBinary:    hooksPath,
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
			Target:         "http://127.0.0.1:" + strconv.Itoa(inst.trPort),
			PreserveIDs:    !recyclesIDs,
			RandomDeviceID: randomDeviceID,
			Guarded:        opts.Budget != nil,
			EnsureModel:    inst.ensureModel,
		}
	}
	route := newRouteMap(opts.Profile, routeIdentity, upstream, key, usable, modelMap, native, opts.Budget != nil)

	senv := map[string]string{"CCMORPH_MODEL_ROUTE": mustJSON(route)}
	for k, v := range extras {
		senv[k] = v
	}
	if opts.Token != "" {
		senv["CCMORPH_INBOUND"] = mustJSON(map[string]any{"sha256": hashHex(opts.Token), "key": key})
	}

	if hooksPath == "" {
		getenv := shimGetenv(senv)
		h, err := quirks.FromGetenv(getenv)
		if err != nil {
			inst.Close()
			return nil, err
		}
		srv, ln, err := shim.Listen(h, shimOpts, getenv)
		if err != nil {
			inst.Close()
			return nil, err
		}
		shim.MoveFlatRowsAsync()
		inst.Port = ln.Addr().(*net.TCPAddr).Port
		p := &proc{done: make(chan struct{}), stop: func() {
			srv.Close()
			ln.Close()
			if c, ok := srv.Handler.(interface{ CloseIdleConnections() }); ok {
				c.CloseIdleConnections()
			}
		}}
		go func() { srv.Serve(ln); close(p.done) }()
		inst.shimProc = p
	} else {
		if shimOpts.Port == 0 {
			port, err := freePortFn()
			if err != nil {
				inst.Close()
				return nil, fmt.Errorf("no free port: %w", err)
			}
			shimOpts.Port = port
		}
		p, err := startShim(hooksPath, shimOpts, senv, nil, os.Stderr)
		if err != nil {
			inst.Close()
			return nil, err
		}
		inst.Port = shimOpts.Port
		inst.shimProc = p
		deadline := time.Now().Add(readyTimeout)
		ready := false
		for time.Now().Before(deadline) {
			if p.exited() {
				inst.Close()
				return nil, fmt.Errorf("custom shim exited %d", p.code())
			}
			if answeredFn(inst.Port) {
				ready = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !ready {
			inst.Close()
			return nil, fmt.Errorf("custom shim did not serve on :%d", inst.Port)
		}
	}

	if native {
		opts.Logf("serving profile %s on :%d -> %s (in-process, no translator)", opts.Profile, inst.Port, upstream)
	} else {
		opts.Logf("serving %d model(s) for profile %s on :%d (in-process translator :%d)", len(usable), opts.Profile, inst.Port, inst.trPort)
	}
	return inst, nil
}

// ensureModel classifies a newly requested model mid-session and atomically
// updates the in-process translator without spawning any subprocess or writing
// a config file to disk. Network I/O runs outside inst.mu so Alive()/Close()
// never stall behind an upstream probe.
func (inst *Instance) ensureModel(ctx context.Context, model string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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
	tr := inst.tr
	upstream, key, proxy, cacheFile := inst.upstream, inst.key, inst.upstreamProxy, inst.cacheFile
	inst.mu.Unlock()
	if tr == nil {
		return errors.New("adapter instance closed")
	}

	ctx = withProbeVia(ctx, netroute.Parse(proxy))
	listing, advertised, err := inventoryListingContext(ctx, upstream, key, nil)
	if err != nil {
		return err
	}
	if !slices.Contains(advertised, model) {
		return fmt.Errorf("model %s is not advertised by this gateway", shim.PyRepr(model))
	}

	rows, err := classifyInProcessContext(ctx, upstream, key, cacheFile, model, proxy, listing)
	if err != nil {
		return err
	}

	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.closed.Load() || inst.tr == nil {
		return errors.New("adapter instance closed")
	}
	merged := mergeActiveRows(rows, inst.rows, model)
	cfg := renderConfig(merged, inst.key, inst.trPort, inst.renderBase, inst.renderProxy, inst.shimBinary, environWith(inst.extras))
	if err := inst.tr.Update(cfg); err != nil {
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
	if inst == nil || !inst.closed.CompareAndSwap(false, true) {
		return
	}
	inst.mu.Lock()
	p := inst.shimProc
	trSrv := inst.trSrv
	trLn := inst.trLn
	tr := inst.tr
	paidStop := inst.paidStop
	inst.mu.Unlock()

	if p != nil {
		stopProcesses(p)
	}
	if trSrv != nil {
		_ = trSrv.Close()
	}
	if trLn != nil {
		_ = trLn.Close()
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
func serveInProcess(a *cliArgs, spec inProcessSpec) int {
	inst := &Instance{
		Profile:       a.profile,
		rows:          spec.rows,
		upstream:      spec.upstream,
		key:           spec.key,
		upstreamProxy: spec.upstreamProxy,
		renderBase:    spec.upstream,
		renderProxy:   spec.upstreamProxy,
		cacheFile:     cachePath(profileDirs, spec.upstream),
		extras:        spec.extras,
	}
	if err := inst.bringUpTranslator(spec.env, a.budget); err != nil {
		var refusal *RefusalError
		if errors.As(err, &refusal) {
			fmt.Println("EXIT=" + refusal.Message)
			return 1
		}
		die("%v", err)
	}

	var shimProc atomic.Pointer[proc]
	shutdown := func(status int) {
		stopProcesses(shimProc.Load())
		inst.Close()
		exit(status)
	}

	var err error
	shimPort := 0
	if a.port != nil {
		shimPort = *a.port
	} else if shimPort, err = freePortFn(); err != nil {
		inst.Close()
		die("no free port: %v", err)
	}
	why := []string{"prepare models selected mid-session"}
	if spec.recyclesIDs {
		why = append(why, "upstream recycles tool_use ids")
	}
	probeAuth := a.token
	if probeAuth == "" {
		probeAuth = spec.key
	}
	launchShim(a, shimLaunch{
		bin: "",
		opts: shim.Options{
			Port:           shimPort,
			Target:         "http://127.0.0.1:" + strconv.Itoa(inst.trPort),
			PreserveIDs:    !spec.recyclesIDs,
			RandomDeviceID: spec.randomDeviceID,
			Guarded:        a.budget != nil,
			EnsureModel:    inst.ensureModel,
		},
		route:      newRouteMap(a.profile, spec.routeIdentity, spec.upstream, spec.key, spec.usable, spec.modelMap, false, a.budget != nil),
		extras:     spec.extras,
		key:        spec.key,
		stderr:     os.Stderr,
		shutdown:   shutdown,
		shim:       &shimProc,
		probe:      func() bool { return servingFn(shimPort, probeAuth) },
		fail:       func(*proc, bool) { logf("shim did not serve on :%d", shimPort) },
		interposed: "shim interposed (" + strings.Join(why, "; ") + ")",
		serving:    fmt.Sprintf("serving %d model(s) for profile %s on :%d (in-process translator :%d)", len(spec.usable), a.profile, shimPort, inst.trPort),
	})
	return 0
}
