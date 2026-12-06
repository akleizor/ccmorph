package quota

import (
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
	e := readAntigravity(httpClient(), "gp", dir)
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
	if e := readAntigravity(httpClient(), "gp", dir); !strings.Contains(e.Error, "sign-in expired") {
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
	if e := readAntigravity(httpClient(), "gp", dir); e.Error != "" || len(e.Windows) != 4 {
		t.Fatalf("entry %+v", e)
	}
}

func useRefresh(t *testing.T, f func(string) error) {
	prev := refreshAuthDir
	refreshAuthDir = f
	t.Cleanup(func() { refreshAuthDir = prev })
}
