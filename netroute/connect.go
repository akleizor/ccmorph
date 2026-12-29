package netroute

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ConnectError is an upstream proxy's non-200 answer to CONNECT.
type ConnectError struct {
	StatusCode int
	Status     string
}

// Error describes the proxy's refusal.
func (e *ConnectError) Error() string {
	return fmt.Sprintf("proxy CONNECT refused: HTTP %d", e.StatusCode)
}

// TunnelRefused reports that the proxy, not the destination, answered.
func (e *ConnectError) TunnelRefused() bool { return true }

const defaultConnectTimeout = 30 * time.Second

// DialConnect opens a TCP tunnel through an HTTP or HTTPS proxy. The timeout
// (30 seconds if nonpositive) and ctx bound setup only, not the returned tunnel.
// For HTTPS, tlsCfg supplies proxy trust; nil uses the system roots.
func DialConnect(ctx context.Context, proxyURL *url.URL, targetAddr string, tlsCfg *tls.Config, timeout time.Duration) (_ net.Conn, err error) {
	addr, secure, err := ConnectProxyAddress(proxyURL)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// Close the raw socket, even if a TLS handshake or CONNECT write is in flight.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	defer func() {
		if err != nil {
			_ = c.Close()
			if ctx.Err() != nil {
				err = ctx.Err()
			} else if errors.Is(err, os.ErrDeadlineExceeded) {
				err = context.DeadlineExceeded
			}
		}
	}()
	deadline, _ := ctx.Deadline()
	if err := c.SetDeadline(deadline); err != nil {
		return nil, err
	}
	conn, br, err := handshakeConnect(ctx, c, proxyURL, targetAddr, tlsCfg, secure)
	if err != nil {
		return nil, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	if !stop() || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return WithBufferedRead(conn, br), nil
}

func handshakeConnect(ctx context.Context, conn net.Conn, proxyURL *url.URL, targetAddr string, tlsCfg *tls.Config, secure bool) (net.Conn, *bufio.Reader, error) {
	if secure {
		cfg := tlsCfg.Clone()
		if cfg == nil {
			cfg = &tls.Config{}
		}
		cfg.ServerName = proxyURL.Hostname()
		cfg.NextProtos = []string{"http/1.1"}
		tc := tls.Client(conn, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, nil, err
		}
		conn = tc
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: targetAddr}, Host: targetAddr, Header: http.Header{}}
	if u := proxyURL.User; u != nil {
		pass, _ := u.Password()
		encoded := base64.StdEncoding.EncodeToString([]byte(u.Username() + ":" + pass))
		req.Header.Set("Proxy-Authorization", "Basic "+encoded)
	}
	if err := req.Write(conn); err != nil {
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, &ConnectError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	return conn, br, nil
}

// ConnectProxyAddress returns a CONNECT proxy's host and port (using its
// scheme's default port if omitted) and whether the proxy uses TLS.
func ConnectProxyAddress(proxyURL *url.URL) (addr string, secure bool, err error) {
	var port string
	switch strings.ToLower(proxyURL.Scheme) {
	case "http":
		port = "80"
	case "https":
		port, secure = "443", true
	default:
		return "", false, fmt.Errorf("upstream proxy scheme %q is not supported (http or https)", proxyURL.Scheme)
	}
	addr = proxyURL.Host
	if proxyURL.Port() == "" {
		addr = net.JoinHostPort(proxyURL.Hostname(), port)
	}
	return addr, secure, nil
}

// WithBufferedRead preserves bytes a protocol reader already read from conn.
func WithBufferedRead(conn net.Conn, br *bufio.Reader) net.Conn {
	if br.Buffered() == 0 {
		return conn
	}
	return &bufferedConn{Conn: conn, r: br}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Read consumes buffered bytes before reading further from the connection.
func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite closes the write side if the underlying connection supports it.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
