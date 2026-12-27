package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

func uninstallAddSharedHistory(t *testing.T, fixture *uninstallFixture) (history, projects, pasteCache string) {
	t.Helper()
	claude := paths.ClaudeHome()
	history = filepath.Join(claude, "history.jsonl")
	projects = filepath.Join(claude, "projects")
	pasteCache = filepath.Join(claude, "paste-cache")
	writeInstallFile(t, history, "{}\n", 0o644)
	writeInstallFile(t, filepath.Join(projects, "-tmp-demo", "session.jsonl"), "{}\n", 0o644)
	writeInstallFile(t, filepath.Join(pasteCache, "blob"), "x\n", 0o644)
	return history, projects, pasteCache
}

func uninstallAddUsage(t *testing.T, fixture *uninstallFixture) string {
	t.Helper()
	usage := filepath.Join(fixture.home, ".local", "state", "ccmorph")
	writeInstallFile(t, filepath.Join(usage, "receipts", "row"), "x\n", 0o644)
	return usage
}

func uninstallQuotedOperands(operands ...string) string {
	quoted := make([]string, len(operands))
	for i, operand := range operands {
		quoted[i] = installShellQuote(operand)
	}
	return strings.Join(quoted, " ")
}

func TestUninstallReportFormatting(t *testing.T) {
	t.Run("default report lines and quoting", func(t *testing.T) {
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(f.config, "home.conf"), "type=sub\n", 0o600)
		usage := uninstallAddUsage(t, f)
		history, projects, pasteCache := uninstallAddSharedHistory(t, f)
		rcPath := filepath.Join(f.home, ".zshrc")
		rcBody := "export BEFORE=1\n# >>> ccmorph >>>\nsource /old/lib/ccmorph.sh\n"
		writeInstallFile(t, rcPath, rcBody, 0o644)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		wantLines := []string{
			"Removed " + filepath.Join(f.bin, "ccmorph") + ".",
			"Kept, because they are yours:",
			"  " + f.config + "  (2 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)",
			"  " + history + ", " + projects + ", " + pasteCache + "  (shared session history, shared with claude)",
			"  " + usage + "  (usage receipts)",
			"To remove those too:",
			"  rm -rf " + uninstallQuotedOperands(f.config, usage, history, projects, pasteCache),
			"Plugins installed from a profile live in " + filepath.Join(f.home, ".claude", "plugins") + " and keep working in claude.",
			"Open a new shell to finish.",
		}
		for _, want := range wantLines {
			uninstallRequireLine(t, out, want)
		}
		uninstallRejectContains(t, out, "macOS keychains")
		uninstallRejectContains(t, out, "security delete-generic-password")
		uninstallRejectContains(t, out, "legacy ccmorph block")
		if readInstallFile(t, rcPath) != rcBody {
			t.Fatalf(".zshrc was edited")
		}
	})

	t.Run("shell quoting escapes spaces and single quotes", func(t *testing.T) {
		f := newUninstallFixture(t)
		state := filepath.Join(f.base, "state dir o'brien")
		writeInstallFile(t, filepath.Join(state, "work.conf"), "type=sub\n", 0o600)
		t.Setenv("CCMORPH_STATE_DIR", state)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		wantQuoted := "'" + strings.ReplaceAll(state, "'", `'\''`) + "'"
		uninstallRequireLine(t, out, "To remove those too:")
		uninstallRequireLine(t, out, "  rm -rf "+wantQuoted)
		uninstallRequireLine(t, out, "  "+state+"  (1 profiles, their credentials and session history)")
	})

	t.Run("Darwin keychain commands include the login keychain", func(t *testing.T) {
		f := newUninstallFixture(t)
		kcPrefix := "key" + "chain:"
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "api_key="+kcPrefix+"login.fixture.team.api_key\ntoken="+kcPrefix+"work.token\n", 0o600)
		writeInstallFile(t, filepath.Join(f.config, "plain.conf"), "token=plain\n", 0o600)
		stubDir := filepath.Join(f.base, "stub-bin")
		security := filepath.Join(stubDir, "security")
		writeInstallFile(t, security, "#!/bin/sh\n[ \"$1\" = login-keychain ] || exit 1\nprintf '    \"/fixture/login with spaces.keychain-db\"\\n'\n", 0o755)
		t.Setenv("PATH", stubDir+":/usr/bin:/bin")

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Darwin")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "  macOS keychains  (2 ccmorph item(s))")
		uninstallRequireLine(t, out, "To remove those too:")
		uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a login.fixture.team.api_key '/fixture/login with spaces.keychain-db'")
		uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a work.token")
		uninstallRejectContains(t, out, "plain")
	})

	t.Run("Darwin login reference falls back to Keychain Access when lookup fails", func(t *testing.T) {
		f := newUninstallFixture(t)
		kcPrefix := "key" + "chain:"
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "api_key="+kcPrefix+"login.fixture.team.api_key\n", 0o600)
		t.Setenv("PATH", filepath.Join(f.base, "empty-bin"))

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Darwin")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "  In Keychain Access, remove service ccmorph, account login.fixture.team.api_key, from the login keychain.")
		uninstallRejectContains(t, out, "security delete-generic-password")
	})

	t.Run("Linux ignores keychain references", func(t *testing.T) {
		f := newUninstallFixture(t)
		kcPrefix := "key" + "chain:"
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "api_key="+kcPrefix+"work.api_key\n", 0o600)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "To remove those too:")
		uninstallRejectContains(t, out, "macOS keychains")
		uninstallRejectContains(t, out, "security delete-generic-password")
		uninstallRejectContains(t, out, "Keychain Access")
	})

	t.Run("Darwin with no references exits cleanly without keychain lines", func(t *testing.T) {
		f := newUninstallFixture(t)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		t.Setenv("PATH", filepath.Join(f.base, "empty-bin"))

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Darwin")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "Open a new shell to finish.")
		uninstallRejectContains(t, out, "macOS keychains")
		uninstallRejectContains(t, out, "security delete-generic-password")
		uninstallRejectContains(t, out, "Keychain Access")
	})
}

func TestUninstallGuardSeamFiltersCandidates(t *testing.T) {
	setup := func(t *testing.T) *uninstallFixture {
		t.Helper()
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		uninstallAddUsage(t, f)
		uninstallAddSharedHistory(t, f)
		return f
	}

	t.Run("no filter keeps discovered candidates", func(t *testing.T) {
		f := setup(t)
		var out, errOut bytes.Buffer
		code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, nil)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q\n%s", code, errOut.String(), out.String())
		}
		usage := filepath.Join(f.home, ".local", "state", "ccmorph")
		history := filepath.Join(paths.ClaudeHome(), "history.jsonl")
		uninstallRequireContains(t, out.String(), "  rm -rf "+f.config+" "+usage+" "+history)
	})

	t.Run("filter can rewrite retained candidates and notes", func(t *testing.T) {
		f := setup(t)
		seen := false
		filter := func(plan *uninstallPlan) {
			seen = plan.Named == f.config && len(plan.Rm) > 0
			plan.Rm = []string{"/guard/kept"}
			plan.Links = append(plan.Links, "guard note about /guard/kept")
			plan.Unread = append(plan.Unread, "/guard/unread")
		}
		var out, errOut bytes.Buffer
		code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, filter)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q\n%s", code, errOut.String(), out.String())
		}
		if !seen {
			t.Fatalf("filter did not receive discovered plan fields")
		}
		uninstallRequireLine(t, out.String(), "  rm -rf /guard/kept")
		uninstallRequireLine(t, out.String(), "guard note about /guard/kept")
		if strings.Contains(out.String(), "  rm -rf "+f.config) {
			t.Fatalf("filtered rm candidate still printed:\n%s", out.String())
		}
	})
}
