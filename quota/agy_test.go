package quota

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

// The reply shape read live from the Antigravity CLI: two pools, each with a
// weekly and a five-hour bucket; the Claude pool's five-hour bucket is unused
// and says so with a zero reset.
const agyUsageReply = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon, Gemini 4 Carbon","buckets":[
 {"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.25,"reset_time":"2026-12-12T21:47:33Z"},
 {"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.6,"reset_time":"2026-12-06T12:47:33Z"}]},
{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"2026-12-10T07:08:56Z"},
 {"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`

const agyModelsReply = "gemini-4-carbon-low\tGemini 4 Carbon (Low)\n" +
	"gemini-4-carbon-high\tGemini 4 Carbon (High)\n" +
	"gemini-4-neon-high\tGemini 4 Neon (High)\n" +
	"claude-opus-5-5-high\tClaude Opus 5.5 (High)\n"

// fakeAgy writes the CLI the reader runs: `models` answers the catalogue and
// any other word answers the usage reply.
func fakeAgy(t *testing.T, usage, models string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\nif [ \"$1\" = models ]; then\ncat <<'AGY_MODELS'\n" + models +
		"AGY_MODELS\nexit 0\nfi\ncat <<'AGY_USAGE'\n" + usage + "\nAGY_USAGE\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgyReadsEachGroupWithItsModels(t *testing.T) {
	useClock(t, time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := readAgy("agy", fakeAgy(t, agyUsageReply, agyModelsReply))
	if e.Error != "" {
		t.Fatalf("read: %v", e.Error)
	}
	if e.Kind != "agy" {
		t.Fatalf("kind = %q, want agy", e.Kind)
	}
	if len(e.Windows) != 4 {
		t.Fatalf("windows = %d, want 4: %+v", len(e.Windows), e.Windows)
	}
	type want struct {
		id     string
		used   float64
		models []string
	}
	wants := []want{
		{"7d", 0.75, []string{"gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon-high"}},
		{"5h", 0.40, []string{"gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon-high"}},
		{"7d", 0.0, []string{"claude-opus-5-5-high"}},
		{"5h", 0.0, []string{"claude-opus-5-5-high"}},
	}
	for i, w := range wants {
		got := e.Windows[i]
		if got.ID != w.id || got.Used == nil || *got.Used < w.used-1e-9 || *got.Used > w.used+1e-9 {
			t.Fatalf("window %d = %+v, want id %q used %v", i, got, w.id, w.used)
		}
		if len(got.Models) != len(w.models) {
			t.Fatalf("window %d models = %v, want %v", i, got.Models, w.models)
		}
		for j := range w.models {
			if got.Models[j] != w.models[j] {
				t.Fatalf("window %d models = %v, want %v", i, got.Models, w.models)
			}
		}
	}
	if e.Windows[2].ResetsAt == nil || *e.Windows[2].ResetsAt != time.Date(2026, 12, 10, 7, 8, 56, 0, time.UTC).Unix() {
		t.Fatalf("weekly reset = %v", e.Windows[2].ResetsAt)
	}
	if e.Windows[3].ResetsAt != nil {
		t.Fatalf("a zero reset must carry no window: %v", *e.Windows[3].ResetsAt)
	}
	if e.Windows[0].Label != "7d gemini" || e.Windows[2].Label != "7d claude" {
		t.Fatalf("labels = %q %q, want the short pool names", e.Windows[0].Label, e.Windows[2].Label)
	}
	if e.ReadAt == nil || e.Stale {
		t.Fatalf("a successful read must be fresh: %+v", e)
	}
}

func TestAgyKeepsTheCLIsOwnRefusal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := readAgy("agy", fakeAgy(t, `{"status":"ERROR","error":"PERMISSION_DENIED (403): terms of service"}`, agyModelsReply))
	if e.Error != "PERMISSION_DENIED (403): terms of service" {
		t.Fatalf("error = %q, want the CLI's words", e.Error)
	}
	if len(e.Windows) != 0 {
		t.Fatalf("a refused read carries no windows: %+v", e.Windows)
	}
}

func TestAgyUnreadableReplyIsNamed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if e := readAgy("agy", fakeAgy(t, "not json", agyModelsReply)); e.Error != "unreadable usage reply" {
		t.Fatalf("error = %q", e.Error)
	}
}

func TestAgyMissingCLISaysHowToInstallIt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := readAgy("agy", filepath.Join(t.TempDir(), "absent"))
	if e.Error != "not read yet: agy not found — install the Antigravity CLI" {
		t.Fatalf("error = %q", e.Error)
	}
}

// TestAgySkipsAPoolItCannotAttribute: a pool whose names match no id is left
// out; the other pool's windows still answer.
func TestAgySkipsAPoolItCannotAttribute(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	usage := `{"status":"SUCCESS","command":{"data":{"groups":[
{"name":"Ghost pool","description":"Models within this group: Nothing Here","buckets":[
 {"name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.5,"reset_time":"2026-12-12T21:47:33Z"}]},
{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.25,"reset_time":"2026-12-10T07:08:56Z"}]}]}}}`
	e := readAgy("agy", fakeAgy(t, usage, agyModelsReply))
	if e.Error != "" {
		t.Fatalf("read: %v", e.Error)
	}
	if len(e.Windows) != 1 || e.Windows[0].Label != "7d claude" {
		t.Fatalf("windows = %+v, want only the Claude pool", e.Windows)
	}
}

type agyMarkerShape struct {
	name         string
	descriptions []string   // one pool per entry, each with a weekly bucket
	want         [][]string // exact models per window, or nil if no pool resolves
}

func agyMarkerShapes() []agyMarkerShape {
	return []agyMarkerShape{
		{"marker-maps",
			[]string{"Models within this group: Claude Opus 5.5"},
			[][]string{{"claude-opus-5-5-high"}}},
		{"marker-absent",
			[]string{"Shared across the plan, whatever it serves"},
			nil},
		{"marker-blank-list", []string{"Models within this group: , "}, nil},
		{"markerless-beside-marker",
			[]string{"Shared across the plan, whatever it serves",
				"Models within this group: Gemini 4 Neon, Gemini 4 Carbon"},
			[][]string{{"gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon-high"}}},
	}
}

func TestAgyMarkerShapesPinTheWindows(t *testing.T) {
	models := util.ParseAgyModels([]byte(agyModelsReply))
	for _, c := range agyMarkerShapes() {
		t.Run(c.name, func(t *testing.T) {
			const reset = "2026-12-12T21:47:33Z"
			usage := `{"status":"SUCCESS","command":{"data":{"groups":[`
			for i, d := range c.descriptions {
				if i > 0 {
					usage += ","
				}
				usage += `{"name":"pool ` + fmt.Sprint(i) + `","description":"` + d +
					`","buckets":[{"name":"Weekly Limit Remaining","window":"weekly",` +
					`"remaining_fraction":0.5,"reset_time":"` + reset + `"}]}`
			}
			usage += `]}}}`
			ws, err := agyReading([]byte(usage), models)
			assertAgyMarkerWindows(t, ws, err, c.want)
		})
	}
}

func assertAgyMarkerWindows(t *testing.T, ws []Window, err error, want [][]string) {
	t.Helper()
	if want == nil {
		if err == nil || err.Error() != "the plan carried no window" || len(ws) != 0 {
			t.Fatalf("a pool that names no model must carry no window: ws=%+v err=%v", ws, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(ws) != len(want) {
		t.Fatalf("windows = %+v, want %d", ws, len(want))
	}
	for i, w := range ws {
		if len(w.Models) == 0 {
			t.Fatalf("window %d carries no model, which the router reads as every model: %+v", i, w)
		}
		if !slices.Equal(w.Models, want[i]) {
			t.Fatalf("window %d models = %v, want %v", i, w.Models, want[i])
		}
	}
}

func TestGroupWindowsMarkerShapes(t *testing.T) {
	models := util.ParseAgyModels([]byte(agyModelsReply))
	for _, c := range agyMarkerShapes() {
		t.Run(c.name, func(t *testing.T) {
			remaining := 0.5
			var groups []agyGroup
			for _, d := range c.descriptions {
				groups = append(groups, agyGroup{Description: d, Buckets: []agyBucket{{Window: "weekly", RemainingFraction: &remaining}}})
			}
			ws, err := groupWindows(groups, models)
			assertAgyMarkerWindows(t, ws, err, c.want)
		})
	}
}

// TestAgyGroupModelsMatchesOnlyEffortSuffixedIds: a listed name covers its
// "(Low)"/"(High)" variants and not a longer name that starts the same way;
// a pool that matches nothing, or carries no marker at all, names no models
// it could pace — an error, never "every model".
func TestAgyGroupModelsMatchesOnlyEffortSuffixedIds(t *testing.T) {
	models := util.ParseAgyModels([]byte(agyModelsReply + "gemini-4-carbon-mini\tGemini 4 Carbon Mini\n"))
	got, err := agyGroupModels(agyGroup{Name: "Gemini Models", Description: "Models within this group: Gemini 4 Carbon, Gemini 4 Hydrogen"}, models)
	if err != nil {
		t.Fatalf("a pool with matching ids must resolve: %v", err)
	}
	if len(got) != 2 || got[0] != "gemini-4-carbon-high" || got[1] != "gemini-4-carbon-low" {
		t.Fatalf("group models = %v", got)
	}
	if _, err := agyGroupModels(agyGroup{Name: "Ghost", Description: "Models within this group: Nothing Here"}, models); !errors.Is(err, errPoolMatchesNone) {
		t.Fatalf("an unmatched pool must not resolve: %v", err)
	}
	for _, c := range []struct {
		description string
		wantErr     error
	}{
		{"no model line", errPoolNamesNoModel},
		{"Models within this group: , ", errPoolMatchesNone},
	} {
		if got, err := agyGroupModels(agyGroup{Description: c.description}, models); !errors.Is(err, c.wantErr) || got != nil {
			t.Errorf("description %q: models = %v, error = %v; want no models and %v", c.description, got, err, c.wantErr)
		}
	}
}

func TestAntigravityBlankMarkerMatchesNoServedModel(t *testing.T) {
	models := util.ParseAgyModels([]byte(agyModelsReply))
	for _, c := range []struct{ name, list string }{
		{"empty", ""},
		{"whitespace", "   "},
		{"commas", " , "},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := fmt.Appendf(nil, `{"groups":[{"displayName":"Blank pool","description":%q,"buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`, "Models within this group:"+c.list)
			ws, err := antigravitySummaryReading(body, models)
			const want = `the plan's "Blank pool" pool matches no served model`
			if len(ws) != 0 || !errors.Is(err, errPoolMatchesNone) || err.Error() != want {
				t.Fatalf("windows = %+v, error = %v; want no windows and %q", ws, err, want)
			}
		})
	}
}
