package gatewayd

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

const serveUsage = "ccmorph serve [--listen host:port] [--token-file path] [--profiles list]"

type serveConfig struct {
	listen    string
	token     string
	noAuth    bool
	allowed   map[string]bool
	parentPID int
}

func readServeToken(tokenFile string, stderr io.Writer) (string, int) {
	if tokenFile == "" {
		return strings.TrimSpace(os.Getenv("CCMORPH_SERVE_TOKEN")), 0
	}
	raw, err := paths.ReadRegularFile(tokenFile)
	if err != nil {
		fmt.Fprintf(stderr, "ccmorph: serve: read --token-file: %v\n", err)
		return "", 1
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		fmt.Fprintln(stderr, "ccmorph: serve: --token-file is empty")
		return "", 1
	}
	return token, 0
}

func parseAllowedProfiles(raw string, stderr io.Writer) (map[string]bool, int) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, 0
	}
	allowed := map[string]bool{}
	for _, part := range strings.Split(trimmed, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !profile.ValidName(name) {
			fmt.Fprintf(stderr, "ccmorph: serve: invalid profile name %q\n", name)
			return nil, 2
		}
		allowed[name] = true
	}
	if len(allowed) == 0 {
		fmt.Fprintln(stderr, "ccmorph: serve: --profiles named no profiles")
		return nil, 2
	}
	return allowed, 0
}

func parseServeArgs(args []string, stderr io.Writer) (serveConfig, int) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:0", "address to listen on")
	tokenFile := fs.String("token-file", "", "file containing the gateway bearer/x-api-key token")
	noAuth := fs.Bool("no-auth", false, "disable authentication (loopback --listen only)")
	profilesFlag := fs.String("profiles", "", "comma-separated allowlist of profiles to expose (default: all)")
	parentPID := fs.Int("parent-pid", 0, "exit when this process disappears")
	if err := fs.Parse(args); err != nil {
		return serveConfig{}, 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ccmorph: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintf(stderr, "usage: %s\n", serveUsage)
		return serveConfig{}, 2
	}
	if *parentPID < 0 {
		fmt.Fprintln(stderr, "ccmorph: serve: --parent-pid must be non-negative")
		return serveConfig{}, 2
	}
	token, rc := readServeToken(*tokenFile, stderr)
	if rc != 0 {
		return serveConfig{}, rc
	}
	allowed, rc := parseAllowedProfiles(*profilesFlag, stderr)
	if rc != 0 {
		return serveConfig{}, rc
	}
	return serveConfig{
		listen:    *listen,
		token:     token,
		noAuth:    *noAuth,
		allowed:   allowed,
		parentPID: *parentPID,
	}, 0
}

func watchParentPID(pid int, stop <-chan struct{}) <-chan struct{} {
	return watchParentPIDWithStart(pid, stop, proc.StartToken)
}

func watchParentPIDWithStart(pid int, stop <-chan struct{}, readStart func(int) (string, bool)) <-chan struct{} {
	if pid <= 0 {
		return nil
	}
	ch := make(chan struct{})
	started, _ := readStart(pid)
	go proc.WatchParent(pid, started, readStart, 500*time.Millisecond, stop, func() { close(ch) })
	return ch
}

// ServeIO runs `ccmorph serve`: a multi-profile Anthropic Messages HTTP gateway
// exposing locally configured profiles (apikey, provider, proxy, sub, token)
// under /p/<profile>/<path> behind a single bearer/x-api-key token, while also
// hosting the local Unix-socket daemon for `ccmorph run` sessions.
func ServeIO(stateDir, profileDirs, core, coreVersion string, args []string, stdout, stderr io.Writer, stopCh <-chan struct{}) int {
	return serveIO(ServerConfig{StateDir: stateDir, ProfileDirs: profileDirs, Core: core, CoreVersion: coreVersion}, args, stdout, stderr, stopCh)
}

func serveIO(serverCfg ServerConfig, args []string, stdout, stderr io.Writer, stopCh <-chan struct{}) int {
	cfg, rc := parseServeArgs(args, stderr)
	if rc != 0 {
		return rc
	}

	logf := func(format string, a ...any) {
		fmt.Fprintf(stderr, format+"\n", a...)
	}
	serverCfg.Supervised, serverCfg.Logf = true, logf
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, proc.TermSignals()...)
	defer signal.Stop(sig)

	ds := NewServer(serverCfg)
	defer ds.Close()

	gw, err := agentproxy.StartGateway(agentproxy.GatewayOptions{
		Listen:               cfg.listen,
		Token:                cfg.token,
		AllowUnauthenticated: cfg.noAuth,
		AllowedProfiles:      cfg.allowed,
		Resolve:              ds.resolveTarget,
		ConfDir:              serverCfg.StateDir,
		Upstream:             netroute.HTTPSProxy(os.Getenv),
		TLS:                  netroute.ExtraCAs(),
		Logf:                 logf,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ccmorph: serve: %v\n", err)
		return 1
	}
	defer gw.Close()
	defer ds.CancelRoutes()

	if err := ds.StartControl(); err != nil {
		logf("ccmorph: serve: control socket disabled (%v)", err)
	}

	fmt.Fprintf(stdout, "READY pid=%d addr=%s\n", os.Getpid(), gw.Addr())

	watchStop := make(chan struct{})
	defer close(watchStop)
	parentDone := watchParentPID(cfg.parentPID, watchStop)

	select {
	case <-sig:
	case <-parentDone:
	case <-stopCh:
	case <-ds.Done():
		return 1
	}
	return 0
}
