package shim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

func fail(msg string) int {
	fmt.Fprintln(os.Stderr, msg)
	return 1
}

// listenFn binds the shim's loopback port; a test may replace it to build a
// server without a socket.
var listenFn = net.Listen

// Options is one shim's command line.
type Options struct {
	Port                                        int
	Target                                      string
	Budget                                      *budget.TicketBudget // direct paid boundary
	Guarded                                     bool                 // translated front; allowance lives downstream
	PreserveIDs, RandomDeviceID, RetryTransport bool
	EnsureModel                                 func(ctx context.Context, model string) error // in-process model preparation
}

// Listen builds the server for o, reading its settings through getenv, and binds
// its loopback port. The caller serves it: the stock binary in its own process,
// the adapter inside its own.
func Listen(h Hooks, o Options, getenv func(string) string) (*http.Server, net.Listener, error) {
	var err error
	s := NewServer(o.Target)
	s.Hooks = h
	if s.transport.Stall, err = wire.EnvSeconds(getenv, "CCMORPH_STALL_TIMEOUT", 0); err != nil {
		return nil, nil, fmt.Errorf("shim: %w", err)
	}
	if s.transport.RetryBase, err = wire.EnvSeconds(getenv, "CCMORPH_RETRY_BASE", 0.5); err != nil {
		return nil, nil, fmt.Errorf("shim: %w", err)
	}
	s.transport.Upstream = netroute.Parse(getenv("CCMORPH_UPSTREAM_PROXY"))
	if err := configureListenBudget(s, o, getenv); err != nil {
		return nil, nil, err
	}
	s.setClients()
	if spec := getenv("CCMORPH_MODEL_ROUTE"); spec != "" {
		if s.Routes, err = newModelRoutes(spec, s.transport.remote); err != nil {
			return nil, nil, fmt.Errorf("shim: %w", err)
		}
		if o.EnsureModel != nil {
			s.Routes.ensureFn = o.EnsureModel
		}
	}
	if raw := getenv("CCMORPH_INBOUND"); raw != "" {
		in, err := parseInbound(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("shim: CCMORPH_INBOUND: %w", err)
		}
		s.Inbound = in
	}
	if err := configureListenMask(s, getenv); err != nil {
		return nil, nil, err
	}
	s.policy.PreserveIDs, s.policy.RandomDeviceID, s.policy.RetryTransport = o.PreserveIDs, o.RandomDeviceID, o.RetryTransport
	s.policy.KeepAdvisor = wire.EngineBool(getenv("CCMORPH_KEEP_ADVISOR"))
	if s.policy.RetryTransport {
		s.policy.Breaker = NewBreaker()
	}
	// Loopback only; no reverse lookup of the name (it can stall startup on macOS).
	ln, err := listenFn("tcp4", "127.0.0.1:"+strconv.Itoa(o.Port))
	if err != nil {
		return nil, nil, fmt.Errorf("shim: %w", err)
	}
	srv := &http.Server{Handler: s, ErrorLog: nil, ReadHeaderTimeout: 10 * time.Second}
	srv.RegisterOnShutdown(s.CloseIdleConnections)
	return srv, ln, nil
}

func configureListenBudget(s *Server, o Options, getenv func(string) string) error {
	b := o.Budget
	if b == nil && !o.Guarded {
		var err error
		if b, err = budget.ParseTicketBudgetFromGetenv(getenv); err != nil {
			return fmt.Errorf("shim: %w", err)
		}
	}
	if b != nil {
		s.policy.Budget = NewLaunchAllowance(b)
	}
	s.policy.Guarded = o.Guarded || b != nil
	return nil
}

func configureListenMask(s *Server, getenv func(string) string) error {
	switch v := strings.TrimSpace(getenv("CCMORPH_MASK")); v {
	case "", "0", "off":
		return nil
	case "1", "on":
		key, err := maskKey()
		if err != nil {
			return fmt.Errorf("gateway-shim: masking key: %w", err)
		}
		if s.mask, err = newMasker(key, getenv("CCMORPH_MASK_COMMANDS")); err != nil {
			return fmt.Errorf("gateway-shim: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("gateway-shim: CCMORPH_MASK must be 1 or 0, got %q", v)
	}
}

var pidRE = regexp.MustCompile(`^[0-9]+$`)

// Main is the shim's command line: `<port> <target> [flags]`, or the report,
// outcome and translator-user-agent subcommands. A private main supplies its
// Hooks; the stock binary passes none.
func Main(h Hooks) int {
	argv := os.Args
	if len(argv) > 1 {
		switch argv[1] {
		case "report":
			return runReport(argv)
		case "outcome":
			if len(argv) != 4 {
				return fail(fmt.Sprintf("usage: %s outcome <task> accepted|rejected|escalated|parked", argv[0]))
			}
			if err := recordOutcome(argv[2], argv[3]); err != nil {
				return fail(err.Error())
			}
			return 0
		case "translator-user-agent":
			if h.TranslatorUserAgent != nil {
				fmt.Println(h.TranslatorUserAgent())
			} else {
				fmt.Println()
			}
			return 0
		}
	}
	return runShim(h, argv)
}

func runReport(argv []string) int {
	rest := argv[2:]
	days := -1.0
	if len(rest) == 0 {
		days = 1
	} else if len(rest) == 2 && rest[0] == "--days" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(rest[1]), 64); err == nil {
			days = f
		}
	}
	if !(days > 0) {
		return fail(fmt.Sprintf("usage: %s report [--days N]", argv[0]))
	}
	if err := report(days); err != nil {
		return fail(err.Error())
	}
	return 0
}

type shimArgs struct {
	options   Options
	parentPID []string
}

func parseShimArgs(argv []string) (shimArgs, string) {
	// Flags are position-free so the "<port> <target>" call form keeps working.
	var args []string
	flags := map[string]bool{}
	for _, a := range argv[1:] {
		if strings.HasPrefix(a, "--") {
			flags[a] = true
		} else {
			args = append(args, a)
		}
	}
	var parentPID []string
	unknown := false
	for f := range flags {
		switch {
		case f == "--preserve-tool-ids", f == "--random-device-id", f == "--retry-transport":
		case strings.HasPrefix(f, "--parent-pid="):
			parentPID = append(parentPID, strings.TrimPrefix(f, "--parent-pid="))
		default:
			unknown = true
		}
	}
	if unknown || len(args) != 2 || len(parentPID) > 1 || (len(parentPID) == 1 && !pidRE.MatchString(parentPID[0])) {
		return shimArgs{}, fmt.Sprintf("usage: %s <port> <target> [--preserve-tool-ids] [--random-device-id] "+
			"[--retry-transport] [--parent-pid=<pid>]", argv[0])
	}
	port, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil {
		return shimArgs{}, fmt.Sprintf("shim: invalid port %q", args[0])
	}
	return shimArgs{
		options: Options{Port: port, Target: args[1], PreserveIDs: flags["--preserve-tool-ids"],
			RandomDeviceID: flags["--random-device-id"], RetryTransport: flags["--retry-transport"]},
		parentPID: parentPID,
	}, ""
}

func runShim(h Hooks, argv []string) int {
	args, msg := parseShimArgs(argv)
	if msg != "" {
		return fail(msg)
	}
	tb, err := budget.ParseTicketBudget(os.LookupEnv)
	if err != nil {
		return fail(err.Error())
	}
	args.options.Budget = tb
	srv, ln, err := Listen(h, args.options, os.Getenv)
	if err != nil {
		return fail(err.Error())
	}
	ctx, stop := signal.NotifyContext(context.Background(), proc.TermSignals()...)
	defer stop()
	routes := serverRoutes(srv)
	if routes != nil {
		routes.life.ctx, routes.life.cancel = context.WithCancel(ctx)
		defer routes.life.cancel()
	}
	parentGone := watchShimParent(ctx, args.parentPID)
	// Every shim start runs closed-day compaction in the background, so it
	// never waits on a manual report (#513).
	MoveFlatRowsAsync()
	fmt.Printf("shim :%d -> %s\n", ln.Addr().(*net.TCPAddr).Port, args.options.Target)
	result := make(chan error, 1)
	go func() { result <- srv.Serve(ln) }()
	select {
	case err := <-result:
		return fail(errors.Join(err, shutdownShim(srv)).Error())
	case <-ctx.Done():
	case <-parentGone:
	}
	stopErr := shutdownShim(srv)
	if err := <-result; !errors.Is(err, http.ErrServerClosed) {
		return fail(errors.Join(err, stopErr).Error())
	}
	if stopErr != nil {
		fmt.Fprintln(os.Stderr, "shim:", stopErr)
	}
	return 0
}

// An orphan must exit promptly even if a stream is still open.
const shimShutdownTimeout = 500 * time.Millisecond

func serverRoutes(srv *http.Server) *ModelRoutes {
	if s, ok := srv.Handler.(*Server); ok {
		return s.Routes
	}
	return nil
}

func shutdownShim(srv *http.Server) error {
	routes := serverRoutes(srv)
	if routes != nil && routes.life.cancel != nil {
		routes.life.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), shimShutdownTimeout)
	defer cancel()
	err := srv.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, srv.Close())
	}
	routes.waitForPreparation()
	return err
}

func watchShimParent(ctx context.Context, parentPID []string) <-chan struct{} {
	if len(parentPID) != 1 {
		return nil
	}
	parentGone := make(chan struct{})
	// Die with the launcher even under SIGKILL, which no in-process cleanup can cover.
	watched, _ := strconv.Atoi(parentPID[0])
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if proc.Probe(watched) != proc.Alive {
					close(parentGone)
					return
				}
			}
		}
	}()
	return parentGone
}
