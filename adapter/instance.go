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
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quirks"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/translator"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// classifyMu serializes classification and probeVia updates across concurrent
// in-process profile starts inside a single daemon.
var classifyMu sync.Mutex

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
	closed        bool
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

func classifyInProcess(upstream, key, cacheFile, required, proxy string, timeout time.Duration) ([]Row, error) {
	classifyMu.Lock()
	defer classifyMu.Unlock()
	setProbeVia(netroute.Parse(proxy))
	classifyFallback = nil

	type result struct {
		rows []Row
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		rows, err := classifyFn(upstream, key, cacheFile, required, true)
		ch <- result{rows, err}
	}()
	if timeout <= 0 {
		r := <-ch
		return r.rows, r.err
	}
	select {
	case r := <-ch:
		return r.rows, r.err
	case <-time.After(timeout):
		return nil, fmt.Errorf("classifying %s on %s exceeded %ds",
			shim.PyRepr(required), profile.RedactURL(upstream), int(timeout.Seconds()))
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

	modelMap := map[string]any{}
	if raw := env["CCMORPH_MODEL_MAP"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &modelMap); err != nil {
			return nil, fmt.Errorf("profile %s: CCMORPH_MODEL_MAP is not a JSON object: %w", opts.Profile, err)
		}
	}
	required := ""
	if opts.Model != "" {
		required = LaunchModel(opts.Model, modelMap)
	}
	key := env["ANTHROPIC_API_KEY"]
	if key == "" {
		return nil, fmt.Errorf("profile %s has no key", opts.Profile)
	}
	upstream := strings.TrimRight(env["ANTHROPIC_BASE_URL"], "/")
	if upstream == "" {
		return nil, fmt.Errorf("profile %s has no base_url to front", opts.Profile)
	}
	upstreamProxy := strings.TrimSpace(env["CCMORPH_UPSTREAM_PROXY"])

	extras := adapterExtras(env)
	hooksPath := strings.TrimSpace(extras["CCMORPH_SHIM_HOOKS"])
	if hooksPath != "" {
		if opts.Budget != nil {
			return nil, &RefusalError{
				Message: "a guarded launch cannot use a custom shim; remove CCMORPH_SHIM_HOOKS or relaunch without the budget knobs",
				Refused: true,
			}
		}
		if st, err := os.Stat(hooksPath); err != nil || !st.Mode().IsRegular() || !executable(hooksPath) {
			return nil, fmt.Errorf("profile %s points CCMORPH_SHIM_HOOKS at a missing or non-executable file: %s", opts.Profile, hooksPath)
		}
	}

	routeIdentity := hashHex("[" + q(upstream) + ", " + q(key) + "]")
	cacheFile := cachePath(pdirs, upstream)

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
	var route map[string]any
	if native {
		shimOpts = shim.Options{
			Port:           opts.Port,
			Target:         upstream,
			PreserveIDs:    true,
			RetryTransport: true,
			RandomDeviceID: randomDeviceID,
			Budget:         opts.Budget,
		}
		route = map[string]any{
			"profile":    opts.Profile,
			"identity":   routeIdentity,
			"upstream":   upstream,
			"models_url": ctxwindow.APIURL(upstream, "/v1/models"),
			"models":     modelNames(usable),
			"model_map":  modelMap,
			"timeout":    int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key),
		}
	} else {
		if opts.Budget != nil {
			base, stop, err := startPaidForwarderOwned(upstream, upstreamProxy, key, env, opts.Budget)
			if err != nil {
				return nil, &RefusalError{
					Message: "cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs",
					Refused: true,
				}
			}
			inst.renderBase, inst.renderProxy, inst.paidStop = base, "", stop
		}
		trLn, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			inst.Close()
			return nil, fmt.Errorf("translator listen: %w", err)
		}
		inst.trLn = trLn
		inst.trPort = trLn.Addr().(*net.TCPAddr).Port
		cfg := renderConfig(rows, key, inst.trPort, inst.renderBase, inst.renderProxy, hooksPath, environWith(extras))
		tr, err := translator.NewHandler(cfg)
		if err != nil {
			inst.Close()
			return nil, fmt.Errorf("translator init: %w", err)
		}
		inst.tr = tr
		inst.trSrv = &http.Server{Handler: tr, ReadHeaderTimeout: 10 * time.Second}
		go inst.trSrv.Serve(trLn)

		shimOpts = shim.Options{
			Port:           opts.Port,
			Target:         "http://127.0.0.1:" + strconv.Itoa(inst.trPort),
			PreserveIDs:    !recyclesIDs,
			RandomDeviceID: randomDeviceID,
			Guarded:        opts.Budget != nil,
			EnsureModel:    inst.ensureModel,
		}
		route = map[string]any{
			"guarded":    opts.Budget != nil,
			"profile":    opts.Profile,
			"identity":   routeIdentity,
			"upstream":   upstream,
			"models":     modelNames(usable),
			"model_map":  modelMap,
			"timeout":    int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key),
		}
	}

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
		p := &proc{done: make(chan struct{}), stop: func() { srv.Close(); ln.Close() }}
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
// a config file to disk.
func (inst *Instance) ensureModel(ctx context.Context, model string) error {
	model = modelid.TrimWindowMarker(strings.TrimSpace(model))
	if model == "" {
		return errors.New("empty model id")
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.closed || inst.tr == nil {
		return errors.New("adapter instance closed")
	}

	classifyMu.Lock()
	setProbeVia(netroute.Parse(inst.upstreamProxy))
	_, advertised, err := inventoryFn(inst.upstream, inst.key, nil)
	classifyMu.Unlock()
	if err != nil {
		return err
	}
	if !slices.Contains(advertised, model) {
		return fmt.Errorf("model %s is not advertised by this gateway", shim.PyRepr(model))
	}

	timeout := selectTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem < timeout {
			timeout = rem
		}
	}
	rows, err := classifyInProcess(inst.upstream, inst.key, inst.cacheFile, model, inst.upstreamProxy, timeout)
	if err != nil {
		return err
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
	if inst == nil {
		return false
	}
	inst.mu.Lock()
	closed, p := inst.closed, inst.shimProc
	inst.mu.Unlock()
	if closed {
		return false
	}
	return p == nil || !p.exited()
}

// Close shuts down the in-process shim, translator, and any paid forwarder.
func (inst *Instance) Close() {
	if inst == nil {
		return
	}
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return
	}
	inst.closed = true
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

// serveInProcess runs the standalone `ccmorph-core adapter <profile>` translated
// path with both the translator and the shim in-process: zero child translator,
// zero tether, and zero config file on disk.
func serveInProcess(a *cliArgs, rows, usable []Row, recyclesIDs bool,
	upstream, key, routeIdentity, upstreamProxy string,
	extras, env map[string]string, modelMap map[string]any, randomDeviceID bool) int {
	renderBase, renderProxy := upstream, upstreamProxy
	var paidStop func()
	if a.budget != nil {
		var err error
		renderBase, paidStop, err = startPaidForwarderOwned(upstream, upstreamProxy, key, env, a.budget)
		if err != nil {
			fmt.Println("EXIT=cannot guard this translated endpoint; use a supported HTTP gateway or relaunch without the budget knobs")
			return 1
		}
		renderProxy = ""
	}
	trLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if paidStop != nil {
			paidStop()
		}
		die("no free port: %v", err)
	}
	trPort := trLn.Addr().(*net.TCPAddr).Port
	cfg := renderConfig(rows, key, trPort, renderBase, renderProxy, "", environWith(extras))
	tr, err := translator.NewHandler(cfg)
	if err != nil {
		_ = trLn.Close()
		if paidStop != nil {
			paidStop()
		}
		die("cannot start translator: %v", err)
	}
	trSrv := &http.Server{Handler: tr, ReadHeaderTimeout: 10 * time.Second}
	go trSrv.Serve(trLn)

	inst := &Instance{
		Profile:       a.profile,
		rows:          rows,
		upstream:      upstream,
		key:           key,
		upstreamProxy: upstreamProxy,
		renderBase:    renderBase,
		renderProxy:   renderProxy,
		cacheFile:     cachePath(profileDirs, upstream),
		extras:        extras,
		tr:            tr,
		trSrv:         trSrv,
		trLn:          trLn,
		trPort:        trPort,
		paidStop:      paidStop,
	}

	var shimProc atomic.Pointer[proc]
	shutdown := func(status int) {
		stopProcesses(shimProc.Load())
		inst.Close()
		exit(status)
	}

	shimPort := 0
	if a.port != nil {
		shimPort = *a.port
	} else if shimPort, err = freePortFn(); err != nil {
		inst.Close()
		die("no free port: %v", err)
	}
	why := []string{"prepare models selected mid-session"}
	if recyclesIDs {
		why = append(why, "upstream recycles tool_use ids")
	}
	probeAuth := a.token
	if probeAuth == "" {
		probeAuth = key
	}
	launchShim(a, shimLaunch{
		bin: "",
		opts: shim.Options{
			Port:           shimPort,
			Target:         "http://127.0.0.1:" + strconv.Itoa(trPort),
			PreserveIDs:    !recyclesIDs,
			RandomDeviceID: randomDeviceID,
			Guarded:        a.budget != nil,
			EnsureModel:    inst.ensureModel,
		},
		route: map[string]any{
			"guarded":    a.budget != nil,
			"profile":    a.profile,
			"identity":   routeIdentity,
			"upstream":   upstream,
			"models":     modelNames(usable),
			"model_map":  modelMap,
			"timeout":    int(selectTimeout.Seconds()),
			"key_sha256": hashHex(key),
		},
		extras:     extras,
		key:        key,
		stderr:     os.Stderr,
		shutdown:   shutdown,
		shim:       &shimProc,
		probe:      func() bool { return servingFn(shimPort, probeAuth) },
		fail:       func(*proc, bool) { logf("shim did not serve on :%d", shimPort) },
		interposed: "shim interposed (" + strings.Join(why, "; ") + ")",
		serving:    fmt.Sprintf("serving %d model(s) for profile %s on :%d (in-process translator :%d)", len(usable), a.profile, shimPort, trPort),
	})
	return 0
}
