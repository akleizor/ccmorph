package ops

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const catalogue = `{"data":[{"id":"served-target"},{"id":"literal-id"},{"id":"embed-only","capabilities":{"chat_completion":false}},{"id":"listed-alias"}]}`

// listingServer serves one listing answer on a loopback port, with no ambient
// proxy. It returns the base URL.
func listingServer(t *testing.T, body string, status int, check func(*http.Request)) string {
	t.Helper()
	noProxy(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// proxyListing points the plain and secure proxy variables at a stub proxy
// answering body/status, so requests to any non-loopback host meet it.
func proxyListing(t *testing.T, body string, status int, check func(*http.Request)) {
	t.Helper()
	p := newStubProxy(t, func(r *http.Request) stubReply {
		if check != nil {
			check(r)
		}
		return stubReply{status: status, body: body}
	})
	useProxyEnv(t, p.URL)
}

// A mapped alias is served when the shim would map it onto a listed id; a native
// endpoint ignores the map, as its launch runs no adapter.
func TestModelServedMatchesTheShimsMappingScope(t *testing.T) {
	proxyListing(t, catalogue, 200, nil)
	const mapJSON = `{"mapped-alias":"served-target","literal-id":"absent-target","window-target":"served-target[1m]","nonchat-alias":"embed-only","listed-alias":"absent-target","chain-alias":"mapped-alias"}`
	mapped := map[string]Served{"mapped-alias": ServedYes, "mapped-alias[1M]": ServedYes, "mapped-alias[1m]": ServedYes, "window-target": ServedYes}
	native := map[string]Served{"literal-id": ServedYes, "literal-id[1M]": ServedYes, "listed-alias": ServedYes}
	for _, base := range []string{"https://api.anthropic.com", "https://api.anthropic.com/", "http://mapped.invalid"} {
		want := native
		if strings.HasPrefix(base, "http://") {
			want = mapped
		}
		for _, req := range []string{"mapped-alias", "mapped-alias[1M]", "mapped-alias[1m]", "window-target", "literal-id", "literal-id[1M]", "nonchat-alias", "listed-alias", "chain-alias", "unmapped-alias"} {
			exp, ok := want[req]
			if !ok {
				exp = ServedNo
			}
			if got := ModelServed(req, "apikey", base, mapJSON, "test-key"); got != exp {
				t.Errorf("%s %s: got %d, want %d", base, req, got, exp)
			}
		}
	}
	// #539: a tier word answers ServedYes on every route in any case or
	// spelling — the one answer every surface that names a model gives it.
	for _, req := range []string{"OPUS", "opus[1M]"} {
		for _, base := range []string{"https://api.anthropic.com", "http://mapped.invalid"} {
			if got := ModelServed(req, "apikey", base, mapJSON, "test-key"); got != ServedYes {
				t.Errorf("%s %s: got %d, want ServedYes", base, req, got)
			}
		}
	}
}

// ContextServed agrees with the listing `ccmorph models` prints, not with the
// map a launch follows: a mapped-away id the listing still spells is carried,
// and so is an id counted through its target, while ModelServed keeps judging
// the target a session runs (issue #370).
func TestContextServedAsksTheListingTheModelsVerbPrints(t *testing.T) {
	const mapJSON = `{"literal-id":"absent-target","mapped-alias":"served-target"}`
	rows, ok := GwModels("", false, catalogue)
	if !ok {
		t.Fatalf("the listing must be printable")
	}
	prints := map[string]bool{}
	for _, r := range rows {
		prints[r.ID] = true
	}
	if !prints["literal-id"] {
		t.Errorf("the premise fails: `ccmorph models` does not print literal-id: %v", rows)
	}
	// #558: a reply that parses but carries no data list — a proxy's error
	// object, a 3xx body — is no listing to print either: the models column
	// refuses it rather than answering a confident nothing.
	for _, body := range []string{`{"error":{"message":"rate limited"}}`, `{"message":"Moved Permanently"}`} {
		if _, ok := GwModels("", false, body); ok {
			t.Errorf("a reply with no data list must not print as the models column: %s", body)
		}
	}
	// #562: the catalogue lists embed-only, and the models verb prints nothing for it.
	if prints["embed-only"] {
		t.Errorf("the premise fails: `ccmorph models` prints the chat-denied embed-only: %v", rows)
	}
	// ContextServed bounds its asking (#449) but reads the same plain listing
	// the models verb prints, so one catalogue answers both judgements.
	srv := listingServer(t, catalogue, 200, nil)
	for _, c := range []struct {
		model                 string
		contextServed, launch Served
	}{
		{"literal-id", ServedYes, ServedNo},    // the listing spells it; its target is absent
		{"mapped-alias", ServedYes, ServedYes}, // carried through its target
		{"served-target", ServedYes, ServedYes},
		{"unmapped-alias", ServedNo, ServedNo},
		{"embed-only", ServedNo, ServedNo}, // chat-denied, so `ccmorph models` prints nothing
	} {
		if got := ContextServed(c.model, "apikey", srv, mapJSON, "test-key"); got != c.contextServed {
			t.Errorf("ContextServed %s: got %d, want %d", c.model, got, c.contextServed)
		}
		if got := ModelServed(c.model, "apikey", srv, mapJSON, "test-key"); got != c.launch {
			t.Errorf("ModelServed %s: got %d, want %d", c.model, got, c.launch)
		}
	}
	// A native route runs no adapter, so its map is unused there as everywhere.
	proxyListing(t, catalogue, 200, nil)
	if got := ContextServed("literal-id", "apikey", "https://api.anthropic.com", mapJSON, "test-key"); got != ServedYes {
		t.Errorf("native literal-id: got %d, want %d", got, ServedYes)
	}
}

// #449: set's post-save warning must not hold the save on a route that will not
// answer. It asks the listing the models verb reads with the probe's 2 s/5 s
// bounds, not that verb's 20 s, and only a body that came back is an answer: a
// route that does not answer inside them, or refuses, or answers with a body
// that is not a listing (#558), is Unknown — the warning says nothing — rather
// than a no.
func TestContextServedGivesUpOnARouteThatDoesNotAnswer(t *testing.T) {
	t.Run("a timed-out route", func(t *testing.T) {
		noProxy(t)
		old := boundedListingWhole
		boundedListingWhole = 150 * time.Millisecond
		t.Cleanup(func() { boundedListingWhole = old })
		srv := silentServer(t)
		if got := ContextServed("absent-chat", "apikey", srv.URL, "", "k"); got != ServedUnknown {
			t.Fatalf("a route that timed out must be ServedUnknown, got %d", got)
		}
	})
	t.Run("a non-2xx answer", func(t *testing.T) {
		// A 404's error body must never pose as a listing.
		srv := listingServer(t, `{"error":{"message":"not found"}}`, 404, nil)
		if got := ContextServed("absent-chat", "apikey", srv, "", "k"); got != ServedUnknown {
			t.Fatalf("a refused request must be ServedUnknown, got %d", got)
		}
	})
	t.Run("an answer that is not a listing", func(t *testing.T) {
		// #558: a 200 error object — or a 3xx body — parses as JSON but
		// carries no data list, so it cannot prove a model absent either: the
		// warning says nothing, exactly like a route that did not answer.
		for _, c := range []struct {
			status int
			body   string
		}{
			{200, `{"error":{"message":"rate limited"}}`},
			{302, `{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}`},
		} {
			srv := listingServer(t, c.body, c.status, nil)
			if got := ContextServed("absent-chat", "apikey", srv, "", "k"); got != ServedUnknown {
				t.Errorf("%d %s: a reply with no data list must be ServedUnknown, got %d", c.status, c.body, got)
			}
		}
	})
	t.Run("a listing that answers", func(t *testing.T) {
		srv := listingServer(t, `{"data":[{"id":"served-target"}]}`, 200, nil)
		if got := ContextServed("served-target", "apikey", srv, "", "k"); got != ServedYes {
			t.Errorf("a listed id must be ServedYes, got %d", got)
		}
		if got := ContextServed("absent-chat", "apikey", srv, "", "k"); got != ServedNo {
			t.Errorf("a complete listing that lacks the id must be ServedNo, got %d", got)
		}
	})
	t.Run("the models verb's own request under the probe's bounds", func(t *testing.T) {
		// #558: the bounded fetch and the models verb share one request shape:
		// same URL and headers, only the bounds differ.
		var seen []*http.Request
		srv := listingServer(t, `{"data":[{"id":"served-target"}]}`, 200, func(r *http.Request) {
			seen = append(seen, r.Clone(r.Context()))
		})
		if body, ok := modelsListing(srv, "k"); !ok || !strings.Contains(body, "served-target") {
			t.Fatalf("modelsListing = %q %v", body, ok)
		}
		if got := ContextServed("served-target", "apikey", srv, "", "k"); got != ServedYes {
			t.Fatalf("a listed id must be ServedYes, got %d", got)
		}
		if len(seen) != 2 {
			t.Fatalf("saw %d requests, want 2", len(seen))
		}
		if seen[0].URL.RequestURI() != seen[1].URL.RequestURI() {
			t.Errorf("requests differ: %s vs %s", seen[0].URL.RequestURI(), seen[1].URL.RequestURI())
		}
		for _, h := range []string{"x-api-key", "Authorization"} {
			if seen[0].Header.Get(h) != seen[1].Header.Get(h) {
				t.Errorf("header %s differs: %q vs %q", h, seen[0].Header.Get(h), seen[1].Header.Get(h))
			}
		}
		if seen[0].Header.Get("anthropic-version") != "" {
			t.Errorf("the listing request must not send anthropic-version: %v", seen[0].Header)
		}
	})
}

// A catalogue that cannot prove absence leaves a carried model alone (2); an
// explicit chat denial is a definite no, undeclared capabilities stay carryable,
// and only a terminal window suffix is stripped before comparing.
func TestModelServedWordsUncertaintyAndAbsence(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		model      string
		want       Served
	}{
		{"has_more", `{"has_more":true,"data":[{"id":"other-model"}]}`, 200, "absent-chat", ServedUnknown},
		{"has_more still serves a listed id", `{"has_more":true,"data":[{"id":"alpha-chat"}]}`, 200, "alpha-chat", ServedYes},
		{"non-string id", `{"data":[{"id":[]},{"id":"other-model"}]}`, 200, "absent-chat", ServedUnknown},
		{"http error", `{"error":{"message":"rate limited"}}`, 500, "alpha-chat", ServedUnknown},
		// #558: the same body on a 200 — or a 3xx body — parses but lists
		// nothing, so it cannot prove a model absent either; only a data list,
		// empty or not, is a route's own answer.
		{"an error object on a 200", `{"error":{"message":"rate limited"}}`, 200, "alpha-chat", ServedUnknown},
		{"a 3xx body", `{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}`, 302, "alpha-chat", ServedUnknown},
		{"object data", `{"data":{"alpha-chat":{}}}`, 200, "alpha-chat", ServedUnknown},
		{"string data", `{"data":"alpha-chat"}`, 200, "alpha-chat", ServedUnknown},
		{"bare array", `[{"id":"alpha-chat"}]`, 200, "alpha-chat", ServedUnknown},
		{"an empty listing", `{"data":[]}`, 200, "absent-chat", ServedNo},
		{"explicit non-chat", `{"data":[{"id":[]},{"id":"image-only","capabilities":{"chat_completion":false}}]}`, 200, "image-only", ServedNo},
		{"undeclared chat", `{"data":[{"id":"undeclared-chat","capabilities":{"embeddings":true}}]}`, 200, "undeclared-chat", ServedYes},
		{"bracketed id intact", `{"data":[{"id":"vendor[beta]"}]}`, 200, "vendor[beta]", ServedYes},
		{"terminal 1m stripped", `{"data":[{"id":"vendor[beta]"}]}`, 200, "vendor[beta][1m]", ServedYes},
		{"terminal 1M stripped", `{"data":[{"id":"vendor[beta]"}]}`, 200, "vendor[beta][1M]", ServedYes},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := listingServer(t, c.body, c.status, nil)
			if got := ModelServed(c.model, "apikey", srv, "", "test-key"); got != c.want {
				t.Errorf("%s: got %d, want %d", c.name, got, c.want)
			}
		})
	}
	srv := listingServer(t, "", 500, nil)
	if got := ModelServed("mapped-alias", "apikey", srv, `{"mapped-alias":"absent-target"}`, "test-key"); got != ServedUnknown {
		t.Errorf("a failed endpoint must preserve a mapped model, got %d", got)
	}
}

// The listing request asks for the largest page, keeps the ambient proxy, and
// sends both credential headers in-process.
func TestModelsListingRequestShape(t *testing.T) {
	var got *http.Request
	p := newStubProxy(t, func(r *http.Request) stubReply {
		got = r.Clone(r.Context())
		return stubReply{status: 200, body: `{"has_more":true,"data":[{"id":"alpha-chat"}]}`}
	})
	useProxyEnv(t, p.URL)
	body, ok := modelsListing("http://proxy.invalid", "test-key")
	if !ok || !strings.Contains(body, "alpha-chat") {
		t.Fatalf("the first catalogue page must stay usable: %q %v", body, ok)
	}
	if got == nil {
		t.Fatal("the ambient proxy saw no request")
	}
	if got.URL.String() != "http://proxy.invalid/v1/models?limit=1000" {
		t.Errorf("request URL = %q, want the largest page", got.URL.String())
	}
	if got.Header.Get("x-api-key") != "test-key" || got.Header.Get("Authorization") != "Bearer test-key" {
		t.Errorf("request headers lack the key: %v", got.Header)
	}
	if got.Header.Get("anthropic-version") != "" {
		t.Errorf("the listing request must not send anthropic-version: %v", got.Header)
	}
	if rows, ok := GwModels("", false, body); !ok || len(rows) != 1 || rows[0].ID != "alpha-chat" {
		t.Errorf("the first page must list its chat model, got %v %v", rows, ok)
	}
}

// The second column of the model list names the model: the owner when the
// listing carries one, else the display name Anthropic-shaped listings carry,
// and empty when there is neither — never a lone question mark, which named
// nothing (#279).
func TestGwModelsSecondColumnCarriesOwnerOrDisplayName(t *testing.T) {
	t.Parallel()
	const body = `{"data":[
	 {"id":"owned-chat","owned_by":"vendor-a"},
	 {"id":"named-chat","display_name":"Fake Claude 1"},
	 {"id":"both-chat","owned_by":"vendor-a","display_name":"Fake Both 1"},
	 {"id":"bare-chat"}
	]}`
	want := map[string]string{
		"owned-chat": "vendor-a",
		"named-chat": "Fake Claude 1",
		"both-chat":  "vendor-a",
		"bare-chat":  "",
	}
	rows, ok := GwModels("", false, body)
	if !ok || len(rows) != len(want) {
		t.Fatalf("every chat model must be listed, got %v (ok %v)", rows, ok)
	}
	for _, r := range rows {
		if r.Label != want[r.ID] {
			t.Errorf("%s: second column %q, want %q", r.ID, r.Label, want[r.ID])
		}
	}
}

// An endpoint that answered says so with a status, so a caller can tell a refused
// key from a network that never carried the request; a listing that worked keeps
// its body and status 0.
func TestModelsAnswerReadsTheRefusedStatus(t *testing.T) {
	for _, c := range []struct {
		name       string
		status     int
		closed     bool
		wantStatus int
		wantOK     bool
	}{
		{"a rejected key", 401, false, 401, false},
		{"a forbidden key", 403, false, 403, false},
		{"a wrong path", 404, false, 404, false},
		{"a server fault", 500, false, 500, false},
		{"nothing answered", 0, true, 0, false},
		{"a served listing", 200, false, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := ""
			if c.closed {
				base = closedLoopbackURL(t)
			} else {
				base = listingServer(t, catalogue, c.status, nil)
			}
			body, status, why, ok := ModelsAnswerWhy(base, "test-key")
			if want := "connection refused"; c.closed && !strings.Contains(why, want) {
				t.Errorf("why = %q, want %q", why, want)
			}
			if ok != c.wantOK || status != c.wantStatus {
				t.Fatalf("got ok=%v status=%d, want ok=%v status=%d", ok, status, c.wantOK, c.wantStatus)
			}
			if c.wantOK && !strings.Contains(body, "served-target") {
				t.Errorf("a served listing must keep its body, got %q", body)
			}
		})
	}
}

// ListingReply keeps what set's one listing request met (gh728): an empty 2xx
// is an answer, a refused status is an answer with that status, and only a
// request no HTTP answer reached is silence.
func TestListingReplyKeepsWhatItsOneRequestMet(t *testing.T) {
	for _, c := range []struct {
		name         string
		status       int
		body         string
		closed       bool
		wantBody     string
		wantStatus   int
		wantAnswered bool
	}{
		{"an empty 204", 204, "", false, "", 0, true},
		{"a body that is no listing", 200, "{}", false, "{}", 0, true},
		{"a served listing", 200, catalogue, false, catalogue, 0, true},
		{"a refused request", 404, catalogue, false, "", 404, true},
		{"a server fault", 500, catalogue, false, "", 500, true},
		{"an unresolvable host", 0, "", true, "", 0, false},
		{"a refused connection", 0, "", true, "", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := ""
			if c.closed {
				base = closedLoopbackURL(t)
			} else {
				base = listingServer(t, c.body, c.status, nil)
			}
			body, status, answered := ListingReply(base, "test-key")
			if body != c.wantBody || status != c.wantStatus || answered != c.wantAnswered {
				t.Fatalf("got body=%q status=%d answered=%v, want body=%q status=%d answered=%v",
					body, status, answered, c.wantBody, c.wantStatus, c.wantAnswered)
			}
		})
	}
}

// A body cut short after the status line is an answer, not silence (gh728): a
// transfer that breaks after the status arrived would blame the network for an
// endpoint that spoke. The status is the answer, kept even though no listing
// arrived.
func TestListingReplyKeepsTheStatusOfATruncatedTransfer(t *testing.T) {
	noProxy(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n{\"data\":[")
			}(conn)
		}
	}()
	base := "http://" + ln.Addr().String()
	body, status, answered := ListingReply(base, "test-key")
	if body != "" || status != 0 || !answered {
		t.Fatalf("got body=%q status=%d answered=%v, want an empty body, status 0 and answered", body, status, answered)
	}
}

// ServedRefusal is the one message set, run and doctor print for an id a
// reachable listing does not serve (#267): the id as the person spelled it, the
// closest listed ids, and every chat-capable id the listing serves. Everything
// a listing cannot adjudicate -- a served or mapped id, a tier alias, a value
// not shaped like a model id, an unreadable or paged listing -- declines
// so the caller proceeds exactly as before.
func TestServedRefusalNamesTheClosestAndServedIds(t *testing.T) {
	t.Parallel()
	family := `{"data":[{"id":"glm-4.0"},{"id":"glm-4.5"},{"id":"glm-4.5-air"},{"id":"glm-4.6"},{"id":"embed-only","capabilities":{"chat_completion":false}}]}`
	for _, c := range []struct {
		name, body, want, mapJSON string
		refuse                    bool
		contains                  []string
	}{
		{"unserved, nearest first, three at most", family, "glm-4.6-air", "", true,
			[]string{"'glm-4.6-air' is not served by gw", "closest: glm-4.5-air, glm-4.6, glm-4.5",
				"served: glm-4.0, glm-4.5, glm-4.5-air, glm-4.6"}},
		{"no id is close enough", family, "totally-different", "", true,
			[]string{"'totally-different' is not served by gw; served: glm-4.0, glm-4.5, glm-4.5-air, glm-4.6"}},
		{"a chat-denied id is refused and not offered", family, "embed-only", "", true,
			[]string{"'embed-only' is not served by gw", "served: glm-4.0, glm-4.5, glm-4.5-air, glm-4.6"}},
		{"the window marker is judged stripped but quoted whole", family, "glm-4.5-max[1m]", "", true,
			[]string{"'glm-4.5-max[1m]' is not served by gw"}},
		{"a served id is not refused", family, "glm-4.6", "", false, nil},
		{"a window marker over a served id is not refused", family, "glm-4.6[1m]", "", false, nil},
		{"a mapped id is judged by its target", family, "alias", `{"alias":"glm-4.6"}`, false, nil},
		{"a mapped id whose target is absent is refused", family, "alias", `{"alias":"absent-target"}`, true,
			[]string{"'alias' is not served by gw"}},
		{"a tier alias always resolves", family, "sonnet", "", false, nil},
		// #539: the strip and the tier test are the one answers every surface
		// gives a model id, so a tier word declines in any case or spelling
		// and a mapped target's marker is read in either case too.
		{"a tier word with its marker is a tier alias", family, "opus[1m]", "", false, nil},
		{"a tier word's other marker case is a tier alias", family, "opus[1M]", "", false, nil},
		{"an uppercase tier word is a tier alias", family, "OPUS", "", false, nil},
		{"a mapped target's other marker case is judged stripped", family, "alias", `{"alias":"glm-4.6[1M]"}`, false, nil},
		{"a flag-shaped value is not a model id", family, "--menu", "", false, nil},
		{"a picker token is not a model id", family, "?", "", false, nil},
		{"a spaced value is not a model id", family, "kimi k3", "", false, nil},
		{"a complete listing that serves nothing proves absence", `{"data":[]}`, "glm-4.6-air", "", true,
			[]string{"'glm-4.6-air' is not served by gw", "served: (none)"}},
		{"a listing of only chat-denied ids serves nothing", `{"data":[{"id":"embed-only","capabilities":{"chat_completion":false}}]}`, "glm-4.6-air", "", true,
			[]string{"'glm-4.6-air' is not served by gw", "served: (none)"}},
		{"a paged empty listing cannot adjudicate", `{"has_more":true,"data":[]}`, "glm-4.6-air", "", false, nil},
		{"a listing without data cannot adjudicate", `{}`, "glm-4.6-air", "", false, nil},
		{"a paged listing cannot adjudicate", `{"has_more":true,"data":[{"id":"glm-4.6"}]}`, "glm-4.6-air", "", false, nil},
		{"an unreadable listing cannot adjudicate", `{"data":"not-a-list"}`, "glm-4.6-air", "", false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg, refuse := ServedRefusal(c.body, c.want, c.mapJSON, "gw")
			if refuse != c.refuse {
				t.Fatalf("refused=%v, want %v (msg: %q)", refuse, c.refuse, msg)
			}
			for _, want := range c.contains {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q lacks %q", msg, want)
				}
			}
		})
	}
}

var _ = time.Second
