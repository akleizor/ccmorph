package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FzfInstallStep answers from the machine's PATH, the same table the
// installer's fzf hint uses (#387): the first package manager found names its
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

// fzfSteps is the installer's package-manager hint table, owned solely by Go
// (#452): the shell copy is gone, so pin the exact ordered probes and commands
// here and assert install.sh carries no second table that
// could drift from this one (#369).
func TestFzfStepsOwnTheInstallerTable(t *testing.T) {
	t.Parallel()
	want := []struct{ probe, step string }{
		{"brew", "brew install fzf"},
		{"apt-get", "sudo apt-get install -y fzf"},
		{"dnf", "sudo dnf install -y fzf"},
		{"apk", "sudo apk add fzf"},
		{"pacman", "sudo pacman -S fzf"},
		{"zypper", "sudo zypper install -y fzf"},
	}
	if len(fzfSteps) != len(want) {
		t.Fatalf("fzfSteps names %d managers, want %d", len(fzfSteps), len(want))
	}
	for i, w := range want {
		if fzfSteps[i].probe != w.probe || fzfSteps[i].step != w.step {
			t.Errorf("manager %d: fzfSteps says %q -> %q, want %q -> %q",
				i, fzfSteps[i].probe, fzfSteps[i].step, w.probe, w.step)
		}
	}
	installer, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(installer)
	for _, forbidden := range []string{
		"_ccm_pkg_hint", "brew install", "sudo apt-get install",
		"sudo dnf install", "sudo apk add", "sudo pacman -S", "sudo zypper install",
	} {
		if strings.Contains(text, forbidden) {
			t.Errorf("install.sh still carries the shell package-hint table (%q)", forbidden)
		}
	}
}
