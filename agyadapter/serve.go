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
	"github.com/akleizor/ccmorph/util/paths"
)

var (
	supersededCheckInterval = 5 * time.Second
	supersededIdleGrace     = 30 * time.Second
	// supersededTick, when a test sets it, replaces the watcher's ticker: each
	// value drives exactly one supersession check, and the watcher reads its
	// clock from the value itself — the same contract a real ticker's stamps
	// satisfy — so a driven pass sees exactly the moment the driver meant.
	// The watcher latches "recorded myself once" from the ticks it sees, and
	// the idle grace counts from the first pass that found the bridge
	// superseded with holders released, carried across later passes; a guard
	// for that must drive ticks and their times instead of racing wall-clock
	// windows a loaded runner blows through (#958: every macos run of the
	// supersession watcher failed exactly this way).
	supersededTick chan time.Time
)

// Serve is `ccmorph-core agy-serve --port N --tmp <dir> [--agy path]`: the
// loopback Anthropic endpoint backed by agy, printing PORT=<n> once it listens
// and serving until the process is signalled. bridge-start owns the process and
// reads that line, the same contract a cliproxyapi bridge meets. The inbound key
// arrives in CCMORPH_AGY_KEY, never argv, where the process table would show it;
// --tmp names this bridge's scratch dir in argv so a release can prove the pid
// still runs this bridge, and an empty work/ subdir inside it isolates agy's
// working directory from the daemon's own cwd.
func Serve(args []string) int {
	fs := flag.NewFlagSet("agy-serve", flag.ContinueOnError)
	port := fs.Int("port", 0, "loopback port (0 picks a free one)")
	tmp := fs.String("tmp", "", "this bridge's scratch dir, named in argv for ownership and empty workdir")
	agy := fs.String("agy", "agy", "agy executable")
	bridgeState := fs.String("bridge-state", "", "bridge handle file to watch for supersession self-retirement")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	workDir := ""
	if *tmp != "" {
		w := filepath.Join(*tmp, "work")
		if os.MkdirAll(w, 0o700) == nil {
			workDir = w
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	fmt.Printf("PORT=%d\n", ln.Addr().(*net.TCPAddr).Port)
	key := os.Getenv("CCMORPH_AGY_KEY")
	// agy and the tools it runs must not inherit the bridge's key: one holder
	// is enough, and the child process tree is not one.
	_ = os.Unsetenv("CCMORPH_AGY_KEY")
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	baseCtx, cancelAll := context.WithCancel(sigCtx)
	defer cancelAll()
	// conns counts net/http's own conn goroutines, which nothing else lets a
	// Serve caller join. The hook below is net/http's own observable
	// join point: StateNew fires on the goroutine running srv.Serve, before
	// the conn goroutine starts, and StateClosed/StateHijacked fire as the
	// conn goroutine's last act, after its handler returned (which for a
	// turn is after the child process group's TERM→KILL escalation confirmed
	// it gone, #1242) and after all socket and bookkeeping teardown. The
	// joins below therefore return only when no conn goroutine can touch the
	// server, the handler or a turn again. Every Serve caller ends in os.Exit
	// right after this return, and the race detector treats that exit as
	// writing all live memory: exiting with a conn goroutine still unwinding
	// — or joining one whose Add ran unsynchronized on the conn goroutine
	// itself, the pair a handler-level WaitGroup wrapper creates — is a
	// reported data race at exit and ends the -race child of
	// TestServeShutdownKillsTermIgnoringTurnGroup with status 66 (#1327).
	var conns sync.WaitGroup
	// bg joins Serve's own background goroutines (the ACP prewarm worker and the
	// signal closer): prewarm may hold an in-flight ACP process group (#1242),
	// and the signal closer's srv.Close sweep touches the server's conn state, so
	// both must finish before Serve returns into os.Exit.
	var bg sync.WaitGroup
	// Dot-prefixed so util.SignInFiles (which scans auth/*.json and skips dot
	// entries like .agy.bridge) never mistakes the session index for a sign-in.
	sessionStore := filepath.Join(paths.ProfileRoot(), "auth", ".agy-acp-sessions.json")
	s := &Server{
		Agy:                *agy,
		Key:                key,
		WorkDir:            workDir,
		SessionStorePath:   sessionStore,
		PathLog:            os.Stderr,
		BinaryID:           util.CurrentCoreIdentity(),
		AppendClientSystem: strings.EqualFold(strings.TrimSpace(os.Getenv("CCMORPH_AGY_SYSTEM_PROMPT")), "append"),
	}
	s.touchActivity()
	var supersededShutdown atomic.Bool
	// Remove our scratch dir AFTER s.Close() completes when retiring because a
	// newer ccmorph-core bridge superseded our handle (crash-safe retirement
	// even if every prior holder crashed or newer holders keep .users locked).
	defer func() {
		if supersededShutdown.Load() && *tmp != "" && strings.Contains(filepath.Base(*tmp), "ccmorph-bridge-") {
			_ = os.RemoveAll(*tmp)
		}
	}()
	defer s.Close()
	// Prewarm the shared multiplexed ACP client in the background so the first
	// turn skips agy's language-server cold boot; joining it in bg guarantees
	// SIGTERM reaps its process group before Serve returns.
	bg.Add(1)
	go func() {
		defer bg.Done()
		s.Prewarm(baseCtx)
	}()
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
			tick := (<-chan time.Time)(supersededTick)
			if tick == nil {
				ticker := time.NewTicker(supersededCheckInterval)
				defer ticker.Stop()
				tick = ticker.C
			}
			var seenOwn bool
			var supersededAt time.Time
			for {
				select {
				case <-baseCtx.Done():
					return
				case now := <-tick:
					if util.BridgeRecordsTmp(*bridgeState, *tmp) {
						seenOwn = true
						supersededAt = time.Time{}
						continue
					}
					// Never self-retire before this bridge has been recorded at
					// least once (e.g. while start() is still finishing).
					if !seenOwn || !util.BridgeSuperseded(*bridgeState, *tmp) {
						supersededAt = time.Time{}
						continue
					}
					// Keep serving as long as any live session holds this bridge's
					// per-instance .holders lock (even while idle between turns).
					if !util.BridgeHoldersFree(*tmp) {
						supersededAt = time.Time{}
						continue
					}
					if supersededAt.IsZero() {
						supersededAt = now
					}
					inFlight, lastActive := s.Activity()
					idleSince := supersededAt
					if lastActive.After(idleSince) {
						idleSince = lastActive
					}
					if inFlight == 0 && now.Sub(idleSince) >= supersededIdleGrace {
						supersededShutdown.Store(true)
						// Stop accepting new connections and drain any request that
						// raced in before cancelling baseCtx (no mid-stream kill).
						drainCtx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
						_ = srv.Shutdown(drainCtx)
						drainCancel()
						cancelAll()
						return
					}
				}
			}
		}()
	}
	bg.Add(1)
	go func() {
		defer bg.Done()
		<-baseCtx.Done()
		// Skip per-turn session/close RPCs once server shutdown begins:
		// defer s.Close() reaps the whole agy subprocess group right after
		// conns.Wait(), so spending 2s per cancelled turn on session/close
		// would burn bridgeStop's SIGTERM budget.
		s.BeginShutdown()
		// Signal cancels every active handler's context and stops accepting
		// new connections. Each handler owns its child process group's bounded
		// TERM→KILL escalation, and its conn goroutine only reaches the
		// StateClosed hook above after that handler returned, so the joins
		// below guarantee no turn outlives this process.
		_ = srv.Close()
	}()
	err = srv.Serve(ln)
	failed := err != nil && err != http.ErrServerClosed
	if failed {
		// The listener died on its own. Returning now would orphan a running
		// turn (#1242) and exit against the conn teardown the joins below are
		// for, so cancel the turns and force the conns shut first; the exit
		// code and report stay the same.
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
