package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

// serve is `ccmorph serve`: a multi-profile Anthropic Messages HTTP gateway
// exposing locally configured profiles (apikey, provider, proxy, sub, token)
// under /p/<profile>/<path> behind a single bearer/x-api-key token.
func (l *launcher) serve(args []string) int {
	return l.serveIO(args, os.Stdout, os.Stderr, nil)
}

func (l *launcher) serveIO(args []string, stdout, stderr io.Writer, stopCh <-chan struct{}) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:0", "address to listen on")
	tokenFile := fs.String("token-file", "", "file containing the gateway bearer/x-api-key token")
	noAuth := fs.Bool("no-auth", false, "disable authentication (loopback --listen only)")
	profilesFlag := fs.String("profiles", "", "comma-separated allowlist of profiles to expose (default: all)")
	parentPID := fs.Int("parent-pid", 0, "exit when this process disappears")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ccmorph: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintf(stderr, "usage: %s\n", usageLine("serve"))
		return 2
	}
	if *parentPID < 0 {
		fmt.Fprintln(stderr, "ccmorph: serve: --parent-pid must be non-negative")
		return 2
	}

	var token string
	if *tokenFile != "" {
		raw, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintf(stderr, "ccmorph: serve: read --token-file: %v\n", err)
			return 1
		}
		token = strings.TrimSpace(string(raw))
		if token == "" {
			fmt.Fprintln(stderr, "ccmorph: serve: --token-file is empty")
			return 1
		}
	} else {
		token = strings.TrimSpace(os.Getenv("CCMORPH_SERVE_TOKEN"))
	}

	var allowed map[string]bool
	if raw := strings.TrimSpace(*profilesFlag); raw != "" {
		allowed = map[string]bool{}
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if !profile.ValidName(name) {
				fmt.Fprintf(stderr, "ccmorph: serve: invalid profile name %q\n", name)
				return 2
			}
			allowed[name] = true
		}
		if len(allowed) == 0 {
			fmt.Fprintln(stderr, "ccmorph: serve: --profiles named no profiles")
			return 2
		}
	}

	logf := func(format string, a ...any) {
		fmt.Fprintf(stderr, format+"\n", a...)
	}
	ds := newDaemonServer(l.dir, l.profileDirs, true, logf)
	if err := ds.StartControl(); err != nil {
		logf("ccmorph: serve: control socket disabled (%v)", err)
	}
	defer ds.Close()

	gw, err := agentproxy.StartGateway(agentproxy.GatewayOptions{
		Listen:               *listen,
		Token:                token,
		AllowUnauthenticated: *noAuth,
		AllowedProfiles:      allowed,
		Resolve:              ds.gatewayResolver(l),
		ConfDir:              l.dir,
		Upstream:             netroute.HTTPSProxy(os.Getenv),
		Logf:                 logf,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ccmorph: serve: %v\n", err)
		return 1
	}
	defer gw.Close()

	fmt.Fprintf(stdout, "READY pid=%d addr=%s\n", os.Getpid(), gw.Addr())

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)

	var parentDone <-chan struct{}
	if *parentPID > 0 {
		ch := make(chan struct{})
		parentDone = ch
		pid := *parentPID
		go func() {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				if proc.Probe(pid) == proc.Gone {
					close(ch)
					return
				}
				<-t.C
			}
		}()
	}

	select {
	case <-sig:
	case <-parentDone:
	case <-stopCh:
	case <-ds.Done():
		// A drain completed (socket unlinked, leases finished): exit so the
		// supervisor respawns serve on the upgraded binary.
	}
	return 0
}
