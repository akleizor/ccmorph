package ops

import (
	"context"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/wire"
)

// listingURL is the one listing endpoint every reader asks: the largest page
// at <base>/v1/models, so a route answers every reader of its listing with the
// same body.
func listingURL(base string) string {
	return ctxwindow.APIURL(base, "/v1/models?limit=1000")
}

func readConf(path string) (map[string]string, error) {
	_, fields, err := ctxwindow.ReadConf(path)
	return fields, err
}

func keyedHeaders(key string) [][2]string {
	return [][2]string{{"x-api-key", key}, {"Authorization", "Bearer " + key}}
}

func listingHeaders(key string, extra ...string) [][2]string {
	out := keyedHeaders(key)
	for _, h := range extra {
		if k, v, ok := strings.Cut(h, ":"); ok {
			out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	}
	return out
}

func listingBody(base, key string, strip []string, connect, window time.Duration, extra ...string) (string, bool) {
	res := store.NativeReq{
		URL:     listingURL(base),
		Headers: listingHeaders(key, extra...),
		Strip:   strip,
		Connect: connect,
		Window:  window,
	}.Do(context.Background())
	if res.Err != nil || !res.Answered || res.Status < 200 || res.Status >= 300 {
		return "", false
	}
	return string(res.Body), true
}

// LaunchListing is the per-launch /v1/models listing: GET <base>/v1/models?limit=1000
// with x-api-key and Bearer headers, sending anthropic-version, the body
// undisguised. ok is false on a non-2xx answer or nothing. The ambient HTTPS_PROXY
// is honoured: it is how a bridge reaches a private endpoint.
func LaunchListing(base, key string, maxSeconds int) (body string, ok bool) {
	raw, ok := listingBody(base, key, nil, 2*time.Second, time.Duration(maxSeconds)*time.Second, wire.AnthropicVersionHeader)
	if !ok || raw == "" {
		return "", false
	}
	return undisguise(raw), true
}

// modelsListing is the listing `ccmorph models` and model-known read: no
// anthropic-version (proxies disguise non-Claude ids when they see it).
func modelsListing(base, key string, _ io.Writer) (body string, ok bool) {
	raw, ok := listingBody(base, key, nil, 2*time.Second, 20*time.Second)
	if !ok || raw == "" {
		return "", false
	}
	return undisguise(raw), true
}

// ModelsAnswerWhy is modelsListing for a person: status is the HTTP status the
// endpoint refused the request with, 0 when nothing answered; and why, when
// nothing answered, is the cause in plain words, "" when WhyUnreachable cannot
// name it (#260).
func ModelsAnswerWhy(base, key string) (body string, status int, why string, ok bool) {
	return modelsAnswer(base, key, true)
}

func modelsAnswer(base, key string, name bool) (body string, status int, why string, ok bool) {
	start := time.Now()
	res := store.NativeReq{URL: listingURL(base), Headers: keyedHeaders(key), Connect: 2 * time.Second, Window: 20 * time.Second}.
		Do(context.Background())
	if res.Err == nil && res.Answered && res.Status >= 200 && res.Status < 400 && len(res.Body) > 0 {
		return undisguise(string(res.Body)), 0, "", true
	}
	if res.Answered && res.Status >= 400 {
		return "", res.Status, "", false
	}
	if res.Answered && res.Err == nil {
		return "", 0, "", false
	}
	if name {
		why = WhyUnreachable(base, res.Err, time.Since(start))
	}
	return "", 0, why, false
}

// ListingReply is the one listing request set's model check reads (gh728),
// with what that request met kept instead of asked again: body is the
// undisguised listing, empty when none came back; status is the HTTP status
// the endpoint refused the request with, 0 when the answer was not a refusal;
// answered is whether any HTTP answer arrived. A status the endpoint sent is
// kept even when the transfer broke after the status line, so a body that did
// not arrive never turns an answer into silence.
func ListingReply(base, key string) (body string, status int, answered bool) {
	res := store.NativeReq{URL: listingURL(base), Headers: keyedHeaders(key), Connect: 2 * time.Second, Window: 20 * time.Second}.
		Do(context.Background())
	if !res.Answered {
		return "", 0, false
	}
	if res.Err == nil && res.Status >= 200 && res.Status < 400 {
		return undisguise(string(res.Body)), 0, true
	}
	if res.Status >= 400 {
		status = res.Status
	}
	return "", status, true
}

// IsLoopbackURL reports whether raw parses as an http/https URL targeting this
// machine's loopback (127.0.0.0/8, ::1, or localhost). Native calls bypass
// ambient proxies for these targets only (#1243).
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return netroute.Loopback(u)
}

var quotedDisguise = regexp.MustCompile(`"(claude-[^"]*-dd-[^"]+)"`)

// undisguise restores every quoted claude-<cover>-dd-<reversed> id to its real id.
func undisguise(body string) string {
	return quotedDisguise.ReplaceAllStringFunc(body, func(q string) string {
		return `"` + ctxwindow.RealID(q[1:len(q)-1]) + `"`
	})
}

// Served is whether a route serves a model.
type Served int

const (
	ServedYes Served = iota
	ServedNo
	ServedUnknown // cannot tell
)

// ModelServed reports whether the route serves want. Tier aliases always resolve; a
// native route needs a claude-* id; a provider's catalogue lives in its bridge, so
// only a claude-* id is a definite no there.
func ModelServed(want, typ, base, modelMap, key string) Served {
	p := probeServed(want, typ, base, modelMap, key, modelsListingFetch)
	if p.decided {
		return p.answer
	}
	return Served(modelInListing(p.listing, p.want, p.modelMap))
}

// ContextServed reports whether the route's listing carries want the way
// `ccmorph models` prints it: with the id as spelled, so a model the map
// rewrites still counts through its target (#370). ModelServed stays the
// launch judgement — the target is what a session runs. The listing is asked
// with the probe's bounds, not the models verb's, because the caller is set's
// post-save warning: a route that will not answer must not hold the save (#449).
func ContextServed(want, typ, base, modelMap, key string) Served {
	p := probeServed(want, typ, base, modelMap, key, boundedListingFetch)
	if p.decided {
		return p.answer
	}
	if modelInListing(p.listing, p.want, "") == 0 {
		return ServedYes
	}
	return Served(modelInListing(p.listing, p.want, p.modelMap))
}

// ServedByListing is ModelServed's last step over a listing the caller already
// fetched: ServedYes when the listing carries want, ServedNo when a readable,
// complete one proves it absent, and ServedUnknown when the body is no listing
// the judgement can read at all — a {} answer, a paged page, a malformed body.
// That third state is the one that saves unchecked (gh728): an endpoint that
// answered is not one that checked.
func ServedByListing(listing, want, mapJSON string) Served {
	return Served(modelInListing(listing, want, mapJSON))
}

// listingFetch asks a route for the model listing a served judgement reads. ok
// is false when no body came back — nothing answered, or an HTTP error — which
// the judgement answers as ServedUnknown; a body that did come back is the
// listing reader's to judge.
type listingFetch func(base, key string) (body string, ok bool)

// modelsListingFetch is the full listing `ccmorph models` reads, with its 20 s
// whole-transfer bound.
func modelsListingFetch(base, key string) (string, bool) {
	return modelsListing(base, key, io.Discard)
}

var boundedListingWhole = 5 * time.Second

// boundedListingFetch asks the listing the models verb reads under the
// never-failing probe's bounds: 2 s to connect, 5 s whole, so a route that
// will not answer cannot hold a caller past them (#449).
func boundedListingFetch(base, key string) (string, bool) {
	raw, ok := listingBody(base, key, nil, 2*time.Second, boundedListingWhole)
	if !ok || raw == "" {
		return "", false
	}
	return undisguise(raw), true
}

// servedProbe is the shared prologue of the two served judgements: the
// judgement a listing is not asked for, the native route's unused map dropped,
// the empty-key answer and the listing fetch. decided says answer is final;
// otherwise listing is the fetched body and want and modelMap are what the
// caller's own last step judges.
type servedProbe struct {
	listing        string
	want, modelMap string
	answer         Served
	decided        bool
}

func probeServed(want, typ, base, modelMap, key string, fetch listingFetch) servedProbe {
	p := servedProbe{}
	p.want, p.answer, p.decided = servedBeforeListing(want, typ, base)
	if p.decided {
		return p
	}
	// Native routes launch without an adapter, so their maps are unused.
	if strings.TrimSuffix(base, "/") == wire.AnthropicBaseURL {
		modelMap = ""
	}
	p.modelMap = modelMap
	if strings.TrimSpace(key) == "" {
		p.answer, p.decided = ServedUnknown, true
		return p
	}
	listing, ok := fetch(base, key)
	if !ok {
		p.answer, p.decided = ServedUnknown, true
		return p
	}
	p.listing = listing
	return p
}

// tierAnswer resolves the cases that never depend on a route listing: blank
// inputs (ServedUnknown) and tier aliases (ServedYes), after stripping [1m].
func tierAnswer(want string) (spelled string, answer Served, decided bool) {
	want = modelid.TrimWindowMarker(want)
	word := modelid.TierWord(want)
	switch {
	case word == "":
		return want, ServedUnknown, true
	case modelid.IsTier(word):
		return want, ServedYes, true
	}
	return want, ServedUnknown, false
}

// servedBeforeListing is the judgement a listing is not asked for: want minus
// any [1m], the tier aliases, and the provider and bare-route answers. decided
// says the answer is final; otherwise the caller asks the route's listing.
func servedBeforeListing(want, typ, base string) (spelled string, answer Served, decided bool) {
	// The strip is modelid.TrimWindowMarker's and the word modelid.TierWord's — the one answer
	// each gives everywhere a model is named — so a tier word in either case,
	// with or without its marker, is served here exactly as it resolves
	// elsewhere (#539).
	if spelled, answer, decided := tierAnswer(want); decided {
		return spelled, answer, true
	}
	want = modelid.TrimWindowMarker(want)
	switch {
	case typ == "provider":
		if strings.HasPrefix(want, "claude-") {
			return want, ServedNo, true
		}
		return want, ServedUnknown, true
	case base == "":
		if strings.HasPrefix(want, "claude-") {
			return want, ServedYes, true
		}
		return want, ServedNo, true
	}
	return want, ServedUnknown, false
}

func hasBaseVariant[V any](m map[string]V, base string) bool {
	for k := range m {
		if len(k) <= len(base)+1 || !strings.HasPrefix(k, base+"-") {
			continue
		}
		suffix := strings.ToLower(k[len(base)+1:])
		if suffix == "none" {
			return true
		}
		for _, lvl := range profile.Efforts() {
			if suffix == lvl {
				return true
			}
		}
	}
	return false
}

// ProviderModelServed judges a provider route that serves Claude-family models
// (e.g. agy / antigravity) without calling the bridge: tier aliases always
// resolve; when probed models (sized values or unsizeable misses) are cached,
// membership decides; before the first probe, answer ServedUnknown so served
// Claude ids are not falsely refused.
func ProviderModelServed(want string, discovered map[string]int64, misses map[string]string) Served {
	spelled, answer, decided := tierAnswer(want)
	if decided {
		return answer
	}
	if len(discovered) == 0 && len(misses) == 0 {
		return ServedUnknown
	}
	if _, ok := discovered[spelled]; ok {
		return ServedYes
	}
	if _, ok := misses[spelled]; ok {
		return ServedYes
	}
	if hasBaseVariant(discovered, spelled) || hasBaseVariant(misses, spelled) {
		return ServedYes
	}
	return ServedNo
}
