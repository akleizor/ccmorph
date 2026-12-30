// Package netroute decides how one call reaches a profile's upstream: through
// the proxy the profile names, or through the environment's own resolution.
// One resolver, so the probe that admits a session and the client that serves
// it cannot take different routes to the same gateway (GH-580).
package netroute

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// Transport builds an upstream transport with DefaultTransport tuning and extra CAs.
func Transport(proxy func(*http.Request) (*url.URL, error)) *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.Proxy = proxy
	tr.TLSClientConfig = ExtraCAs()
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second}
	return tr
}

// LocalTransport builds a transport that never uses an upstream proxy.
func LocalTransport() *http.Transport {
	return &http.Transport{Proxy: nil}
}

// NewServer builds an HTTP server with a bounded header read.
func NewServer(handler http.Handler, readHeaderTimeout time.Duration) *http.Server {
	if readHeaderTimeout <= 0 {
		readHeaderTimeout = 10 * time.Second
	}
	return &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout}
}

// Shutdown gives active handlers a bounded time to finish, falling back to Close.
func Shutdown(srv *http.Server, timeout time.Duration) error {
	if srv == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

// AnthropicHost is Anthropic's own API host, the only first-party target.
const AnthropicHost = "api.anthropic.com"

// IsFirstPartyHost reports whether host names Anthropic's own API endpoint.
func IsFirstPartyHost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), AnthropicHost)
}

// Parse returns the proxy a profile's CCMORPH_UPSTREAM_PROXY names, or nil when
// the knob is empty or unusable: the environment's resolution then stands, as
// it always did for the translator. A value without a scheme and host is
// unusable, and so is one whose authority names only a port -- http://user:pw@:3128
// would dial this machine, password riding with it, never a proxy -- or whose
// authority Go refuses for a reason no reading recovers.
func Parse(knob string) *url.URL {
	knob = strings.TrimSpace(knob)
	if knob == "" {
		return nil
	}
	u, err := url.Parse(knob)
	if err == nil && u.Hostname() != "" {
		return u
	}
	return parseSpelledUserinfo(knob)
}

// parseSpelledUserinfo recovers a proxy whose userinfo Go's parser refuses: an
// operator pastes a password holding a space, '^', '%' or a brace, and
// url.Parse stops inside the authority. Recovery stays inside the authority. A
// '/', '?' or '#' before the last '@' may instead be a path or query value that
// holds an '@', and reading it as userinfo would invent a destination named
// nowhere as a host; such a knob is not recovered and the environment resolves
// the call. Inside the authority the last '@' can only be the userinfo
// delimiter -- a host cannot carry one -- so re-encoding that userinfo yields
// the URL the probes dial and the translator is handed, and both take one
// route.
func parseSpelledUserinfo(knob string) *url.URL {
	i := strings.Index(knob, "://")
	if i <= 0 {
		return nil
	}
	scheme := strings.ToLower(knob[:i])
	if scheme != "http" && scheme != "https" {
		return nil
	}
	rest := knob[i+3:]
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return nil
	}
	if strings.ContainsAny(rest[:at], "/?#") {
		return nil
	}
	userinfo, authority := rest[:at], rest[at+1:]
	u, err := url.Parse(scheme + "://" + authority)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	if user, pass, ok := strings.Cut(userinfo, ":"); ok {
		u.User = url.UserPassword(decodeSpelling(user), decodeSpelling(pass))
	} else if userinfo != "" {
		u.User = url.User(decodeSpelling(userinfo))
	}
	return u
}

// decodeSpelling decodes the well-formed %HH escapes a pasted userinfo already
// carries, one at a time, and leaves every other '%' literal: a password may
// hold both a valid escape and a literal percent (50%off), and re-encoding the
// result through url.User/url.UserPassword must spell the escape once and the
// literal '%' as %25 -- the spelling Go gives the same credential when the knob
// is parseable (GH-773).
func decodeSpelling(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// Proxy is an http.Transport Proxy selector for calls to one profile's
// upstream. via -- the profile's parsed knob -- is the profile's explicit
// route and decides the call even when the environment's NO_PROXY lists the
// target: an exemption inherited for ordinary clients must not bypass the
// bridge the profile names. This machine's loopback still routes direct (a
// proxy cannot reach 127.0.0.1). With no usable via the environment resolves
// the call itself, exactly as net/http does, NO_PROXY and loopback included.
func Proxy(via *url.URL, req *http.Request) (*url.URL, error) {
	if via == nil {
		return http.ProxyFromEnvironment(req)
	}
	if req == nil || req.URL == nil || Loopback(req.URL) {
		return nil, nil
	}
	return via, nil
}

// envProxyConfig reads the current proxy environment settings without using
// net/http's cache.
func envProxyConfig() *httpproxy.Config {
	return &httpproxy.Config{
		HTTPProxy:  envAny("HTTP_PROXY", "http_proxy"),
		HTTPSProxy: envAny("HTTPS_PROXY", "https_proxy"),
		NoProxy:    envAny("NO_PROXY", "no_proxy"),
	}
}

// EnvProxy resolves a request through the current environment, honoring NO_PROXY
// and loopback without net/http's process-wide proxy settings cache.
func EnvProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	return envProxyConfig().ProxyFunc()(req.URL)
}

// exemptConfig names a proxy no call ever reaches, so that asking httpproxy
// about a URL answers only the exemption question: either scheme's configured
// proxy comes back when the call would be proxied, and nil when it would not.
const exemptConfig = "http://netroute.invalid:1"

// Exempt reports whether the environment's own resolution would dial u
// directly: this machine's loopback, or a host NO_PROXY lists. The rules are
// net/http's own -- httpproxy is the code ProxyFromEnvironment runs -- so
// internationalized names compare in their ASCII form, a scoped ::1 counts as
// loopback, a domain entry never matches an IP literal, and "*", CIDR and
// optional-port entries keep their exact meanings. Only http and https are
// schemes a proxy takes; anything else is not this resolver's route.
func Exempt(u *url.URL) bool { return exempt(u, envAny("NO_PROXY", "no_proxy")) }

// Loopback reports whether u addresses this machine's loopback: the one
// exemption that stays under an explicit profile route, because a proxy
// cannot reach this machine's 127.0.0.1.
func Loopback(u *url.URL) bool {
	return u != nil && LoopbackHost(u.Hostname())
}

// LoopbackHost reports whether a host without a port names localhost or a
// loopback IP address. It does not resolve DNS or consult proxy settings.
func LoopbackHost(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// exempt asks httpproxy about u with noProxy as the environment's NO_PROXY:
// either scheme's configured proxy comes back when the call would be proxied,
// and nil when it would not.
func exempt(u *url.URL, noProxy string) bool {
	if u == nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if scheme != u.Scheme {
		lowered := *u
		lowered.Scheme = scheme
		u = &lowered
	}
	cfg := &httpproxy.Config{
		HTTPProxy:  exemptConfig,
		HTTPSProxy: exemptConfig,
		// The shipped toolchain's reader (net/http's httpproxy, Go 1.27.4)
		// takes NO_PROXY before no_proxy: the first non-empty spelling decides.
		NoProxy: noProxy,
	}
	proxy, err := cfg.ProxyFunc()(u)
	return err == nil && proxy == nil
}

func envAny(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// HTTPSProxy returns the ambient HTTPS proxy from getenv (HTTPS_PROXY before
// https_proxy, matching net/http's httpproxy precedence), parsed through Parse.
func HTTPSProxy(getenv func(string) string) *url.URL {
	if v := getenv("HTTPS_PROXY"); v != "" {
		return Parse(v)
	}
	return Parse(getenv("https_proxy"))
}

// ProxyFromMap resolves requests using a snapshot of the supplied proxy settings,
// without reading the process environment or net/http's proxy cache.
func ProxyFromMap(env map[string]string) func(*http.Request) (*url.URL, error) {
	proxy := proxyFrom(func(key string) string { return env[key] })
	return func(req *http.Request) (*url.URL, error) {
		if req == nil {
			return nil, nil
		}
		return proxy(req.URL)
	}
}

// proxyFrom builds a proxy resolver from the supplied environment getter.
func proxyFrom(getenv func(string) string) func(*url.URL) (*url.URL, error) {
	any := func(names ...string) string {
		for _, n := range names {
			if v := getenv(n); v != "" {
				return v
			}
		}
		return ""
	}
	cfg := &httpproxy.Config{
		HTTPProxy:  any("HTTP_PROXY", "http_proxy"),
		HTTPSProxy: any("HTTPS_PROXY", "https_proxy"),
		NoProxy:    any("NO_PROXY", "no_proxy"),
	}
	proxy := cfg.ProxyFunc()
	all := any("ALL_PROXY", "all_proxy")
	allProxy := (&httpproxy.Config{HTTPProxy: all, HTTPSProxy: all, NoProxy: cfg.NoProxy}).ProxyFunc()
	return func(u *url.URL) (*url.URL, error) {
		if u == nil || Loopback(u) {
			return nil, nil
		}
		via, err := proxy(u)
		if via != nil || err != nil || all == "" {
			return via, err
		}
		return allProxy(u)
	}
}

// Resolve is the route a call to u takes under the environment getenv reads:
// an explicit profile route (via) wins over an inherited NO_PROXY exemption
// except for loopback, which always dials direct; otherwise the environment
// resolves the call, loopback exemption included.
func Resolve(via *url.URL, getenv func(string) string, u *url.URL) (*url.URL, error) {
	if u == nil {
		return nil, nil
	}
	if via != nil && !Loopback(u) {
		return via, nil
	}
	return proxyFrom(getenv)(u)
}

// ExemptURL is Exempt for a URL string: the environment's own resolution
// would dial it directly (loopback or NO_PROXY), false when the string does
// not parse as an http(s) URL.
func ExemptURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && Exempt(u)
}
