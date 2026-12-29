package agentproxy

import (
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util/budget"
)

// EdgeMain is `ccmorph-core edge-proxy`: the Remote Control edge's proxy,
// started by `ccmorph-rc <route> --edge` (or by a bridge that brings up its
// own). Its configuration arrives through the environment, never argv; the
// route key itself arrives as a 0600 file that is deleted on read, so it is in
// neither the process table nor any environment:
//
//	RC_UPSTREAM        route endpoint (the adapter's loopback URL or the profile's base_url)
//	RC_KEY_FILE        route credential file, removed once read
//	RC_PARENT_PID      pid to follow; the proxy shuts down when it disappears
//	RC_PARENT_STARTED  that process's start (ccmorph-rc's proc_started): which edge a handoff is for
//	RC_LOG             optional path; one line per request, method and path only
//	RC_TIERS           optional JSON {alias: model}: tiers the config pinned (rc-hosts)
//	RC_MODEL_MAP       optional JSON {model: model}: exact-ID overrides (profile model_map)
//	RC_INFERENCE       optional path of the switch file; the state is read beside it (edge.go)
//	RC_DAEMON_CORE     optional ccmorph-core path: daemon lease capability for handoffs
//	RC_DAEMON_STATE    daemon state directory (with RC_DAEMON_CORE)
//	RC_DAEMON_PROFILES daemon profile directories (with RC_DAEMON_CORE)
//	RC_ROUTE_PROFILE   route profile name for the daemon's initial lease
//	RC_ROUTE_MODEL     route default model for the daemon's initial lease
//	RC_DAEMON_LEASE    "1" leases the initial route from the daemon instead of RC_UPSTREAM
//
// The flags: --listen <host:port> and --ca-dir <dir> (the CA kept there, made
// on first use).
//
// Once it listens, with what it holds published, it prints one line on stdout,
// `READY pid=<its pid> port=<port>`, which is what the launcher waits for.
func EdgeMain(args []string, coreVersion string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("edge-proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:0", "address to serve on")
	caDir := fs.String("ca-dir", "", "directory the proxy's CA is kept in")
	if fs.Parse(args) != nil {
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "edge-proxy: "+format+"\n", a...)
		return 1
	}
	if tb, err := budget.ParseTicketBudget(os.LookupEnv); err != nil {
		return fail("%v", err)
	} else if tb != nil {
		return fail("a shared edge cannot enforce a per-launch ticket; use ccmorph run <profile>")
	}
	e, leaseRoute, err := edgeFromEnv(*caDir, coreVersion)
	if err != nil {
		return fail("%v", err)
	}
	if path := os.Getenv("RC_LOG"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return fail("%v", err)
		}
		defer f.Close()
		e.Log = f
	}
	if err := os.MkdirAll(*caDir, 0o700); err != nil {
		return fail("%v", err)
	}
	ca, err := LoadEdgeCA(filepath.Clean(*caDir), func(f string, a ...any) {
		fmt.Fprintf(stderr, "edge-proxy: "+f+"\n", a...)
	})
	if err != nil {
		return fail("CA: %v", err)
	}
	// What this proxy holds (nothing yet, whatever one before it held) is
	// published before it listens, so it can never land over a take that a
	// request makes.
	if err := e.PublishHeld(); err != nil {
		return fail("held record: %v", err)
	}
	p, err := Start(ca, Options{Listen: *listen, Edge: e, Dir: e.AgentsDir(), Profile: os.Getenv("RC_ROUTE_PROFILE"), Upstream: netroute.HTTPSProxy(os.Getenv), Logf: func(f string, a ...any) {
		e.logf(f, a...)
		fmt.Fprintf(stderr, f+"\n", a...)
	}})
	if err != nil {
		return fail("%v", err)
	}
	done := make(chan struct{})
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sig)
	e.Run(done, func() { sig <- syscall.SIGTERM })
	// The launcher waits for this line, not for the port: an old proxy still
	// on a fixed port answers there while this one could not bind it. A proxy
	// leasing its initial route also reports the upstream it leased.
	fmt.Fprintf(stdout, "READY pid=%d port=%d\n", os.Getpid(), p.Port())
	if leaseRoute {
		fmt.Fprintf(stdout, "UPSTREAM %s\n", e.Upstream.String())
	}
	<-sig
	close(done)
	e.handoffs.cancelLeases()
	p.Close()
	e.Stop()
	e.ForgetHeld()
	return 0
}

func edgeFromEnv(caDir, coreVersion string) (*Edge, bool, error) {
	daemonCore := os.Getenv("RC_DAEMON_CORE")
	rawUpstream := os.Getenv("RC_UPSTREAM")
	leaseRoute := os.Getenv("RC_DAEMON_LEASE") == "1"
	var upstream *url.URL
	if !leaseRoute {
		var err error
		upstream, err = url.Parse(rawUpstream)
		if err != nil || upstream.Host == "" {
			return nil, false, fmt.Errorf("RC_UPSTREAM is not a URL")
		}
	}
	keyFile := os.Getenv("RC_KEY_FILE")
	os.Unsetenv("RC_KEY_FILE")
	key, err := os.ReadFile(keyFile)
	if keyFile == "" || err != nil {
		return nil, false, fmt.Errorf("no route key file")
	}
	os.Remove(keyFile) // the key lives in memory only from here
	if leaseRoute && daemonCore == "" {
		return nil, false, fmt.Errorf("RC_DAEMON_LEASE requires RC_DAEMON_CORE")
	}
	if caDir == "" {
		return nil, false, fmt.Errorf("--ca-dir is required")
	}
	parent, _ := strconv.Atoi(os.Getenv("RC_PARENT_PID"))
	tiers, err := edgeModelEnv("RC_TIERS")
	if err != nil {
		return nil, false, err
	}
	modelMap, err := edgeModelEnv("RC_MODEL_MAP")
	if err != nil {
		return nil, false, err
	}
	daemon, err := edgeDaemonEnv(daemonCore, coreVersion)
	if err != nil {
		return nil, false, err
	}
	e := NewEdge(&Edge{
		Upstream: upstream, Key: strings.TrimSpace(string(key)), Tiers: tiers, ModelMap: modelMap,
		Inference: os.Getenv("RC_INFERENCE"), Parent: parent, ParentStarted: os.Getenv("RC_PARENT_STARTED"),
		Daemon: daemon,
	})
	if leaseRoute {
		raw, err := e.AcquireRouteLease()
		if err != nil {
			return nil, false, err
		}
		u, err := parseRouteUpstream(raw)
		if err != nil {
			return nil, false, err
		}
		e.Upstream = u
	}
	return e, leaseRoute, nil
}

func parseRouteUpstream(upstream string) (*url.URL, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("daemon lease returned an invalid upstream %q", upstream)
	}
	return u, nil
}

func edgeModelEnv(name string) (map[string]string, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return nil, nil
	}
	models := stringMap([]byte(raw))
	if models == nil {
		return nil, fmt.Errorf("%s is not a JSON object", name)
	}
	return models, nil
}

func edgeDaemonEnv(daemonCore, coreVersion string) (*DaemonConfig, error) {
	var daemon *DaemonConfig
	if daemonCore != "" {
		state := os.Getenv("RC_DAEMON_STATE")
		profiles := os.Getenv("RC_DAEMON_PROFILES")
		if state == "" || profiles == "" {
			return nil, fmt.Errorf("RC_DAEMON_STATE and RC_DAEMON_PROFILES are required with RC_DAEMON_CORE")
		}
		daemon = &DaemonConfig{Core: daemonCore, CoreVersion: coreVersion, StateDir: state, Profiles: profiles,
			RouteProfile: os.Getenv("RC_ROUTE_PROFILE"), Model: os.Getenv("RC_ROUTE_MODEL")}
	}
	return daemon, nil
}
