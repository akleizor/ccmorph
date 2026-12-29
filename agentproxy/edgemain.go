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
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// EdgeMain is `ccmorph-core edge-proxy`: the Remote Control edge's proxy,
// started by `ccmorph-rc <route> --edge` (or by a bridge that brings up its
// own). Its configuration arrives through the environment, never argv; the
// route key itself arrives as a 0600 file that is deleted on read, so it is in
// neither the process table nor any environment. See the EdgeEnv constants
// for the configuration keys.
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
	if path := os.Getenv(EdgeEnvLog); path != "" {
		f, err := paths.OpenRegularFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
	p, err := Start(ca, Options{Listen: *listen, Edge: e, Dir: e.AgentsDir(), Profile: os.Getenv(EdgeEnvRouteProfile), Upstream: netroute.HTTPSProxy(os.Getenv), TLS: netroute.ExtraCAs(), Logf: func(f string, a ...any) {
		e.logf(f, a...)
		fmt.Fprintf(stderr, f+"\n", a...)
	}})
	if err != nil {
		return fail("%v", err)
	}
	done := make(chan struct{})
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, proc.TermSignals()...)
	defer signal.Stop(sig)
	e.Run(done, func() { sig <- syscall.SIGTERM })
	// The launcher waits for this line, not for the port: an old proxy still
	// on a fixed port answers there while this one could not bind it. A proxy
	// leasing its initial route also reports the upstream it leased.
	io.WriteString(stdout, FormatEdgeReady(os.Getpid(), p.Port()))
	if leaseRoute {
		io.WriteString(stdout, FormatEdgeUpstream(e.Upstream.String()))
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
	daemonCore := os.Getenv(EdgeEnvDaemonCore)
	rawUpstream := os.Getenv(EdgeEnvUpstream)
	leaseRoute := os.Getenv(EdgeEnvDaemonLease) == EdgeDaemonLeaseEnabled
	var upstream *url.URL
	if !leaseRoute {
		var err error
		upstream, err = url.Parse(rawUpstream)
		if err != nil || upstream.Host == "" {
			return nil, false, fmt.Errorf("%s is not a URL", EdgeEnvUpstream)
		}
	}
	keyFile := os.Getenv(EdgeEnvKeyFile)
	os.Unsetenv(EdgeEnvKeyFile)
	key, err := paths.ReadRegularFile(keyFile)
	if keyFile == "" || err != nil {
		return nil, false, fmt.Errorf("no route key file")
	}
	os.Remove(keyFile) // the key lives in memory only from here
	if leaseRoute && daemonCore == "" {
		return nil, false, fmt.Errorf("%s requires %s", EdgeEnvDaemonLease, EdgeEnvDaemonCore)
	}
	if caDir == "" {
		return nil, false, fmt.Errorf("--ca-dir is required")
	}
	parent, _ := strconv.Atoi(os.Getenv(EdgeEnvParentPID))
	tiers, err := edgeModelEnv(EdgeEnvTiers)
	if err != nil {
		return nil, false, err
	}
	modelMap, err := edgeModelEnv(EdgeEnvModelMap)
	if err != nil {
		return nil, false, err
	}
	daemon, err := edgeDaemonEnv(daemonCore, coreVersion)
	if err != nil {
		return nil, false, err
	}
	e := NewEdge(&Edge{
		Upstream: upstream, Key: strings.TrimSpace(string(key)), Tiers: tiers, ModelMap: modelMap,
		Inference: os.Getenv(EdgeEnvInference), Parent: parent, ParentStarted: os.Getenv(EdgeEnvParentStarted),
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
		state := os.Getenv(EdgeEnvDaemonState)
		profiles := os.Getenv(EdgeEnvDaemonProfiles)
		if state == "" || profiles == "" {
			return nil, fmt.Errorf("%s and %s are required with %s", EdgeEnvDaemonState, EdgeEnvDaemonProfiles, EdgeEnvDaemonCore)
		}
		daemon = &DaemonConfig{Core: daemonCore, CoreVersion: coreVersion, StateDir: state, Profiles: profiles,
			RouteProfile: os.Getenv(EdgeEnvRouteProfile), Model: os.Getenv(EdgeEnvRouteModel)}
	}
	return daemon, nil
}
