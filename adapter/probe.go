package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
)

const (
	ccMaxTokens = 32000 // what Claude Code sends
)

var (
	maxProbeBodyBytes   int64 = 1 << 20  // 1 MiB cap for probe POST replies
	maxListingBodyBytes int64 = 16 << 20 // 16 MiB cap for /v1/models catalogues
)

func readBodyBounded(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("response body exceeded %d bytes", limit)
	}
	return raw, nil
}

func redactURLErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.URL != "" {
		ue.URL = profile.RedactURL(ue.URL)
	}
	return err
}

// probeTimeout bounds one probe. A package var because a route whose own turns
// are slower than a dialect probe — every agy turn is an agent run — widens it
// for its check; at the default, a dialect silent for a minute is not going to
// answer.
var probeTimeout = 60 * time.Second

// SetProbeTimeout widens the probe bound for the rest of this process; a
// non-positive value is ignored.
func SetProbeTimeout(d time.Duration) {
	if d > 0 {
		probeTimeout = d
	}
}

var (
	outCap = regexp.MustCompile(`(?i)supports at most (\d+) completion tokens`)
	// Every id rendered into the translator config is validated against this
	// set; ids outside it are skipped.
	safeModelID = regexp.MustCompile(`^[A-Za-z0-9._:\[\]()@/-]+$`)
)

// A single tool shape per dialect: Responses takes a flat function tool, Chat
// Completions nests it under "function".
var (
	emptyObj      = func() map[string]any { return map[string]any{"type": "object", "properties": map[string]any{}} }
	toolAnthropic = []any{map[string]any{"name": "probe", "description": "probe", "input_schema": emptyObj()}}
	toolResponses = []any{map[string]any{"type": "function", "name": "probe", "description": "probe", "parameters": emptyObj()}}
	toolChat      = []any{map[string]any{"type": "function", "function": map[string]any{
		"name": "probe", "description": "probe", "parameters": emptyObj()}}}
	toolProbe = []any{map[string]any{"name": "probe_tool", "description": "probe",
		"input_schema": map[string]any{"type": "object",
			"properties": map[string]any{"x": map[string]any{"type": "string"}},
			"required":   []any{"x"}}}}
)

// probeClient is the one client every classification probe and `ccmorph check`
// use; a test swaps the variable to stand a gateway in the probe's place.
var probeClient = newProbeClient

// newProbeClient builds a probe's client afresh on every call, so its TLS
// config reads NODE_EXTRA_CA_CERTS at call time: inside a Remote Control
// session the route to the upstream is a local proxy signed with the CA the
// session exported, and a probe that does not trust it fails the handshake
// before any request leaves (#822). It never carries the profile's credential
// to another origin (CheckRedirect refuses it, which reads as a transport
// error and so as indeterminate).
func newProbeClient() *http.Client {
	return &http.Client{CheckRedirect: shim.RedirectPolicy(guardedLaunch()), Transport: &http.Transport{
		Proxy: probeProxy, DisableKeepAlives: true, TLSClientConfig: netroute.ExtraCAs()}}
}

// loopback never uses a proxy, whatever http_proxy says: a proxy cannot reach
// this machine's 127.0.0.1. It speaks plain http, so it trusts nothing extra.
var loopback = &http.Client{CheckRedirect: shim.CheckRedirect, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

// probeVia is the profile's CCMORPH_UPSTREAM_PROXY: compatibility probes
// must take the same route as the serve path, or a LAN gateway the process
// cannot dial reads every new model as unusable. It is the explicit profile
// route, so an inherited NO_PROXY exemption does not bypass it; loopback
// still dials direct.
var (
	probeViaMu sync.RWMutex
	probeVia   *url.URL
)

func setProbeVia(u *url.URL) {
	probeViaMu.Lock()
	probeVia = u
	probeViaMu.Unlock()
}

type probeViaKey struct{}

func withProbeVia(ctx context.Context, u *url.URL) context.Context {
	return context.WithValue(ctx, probeViaKey{}, u)
}

func probeViaFromContext(ctx context.Context) (*url.URL, bool) {
	u, ok := ctx.Value(probeViaKey{}).(*url.URL)
	return u, ok
}

// Legacy function variables stay swappable without carrying request state globally.
func sameProbeFunc(a, b any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func probeProxy(r *http.Request) (*url.URL, error) {
	if u, ok := probeViaFromContext(r.Context()); ok {
		return netroute.Proxy(u, r)
	}
	probeViaMu.RLock()
	u := probeVia
	probeViaMu.RUnlock()
	return netroute.Proxy(u, r)
}

// Swappable in unit tests, as the Python tests patched the module.
var (
	post          = postImpl
	dialectAutoFn = dialectAuto
	dialectOfFn   = dialectOf
	inventoryFn   = inventoryListing
	outputCapFn   = outputCap
	reasonsFn     = reasonsByDefault
	recyclesFn    = recyclesToolIDs
)

func do(c *http.Client, method, u string, body any, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	return doContext(context.Background(), c, method, u, body, headers, timeout)
}

func doContext(ctx context.Context, c *http.Client, method, u string, body any, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		cancel()
		return nil, err
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		cancel()
		return nil, redactURLErr(err)
	}
	resp.Body = &cancelBody{resp.Body, cancel}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { b.cancel(); return b.ReadCloser.Close() }

// indeterminate is true when a probe's status says nothing about the model: a
// transport error (0), a 5xx, or 401/402/403/429 -- properties of the
// credential, the account's balance, or the gateway, which must not settle as a
// cached verdict shared by every profile on the endpoint.
func indeterminate(status int) bool {
	return status == 401 || status == 402 || status == 403 || status == 429 || status == 0 || (status >= 500 && status < 600)
}

// refusedMessage is true when a status is the gateway refusing the request
// itself -- an empty balance (402), a rate limit (429), or its own failure
// (the remaining 5xx) -- rather than saying the model does not speak this
// dialect. Such an answer applies to every dialect, so probing stops at the
// first one (#375). 401/403 stay probeable because the Anthropic path and the
// Bearer paths send different credentials, 0 is a transport failure, not an
// answer, and 501 is excluded: it names an operation the gateway does not
// implement on this path, so the working dialect is still tried.
func refusedMessage(status int) bool {
	return status == 402 || status == 429 || (status >= 500 && status < 600 && status != 501)
}

func postImpl(u string, body map[string]any, headers map[string]string) (int, string) {
	return postImplContextImpl(context.Background(), u, body, headers)
}

func postImplContext(ctx context.Context, u string, body map[string]any, headers map[string]string) (int, string) {
	if !sameProbeFunc(post, postImpl) {
		return post(u, body, headers)
	}
	return postImplContextImpl(ctx, u, body, headers)
}

func postImplContextImpl(ctx context.Context, u string, body map[string]any, headers map[string]string) (int, string) {
	resp, err := doContext(ctx, probeClient(), "POST", u, body, headers, probeTimeout)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 {
		if _, err := readBodyBounded(resp.Body, maxProbeBodyBytes); err != nil {
			return 0, err.Error()
		}
		return 200, ""
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	return resp.StatusCode, strings.ReplaceAll(ordjson.TruncRunes(refusalText(raw), 600), "\n", " ")
}

// refusalText is an error body's own explanation: the message field of the
// shapes gateways answer in, else the body itself.
func refusalText(raw []byte) string {
	detail := strings.ToValidUTF8(string(raw), "�")
	var parsed map[string]any
	if json.Unmarshal([]byte(detail), &parsed) == nil {
		for _, k := range []string{"detailMsg", "error_message"} {
			if s, ok := parsed[k].(string); ok && s != "" {
				detail = s
				break
			}
		}
		// The Anthropic error shape nests the explanation one level down.
		if e, ok := parsed["error"].(map[string]any); ok {
			if s, ok := e["message"].(string); ok && s != "" {
				detail = s
			}
		}
	}
	return detail
}

// postJSON returns the parsed response object, or nil on any failure.
func postJSON(u string, body map[string]any, headers map[string]string) map[string]any {
	return postJSONContext(context.Background(), u, body, headers)
}

func postJSONContext(ctx context.Context, u string, body map[string]any, headers map[string]string) map[string]any {
	resp, err := doContext(ctx, probeClient(), "POST", u, body, headers, probeTimeout)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil
	}
	raw, err := readBodyBounded(resp.Body, maxProbeBodyBytes)
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func keyHeaders(key string) map[string]string {
	return map[string]string{"x-api-key": key, "Authorization": "Bearer " + key}
}

// refusingStatus is a listing request the endpoint answered without serving
// one. Its message keeps the "HTTP Error %d" shape inventory has always
// reported, so logs and other callers read identically, while a caller can
// tell a gateway that offers no model list from a transport failure (#357).
type refusingStatus struct{ code int }

func (e refusingStatus) Error() string { return fmt.Sprintf("HTTP Error %d", e.code) }

// messageRefusal is the gateway refusing the launch's message itself: not that
// the model speaks no known dialect, but that the account or the gateway
// answered no to the one question a session depends on. Its text is the
// gateway's own explanation, so the ready-file reader sees what the gateway
// said, never an adapter problem (#375).
type messageRefusal struct {
	model  string
	status int
	text   string
}

func (e messageRefusal) Error() string {
	if note := strings.TrimSpace(e.text); note != "" {
		return fmt.Sprintf("the gateway refused the message for model %s (HTTP %d): %s",
			shim.PyRepr(e.model), e.status, ordjson.TruncRunes(note, 150))
	}
	return fmt.Sprintf("the gateway refused the message for model %s (HTTP %d)", shim.PyRepr(e.model), e.status)
}

// inventoryListing GETs the model listing once and returns both its decoded
// data rows and inventory's id list, so a classify pass that goes on to answer
// fresh models from this listing pays for the GET once (#598). No
// anthropic-version header: proxies rewrite non-claude ids into
// claude-<junk>-<reversed-id> when they see it.
func inventoryListing(base, key string, c *http.Client) ([]any, []string, error) {
	return inventoryListingContextImpl(context.Background(), base, key, c)
}

func inventoryListingContext(ctx context.Context, base, key string, c *http.Client) ([]any, []string, error) {
	if !sameProbeFunc(inventoryFn, inventoryListing) {
		return inventoryFn(base, key, c)
	}
	return inventoryListingContextImpl(ctx, base, key, c)
}

func inventoryListingContextImpl(ctx context.Context, base, key string, c *http.Client) ([]any, []string, error) {
	if c == nil {
		c = probeClient()
	}
	data, err := fetchListingContext(ctx, base, key, c, 60*time.Second)
	if err != nil {
		return nil, nil, err
	}
	return data, listedModels(data, true), nil
}

func fetchListing(base, key string, c *http.Client, timeout time.Duration) ([]any, error) {
	return fetchListingContext(context.Background(), base, key, c, timeout)
}

func fetchListingContext(ctx context.Context, base, key string, c *http.Client, timeout time.Duration) ([]any, error) {
	resp, err := doContext(ctx, c, "GET", ctxwindow.APIURL(base, "/v1/models"), nil, keyHeaders(key), timeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, refusingStatus{resp.StatusCode}
	}
	raw, err := readBodyBounded(resp.Body, maxListingBodyBytes)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	data, verdict := ctxwindow.ListingShape(doc)
	if verdict == ctxwindow.ListingNotAListing {
		// A 200 that parses is not a listing when "data" is absent or not a
		// JSON list — a proxy's error object, a wrapped reply — and reading it
		// as an empty one is the confident "serves nothing" the auto sweep
		// then retires the cache's servable models on (#695, the guard #558
		// added to util's reader). Cannot tell, never "serves nothing": only
		// a real data list, empty or not, is an endpoint's own answer — the
		// one shape verdict the picker reads too (#747).
		return nil, ctxwindow.ErrNotAListing
	}
	return data, nil
}

// truthy is Python truthiness for decoded JSON. It is not ordjson.Truthy: this
// package decodes with encoding/json, so numbers are float64 and objects
// map[string]any rather than json.Number and *ordjson.Obj.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// listingRow is one row of a /v1/models listing, decoded once for every
// consumer: the id exactly as the row wrote it, the endpoints it declares, and
// the two filters the model-id list applies.
type listingRow struct {
	// id is the row's "id" as written, so a model lookup compares what the
	// gateway wrote: a row whose id is not a string never matches one.
	id any
	// name is the same id as a string, "" when it is not one.
	name string
	// endpoints is the row's supported_endpoints when that is an array; nil
	// when the row declares none.
	endpoints []any
	// chat is false only when the row explicitly denies
	// capabilities.chat_completion.
	chat bool
	// safe is true when name is a non-empty string of safe model-id
	// characters.
	safe bool
}

// endpointPrecedence is the order a model's supported_endpoints are asked for
// its dialect: the one needing no translation first.
var endpointPrecedence = [][2]string{
	{"/v1/messages", "anthropic"},
	{"/v1beta/models/{model}:generateContent", "gemini"},
	{"/v1/responses", "responses"},
	{"/v1/chat/completions", "chat"},
}

// dialectRank shares the listing's endpoint order. Chat without reasoning
// speaks the same dialect; only an inference probe distinguishes it.
func dialectRank(dialect string) int {
	if dialect == "chat-noreason" {
		dialect = "chat"
	}
	for i, p := range endpointPrecedence {
		if p[1] == dialect {
			return len(endpointPrecedence) - i
		}
	}
	return 0
}

// walkListing walks a /v1/models listing's data rows in listing order,
// decoding each row once into what every reader of the listing needs; the
// filters live here, once, so the id list and the endpoint lookup cannot
// drift apart. Only an explicit capabilities.chat_completion denial excludes
// a row from the id list, and only a non-empty string id of safe characters
// is a listable model id. logUnsafe logs the ids the safe filter skips, the
// way inventory always has; quiet readers pass false.
func walkListing(data []any, logUnsafe bool) []listingRow {
	var rows []listingRow
	var unsafe []string
	for _, item := range data {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		r := listingRow{id: m["id"], chat: true}
		// Exclude only an explicit denial; most endpoints publish no capabilities.
		if caps, ok := m["capabilities"].(map[string]any); ok {
			if b, ok := caps["chat_completion"].(bool); ok && !b {
				r.chat = false
			}
		}
		r.name, _ = m["id"].(string)
		if r.name != "" {
			if safeModelID.MatchString(r.name) {
				r.safe = true
			} else if r.chat {
				unsafe = append(unsafe, r.name)
			}
		}
		r.endpoints, _ = m["supported_endpoints"].([]any)
		rows = append(rows, r)
	}
	if logUnsafe && len(unsafe) > 0 {
		sort.Strings(unsafe)
		reprs := make([]string, len(unsafe))
		for i, u := range unsafe {
			reprs[i] = shim.PyRepr(ordjson.TruncRunes(u, 60))
		}
		logf("skipping %d model id(s) with unsafe characters: %s", len(unsafe), strings.Join(reprs, ", "))
	}
	return rows
}

const noInference = "cannot determine protocol without inference"

// dialectAuto uses an explicit per-model endpoint declaration, never schema
// error guesses. The status is the refusal's own when the endpoint answered —
// a rejected key's 401, so the caller can refuse without inference — and 0
// only when nothing answered (#374).
func dialectAuto(base, key, model string) (string, string, int) {
	return dialectAutoContextImpl(context.Background(), base, key, model)
}

func dialectAutoContext(ctx context.Context, base, key, model string) (string, string, int) {
	if !sameProbeFunc(dialectAutoFn, dialectAuto) {
		return dialectAutoFn(base, key, model)
	}
	return dialectAutoContextImpl(ctx, base, key, model)
}

func dialectAutoContextImpl(ctx context.Context, base, key, model string) (string, string, int) {
	data, err := fetchListingContext(ctx, base, key, probeClient(), probeTimeout)
	if err != nil {
		status := 0
		if refused, ok := err.(refusingStatus); ok {
			status = refused.code
		}
		return "unusable", noInference + ": " + err.Error(), status
	}
	return declaredVerdict(data, model)
}

func verdictForDeclared(dialect string) (string, string, int) {
	if dialect != "" {
		return dialect, "declared supported_endpoints", 200
	}
	return "unusable", noInference + ": no per-model endpoint declaration or proven cache", 0
}

// declaredVerdict is the auto verdict a model's own row in an already-fetched
// listing gives: the dialect it declares, or the no-inference verdict when it
// declares none. It is what dialectAuto reads after its GET, so a classify pass
// holding inventory's listing answers its fresh models without a second GET
// (#598).
func declaredVerdict(data []any, model string) (string, string, int) {
	return verdictForDeclared(declaredDialect(data, model))
}

func rowDialect(model string, endpoints []any) string {
	for _, p := range endpointPrecedence {
		for _, e := range endpoints {
			if e == p[0] || p[1] == "gemini" && e == strings.Replace(p[0], "{model}", model, 1) {
				return p[1]
			}
		}
	}
	return ""
}

// declaredDialect is dialectAuto's answer read from an already-fetched model
// listing: the dialect a model's own supported_endpoints declares, or "" when
// it declares none. It sends nothing, so doctor can use it read-only.
func declaredDialect(data []any, model string) string {
	for _, r := range walkListing(data, false) {
		if r.id != model {
			continue
		}
		if r.endpoints == nil {
			// The first row naming the model ends the search, declared or not.
			return ""
		}
		if d := rowDialect(model, r.endpoints); d != "" {
			return d
		}
	}
	return ""
}

// declaredDialects indexes every model's declared dialect from an already-fetched
// listing in one walkListing pass, preserving declaredDialect's exact per-model
// precedence and first-nil-endpoints termination semantics.
func declaredDialects(data []any) map[string]string {
	if len(data) == 0 {
		return nil
	}
	out := make(map[string]string, len(data))
	stopped := make(map[string]bool)
	for _, r := range walkListing(data, false) {
		name, ok := r.id.(string)
		if !ok || stopped[name] {
			continue
		}
		if r.endpoints == nil {
			stopped[name] = true
			continue
		}
		if d := rowDialect(name, r.endpoints); d != "" {
			out[name] = d
			stopped[name] = true
		}
	}
	return out
}

// listedModels is inventory's id list read from an already-fetched listing,
// with the same filters. logUnsafe carries inventory's unsafe-id log; a quiet
// reader of a listing it already holds passes false.
func listedModels(data []any, logUnsafe bool) []string {
	out := []string{}
	for _, r := range walkListing(data, logUnsafe) {
		if r.chat && r.safe {
			out = append(out, r.name)
		}
	}
	sort.Strings(out)
	return out
}

func anthropicHeaders(key string) map[string]string {
	return map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}
}

func bearer(key string) map[string]string { return map[string]string{"Authorization": "Bearer " + key} }

func hi() []any { return []any{map[string]any{"role": "user", "content": "hi"}} }

// dialectOf finds which dialect the model serves, preferring the one needing no
// translation. The status characterizes an "unusable" verdict: the first
// indeterminate status seen, otherwise the last definite one. A status the
// gateway refuses outright (402, 429, 5xx) applies to every dialect, so probing
// stops at the first such answer and its note becomes the verdict's (#375). No
// thinking field on the Anthropic probe: dialect and thinking support are
// separate axes.
func dialectOf(base, key, model string, bounded bool) (string, string, int) {
	return dialectOfContextImpl(context.Background(), base, key, model, bounded)
}

func dialectOfContext(ctx context.Context, base, key, model string, bounded bool) (string, string, int) {
	if !sameProbeFunc(dialectOfFn, dialectOf) {
		return dialectOfFn(base, key, model, bounded)
	}
	return dialectOfContextImpl(ctx, base, key, model, bounded)
}

func dialectOfContextImpl(ctx context.Context, base, key, model string, bounded bool) (string, string, int) {
	var seen []int
	var notes []string
	// When any higher-priority dialect had a transport failure (status 0, no
	// HTTP answer) and a lower-priority dialect still answers 200, return
	// status 0 so this launch succeeds without etching the degraded fallback
	// into the permanent cache.
	fallbackStatus := func() int {
		if slices.Contains(seen, 0) {
			return 0
		}
		return 200
	}

	status, first := postImplContext(ctx, ctxwindow.APIURL(base, "/v1/messages"),
		map[string]any{"model": model, "max_tokens": 8, "tools": toolAnthropic, "messages": hi()},
		anthropicHeaders(key))
	if status == 200 {
		return "anthropic", "", 200
	}
	seen, notes = append(seen, status), append(notes, first)
	if refusedMessage(status) {
		return "unusable", ordjson.TruncRunes(first, 150), status
	}

	resp := map[string]any{"model": model, "reasoning": map[string]any{"effort": "low"},
		"tools": toolResponses, "input": hi()}
	if bounded {
		resp["max_output_tokens"] = 16
	}
	status, note := postImplContext(ctx, ctxwindow.APIURL(base, "/v1/responses"), resp, bearer(key))
	if status == 200 {
		return "responses", "", fallbackStatus()
	}
	seen, notes = append(seen, status), append(notes, note)
	if refusedMessage(status) {
		return "unusable", ordjson.TruncRunes(note, 150), status
	}

	status, note = postImplContext(ctx, ctxwindow.APIURL(base, "/v1/chat/completions"),
		map[string]any{"model": model, "max_tokens": 8, "tools": toolChat,
			"reasoning_effort": "low", "messages": hi()}, bearer(key))
	if status == 200 {
		return "chat", "", fallbackStatus()
	}
	seen, notes = append(seen, status), append(notes, note)
	if refusedMessage(status) {
		return "unusable", ordjson.TruncRunes(note, 150), status
	}

	// Rejecting reasoning_effort is not a reason to drop a model: the translator
	// can strip it.
	status, noteNR := postImplContext(ctx, ctxwindow.APIURL(base, "/v1/chat/completions"),
		map[string]any{"model": model, "max_tokens": 8, "tools": toolChat, "messages": hi()}, bearer(key))
	if status == 200 {
		return "chat-noreason", "", fallbackStatus()
	}
	seen, notes = append(seen, status), append(notes, noteNR)
	if refusedMessage(status) {
		return "unusable", ordjson.TruncRunes(noteNR, 150), status
	}

	verdict, n := seen[len(seen)-1], note
	if n == "" {
		n = noteNR
	}
	if n == "" {
		n = first
	}
	// If /v1/messages (Anthropic headers) returned 401/403 while a Bearer
	// endpoint hit a transient transport failure (0) and no Bearer endpoint
	// returned 401/403, do not mistake the /v1/messages rejection on an
	// OpenAI-only gateway for a dead Bearer API key.
	skipAnthropicAuth := (seen[0] == 401 || seen[0] == 403) &&
		slices.Contains(seen[1:], 0) &&
		!slices.Contains(seen[1:], 401) &&
		!slices.Contains(seen[1:], 403)
	for i, s := range seen {
		if i == 0 && skipAnthropicAuth {
			continue
		}
		if indeterminate(s) {
			verdict = s
			// An indeterminate answer the gateway actually gave outranks a
			// later definite one's note: it is the truer cause.
			if s != 0 && notes[i] != "" {
				n = notes[i]
			}
			break
		}
	}
	return "unusable", ordjson.TruncRunes(n, 150), verdict
}

// outputCap is the largest max_tokens accepted, when the model states one in its
// own error. max_tokens MUST stay ccMaxTokens (the question is whether the model
// rejects what Claude Code will really send); a stop sequence bounds the
// generation of a model that accepts it, since a metered gateway bills those tokens.
func outputCap(base, key, model, dialect string) *int {
	return outputCapContextImpl(context.Background(), base, key, model, dialect)
}

func outputCapContext(ctx context.Context, base, key, model, dialect string) *int {
	if !sameProbeFunc(outputCapFn, outputCap) {
		return outputCapFn(base, key, model, dialect)
	}
	return outputCapContextImpl(ctx, base, key, model, dialect)
}

func outputCapContextImpl(ctx context.Context, base, key, model, dialect string) *int {
	if dialect == "responses" || dialect == "unusable" {
		return nil // /responses uses max_output_tokens, which gateways reject
	}
	path, hdr, stopKey := "/v1/chat/completions", bearer(key), "stop"
	if dialect == "anthropic" {
		path, hdr, stopKey = "/v1/messages", anthropicHeaders(key), "stop_sequences"
	}
	body := map[string]any{"model": model, "max_tokens": ccMaxTokens, "messages": hi(),
		stopKey: []any{"\n\n"}}
	status, note := postImplContext(ctx, ctxwindow.APIURL(base, path), body, hdr)
	if status == 200 {
		return nil
	}
	m := outCap.FindStringSubmatch(note)
	if m == nil {
		return nil
	}
	n, _ := strconv.Atoi(m[1])
	return &n
}

// reasonsByDefault is true only when unrequested thinking can also be disabled
// safely (kimi-k3 pathology, 2026-08-16): always-thinking models reject the
// control and must retain native behavior. Any probe failure answers false.
func reasonsByDefault(base, key, model string) bool {
	return reasonsByDefaultContextImpl(context.Background(), base, key, model)
}

func reasonsByDefaultContext(ctx context.Context, base, key, model string) bool {
	if !sameProbeFunc(reasonsFn, reasonsByDefault) {
		return reasonsFn(base, key, model)
	}
	return reasonsByDefaultContextImpl(ctx, base, key, model)
}

func reasonsByDefaultContextImpl(ctx context.Context, base, key, model string) bool {
	headers := anthropicHeaders(key)
	request := map[string]any{"model": model, "max_tokens": 512, "messages": hi()}
	body := postJSONContext(ctx, ctxwindow.APIURL(base, "/v1/messages"), request, headers)
	if body == nil {
		return false
	}
	reasons := false
	if content, ok := body["content"].([]any); ok {
		for _, b := range content {
			if m, ok := b.(map[string]any); ok && m["type"] == "thinking" {
				reasons = true
			}
		}
	}
	if !reasons {
		return false
	}
	request["thinking"] = map[string]any{"type": "disabled"}
	return postJSONContext(ctx, ctxwindow.APIURL(base, "/v1/messages"), request, headers) != nil
}

// recyclesToolIDs is true when the upstream mints deterministic tool_use ids
// (the same id on two independent responses). Any probe failure answers false,
// and an id that is not a string is a shaky reading too: comparing two decoded
// JSON objects with == panics.
func recyclesToolIDs(base, key, model string) bool {
	return recyclesToolIDsContextImpl(context.Background(), base, key, model)
}

func recyclesToolIDsContext(ctx context.Context, base, key, model string) bool {
	if !sameProbeFunc(recyclesFn, recyclesToolIDs) {
		return recyclesFn(base, key, model)
	}
	return recyclesToolIDsContextImpl(ctx, base, key, model)
}

func recyclesToolIDsContextImpl(ctx context.Context, base, key, model string) bool {
	var seen [2]string
	for i := range seen {
		body := postJSONContext(ctx, ctxwindow.APIURL(base, "/v1/messages"),
			map[string]any{"model": model, "max_tokens": 64, "tools": toolProbe,
				"messages": []any{map[string]any{"role": "user", "content": "Call probe_tool with x=1. No prose."}}},
			anthropicHeaders(key))
		if body == nil {
			return false
		}
		content, _ := body["content"].([]any)
		found := false
		for _, b := range content {
			if m, ok := b.(map[string]any); ok && m["type"] == "tool_use" {
				id, ok := m["id"].(string)
				if !ok {
					return false
				}
				seen[i], found = id, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return seen[0] == seen[1]
}

// serving reports whether a loopback endpoint answers /v1/models with 200.
func serving(port int, key string) bool {
	resp, err := do(loopback, "GET", "http://127.0.0.1:"+strconv.Itoa(port)+"/v1/models", nil,
		map[string]string{"x-api-key": key}, 5*time.Second)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200
}

// answered reports whether a loopback endpoint answers at all — any HTTP
// status, and no credential on the wire. The shim answers a HEAD itself (it
// relays only GET, POST, PUT and DELETE), so a direct-route gateway that
// offers no model list still reads as ready, and the readiness probe never
// travels upstream (#357).
func answered(port int) bool {
	resp, err := do(loopback, "HEAD", "http://127.0.0.1:"+strconv.Itoa(port)+"/", nil, nil, 5*time.Second)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return true
}
