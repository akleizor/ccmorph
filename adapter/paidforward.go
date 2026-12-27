package adapter

import (
	"net"
	"net/http"
	"net/url"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
)

func startPaidForwarder(base, proxy, key string, env map[string]string, budget *util.TicketBudget) (string, error) {
	addr, stop, err := startPaidForwarderOwned(base, proxy, key, env, budget)
	if err != nil {
		return "", err
	}
	atExit(stop)
	return addr, nil
}

func startPaidForwarderOwned(base, proxy, key string, env map[string]string, budget *util.TicketBudget) (string, func(), error) {
	stall, err := util.EnvSeconds(shimGetenv(env), "CCMORPH_STALL_TIMEOUT", 0)
	if err != nil {
		return "", nil, err
	}
	handler, err := shim.PaidForwarder(base, key, netroute.Parse(proxy), stall,
		shim.NewLaunchAllowance(budget))
	if err != nil {
		return "", nil, err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: shim.ConnectTimeout(stall)}
	go server.Serve(ln)
	target, _ := url.Parse(base)
	return "http://" + ln.Addr().String() + target.EscapedPath(), func() { server.Close(); ln.Close() }, nil
}
