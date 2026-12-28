package agyadapter

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
)

var (
	supersededCheckInterval = 5 * time.Second
	supersededIdleGrace     = 30 * time.Second
)

// Serve runs `ccmorph-driver-agy serve --port N --tmp <dir> [--agy path] [--bridge-state path]`.
func Serve(args []string) int {
	fs := flag.NewFlagSet("agy-serve", flag.ContinueOnError)
	port := fs.Int("port", 0, "loopback port (0 picks a free one)")
	tmp := fs.String("tmp", "", "scratch dir for ownership and isolated workdir")
	agy := fs.String("agy", "agy", "agy executable")
	bridgeState := fs.String("bridge-state", "", "bridge handle file to watch for supersession self-retirement")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	workDir := ""
	if *tmp != "" {
		if w := filepath.Join(*tmp, "work"); os.MkdirAll(w, 0o700) == nil {
			workDir = w
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	fmt.Printf("PORT=%d\n", ln.Addr().(*net.TCPAddr).Port)

	key := os.Getenv("CCMORPH_BRIDGE_KEY")
	if key == "" {
		key = os.Getenv("CCMORPH_AGY_KEY")
	}
	_ = os.Unsetenv("CCMORPH_BRIDGE_KEY")
	_ = os.Unsetenv("CCMORPH_AGY_KEY")

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	baseCtx, cancelAll := context.WithCancel(sigCtx)
	defer cancelAll()

	prompt, ok := os.LookupEnv("AGY_SYSTEM_PROMPT")
	if !ok {
		prompt = os.Getenv("CCMORPH_AGY_SYSTEM_PROMPT")
	}
	s := &Server{
		Agy:                *agy,
		Key:                key,
		WorkDir:            workDir,
		BinaryID:           util.CurrentCoreIdentity(),
		AppendClientSystem: strings.EqualFold(strings.TrimSpace(prompt), "append"),
	}
	s.touchActivity()

	var (
		conns              sync.WaitGroup
		bg                 sync.WaitGroup
		supersededShutdown atomic.Bool
	)
	defer func() {
		if supersededShutdown.Load() && *tmp != "" && strings.Contains(filepath.Base(*tmp), util.BridgeScratchPrefix) {
			_ = os.RemoveAll(*tmp)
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
		Handler: s.Handler(),
	}

	if *bridgeState != "" && *tmp != "" {
		bg.Add(1)
		go func() {
			defer bg.Done()
			watchSuperseded(baseCtx, *bridgeState, *tmp, s, srv, &supersededShutdown, cancelAll)
		}()
	}

	bg.Add(1)
	go func() {
		defer bg.Done()
		<-baseCtx.Done()
		s.BeginShutdown()
		_ = srv.Close()
	}()

	err = srv.Serve(ln)
	failed := err != nil && err != http.ErrServerClosed
	if failed {
		cancelAll()
		_ = srv.Close()
	}
	conns.Wait()
	bg.Wait()
	if failed {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	return 0
}

func watchSuperseded(ctx context.Context, bridgeState, tmp string, s *Server, srv *http.Server, flag *atomic.Bool, cancelAll context.CancelFunc) {
	ticker := time.NewTicker(supersededCheckInterval)
	defer ticker.Stop()
	var seenOwn bool
	var supersededAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recorded, ok := util.BridgeRecordedTmp(bridgeState)
			if ok && recorded == tmp {
				seenOwn = true
				supersededAt = time.Time{}
				continue
			}
			if !seenOwn || !ok || !util.BridgeHoldersFree(tmp) {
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
				flag.Store(true)
				drainCtx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
				_ = srv.Shutdown(drainCtx)
				drainCancel()
				cancelAll()
				return
			}
		}
	}
}
