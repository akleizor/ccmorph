package ops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// pickerLockFixture is profile gw's home under a fresh profiles dir, with a
// .claude.json and a settings layer the picker has a change to make in: the
// .claude.json still holds the row an older launch projected there for glm-5,
// beside one Claude Code wrote from its own bootstrap.
func pickerLockFixture(t *testing.T) (in PickerIn, profiles, state, layer string) {
	t.Helper()
	root := t.TempDir()
	profiles = filepath.Join(root, "profiles")
	home := filepath.Join(profiles, "gw")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "gw")), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(root, "gw.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\nbase_url=http://gw.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state = filepath.Join(home, ".claude.json")
	if err := os.WriteFile(state, []byte(pickerLockState), 0o600); err != nil {
		t.Fatal(err)
	}
	layer = filepath.Join(home, "settings.profile.json")
	if err := os.WriteFile(layer, []byte(`{"effortLevel":"high"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	in = PickerIn{Home: home, Conf: conf, Tag: "Gateway", Profile: "gw", Layer: layer,
		ModelsJSON: `{"data":[{"id":"glm-5"}]}`}
	return in, profiles, state, layer
}

const pickerLockState = `{"numStartups":3,"additionalModelOptionsCache":[` +
	`{"value":"glm-5","label":"glm-5","description":"Gateway"},` +
	`{"value":"claude-fable-5-2[1m]","label":"Fable","description":"bootstrap"}]}`

// assertPickerLanded checks the rows reached the layer's modelPicker and the
// older launch's duplicate left .claude.json, while Claude Code's own row stayed.
func assertPickerLanded(t *testing.T, state, layer string) {
	t.Helper()
	if got := mustRead(t, layer); !strings.Contains(got, `"modelPicker"`) || !strings.Contains(got, "glm-5") {
		t.Fatalf("%s: the picker's rows did not land: %s", layer, got)
	}
	if got := mustRead(t, state); strings.Contains(got, "glm-5") || !strings.Contains(got, "claude-fable-5-2[1m]") {
		t.Fatalf("%s: only the duplicate row may leave: %s", state, got)
	}
}

func takeLive(t *testing.T, profiles, name string, how int) bool {
	t.Helper()
	f, err := os.OpenFile(paths.LiveLockPath(profiles, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB) == nil
}

func TestProjectPickerKeepsAWriteMadeBetweenItsReadAndItsRename(t *testing.T) {
	in, profiles, state, layer := pickerLockFixture(t)
	otherWriter := func(path string) bool {
		f, err := os.OpenFile(paths.LiveLockPath(profiles, "gw"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return false
		}
		defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		doc, err := loadObj(path, ordjson.New())
		if err != nil {
			t.Fatal(err)
		}
		doc.Set("otherWriter", true)
		if err := atomicJSON(path, doc); err != nil {
			t.Fatal(err)
		}
		return true
	}
	old := store.ProfileJSONRead
	t.Cleanup(func() { store.ProfileJSONRead = old })
	var seen, pending []string
	store.ProfileJSONRead = func(path string) {
		seen = append(seen, path)
		if !otherWriter(path) {
			pending = append(pending, path)
		}
	}
	var errw bytes.Buffer
	if got := ProjectPicker(in, &errw); got != PickerDone {
		t.Fatalf("picker %d: %s", got, errw.String())
	}
	if len(seen) != 2 || seen[0] != state || seen[1] != layer {
		t.Fatalf("the picker must rewrite .claude.json, then the layer, each through the locked rewrite: %v", seen)
	}
	for _, p := range pending {
		if !otherWriter(p) {
			t.Fatal("the live lock outlived the picker")
		}
	}
	for path, kept := range map[string]string{state: "numStartups", layer: "effortLevel"} {
		doc, err := loadObj(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := doc.Get(kept); !ok {
			t.Fatalf("%s lost %s", path, kept)
		}
		if v, _ := doc.Get("otherWriter"); v != true {
			t.Fatalf("%s: the write made between the picker's read and its rename was lost: %s", path, mustRead(t, path))
		}
	}
	assertPickerLanded(t, state, layer)
}

func TestProjectPickerHoldsTheLiveLockAloneWhileItRewrites(t *testing.T) {
	in, profiles, _, _ := pickerLockFixture(t)
	old := store.ProfileJSONRead
	t.Cleanup(func() { store.ProfileJSONRead = old })
	calls := 0
	store.ProfileJSONRead = func(path string) {
		calls++
		if takeLive(t, profiles, "gw", syscall.LOCK_SH) {
			t.Errorf("%s: the live lock could be taken shared under the rewrite", path)
		}
		if takeLive(t, profiles, "gw", syscall.LOCK_EX) {
			t.Errorf("%s: the live lock could be taken exclusively under the rewrite", path)
		}
	}
	var errw bytes.Buffer
	if got := ProjectPicker(in, &errw); got != PickerDone {
		t.Fatalf("picker %d: %s", got, errw.String())
	}
	if calls != 2 {
		t.Fatalf("the locked rewrite ran %d times, want 2", calls)
	}
	if !takeLive(t, profiles, "gw", syscall.LOCK_EX) {
		t.Fatal("the live lock outlived the picker")
	}
}

// An open session holds the live lock shared for its whole life, so a profile
// that is never idle would never get its rows (#1113). Under a session the
// picker still writes the keys it owns into the layer and the settings.json the
// session reads, keeps every other key, and leaves .claude.json, which Claude
// Code writes as a whole, alone.
func TestProjectPickerUnderALiveSessionStillWritesItsOwnKeys(t *testing.T) {
	in, profiles, state, layer := pickerLockFixture(t)
	settings := filepath.Join(filepath.Dir(layer), "settings.json")
	if err := os.WriteFile(settings, []byte(`{"effortLevel":"high","theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(paths.LiveLockPath(profiles, "gw"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	restore := setLockWait(0)
	defer restore()
	var errw bytes.Buffer
	if got := ProjectPicker(in, &errw); got != PickerDone || errw.Len() != 0 {
		t.Fatalf("picker %d (%s): an open session must not stop the launch", got, errw.String())
	}
	if got := mustRead(t, state); got != pickerLockState {
		t.Fatalf(".claude.json was rewritten under the session: %s", got)
	}
	for path, kept := range map[string]string{layer: "effortLevel", settings: "theme"} {
		doc, err := loadObj(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := doc.Get(kept); !ok {
			t.Fatalf("%s lost %s: %s", path, kept, mustRead(t, path))
		}
		if got := pickerModels(doc); len(got) != 1 || got[0] != "glm-5" {
			t.Fatalf("%s: the rows did not land under an open session: %s", path, mustRead(t, path))
		}
	}
}

// A session's own write that lands between the picker's read and its rename
// is never replaced: the pass reads the file again and keeps that write.
func TestRewriteWhileOpenKeepsAWriteMadeBetweenItsReadAndItsRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"model":"a"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := store.ProfileJSONRead
	t.Cleanup(func() { store.ProfileJSONRead = old })
	reads := 0
	store.ProfileJSONRead = func(string) {
		reads++
		if reads == 1 {
			if err := os.WriteFile(path, []byte(`{"model":"b","theme":"dark"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.RewriteWhileOpen(path, func(doc *ordjson.Obj) bool { doc.Set("modelPicker", "rows"); return true }); err != nil {
		t.Fatal(err)
	}
	if err := store.RewriteWhileOpen(filepath.Join(t.TempDir(), "absent.json"), func(*ordjson.Obj) bool { return true }); err != nil {
		t.Fatalf("a file not there yet is nothing to edit, not a failure: %v", err)
	}
	if reads != 2 {
		t.Fatalf("the pass read the file %d times; a write under it must start it again", reads)
	}
	if got := mustRead(t, path); !strings.Contains(got, `"model": "b"`) || !strings.Contains(got, "dark") ||
		!strings.Contains(got, "rows") {
		t.Fatalf("the session's write or the picker's edit was lost: %s", got)
	}
}

func TestProjectPickerInALaunchKeepsTheLaunchsSharedLock(t *testing.T) {
	t.Parallel()
	in, profiles, _, _ := pickerLockFixture(t)
	if f, err := store.HoldLive(profiles, "gw", nil); f == nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.ReleaseLive(profiles, "gw") })
	var errw bytes.Buffer
	if got := ProjectPicker(in, &errw); got != PickerDone {
		t.Fatalf("picker %d: %s", got, errw.String())
	}
	if takeLive(t, profiles, "gw", syscall.LOCK_EX) {
		t.Fatal("the launch lost its shared live lock to the picker's rewrite")
	}
	if !takeLive(t, profiles, "gw", syscall.LOCK_SH) {
		t.Fatal("the picker's rewrite left the live lock exclusive")
	}
}
