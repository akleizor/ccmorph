package store

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/akleizor/ccmorph/netroute"
)

// EnvGetenv reads one variable from the current process environment, skipping
// any name in strip: the Remote Control edge passes strip so its own proxy
// keys never decide a profile's route.
func EnvGetenv(strip []string) func(string) string {
	if len(strip) == 0 {
		return os.Getenv
	}
	return func(k string) string {
		if slices.Contains(strip, k) {
			return ""
		}
		return os.Getenv(k)
	}
}

// tunnelRefused is a forward proxy's non-200 answer to CONNECT: the proxy
// spoke, never the destination, so a strict verdict stays unconfirmed.
type tunnelRefused struct{ code int }

func (e *tunnelRefused) Error() string       { return fmt.Sprintf("proxy CONNECT refused: HTTP %d", e.code) }
func (e *tunnelRefused) TunnelRefused() bool { return true }

// connectDialer returns a DialContext that always tunnels through proxyURL with
// CONNECT, even for plain HTTP targets, so a forward proxy's own reply can
// never pass for the destination's. The CONNECT exchange shares the connect
// timeout with the dial.
func connectDialer(proxyURL *url.URL, connect time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, connect)
		defer cancel()
		d := &net.Dialer{KeepAlive: 30 * time.Second}
		var conn net.Conn
		var err error
		if proxyURL.Scheme == "https" {
			cfg := &tls.Config{ServerName: proxyURL.Hostname()}
			if extra := netroute.ExtraCAs(); extra != nil {
				cfg = extra.Clone()
				cfg.ServerName = proxyURL.Hostname()
			}
			conn, err = (&tls.Dialer{NetDialer: d, Config: cfg}).DialContext(ctx, "tcp", proxyURL.Host)
		} else {
			conn, err = d.DialContext(ctx, "tcp", proxyURL.Host)
		}
		if err != nil {
			return nil, err
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
		if proxyURL.User != nil {
			pass, _ := proxyURL.User.Password()
			cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pass))
			req.Header.Set("Proxy-Authorization", "Basic "+cred)
		}
		if err := req.Write(conn); err != nil {
			conn.Close()
			return nil, err
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			conn.Close()
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			conn.Close()
			return nil, &tunnelRefused{resp.StatusCode}
		}
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// NativeReq is one bounded HTTP GET exchange.
type NativeReq struct {
	URL     string
	Headers [][2]string
	Via     *url.URL // explicit profile route, nil for the environment's
	Strip   []string // environment names removed from every lookup
	Connect time.Duration
	Window  time.Duration
	Tunnel  bool // strict: tunnel even a plain HTTP target through a forward proxy
}

// NativeResp carries what one exchange met. Status and Body are set when
// headers arrived; Answered reports whether any response headers came back,
// even when reading the body failed or the call was cut at its window.
type NativeResp struct {
	Status       int
	Body         []byte
	Answered     bool
	ConnectTimed bool // the dial phase hit its connect timeout
	Err          error
}

// Do builds and runs one native HTTP GET bounded by Window (0 for none) and
// Connect per dial. Errors carry no URL credentials: the caller names only the
// redacted host and port.
func (nr NativeReq) Do(ctx context.Context) NativeResp {
	getenv := EnvGetenv(nr.Strip)
	u, err := url.Parse(nr.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		u = parseSpelledEndpoint(nr.URL)
		if u == nil {
			return NativeResp{Err: errors.New("invalid endpoint URL")}
		}
	}
	viaProxy, perr := netroute.Resolve(nr.Via, getenv, &url.URL{Scheme: u.Scheme, Host: u.Host})
	if perr != nil {
		return NativeResp{Err: perr}
	}
	var connectTimed atomic.Bool
	tr := nr.transport(viaProxy, &connectTimed)
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if nr.Window > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, nr.Window)
		defer cancel()
	}
	req, err := nr.request(ctx, u)
	if err != nil {
		return NativeResp{Err: err}
	}
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
			connectTimed.Store(true)
		}
		return NativeResp{Err: redactURLError(err, u, viaProxy != nil), ConnectTimed: connectTimed.Load()}
	}
	defer resp.Body.Close()
	out := NativeResp{Status: resp.StatusCode, Answered: true}
	body, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		out.Err = fmt.Errorf("reading response: %w", rerr)
		return out
	}
	out.Body = body
	return out
}

func (nr NativeReq) request(ctx context.Context, u *url.URL) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	for _, h := range nr.Headers {
		req.Header[h[0]] = []string{h[1]}
	}
	if u.User != nil && req.Header.Get("Authorization") == "" {
		pass, _ := u.User.Password()
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pass)))
	}
	return req, nil
}

func (nr NativeReq) transport(viaProxy *url.URL, connectTimed *atomic.Bool) *http.Transport {
	dialer := &net.Dialer{Timeout: nr.Connect, KeepAlive: 30 * time.Second}
	markTimeout := func(err error) {
		if err == nil {
			return
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			connectTimed.Store(true)
		}
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		markTimeout(err)
		return c, err
	}
	tr := &http.Transport{
		DialContext:       dial,
		TLSClientConfig:   netroute.ExtraCAs(),
		DisableKeepAlives: true,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	// viaProxy is the resolved route: an explicit profile route (nr.Via) wins
	// even over an inherited NO_PROXY exemption, except for loopback. Let the
	// transport take that resolved proxy directly.
	switch {
	case nr.Tunnel && viaProxy != nil:
		tunnel := connectDialer(viaProxy, nr.Connect)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := tunnel(ctx, network, addr)
			markTimeout(err)
			return c, err
		}
	case viaProxy != nil:
		// http.Transport dials the proxy itself and tunnels HTTPS with
		// CONNECT; the DialContext above only bounds that dial.
		tr.Proxy = http.ProxyURL(viaProxy)
	}
	return tr
}

// redactURLError strips the request URL from a transport error so a URL's
// credential can never reach a sentence. The URL is both the wrapped url.Error
// URL and, on some failures, Go's own text. viaProxy records whether the
// request went through a proxy, so the caller's sentence can tell a refused
// proxy door from a refused gateway.
func redactURLError(err error, u *url.URL, viaProxy bool) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = u.Redacted()
		err = ue
	}
	var te *tunnelRefused
	if errors.As(err, &te) {
		return te
	}
	msg := err.Error()
	if u.User != nil {
		for _, secret := range []string{u.User.String(), u.User.Username()} {
			if secret != "" {
				msg = strings.ReplaceAll(msg, secret, "***")
			}
		}
		if pass, ok := u.User.Password(); ok && pass != "" {
			msg = strings.ReplaceAll(msg, pass, "***")
		}
	}
	return &redactedError{msg: msg, cause: err, viaProxy: viaProxy}
}

// redactedError keeps the wrapped error's type chain so WhyUnreachable can
// classify a transport failure by its typed cause while its text never carries
// the URL's credential.
type redactedError struct {
	msg      string
	cause    error
	viaProxy bool
}

func (e *redactedError) Error() string  { return e.msg }
func (e *redactedError) Unwrap() error  { return e.cause }
func (e *redactedError) ViaProxy() bool { return e.viaProxy }

// parseSpelledEndpoint recovers a URL whose userinfo holds characters Go's
// parser refuses (a pasted password with '/', '?', '#' or a space): the last
// '@' of the authority closes the userinfo, and the host and path after it
// parse on their own. nil when no http(s) host is left.
func parseSpelledEndpoint(raw string) *url.URL {
	i := strings.Index(raw, "://")
	if i <= 0 {
		return nil
	}
	scheme := strings.ToLower(raw[:i])
	if scheme != "http" && scheme != "https" {
		return nil
	}
	rest := raw[i+3:]
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return nil
	}
	userinfo, after := rest[:at], rest[at+1:]
	u, err := url.Parse(scheme + "://" + after)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	if user, pass, ok := strings.Cut(userinfo, ":"); ok {
		u.User = url.UserPassword(user, pass)
	} else if userinfo != "" {
		u.User = url.User(userinfo)
	}
	return u
}
