package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The plan's own quota summary as Antigravity answers it: both pools, each
// with a weekly and a five-hour window, replenishing at its own time. The
// Claude pool's five-hour window carries no reset — it is at full.
const antigravitySummaryReply = `{"groups":[
 {"displayName":"Gemini Models","description":"Models within this group: Gemini 3 Flash","buckets":[
  {"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.25,"resetTime":"2026-11-24T06:29:33Z"},
  {"bucketId":"gemini-5h","window":"5h","remainingFraction":0.6,"resetTime":"2026-11-19T13:44:39Z"}]},
 {"displayName":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, gpt-oss-120b","buckets":[
  {"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.412578,"resetTime":"2026-11-24T06:29:33Z"},
  {"bucketId":"3p-5h","window":"5h","remainingFraction":1}]}]}`

// The model list that names the ids each pool covers; a pool names its models
// without the effort suffix, which still covers the suffixed variants.
const antigravityModelList = `{"models":{
 "gemini-3-flash":{"displayName":"Gemini 3 Flash","quotaInfo":{"remainingFraction":1,"resetTime":"2026-11-19T13:44:39Z"}},
 "claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6","quotaInfo":{"remainingFraction":0.412578,"resetTime":"2026-11-24T06:29:33Z"}},
 "gpt-oss-120b-medium":{"displayName":"gpt-oss-120b (Medium)","quotaInfo":{"remainingFraction":0.412578,"resetTime":"2026-11-24T06:29:33Z"}}}}`

func TestAntigravityReadsThePlansOwnPools(t *testing.T) {
	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer live" || !strings.Contains(string(body), `"project":"p-1"`) {
			return reply(401, ""), nil
		}
		switch r.URL.String() {
		case antigravityQuotaURL:
			return reply(200, antigravitySummaryReply), nil
		case antigravityModelsURL:
			return reply(200, antigravityModelList), nil
		}
		return reply(404, ""), nil
	})
	dir := t.TempDir()
	cred := `{"type":"antigravity","access_token":"live","project_id":"p-1","expired":"2026-11-19T10:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "a@example.com.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	e := readAntigravity(httpClient(), "gp", dir, nil)
	if e.Error != "" {
		t.Fatalf("error %q", e.Error)
	}
	got, _ := json.Marshal(e.Windows)
	want := `[{"id":"7d","label":"7d gemini","used":0.75,"resets_at":1795501773,"models":["gemini-3-flash"]},` +
		`{"id":"5h","label":"5h gemini","used":0.4,"resets_at":1795095879,"models":["gemini-3-flash"]},` +
		`{"id":"7d","label":"7d claude","used":0.587422,"resets_at":1795501773,"models":["claude-sonnet-4-6","gpt-oss-120b-medium"]},` +
		`{"id":"5h","label":"5h claude","used":0,"resets_at":null,"models":["claude-sonnet-4-6","gpt-oss-120b-medium"]}]`
	if string(got) != want {
		t.Fatalf("windows\n got %s\nwant %s", got, want)
	}
}

// antigravityCase is one read's served answers: what each endpoint replies
// (or fails with), and whether a last good reading sits in the cache.
type antigravityCase struct {
	summaryStatus int
	summaryBody   string
	summaryFails  bool // a transport error, not any HTTP reply
	listStatus    int
	listBody      string
	cached        bool // a save()d last good reading stands in the cache
}

// readAntigravityServing serves both endpoints with the given case and reads
// one Antigravity profile from a fresh home and clock.
func readAntigravityServing(t *testing.T, c antigravityCase) Entry {
	t.Helper()
	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case antigravityQuotaURL:
			if c.summaryFails {
				return nil, errors.New("dial tcp: refused")
			}
			return reply(c.summaryStatus, c.summaryBody), nil
		case antigravityModelsURL:
			return reply(c.listStatus, c.listBody), nil
		}
		return reply(404, ""), nil
	})
	if c.cached {
		save("gp", Reading{Windows: []Window{{ID: "7d", Label: "7d gemini", Used: ptr(0.25)}}, ReadAt: now().Unix() - 60})
	}
	dir := t.TempDir()
	cred := `{"type":"antigravity","access_token":"live","project_id":"p-1","expired":"2026-11-19T10:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	return readAntigravity(httpClient(), "gp", dir, nil)
}

// readAntigravityWith serves both endpoints with the given status codes and
// bodies and reads one Antigravity profile, with an empty cache.
func readAntigravityWith(t *testing.T, quotaStatus, listStatus int, quotaBody, listBody string) Entry {
	t.Helper()
	return readAntigravityServing(t, antigravityCase{
		summaryStatus: quotaStatus, summaryBody: quotaBody,
		listStatus: listStatus, listBody: listBody,
	})
}

// TestAntigravityNamesAPoolItCannotAttribute: a pool that names no model, or a
// name the served list does not have, is an error — never a window over every
// model, which would pace the whole profile on one pool.
func TestAntigravityNamesAPoolItCannotAttribute(t *testing.T) {
	cases := []struct{ name, summary, modelList, want string }{
		{"no-name",
			`{"groups":[{"displayName":"Premium models","description":"Shared across the plan","buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`,
			antigravityModelList,
			`the plan's "Premium models" pool names no model`},
		{"no-match",
			`{"groups":[{"displayName":"Ghost pool","description":"Models within this group: Nothing Here","buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`,
			antigravityModelList,
			`the plan's "Ghost pool" pool matches no served model`},
		{"no-display-name",
			`{"groups":[{"displayName":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6","buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`,
			`{"models":{"claude-sonnet-4-6":{},"gpt-oss-120b-medium":{}}}`,
			`the plan's "Claude and GPT models" pool matches no served model`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := readAntigravityWith(t, 200, 200, c.summary, c.modelList)
			if !strings.Contains(e.Error, c.want) {
				t.Fatalf("error %q, want %q", e.Error, c.want)
			}
			if len(e.Windows) != 0 {
				t.Fatalf("an unattributed pool must carry no window: %+v", e.Windows)
			}
		})
	}
}

// TestAntigravityReportsAFailedRead: each endpoint's failure is named with its
// own words, and nothing is served from it. A refusal of the token — both
// endpoints answering 401 or 403 — is the list's sign-in rung, never the
// summary's degrade: the cached numbers belong to a sign-in that is gone
// (#1241). A refusal the list alone did not answer keeps the degrade.
func TestAntigravityReportsAFailedRead(t *testing.T) {
	cases := []struct {
		name  string
		read  antigravityCase
		want  string
		stale bool // the degrade: the cached reading stands in, named by reason
	}{
		{"summary-down", antigravityCase{summaryStatus: 500, listStatus: 200, listBody: antigravityModelList},
			"the plan's quota summary answered 500", false},
		{"summary-unreadable", antigravityCase{summaryStatus: 200, summaryBody: "not json", listStatus: 200, listBody: antigravityModelList},
			"unreadable quota summary", false},
		{"list-down", antigravityCase{summaryStatus: 200, summaryBody: antigravitySummaryReply, listStatus: 500, listBody: antigravityModelList},
			"usage endpoint answered 500", false},
		{"both-refused", antigravityCase{summaryStatus: 401, listStatus: 401, listBody: antigravityModelList},
			"sign-in refused; start a session on it to sign in", false},
		{"both-forbidden", antigravityCase{summaryStatus: 403, listStatus: 403, listBody: antigravityModelList},
			"sign-in refused; start a session on it to sign in", false},
		{"both-refused-cached", antigravityCase{summaryStatus: 401, listStatus: 401, listBody: antigravityModelList, cached: true},
			"sign-in refused; start a session on it to sign in", false},
		{"list-refused", antigravityCase{summaryStatus: 200, summaryBody: antigravitySummaryReply, listStatus: 401, listBody: antigravityModelList},
			"sign-in refused; start a session on it to sign in", false},
		{"summary-refused", antigravityCase{summaryStatus: 401, listStatus: 200, listBody: antigravityModelList},
			"the plan's quota summary answered 401", false},
		{"summary-refused-cached", antigravityCase{summaryStatus: 401, listStatus: 200, listBody: antigravityModelList, cached: true},
			"endpoint error", true},
		{"summary-unreachable", antigravityCase{summaryFails: true, listStatus: 200, listBody: antigravityModelList},
			"the plan's quota summary is unreachable", false},
		{"summary-rate-limited", antigravityCase{summaryStatus: 429, listStatus: 200, listBody: antigravityModelList},
			"the plan's quota summary is rate-limiting", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := readAntigravityServing(t, c.read)
			if !strings.Contains(e.Error, c.want) {
				t.Fatalf("error %q, want %q", e.Error, c.want)
			}
			if e.Stale != c.stale {
				t.Fatalf("stale %v, want %v (error %q)", e.Stale, c.stale, e.Error)
			}
			if c.stale {
				if len(e.Windows) == 0 {
					t.Fatalf("the degrade keeps the cached reading: %+v", e.Windows)
				}
			} else if len(e.Windows) != 0 {
				t.Fatalf("a failed read must carry no window: %+v", e.Windows)
			}
		})
	}
}

func TestAntigravityExpiredSignInIsReportedWithoutACall(t *testing.T) {
	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		t.Fatalf("an expired sign-in must not be sent: %s", r.URL)
		return nil, nil
	})
	dir := t.TempDir()
	cred := `{"type":"antigravity","access_token":"old","project_id":"p-1","expired":"2026-11-19T08:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	useRefresh(t, func(string) error { return errors.New("no cliproxyapi") })
	if e := readAntigravity(httpClient(), "gp", dir, nil); !strings.Contains(e.Error, "sign-in expired") {
		t.Fatalf("error %q", e.Error)
	}
}

func TestAntigravityExpiredSignInIsRefreshedThenRead(t *testing.T) {
	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer new" {
			return reply(401, ""), nil
		}
		switch r.URL.String() {
		case antigravityQuotaURL:
			return reply(200, antigravitySummaryReply), nil
		case antigravityModelsURL:
			return reply(200, antigravityModelList), nil
		}
		return reply(404, ""), nil
	})
	dir := t.TempDir()
	file := filepath.Join(dir, "a.json")
	old := `{"type":"antigravity","access_token":"old","project_id":"p-1","expired":"2026-11-19T08:00:00Z"}`
	if err := os.WriteFile(file, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	useRefresh(t, func(d string) error {
		fresh := `{"type":"antigravity","access_token":"new","project_id":"p-1","expired":"2026-11-19T10:00:00Z"}`
		return os.WriteFile(filepath.Join(d, "a.json"), []byte(fresh), 0o600)
	})
	if e := readAntigravity(httpClient(), "gp", dir, nil); e.Error != "" || len(e.Windows) != 4 {
		t.Fatalf("entry %+v", e)
	}
}

func useRefresh(t *testing.T, f func(string) error) {
	prev := refreshAuthDir
	refreshAuthDir = f
	t.Cleanup(func() { refreshAuthDir = prev })
}

// TestAntigravityServedCoverage (#1250): every id the profile's own bridge
// listing prints is accounted for by a usable window of its own or an explicit
// exemption. The fixtures answer the two reader gaps the issue named: a Claude
// plan summary with per-id Gemini five-hour quotaInfo, and bridge ids the
// provider list names without a display name.

// agy1250SummaryClaudeOnly places only the Claude and GPT pool; the plan
// summary never places the Gemini models the bridge lists. Its five-hour
// bucket is at full with no reset — a no-reset window stays exactly the
// window it was, for the ids the summary placed.
const agy1250SummaryClaudeOnly = `{"groups":[
 {"displayName":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, gpt-oss-120b","buckets":[
  {"window":"weekly","remainingFraction":0.5,"resetTime":"2026-11-24T06:29:33Z"},
  {"window":"5h","remainingFraction":1}]}]}`

// agy1250ModelList is the plan's own model list: per-id five-hour quotaInfo
// (#1236), a nameless bridge-listed id (gemini-4-argon-high: the embedded
// catalogue names it), an invalid fraction, a missing fraction, an absent
// quotaInfo, and a valid reading for the unrelated Carbon Mini that the pool
// naming "Gemini 4 Carbon" must never pull into Carbon's quota.
const agy1250ModelList = `{"models":{
 "gemini-4-carbon-high":{"displayName":"Gemini 4 Carbon (High)","quotaInfo":{"remainingFraction":0.5,"resetTime":"2026-11-19T13:44:39Z"}},
 "gemini-4-hydrogen":{"displayName":"Gemini 4 Hydrogen","quotaInfo":{"remainingFraction":0.25,"resetTime":"2026-11-19T13:44:39Z"}},
 "gemini-4-neon":{"displayName":"Gemini 4 Neon"},
 "gemini-4-argon-high":{"quotaInfo":{"remainingFraction":0.2,"resetTime":"2026-11-19T13:44:39Z"}},
 "gemini-4-argon-medium":{"displayName":"Gemini 4 Argon (Medium)","quotaInfo":{"remainingFraction":1.5,"resetTime":"2026-11-19T13:44:39Z"}},
 "gemini-4-argon-xhigh":{"displayName":"Gemini 4 Argon (XHigh)","quotaInfo":{"resetTime":"2026-11-19T13:44:39Z"}},
 "gemini-4-carbon-mini":{"displayName":"Gemini 4 Carbon Mini","quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-11-19T13:44:39Z"}},
 "claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6","quotaInfo":{"remainingFraction":0.5,"resetTime":"2026-11-24T06:29:33Z"}},
 "gpt-oss-120b-medium":{"displayName":"gpt-oss-120b (Medium)"}}}`

// agy1250Served is the unfiltered bridge listing: the four Gemini families,
// an effort variant only the bridge lists, a future bridge id, the Claude and
// GPT ids, the unrelated Carbon Mini, and one duplicate to deduplicate.
func agy1250Served() ([]string, error) {
	return []string{"gemini-4-carbon-high", "gemini-4-hydrogen", "gemini-4-neon",
		"gemini-4-neon-xhigh", "gemini-4-argon-high", "gemini-4-argon-medium",
		"gemini-4-argon-xhigh", "gemini-4-carbon-mini", "gemini-5-boron-high",
		"claude-sonnet-4-6", "gpt-oss-120b-medium", "gemini-4-neon"}, nil
}

// readAntigravity1250 reads the #1250 fixture once, with the given served
// callback and auth dir: both endpoints answer the fixture, the state home and
// clock are this test's, and the call order is the reader's own.
func readAntigravity1250(t *testing.T, summary string, served ServedLister, dir string) Entry {
	t.Helper()
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case antigravityQuotaURL:
			return reply(200, summary), nil
		case antigravityModelsURL:
			return reply(200, agy1250ModelList), nil
		}
		return reply(404, ""), nil
	})
	return readAntigravity(httpClient(), "gp", dir, served)
}

// antigravityAuthDir writes one Antigravity sign-in of the given kind and
// returns its directory.
func antigravityAuthDir(t *testing.T, kind string) string {
	t.Helper()
	dir := t.TempDir()
	cred := `{"type":"` + kind + `","access_token":"live","project_id":"p-1","expired":"2026-11-19T10:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// exactIDs is the membership answer for one window set and its exemptions:
// every served id is named, once, by a usable window or an exemption — never
// by a guess.
func exactIDs(t *testing.T, e Entry) (paced, exempt []string) {
	t.Helper()
	inWindow := map[string]bool{}
	for _, w := range e.Windows {
		if !WindowPaces(w, "") && len(w.Models) == 0 {
			t.Fatalf("a published window names no model (wildcard): %+v", w)
		}
		for _, m := range w.Models {
			if WindowPaces(w, m) {
				inWindow[m] = true
			}
		}
	}
	for _, id := range e.ServedModels {
		if inWindow[id] {
			paced = append(paced, id)
			continue
		}
		if r, ok := e.PacingExemptions[id]; !ok || r != PacingExemption {
			t.Fatalf("served id %s is neither paced nor exempted: windows %+v exemptions %v", id, e.Windows, e.PacingExemptions)
		}
		exempt = append(exempt, id)
	}
	if len(e.PacingExemptions) != len(exempt) {
		t.Fatalf("an exemption names an unserved id: %v vs %v", e.PacingExemptions, exempt)
	}
	return paced, exempt
}

func TestAntigravityServedCoverage(t *testing.T) {
	t.Run("claude-summary-per-id-gemini", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		e := readAntigravity1250(t, agy1250SummaryClaudeOnly, func(string, string) ([]string, error) { return agy1250Served() }, antigravityAuthDir(t, "antigravity"))
		if e.Error != "" || e.CoverageError != "" {
			t.Fatalf("errors %q %q", e.Error, e.CoverageError)
		}
		got, _ := json.Marshal(e.Windows)
		want := `[{"id":"7d","label":"7d claude","used":0.5,"resets_at":1795501773,"models":["claude-sonnet-4-6","gpt-oss-120b-medium"]},` +
			`{"id":"5h","label":"5h claude","used":0,"resets_at":null,"models":["claude-sonnet-4-6","gpt-oss-120b-medium"]},` +
			`{"id":"5h","label":"5h gemini","used":0.8,"resets_at":1795095879,"models":["gemini-4-argon-high"]},` +
			`{"id":"5h","label":"5h gemini","used":0.5,"resets_at":1795095879,"models":["gemini-4-carbon-high"]},` +
			`{"id":"5h","label":"5h gemini","used":0.25,"resets_at":1795095879,"models":["gemini-4-carbon-mini"]},` +
			`{"id":"5h","label":"5h gemini","used":0.75,"resets_at":1795095879,"models":["gemini-4-hydrogen"]}]`
		if string(got) != want {
			t.Fatalf("windows\n got %s\nwant %s", got, want)
		}
		wantServed := `["claude-sonnet-4-6","gemini-4-argon-high","gemini-4-argon-medium","gemini-4-argon-xhigh",` +
			`"gemini-4-carbon-high","gemini-4-carbon-mini","gemini-4-hydrogen","gemini-4-neon","gemini-4-neon-xhigh",` +
			`"gemini-5-boron-high","gpt-oss-120b-medium"]`
		gotServed, _ := json.Marshal(e.ServedModels)
		if string(gotServed) != wantServed {
			t.Fatalf("served_models\n got %s\nwant %s", gotServed, wantServed)
		}
		paced, exempt := exactIDs(t, e)
		wantPaced := []string{"claude-sonnet-4-6", "gemini-4-argon-high", "gemini-4-carbon-high", "gemini-4-carbon-mini", "gemini-4-hydrogen", "gpt-oss-120b-medium"}
		wantExempt := []string{"gemini-4-argon-medium", "gemini-4-argon-xhigh", "gemini-4-neon", "gemini-4-neon-xhigh", "gemini-5-boron-high"}
		if strings.Join(paced, ",") != strings.Join(wantPaced, ",") || strings.Join(exempt, ",") != strings.Join(wantExempt, ",") {
			t.Fatalf("paced %v\nexempt %v", paced, exempt)
		}
	})
	// A pool that names the family only the nameless bridge id can answer
	// for attributes on the embedded catalogue when the auth dir is all
	// Antigravity — and not at all when it is not, because the bridge would
	// never have been started on that catalogue.
	summaryArgonOnly := `{"groups":[
 {"displayName":"Gemini Models","description":"Models within this group: Gemini 4 Argon","buckets":[
  {"window":"5h","remainingFraction":0.2,"resetTime":"2026-11-19T13:44:39Z"}]}]}`
	t.Run("bridge-only-name-from-catalogue", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		served := func(string, string) ([]string, error) { return []string{"gemini-4-argon-high"}, nil }
		e := readAntigravity1250(t, summaryArgonOnly, served, antigravityAuthDir(t, "antigravity"))
		got, _ := json.Marshal(e.Windows)
		want := `[{"id":"5h","label":"5h gemini","used":0.8,"resets_at":1795095879,"models":["gemini-4-argon-high","gemini-4-argon-medium","gemini-4-argon-xhigh"]}]`
		if string(got) != want {
			t.Fatalf("windows\n got %s\nwant %s", got, want)
		}
	})
	t.Run("mixed-auth-never-borrows-the-catalogue", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		served := func(string, string) ([]string, error) { return []string{"gemini-4-argon-high"}, nil }
		dir := antigravityAuthDir(t, "antigravity")
		if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"type":"openai"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		e := readAntigravity1250(t, summaryArgonOnly, served, dir)
		if e.Error != "" {
			t.Fatalf("error %q", e.Error)
		}
		got, _ := json.Marshal(e.Windows)
		// Without the catalogue the nameless id cannot join the pool, so the
		// pool keeps its two named siblings and the id's own reading stands
		// alone — the pool's quota is never copied onto it.
		want := `[{"id":"5h","label":"5h gemini","used":0.8,"resets_at":1795095879,"models":["gemini-4-argon-medium","gemini-4-argon-xhigh"]},` +
			`{"id":"5h","label":"5h gemini","used":0.8,"resets_at":1795095879,"models":["gemini-4-argon-high"]}]`
		if string(got) != want {
			t.Fatalf("windows\n got %s\nwant %s", got, want)
		}
	})
	// A window with no reset is not a usable reading: the id it names takes
	// the exemption, never a window, when nothing else covers it.
	t.Run("no-reset-window-exempts", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		summary := `{"groups":[
 {"displayName":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6","buckets":[
  {"window":"weekly","remainingFraction":0.5,"resetTime":"0"}]}]}`
		served := func(string, string) ([]string, error) { return []string{"claude-sonnet-4-6"}, nil }
		e := readAntigravity1250(t, summary, served, antigravityAuthDir(t, "antigravity"))
		if len(e.Windows) != 1 || e.Windows[0].ResetsAt != nil {
			t.Fatalf("the no-reset window stands as it was: %+v", e.Windows)
		}
		paced, exempt := exactIDs(t, e)
		if len(paced) != 0 || strings.Join(exempt, ",") != "claude-sonnet-4-6" {
			t.Fatalf("paced %v exempt %v", paced, exempt)
		}
	})
	// The listing's own failure is a coverage error, never a complete report:
	// the windows stand, no inventory or exemptions are published, and the
	// cache's last good coverage reading is not overwritten.
	t.Run("listing-failure-keeps-last-good-coverage", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		save("gp", Reading{Windows: []Window{{ID: "7d", Label: "7d old", Used: ptr(0.1), ResetsAt: ptr(int64(1795501773)), Models: []string{"old-model"}}},
			ServedModels: []string{"old-model"}, ReadAt: now().Unix() - 60})
		e := readAntigravity1250(t, agy1250SummaryClaudeOnly, func(string, string) ([]string, error) {
			return nil, errors.New("bridge listing refused")
		}, antigravityAuthDir(t, "antigravity"))
		if e.CoverageError == "" || !strings.Contains(e.CoverageError, "bridge listing refused") {
			t.Fatalf("coverage error %q", e.CoverageError)
		}
		if e.ServedModels != nil || e.PacingExemptions != nil {
			t.Fatalf("a failed coverage read publishes no inventory: %v %v", e.ServedModels, e.PacingExemptions)
		}
		if len(e.Windows) == 0 {
			t.Fatalf("the windows the plan answered stand: %+v", e.Windows)
		}
		cached, ok := load("gp")
		if !ok || strings.Join(cached.ServedModels, ",") != "old-model" {
			t.Fatalf("the last good coverage reading must stand: %+v", cached)
		}
	})
	// An empty listing is no complete inventory either.
	t.Run("empty-listing-is-a-coverage-error", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		e := readAntigravity1250(t, agy1250SummaryClaudeOnly, func(string, string) ([]string, error) { return nil, nil }, antigravityAuthDir(t, "antigravity"))
		if e.CoverageError == "" {
			t.Fatal("an empty listing is not a complete report")
		}
		if e.ServedModels != nil {
			t.Fatalf("no inventory: %v", e.ServedModels)
		}
	})
	// A degraded read stands in from the cache with its coverage, tagged
	// stale, and never asks the bridge — a refused or rate-limited plan does
	// not start a listing for models it will not report on.
	t.Run("degraded-read-carries-cached-coverage-without-a-listing", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		save("gp", Reading{Windows: []Window{{ID: "5h", Label: "5h gemini", Used: ptr(0.5), ResetsAt: ptr(int64(1795095879)), Models: []string{"gemini-4-neon"}}},
			ServedModels: []string{"gemini-4-neon"}, ReadAt: now().Unix() - 60})
		asked := false
		useTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == antigravityQuotaURL {
				return reply(429, ""), nil
			}
			return reply(200, agy1250ModelList), nil
		})
		e := readAntigravity(httpClient(), "gp", antigravityAuthDir(t, "antigravity"), func(string, string) ([]string, error) {
			asked = true
			return nil, nil
		})
		if !e.Stale || asked {
			t.Fatalf("stale %v, listing asked %v (%q)", e.Stale, asked, e.Error)
		}
		if strings.Join(e.ServedModels, ",") != "gemini-4-neon" {
			t.Fatalf("the stale row carries the cached coverage: %v", e.ServedModels)
		}
	})
	// A legacy cache row carries no coverage: the reader adds none.
	t.Run("legacy-cache-row", func(t *testing.T) {
		useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
		home := t.TempDir()
		t.Setenv("XDG_STATE_HOME", home)
		if err := os.MkdirAll(filepath.Join(home, "ccmorph", "quota"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "ccmorph", "quota", "gp.json"),
			[]byte(`{"windows":[{"id":"5h","label":"5h gemini","used":0.5,"resets_at":1795095879}],"read_at":1795000000}`), 0o600); err != nil {
			t.Fatal(err)
		}
		useTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == antigravityQuotaURL {
				return reply(429, ""), nil
			}
			return reply(200, agy1250ModelList), nil
		})
		e := readAntigravity(httpClient(), "gp", antigravityAuthDir(t, "antigravity"), func(string, string) ([]string, error) {
			return nil, errors.New("unreachable")
		})
		if !e.Stale || e.ServedModels != nil || e.PacingExemptions != nil {
			t.Fatalf("a legacy row carries no invented coverage: %+v", e)
		}
	})
	// A python integration test (tests/antigravity_quota_test.py) compares
	// this reading against the bridge listing and the router through the real
	// commands. When it provides a path, run the read through quota.Main
	// itself — not just the parser — and write the JSON it prints.
	if out := os.Getenv("CCMORPH_TEST_ANTIGRAVITY_QUOTA_JSON"); out != "" {
		t.Run("write-quota-json-for-the-cross-check", func(t *testing.T) {
			useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			useTransport(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case antigravityQuotaURL:
					return reply(200, agy1250SummaryClaudeOnly), nil
				case antigravityModelsURL:
					return reply(200, agy1250ModelList), nil
				}
				return reply(404, ""), nil
			})
			dir := antigravityAuthDir(t, "antigravity")
			var buf bytes.Buffer
			rc := Main([]string{"--json"}, strings.NewReader("gp\tantigravity\t"+dir+"\t\n"), &buf, io.Discard,
				func(string, string) ([]string, error) { return agy1250Served() })
			if rc != 0 {
				t.Fatalf("quota.Main rc %d: %s", rc, buf.String())
			}
			var doc struct {
				Profiles []Entry `json:"profiles"`
			}
			if json.Unmarshal(buf.Bytes(), &doc) != nil || len(doc.Profiles) != 1 || len(doc.Profiles[0].ServedModels) == 0 {
				t.Fatalf("quota.Main JSON is not a coverage reading: %s", buf.String())
			}
			if err := os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}
