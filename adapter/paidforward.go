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
	stall, err := util.EnvSeconds(shimGetenv(env), "CCMORPH_STALL_TIMEOUT", shim.DefaultStallSeconds)
	if err != nil {
		return "", err
	}
	handler, err := shim.PaidForwarder(base, key, netroute.Parse(proxy), stall,
		shim.NewTicketAllowance(budget.Remaining, budget.MaxAttempt))
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: stall}
	atExit(func() { server.Close(); ln.Close() })
	go server.Serve(ln)
	target, _ := url.Parse(base)
	return "http://" + ln.Addr().String() + target.EscapedPath(), nil
}
