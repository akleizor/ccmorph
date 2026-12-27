package rc

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

func TestTierParseOverridesAndWindowMarkers(t *testing.T) {
	items := []string{
		" OPUS = claude-opus-5-5[1m] ",
		"\x1chaiku\x1f=gpt-5-mini[1m]\u0085",
		"sonnet=vendor[beta][1M]", // exact lowercase [1m] only, matching Python _trim_window_marker
		"malformed_no_eq",
		"=missing_alias",
		"empty_model=",
		"   =   ",
		"opus=override-second[1m]",
	}
	got := ParseTierOverrides(items)
	want := map[string]string{
		"opus":   "override-second",
		"haiku":  "gpt-5-mini",
		"sonnet": "vendor[beta][1M]",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("ParseTierOverrides = %#v, want %#v", got, want)
	}
}

func TestTierPinnedAndEdgeTiers(t *testing.T) {
	opusKey := modelid.TierEnvKey("opus")
	haikuKey := modelid.TierEnvKey("haiku")
	sonnetKey := modelid.TierEnvKey("sonnet")

	base := map[string]string{
		opusKey:   "ambient-opus[1m]",
		sonnetKey: "ambient-sonnet",
	}
	routeEnv := map[string]string{
		haikuKey: "provider-haiku[1m]",
		opusKey:  "provider-opus",
	}

	// Native mode: uses base's ambient pins, overlaid by explicit overrides.
	gotNative := EdgeTiers(base, routeEnv, false, map[string]string{
		"haiku":   "explicit-haiku[1m]",
		"unknown": "ignored",
	})
	wantNative := map[string]string{
		"opus":   "ambient-opus",
		"sonnet": "ambient-sonnet",
		"haiku":  "explicit-haiku",
	}
	if !maps.Equal(gotNative, wantNative) {
		t.Fatalf("EdgeTiers native = %#v, want %#v", gotNative, wantNative)
	}

	// Provider / --route-models mode: uses routeEnv only (never inherits ambient base pins).
	gotProvider := EdgeTiers(base, routeEnv, true, map[string]string{
		"opus": "explicit-opus[1m]",
	})
	wantProvider := map[string]string{
		"haiku": "provider-haiku",
		"opus":  "explicit-opus",
	}
	if !maps.Equal(gotProvider, wantProvider) {
		t.Fatalf("EdgeTiers provider = %#v, want %#v", gotProvider, wantProvider)
	}
}

func TestModelMapPinnedAndPythonJSONParity(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{
			name: "empty",
			raw:  "",
			want: map[string]string{},
		},
		{
			name: "valid map with window marker and non-strings discarded",
			raw:  `{"claude-opus-5-5":"gw/opus[1m]","num":42,"nullv":null,"empty":"","":"k","ok":"gw/haiku"}`,
			want: map[string]string{"claude-opus-5-5": "gw/opus", "ok": "gw/haiku"},
		},
		{
			name: "python parity 1e400 overflow number discarded without rejecting doc",
			raw:  `{"bad":1e400,"neg":-1e500,"nan":NaN,"inf":Infinity,"ninf":-Infinity,"keep":"target[1m]"}`,
			want: map[string]string{"keep": "target"},
		},
		{
			name: "unicode escape and surrogate pair preserved",
			raw:  `{"a\u002db":"m\u002f1[1m]","emoji":"\uD83D\uDE00"}`,
			want: map[string]string{"a-b": "m/1", "emoji": "😀"},
		},
		{
			name: "non-object json yields empty",
			raw:  `["a","b"]`,
			want: map[string]string{},
		},
		{
			name: "trailing comma rejected",
			raw:  `{"a":"b",}`,
			want: map[string]string{},
		},
		{
			name: "trailing garbage rejected",
			raw:  `{"a":"b"} extra`,
			want: map[string]string{},
		},
		{
			name: "bom rejected",
			raw:  "\ufeff{\"a\":\"b\"}",
			want: map[string]string{},
		},
		{
			name: "integer over 4300 digits rejected",
			raw:  `{"big":` + strings.Repeat("9", 4301) + `,"keep":"ok"}`,
			want: map[string]string{},
		},
		{
			name: "lone surrogate rejected",
			raw:  `{"bad":"\uD800","keep":"ok"}`,
			want: map[string]string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := PinnedModelMap(map[string]string{"CCMORPH_MODEL_MAP": tc.raw})
			if !maps.Equal(got, tc.want) {
				t.Fatalf("PinnedModelMap(%s) = %#v, want %#v", tc.name, got, tc.want)
			}
		})
	}
}

func TestTierGetProfileJSONScopedCacheAndHelpers(t *testing.T) {
	calls := 0
	s := &EnvSession{
		CorePath: "/core",
		Runner: func(_ context.Context, _ string, _ string, args []string, _ []string) (CoreResult, error) {
			calls++
			switch args[2] {
			case "gw":
				return CoreResult{
					Stdout: `{"type":"apikey","tiers":{"opus":"gw/opus[1m]","haiku":1e400,"sonnet":""},"model_map":{"m1":"m2[1m]","bad":NaN}}`,
				}, nil
			case "nomap":
				return CoreResult{Stdout: `{"type":"apikey","tiers":{"opus":"o1"}}`}, nil
			default:
				return CoreResult{ExitCode: 1}, nil
			}
		},
	}

	tiers, ok := s.GetTiers(context.Background(), "gw")
	if !ok || !maps.Equal(tiers, map[string]string{"opus": "gw/opus"}) {
		t.Fatalf("GetTiers(gw) = %#v, %v", tiers, ok)
	}
	mmap, ok := s.GetModelMap(context.Background(), "gw")
	if !ok || !maps.Equal(mmap, map[string]string{"m1": "m2"}) {
		t.Fatalf("GetModelMap(gw) = %#v, %v", mmap, ok)
	}
	if calls != 1 {
		t.Fatalf("GetProfileJSON did not cache within EnvSession: calls=%d", calls)
	}

	// Unset model_map returns empty map, ok=true; unreadable profile returns nil, ok=false.
	emptyMap, ok := s.GetModelMap(context.Background(), "nomap")
	if !ok || len(emptyMap) != 0 {
		t.Fatalf("GetModelMap(nomap) = %#v, %v", emptyMap, ok)
	}
	if got, ok := s.GetTiers(context.Background(), "missing"); ok || got != nil {
		t.Fatalf("GetTiers(missing) = %#v, %v, want nil, false", got, ok)
	}
	if got, ok := s.GetModelMap(context.Background(), "missing"); ok || got != nil {
		t.Fatalf("GetModelMap(missing) = %#v, %v, want nil, false", got, ok)
	}
}

func TestTierMapAndRouteTiersNativeVsProvider(t *testing.T) {
	// Direct regression for Python str.splitlines() U+2028 / U+2029 / \x1e / \r\n line breaks.
	cfg := "route=gw\u2028" +
		"tier.haiku = explicit-haiku # inline comment\u2029" +
		"# tier.opus = commented-out\r\n" +
		"tier.sonnet = explicit-sonnet\x1e" +
		"tier.custom = non-tier-kept-by-tiermap\n"

	profileTiers := map[string]string{
		"opus":   "claude-opus-5-5",  // same-family -> skipped by TierMap
		"haiku":  "gw/default-haiku", // out-of-family -> overridden by tier.haiku
		"fable":  "gw/fable-x",       // out-of-family -> kept
		"sonnet": "Claude-Sonnet-5",  // same-family (case-insensitive) -> overridden by tier.sonnet
	}

	gotTM := HostTierMap(cfg, profileTiers)
	wantTM := map[string]string{
		"fable":  "gw/fable-x",
		"haiku":  "explicit-haiku",
		"sonnet": "explicit-sonnet",
		"custom": "non-tier-kept-by-tiermap",
	}
	if !maps.Equal(gotTM, wantTM) {
		t.Fatalf("TierMap = %#v, want %#v", gotTM, wantTM)
	}

	// RouteTiers for provider vs non-provider + unread fallback & log-once-per-episode.
	failNext := false
	var logs []string
	s := &EnvSession{
		CorePath: "/core",
		Log:      func(msg string) { logs = append(logs, msg) },
		Runner: func(_ context.Context, _ string, _ string, args []string, _ []string) (CoreResult, error) {
			if failNext {
				return CoreResult{ExitCode: 1}, nil
			}
			switch args[2] {
			case "prov":
				return CoreResult{
					Stdout: `{"type":"provider","tiers":{"opus":"settings-fallback"},"tiers_route":{"opus":"claude-opus-5-5","haiku":"prov-haiku","extra":"ignored"},"model_map":{"claude-opus-5-5":"prov/opus[1m]"}}`,
				}, nil
			case "gw":
				return CoreResult{
					Stdout: `{"type":"apikey","tiers":{"opus":"claude-opus-5-5","fable":"gw/fable-x"},"model_map":{"x":"y"}}`,
				}, nil
			default:
				return CoreResult{ExitCode: 1}, nil
			}
		},
	}

	// Provider route keeps same-family IDs from tiers_route, filters unknown aliases, overlays tier. lines.
	gotProv := s.RouteTiers(context.Background(), "prov", cfg)
	wantProv := map[string]string{
		"opus":   "claude-opus-5-5",
		"haiku":  "explicit-haiku",
		"sonnet": "explicit-sonnet",
	}
	if !maps.Equal(gotProv, wantProv) {
		t.Fatalf("RouteTiers(prov) = %#v, want %#v", gotProv, wantProv)
	}
	if gotMM := s.RouteModelMap("prov"); !maps.Equal(gotMM, map[string]string{"claude-opus-5-5": "prov/opus"}) {
		t.Fatalf("RouteModelMap(prov) = %#v", gotMM)
	}

	// Non-provider route skips same-family IDs and filters non-modelid aliases.
	gotGW := s.RouteTiers(context.Background(), "gw", cfg)
	wantGW := map[string]string{
		"fable":  "gw/fable-x",
		"haiku":  "explicit-haiku",
		"sonnet": "explicit-sonnet",
	}
	if !maps.Equal(gotGW, wantGW) {
		t.Fatalf("RouteTiers(gw) = %#v, want %#v", gotGW, wantGW)
	}

	// Transient failure reuses last-read map and logs once per unread episode.
	failNext = true
	if retry1 := s.RouteTiers(context.Background(), "gw", cfg); !maps.Equal(retry1, wantGW) {
		t.Fatalf("RouteTiers(gw) fallback 1 = %#v, want %#v", retry1, wantGW)
	}
	if retry2 := s.RouteTiers(context.Background(), "gw", cfg); !maps.Equal(retry2, wantGW) {
		t.Fatalf("RouteTiers(gw) fallback 2 = %#v, want %#v", retry2, wantGW)
	}
	if len(logs) != 1 {
		t.Fatalf("expected 1 unread log during single episode, got %d: %v", len(logs), logs)
	}

	// Recovery clears episode so a later failure logs again.
	failNext = false
	_ = s.RouteTiers(context.Background(), "gw", cfg)
	failNext = true
	_ = s.RouteTiers(context.Background(), "gw", cfg)
	if len(logs) != 2 {
		t.Fatalf("expected second episode log after recovery, got %d: %v", len(logs), logs)
	}
}

func TestTierProfileStamps(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "alpha.conf")
	bPath := filepath.Join(dir, "beta.conf")
	if err := os.WriteFile(aPath, []byte("type=apikey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("type=provider\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(aPath, t1, t1)
	_ = os.Chtimes(bPath, t2, t2)

	stamps1 := ProfileStamps(dir, []string{"zeta", "beta", "alpha"})
	stamps2 := ProfileStamps(dir, []string{"alpha", "zeta", "beta"})
	if !slices.Equal(stamps1, stamps2) {
		t.Fatalf("ProfileStamps order-sensitive: %#v vs %#v", stamps1, stamps2)
	}
	if len(stamps1) != 3 || !stamps1[0].Valid || !stamps1[1].Valid || stamps1[2].Valid {
		t.Fatalf("unexpected stamp validity: %#v", stamps1)
	}
	if !stamps1[0].ModTime.Equal(t1) || !stamps1[1].ModTime.Equal(t2) {
		t.Fatalf("unexpected mtimes: %#v", stamps1)
	}
}
