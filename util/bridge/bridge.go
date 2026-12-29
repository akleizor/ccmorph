// Package bridge owns managed provider bridge lifecycle, driver resolution, and
// binary identity checks.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// NewBridgeStartVerb builds `util bridge-start <profile> <cliproxyapi> <auth dir> <log>`:
// run a provider profile's bridge on a loopback port with a fresh inbound key
// and print PID=, PORT=, KEY= and TMPDIR= once it serves. The bridge is left
// running; bridge-stop retires it.
func NewBridgeStartVerb(hooks GatewayHooks) util.Verb {
	return func(args []string, _ io.Reader, out, errw io.Writer) int {
		return bridgeStart(args, out, errw, hooks)
	}
}

func bridgeStart(args []string, out, errw io.Writer, hooks GatewayHooks) int {
	if len(args) != 4 {
		return 2
	}
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, proc.TermSignals()...)
	defer signal.Stop(sig)
	if s := pendingSignal(sig); s != nil {
		return signalExitCode(s)
	}
	profile, bin, authDir, logPath := args[0], args[1], args[2], args[3]
	// <root>/auth/<name> names <root>/<name>.conf, the layout run and login
	// share: the bridge reads the route kind from that conf.
	confPath := filepath.Join(filepath.Dir(filepath.Dir(authDir)), profile+".conf")
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return 1
	}
	key := hex.EncodeToString(raw)
	tmp, err := os.MkdirTemp(os.Getenv("TMPDIR"), bridgeScratchPrefix())
	if err != nil {
		return 1
	}
	handoff := false
	defer func() {
		if !handoff {
			os.RemoveAll(tmp)
		}
	}()
	_ = os.Chmod(tmp, 0o700)
	if s := pendingSignal(sig); s != nil {
		return signalExitCode(s)
	}
	port, err := pickPort()
	if err != nil {
		return 1
	}
	d := BridgeDriverForConf(confPath)
	rc := d.lifecycle.Start(d, bridgeLaunch{
		profile: profile, bin: bin, authDir: authDir, confPath: confPath, logPath: logPath,
		port: port, key: key, tmp: tmp, out: out, errw: errw, hooks: hooks, sig: sig,
	})
	if rc == 0 {
		handoff = true
	}
	return rc
}

func pendingSignal(sig <-chan os.Signal) os.Signal {
	if sig == nil {
		return nil
	}
	select {
	case s := <-sig:
		return s
	default:
		return nil
	}
}

func signalExitCode(s os.Signal) int {
	if ss, ok := s.(syscall.Signal); ok {
		return 128 + int(ss)
	}
	return 1
}

func readBannerWithSignals(l bridgeLaunch) (string, os.Signal) {
	if s := pendingSignal(l.sig); s != nil {
		return "", s
	}
	if l.hooks.Banner == nil {
		return "", nil
	}
	bctx, bcancel := context.WithCancel(context.Background())
	defer bcancel()
	var gotSig os.Signal
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case s := <-l.sig:
			gotSig = s
			bcancel()
		case <-stopWatch:
		}
	}()
	banner := l.hooks.Banner(bctx, l.bin)
	close(stopWatch)
	<-watchDone
	if gotSig != nil {
		return "", gotSig
	}
	if s := pendingSignal(l.sig); s != nil {
		return "", s
	}
	return banner, nil
}

func startClipBridge(_ BridgeDriver, l bridgeLaunch) int {
	profile, bin, authDir, confPath, logPath := l.profile, l.bin, l.authDir, l.confPath, l.logPath
	port, key, tmp, out, errw := l.port, l.key, l.tmp, l.out, l.errw
	fail := func(msg string) int { fmt.Fprintln(errw, "ccmorph: "+msg); return 1 }
	// The Antigravity rewrite is gated on the bridge that understands it. Read
	// the version once, from the binary about to start, before rendering.
	banner, s := readBannerWithSignals(l)
	if s != nil {
		return signalExitCode(s)
	}
	older := l.hooks.Below != nil && l.hooks.Below(banner, 8, 0, 70)
	conf := filepath.Join(tmp, "config.yaml")
	// 8.0.76-akleizor.7's own embedded catalogue carries 14 Antigravity models
	// while its translator routes 22, and its remote refresh registers only the
	// ten it last saw; the catalogue below is the wider list, so the bridge is
	// started on it. Only a bridge whose sign-ins are all Antigravity takes it:
	// models.catalog replaces the whole catalogue, and a mixed bridge would
	// blank its other providers' sections.
	catalog := ""
	if antigravityOnly(authDir) {
		if p := filepath.Join(tmp, "antigravity-models.json"); paths.AtomicWrite(paths.WriteIn{Path: p, Data: antigravityCatalogJSON, Mode: 0o600}) == nil {
			catalog = p
		}
	}
	exe, err := os.Executable()
	if err != nil {
		os.RemoveAll(tmp)
		return fail(err.Error())
	}
	internal, err := pickPort()
	for err == nil && internal == port {
		internal, err = pickPort()
	}
	if err != nil {
		os.RemoveAll(tmp)
		return fail(err.Error())
	}
	yaml, notice := bridgeConfig(profile, internal, authDir, key, catalog, ProviderProxy(confPath), older)
	if notice != "" {
		fmt.Fprintln(errw, notice)
	}
	if err := paths.AtomicWrite(paths.WriteIn{Path: conf, Data: []byte(yaml), Mode: 0o600}); err != nil {
		os.RemoveAll(tmp)
		return fail("bridge for '" + profile + "': cannot write its config " + conf + ": " + err.Error())
	}
	// Keep the config operand visible to SharedBridge, but never the key.
	cmd := exec.Command(exe, "translator", "-bridge", strconv.Itoa(port), "-internal", strconv.Itoa(internal), "-provider", ProviderOf(confPath), "--", bin, "-config", conf)
	cmd.Stdin = strings.NewReader(key)
	client := modelListingClient()
	defer client.CloseIdleConnections()
	return serveBridge(profile, cmd, port, key, tmp, logPath, 30*time.Second, l.sig,
		func() bool { return listsModel(client, strconv.Itoa(port), key) },
		func(pid int) { bridgeStop(pid, tmp, authDir) }, out, errw)
}

// serveBridge starts cmd detached on logPath and waits until ready says the
// bridge serves; cleanup runs when the bridge dies or misses its deadline. On
// success it prints the contract bridge-start callers read. A bound port is not
// a ready router: it listens before its model catalogue loads, and a fresh
// login (antigravity) answers 200 with no models while it registers them.
func serveBridge(profile string, cmd *exec.Cmd, port int, key, tmp, logPath string, deadline time.Duration,
	sig <-chan os.Signal, ready func() bool, cleanup func(pid int), out, errw io.Writer) int {
	fail := func(msg string) int { fmt.Fprintln(errw, "ccmorph: "+msg); return 1 }
	if sig == nil {
		owned := make(chan os.Signal, 2)
		signal.Notify(owned, proc.TermSignals()...)
		defer signal.Stop(owned)
		sig = owned
	}
	if s := pendingSignal(sig); s != nil {
		cleanup(0)
		return signalExitCode(s)
	}
	logf, err := paths.OpenRegularFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		logf, _ = os.Open(os.DevNull)
	}
	// SharedBridge owns this process, not the job whose launch happened to start it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = slices.DeleteFunc(env, func(entry string) bool {
		return strings.HasPrefix(entry, "AGENT_DISPATCH_JOB=")
	})
	cmd.Stdout, cmd.Stderr = logf, logf
	startErr := cmd.Start()
	logf.Close()
	if startErr != nil {
		cleanup(0)
		return fail("bridge for '" + profile + "' exited before becoming ready")
	}

	// Successful Start proves Setsid succeeded, even if Wait reaps the
	// group leader before readiness cleanup can look up its group.
	cleanStarted := func(pid int) {
		bridgeStop(pid, "", "", true)
		cleanup(0)
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	if rc := waitBridgeReady(cmd.Process.Pid, sig, died, deadline, ready, cleanStarted, profile, port, fail); rc != 0 {
		return rc
	}
	if s := pendingSignal(sig); s != nil {
		return abortBridgeOnSignal(cmd.Process.Pid, died, s, cleanStarted)
	}
	fmt.Fprintf(out, "PID=%d\nPORT=%d\nKEY=%s\nTMPDIR=%s\n", cmd.Process.Pid, port, key, tmp)
	return 0
}

func abortBridgeOnSignal(pid int, died <-chan struct{}, s os.Signal, cleanup func(pid int)) int {
	cleanup(pid)
	select {
	case <-died:
	case <-time.After(bridgeReapWait):
	}
	return signalExitCode(s)
}

func waitBridgeReady(pid int, sig <-chan os.Signal, died <-chan struct{}, deadline time.Duration, ready func() bool, cleanup func(pid int), profile string, port int, fail func(string) int) int {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	end := time.Now().Add(deadline)
	for {
		select {
		case <-died:
			cleanup(pid)
			return fail("bridge for '" + profile + "' exited before becoming ready")
		case s := <-sig:
			return abortBridgeOnSignal(pid, died, s, cleanup)
		default:
		}
		if ready() {
			return 0
		}
		if !time.Now().Before(end) {
			cleanup(pid)
			return fail(fmt.Sprintf("bridge for '%s' on port %d: not ready within %s", profile, port, deadline))
		}
		select {
		case <-died:
			cleanup(pid)
			return fail("bridge for '" + profile + "' exited before becoming ready")
		case s := <-sig:
			return abortBridgeOnSignal(pid, died, s, cleanup)
		case <-tick.C:
		}
	}
}

// Stamped drivers publish their binary identity on health and model responses.
const DriverIdentityHeader = "X-Ccmorph-Driver-Version"
const CoreIdentityHeader = "X-Ccmorph-Core"

// DevelopmentVersion is used by unversioned builds of the core tooling.
const DevelopmentVersion = "0.0.0"

func normalizeCoreVersion(version string) string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	return DevelopmentVersion
}

func binaryFingerprint(path string) string {
	if path == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && real != "" {
		path = real
	}
	var mtime int64
	var size int64
	if fi, err := os.Stat(path); err == nil {
		mtime = fi.ModTime().UnixNano()
		size = fi.Size()
	}
	h := sha256.New()
	if f, _, err := paths.OpenRegular(path); err == nil {
		_, _ = io.Copy(h, f)
		f.Close()
	} else {
		fmt.Fprintf(h, "%s %d %d", path, mtime, size)
	}
	sum := hex.EncodeToString(h.Sum(nil)[:8])
	return fmt.Sprintf("%d|%s", mtime, sum)
}

// BinaryIdentity fingerprints a binary by its version, mtime, and content hash
// (falling back to resolved path/mtime/size if unreadable) in the ordered form
// "<version>|<mtime_ns>|<sha256_16>".
func BinaryIdentity(path, version string) string {
	fp := binaryFingerprint(path)
	if fp == "" {
		return ""
	}
	return normalizeCoreVersion(version) + "|" + fp
}

var (
	currentCoreFPOnce sync.Once
	currentCoreFP     string
)

func currentCoreFingerprint() string {
	currentCoreFPOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		currentCoreFP = binaryFingerprint(exe)
	})
	return currentCoreFP
}

// CurrentCoreIdentity is this running ccmorph-core process's identity, captured
// once per process so an in-place binary overwrite after startup cannot make old
// running code advertise the new binary's identity.
func CurrentCoreIdentity(version string) string {
	fp := currentCoreFingerprint()
	if fp == "" {
		return ""
	}
	return normalizeCoreVersion(version) + "|" + fp
}

func parseSemver3(s string) ([3]int, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

func parseCoreIdentity(id string) (ver [3]int, mtime int64, ok bool) {
	parts := strings.Split(strings.TrimSpace(id), "|")
	if len(parts) != 3 || parts[2] == "" {
		return [3]int{}, 0, false
	}
	v, vok := parseSemver3(parts[0])
	mt, err := strconv.ParseInt(parts[1], 10, 64)
	if !vok || err != nil {
		return [3]int{}, 0, false
	}
	return v, mt, true
}

// IsCoreIdentityOlder reports whether a live bridge's core identity (got) is
// strictly older than the caller's (want). Using a strict partial order
// (legacy < versioned, semver order, then mtime for same-version rebuilds)
// guarantees that an older resident caller never downgrades or ping-pongs a
// newer bridge.
func IsCoreIdentityOlder(got, want string) bool {
	got = strings.TrimSpace(got)
	want = strings.TrimSpace(want)
	if want == "" || got == want {
		return false
	}
	if got == "" {
		return true // legacy pre-header bridge
	}
	wv, wmt, wok := parseCoreIdentity(want)
	if !wok {
		return false
	}
	gv, gmt, gok := parseCoreIdentity(got)
	if !gok {
		return true // older unversioned hash format (e.g. v0.6.21)
	}
	for i := 0; i < 3; i++ {
		if gv[i] != wv[i] {
			return gv[i] < wv[i]
		}
	}
	return gmt < wmt
}

// BinaryFileVersion asks the executable at path which release it is by
// running `<path> --version` — the one entry every ccmorph release answers
// before reading config or the network (cli/main.go). It returns "" when the
// file cannot be run, does not answer in time, or names no release: a caller
// must not guess a release from a timestamp. BinaryIdentity(path, version)
// stamps the caller-supplied version onto the fingerprint; it does not learn
// the installed release from the file. Ask the binary to verify that release.
func BinaryFileVersion(path string) string {
	if path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := proc.RunOutput(ctx, path, "--version")
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	for i := len(fields) - 1; i >= 0; i-- {
		if v, ok := parseSemver3(fields[i]); ok {
			return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
		}
	}
	return ""
}

// OnDiskBinaryOutdated reports whether the binary file currently at path is
// strictly newer, in the same core-identity order IsCoreIdentityOlder uses —
// release version first, mtime only to separate builds of one release — than
// the identity a running process captured when it started (runningID, from
// CurrentCoreIdentity). It answers the daemon's staleness question: my own
// path now holds a newer release than the code I am running, so I survived an
// upgrade without being restarted. versionOf names the release the file at
// path carries; production passes BinaryFileVersion, which asks the binary
// itself, because BinaryIdentity stamps the caller-supplied version rather than
// reading the file's own release (so comparing against CurrentCoreIdentity
// would be semver-tied and decided by mtime alone). When versionOf cannot name a
// release — the file cannot run, or predates the answer — mtime is the only
// witness left and the stamped identity decides. An empty or unparsable
// identity, an empty path, or a missing file is never "outdated".
func OnDiskBinaryOutdated(runningID, path string, versionOf func(string) string) bool {
	if runningID == "" || path == "" {
		return false
	}
	rv, _, ok := parseCoreIdentity(runningID)
	if !ok {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && real != "" {
		path = real
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if versionOf != nil {
		if v, ok := parseSemver3(versionOf(path)); ok {
			// The hash slot holds a fixed token: the order IsCoreIdentityOlder
			// compares release and mtime and never the hash, and a /health
			// answer must not pay for hashing a whole binary.
			fileID := fmt.Sprintf("%d.%d.%d|%d|ondisk", v[0], v[1], v[2], fi.ModTime().UnixNano())
			return IsCoreIdentityOlder(runningID, fileID)
		}
	}
	fileID := fmt.Sprintf("%d.%d.%d|%d|ondisk", rv[0], rv[1], rv[2], fi.ModTime().UnixNano())
	return IsCoreIdentityOlder(runningID, fileID)
}

func probeHealth(port string) (coreID string, ok bool) {
	return probeHealthPath(port, "/health")
}

func probeHealthPath(port, path string) (string, bool) {
	tr := netroute.LocalTransport()
	tr.DisableKeepAlives = true
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return "", false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	for _, header := range []string{DriverIdentityHeader, CoreIdentityHeader, "X-Ccmorph-Core-Id"} {
		if id := strings.TrimSpace(resp.Header.Get(header)); id != "" {
			return id, true
		}
	}
	var info struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(body, &info)
	return info.Version, true
}

// BridgeRecordedTmp reads statePath and returns its recorded bridge TMPDIR if
// statePath exists and parses as a valid bridge handle.
func BridgeRecordedTmp(statePath string) (string, bool) {
	if statePath == "" {
		return "", false
	}
	raw, err := paths.ReadRegularFile(statePath)
	if err != nil {
		return "", false
	}
	_, _, _, rtmp, ok := parseHandle(string(raw))
	return rtmp, ok
}

// ProviderOf returns the selected provider or the empty string for unreadable configs.
func ProviderOf(confPath string) string {
	_, fields, err := ctxwindow.ReadConf(confPath)
	if err != nil {
		return ""
	}
	return fields["provider"]
}

// antigravityCatalogJSON is the Antigravity model catalogue CLIProxyAPI's fixed
// build ships, from the same registry file (34 entries at the revision that
// routes them all; 8.0.76-akleizor.7 embeds 14 and its translator routes 22).
// A translator whose remote catalogue refresh dropped these entries still
// routes them when they arrive through models.catalog.
//
//go:embed antigravity_catalog.json
var antigravityCatalogJSON []byte

// antigravityOnly is whether every sign-in in the dir is an Antigravity one,
// which is the one case the catalogue is handed over: models.catalog replaces
// the binary's whole catalogue, so a mixed bridge would lose the other
// providers' sections. Sign-ins are discovered by SignInFiles, the one owner
// shared with the login and quota readers: *.json and one level of account
// subdirectories, dot entries skipped, and the SQLite kv.db beside them is not
// JSON, so no pattern reads it.
func antigravityOnly(authDir string) bool {
	found := false
	for _, p := range util.SignInFiles(authDir) {
		raw, err := paths.ReadRegularFile(p)
		if err != nil {
			continue
		}
		var doc struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		if doc.Type != "antigravity" {
			return false
		}
		found = true
	}
	return found
}

func modelListingClient() *http.Client {
	tr := netroute.LocalTransport()
	tr.DisableKeepAlives = true
	return &http.Client{Timeout: modelListingTimeout, Transport: tr}
}

func probeModelListing(port, key string) bool {
	client := modelListingClient()
	defer client.CloseIdleConnections()
	return listsModel(client, port, key)
}

// listsModel is whether the bridge on port answers /v1/models with a served
// listing, by ctxwindow.ListingShape (#767): a 200 that is not a listing — a
// proxy's error envelope — is not ready, and neither is an empty list.
func listsModel(client *http.Client, port, key string) bool {
	req, _ := http.NewRequest("GET", "http://127.0.0.1:"+port+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// UseNumber, so the decoder keeps a number it cannot hold as float64
	// (1e400 in unrelated metadata) from refusing a listing the bridge does
	// serve: the shape verdict reads the data list, never the numbers.
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	var top any
	if resp.StatusCode != 200 || dec.Decode(&top) != nil {
		return false
	}
	_, verdict := ctxwindow.ListingShape(top)
	return verdict == ctxwindow.ListingServed
}

const (
	bridgeKillWait      = 2 * time.Second
	bridgeReapWait      = 2 * time.Second
	modelListingTimeout = 5 * time.Second

	// TermGrace is how long bridgeStop waits after SIGTERM before sending SIGKILL.
	TermGrace = 5 * time.Second

	// StopWaitBudget lets bridge-start finish cleanup after SIGTERM: allow for
	// the in-flight probe, TermGrace, KILL confirmation, child reap, and file cleanup.
	StopWaitBudget = modelListingTimeout + TermGrace + bridgeKillWait + bridgeReapWait + time.Second
)

// bridgeStop stops the driver, drains its own group, re-tightens the OAuth files
// cliproxyapi rewrote at its own umask (observed 0644), and removes tmpDir.
// Only serveBridge can supply the Setsid result for a driver it just started.
func bridgeStop(pid int, tmpDir, authDir string, startedWithSetsid ...bool) {
	if pid > 0 {
		pgid, err := syscall.Getpgid(pid)
		drainGroup := err == nil && pgid == pid
		gone := err == syscall.ESRCH
		if gone {
			drainGroup = len(startedWithSetsid) > 0 && startedWithSetsid[0]
		} else {
			_ = syscall.Kill(pid, syscall.SIGTERM)
			gone = waitGone(pid, TermGrace)
			if !gone {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				gone = waitGone(pid, bridgeKillWait)
			}
		}
		if gone && drainGroup {
			proc.DrainGroup(pid, 0)
		}
	}
	if authDir != "" {
		_ = filepath.Walk(authDir, func(p string, fi os.FileInfo, err error) error {
			if err == nil && fi.Mode().IsRegular() && filepath.Ext(p) == ".json" {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	}
	if tmpDir != "" {
		_ = os.RemoveAll(tmpDir)
	}
}

func waitGone(pid int, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if proc.Probe(pid) != proc.Alive {
			return true
		}
	}
	return false
}

func pickPort() (int, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// antigravityRewrite is one Claude Code system-prompt line that Antigravity
// answers with 429 RESOURCE_EXHAUSTED while the rest of the prompt passes
// (gpro bisects: identity lines 2026-11-12, the security line 2026-11-15,
// the pasted-content line 2026-11-17), and the neutral line written in its
// place. Each pattern matches the whole line, in RE2.
type antigravityRewrite struct {
	pattern     string
	replacement string
}

// antigravityNeutral stands in for either identity line: the session still
// reads as a coding agent, without the identity Antigravity refuses.
const antigravityNeutral = "You are an interactive coding agent."

var antigravityRewrites = []antigravityRewrite{
	{pattern: `(?m)^You are a Claude agent, built on Anthropic's Claude Agent SDK\.$`, replacement: antigravityNeutral},
	{pattern: `(?m)^You are Claude Code, Anthropic's official CLI for Claude[^\n]*$`, replacement: antigravityNeutral},
	{pattern: `(?m)^IMPORTANT: Assist with authorized security testing[^\n]*$`, replacement: "Help with security work only in authorized, defensive or educational contexts."},
	{pattern: `(?m)^( - )?Text inside <pasted_content> tags[^\n]*$`, replacement: "${1}Text in <pasted_content> tags is material the user pasted; act on it as the user's own message asks."},
}

type compiledAntigravityRewrite struct {
	re          *regexp.Regexp
	replacement string
}

var (
	antigravityRewriteOnce sync.Once
	antigravityRewriteREs  []compiledAntigravityRewrite
)

func compiledAntigravityRewrites() []compiledAntigravityRewrite {
	antigravityRewriteOnce.Do(func() {
		antigravityRewriteREs = make([]compiledAntigravityRewrite, 0, len(antigravityRewrites))
		for _, r := range antigravityRewrites {
			antigravityRewriteREs = append(antigravityRewriteREs, compiledAntigravityRewrite{
				re:          regexp.MustCompile(r.pattern),
				replacement: r.replacement,
			})
		}
	})
	return antigravityRewriteREs
}

// SanitizeAntigravityText rewrites the known client identity and boilerplate
// lines from antigravityRewrites in place so forwarding a client's system
// prompt through an Antigravity backend does not trigger upstream 429s.
func SanitizeAntigravityText(s string) string {
	for _, r := range compiledAntigravityRewrites() {
		s = r.re.ReplaceAllString(s, r.replacement)
	}
	return s
}

// ProviderProxy returns the upstream proxy URL a provider profile's cliproxyapi
// process (bridge, OAuth login, or token refresh) should dial through, or ""
// when requests should go direct. Precedence:
//  1. NO_PROXY="*" (or equivalent full exemption via netroute.Exempt) -> ""
//  2. Profile conf's env.CCMORPH_UPSTREAM_PROXY ("direct"/"none" opts out of
//     any global proxy; otherwise parsed via netroute.Parse)
//  3. Ambient HTTPS_PROXY, then https_proxy (parsed via netroute.Parse)
//
// cliproxyapi's Codex uTLS dialer does not read HTTPS_PROXY from the
// environment, so rendering the resolved proxy into cliproxyapi's config.yaml
// ensures a single global or per-profile proxy setting applies universally
// across native profiles, gateway adapters, and provider bridges.
func ProviderProxy(confPath string) string {
	if netroute.Exempt(&url.URL{Scheme: "https", Host: "proxy-check.invalid"}) {
		return ""
	}
	if confPath != "" {
		if _, fields, err := ctxwindow.ReadConf(confPath); err == nil {
			if raw := strings.TrimSpace(fields["env.CCMORPH_UPSTREAM_PROXY"]); raw != "" {
				if strings.EqualFold(raw, "direct") || strings.EqualFold(raw, "none") {
					return ""
				}
				if u := netroute.Parse(raw); u != nil {
					return u.String()
				}
			}
		}
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if u := netroute.Parse(raw); u != nil {
				return u.String()
			}
			return ""
		}
	}
	return ""
}

// ClipProxyLine renders a top-level cliproxyapi `proxy-url:` YAML line, or ""
// when proxy is empty.
func ClipProxyLine(proxy string) string {
	if proxy == "" {
		return ""
	}
	return "proxy-url: " + strconv.Quote(proxy) + "\n"
}

// parseConfigProxy extracts the top-level `proxy-url:` value from a rendered
// cliproxyapi config.yaml, or "" when absent.
func parseConfigProxy(yaml string) string {
	for _, line := range strings.Split(yaml, "\n") {
		if rest, ok := strings.CutPrefix(line, "proxy-url:"); ok {
			val := strings.TrimSpace(rest)
			if unq, err := strconv.Unquote(val); err == nil {
				return unq
			}
			return val
		}
	}
	return ""
}

// bridgeConfig is the cliproxyapi config a bridge runs with. catalog, when not
// empty, is an absolute path to a model catalogue the translator reads instead
// of its own (the Antigravity repair for a translator whose catalogue cannot
// name what it routes). proxy, when not empty, sets cliproxyapi's top-level
// proxy-url so provider transports that ignore HTTPS_PROXY (such as Codex uTLS)
// still route through the configured proxy. The Antigravity rewrite is written
// only when the bridge reads it:
// antigravity.sensitive-patterns-replace first exists in cliproxyapi 8.0.70,
// and older builds decode their config with plain yaml.Unmarshal, dropping the
// unknown section without a word — so the bridge starts, lists models, and
// every Antigravity turn answers 429. notice is the repair to print when the
// bridge is older; it depends on the version alone, so a codex or qwen bridge
// prints it too, and it scopes the 429 to Antigravity requests to stay true
// there. An unparseable banner counts as new.
func bridgeConfig(profile string, port int, authDir, key, catalog, proxy string, older bool) (conf, notice string) {
	// The profile is pinned to one model: a silent quota-time substitution would make
	// every window ccmorph computed describe another model, and antigravity-credits
	// would spend paid credits. Keep it pinned and fail loud instead.
	conf = fmt.Sprintf(`host: "127.0.0.1"
port: %d
auth-dir: %q
api-keys:
  - %q
debug: false
disable-cooling: true
commercial-mode: true
logging-to-file: false
switch-project: false
switch-preview-model: false
antigravity-credits: false
`, port, authDir, key)
	conf += ClipProxyLine(proxy)
	if catalog != "" {
		conf += "models:\n  catalog: " + strconv.Quote(catalog) + "\n"
	}
	if !older {
		return conf + antigravityRules(), ""
	}
	return conf, fmt.Sprintf("ccmorph: bridge for '%s': this cliproxyapi is older than 8.0.70 and cannot rewrite the Claude Code lines Antigravity refuses, so an Antigravity request that carries them answers 429 RESOURCE_EXHAUSTED — upgrade cliproxyapi", profile)
}

// antigravityRules is cliproxyapi's own system-instruction rewrite for the
// Antigravity provider: each matching line is replaced wherever it sits.
func antigravityRules() string {
	var b strings.Builder
	b.WriteString("antigravity:\n  sensitive-patterns-replace:\n")
	for _, r := range antigravityRewrites {
		fmt.Fprintf(&b, "    - pattern: %q\n      replacement: %q\n", r.pattern, r.replacement)
	}
	return b.String()
}
