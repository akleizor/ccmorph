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
