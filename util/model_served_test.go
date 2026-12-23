package util

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeCurl puts a curl on PATH that records its arguments and stdin config, prints
// the listing body and exits with rc, so ModelServed meets a catalogue without a
// network. A complaint, when given, is curl's stderr. It returns the directory the
// request log lands in. The stub executable is shared by the test binary; each
// call rewrites only the snippet it sources.
func fakeCurl(t *testing.T, body string, rc int, complaint ...string) string {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "body"), []byte(body), 0o600)
	said := ""
	if len(complaint) > 0 {
		said = complaint[0] + "\n"
	}
	os.WriteFile(filepath.Join(dir, "complaint"), []byte(said), 0o600)
	os.WriteFile(filepath.Join(dir, "rc"), []byte(strconv.Itoa(rc)), 0o600)
	script := "printf 'PROXY=%s\\n' \"$HTTPS_PROXY\" > '" + dir + "/request'\n" +
		"for a do printf 'ARG=%s\\n' \"$a\"; done >> '" + dir + "/request'\n" +
		"cat >> '" + dir + "/request'\n" +
		"cat '" + dir + "/body'\n" +
		"if [ -s '" + dir + "/complaint' ]; then cat '" + dir + "/complaint' >&2; fi\n" +
		"exit \"$(cat '" + dir + "/rc')\"\n"
	if err := os.WriteFile(filepath.Join(dir, "script"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_TEST_CURL_BODY", filepath.Join(dir, "script"))
	t.Setenv("PATH", testCurlStubDir(t)+":"+os.Getenv("PATH"))
	return dir
}

const catalogue = `{"data":[{"id":"served-target"},{"id":"literal-id"},{"id":"embed-only","capabilities":{"chat_completion":false}},{"id":"listed-alias"}]}`

// A mapped alias is served when the shim would map it onto a listed id; a native
// endpoint ignores the map, as its launch runs no adapter.
func TestModelServedMatchesTheShimsMappingScope(t *testing.T) {
	fakeCurl(t, catalogue, 0)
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
	// spelling — the one answer every surface that names a model gives it —
	// where the hand-spelled strip and the un-normalized tier test answered
	// an uppercase word through the listing instead.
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
	// #562, pinned before the chat-denial rule merged: the catalogue lists
	// embed-only, and the models verb prints nothing for it.
	if prints["embed-only"] {
		t.Errorf("the premise fails: `ccmorph models` prints the chat-denied embed-only: %v", rows)
	}
	// ContextServed bounds its asking (#449) but reads the same plain listing
	// the models verb prints, so one catalogue answers both judgements.
	fakeCurl(t, catalogue, 0)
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
		if got := ContextServed(c.model, "apikey", "http://mapped.invalid", mapJSON, "test-key"); got != c.contextServed {
			t.Errorf("ContextServed %s: got %d, want %d", c.model, got, c.contextServed)
		}
		if got := ModelServed(c.model, "apikey", "http://mapped.invalid", mapJSON, "test-key"); got != c.launch {
			t.Errorf("ModelServed %s: got %d, want %d", c.model, got, c.launch)
		}
	}
	// A native route runs no adapter, so its map is unused there as everywhere.
	if got := ContextServed("literal-id", "apikey", "https://api.anthropic.com", mapJSON, "test-key"); got != ServedYes {
		t.Errorf("native literal-id: got %d, want %d", got, ServedYes)
	}
}

// #449: set's post-save warning must not hold the save on a route that will not
// answer. It asks the listing the models verb reads with the probe's 2 s/5 s
// bounds, not that verb's 20 s, and only a body that came back is an answer: a
// route that does not answer inside them, or refuses, or answers with a body
// that is not a listing (#558), is Unknown — the warning says nothing — rather
// than a no. The asking keeps the models verb's own curl shape, so a route
// answers it with the listing `ccmorph models` prints; the probe's
// status-marker shape is a status probe's, and a status-only answer is not a
// listing.
func TestContextServedGivesUpOnARouteThatDoesNotAnswer(t *testing.T) {
	t.Run("a timed-out route", func(t *testing.T) {
		dir := fakeCurl(t, "", 28)
		if got := ContextServed("absent-chat", "apikey", "http://proxy.invalid", "", "k"); got != ServedUnknown {
			t.Fatalf("a route that timed out must be ServedUnknown, got %d", got)
		}
		req, _ := os.ReadFile(filepath.Join(dir, "request"))
		for _, want := range []string{"ARG=--connect-timeout\nARG=2\n", "ARG=--max-time\nARG=5\n"} {
			if !strings.Contains(string(req), want) {
				t.Errorf("the warning's fetch is not bounded by %q:\n%s", want, req)
			}
		}
	})
	t.Run("a non-2xx answer", func(t *testing.T) {
		// curl -f answers an HTTP error with no body and exit 22; the fetch
		// must ask for exactly that, or a 404's error body would pose as a
		// listing.
		dir := fakeCurl(t, "", 22)
		if got := ContextServed("absent-chat", "apikey", "http://proxy.invalid", "", "k"); got != ServedUnknown {
			t.Fatalf("a refused request must be ServedUnknown, got %d", got)
		}
		req, _ := os.ReadFile(filepath.Join(dir, "request"))
		if !strings.Contains(string(req), "ARG=-f\n") {
			t.Errorf("the warning's fetch must let curl fail a non-2xx answer:\n%s", req)
		}
	})
	t.Run("an answer that is not a listing", func(t *testing.T) {
		// #558: a 200 error object — or a 3xx body, which curl -f passes
		// through because it fails only an HTTP error — parses as JSON but
		// carries no data list, so it cannot prove a model absent either: the
		// warning says nothing, exactly like a route that did not answer.
		for _, body := range []string{
			`{"error":{"message":"rate limited"}}`,
			`{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}`,
		} {
			fakeCurl(t, body, 0)
			if got := ContextServed("absent-chat", "apikey", "http://proxy.invalid", "", "k"); got != ServedUnknown {
				t.Errorf("%s: a reply with no data list must be ServedUnknown, got %d", body, got)
			}
		}
	})
	t.Run("a listing that answers", func(t *testing.T) {
		fakeCurl(t, `{"data":[{"id":"served-target"}]}`, 0)
		if got := ContextServed("served-target", "apikey", "http://proxy.invalid", "", "k"); got != ServedYes {
			t.Errorf("a listed id must be ServedYes, got %d", got)
		}
		if got := ContextServed("absent-chat", "apikey", "http://proxy.invalid", "", "k"); got != ServedNo {
			t.Errorf("a complete listing that lacks the id must be ServedNo, got %d", got)
		}
	})
	t.Run("the models verb's own curl line under the probe's bounds", func(t *testing.T) {
		// #558: the bounded fetch once hand-copied the models verb's curl
		// arguments, and a copy can drift. Both build the line from the one
		// definition, so apart from the bounds each names, the warning's ask
		// is the models verb's own.
		full := fakeCurl(t, `{"data":[{"id":"served-target"}]}`, 0)
		modelsListing("http://proxy.invalid", "k", io.Discard)
		modelsLine, _ := os.ReadFile(filepath.Join(full, "request"))
		bounded := fakeCurl(t, `{"data":[{"id":"served-target"}]}`, 0)
		if got := ContextServed("served-target", "apikey", "http://proxy.invalid", "", "k"); got != ServedYes {
			t.Fatalf("a listed id must be ServedYes, got %d", got)
		}
		boundedLine, _ := os.ReadFile(filepath.Join(bounded, "request"))
		stripBounds := func(log []byte) string {
			var kept []string
			lines := strings.Split(string(log), "\n")
			for i := 0; i < len(lines); i++ {
				if a, ok := strings.CutPrefix(lines[i], "ARG="); ok {
					if a == "--connect-timeout" || a == "--max-time" {
						i++ // each bound's value follows its flag
						continue
					}
					kept = append(kept, a)
				}
			}
			return strings.Join(kept, "\n")
		}
		if stripBounds(modelsLine) != stripBounds(boundedLine) {
			t.Errorf("the warning's line must be the models verb's own apart from the bounds:\nmodels verb: %s\nbounded: %s", modelsLine, boundedLine)
		}
	})
}

// A catalogue that cannot prove absence leaves a carried model alone (2); an
// explicit chat denial is a definite no, undeclared capabilities stay carryable,
// and only a terminal window suffix is stripped before comparing.
func TestModelServedWordsUncertaintyAndAbsence(t *testing.T) {
	for _, c := range []struct {
		name, body string
		rc         int
		model      string
		want       Served
	}{
		{"has_more", `{"has_more":true,"data":[{"id":"other-model"}]}`, 0, "absent-chat", ServedUnknown},
		{"has_more still serves a listed id", `{"has_more":true,"data":[{"id":"alpha-chat"}]}`, 0, "alpha-chat", ServedYes},
		{"non-string id", `{"data":[{"id":[]},{"id":"other-model"}]}`, 0, "absent-chat", ServedUnknown},
		{"http error", `{"error":{"message":"rate limited"}}`, 22, "alpha-chat", ServedUnknown},
		// #558: the same body on a 200 — or a 3xx body, which curl -f passes
		// through because it fails only an HTTP error — parses but lists
		// nothing, so it cannot prove a model absent either; only a data list,
		// empty or not, is a route's own answer.
		{"an error object on a 200", `{"error":{"message":"rate limited"}}`, 0, "alpha-chat", ServedUnknown},
		{"a 3xx body curl -f passes through", `{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}`, 0, "alpha-chat", ServedUnknown},
		{"object data", `{"data":{"alpha-chat":{}}}`, 0, "alpha-chat", ServedUnknown},
		{"string data", `{"data":"alpha-chat"}`, 0, "alpha-chat", ServedUnknown},
		{"bare array", `[{"id":"alpha-chat"}]`, 0, "alpha-chat", ServedUnknown},
		{"an empty listing", `{"data":[]}`, 0, "absent-chat", ServedNo},
		{"explicit non-chat", `{"data":[{"id":[]},{"id":"image-only","capabilities":{"chat_completion":false}}]}`, 0, "image-only", ServedNo},
		{"undeclared chat", `{"data":[{"id":"undeclared-chat","capabilities":{"embeddings":true}}]}`, 0, "undeclared-chat", ServedYes},
		{"bracketed id intact", `{"data":[{"id":"vendor[beta]"}]}`, 0, "vendor[beta]", ServedYes},
		{"terminal 1m stripped", `{"data":[{"id":"vendor[beta]"}]}`, 0, "vendor[beta][1m]", ServedYes},
		{"terminal 1M stripped", `{"data":[{"id":"vendor[beta]"}]}`, 0, "vendor[beta][1M]", ServedYes},
	} {
		fakeCurl(t, c.body, c.rc)
		if got := ModelServed(c.model, "proxy", "http://proxy.invalid", "", "test-key"); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
	fakeCurl(t, "", 22)
	if got := ModelServed("mapped-alias", "apikey", "http://mapped.invalid", `{"mapped-alias":"absent-target"}`, "test-key"); got != ServedUnknown {
		t.Errorf("a failed endpoint must preserve a mapped model, got %d", got)
	}
}

// The listing request asks for the largest page, keeps the ambient proxy, and
// authenticates through the stdin config like the adapter and launch probes.
func TestModelsListingRequestShape(t *testing.T) {
	dir := fakeCurl(t, `{"has_more":true,"data":[{"id":"alpha-chat"}]}`, 0)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47999")
	body, ok := modelsListing("http://proxy.invalid", "test-key", io.Discard)
	if !ok || !strings.Contains(body, "alpha-chat") {
		t.Fatalf("the first catalogue page must stay usable: %q %v", body, ok)
	}
	req, _ := os.ReadFile(filepath.Join(dir, "request"))
	for _, want := range []string{"PROXY=http://127.0.0.1:47999", "ARG=http://proxy.invalid/v1/models?limit=1000", "Authorization: Bearer test-key"} {
		if !strings.Contains(string(req), want) {
			t.Errorf("request lacks %q:\n%s", want, req)
		}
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
		name, stderr string
		rc           int
		wantStatus   int
		wantOK       bool
	}{
		{"a rejected key", "curl: (56) The requested URL returned error: 401", 56, 401, false},
		{"a forbidden key", "curl: (22) The requested URL returned error: 403", 22, 403, false},
		{"an older curl's wrong path", "curl: (22) The requested URL returned error: 404 Not Found", 22, 404, false},
		{"a server fault", "curl: (22) The requested URL returned error: 500", 22, 500, false},
		{"nothing answered", "curl: (7) Failed to connect to 127.0.0.1 port 1: Connection refused", 7, 0, false},
		{"a served listing", "", 0, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeCurl(t, catalogue, c.rc, c.stderr)
			body, status, _, ok := modelsAnswer("http://proxy.invalid", "test-key", false)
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
// request no HTTP answer reached is silence. The merge gate's fixture -- an
// empty 204, then silence for any later request -- was misread by a second
// request, so the reply is what the first and only request met.
func TestListingReplyKeepsWhatItsOneRequestMet(t *testing.T) {
	for _, c := range []struct {
		name, body, stderr string
		rc                 int
		wantBody           string
		wantStatus         int
		wantAnswered       bool
	}{
		{"an empty 204", "", "", 0, "", 0, true},
		{"a body that is no listing", "{}", "", 0, "{}", 0, true},
		{"a served listing", catalogue, "", 0, catalogue, 0, true},
		{"a refused request", catalogue, "curl: (22) The requested URL returned error: 404", 22, "", 404, true},
		{"an HTTP error curl did not number", catalogue, "curl: (22) The requested URL returned error", 22, "", 0, true},
		{"an unresolvable host", "", "curl: (6) Could not resolve host: api.example.invalid", 6, "", 0, false},
		{"a refused connection", "", "curl: (7) Failed to connect to 127.0.0.1 port 1: Connection refused", 7, "", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeCurl(t, c.body, c.rc, c.stderr)
			body, status, answered := ListingReply("http://proxy.invalid", "test-key")
			if body != c.wantBody || status != c.wantStatus || answered != c.wantAnswered {
				t.Fatalf("got body=%q status=%d answered=%v, want body=%q status=%d answered=%v",
					body, status, answered, c.wantBody, c.wantStatus, c.wantAnswered)
			}
		})
	}
}

// A body cut short after the status line is an answer, not silence (gh728):
// curl exits 18 when the transfer breaks after writing out the status, and a
// reply that called that "did not answer" would blame the network for an
// endpoint that spoke. The status curl wrote out is the answer, kept even
// though no listing arrived.
func TestListingReplyKeepsTheStatusOfATruncatedTransfer(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"printf '%s' '{\"data\":['\n" +
		"printf '%s\\n' '__CCMORPH_STATUS__200'\n" +
		"printf '%s\\n' 'curl: (18) transfer closed with 42 bytes remaining to read' >&2\n" +
		"exit 18\n"
	os.WriteFile(filepath.Join(dir, "curl"), []byte(script), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	body, status, answered := ListingReply("http://proxy.invalid", "test-key")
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
