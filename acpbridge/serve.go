package acpbridge

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
)

var (
	supersededCheckInterval = 5 * time.Second
	supersededIdleGrace     = 30 * time.Second
)

func ensureServeWorkDir(tmp string) string {
	if tmp == "" {
		return ""
	}
	w := filepath.Join(tmp, "work")
	if os.MkdirAll(w, 0o700) != nil {
		return ""
	}
	return w
}

func takeBridgeKey(b Backend) string {
	key := os.Getenv("CCMORPH_BRIDGE_KEY")
	if key == "" && b.LegacyKeyEnv != "" {
		key = os.Getenv(b.LegacyKeyEnv)
	}
	_ = os.Unsetenv("CCMORPH_BRIDGE_KEY")
	if b.LegacyKeyEnv != "" {
		_ = os.Unsetenv(b.LegacyKeyEnv)
	}
	return key
}

func wantsSystemPromptAppend(b Backend) bool {
	for _, env := range b.SystemPromptEnv {
		if v, ok := os.LookupEnv(env); ok {
			return strings.EqualFold(strings.TrimSpace(v), "append")
		}
	}
	return false
}

// Serve runs `<driver> serve --port N --tmp <dir> [--<flag> path] [--bridge-state path]`.
func (s *Server) Serve(args []string) int {
	b := s.Backend
	name := b.name() + "-serve"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	port := fs.Int("port", 0, "loopback port (0 picks a free one)")
	tmp := fs.String("tmp", "", "scratch dir for ownership and isolated workdir")
	bin := fs.String(b.binaryFlag(), b.defaultBinary(), b.name()+" executable")
	bridgeState := fs.String("bridge-state", "", "bridge handle file to watch for supersession self-retirement")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	workDir := ensureServeWorkDir(*tmp)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, name+":", err)
		return 1
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	fmt.Printf("PORT=%d\n", ln.Addr().(*net.TCPAddr).Port)

	key := takeBridgeKey(b)
	baseCtx, cancelAll := context.WithCancel(sigCtx)
	defer cancelAll()

	s.Binary = *bin
	s.Key = key
	s.WorkDir = workDir
	s.BinaryID = bridge.CurrentCoreIdentity(s.Version)
	s.AppendClientSystem = wantsSystemPromptAppend(b)
	s.touchActivity()

	var conns, bg sync.WaitGroup
	superseded := make(chan struct{})
	defer func() {
		select {
		case <-superseded:
			if strings.Contains(filepath.Base(*tmp), bridge.BridgeScratchPrefix) {
				_ = os.RemoveAll(*tmp)
			}
		default:
		}
	}()
	defer s.Close()

	bg.Add(1)
	go func() { defer bg.Done(); s.Prewarm(baseCtx) }()

	srv := &http.Server{
		BaseContext: func(net.Listener) context.Context { return baseCtx },
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				conns.Add(1)
			case http.StateClosed, http.StateHijacked:
				conns.Done()
			}
		},
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if *bridgeState != "" && *tmp != "" {
		bg.Add(1)
		go func() {
			defer bg.Done()
			if watchSuperseded(baseCtx, *bridgeState, *tmp, s) {
				close(superseded)
			}
		}()
	}

	err = s.serveHTTP(baseCtx, superseded, srv, ln)
	cancelAll()
	conns.Wait()
	bg.Wait()
	if err != nil {
		fmt.Fprintln(os.Stderr, name+":", err)
		return 1
	}
	return 0
}

const signalShutdownTimeout = 2 * time.Second
const supersededShutdownTimeout = 30 * time.Second

func (s *Server) serveHTTP(ctx context.Context, superseded <-chan struct{}, srv *http.Server, ln net.Listener) error {
	result := make(chan error, 1)
	go func() { result <- srv.Serve(ln) }()
	wait := signalShutdownTimeout
	select {
	case err := <-result:
		return errors.Join(err, s.shutdownHTTP(srv, wait))
	case <-ctx.Done():
	case <-superseded:
		wait = supersededShutdownTimeout
	}
	if err := s.shutdownHTTP(srv, wait); err != nil {
		fmt.Fprintln(os.Stderr, s.Backend.name()+"-serve: shutdown:", err)
	}
	err := <-result
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) shutdownHTTP(srv *http.Server, wait time.Duration) error {
	s.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

func watchSuperseded(ctx context.Context, bridgeState, tmp string, s *Server) bool {
	ticker := time.NewTicker(supersededCheckInterval)
	defer ticker.Stop()
	var seenOwn bool
	var supersededAt time.Time
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			recorded, ok := bridge.BridgeRecordedTmp(bridgeState)
			if ok && recorded == tmp {
				seenOwn = true
				supersededAt = time.Time{}
				continue
			}
			if !seenOwn || !ok || !bridge.BridgeHoldersFree(tmp) {
				supersededAt = time.Time{}
				continue
			}
			if supersededAt.IsZero() {
				supersededAt = time.Now()
			}
			inFlight, lastActive := s.Activity()
			idleSince := supersededAt
			if lastActive.After(idleSince) {
				idleSince = lastActive
			}
			if inFlight == 0 && time.Since(idleSince) >= supersededIdleGrace {
				return true
			}
		}
	}
}
