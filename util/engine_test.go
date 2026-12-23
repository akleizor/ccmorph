package util

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The launch folds the hazard advisory into the diagnostics before it injects the
// percentage; the fallback sizes after the injection. Both must word the same
// advisory for the same percentage.
func TestHazardRecordAndTheFallbackAgree(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "gw.conf")
	layer := filepath.Join(dir, "settings.json")
	os.WriteFile(conf, []byte("type=proxy\ncontext_window.roomy=1000000\ncontext_window.kimi-k3=40000"), 0o600)
	os.WriteFile(layer, []byte(`{"availableModels":["roomy","kimi-k3"]}`), 0o600)
	var fromRecord string
	for _, r := range LaunchDiagnostics(DiagIn{Paths: []string{layer}, ProfileConf: conf, Profile: "gw", PolicyPct: "75", Budget: "1000000", Hazard: true, Withheld: true}) {
		if r.Kind == "hazard" {
			fromRecord = r.Text
		}
	}
	rows, err := HazardSet(HazardIn{Profile: "gw", Budget: "1000000", Sources: []string{layer}, PctRaw: "75", Conf: conf, PctInEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if fromFallback := HazardMessage(rows, true); fromRecord == "" || fromRecord != fromFallback {
		t.Fatalf("record %q, fallback %q", fromRecord, fromFallback)
	}
	if !strings.Contains(fromRecord, "hid kimi-k3 (40k) from /model") {
		t.Fatal(fromRecord)
	}
	// The default advisory warns with a recovery and agrees across both surfaces.
	var defaultRecord string
	for _, r := range LaunchDiagnostics(DiagIn{Paths: []string{layer}, ProfileConf: conf, Profile: "gw", PolicyPct: "75", Budget: "1000000", Hazard: true}) {
		if r.Kind == "hazard" {
			defaultRecord = r.Text
		}
	}
	fromDefault := HazardMessage(rows, false)
	if fromDefault == "" || defaultRecord != fromDefault {
		t.Fatalf("default record %q, fallback %q", defaultRecord, fromDefault)
	}
	if !strings.Contains(fromDefault, "compacts at 735k; lower model limits: kimi-k3 limit 40k") || !strings.Contains(fromDefault, "Start a new session") {
		t.Fatal(fromDefault)
	}
}

// The fold passes the launch's per-model projections and env-pin shadow through
// to the shared hazard decision, exactly as the fallback and withhold do.
func TestHazardRecordHonoursPerModelCoverage(t *testing.T) {
	conf, layer := hazardWorld(t, "big=900000 small=400000 covered=400000", `{"availableModels":["big","small","covered"]}`)
	read := func(in DiagIn) string {
		in.Profile, in.ProfileConf, in.Paths = "gw", conf, []string{layer}
		in.PolicyPct, in.Budget, in.Ceiling, in.Hazard = "80", "900000", "900000", true
		for _, r := range LaunchDiagnostics(in) {
			if r.Kind == "hazard" {
				return r.Text
			}
		}
		return ""
	}
	withCoverage := read(DiagIn{ModelACW: map[string]int64{"covered": 400000}})
	if strings.Contains(withCoverage, "covered") || !strings.Contains(withCoverage, "small limit 400k") {
		t.Fatalf("projected model must not be named; got %q", withCoverage)
	}
	shadowed := read(DiagIn{ModelACW: map[string]int64{"covered": 400000}, EnvACW: true})
	if !strings.Contains(shadowed, "covered limit 400k") || !strings.Contains(shadowed, "small limit 400k") {
		t.Fatalf("an env pin must shadow per-model coverage; got %q", shadowed)
	}
}

// The unsafe warning and the hazard set are one walk over the offered models, so
// they must agree where a model's wall meets its trigger exactly: the engine
// compacts at e >= trigger, so a wall AT the trigger is compacted in time and is
// safe — the set has always said so. The warning's old boundary (trigger >= wall)
// named such a model while the set stayed silent (#483). A wall one token under
// the trigger is fatal on both.
func TestTheWarningAndTheSetAgreeAModelWalledAtItsTriggerIsSafe(t *testing.T) {
	conf, set := hazardWorld(t, "claude-edge=28999 claude-under=28998", `{"availableModels":["claude-edge","claude-under"]}`)
	surfaces := []struct{ name, text string }{
		{"the unsafe warning", unsafeText(DiagIn{Profile: "gw", ProfileConf: conf, Settings: set, PctInEnv: true, EnvPct: "29", Budget: "120000"})},
		{"the hazard set", hazardNames(t, HazardIn{Profile: "gw", Budget: "120000", Sources: []string{set}, PctRaw: "29", Conf: conf, PctInEnv: true})},
	}
	for _, s := range surfaces {
		if strings.Contains(s.text, "claude-edge") {
			t.Errorf("%s names a model walled exactly at its trigger, got %q", s.name, s.text)
		}
		if !strings.Contains(s.text, "claude-under") {
			t.Errorf("%s must name the model walled one token under the trigger, got %q", s.name, s.text)
		}
	}
}

// A zero output pin is unpinned: engineReserve reads 0 as "use the model
// default", and the advisory's header trigger must make that same reserve. The
// inlined copy hazardRows used to carry subtracted nothing for "0", so it sized
// the advisory at a trigger the engine would never use.
func TestHazardSetReadsAZeroOutputPinAsUnpinned(t *testing.T) {
	conf, set := hazardWorld(t, "roomy=1000000 small=50000", `{"availableModels":["roomy","small"]}`)
	read := func(maxOut string) string {
		return hazardNames(t, HazardIn{Profile: "gw", Budget: "120000", Sources: []string{set}, RawOut: maxOut, Conf: conf, PctInEnv: true})
	}
	if zero, unset := read("0"), read(""); zero != unset {
		t.Fatalf("a zero pin must read as unpinned: with \"0\" %q, unset %q", zero, unset)
	}
}

// The engine's env boolean: ECMAScript trim (U+FEFF included, NEL not), then 1/true/yes/on.
func TestEngineBoolReadsLikeTheEngine(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"1", "true", "yes", "on", "TRUE", "On", " on ", "yes ", "\ufeffon", "\ufeff1"} {
		if !EngineBool(v) {
			t.Errorf("%q must read as true", v)
		}
	}
	for _, v := range []string{"off", "no", "false", "0", "2", "onx", "", "\ufeffoff", "\u3080on", "\u0085on"} {
		if EngineBool(v) {
			t.Errorf("%q must read as false", v)
		}
	}
}

// #544: a bracket-bearing id is a whole id; only the trailing marker goes.
func TestBareIDKeepsAnIDsOwnBracketsIssue544(t *testing.T) {
	t.Parallel()
	if got := bareID("vendor[beta][1M]"); got != "vendor[beta]" {
		t.Fatalf("bareID = %q", got)
	}
}
