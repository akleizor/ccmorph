package agyadapter

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

// Serve is `ccmorph-core agy-serve --port N --key K [--agy path]`: the
// loopback Anthropic endpoint backed by agy, printing PORT=<n> once it
// listens and serving until the process is signalled. bridge-start owns the
// process and reads that line, the same contract a cliproxyapi bridge meets.
func Serve(args []string) int {
	fs := flag.NewFlagSet("agy-serve", flag.ContinueOnError)
	port := fs.Int("port", 0, "loopback port (0 picks a free one)")
	key := fs.String("key", "", "inbound API key")
	agy := fs.String("agy", "agy", "agy executable")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	fmt.Printf("PORT=%d\n", ln.Addr().(*net.TCPAddr).Port)
	srv := &http.Server{Handler: (&Server{Agy: *agy, Key: *key}).Handler()}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, "agy-serve:", err)
		return 1
	}
	return 0
}
