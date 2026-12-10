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
	"sync"
	"syscall"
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
	var handlers sync.WaitGroup
	s := &Server{Agy: *agy, Key: key, WorkDir: workDir}
	defer s.Close()
	// Prewarm one ACP worker in the background so the first turn skips agy's
	// language-server cold boot; tracking it in handlers guarantees SIGTERM
	// reaps its process group before Serve returns.
	handlers.Add(1)
	go func() {
		defer handlers.Done()
		s.Prewarm(baseCtx)
	}()
	inner := s.Handler()
	srv := &http.Server{
		BaseContext: func(net.Listener) context.Context { return baseCtx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlers.Add(1)
			defer handlers.Done()
			inner.ServeHTTP(w, r)
		}),
	}
	go func() {
		<-baseCtx.Done()
		// Signal cancels every active handler's context and stops accepting
		// new connections. Each handler owns its child process group's bounded
		// TERM→KILL escalation, so handlers.Wait() below guarantees no turn
		// outlives this process.
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	handlers.Wait()
	return 0
}
