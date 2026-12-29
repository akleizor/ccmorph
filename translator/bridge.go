package translator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/proc"
)

// bridgeMissRefreshTTL bounds how often a missing/unlisted model triggers a
// synchronous GET /v1/models refresh on the hot /v1/messages path.
const bridgeMissRefreshTTL = 30 * time.Second

// The published bridge has one immutable connection and a changing catalog.
// Never reload the child YAML as an adapter config or discard replay metadata.
type bridgeCatalog struct {
	provider      string
	routes        atomic.Pointer[map[string]ModelRoute]
	lastRefreshNs atomic.Int64
	now           func() time.Time
}

func bridgeDialect(id, kind, owner, provider string) string {
	base := strings.ToLower(id[strings.LastIndexByte(id, '/')+1:])
	// A single account (notably Antigravity) can list both families.
	switch {
	case isGeminiModel(id):
		return "gemini"
	case base == "claude" || strings.HasPrefix(base, "claude-"):
		return "anthropic"
	case strings.HasPrefix(base, "codex") || strings.HasPrefix(base, "gpt-"):
		return "responses"
	}
	for _, hint := range []string{kind, owner, provider} {
		switch strings.ToLower(hint) {
		case "claude", "anthropic":
			return "anthropic"
		case "gemini", "google", "gemini-cli", "gemini-vertex", "aistudio", "antigravity":
			return "gemini"
		case "codex", "openai", "xai", "meta":
			return "responses"
		case "qwen", "kimi", "kimi-ai", "devin", "openai-compatible":
			return "chat"
		}
	}
	return "chat"
}

func (b *bridgeCatalog) route(ctx context.Context, c *snapshot, model string) ModelRoute {
	lookup := func() ModelRoute {
		if table := b.routes.Load(); table != nil {
			return (*table)[model]
		}
		return ModelRoute{}
	}
	if r := lookup(); r.Name != "" {
		return r
	}
	last := b.lastRefreshNs.Load()
	if last == 0 || b.now().UnixNano()-last >= int64(bridgeMissRefreshTTL) {
		b.list(ctx, c, nil, "")
		if r := lookup(); r.Name != "" {
			return r
		}
	}
	return ModelRoute{Name: model, Dialect: bridgeDialect(model, "", "", b.provider)}
}

// Request the unmasked OpenAI listing (no Claude user agent/version). Keep
// the original bytes for callers, including extension fields and large numbers.
func (b *bridgeCatalog) list(ctx context.Context, c *snapshot, w http.ResponseWriter, query string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", c.cfg.OpenAIBase+"/models", nil)
	req.URL.RawQuery = query
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	resp, err := c.client.Do(req)
	var raw []byte
	if err == nil {
		defer resp.Body.Close()
		raw, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		if b.routes.Load() != nil {
			b.lastRefreshNs.Store(b.now().UnixNano())
		}
		if w != nil {
			sendJSON(w, 502, failure(502, "provider listing unavailable"))
		}
		return false
	}
	if w != nil {
		for k, values := range resp.Header {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
	}
	if resp.StatusCode != http.StatusOK {
		if b.routes.Load() != nil {
			b.lastRefreshNs.Store(b.now().UnixNano())
		}
		return false
	}
	doc, _ := decode(bytes.NewReader(raw))
	rows, verdict := ctxwindow.ListingShape(doc)
	if verdict == ctxwindow.ListingNotAListing {
		return false
	}
	routes := make(map[string]ModelRoute, len(rows))
	for _, v := range rows {
		row := obj(v)
		id := str(row["id"])
		if id != "" {
			routes[id] = ModelRoute{Name: id, Dialect: bridgeDialect(id, str(row["type"]), str(row["owned_by"]), b.provider)}
		}
	}
	b.routes.Store(&routes)
	b.lastRefreshNs.Store(b.now().UnixNano())
	return verdict == ctxwindow.ListingServed
}

func newBridge(base, key, provider string) *server {
	s := &server{bridge: &bridgeCatalog{provider: provider, now: time.Now}}
	s.active.Store(&snapshot{
		cfg:   Config{APIKey: key, Upstream: base, OpenAIBase: base + "/v1"},
		cache: &sidecar{},
		client: &http.Client{
			Transport:     &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 16},
			CheckRedirect: shim.RedirectPolicy(false),
		},
	})
	return s
}

func validateBridgeArgs(port, internal int, args []string) error {
	if len(args) == 0 || port <= 0 || port > 65535 || internal <= 0 || internal > 65535 || internal == port {
		return fmt.Errorf("invalid bridge arguments")
	}
	return nil
}

// bridgeStopGrace bounds how long the bridge group gets to wind down after
// SIGTERM before it is killed outright.
const bridgeStopGrace = 3 * time.Second

// stopBridgeProcess stops the bridge child and every process still running in
// its group (Setpgid made the child the group leader): SIGTERM the group,
// SIGKILL the group when the child ignores it, then one sweep of the group for
// descendants that survived the first SIGTERM, so no helper outlives the
// bridge as an orphan.
func stopBridgeProcess(cmd *exec.Cmd, died <-chan struct{}) {
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-died:
	case <-time.After(bridgeStopGrace):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-died
	}
	// The child is reaped (Wait closed died). Any member still answerable in
	// the group is a surviving descendant; a vanished group answers ESRCH,
	// and SIGKILL to one that is already exiting is harmless.
	if proc.ProbeGroup(pgid) == proc.Alive {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func serveBridge(ctx context.Context, s *server, srv *http.Server) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !s.bridge.list(ctx, s.active.Load(), nil, "") {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return runHTTPServer(ctx, srv)
}

func runBridge(port, internal int, provider string, args []string, watch func(int) error) error {
	if err := validateBridgeArgs(port, internal, args); err != nil {
		return err
	}
	key, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
	if err != nil || len(key) == 0 {
		return fmt.Errorf("missing bridge key")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	defer stopBridgeProcess(cmd, died)
	if err := watch(cmd.Process.Pid); err != nil {
		return err
	}
	s := newBridge("http://127.0.0.1:"+strconv.Itoa(internal), string(key), provider)
	srv := &http.Server{Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Handler: s, ReadHeaderTimeout: 10 * time.Second}
	result := make(chan error, 1)
	go func() { result <- serveBridge(ctx, s, srv) }()
	select {
	case <-ctx.Done():
		return <-result
	case <-died:
		stop()
		return errors.Join(fmt.Errorf("provider exited: %s", cmd.ProcessState), <-result)
	case err := <-result:
		return err
	}
}
