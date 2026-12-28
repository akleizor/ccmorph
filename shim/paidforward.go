package shim

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
)

// guardRedirect prevents a downstream client from following a provider's
// redirect around the guarded listener. A single-slash path stays on it.
func guardRedirect(status int, h http.Header) {
	if status < 300 || status >= 400 {
		return
	}
	locations := h.Values("Location")
	if len(locations) != 1 {
		h.Del("Location")
		return
	}
	loc := locations[0]
	u, err := url.Parse(loc)
	if err != nil || !strings.HasPrefix(loc, "/") || strings.HasPrefix(loc, "//") ||
		strings.Contains(loc, `\`) || u.Host != "" || u.Scheme != "" {
		h.Del("Location")
	}
}

type paidLeaseKey struct{}

func validatePaidForwarder(base, key string, budget *TicketAllowance) (*url.URL, map[string]bool, string, error) {
	target, err := url.Parse(base)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" ||
		target.User != nil || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" || key == "" || budget == nil {
		return nil, nil, "", fmt.Errorf("invalid guarded gateway")
	}
	paths := make(map[string]bool)
	for _, p := range []string{pathMessages, pathCount, "/v1/chat/completions", "/v1/responses"} {
		u, err := url.Parse(ctxwindow.APIURL(base, p))
		if err != nil {
			return nil, nil, "", fmt.Errorf("invalid guarded gateway path")
		}
		paths[u.EscapedPath()] = true
	}
	models, err := url.Parse(ctxwindow.APIURL(base, "/v1/models"))
	if err != nil {
		return nil, nil, "", fmt.Errorf("invalid guarded gateway models path")
	}
	return target, paths, models.EscapedPath(), nil
}

func newPaidProxy(target, via *url.URL, stall time.Duration, budget *TicketAllowance) *httputil.ReverseProxy {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: ConnectTimeout(stall)}).DialContext,
		Proxy:                 func(r *http.Request) (*url.URL, error) { return netroute.Proxy(via, r) },
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: stall,
		TLSHandshakeTimeout:   ConnectTimeout(stall),
		TLSClientConfig:       netroute.ExtraCAs(),
		DisableCompression:    true,
	}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = target.Scheme, target.Host, target.Host
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.GetBody = nil
			if budget.hold > 0 {
				r.Out.Header.Set("Accept-Encoding", "identity")
			}
			for k := range r.Out.Header {
				if strings.HasPrefix(strings.ToLower(k), internalPrefix) {
					r.Out.Header.Del(k)
				}
			}
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			guardRedirect(resp.StatusCode, resp.Header)
			if l, ok := resp.Request.Context().Value(paidLeaseKey{}).(*Lease); ok {
				TapUsage(resp, l, nil)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "ccmorph: guarded gateway exchange failed", http.StatusBadGateway)
		},
	}
}

// PaidForwarder is the paid boundary behind a translated launch. The caller
// renders the same base path at this listener as at the real gateway. Only
// those known wire paths can go out, and the request never chooses an origin.
func PaidForwarder(base, key string, via *url.URL, stall time.Duration, budget *TicketAllowance) (http.Handler, error) {
	target, paths, modelsPath, err := validatePaidForwarder(base, key, budget)
	if err != nil {
		return nil, err
	}
	proxy := newPaidProxy(target, via, stall, budget)
	keyHash := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rq := &request{w: w}
		if !shaMatches(bearerKey(r.Header), keyHash) {
			rq.fail(http.StatusUnauthorized)
			return
		}
		path := r.URL.EscapedPath()
		if r.Method == http.MethodGet && path == modelsPath && r.Header.Get("Upgrade") == "" {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodPost || !paths[path] || r.Header.Get("Upgrade") != "" {
			rq.errorBody(http.StatusPaymentRequired, guardPathRefusedBody(r.Method, path))
			return
		}
		lease, ok := budget.Acquire()
		if !ok {
			budget.Deny(w)
			return
		}
		if lease != nil {
			r = r.WithContext(context.WithValue(r.Context(), paidLeaseKey{}, lease))
		}
		proxy.ServeHTTP(w, r)
	}), nil
}
