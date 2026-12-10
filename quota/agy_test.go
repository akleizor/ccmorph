package quota

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		{"7d", 0.75, []string{"gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon", "gemini-4-neon-high"}},
		{"5h", 0.40, []string{"gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon", "gemini-4-neon-high"}},
		{"7d", 0.0, []string{"claude-opus-5-5", "claude-opus-5-5-high"}},
		{"5h", 0.0, []string{"claude-opus-5-5", "claude-opus-5-5-high"}},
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
	if e.Windows[0].Label != "7d Gemini Models" || e.Windows[2].Label != "7d Claude and GPT models" {
		t.Fatalf("labels = %q %q, want the provider's pool names", e.Windows[0].Label, e.Windows[2].Label)
	}
	for i, w := range e.Windows {
		if w.DisplayOnly {
			t.Fatalf("window %d resolves its models and must not be display-only: %+v", i, w)
		}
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

// TestAgyKeepsAnUnattributedPoolDisplayOnly: a pool whose names match no id
// keeps its measured windows for the view — under the provider's name — and
// names no models, so the router cannot pace every model on it; the other
// pool still paces its own.
func TestAgyKeepsAnUnattributedPoolDisplayOnly(t *testing.T) {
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
	if len(e.Windows) != 2 {
		t.Fatalf("windows = %+v, want both pools", e.Windows)
	}
	ghost := e.Windows[0]
	if !ghost.DisplayOnly || len(ghost.Models) != 0 || ghost.Label != "7d Ghost pool" ||
		ghost.Used == nil || *ghost.Used != 0.5 {
		t.Fatalf("ghost pool = %+v, want a display-only measured window under its own name", ghost)
	}
	claude := e.Windows[1]
	if claude.DisplayOnly || claude.Label != "7d Claude and GPT models" ||
		!slices.Equal(claude.Models, []string{"claude-opus-5-5", "claude-opus-5-5-high"}) {
		t.Fatalf("claude pool = %+v, want an attributed window", claude)
	}
}

type agyMarkerShape struct {
	name         string
	descriptions []string   // one pool per entry, each with a weekly bucket
	want         [][]string // groupWindows: models per surviving window, or nil if no pool resolves
	display      [][]string // agyReading: models per pool's window; a nil entry is display-only
}

func agyMarkerShapes() []agyMarkerShape {
	return []agyMarkerShape{
		{"marker-maps",
			[]string{"Models within this group: Claude Opus 5.5"},
			[][]string{{"claude-opus-5-5", "claude-opus-5-5-high"}},
			[][]string{{"claude-opus-5-5", "claude-opus-5-5-high"}}},
		{"marker-absent",
			[]string{"Shared across the plan, whatever it serves"},
			nil,
			[][]string{nil}},
		{"marker-blank-list", []string{"Models within this group: , "}, nil,
			[][]string{nil}},
		{"markerless-beside-marker",
			[]string{"Shared across the plan, whatever it serves",
				"Models within this group: Gemini 4 Neon, Gemini 4 Carbon"},
			[][]string{{"gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon", "gemini-4-neon-high"}},
			[][]string{nil, {"gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-neon", "gemini-4-neon-high"}}},
	}
}

func TestAgyMarkerShapesKeepMeasuredPoolsVisible(t *testing.T) {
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
			assertAgyDisplayWindows(t, ws, err, c.display)
		})
	}
}

// assertAgyDisplayWindows pins the CLI's mapping: every pool with a measured
// bucket keeps a window; a pool whose models do not resolve carries no ids and
// DisplayOnly, never an empty list the router reads as every model.
func assertAgyDisplayWindows(t *testing.T, ws []Window, err error, want [][]string) {
	t.Helper()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(ws) != len(want) {
		t.Fatalf("windows = %+v, want %d", ws, len(want))
	}
	for i, w := range ws {
		if want[i] == nil {
			if !w.DisplayOnly || len(w.Models) != 0 {
				t.Fatalf("window %d = %+v, want display-only with no models", i, w)
			}
			continue
		}
		if w.DisplayOnly {
			t.Fatalf("window %d resolves its models and must not be display-only: %+v", i, w)
		}
		if !slices.Equal(w.Models, want[i]) {
			t.Fatalf("window %d models = %v, want %v", i, w.Models, want[i])
		}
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
// it could pace — an error, never "every model". The resolver stays raw:
// bare bases are the CLI plan readers' pace step (agyPlanGroupModels), never
// part of what any catalogue match names — the antigravity provider's
// summary reads this resolver directly and must keep naming only ids its
// bridge catalogue lists (#1317 scope).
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

// TestAgyPlanGroupModelsAddsBareBaseIds (#1317): the bare model ids #1315
// made selectable draw on the same plan pool as their effort-suffixed
// variants, so a pool's pace list names each matched id's bare base beside
// it. A catalogue that also lists the bare row must not duplicate it, and a
// matched id whose suffix is not an effort level ("…-neon", "…-argon") gains
// nothing. Only the CLI plan step adds bases: agyGroupModels itself stays
// raw for the antigravity provider's summary.
func TestAgyPlanGroupModelsAddsBareBaseIds(t *testing.T) {
	const desc = "Models within this group: Gemini 4 Neon, Gemini Pro Orchestrator Neon, Gemini Pro Orchestrator Argon"
	const catalogue = "gemini-4-neon-high\tGemini 4 Neon (High)\n" +
		"gemini-4-neon-low\tGemini 4 Neon (Low)\n" +
		"gemini-pro-orchestrator-neon\tGemini Pro Orchestrator Neon\n" +
		"gemini-pro-orchestrator-argon\tGemini Pro Orchestrator Argon\n"
	want := []string{"gemini-4-neon", "gemini-4-neon-high", "gemini-4-neon-low",
		"gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-neon"}
	for _, c := range []struct{ name, catalog string }{
		{"suffixed-only catalogue", catalogue},
		{"catalogue also listing the bare row", "gemini-4-neon\tGemini 4 Neon\n" + catalogue},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := agyPlanGroupModels(agyGroup{Name: "Gemini Models", Description: desc}, util.ParseAgyModels([]byte(c.catalog)))
			if err != nil {
				t.Fatalf("a pool with matching ids must resolve: %v", err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pace list = %v, want %v", got, want)
			}
		})
	}
	if raw, err := agyGroupModels(agyGroup{Name: "Gemini Models", Description: desc}, util.ParseAgyModels([]byte(catalogue))); err != nil ||
		!slices.Equal(raw, []string{"gemini-4-neon-high", "gemini-4-neon-low",
			"gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-neon"}) {
		t.Fatalf("the raw resolver must name only the catalogue's ids: %v, %v", raw, err)
	}
}

// TestAgyWindowsAndNotAntigravityNameBareBases (#1317 scope): the enrichment
// rides the agy CLI's window builders — groupWindows names the base beside
// the suffixed ids — while the antigravity provider's own summary keeps the
// catalogue's suffixed ids alone, so no id a bridge never listed becomes a
// routing candidate there.
func TestAgyWindowsAndNotAntigravityNameBareBases(t *testing.T) {
	models := util.ParseAgyModels([]byte("gpt-oss-120b-medium\tgpt-oss-120b (Medium)\n"))
	remaining := 0.5
	groups := []agyGroup{{Name: "Claude and GPT models",
		Description: "Models within this group: gpt-oss-120b",
		Buckets:     []agyBucket{{Window: "weekly", RemainingFraction: &remaining, ResetTime: "2026-12-12T21:47:33Z"}}}}
	ws, err := groupWindows(groups, models)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(ws) != 1 || !slices.Equal(ws[0].Models, []string{"gpt-oss-120b", "gpt-oss-120b-medium"}) {
		t.Fatalf("agy windows = %+v, want the bare base beside the suffixed id", ws)
	}
	body := []byte(`{"groups":[{"displayName":"Claude and GPT models","description":"Models within this group: gpt-oss-120b","buckets":[{"window":"weekly","remainingFraction":0.5,"resetTime":"2026-12-12T21:47:33Z"}]}]}`)
	aws, err := antigravitySummaryReading(body, models)
	if err != nil {
		t.Fatalf("summary read: %v", err)
	}
	if len(aws) != 1 || !slices.Equal(aws[0].Models, []string{"gpt-oss-120b-medium"}) {
		t.Fatalf("antigravity windows = %+v, want only the ids its catalogue lists", aws)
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

// fakeAgyModelsFail writes a CLI whose `usage --json` still answers while
// `models` refuses, the shape this reader must survive: the measured numbers
// are real, but no pool can be attributed.
func fakeAgyModelsFail(t *testing.T, usage, reason string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\nif [ \"$1\" = models ]; then\necho '" + reason + "' >&2\nexit 2\nfi\ncat <<'AGY_USAGE'\n" + usage + "\nAGY_USAGE\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

const agyTwoPoolModelsReply = agyModelsReply + "gpt-5-1-codex-high\tGPT-5.1 Codex (High)\n"

// TestAgyReportsEachPoolsOwnNumbers is the defect this change answers: one agy
// profile reports a Claude and a Codex pool independently, and both must reach
// the view under their provider names with their own used fraction and reset —
// Codex at 9% used (91% remaining), no fabricated share.
func TestAgyReportsEachPoolsOwnNumbers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	usage := `{"status":"SUCCESS","command":{"data":{"groups":[
{"name":"Claude","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.6,"reset_time":"2026-12-10T07:08:56Z"}]},
{"name":"Codex","description":"Models within this group: GPT-5.1 Codex","buckets":[
 {"name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.91,"reset_time":"2026-12-11T09:30:00Z"}]}]}}}`
	e := readAgy("agy", fakeAgy(t, usage, agyTwoPoolModelsReply))
	if e.Error != "" {
		t.Fatalf("read: %v", e.Error)
	}
	if len(e.Windows) != 2 {
		t.Fatalf("windows = %+v, want both pools", e.Windows)
	}
	type want struct {
		id     string
		label  string
		used   float64
		reset  int64
		models []string
	}
	wants := []want{
		{"7d", "7d Claude", 0.4, time.Date(2026, 12, 10, 7, 8, 56, 0, time.UTC).Unix(),
			[]string{"claude-opus-5-5", "claude-opus-5-5-high"}},
		{"7d", "7d Codex", 0.09, time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC).Unix(),
			[]string{"gpt-5-1-codex", "gpt-5-1-codex-high"}},
	}
	for i, w := range wants {
		got := e.Windows[i]
		if got.ID != w.id || got.Label != w.label || got.DisplayOnly ||
			got.Used == nil || *got.Used < w.used-1e-9 || *got.Used > w.used+1e-9 ||
			got.ResetsAt == nil || *got.ResetsAt != w.reset || !slices.Equal(got.Models, w.models) {
			t.Fatalf("window %d = %+v, want %+v", i, got, w)
		}
	}
}

// TestAgyKeepsTheProvidersPoolsTogether: separate pools with the same model
// family keep separate names, a provider-declared shared group stays one
// window carrying every id it names, and a reply with no Codex group yields
// no Codex window.
func TestAgyKeepsTheProvidersPoolsTogether(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	usage := `{"status":"SUCCESS","command":{"data":{"groups":[
{"name":"Claude weekly A","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"window":"weekly","remaining_fraction":0.9,"reset_time":"2026-12-10T07:08:56Z"}]},
{"name":"Claude weekly B","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"window":"weekly","remaining_fraction":0.8,"reset_time":"2026-12-10T07:08:56Z"}]},
{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5, GPT-5.1 Codex","buckets":[
 {"window":"weekly","remaining_fraction":0.7,"reset_time":"2026-12-10T07:08:56Z"}]}]}}}`
	e := readAgy("agy", fakeAgy(t, usage, agyTwoPoolModelsReply))
	if e.Error != "" {
		t.Fatalf("read: %v", e.Error)
	}
	if len(e.Windows) != 3 {
		t.Fatalf("windows = %+v, want the provider's three pools", e.Windows)
	}
	if e.Windows[0].Label != "7d Claude weekly A" || e.Windows[1].Label != "7d Claude weekly B" {
		t.Fatalf("labels = %q %q, want separate names for separate pools",
			e.Windows[0].Label, e.Windows[1].Label)
	}
	if !slices.Equal(e.Windows[0].Models, e.Windows[1].Models) {
		t.Fatalf("same-family pools must keep their own ids: %v vs %v",
			e.Windows[0].Models, e.Windows[1].Models)
	}
	shared := e.Windows[2]
	if shared.Label != "7d Claude and GPT models" ||
		!slices.Equal(shared.Models, []string{"claude-opus-5-5", "claude-opus-5-5-high", "gpt-5-1-codex", "gpt-5-1-codex-high"}) {
		t.Fatalf("shared pool = %+v, want one window carrying both ids", shared)
	}

	// No upstream Codex group: the other fixture's windows never invent one.
	plain := readAgy("agy", fakeAgy(t, agyUsageReply, agyModelsReply))
	if plain.Error != "" {
		t.Fatalf("read: %v", plain.Error)
	}
	for _, w := range plain.Windows {
		if strings.Contains(strings.ToLower(w.Label), "codex") {
			t.Fatalf("window %+v names a Codex pool the reply did not", w)
		}
		for _, m := range w.Models {
			if strings.Contains(strings.ToLower(m), "codex") {
				t.Fatalf("window %+v paces a Codex model the reply did not", w)
			}
		}
	}
}

// TestAgyBucketEdgeCases pins what is and is not a reading: a bucket without a
// fraction is skipped, zero remaining is 100% used, an epoch-zero reset is no
// reset, and an unknown window length is ignored.
func TestAgyBucketEdgeCases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	usage := `{"status":"SUCCESS","command":{"data":{"groups":[
{"name":"Mixed","description":"Models within this group: Claude Opus 5.5","buckets":[
 {"window":"weekly"},
 {"window":"5h","remaining_fraction":0,"reset_time":"1970-01-01T00:00:00Z"},
 {"window":"monthly","remaining_fraction":0.5}]}]}}}`
	e := readAgy("agy", fakeAgy(t, usage, agyModelsReply))
	if e.Error != "" {
		t.Fatalf("read: %v", e.Error)
	}
	if len(e.Windows) != 1 {
		t.Fatalf("windows = %+v, want only the measured five-hour bucket", e.Windows)
	}
	w := e.Windows[0]
	if w.ID != "5h" || w.Used == nil || *w.Used != 1 || w.ResetsAt != nil {
		t.Fatalf("window = %+v, want 100%% used and no reset", w)
	}
}

func TestAgyNoMeasuredWindowIsStillAnError(t *testing.T) {
	ws, err := agyReading([]byte(`{"status":"SUCCESS","command":{"data":{"groups":[]}}}`), nil)
	if err == nil || err.Error() != "the plan carried no window" || len(ws) != 0 {
		t.Fatalf("windows = %+v, error = %v; want no windows and the plan's own refusal", ws, err)
	}
}

// TestAgyUsageSurvivesAFailingCatalogue: when `usage` answers but `agy models`
// fails, the measured numbers stay visible as display-only and the row names
// the failed command; the last good attributed cache is not overwritten.
func TestAgyUsageSurvivesAFailingCatalogue(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	priorUsed := 0.25
	save("agy", Reading{Windows: []Window{{
		ID: "7d", Label: "7d Claude", Used: &priorUsed, Models: []string{"claude-opus-5-5-high"},
	}}, ReadAt: 111})

	e := readAgy("agy", fakeAgyModelsFail(t, agyUsageReply, "catalogue unavailable"))
	if e.Error != "agy models: catalogue unavailable" {
		t.Fatalf("error = %q, want the failed catalogue command named", e.Error)
	}
	if e.Stale || e.ReadAt == nil {
		t.Fatalf("measured usage is a fresh read, never a stale one: %+v", e)
	}
	if len(e.Windows) != 4 {
		t.Fatalf("windows = %+v, want every measured bucket", e.Windows)
	}
	for i, w := range e.Windows {
		if !w.DisplayOnly || len(w.Models) != 0 || w.Used == nil {
			t.Fatalf("window %d = %+v, want display-only with its measured share", i, w)
		}
	}
	cached, ok := load("agy")
	if !ok || cached.ReadAt != 111 || len(cached.Windows) != 1 ||
		cached.Windows[0].DisplayOnly || len(cached.Windows[0].Models) != 1 {
		t.Fatalf("cached reading = %+v, want the last good attributed one", cached)
	}
}

// TestReadingRoundTripsADisplayOnlyWindow: the cache keeps the mark, so a
// stored display-only pool still paces nothing after save and load.
func TestReadingRoundTripsADisplayOnlyWindow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	used := 0.09
	save("agy", Reading{Windows: []Window{{
		ID: "7d", Label: "7d Codex", Used: &used, DisplayOnly: true,
	}}, ReadAt: now().Unix()})
	got, ok := load("agy")
	if !ok || len(got.Windows) != 1 {
		t.Fatalf("loaded reading = %+v, ok = %v", got, ok)
	}
	w := got.Windows[0]
	if !w.DisplayOnly || len(w.Models) != 0 || w.Used == nil || *w.Used != used {
		t.Fatalf("window = %+v, want the display-only mark and its share round-tripped", w)
	}
}

func TestAgyPoolNameCleansTheProvidersName(t *testing.T) {
	for in, want := range map[string]string{
		"  Claude \t and\nGPT  ": "Claude and GPT",
		"":                       "unnamed pool",
		" \t\n":                  "unnamed pool",
		"Gemini\x00\x07 Pro":     "Gemini Pro",
	} {
		if got := agyPoolName(in); got != want {
			t.Errorf("agyPoolName(%q) = %q, want %q", in, got, want)
		}
	}
}
