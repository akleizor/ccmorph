package util

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pkgHintRow matches one row of install.sh's _ccm_pkg_hint table: the manager
// the row probes for and the install command it prints, with $1 unexpanded.
var pkgHintRow = regexp.MustCompile(`command -v (\S+).*then echo "([^"]+)"`)

// FzfInstallStep answers from the machine's PATH, the same table install.sh's
// own fzf hint takes (#387): the first package manager found names its
// command, and where none is, the project page — so the picker's hint and the
// installer name one step per machine, never a command it cannot run (#369).
func TestFzfInstallStep(t *testing.T) {
	stub := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	brew := t.TempDir()
	stub(brew, "brew")
	t.Setenv("PATH", brew)
	if got := FzfInstallStep(); got != "brew install fzf" {
		t.Fatalf("with brew on PATH: %q", got)
	}
	apt := t.TempDir()
	stub(apt, "apt-get")
	t.Setenv("PATH", apt)
	if got := FzfInstallStep(); got != "sudo apt-get install -y fzf" {
		t.Fatalf("with apt-get on PATH: %q", got)
	}
	t.Setenv("PATH", t.TempDir())
	if got := FzfInstallStep(); got != fzfProjectPage {
		t.Fatalf("without a package manager: %q", got)
	}
	// The complete precedence ladder across all six managers in the installer's
	// order: each lower-ranked manager is also on PATH and must lose, and a
	// manager script that would leave a marker when run must never run (#369).
	managers := []struct{ probe, step string }{
		{"brew", "brew install fzf"},
		{"apt-get", "sudo apt-get install -y fzf"},
		{"dnf", "sudo dnf install -y fzf"},
		{"apk", "sudo apk add fzf"},
		{"pacman", "sudo pacman -S fzf"},
		{"zypper", "sudo zypper install -y fzf"},
	}
	markerDir := t.TempDir()
	marker := filepath.Join(markerDir, "ran")
	t.Setenv("CCMORPH_INSTALLSTEP_MARKER", marker)
	for i, want := range managers {
		dir := t.TempDir()
		for _, m := range managers[i:] {
			script := "#!/bin/sh\n: > \"$CCMORPH_INSTALLSTEP_MARKER\"\nexit 42\n"
			if err := os.WriteFile(filepath.Join(dir, m.probe), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", dir)
		if got := FzfInstallStep(); got != want.step {
			t.Fatalf("with %s and lower managers on PATH: got %q, want %q", want.probe, got, want.step)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("with %s on PATH: FzfInstallStep executed a package manager", want.probe)
		} else if !os.IsNotExist(err) {
			t.Fatalf("checking package-manager marker: %v", err)
		}
	}
}

// fzfSteps is install.sh's _ccm_pkg_hint table copied into Go, and nothing
// else pins the two (#452): a manager added or reordered in the installer
// would leave this table naming the wrong command, or a command the machine
// cannot run (#369). So read the shell table itself, in its own probe order,
// and hold fzfSteps to it.
func TestFzfStepsMatchInstallerTable(t *testing.T) {
	t.Parallel()
	installer, err := os.ReadFile("../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	body := string(installer)
	start := strings.Index(body, "_ccm_pkg_hint() {")
	if start < 0 {
		t.Fatal("install.sh has no _ccm_pkg_hint table")
	}
	body = body[start:]
	end := strings.Index(body, "\n}\n")
	if end < 0 {
		t.Fatal("install.sh: _ccm_pkg_hint is not closed")
	}
	body = body[:end]

	type row struct{ probe, step string }
	var want []row
	for _, m := range pkgHintRow.FindAllStringSubmatch(body, -1) {
		want = append(want, row{m[1], strings.ReplaceAll(m[2], "$1", "fzf")})
	}
	if len(want) == 0 {
		t.Fatal("install.sh: _ccm_pkg_hint table parsed empty")
	}
	if len(want) != len(fzfSteps) {
		t.Fatalf("install.sh's _ccm_pkg_hint names %d managers, fzfSteps names %d", len(want), len(fzfSteps))
	}
	for i, w := range want {
		if w.probe != fzfSteps[i].probe || w.step != fzfSteps[i].step {
			t.Errorf("manager %d: install.sh says %q -> %q, fzfSteps says %q -> %q",
				i, w.probe, w.step, fzfSteps[i].probe, fzfSteps[i].step)
		}
	}
}
