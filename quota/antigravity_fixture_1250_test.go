package quota

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fixture1250 is tests/fixtures/antigravity_quota_1250.json: one file the
// quota reader, the bridge listing and the router cross-check all answer
// from, so the three surfaces cannot be shown reconciled against three
// different worlds. Its bridge listing is the embedded catalogue's own ids,
// which is what the real bridge is started on for an all-Antigravity auth
// dir (#1250).
type fixture1250 struct {
	Bridge struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	} `json:"bridge_listing"`
	Summary json.RawMessage   `json:"antigravity_summary"`
	Models  fixture1250Models `json:"antigravity_models"`
	raw     map[string]json.RawMessage
}

type fixture1250Models struct {
	Models map[string]struct {
		QuotaInfo *struct {
			RemainingFraction *float64 `json:"remainingFraction"`
		} `json:"quotaInfo"`
	} `json:"models"`
}

func loadFixture1250(t *testing.T) *fixture1250 {
	t.Helper()
	path := filepath.Join("..", "tests", "fixtures", "antigravity_quota_1250.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f fixture1250
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatal(err)
	}
	// Keep the endpoint bodies byte-exact: the reader parses what the Python
	// cross-check's fake bridge and fake endpoint will serve from this file.
	var raw struct {
		Summary json.RawMessage `json:"antigravity_summary"`
		Models  json.RawMessage `json:"antigravity_models"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	f.raw = map[string]json.RawMessage{"summary": raw.Summary, "models": raw.Models}
	return &f
}

// TestAntigravityQuotaFixture (#1250): the shared fixture read through
// quota.Main — the real command, not just the parser. Every id the fixture's
// bridge lists is published in served_models exactly once, and each carries
// a usable window of its own or the pacing exemption; the per-id windows
// carry the fixture's own fractions. tests/antigravity_quota_test.py then
// compares this reading against the listing and the router's status.
func TestAntigravityQuotaFixture(t *testing.T) {
	f := loadFixture1250(t)
	var ids []string
	for _, d := range f.Bridge.Data {
		ids = append(ids, d.ID)
	}
	if len(ids) == 0 {
		t.Fatal("the fixture's bridge listing is empty")
	}
	// The listing is the catalogue the bridge starts on: a fixture that
	// drifted from it would reconcile quota against a serve that never is.
	var cat struct {
		Antigravity []struct {
			ID string `json:"id"`
		} `json:"antigravity"`
	}
	catBody, err := os.ReadFile(filepath.Join("..", "util", "antigravity_catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(catBody, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Antigravity) != len(ids) {
		t.Fatalf("fixture lists %d ids, the bridge starts on %d", len(ids), len(cat.Antigravity))
	}
	inList := map[string]bool{}
	for _, id := range ids {
		inList[id] = true
	}
	for _, m := range cat.Antigravity {
		if !inList[m.ID] {
			t.Fatalf("the bridge's catalogue carries %s, the fixture listing does not", m.ID)
		}
	}

	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case antigravityQuotaURL:
			return reply(200, string(f.raw["summary"])), nil
		case antigravityModelsURL:
			return reply(200, string(f.raw["models"])), nil
		}
		return reply(404, ""), nil
	})
	dir := antigravityAuthDir(t, "antigravity")
	var buf bytes.Buffer
	rc := Main([]string{"--json"}, strings.NewReader("gultra\tantigravity\t"+dir+"\t\n"), &buf, io.Discard,
		func(string, string) ([]string, error) { return ids, nil })
	if rc != 0 {
		t.Fatalf("quota.Main rc %d: %s", rc, buf.String())
	}
	var doc struct {
		Profiles []Entry `json:"profiles"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("quota.Main printed unreadable JSON: %v\n%s", err, buf.String())
	}
	if len(doc.Profiles) != 1 {
		t.Fatalf("one profile, got %d", len(doc.Profiles))
	}
	e := doc.Profiles[0]
	if e.Error != "" || e.CoverageError != "" {
		t.Fatalf("errors %q %q", e.Error, e.CoverageError)
	}
	if strings.Join(e.ServedModels, ",") != strings.Join(sortedUnique(ids), ",") {
		t.Fatalf("served_models is not the fixture listing as printed:\n %v\n %v", e.ServedModels, sortedUnique(ids))
	}
	paced, exempt := exactIDs(t, e)
	if len(paced)+len(exempt) != len(ids) {
		t.Fatalf("paced %d + exempt %d, listing %d", len(paced), len(exempt), len(ids))
	}
	// The pool places nine Claude/GPT ids on the weekly window; five Gemini
	// ids the summary never placed carry a five-hour quotaInfo of their own.
	// Everything else the fixture lists is exempt.
	if len(paced) != 14 || len(exempt) != 20 {
		t.Fatalf("fixture coverage drifted: %d paced, %d exempt", len(paced), len(exempt))
	}
	wantPool := []string{"claude-opus-4-6-thinking", "claude-opus-5-5-high", "claude-opus-5-5-low",
		"claude-opus-5-5-medium", "claude-sonnet-4-6", "claude-sonnet-5-5-high", "claude-sonnet-5-5-low",
		"claude-sonnet-5-5-medium", "gpt-oss-120b-medium"}
	if len(e.Windows) != 7 || e.Windows[0].ID != "7d" || !slices.Equal(e.Windows[0].Models, wantPool) ||
		e.Windows[1].ID != "5h" || !slices.Equal(e.Windows[1].Models, wantPool) || e.Windows[1].ResetsAt != nil {
		t.Fatalf("Claude/GPT pool changed: %+v", e.Windows)
	}
	inPaced := map[string]bool{}
	for _, id := range paced {
		inPaced[id] = true
	}
	for _, id := range []string{"claude-sonnet-4-6", "gpt-oss-120b-medium", "gemini-4-carbon-high", "gemini-3-flash"} {
		if !inPaced[id] {
			t.Fatalf("%s should be paced", id)
		}
	}
	for _, id := range []string{"gemini-4-argon-high", "gemini-pro-orchestrator", "gemini-4-carbon-xhigh"} {
		if inPaced[id] {
			t.Fatalf("%s has no usable reading and must be exempt", id)
		}
	}
	// A per-id window is that id's own reading: used = 1 - its remaining
	// fraction, and no other id shares it.
	for id, m := range f.Models.Models {
		if m.QuotaInfo == nil || m.QuotaInfo.RemainingFraction == nil || inPool(id) {
			continue
		}
		if f := *m.QuotaInfo.RemainingFraction; f < 0 || f > 1 {
			continue // an unusable reading: exempt, never a window
		}
		seen := 0
		for _, w := range e.Windows {
			for _, wm := range w.Models {
				if wm == id && w.ID == "5h" && len(w.Models) == 1 {
					seen++
					if w.Used == nil {
						t.Fatalf("%s has no used fraction", id)
					}
					if diff := *w.Used - (1 - *m.QuotaInfo.RemainingFraction); diff > 1e-9 || diff < -1e-9 {
						t.Fatalf("%s window used %v, want 1-%v", id, *w.Used, *m.QuotaInfo.RemainingFraction)
					}
				}
			}
		}
		if seen != 1 {
			t.Fatalf("%s: %d per-id windows, want exactly one", id, seen)
		}
	}

	// The Python cross-check asks for this exact JSON to compare against the
	// bridge listing and the router's status.
	if out := os.Getenv("CCMORPH_TEST_ANTIGRAVITY_QUOTA_JSON"); out != "" {
		t.Run("write-quota-json", func(t *testing.T) {
			if err := os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// inPool is the fixture's Claude/GPT membership: the ids its summary's group
// places, which keep the pool's windows and gain none of their own.
func inPool(id string) bool {
	for _, p := range []string{"claude-", "gpt-"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}
