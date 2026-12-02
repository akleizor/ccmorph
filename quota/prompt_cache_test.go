package quota

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/shim"
)

func TestPromptCacheAudit(t *testing.T) {
	const day = "2026-11-26"
	first := time.Date(2026, 11, 26, 22, 39, 39, 0, time.UTC)
	next := first.Add(35 * time.Second)
	now := next.Add(15 * time.Second)
	head, otherHead := strings.Repeat("a", 64), strings.Repeat("b", 64)
	sys := "s0:1h:" + strings.Repeat("c", 64) + ",s1:1h:" + strings.Repeat("d", 64)
	lineageA := sys + ",m527.0:1h:" + strings.Repeat("e", 64)
	lineageB := sys + ",m529.0:1h:" + strings.Repeat("f", 64)
	row := func(id string, at time.Time, route, head, lineage string, read, write int) string {
		return fmt.Sprintf(`{"schema":1,"complete":true,"timestamp":%q,"response_id":%q,"route_id":%q,"profile":"fixture","head_sha256":%q,"lineage":%q,"usage":{"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}}`,
			at.Format(time.RFC3339Nano), id, route, head, lineage, write, read)
	}
	a := row("first", first, "route-A", head, lineageA, 0, 412574)
	b := row("second", next, "route-A", head, lineageB, 0, 404803)
	const rewrite = `Warm prefix rewrite (inside the window): 2026-11-26T22:40:14Z response="second" route="route-A" profile="fixture" cache_creation_input_tokens=404803`
	for _, tc := range []struct {
		name     string
		rows     []string
		at       time.Time
		args     []string
		code     int
		want     string
		rewrites int
		compact  bool
	}{
		{name: "missing", code: 3, want: "Read 0 receipt rows"},
		{name: "empty", rows: []string{}, code: 3, want: "Read 0 receipt rows"},
		{name: "no lineage", rows: []string{row("only", next, "route-A", head, "", 0, 123)}, code: 3, want: "no complete receipt with usable cache lineage"},
		{name: "append and rewrite", rows: []string{b, a}, code: 1, want: rewrite, rewrites: 1},
		{name: "compacted archive", rows: []string{b, a}, code: 1, want: rewrite, rewrites: 1, compact: true},
		{name: "cold only", rows: []string{a}, want: "No warm prefix rewrites found"},
		{name: "earlier read did not write", rows: []string{row("first", first, "route-A", head, lineageA, 45, 0), b}},
		{name: "different head", rows: []string{row("first", first, "route-A", otherHead, lineageA, 0, 45), b}},
		{name: "different route", rows: []string{row("first", first, "route-B", head, lineageA, 0, 45), b}},
		{name: "later read", rows: []string{a, row("second", next, "route-A", head, lineageB, 12, 45)}},
		{name: "expired", rows: []string{row("first", first.Add(-time.Hour), "route-A", head, lineageA, 0, 45), b}},
		{name: "same instant", rows: []string{row("first", next, "route-A", head, lineageA, 0, 45), b}},
		{name: "before window", rows: []string{a, b}, at: now.Add(25 * time.Hour), code: 3, want: "Warm prefix rewrite (before the window)", rewrites: 1},
		{name: "wide window", rows: []string{a, b}, args: []string{"--window", "60s"}, code: 1, want: rewrite, rewrites: 1},
		{name: "narrow window", rows: []string{a, b}, args: []string{"--window", "30s"}, want: "prior write before the window", rewrites: 1},
		{name: "old date exists and aged out", rows: []string{a, row("fresh", next.Add(25*time.Hour), "route-A", head, lineageA, 0, 45)}, at: now.Add(25 * time.Hour), args: []string{"--expect-old", day}, want: "All 1 receipts dated 2026-11-26 (UTC) are outside the window"},
		{name: "old date still inside", rows: []string{a}, args: []string{"--expect-old", day}, code: 1, want: "still inside the window"},
		{name: "old date absent", rows: []string{a}, args: []string{"--expect-old", "2026-11-25"}, code: 3, want: "no receipts dated 2026-11-25"},
		{name: "unknown flag", args: []string{"--unknown"}, code: 2, want: "flag provided but not defined"},
		{name: "bad duration", args: []string{"--window", "forever"}, code: 2, want: "invalid value"},
		{name: "nonpositive duration", args: []string{"--window", "-5m"}, code: 2, want: "positive window"},
		{name: "empty date", args: []string{"--expect-old="}, code: 2, want: "UTC date"},
		{name: "bad date", args: []string{"--expect-old", "2026-11-31"}, code: 2, want: "UTC date"},
		{name: "malformed row", rows: []string{a, `{`}, code: 3, want: "cannot place receipt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := t.TempDir()
			if tc.rows == nil {
				store = filepath.Join(store, "missing")
			}
			for i, raw := range tc.rows {
				writeSpendFixture(t, filepath.Join(store, day, fmt.Sprintf("%d.json", i)), raw)
			}
			if tc.compact {
				if n, err := shim.CompactUsage(store, now.Add(72*time.Hour), 0); err != nil || n != 1 {
					t.Fatalf("compact: %d, %v", n, err)
				}
				if _, err := os.Stat(filepath.Join(store, day, "0.json")); !os.IsNotExist(err) {
					t.Fatalf("fixture still has a live row: %v", err)
				}
			}
			var out, stderr bytes.Buffer
			at := tc.at
			if at.IsZero() {
				at = now
			}
			args := append([]string{"--store", store}, tc.args...)
			rc := promptCache(args, &out, &stderr, at)
			if rc != tc.code || !strings.Contains(out.String()+stderr.String(), tc.want) || strings.Count(out.String(), "Warm prefix rewrite (") != tc.rewrites {
				t.Fatalf("exit %d, want %d and %q (%d rewrites):\n%s%s", rc, tc.code, tc.want, tc.rewrites, &out, &stderr)
			}
			if rc != 2 && !strings.Contains(out.String(), fmt.Sprintf("Read %d receipt rows\n", len(tc.rows))) {
				t.Fatalf("row count: %s", &out)
			}
		})
	}
}
