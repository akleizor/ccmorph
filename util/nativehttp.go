package util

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

// envGetenv reads one variable from the current process environment, skipping
// any name in strip: the Remote Control edge passes strip so its own proxy
// keys never decide a profile's route.
func envGetenv(strip []string) func(string) string {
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

func (e *tunnelRefused) Error() string { return fmt.Sprintf("proxy CONNECT refused: HTTP %d", e.code) }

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

// nativeRequest is one bounded HTTP exchange.
type nativeRequest struct {
	URL     string
	Headers [][2]string
	via     *url.URL // explicit profile route, nil for the environment's
	strip   []string // environment names removed from every lookup
	connect time.Duration
	window  time.Duration
	tunnel  bool // strict: tunnel even a plain HTTP target through a forward proxy
}

// nativeResponse carries what one exchange met. status and body are set when
// headers arrived; answered reports whether any response headers came back,
// even when reading the body failed or the call was cut at its window.
type nativeResponse struct {
	status       int
	body         []byte
	answered     bool
	connectTimed bool // the dial phase hit its connect timeout
	err          error
}

// do builds and runs one native HTTP GET bounded by window (0 for none) and
// connect per dial. Errors carry no URL credentials: the caller names only the
// redacted host and port.
func (nr nativeRequest) do(ctx context.Context) nativeResponse {
	getenv := envGetenv(nr.strip)
	u, err := url.Parse(nr.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		u = parseSpelledEndpoint(nr.URL)
		if u == nil {
			return nativeResponse{err: errors.New("invalid endpoint URL")}
		}
	}
	viaProxy, perr := netroute.Resolve(nr.via, getenv, &url.URL{Scheme: u.Scheme, Host: u.Host})
	if perr != nil {
		return nativeResponse{err: perr}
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
	if nr.window > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, nr.window)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nativeResponse{err: err}
	}
	for _, h := range nr.Headers {
		req.Header[h[0]] = []string{h[1]}
	}
	if u.User != nil && req.Header.Get("Authorization") == "" {
		pass, _ := u.User.Password()
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pass)))
	}
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
			connectTimed.Store(true)
		}
		return nativeResponse{err: redactURLError(err, u, viaProxy != nil), connectTimed: connectTimed.Load()}
	}
	defer resp.Body.Close()
	out := nativeResponse{status: resp.StatusCode, answered: true}
	body, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		out.err = fmt.Errorf("reading response: %w", rerr)
		return out
	}
	out.body = body
	return out
}

func (nr nativeRequest) transport(viaProxy *url.URL, connectTimed *atomic.Bool) *http.Transport {
	dialer := &net.Dialer{Timeout: nr.connect, KeepAlive: 30 * time.Second}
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
	// viaProxy is the resolved route: an explicit profile route (nr.via) wins
	// even over an inherited NO_PROXY exemption, except for loopback. Let the
	// transport take that resolved proxy directly.
	switch {
	case nr.tunnel && viaProxy != nil:
		tunnel := connectDialer(viaProxy, nr.connect)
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

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

// keyedHeaders are the two credential headers a gateway may take either of.
// They are sent in-process and never on a command line or in an error.
func keyedHeaders(key string) [][2]string {
	return [][2]string{{"x-api-key", key}, {"Authorization", "Bearer " + key}}
}

// listingHeaders are the listing request's headers with a keyed credential
// and any caller-supplied "name: value" headers.
func listingHeaders(key string, extra ...string) [][2]string {
	out := keyedHeaders(key)
	for _, h := range extra {
		if k, v, ok := strings.Cut(h, ":"); ok {
			out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	}
	return out
}

// listingBody reads a complete body from a bounded exchange; ok is false on
// any non-2xx answer (curl -f's rule) or nothing. A 3xx passes through so the
// listing reader can judge the body.
func listingBody(base, key string, strip []string, connect, window time.Duration, extra ...string) (string, bool) {
	res := nativeRequest{
		URL:     listingURL(base),
		Headers: listingHeaders(key, extra...),
		strip:   strip,
		connect: connect,
		window:  window,
	}.do(context.Background())
	if res.err != nil || !res.answered || res.status < 200 || res.status >= 300 {
		return "", false
	}
	return string(res.body), true
}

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
