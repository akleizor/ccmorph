package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

type uninstallFixture struct {
	base, home, config, bin string
}

func newUninstallFixture(t *testing.T) *uninstallFixture {
	t.Helper()
	base := t.TempDir()
	f := &uninstallFixture{
		base: base, home: filepath.Join(base, "home"),
		config: filepath.Join(base, "home", ".config", "ccmorph"),
		bin:    filepath.Join(base, "home", ".local", "bin"),
	}
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("CCMORPH_LIB_DIR", "")
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("FPATH", "")
	t.Setenv("PATH", "/usr/bin:/bin")
	return f
}

func (f *uninstallFixture) addCore(t *testing.T) {
	t.Helper()
	writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
}

func uninstallRunMain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Main(args, "0.0.0-test", strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func uninstallRun(t *testing.T, args ...string) string {
	t.Helper()
	code, out, errOut := uninstallRunMain(t, args...)
	if code != 0 || errOut != "" {
		t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
	}
	return out
}

func uninstallRequireLine(t *testing.T, output, want string) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if line == want {
			return
		}
	}
	t.Fatalf("output missing exact line %q:\n%s", want, output)
}

func uninstallRequireContains(t *testing.T, output, want string) {
	t.Helper()
	if !strings.Contains(output, want) {
		t.Fatalf("output missing %q:\n%s", want, output)
	}
}

func uninstallRejectContains(t *testing.T, output, unwanted string) {
	t.Helper()
	if strings.Contains(output, unwanted) {
		t.Fatalf("output unexpectedly contains %q:\n%s", unwanted, output)
	}
}

func uninstallQuotedOperands(operands ...string) string {
	quoted := make([]string, len(operands))
	for i, operand := range operands {
		quoted[i] = paths.ShellQuotePath(operand)
	}
	return strings.Join(quoted, " ")
}

func uninstallAddUsage(t *testing.T, f *uninstallFixture) string {
	t.Helper()
	usage := filepath.Join(f.home, ".local", "state", "ccmorph")
	writeInstallFile(t, filepath.Join(usage, "receipts", "row"), "x\n", 0o644)
	return usage
}

func uninstallAddSharedHistory(t *testing.T) (history, projects, pasteCache string) {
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

func uninstallPluginFixture(t *testing.T, profilePlugin string) (known, claudePlugin string) {
	t.Helper()
	claudePlugin = filepath.Join(paths.ClaudeHome(), "plugins", "marketplaces", "example")
	writeInstallFile(t, filepath.Join(claudePlugin, "marker"), "x\n", 0o644)
	known = filepath.Join(paths.ClaudeHome(), "plugins", "known_marketplaces.json")
	writeInstallFile(t, known, fmt.Sprintf(`{"example": {"installLocation": %q}}`+"\n", profilePlugin), 0o644)
	return known, claudePlugin
}

func uninstallRequirePluginRepaired(t *testing.T, known, claudePlugin, profilePlugin string) {
	t.Helper()
	got := readInstallFile(t, known)
	if !strings.Contains(got, fmt.Sprintf("%q", claudePlugin)) || strings.Contains(got, profilePlugin) {
		t.Fatalf("plugin index not repaired: %s", got)
	}
}

func TestUninstallRemovesCommandAndKeepsUserData(t *testing.T) {
	t.Run("removes command and record, preserves user data, repairs plugins", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		writeInstallFile(t, filepath.Join(f.config, "bin", "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
		writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), f.config+"/lib\n", 0o644)
		writeInstallFile(t, filepath.Join(f.bin, "ccrelay"), "mine\n", 0o755)
		if err := os.Symlink(filepath.Join(f.config, "bin", "ccmorph"), filepath.Join(f.bin, "ccmorph")); err != nil {
			t.Fatalf("symlink command: %v", err)
		}
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "api_key=secret\n", 0o600)
		writeInstallFile(t, filepath.Join(f.config, "home.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(f.config, "local.sh"), "export LOCAL=1\n", 0o644)
		profilePlugin := filepath.Join(f.config, "profiles", "work", "plugins", "marketplaces", "example")
		writeInstallFile(t, filepath.Join(profilePlugin, "marker"), "x\n", 0o644)
		known, claudePlugin := uninstallPluginFixture(t, profilePlugin)
		session := filepath.Join(paths.ClaudeHome(), "projects", "-tmp-demo", "session.jsonl")
		writeInstallFile(t, session, "{\"type\":\"user\"}\n", 0o644)

		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, "Removed "+filepath.Join(f.bin, "ccmorph")+".")
		uninstallRequireLine(t, out, "  "+f.config+"  (2 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)")
		assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
		assertNoFile(t, filepath.Join(f.bin, ".ccmorph-libdir"))
		if readInstallFile(t, filepath.Join(f.bin, "ccrelay")) != "mine\n" {
			t.Fatalf("neighbour ccrelay was touched")
		}
		if readInstallFile(t, filepath.Join(f.config, "work.conf")) != "api_key=secret\n" ||
			readInstallFile(t, filepath.Join(f.config, "local.sh")) != "export LOCAL=1\n" ||
			readInstallFile(t, session) != "{\"type\":\"user\"}\n" {
			t.Fatalf("user data was touched")
		}
		uninstallRequirePluginRepaired(t, known, claudePlugin, profilePlugin)
	})

	for _, tc := range []struct {
		name, profile string
		setup         func(t *testing.T, f *uninstallFixture) string
	}{
		{"command symlink", "prior.conf", func(t *testing.T, f *uninstallFixture) string {
			recorded := filepath.Join(f.base, "recorded", "ccmorph")
			writeInstallFile(t, filepath.Join(recorded, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
			writeInstallFile(t, filepath.Join(recorded, "prior.conf"), "type=sub\n", 0o600)
			writeInstallFile(t, filepath.Join(recorded, "bin", "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
			if err := os.MkdirAll(f.bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(recorded, "bin", "ccmorph"), filepath.Join(f.bin, "ccmorph")); err != nil {
				t.Fatal(err)
			}
			return recorded
		}},
		{"legacy libdir record", "work.conf", func(t *testing.T, f *uninstallFixture) string {
			recorded := filepath.Join(f.base, "recorded", "ccmorph")
			writeInstallFile(t, filepath.Join(recorded, "work.conf"), "type=sub\n", 0o600)
			writeInstallFile(t, filepath.Join(recorded, "libexec", "marker"), "x\n", 0o755)
			writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), recorded+"/lib\n", 0o644)
			return recorded
		}},
	} {
		t.Run("resolves config root through "+tc.name, func(t *testing.T) {
			f := newUninstallFixture(t)
			xdg := filepath.Join(f.base, "xdg")
			t.Setenv("XDG_CONFIG_HOME", xdg)
			envConfig := filepath.Join(xdg, "ccmorph")
			recorded := tc.setup(t, f)
			profilePlugin := filepath.Join(recorded, "profiles", "prior", "plugins", "marketplaces", "example")
			writeInstallFile(t, filepath.Join(profilePlugin, "marker"), "x\n", 0o644)
			known, claudePlugin := uninstallPluginFixture(t, profilePlugin)

			out := uninstallRun(t, "--uninstall", "--os", "Linux")
			uninstallRequireLine(t, out, "  "+recorded+"  (the installed code, and 1 profile(s), their credentials and session history, from before the state root was redirected)")
			uninstallRequireLine(t, out, "  "+envConfig+"  (0 profiles, their credentials and session history)")
			uninstallRequireLine(t, out, "  rm -rf "+envConfig+" "+recorded)
			assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
			if readInstallFile(t, filepath.Join(recorded, tc.profile)) != "type=sub\n" {
				t.Fatalf("recorded profile was touched")
			}
			if tc.name == "command symlink" {
				uninstallRequirePluginRepaired(t, known, claudePlugin, profilePlugin)
			}
		})
	}
}

func TestUninstallRetainedInventory(t *testing.T) {
	f := newUninstallFixture(t)
	state := filepath.Join(f.base, "state root")
	t.Setenv("CCMORPH_STATE_DIR", state)
	f.addCore(t)
	kcPrefix := "key" + "chain:"
	writeInstallFile(t, filepath.Join(state, "a.conf"), "type=apikey\napi_key="+kcPrefix+"work.api_key\ntoken="+kcPrefix+"team.token\n", 0o600)
	writeInstallFile(t, filepath.Join(state, "b.conf"), "type=token\ntoken="+kcPrefix+"\n", 0o600)
	writeInstallFile(t, filepath.Join(f.config, "prior.conf"), "token="+kcPrefix+"prior.token\n", 0o600)
	writeInstallFile(t, filepath.Join(state, "local.sh"), "export STATE_LOCAL=1\n", 0o644)
	writeInstallFile(t, filepath.Join(f.config, "local.sh"), "export CODE_LOCAL=1\n", 0o644)
	rcPath := filepath.Join(f.home, ".zshrc")
	rcBody := "export BEFORE=1\n# >>> ccmorph >>>\nsource /old/lib/ccmorph.sh\n"
	writeInstallFile(t, rcPath, rcBody, 0o644)

	ctx, err := resolveUninstallContext(installArgs{osName: "Darwin"})
	if err != nil {
		t.Fatalf("resolveUninstallContext: %v", err)
	}
	plan := discoverUninstall(ctx)
	if plan.Profiles != 2 || len(plan.ProfileConfs) != 2 || plan.PriorProfiles != 1 || len(plan.PriorProfileConfs) != 1 {
		t.Fatalf("profiles = %d/%d prior %d/%d", plan.Profiles, len(plan.ProfileConfs), plan.PriorProfiles, len(plan.PriorProfileConfs))
	}
	wantKeychain := []string{"work.api_key", "team.token", "prior.token"}
	if strings.Join(plan.preserve.CredentialRefs, ",") != strings.Join(wantKeychain, ",") {
		t.Fatalf("credential refs = %v, want %v", plan.preserve.CredentialRefs, wantKeychain)
	}

	out := uninstallRun(t, "--uninstall", "--os", "Darwin")
	uninstallRequireLine(t, out, "  "+state+"  (2 profiles, their credentials and session history)")
	uninstallRequireLine(t, out, "  "+f.config+"  (the installed code, and 1 profile(s), their credentials and session history, from before the state root was redirected)")
	for _, ref := range wantKeychain {
		uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a "+ref)
	}
	uninstallRejectContains(t, out, "legacy ccmorph block")
	if readInstallFile(t, rcPath) != rcBody ||
		readInstallFile(t, filepath.Join(state, "local.sh")) != "export STATE_LOCAL=1\n" ||
		readInstallFile(t, filepath.Join(f.config, "local.sh")) != "export CODE_LOCAL=1\n" {
		t.Fatalf("user files were touched")
	}
}

func TestUninstallReportFormatting(t *testing.T) {
	t.Run("default report lines and quoting", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(f.config, "home.conf"), "type=sub\n", 0o600)
		usage := uninstallAddUsage(t, f)
		history, projects, pasteCache := uninstallAddSharedHistory(t)
		rcPath := filepath.Join(f.home, ".zshrc")
		rcBody := "export BEFORE=1\n# >>> ccmorph >>>\nsource /old/lib/ccmorph.sh\n"
		writeInstallFile(t, rcPath, rcBody, 0o644)

		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		for _, want := range []string{
			"Removed " + filepath.Join(f.bin, "ccmorph") + ".",
			"Kept, because they are yours:",
			"  " + f.config + "  (2 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)",
			"  " + history + ", " + projects + ", " + pasteCache + "  (shared session history, shared with claude)",
			"  " + usage + "  (usage receipts)",
			"To remove those too:",
			"  rm -rf " + uninstallQuotedOperands(f.config, usage, history, projects, pasteCache),
			"Plugins installed from a profile live in " + filepath.Join(f.home, ".claude", "plugins") + " and keep working in claude.",
			"Open a new shell to finish.",
		} {
			uninstallRequireLine(t, out, want)
		}
		for _, unwanted := range []string{"macOS keychains", "security delete-generic-password", "legacy ccmorph block"} {
			uninstallRejectContains(t, out, unwanted)
		}
		if readInstallFile(t, rcPath) != rcBody {
			t.Fatalf(".zshrc was edited")
		}
	})

	t.Run("shell quoting escapes spaces and single quotes", func(t *testing.T) {
		f := newUninstallFixture(t)
		state := filepath.Join(f.base, "state dir o'brien")
		writeInstallFile(t, filepath.Join(state, "work.conf"), "type=sub\n", 0o600)
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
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
		writeInstallFile(t, filepath.Join(stubDir, "security"), "#!/bin/sh\n[ \"$1\" = login-keychain ] || exit 1\nprintf '    \"/fixture/login with spaces.keychain-db\"\\n'\n", 0o755)
		t.Setenv("PATH", stubDir+":/usr/bin:/bin")
		out := uninstallRun(t, "--uninstall", "--os", "Darwin")
		uninstallRequireLine(t, out, "  macOS keychains  (2 ccmorph item(s))")
		uninstallRequireLine(t, out, "To remove those too:")
		uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a login.fixture.team.api_key '/fixture/login with spaces.keychain-db'")
		uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a work.token")
		uninstallRejectContains(t, out, "plain")
	})

	t.Run("Darwin login reference falls back to Keychain Access and Linux ignores keychains", func(t *testing.T) {
		for _, tc := range []struct {
			osName, path string
			want         []string
			unwanted     []string
		}{
			{"Darwin", filepath.Join(t.TempDir(), "empty-bin"), []string{
				"  In Keychain Access, remove service ccmorph, account login.fixture.team.api_key, from the login keychain.",
			}, []string{"security delete-generic-password"}},
			{"Linux", "/usr/bin:/bin", []string{"To remove those too:"}, []string{"macOS keychains", "security delete-generic-password", "Keychain Access"}},
		} {
			f := newUninstallFixture(t)
			kcPrefix := "key" + "chain:"
			writeInstallFile(t, filepath.Join(f.config, "work.conf"), "api_key="+kcPrefix+"login.fixture.team.api_key\n", 0o600)
			t.Setenv("PATH", tc.path)
			out := uninstallRun(t, "--uninstall", "--os", tc.osName)
			for _, want := range tc.want {
				uninstallRequireLine(t, out, want)
			}
			for _, unwanted := range tc.unwanted {
				uninstallRejectContains(t, out, unwanted)
			}
		}
	})

	t.Run("Darwin with no references exits cleanly without keychain lines", func(t *testing.T) {
		f := newUninstallFixture(t)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		t.Setenv("PATH", filepath.Join(f.base, "empty-bin"))
		out := uninstallRun(t, "--uninstall", "--os", "Darwin")
		uninstallRequireLine(t, out, "Open a new shell to finish.")
		for _, unwanted := range []string{"macOS keychains", "security delete-generic-password", "Keychain Access"} {
			uninstallRejectContains(t, out, unwanted)
		}
	})
}

func TestUninstallSymlinkTargetsAndUncertainty(t *testing.T) {
	t.Run("live chain names target and stays note", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		target := filepath.Join(f.base, "elsewhere", "data")
		writeInstallFile(t, filepath.Join(target, "team.conf"), "type=sub\n", 0o600)
		hop, link := filepath.Join(f.base, "hop"), filepath.Join(f.base, "state-link")
		if err := os.Symlink(target, hop); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(hop, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CCMORPH_STATE_DIR", link)
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, "  "+real+"  (1 profiles, their credentials and session history)")
		uninstallRequireLine(t, out, link+" is a symlink to "+real+" and stays: it is yours to remove.")
		uninstallRequireLine(t, out, "  rm -rf "+real+" "+f.config)
		if strings.Contains(out, "  rm -rf "+link) || readInstallFile(t, filepath.Join(target, "team.conf")) != "type=sub\n" {
			t.Fatalf("rm named the link or target data was touched:\n%s", out)
		}
	})

	t.Run("dangling link keeps normalized spelling without trailing slash", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		want := filepath.Join(f.base, "unmounted", "state")
		link := filepath.Join(f.base, "state-link")
		if err := os.Symlink(want, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CCMORPH_STATE_DIR", link+"/")
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, link+" is a symlink to "+want+", which does not exist now: nothing there is counted above, and the rm removes only the link.")
		uninstallRequireLine(t, out, "  rm -rf "+link+" "+f.config)
		if strings.Contains(out, "  rm -rf "+link+"/") {
			t.Fatalf("rm line kept a trailing slash:\n%s", out)
		}
		ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
		if err != nil {
			t.Fatal(err)
		}
		collector := &uninstallCollector{ctx: ctx}
		if got := collector.unlinked(link + "/"); got != link || len(collector.links) != 1 || !strings.Contains(collector.links[0], link+" is a symlink to "+want) {
			t.Fatalf("unlinked(link+/) = %q, notes = %q", got, collector.links)
		}
	})

	t.Run("unreadable target is named unread and not counted", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		locked := filepath.Join(f.base, "locked")
		data := filepath.Join(locked, "state")
		writeInstallFile(t, filepath.Join(data, "profiles", "team", "marker"), "x\n", 0o644)
		writeInstallFile(t, filepath.Join(data, "team.conf"), "type=sub\n", 0o600)
		link := filepath.Join(f.base, "state-link")
		if err := os.Symlink(data, link); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if installCanExecute(locked) {
			t.Skip("this user reads through mode 000")
		}
		t.Setenv("CCMORPH_STATE_DIR", link)
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, link+" is a symlink to "+data+", which could not be reached (EACCES): nothing in it could be read or counted above, and the rm names it unread; the link stays: it is yours to remove.")
		uninstallRequireLine(t, out, "  "+data+"  (not read, so its profiles, credentials and session history are not counted)")
		uninstallRequireLine(t, out, "  rm -rf "+data+" "+f.config)
		uninstallRejectContains(t, out, "0 profiles")
		if strings.Contains(out, "  rm -rf "+link+" ") {
			t.Fatalf("rm line names the unread link:\n%s", out)
		}
	})

	t.Run("dangling usage link and moved shared history", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.addCore(t)
		usage := filepath.Join(f.home, ".local", "state", "ccmorph")
		usageWant := filepath.Join(f.base, "unmounted", "usage")
		if err := os.MkdirAll(filepath.Dir(usage), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(usageWant, usage); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(f.base, "moved-store", "projects")
		writeInstallFile(t, filepath.Join(moved, "session.jsonl"), "{}\n", 0o644)
		historyLink := filepath.Join(paths.ClaudeHome(), "projects")
		if err := os.MkdirAll(paths.ClaudeHome(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, historyLink); err != nil {
			t.Fatal(err)
		}
		realMoved, err := filepath.EvalSymlinks(moved)
		if err != nil {
			t.Fatal(err)
		}
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, "  "+usage+"  (usage receipts)")
		uninstallRequireLine(t, out, usage+" is a symlink to "+usageWant+", which does not exist now: nothing there is counted above, and the rm removes only the link.")
		uninstallRequireLine(t, out, "  "+realMoved+"  (shared session history, shared with claude)")
		uninstallRequireLine(t, out, historyLink+" is a symlink to "+realMoved+" and stays: it is yours to remove.")
		uninstallRequireLine(t, out, "  rm -rf "+f.config+" "+usage+" "+realMoved)
		if readInstallFile(t, filepath.Join(moved, "session.jsonl")) != "{}\n" {
			t.Fatalf("moved history was touched")
		}
	})

	t.Run("shared history link into the layer is never vouchsafed", func(t *testing.T) {
		f := newUninstallFixture(t)
		claude := paths.ClaudeHome()
		writeInstallFile(t, filepath.Join(claude, "settings.json"), "{}\n", 0o644)
		historyLink := filepath.Join(claude, "projects")
		if err := os.Symlink(".", historyLink); err != nil {
			t.Fatal(err)
		}
		realClaude, err := filepath.EvalSymlinks(claude)
		if err != nil {
			t.Fatal(err)
		}
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, historyLink+" is a symlink to "+realClaude+", which this report cannot vouch for as session history: the rm removes only the link; "+realClaude+" stays: it is yours to check.")
		if strings.Contains(out, "  rm -rf "+realClaude) {
			t.Fatalf("rm line names ~/.claude through a self-link:\n%s", out)
		}
		uninstallRequireContains(t, out, "  rm -rf "+f.config+" "+historyLink)
		if readInstallFile(t, filepath.Join(claude, "settings.json")) != "{}\n" {
			t.Fatalf("native settings were touched")
		}
	})
}

func TestInstallMainUninstallRouting(t *testing.T) {
	t.Run("--uninstall runs without a source root", func(t *testing.T) {
		f := newUninstallFixture(t)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(f.bin, "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
		out := uninstallRun(t, "--uninstall", "--os", "Linux")
		uninstallRequireLine(t, out, "Removed "+filepath.Join(f.bin, "ccmorph")+".")
		uninstallRequireContains(t, out, "  "+f.config+"  (1 profiles, their credentials and session history)")
		assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
		if readInstallFile(t, filepath.Join(f.config, "work.conf")) != "type=sub\n" {
			t.Fatalf("profile was touched")
		}
	})

	t.Run("parse accepts --uninstall", func(t *testing.T) {
		got, err := parseInstallArgs([]string{"--uninstall", "--os", "Darwin"})
		if err != nil || !got.uninstall || got.osName != "Darwin" || got.arch != runtime.GOARCH {
			t.Fatalf("parsed args = %#v, err = %v", got, err)
		}
		plain, err := parseInstallArgs(nil)
		if err != nil || plain.uninstall {
			t.Fatalf("default parse = %#v, err = %v", plain, err)
		}
	})

	t.Run("bad arguments still exit 2 before touching the command", func(t *testing.T) {
		f := newUninstallFixture(t)
		command := filepath.Join(f.bin, "ccmorph")
		writeInstallFile(t, command, "#!/bin/sh\nexit 0\n", 0o755)
		for _, args := range [][]string{{"--uninstall", "--bogus"}, {"--uninstall", "positional"}} {
			code, out, errOut := uninstallRunMain(t, args...)
			if code != 2 || out != "" || !strings.HasPrefix(errOut, "ccmorph install: ") {
				t.Fatalf("Main(%v) = %d, out %q, err %q", args, code, out, errOut)
			}
		}
		if readInstallFile(t, command) != "#!/bin/sh\nexit 0\n" {
			t.Fatalf("command was touched on a bad argument")
		}
	})

	t.Run("Windows refusal applies to uninstall", func(t *testing.T) {
		f := newUninstallFixture(t)
		command := filepath.Join(f.bin, "ccmorph")
		writeInstallFile(t, command, "#!/bin/sh\nexit 0\n", 0o755)
		const want = "ccmorph runs on macOS and Linux, including WSL. On Windows, open a WSL shell and run this again there.\n"
		code, out, errOut := uninstallRunMain(t, "--uninstall", "--os", "MINGW64_NT-10.0")
		if code != 1 || out != "" || errOut != want || readInstallFile(t, command) != "#!/bin/sh\nexit 0\n" {
			t.Fatalf("Windows refusal = %d, out %q, err %q", code, out, errOut)
		}
	})
}

func TestUninstallOverridePreservesSymlinkDotDotAndTrailingSlashes(t *testing.T) {
	// alias -> actual/child, ~/.claude -> state -> native, CCMORPH_STATE_DIR=alias/../state{,/,/.}.
	// Physical resolution selects actual/state; lexical Clean would misidentify the hop link.
	for _, suffix := range []string{"alias/../state", "alias/../state/", "alias/../state/."} {
		t.Run(suffix, func(t *testing.T) {
			f := newUninstallFixture(t)
			actualChild := filepath.Join(f.base, "actual", "child")
			actualState := filepath.Join(f.base, "actual", "state")
			native := filepath.Join(f.base, "native")
			for _, dir := range []string{actualChild, actualState, native} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeInstallFile(t, filepath.Join(actualState, "work.conf"), "type=sub\n", 0o600)
			writeInstallFile(t, filepath.Join(native, "settings.json"), "{}\n", 0o644)
			stateLink := filepath.Join(f.base, "state")
			if err := os.Symlink(native, stateLink); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(f.home, 0o755); err != nil {
				t.Fatal(err)
			}
			claudeDir := filepath.Join(f.home, ".claude")
			_ = os.RemoveAll(claudeDir)
			if err := os.Symlink(stateLink, claudeDir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(actualChild, filepath.Join(f.base, "alias")); err != nil {
				t.Fatal(err)
			}
			override := f.base + "/" + suffix
			t.Setenv("CCMORPH_STATE_DIR", override)
			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatal(err)
			}
			plan := discoverUninstall(ctx)
			wantResolved, err := filepath.EvalSymlinks(actualState)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Profiles != 1 || ctx.stateResolved != wantResolved {
				t.Fatalf("Profiles=%d, stateResolved=%q, want 1 and %q", plan.Profiles, ctx.stateResolved, wantResolved)
			}
			if len(plan.preserve.Links) != 0 {
				t.Fatalf("Links = %v, want empty", plan.preserve.Links)
			}
			wantNamed := strings.TrimSuffix(override, "/.")
			if plan.Named != wantNamed || len(plan.Rm) == 0 || plan.Rm[0] != wantNamed {
				t.Fatalf("Named=%q, Rm=%v, want first %q", plan.Named, plan.Rm, wantNamed)
			}
			for _, op := range plan.Rm {
				if op == stateLink || op == stateLink+"/" {
					t.Fatalf("Rm includes ~/.claude hop link %q: %v", op, plan.Rm)
				}
			}
		})
	}

	t.Run("XDG_CONFIG_HOME and XDG_STATE_HOME trailing slash symlink targets", func(t *testing.T) {
		f := newUninstallFixture(t)
		xdg, st := filepath.Join(f.base, "xdg"), filepath.Join(f.base, "st")
		for _, dir := range []string{xdg, st, filepath.Join(f.home, ".claude")} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		claudeDir := filepath.Join(f.home, ".claude")
		if err := os.Symlink(claudeDir, filepath.Join(xdg, "ccmorph")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(claudeDir, filepath.Join(st, "ccmorph")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", xdg+"/")
		t.Setenv("XDG_STATE_HOME", st+"/")
		ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
		if err != nil {
			t.Fatal(err)
		}
		plan := discoverUninstall(ctx)
		if plan.Named != filepath.Join(xdg, "ccmorph") || plan.StateNamed != filepath.Join(st, "ccmorph") {
			t.Fatalf("Named=%q StateNamed=%q", plan.Named, plan.StateNamed)
		}
	})
}

// --- guard tests ------------------------------------------------------------

type uninstallGuardCase struct {
	base, home, claude, config string
}

func newUninstallGuardCase(t *testing.T) *uninstallGuardCase {
	t.Helper()
	f := newUninstallFixture(t)
	c := &uninstallGuardCase{base: f.base, home: f.home, claude: filepath.Join(f.home, ".claude"), config: f.config}
	writeInstallFile(t, filepath.Join(c.claude, "settings.json"), "{}\n", 0o644)
	uninstallGuardMkdir(t, filepath.Join(c.claude, "plugins", "marketplaces", "example"), filepath.Join(c.home, ".config"))
	return c
}

func uninstallGuardPhysical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", path, err)
	}
	return resolved
}

func uninstallGuardWouldDelete(t *testing.T, path string) string {
	t.Helper()
	return "would delete " + uninstallGuardPhysical(t, path)
}

func uninstallGuardMkdir(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
}

func uninstallGuardSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func uninstallGuardRun(t *testing.T) string {
	t.Helper()
	return uninstallRun(t, "--uninstall", "--os", "Linux")
}

func uninstallGuardRmLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  rm -rf ") {
			return line
		}
	}
	return ""
}

func uninstallGuardWords(line string) []string {
	if line == "" {
		return nil
	}
	return strings.Fields(strings.TrimPrefix(line, "  rm -rf "))
}

func uninstallGuardFollowRm(t *testing.T, out, base string) {
	t.Helper()
	line := uninstallGuardRmLine(out)
	if line == "" {
		return
	}
	baseResolved := uninstallGuardPhysical(t, base)
	operands := uninstallGuardWords(line)
	for _, operand := range operands {
		resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(operand))
		if err != nil {
			t.Fatalf("printed rm operand %q parent unresolved: %v", operand, err)
		}
		if !strings.HasPrefix(operand, base+"/") && !strings.HasPrefix(operand, baseResolved+"/") {
			t.Fatalf("printed rm operand %q escapes case dir %s", operand, base)
		}
		if resolvedParent != base && resolvedParent != baseResolved &&
			!strings.HasPrefix(resolvedParent, base+"/") && !strings.HasPrefix(resolvedParent, baseResolved+"/") {
			t.Fatalf("printed rm operand %q resolves outside case dir %s", operand, base)
		}
	}
	for _, operand := range operands {
		if err := os.RemoveAll(operand); err != nil {
			t.Fatalf("rm operand %q: %v", operand, err)
		}
	}
}

func uninstallGuardRequireNativeKept(t *testing.T, c *uninstallGuardCase, files ...string) {
	t.Helper()
	if _, err := os.Stat(c.home); err != nil {
		t.Fatalf("home removed: %v", err)
	}
	for _, file := range files {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("native claude file %s was removed: %v", file, err)
		}
	}
}

func uninstallGuardRequireLeftOff(t *testing.T, out, operand, why string) {
	t.Helper()
	if line := uninstallGuardRmLine(out); line != "" {
		t.Fatalf("printed rm still present: %q\n%s", line, out)
	}
	if !strings.Contains(out, "  "+operand+"  (") || !strings.Contains(out, operand+" is left off the rm: ") {
		t.Fatalf("refusal missing operand %q:\n%s", operand, out)
	}
	if why != "" && !strings.Contains(out, why) {
		t.Fatalf("refusal missing %q:\n%s", why, out)
	}
	if strings.Contains(out, operand+" is a symlink to") || strings.Contains(out, "To remove those too:") {
		t.Fatalf("stale note or rm section still printed:\n%s", out)
	}
}

func TestUninstallGuardDirectRootsAndAncestors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   func(c *uninstallGuardCase) string
		target func(c *uninstallGuardCase) string
		touch  func(t *testing.T, c *uninstallGuardCase)
	}{
		{"state_root_is_claude", func(c *uninstallGuardCase) string { return c.claude }, func(c *uninstallGuardCase) string { return c.claude }, nil},
		{"state_root_is_claude_with_trailing_slash", func(c *uninstallGuardCase) string { return c.claude + "/" }, func(c *uninstallGuardCase) string { return c.claude }, nil},
		{"state_root_is_home", func(c *uninstallGuardCase) string { return c.home }, func(c *uninstallGuardCase) string { return c.home }, nil},
		{"state_root_is_parent_of_home", func(c *uninstallGuardCase) string { return c.base }, func(c *uninstallGuardCase) string { return c.base }, nil},
		{"state_root_inside_claude", func(c *uninstallGuardCase) string { return filepath.Join(c.claude, "agents") }, func(c *uninstallGuardCase) string { return filepath.Join(c.claude, "agents") }, func(t *testing.T, c *uninstallGuardCase) {
			uninstallGuardMkdir(t, filepath.Join(c.claude, "agents"))
		}},
		{"state_root_through_link_to_claude", func(c *uninstallGuardCase) string { return filepath.Join(c.base, "lnk", "agents") }, func(c *uninstallGuardCase) string { return filepath.Join(c.claude, "agents") }, func(t *testing.T, c *uninstallGuardCase) {
			uninstallGuardMkdir(t, filepath.Join(c.claude, "agents"))
			uninstallGuardSymlink(t, c.claude, filepath.Join(c.base, "lnk"))
		}},
		{"state_root_dotdot_past_link_into_claude", func(c *uninstallGuardCase) string { return filepath.Join(c.base, "lnk") + "/.." }, func(c *uninstallGuardCase) string { return c.claude }, func(t *testing.T, c *uninstallGuardCase) {
			x := filepath.Join(c.claude, "x")
			uninstallGuardMkdir(t, x)
			uninstallGuardSymlink(t, x, filepath.Join(c.base, "lnk"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			if tc.touch != nil {
				tc.touch(t, c)
			}
			operand := tc.path(c)
			t.Setenv("CCMORPH_STATE_DIR", operand)
			out := uninstallGuardRun(t)
			uninstallGuardRequireLeftOff(t, out, operand, uninstallGuardWouldDelete(t, tc.target(c)))
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}

	t.Run("state_root_is_filesystem_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		plan := &uninstallPlan{Home: c.home, ClaudeRoot: c.claude, Rm: []string{"/"}, preserve: uninstallPreservation{Links: []string{"unrelated note"}}}
		guardUninstallPlan(plan)
		joined := strings.Join(plan.preserve.Links, "\n")
		if len(plan.Rm) != 0 || !strings.Contains(joined, "/ is left off the rm: rm -rf on it would delete /, which native claude reads") || !strings.Contains(joined, "unrelated note") {
			t.Fatalf("Rm = %v, Links:\n%s", plan.Rm, joined)
		}
	})

	t.Run("claude_itself_is_a_symlink", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		native := filepath.Join(c.base, "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, native, c.claude)
		t.Setenv("CCMORPH_STATE_DIR", c.claude)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.claude, "(a symlink to "+uninstallGuardPhysical(t, native)+")")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardXDGLinkSpellings(t *testing.T) {
	for _, tc := range []struct {
		name, env, rel string
	}{
		{"xdg_config_home_trailing_slash", "XDG_CONFIG_HOME", "xdg"},
		{"xdg_state_home_trailing_slash", "XDG_STATE_HOME", "st"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			dir := filepath.Join(c.base, tc.rel)
			uninstallGuardMkdir(t, dir)
			link := filepath.Join(dir, "ccmorph")
			uninstallGuardSymlink(t, c.claude, link)
			t.Setenv(tc.env, dir+"/")
			out := uninstallGuardRun(t)
			line := uninstallGuardRmLine(out)
			found := false
			for _, operand := range uninstallGuardWords(line) {
				if operand == link {
					found = true
				}
			}
			if !found {
				t.Fatalf("printed rm missing link %s: %q\n%s", link, line, out)
			}
			uninstallGuardFollowRm(t, out, c.base)
			if _, err := os.Lstat(link); !os.IsNotExist(err) {
				t.Fatalf("printed rm left link %s: %v", link, err)
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}
}

func TestUninstallGuardStateRootLinkSpellings(t *testing.T) {
	for _, spelling := range []string{"/", "//", "/."} {
		t.Run(spelling, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			state := filepath.Join(c.base, "state")
			uninstallGuardSymlink(t, c.claude, state)
			t.Setenv("CCMORPH_STATE_DIR", state+spelling)
			physicalClaude := uninstallGuardPhysical(t, c.claude)
			out := uninstallGuardRun(t)
			uninstallRequireLine(t, out, "  rm -rf "+state)
			uninstallRequireContains(t, out, state+" is a symlink to "+physicalClaude+", which sits inside ~/.claude or contains it")
			uninstallGuardFollowRm(t, out, c.base)
			if _, err := os.Lstat(state); !os.IsNotExist(err) {
				t.Fatalf("printed rm left link %s: %v", state, err)
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}
}

func uninstallGuardPhysHopCase(t *testing.T) *uninstallGuardCase {
	t.Helper()
	c := newUninstallGuardCase(t)
	uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "child"))
	native := filepath.Join(c.base, "native")
	if err := os.Rename(c.claude, native); err != nil {
		t.Fatal(err)
	}
	uninstallGuardSymlink(t, native, filepath.Join(c.base, "state"))
	uninstallGuardSymlink(t, filepath.Join(c.base, "state"), c.claude)
	uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "alias"))
	return c
}

func TestUninstallGuardPhysicalRootResolution(t *testing.T) {
	for _, spelling := range []string{"alias/../state/", "alias/../state", "alias/../state/."} {
		t.Run(spelling, func(t *testing.T) {
			c := uninstallGuardPhysHopCase(t)
			uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "state"))
			t.Setenv("CCMORPH_STATE_DIR", c.base+"/"+spelling)
			out := uninstallGuardRun(t)
			line := uninstallGuardRmLine(out)
			if line == "" {
				t.Fatalf("no rm line:\n%s", out)
			}
			selected := uninstallGuardPhysical(t, filepath.Join(c.base, "actual", "state"))
			named := false
			for _, operand := range uninstallGuardWords(line) {
				resolved := uninstallPhysicalAbs(operand)
				if resolved == selected {
					named = true
				}
				if operand == filepath.Join(c.base, "state") || resolved == uninstallGuardPhysical(t, filepath.Join(c.base, "state")) {
					t.Fatalf("rm names the hop claude depends on: %q\n%s", operand, out)
				}
			}
			if !named {
				t.Fatalf("rm does not name selected root %s: %s", selected, line)
			}
			uninstallGuardFollowRm(t, out, c.base)
			if _, err := os.Stat(filepath.Join(c.base, "actual", "state")); !os.IsNotExist(err) {
				t.Fatalf("selected root still exists: %v", err)
			}
			if !paths.IsSymlink(filepath.Join(c.base, "state")) {
				t.Fatalf("hop link removed")
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}
}

func TestUninstallGuardHopLinksSurvive(t *testing.T) {
	t.Run("hop", func(t *testing.T) {
		c := uninstallGuardPhysHopCase(t)
		hop := filepath.Join(c.base, "state")
		t.Setenv("CCMORPH_STATE_DIR", hop)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, hop, "which native claude reads")
		if !paths.IsSymlink(hop) {
			t.Fatalf("hop link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("twohop", func(t *testing.T) {
		c := uninstallGuardPhysHopCase(t)
		hop := filepath.Join(c.base, "hop")
		uninstallGuardSymlink(t, filepath.Join(c.base, "state"), hop)
		if err := os.Remove(c.claude); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, hop, c.claude)
		t.Setenv("CCMORPH_STATE_DIR", hop)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, hop, "which native claude reads")
		if !paths.IsSymlink(hop) {
			t.Fatalf("mid-chain hop link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	for _, tc := range []struct {
		name     string
		spelling string
	}{
		{"midhop", "alias/../state/"}, {"midhopplain", "alias/../state"}, {"midhopdirect", "actual/state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			c.base = uninstallGuardPhysical(t, c.base)
			c.home, c.claude, c.config = filepath.Join(c.base, "home"), filepath.Join(c.base, "home", ".claude"), filepath.Join(c.base, "home", ".config", "ccmorph")
			uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "data"))
			native := filepath.Join(c.base, "data", "native")
			if err := os.Rename(c.claude, native); err != nil {
				t.Fatal(err)
			}
			uninstallGuardSymlink(t, filepath.Join(c.base, "data"), filepath.Join(c.base, "actual", "state"))
			uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "state", "native"), c.claude)
			uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "alias"))
			mid := filepath.Join(c.base, "actual", "state")
			t.Setenv("CCMORPH_STATE_DIR", c.base+"/"+tc.spelling)
			out := uninstallGuardRun(t)
			uninstallGuardRequireLeftOff(t, out, mid, "which native claude reads")
			if !paths.IsSymlink(mid) {
				t.Fatalf("mid-path link removed")
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}

	t.Run("holdslink", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		c.base = uninstallGuardPhysical(t, c.base)
		c.home, c.claude, c.config = filepath.Join(c.base, "home"), filepath.Join(c.base, "home", ".claude"), filepath.Join(c.base, "home", ".config", "ccmorph")
		uninstallGuardMkdir(t, filepath.Join(c.base, "root"), filepath.Join(c.base, "data"))
		native := filepath.Join(c.base, "data", "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(c.base, "root")
		uninstallGuardSymlink(t, filepath.Join(c.base, "data"), filepath.Join(root, "lnk"))
		uninstallGuardSymlink(t, filepath.Join(root, "lnk", "native"), c.claude)
		t.Setenv("CCMORPH_STATE_DIR", root)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, root, "which native claude reads")
		if !paths.IsSymlink(filepath.Join(root, "lnk")) {
			t.Fatalf("link inside root removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardUnboundedTrees(t *testing.T) {
	t.Run("plugins_linked_to_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatal(err)
		}
		uninstallGuardMkdir(t, filepath.Join(c.home, "marketplaces", "example"))
		writeInstallFile(t, filepath.Join(c.home, "marketplaces", "example", "plugin.json"), "{}\n", 0o644)
		uninstallGuardSymlink(t, "..", filepath.Join(c.claude, "plugins"))
		state := filepath.Join(c.home, "marketplaces")
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, filepath.Join(c.claude, "plugins")+" leads to "+uninstallGuardPhysical(t, c.home)+", the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.home, "marketplaces", "example", "plugin.json"))
	})

	t.Run("plugins_linked_to_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatal(err)
		}
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		uninstallGuardSymlink(t, "/", filepath.Join(c.claude, "plugins"))
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.config, filepath.Join(c.claude, "plugins")+" leads to /, the home or a directory above it")
		if !paths.IsSymlink(filepath.Join(c.claude, "plugins")) {
			t.Fatalf("plugin link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("claude_linked_to_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		native := filepath.Join(c.base, "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, "/", c.claude)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.config, c.claude+" leads to /, the home or a directory above it")
		if !paths.IsSymlink(c.claude) {
			t.Fatalf("claude link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(native, "settings.json"))
	})
}

func TestUninstallGuardSharedHistoryStores(t *testing.T) {
	t.Run("plain_keeps_all_operands", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"), filepath.Join(c.claude, "projects", "-x"))
		usage := filepath.Join(c.home, ".local", "state", "ccmorph", "usage")
		uninstallGuardMkdir(t, usage)
		history, projects := filepath.Join(c.claude, "history.jsonl"), filepath.Join(c.claude, "projects")
		writeInstallFile(t, history, "x\n", 0o644)
		writeInstallFile(t, filepath.Join(projects, "-x", "s.jsonl"), "x\n", 0o644)
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(c.config, filepath.Join(c.home, ".local", "state", "ccmorph"), history, projects))
		uninstallRejectContains(t, out, "is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		for _, removed := range []string{c.config, filepath.Join(c.home, ".local", "state", "ccmorph"), history, projects} {
			if _, err := os.Lstat(removed); !os.IsNotExist(err) {
				t.Fatalf("%s still exists after printed rm: %v", removed, err)
			}
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("projects_store_holding_plugins_stays_off_rm", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		projects := filepath.Join(c.claude, "projects")
		uninstallGuardMkdir(t, projects)
		if err := os.Rename(filepath.Join(c.claude, "plugins"), filepath.Join(projects, "plugins")); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, "projects/plugins", filepath.Join(c.claude, "plugins"))
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(c.config))
		uninstallRequireContains(t, out, projects+" is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		uninstallGuardRequireNativeKept(t, c, filepath.Join(projects, "plugins", "marketplaces", "example"), filepath.Join(c.claude, "settings.json"))
	})

	t.Run("projects_store_in_state_root_leaves_root_on_rm", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		target := filepath.Join(c.config, "profiles", "work", "projects")
		uninstallGuardMkdir(t, filepath.Join(target, "-x"))
		uninstallGuardSymlink(t, target, filepath.Join(c.claude, "projects"))
		out := uninstallGuardRun(t)
		line := uninstallGuardRmLine(out)
		if line == "" || !strings.Contains(line, c.config) {
			t.Fatalf("state root missing from rm line: %q\n%s", line, out)
		}
		uninstallRejectContains(t, out, "is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardLinksOutsideClaude(t *testing.T) {
	t.Run("settings_linked_to_dotfiles", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		dots := filepath.Join(c.base, "dots")
		uninstallGuardMkdir(t, filepath.Join(dots, "claude"))
		moved := filepath.Join(dots, "claude", "settings.json")
		if err := os.Rename(filepath.Join(c.claude, "settings.json"), moved); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, moved, filepath.Join(c.claude, "settings.json"))
		t.Setenv("CCMORPH_STATE_DIR", dots)
		uninstallGuardRequireLeftOff(t, uninstallGuardRun(t), dots, "which native claude reads")
	})

	t.Run("linked_agents_dir_under_state_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		extAgents := filepath.Join(c.base, "ext", "agents")
		uninstallGuardMkdir(t, filepath.Join(extAgents, "ccmorph"))
		writeInstallFile(t, filepath.Join(extAgents, "a.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, extAgents, filepath.Join(c.claude, "agents"))
		state := filepath.Join(extAgents, "ccmorph")
		t.Setenv("CCMORPH_STATE_DIR", state)
		uninstallGuardRequireLeftOff(t, uninstallGuardRun(t), state, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "a.md")); err != nil {
			t.Fatalf("linked agents dir missing: %v", err)
		}
	})

	t.Run("deeplink_from_moved_plugin_store", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		pl, vault := filepath.Join(c.base, "pl"), filepath.Join(c.base, "vault")
		uninstallGuardMkdir(t, filepath.Join(vault, "cache", "x"))
		if err := os.Rename(filepath.Join(c.claude, "plugins"), pl); err != nil {
			t.Fatal(err)
		}
		uninstallGuardSymlink(t, pl, filepath.Join(c.claude, "plugins"))
		uninstallGuardSymlink(t, filepath.Join(vault, "cache"), filepath.Join(pl, "cache"))
		t.Setenv("CCMORPH_STATE_DIR", vault)
		uninstallGuardRequireLeftOff(t, uninstallGuardRun(t), vault, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.claude, "plugins", "cache", "x")); err != nil {
			t.Fatalf("plugin cache through deep link missing: %v", err)
		}
	})

	t.Run("claude_json_linked_to_dotfiles", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		dots := filepath.Join(c.base, "dots")
		uninstallGuardMkdir(t, dots)
		writeInstallFile(t, filepath.Join(dots, "claude.json"), "{}\n", 0o644)
		uninstallGuardSymlink(t, filepath.Join(dots, "claude.json"), filepath.Join(c.home, ".claude.json"))
		t.Setenv("CCMORPH_STATE_DIR", dots)
		uninstallGuardRequireLeftOff(t, uninstallGuardRun(t), dots, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.home, ".claude.json")); err != nil {
			t.Fatalf("~/.claude.json missing: %v", err)
		}
	})
}

func TestUninstallGuardFileIdentityAndStaleNotes(t *testing.T) {
	t.Run("hardlink_identity_matches_claude_json", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		claudeJSON := filepath.Join(c.home, ".claude.json")
		writeInstallFile(t, claudeJSON, "{}\n", 0o644)
		alias := filepath.Join(c.base, "claude-alias")
		if err := os.Link(claudeJSON, alias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		uninstallGuardRequireLeftOff(t, uninstallGuardRun(t), alias, uninstallGuardWouldDelete(t, alias))
		if _, err := os.Stat(claudeJSON); err != nil {
			t.Fatalf("~/.claude.json missing: %v", err)
		}
	})

	t.Run("same_entry_case_fold_and_identity", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if !uninstallSameEntry(filepath.Join(c.claude, "PROJECTS"), filepath.Join(c.claude, "projects")) {
			t.Fatalf("case-folded names in one directory did not match")
		}
		a, b := filepath.Join(c.base, "one"), filepath.Join(c.base, "two")
		writeInstallFile(t, a, "x\n", 0o644)
		if err := os.Link(a, b); err != nil {
			t.Fatal(err)
		}
		if !uninstallSameEntry(a, b) {
			t.Fatalf("hardlinked files did not match by identity")
		}
		linkA, linkB := filepath.Join(c.base, "link-a"), filepath.Join(c.base, "link-b")
		uninstallGuardSymlink(t, a, linkA)
		uninstallGuardSymlink(t, a, linkB)
		if uninstallSameEntry(linkA, linkB) {
			t.Fatalf("two differently named symlinks matched as one entry")
		}
	})

	t.Run("withdraws_stale_link_note_on_refusal", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		agents := filepath.Join(c.claude, "agents")
		uninstallGuardMkdir(t, agents)
		stale := agents + " is a symlink to /somewhere and stays: it is yours to remove."
		plan := &uninstallPlan{Home: c.home, ClaudeRoot: c.claude, Rm: []string{agents}, preserve: uninstallPreservation{Links: []string{stale, "unrelated note"}}}
		guardUninstallPlan(plan)
		joined := strings.Join(plan.preserve.Links, "\n")
		if len(plan.Rm) != 0 || strings.Contains(joined, stale) || !strings.Contains(joined, "unrelated note") ||
			!strings.Contains(joined, agents+" is left off the rm: rm -rf on it "+uninstallGuardWouldDelete(t, agents)) {
			t.Fatalf("Rm = %v, Links:\n%s", plan.Rm, joined)
		}
	})
}

func TestUninstallGuardFilesystemAliasSpellings(t *testing.T) {
	sameDir := func(a, b string) bool { return paths.SameFile(a, b) }
	t.Run("casefold_root_alias", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		alias := filepath.Join(c.home, ".CLAUDE")
		if alias == c.claude || !sameDir(alias, c.claude) {
			t.Skip("filesystem is case-sensitive")
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, alias, uninstallGuardWouldDelete(t, alias))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
	t.Run("firmlink_root_alias", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		alias := "/System/Volumes/Data" + uninstallGuardPhysical(t, c.claude)
		if !sameDir(alias, c.claude) {
			t.Skip("firmlink spelling unavailable on this host")
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, alias, uninstallGuardWouldDelete(t, alias))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardSeamFiltersCandidates(t *testing.T) {
	setup := func(t *testing.T) *uninstallFixture {
		t.Helper()
		f := newUninstallFixture(t)
		f.addCore(t)
		writeInstallFile(t, filepath.Join(f.config, "work.conf"), "type=sub\n", 0o600)
		uninstallAddUsage(t, f)
		uninstallAddSharedHistory(t)
		return f
	}
	t.Run("no filter keeps discovered candidates", func(t *testing.T) {
		f := setup(t)
		var out, errOut bytes.Buffer
		if code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, nil); code != 0 {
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
			plan.preserve.Links = append(plan.preserve.Links, "guard note about /guard/kept")
		}
		var out, errOut bytes.Buffer
		if code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, filter); code != 0 {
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
	t.Run("CCMORPH_HOME lists only box/claude history and never native ~/.claude", func(t *testing.T) {
		f := setup(t)
		nativeClaude := filepath.Join(f.home, ".claude")
		writeInstallFile(t, filepath.Join(nativeClaude, "history.jsonl"), "native\n", 0o600)
		if err := os.MkdirAll(filepath.Join(nativeClaude, "projects"), 0o700); err != nil {
			t.Fatal(err)
		}
		box := filepath.Join(f.base, "box")
		for _, dir := range []string{filepath.Join(box, "config"), filepath.Join(box, "state"), filepath.Join(box, "claude", "projects")} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		writeInstallFile(t, filepath.Join(box, "claude", "history.jsonl"), "sandbox\n", 0o600)
		t.Setenv("CCMORPH_HOME", box)
		t.Setenv("CCMORPH_STATE_DIR", "")
		var out, errOut bytes.Buffer
		if code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, nil); code != 0 {
			t.Fatalf("exit = %d, stderr = %q\n%s", code, errOut.String(), out.String())
		}
		text := out.String()
		if strings.Contains(text, filepath.Join(nativeClaude, "history.jsonl")) || strings.Contains(text, filepath.Join(nativeClaude, "projects")) {
			t.Fatalf("uninstall under CCMORPH_HOME named native ~/.claude history:\n%s", text)
		}
		uninstallRequireContains(t, text, filepath.Join(box, "claude", "history.jsonl"))
		uninstallRequireContains(t, text, filepath.Join(box, "claude", "projects"))
		uninstallRequireContains(t, text, "(under CCMORPH_HOME; native claude reads")
	})
	t.Run("CCMORPH_HOME protects native ~/.claude across cross-symlinks and nested roots", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			build func(t *testing.T, f *uninstallFixture) (box, forbidden string)
		}{
			{"config symlink to native agents", func(t *testing.T, f *uninstallFixture) (string, string) {
				nativeAgents := filepath.Join(f.home, ".claude", "agents")
				uninstallGuardMkdir(t, nativeAgents, filepath.Join(f.base, "box", "claude"))
				writeInstallFile(t, filepath.Join(nativeAgents, "a.md"), "native\n", 0o600)
				box := filepath.Join(f.base, "box")
				uninstallGuardSymlink(t, nativeAgents, filepath.Join(box, "config"))
				return box, nativeAgents
			}},
			{"native skills symlink into box config", func(t *testing.T, f *uninstallFixture) (string, string) {
				box := filepath.Join(f.base, "box")
				boxSkills := filepath.Join(box, "config", "skills")
				uninstallGuardMkdir(t, boxSkills)
				uninstallGuardSymlink(t, boxSkills, filepath.Join(f.home, ".claude", "skills"))
				return box, filepath.Join(box, "config")
			}},
			{"CCMORPH_HOME nested inside native ~/.claude", func(t *testing.T, f *uninstallFixture) (string, string) {
				nested := filepath.Join(f.home, ".claude", "box")
				uninstallGuardMkdir(t, filepath.Join(nested, "config"), filepath.Join(nested, "state"))
				return nested, nested
			}},
			{"box history symlink to native projects", func(t *testing.T, f *uninstallFixture) (string, string) {
				nativeProjects := filepath.Join(f.home, ".claude", "projects")
				box := filepath.Join(f.base, "box")
				uninstallGuardMkdir(t, nativeProjects, filepath.Join(box, "claude"))
				uninstallGuardSymlink(t, nativeProjects, filepath.Join(box, "claude", "projects"))
				return box, nativeProjects
			}},
			{"box claude root symlink to native ~/.claude", func(t *testing.T, f *uninstallFixture) (string, string) {
				nativeClaude := filepath.Join(f.home, ".claude")
				uninstallGuardMkdir(t, filepath.Join(nativeClaude, "projects"))
				writeInstallFile(t, filepath.Join(nativeClaude, "history.jsonl"), "{}\n", 0o600)
				box := filepath.Join(f.base, "box")
				uninstallGuardMkdir(t, box)
				uninstallGuardSymlink(t, nativeClaude, filepath.Join(box, "claude"))
				return box, filepath.Join(box, "claude")
			}},
			{"native ~/.claude symlink to box claude root", func(t *testing.T, f *uninstallFixture) (string, string) {
				box := filepath.Join(f.base, "box")
				boxClaude := filepath.Join(box, "claude")
				uninstallGuardMkdir(t, filepath.Join(boxClaude, "projects"))
				writeInstallFile(t, filepath.Join(boxClaude, "history.jsonl"), "{}\n", 0o600)
				if err := os.RemoveAll(filepath.Join(f.home, ".claude")); err != nil {
					t.Fatal(err)
				}
				uninstallGuardSymlink(t, boxClaude, filepath.Join(f.home, ".claude"))
				return box, boxClaude
			}},
			{"host config root outside CCMORPH_HOME stays off rm", func(t *testing.T, f *uninstallFixture) (string, string) {
				box := filepath.Join(f.base, "box")
				uninstallGuardMkdir(t, filepath.Join(box, "config"), filepath.Join(f.config, "libexec"))
				writeInstallFile(t, filepath.Join(f.config, "real.conf"), "type=sub\n", 0o600)
				writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				return box, f.config
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setup(t)
				box, forbidden := tc.build(t, f)
				t.Setenv("CCMORPH_HOME", box)
				t.Setenv("CCMORPH_STATE_DIR", "")
				out := uninstallGuardRun(t)
				if line := uninstallGuardRmLine(out); strings.Contains(line, forbidden) {
					t.Fatalf("rm names %s: %s\n%s", forbidden, line, out)
				}
			})
		}
	})
	t.Run("CCMORPH_HOME repairs plugin indexes for every root on rm without touching kept host roots", func(t *testing.T) {
		f := setup(t)
		box := filepath.Join(f.base, "box")
		boxStale := filepath.Join(box, "config", "profiles", "work", "plugins", "cache", "p")
		hostStale := filepath.Join(f.config, "profiles", "real", "plugins", "cache", "p")
		nativePlugins := filepath.Join(f.home, ".claude", "plugins")
		boxPlugins := filepath.Join(box, "claude", "plugins")
		uninstallGuardMkdir(t, filepath.Join(nativePlugins, "cache", "p"), filepath.Join(boxPlugins, "cache", "p"), filepath.Join(f.config, "libexec"))
		writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
		nativeRaw := `{"plugins":{"k":[{"installPath":"` + hostStale + `"}]}}` + "\n"
		boxRaw := `{"plugins":{"k":[{"installPath":"` + boxStale + `"}]}}` + "\n"
		writeInstallFile(t, filepath.Join(nativePlugins, "installed_plugins.json"), nativeRaw, 0o600)
		writeInstallFile(t, filepath.Join(boxPlugins, "installed_plugins.json"), boxRaw, 0o600)
		t.Setenv("CCMORPH_HOME", box)
		t.Setenv("CCMORPH_STATE_DIR", "")
		ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
		if err != nil {
			t.Fatal(err)
		}
		uninstallRepairPlugins(ctx)
		if got := readInstallFile(t, filepath.Join(nativePlugins, "installed_plugins.json")); got != nativeRaw {
			t.Fatalf("native index for kept host root was modified:\n%s", got)
		}
		if got := readInstallFile(t, filepath.Join(boxPlugins, "installed_plugins.json")); !strings.Contains(got, filepath.Join(boxPlugins, "cache", "p")) {
			t.Fatalf("box installed_plugins.json was not repaired:\n%s", got)
		}

		// Every layout where the host config root (or its symlink spelling) goes on
		// rm under CCMORPH_HOME must also repair native ~/.claude/plugins.
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T) (nativePlugins, wantTarget string)
		}{
			{"CCMORPH_STATE_DIR points at host config", func(t *testing.T) (string, string) {
				f := setup(t)
				box := filepath.Join(f.base, "box")
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"))
				writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				stale := filepath.Join(f.config, "profiles", "real", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("CCMORPH_HOME", box)
				t.Setenv("CCMORPH_STATE_DIR", f.config)
				return np, filepath.Join(np, "cache", "p")
			}},
			{"box/config symlink to host config", func(t *testing.T) (string, string) {
				f := setup(t)
				box := filepath.Join(f.base, "box")
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"), box)
				writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				uninstallGuardSymlink(t, f.config, filepath.Join(box, "config"))
				stale := filepath.Join(f.config, "profiles", "real", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("CCMORPH_HOME", box)
				t.Setenv("CCMORPH_STATE_DIR", "")
				return np, filepath.Join(np, "cache", "p")
			}},
			{"symlinked ~/.config parent and box/config symlink to host config", func(t *testing.T) (string, string) {
				f := setup(t)
				dotfilesCfg := filepath.Join(f.home, "dotfiles", "config", "ccmorph")
				uninstallGuardMkdir(t, filepath.Join(dotfilesCfg, "libexec"))
				writeInstallFile(t, filepath.Join(dotfilesCfg, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				if err := os.RemoveAll(filepath.Join(f.home, ".config")); err != nil {
					t.Fatal(err)
				}
				uninstallGuardSymlink(t, filepath.Join(f.home, "dotfiles", "config"), filepath.Join(f.home, ".config"))
				box := filepath.Join(f.base, "box")
				uninstallGuardMkdir(t, box)
				uninstallGuardSymlink(t, filepath.Join(f.home, ".config", "ccmorph"), filepath.Join(box, "config"))
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"))
				stale := filepath.Join(f.home, ".config", "ccmorph", "profiles", "work", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("CCMORPH_HOME", box)
				t.Setenv("CCMORPH_STATE_DIR", "")
				return np, filepath.Join(np, "cache", "p")
			}},
			{"CCMORPH_HOME equals HOME", func(t *testing.T) (string, string) {
				f := setup(t)
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"))
				writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				stale := filepath.Join(f.config, "profiles", "real", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("CCMORPH_HOME", f.home)
				t.Setenv("CCMORPH_STATE_DIR", "")
				return np, filepath.Join(np, "cache", "p")
			}},
			{"CCMORPH_HOME equals ~/.config", func(t *testing.T) (string, string) {
				f := setup(t)
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"))
				writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				stale := filepath.Join(f.config, "profiles", "real", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("CCMORPH_HOME", filepath.Join(f.home, ".config"))
				t.Setenv("CCMORPH_STATE_DIR", "")
				return np, filepath.Join(np, "cache", "p")
			}},
			{"XDG_CONFIG_HOME spelled through symlink/..", func(t *testing.T) (string, string) {
				f := setup(t)
				realTarget := filepath.Join(f.base, "real-xdg")
				deep := filepath.Join(f.base, "deep", "nested")
				uninstallGuardMkdir(t, filepath.Join(realTarget, "ccmorph", "libexec"), deep)
				writeInstallFile(t, filepath.Join(realTarget, "ccmorph", "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				alias := filepath.Join(f.base, "deep", "alias")
				uninstallGuardSymlink(t, realTarget, alias)
				link := filepath.Join(f.base, "link")
				uninstallGuardSymlink(t, deep, link)
				xdg := link + "/../alias"
				t.Setenv("XDG_CONFIG_HOME", xdg)
				t.Setenv("CCMORPH_HOME", "")
				t.Setenv("CCMORPH_STATE_DIR", "")
				anchoredCfg := paths.ProfileRoot()
				if anchoredCfg == installJoin(xdg, "ccmorph") || anchoredCfg == uninstallPhysicalAbs(anchoredCfg) {
					t.Fatalf("test fixture did not produce a distinct anchored root: %q", anchoredCfg)
				}
				np := filepath.Join(f.home, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"))
				stale := filepath.Join(anchoredCfg, "profiles", "work", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				return np, filepath.Join(np, "cache", "p")
			}},
			{"HOME under a symlink with CCMORPH_HOME", func(t *testing.T) (string, string) {
				f := setup(t)
				homeLink := filepath.Join(f.base, "home-link")
				uninstallGuardSymlink(t, f.home, homeLink)
				cfg := filepath.Join(homeLink, ".config", "ccmorph")
				uninstallGuardMkdir(t, filepath.Join(cfg, "libexec"))
				writeInstallFile(t, filepath.Join(cfg, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
				box := filepath.Join(f.base, "box")
				uninstallGuardMkdir(t, box)
				uninstallGuardSymlink(t, cfg, filepath.Join(box, "config"))
				np := filepath.Join(homeLink, ".claude", "plugins")
				uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"))
				stale := filepath.Join(cfg, "profiles", "work", "plugins", "cache", "p")
				writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
				t.Setenv("HOME", homeLink)
				t.Setenv("CCMORPH_HOME", box)
				t.Setenv("CCMORPH_STATE_DIR", "")
				return np, filepath.Join(np, "cache", "p")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				np, want := tc.setup(t)
				ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
				if err != nil {
					t.Fatal(err)
				}
				if failed := uninstallRepairPlugins(ctx); failed != "" {
					t.Fatalf("uninstallRepairPlugins failed on %q", failed)
				}
				if got := readInstallFile(t, filepath.Join(np, "installed_plugins.json")); !strings.Contains(got, want) {
					t.Fatalf("native installed_plugins.json was not repaired (want %q):\n%s", want, got)
				}
			})
		}

		// R1: a non-executable core (0644) must still repair the plugin index.
		t.Run("non-executable core still repairs plugin index", func(t *testing.T) {
			f := setup(t)
			np := filepath.Join(f.home, ".claude", "plugins")
			uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"))
			writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o644)
			stale := filepath.Join(f.config, "profiles", "work", "plugins", "cache", "p")
			writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatal(err)
			}
			if failed := uninstallRepairPlugins(ctx); failed != "" {
				t.Fatalf("uninstallRepairPlugins failed on %q", failed)
			}
			want := filepath.Join(np, "cache", "p")
			if got := readInstallFile(t, filepath.Join(np, "installed_plugins.json")); !strings.Contains(got, want) {
				t.Fatalf("native installed_plugins.json was not repaired (want %q):\n%s", want, got)
			}
		})

		// R3: a symlinked installed_plugins.json must keep the symlink intact and repair its target.
		t.Run("symlinked plugin index preserves symlink and repairs target", func(t *testing.T) {
			f := setup(t)
			np := filepath.Join(f.home, ".claude", "plugins")
			uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"))
			writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
			realIndex := filepath.Join(f.base, "real-installed-plugins.json")
			stale := filepath.Join(f.config, "profiles", "work", "plugins", "cache", "p")
			writeInstallFile(t, realIndex, `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
			linkPath := filepath.Join(np, "installed_plugins.json")
			uninstallGuardSymlink(t, realIndex, linkPath)
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatal(err)
			}
			if failed := uninstallRepairPlugins(ctx); failed != "" {
				t.Fatalf("uninstallRepairPlugins failed on %q", failed)
			}
			if !paths.IsSymlink(linkPath) {
				t.Fatal("installed_plugins.json symlink was replaced by a regular file")
			}
			want := filepath.Join(np, "cache", "p")
			if got := readInstallFile(t, realIndex); !strings.Contains(got, want) {
				t.Fatalf("symlink target was not repaired (want %q):\n%s", want, got)
			}
		})

		// R1/R2: malformed or unreadable plugin indexes abort uninstall before removing
		// anything and report the exact failing plugins directory.
		t.Run("malformed plugin index aborts uninstall before rm", func(t *testing.T) {
			f := setup(t)
			np := filepath.Join(f.home, ".claude", "plugins")
			uninstallGuardMkdir(t, np, filepath.Join(f.config, "libexec"), f.bin)
			writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
			writeInstallFile(t, filepath.Join(f.bin, "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
			writeInstallFile(t, filepath.Join(np, "installed_plugins.json"), `{"plugins":`, 0o600)
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			var out, errOut bytes.Buffer
			if code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, guardUninstallPlan); code == 0 {
				t.Fatalf("expected non-zero exit on malformed index; stdout=%q", out.String())
			}
			if strings.Contains(out.String(), "rm -rf") || !paths.Exists(filepath.Join(f.bin, "ccmorph")) {
				t.Fatalf("uninstall proceeded despite malformed plugin index: stdout=%q", out.String())
			}
		})

		if os.Geteuid() != 0 {
			for _, tc := range []struct {
				name       string
				useBox     bool
				chmodIndex bool
				mode       os.FileMode
			}{
				{"read-only plugins dir", false, false, 0o500},
				{"unreadable plugins dir", false, false, 0o000},
				{"unreadable index file", false, true, 0o000},
				{"CCMORPH_HOME reports failing native plugins dir", true, false, 0o500},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := setup(t)
					np := filepath.Join(f.home, ".claude", "plugins")
					uninstallGuardMkdir(t, filepath.Join(np, "cache", "p"), filepath.Join(f.config, "libexec"), f.bin)
					writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
					writeInstallFile(t, filepath.Join(f.bin, "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
					staleRoot := f.config
					if tc.useBox {
						box := filepath.Join(f.base, "box")
						uninstallGuardMkdir(t, filepath.Join(box, "config", "libexec"), filepath.Join(box, "claude", "plugins"))
						writeInstallFile(t, filepath.Join(box, "config", "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
						staleRoot = filepath.Join(box, "config")
						t.Setenv("CCMORPH_HOME", box)
					} else {
						t.Setenv("CCMORPH_HOME", "")
					}
					t.Setenv("CCMORPH_STATE_DIR", "")
					indexPath := filepath.Join(np, "installed_plugins.json")
					stale := filepath.Join(staleRoot, "profiles", "work", "plugins", "cache", "p")
					writeInstallFile(t, indexPath, `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n", 0o600)
					target, restore := np, os.FileMode(0o700)
					if tc.chmodIndex {
						target, restore = indexPath, os.FileMode(0o600)
					}
					if err := os.Chmod(target, tc.mode); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(target, restore) })
					var out, errOut bytes.Buffer
					if code := runUninstall(installArgs{osName: "Linux"}, &out, &errOut, guardUninstallPlan); code == 0 {
						t.Fatalf("expected non-zero exit when plugin index repair fails; stdout=%q", out.String())
					}
					if !strings.Contains(errOut.String(), np) {
						t.Fatalf("stderr did not name failing plugins dir %q:\n%s", np, errOut.String())
					}
					if strings.Contains(out.String(), "rm -rf") || strings.Contains(out.String(), "keep working in claude") {
						t.Fatalf("uninstall printed rm or plugin promise after failed repair:\n%s", out.String())
					}
					if !paths.Exists(filepath.Join(f.bin, "ccmorph")) {
						t.Fatal("command link was removed despite failed plugin repair")
					}
				})
			}

			// R4: unreadable state dir or conf file must be surfaced, not reported as 0 profiles / silently dropped.
			t.Run("unreadable state root and unreadable conf are reported", func(t *testing.T) {
				f := setup(t)
				uninstallGuardMkdir(t, f.config)
				conf := filepath.Join(f.config, "work.conf")
				writeInstallFile(t, conf, "type=apikey\napi_key=keychain:ccmorph.work\n", 0o600)
				if err := os.Chmod(conf, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(conf, 0o600) })
				t.Setenv("CCMORPH_HOME", "")
				t.Setenv("CCMORPH_STATE_DIR", "")
				ctx, err := resolveUninstallContext(installArgs{osName: "Darwin"})
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				renderUninstallReport(&out, discoverUninstall(ctx))
				if !strings.Contains(out.String(), conf) || !strings.Contains(out.String(), "not read") {
					t.Fatalf("unreadable conf was not reported:\n%s", out.String())
				}

				if err := os.Chmod(f.config, 0o311); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(f.config, 0o700) })
				out.Reset()
				renderUninstallReport(&out, discoverUninstall(ctx))
				if !strings.Contains(out.String(), "not read, so its profiles") {
					t.Fatalf("unreadable state root reported as empty:\n%s", out.String())
				}

				// R-5: 0400 dir allows ReadDir but blocks Stat on entries; must report unread, not 0 profiles.
				if err := os.Chmod(f.config, 0o400); err != nil {
					t.Fatal(err)
				}
				out.Reset()
				renderUninstallReport(&out, discoverUninstall(ctx))
				if !strings.Contains(out.String(), "not read, so its profiles") {
					t.Fatalf("0400 state root reported as 0 profiles:\n%s", out.String())
				}
			})
		}

		// R-7: CRLF conf must be reported as unread rather than printing a mangled keychain account.
		t.Run("CRLF conf is reported unread instead of mangling keychain account", func(t *testing.T) {
			f := setup(t)
			uninstallGuardMkdir(t, f.config)
			conf := filepath.Join(f.config, "crlf.conf")
			writeInstallFile(t, conf, "type=api\r\napi_key=keychain:ccmorph.work\n\r\n", 0o600)
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			ctx, err := resolveUninstallContext(installArgs{osName: "Darwin"})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			renderUninstallReport(&out, discoverUninstall(ctx))
			if strings.Contains(out.String(), "security delete-generic-password") {
				t.Fatalf("CRLF conf emitted a keychain delete command:\n%s", out.String())
			}
			if !strings.Contains(out.String(), conf) || !strings.Contains(out.String(), "not read") {
				t.Fatalf("CRLF conf was not reported as unread:\n%s", out.String())
			}
		})

		// R3: HOME with a trailing slash must not trigger false CCMORPH_HOME wording or drop history.
		t.Run("HOME with trailing slash keeps history and native wording", func(t *testing.T) {
			f := setup(t)
			uninstallGuardMkdir(t, f.config, filepath.Join(f.home, ".claude", "projects"))
			t.Setenv("HOME", f.home+"/")
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			renderUninstallReport(&out, discoverUninstall(ctx))
			if strings.Contains(out.String(), "under CCMORPH_HOME") {
				t.Fatalf("trailing-slash HOME falsely claimed CCMORPH_HOME:\n%s", out.String())
			}
			if !strings.Contains(out.String(), "shared session history") {
				t.Fatalf("trailing-slash HOME dropped shared session history:\n%s", out.String())
			}
		})

		// R5: symlinked config root prints its symlink note once, not twice.
		t.Run("symlinked config root prints symlink note once", func(t *testing.T) {
			f := setup(t)
			realCfg := filepath.Join(f.base, "real-cfg")
			uninstallGuardMkdir(t, realCfg)
			if err := os.RemoveAll(f.config); err != nil {
				t.Fatal(err)
			}
			uninstallGuardSymlink(t, realCfg, f.config)
			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			renderUninstallReport(&out, discoverUninstall(ctx))
			if got := strings.Count(out.String(), " is a symlink to "); got != 1 {
				t.Fatalf("expected 1 symlink note, got %d:\n%s", got, out.String())
			}
		})
	})
}
