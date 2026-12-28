package rc

import (
	"net"
	"net/url"
	"strconv"
	"time"
)

// SidecarListenTimeout bounds the connection probe of an upstream URL.
const SidecarListenTimeout = time.Second

// UpstreamListening reports whether the host and port the upstream URL itself
// names accept a TCP connection. It never substitutes this machine's loopback
// for a URL naming another host (issue #899), and a URL with no port to ask
// is not alive.
func UpstreamListening(upstream string) bool {
	return upstreamListening(upstream, net.DialTimeout)
}

type upstreamDialFunc func(network, address string, timeout time.Duration) (net.Conn, error)

func upstreamListening(upstream string, dial upstreamDialFunc) bool {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return false
	}
	conn, err := dial("tcp", net.JoinHostPort(host, port), SidecarListenTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
