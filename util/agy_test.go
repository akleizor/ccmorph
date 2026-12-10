package util

import "testing"

func TestParseAgyModelsReadsTabRows(t *testing.T) {
	out := "Listing models...\ngemini-4-carbon-low\tGemini 4 Carbon (Low)\n\nno separator here\nbad id\tSkipped\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"
	got := ParseAgyModels([]byte(out))
	if len(got) != 2 {
		t.Fatalf("models = %+v, want 2 rows", got)
	}
	if got[0].ID != "gemini-4-carbon-low" || got[0].Name != "Gemini 4 Carbon (Low)" {
		t.Fatalf("row 0 = %+v", got[0])
	}
	if got[1].ID != "claude-opus-5-5-high" || got[1].Name != "Claude Opus 5.5 (High)" {
		t.Fatalf("row 1 = %+v", got[1])
	}
}

func TestStripAgyEffortSuffixAndProviderModelServedBare(t *testing.T) {
	if base, ok := StripAgyEffortSuffix("gemini-4-neon-xhigh"); !ok || base != "gemini-4-neon" {
		t.Fatalf("StripAgyEffortSuffix(gemini-4-neon-xhigh) = %q, %v", base, ok)
	}
	if _, ok := StripAgyEffortSuffix("gemini-pro-orchestrator"); ok {
		t.Fatalf("StripAgyEffortSuffix(gemini-pro-orchestrator) = true, want false")
	}
	if got := StripAgyEffortLabel("Gemini 4 Neon (XHigh)"); got != "Gemini 4 Neon" {
		t.Fatalf("StripAgyEffortLabel = %q, want Gemini 4 Neon", got)
	}

	discovered := map[string]int64{"gemini-4-neon-high": 1000000}
	misses := map[string]string{"claude-sonnet-5-5-low": "no size"}
	for _, want := range []string{"gemini-4-neon", "claude-sonnet-5-5", "gemini-4-neon-high"} {
		if got := ProviderModelServed(want, discovered, misses); got != ServedYes {
			t.Fatalf("ProviderModelServed(%q) = %v, want ServedYes", want, got)
		}
	}
	if got := ProviderModelServed("unknown-model", discovered, misses); got != ServedNo {
		t.Fatalf("ProviderModelServed(unknown-model) = %v, want ServedNo", got)
	}
}
