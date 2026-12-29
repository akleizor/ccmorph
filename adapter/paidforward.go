package adapter

import (
	"errors"
	"net"
	"net/http"
	"net/url"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/wire"
)

func (run *adapterRun) startPaidForwarder(base, proxy, key string, env map[string]string, tb *budget.TicketBudget) (string, error) {
	addr, stop, err := startPaidForwarderOwned(base, proxy, key, env, tb)
	if err != nil {
		return "", err
	}
	run.atExit(stop)
	return addr, nil
}

func startPaidForwarderOwned(base, proxy, key string, env map[string]string, tb *budget.TicketBudget) (string, func(), error) {
	stall, err := wire.EnvSeconds(shimGetenv(env), "CCMORPH_STALL_TIMEOUT", 0)
	if err != nil {
		return "", nil, err
	}
	handler, err := shim.PaidForwarder(base, key, netroute.Parse(proxy), stall,
		shim.NewLaunchAllowance(tb))
	if err != nil {
		return "", nil, err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: shim.ConnectTimeout(stall)}
	go func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("paid forwarder serve failed: %v", err)
		}
	}()
	target, _ := url.Parse(base)
	return "http://" + ln.Addr().String() + target.EscapedPath(), func() { shutdownServer(server, defaultInstanceShutdownTimeout); _ = ln.Close() }, nil
}
