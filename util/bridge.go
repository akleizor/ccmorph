package util

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/proc"
)

// bridgeStart is `util bridge-start <profile> <cliproxyapi> <auth dir> <log>`: run
// a provider profile's cliproxyapi on a loopback port with a fresh inbound key and
// print PID=, PORT=, KEY= and TMPDIR= once it serves. The bridge is left running;
// bridge-stop retires it.
func bridgeStart(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 4 {
		return 2
	}
	profile, bin, authDir, logPath := args[0], args[1], args[2], args[3]
	fail := func(msg string) int { fmt.Fprintln(errw, "ccmorph: "+msg); return 1 }
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return 1
	}
	key := hex.EncodeToString(raw)
	tmp, err := os.MkdirTemp(os.Getenv("TMPDIR"), "ccmorph-bridge-"+strconv.Itoa(os.Getuid())+"-")
	if err != nil {
		return 1
	}
	_ = os.Chmod(tmp, 0o700)
	port, err := pickPort()
	if err != nil {
		os.RemoveAll(tmp)
		return 1
	}
	// A provider profile whose conf names agy is served by this binary's own
	// adapter instead of cliproxyapi: one loopback endpoint that turns each
	// request into an `agy -p` turn. Readiness, lifetime and the printed
	// contract are the bridge's, so the launcher and router see no difference.
	if ProviderOf(providerConf(profile, authDir)) == "agy" {
		return startAgyBridge(profile, port, key, tmp, logPath, out, errw)
	}
	// The Antigravity rewrite is gated on the bridge that understands it. Read
	// the version once, from the binary about to start, before rendering.
	banner := ClipBanner(bin)
	conf := filepath.Join(tmp, "config.yaml")
	// 8.0.76-akleizor.7's own embedded catalogue carries 14 Antigravity models
	// while its translator routes 22, and its remote refresh registers only the
	// ten it last saw; the catalogue below is the wider list, so the bridge is
	// started on it. Only a bridge whose sign-ins are all Antigravity takes it:
	// models.catalog replaces the whole catalogue, and a mixed bridge would
	// blank its other providers' sections.
	catalog := ""
	if antigravityOnly(authDir) {
		if p := filepath.Join(tmp, "antigravity-models.json"); os.WriteFile(p, antigravityCatalogJSON, 0o600) == nil {
			catalog = p
		}
	}
	yaml, notice := bridgeConfig(profile, port, authDir, key, banner, catalog)
	if notice != "" {
		fmt.Fprintln(errw, notice)
	}
	if err := os.WriteFile(conf, []byte(yaml), 0o600); err != nil {
		os.RemoveAll(tmp)
		return fail("bridge for '" + profile + "': cannot write its config " + conf + ": " + err.Error())
	}
	logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		logf, _ = os.Open(os.DevNull)
	}
	cmd := exec.Command(bin, "-config", conf)
	// SharedBridge owns this process, not the job whose launch happened to start it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "AGENT_DISPATCH_JOB=")
	})
	cmd.Stdout, cmd.Stderr = logf, logf
	startErr := cmd.Start()
	logf.Close()
	if startErr != nil {
		os.RemoveAll(tmp)
		return fail("bridge for '" + profile + "' exited before becoming ready")
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	// A bound port is not a ready router: it listens before its model catalogue
	// loads, and a fresh login (antigravity) answers 200 with no models while it
	// registers them. Only a 200 naming a model is ready: the launch's picker and
	// sizer read this listing once. No proxy: an ambient HTTPS_PROXY answers for
	// loopback while the bridge is fine.
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-died:
			bridgeStop(cmd.Process.Pid, tmp, authDir)
			return fail("bridge for '" + profile + "' exited before becoming ready")
		default:
		}
		if listsModel(strconv.Itoa(port), key) {
			break
		}
		if !time.Now().Before(deadline) {
			bridgeStop(cmd.Process.Pid, tmp, authDir)
			return fail(fmt.Sprintf("bridge for '%s' on port %d: /v1/models served no model within 30s", profile, port))
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintf(out, "PID=%d\nPORT=%d\nKEY=%s\nTMPDIR=%s\n", cmd.Process.Pid, port, key, tmp)
	return 0
}

// providerConf is a profile's conf path from its auth directory:
// <root>/auth/<name> names <root>/<name>.conf.
func providerConf(profile, authDir string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(authDir)), profile+".conf")
}

// ProviderOf is a conf's provider key: "agy" routes the profile at this
// binary's agy adapter, anything else at cliproxyapi's bridge. "" when the
// conf cannot be read, which keeps the bridge path.
func ProviderOf(confPath string) string {
	fields, err := readConf(confPath)
	if err != nil {
		return ""
	}
	return fields["provider"]
}

// startAgyBridge runs this binary's agy adapter on port and prints the bridge
// contract once it lists a model. The process is detached in its own session,
// like a cliproxyapi bridge, so a hang-up on the launch that started it never
// reaches sessions that joined it; bridge-stop retires it.
func startAgyBridge(profile string, port int, key, tmp, logPath string, out, errw io.Writer) int {
	fail := func(msg string) int { fmt.Fprintln(errw, "ccmorph: "+msg); return 1 }
	agyPath, err := exec.LookPath("agy")
	if err != nil {
		os.RemoveAll(tmp)
		return fail("bridge for '" + profile + "': agy not found on PATH; install the Antigravity CLI")
	}
	core, err := os.Executable()
	if err != nil {
		os.RemoveAll(tmp)
		return 1
	}
	logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		logf, _ = os.Open(os.DevNull)
	}
	cmd := exec.Command(core, "agy-serve", "--port", strconv.Itoa(port), "--key", key, "--agy", agyPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "AGENT_DISPATCH_JOB=")
	})
	cmd.Stdout, cmd.Stderr = logf, logf
	startErr := cmd.Start()
	logf.Close()
	if startErr != nil {
		os.RemoveAll(tmp)
		return fail("bridge for '" + profile + "' exited before becoming ready")
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	// Readiness is the bridge's own rule: a listing that names a model.
	// `agy models` is one short CLI run, so the bound is a little wider than
	// cliproxyapi's 30 s.
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case <-died:
			os.RemoveAll(tmp)
			return fail("bridge for '" + profile + "' exited before becoming ready")
		default:
		}
		if listsModel(strconv.Itoa(port), key) {
			break
		}
		if !time.Now().Before(deadline) {
			_ = syscall.Kill(cmd.Process.Pid, syscall.SIGTERM)
			os.RemoveAll(tmp)
			return fail(fmt.Sprintf("bridge for '%s' on port %d: /v1/models served no model within 90s", profile, port))
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintf(out, "PID=%d\nPORT=%d\nKEY=%s\nTMPDIR=%s\n", cmd.Process.Pid, port, key, tmp)
	return 0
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
	for _, p := range SignInFiles(authDir) {
		raw, err := os.ReadFile(p)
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

// listsModel is whether the bridge on port answers /v1/models with a served
// listing, by ctxwindow.ListingShape (#767): a 200 that is not a listing — a
// proxy's error envelope — is not ready, and neither is an empty list.
func listsModel(port, key string) bool {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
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

// bridgeStop sends the bridge TERM, then KILL after 5s, then re-tightens the OAuth
// files cliproxyapi rewrote at its own umask (observed 0644) in authDir to the 0600
// SECURITY.md promises, and removes the rendered config dir tmpDir.
func bridgeStop(pid int, tmpDir, authDir string) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		if !waitGone(pid, 5*time.Second) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			waitGone(pid, 2*time.Second)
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

// bridgeConfig is the cliproxyapi config a bridge runs with. catalog, when not
// empty, is an absolute path to a model catalogue the translator reads instead
// of its own (the Antigravity repair for a translator whose catalogue cannot
// name what it routes). The Antigravity rewrite is written only when the bridge
// reads it:
// antigravity.sensitive-patterns-replace first exists in cliproxyapi 8.0.70,
// and older builds decode their config with plain yaml.Unmarshal, dropping the
// unknown section without a word — so the bridge starts, lists models, and
// every Antigravity turn answers 429. notice is the repair to print when the
// bridge is older; it depends on the version alone, so a codex or qwen bridge
// prints it too, and it scopes the 429 to Antigravity requests to stay true
// there. An unparseable banner counts as new.
func bridgeConfig(profile string, port int, authDir, key, banner, catalog string) (conf, notice string) {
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
	if catalog != "" {
		conf += "models:\n  catalog: " + strconv.Quote(catalog) + "\n"
	}
	if !BannerBelow(banner, 8, 0, 70) {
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
