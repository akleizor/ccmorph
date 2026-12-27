package cli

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
	base   string
	home   string
	config string
	bin    string
}

func newUninstallFixture(t *testing.T) *uninstallFixture {
	t.Helper()
	base := t.TempDir()
	f := &uninstallFixture{
		base:   base,
		home:   filepath.Join(base, "home"),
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

func uninstallAddCore(t *testing.T, configRoot string) {
	t.Helper()
	writeInstallFile(t, filepath.Join(configRoot, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 0\n", 0o755)
}

func uninstallRunInstallMain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := InstallMain(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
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

func TestUninstallRootsRemovesInfrastructureAndPreservesUserData(t *testing.T) {
	t.Run("removes command and record, preserves user data, repairs plugins", func(t *testing.T) {
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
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
		claudePlugin := filepath.Join(paths.ClaudeHome(), "plugins", "marketplaces", "example")
		writeInstallFile(t, filepath.Join(claudePlugin, "marker"), "x\n", 0o644)
		known := filepath.Join(paths.ClaudeHome(), "plugins", "known_marketplaces.json")
		writeInstallFile(t, known, fmt.Sprintf(`{"example": {"installLocation": %q}}`+"\n", profilePlugin), 0o644)
		session := filepath.Join(paths.ClaudeHome(), "projects", "-tmp-demo", "session.jsonl")
		writeInstallFile(t, session, "{\"type\":\"user\"}\n", 0o644)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		if errOut != "" {
			t.Fatalf("stderr = %q, want empty", errOut)
		}
		uninstallRequireLine(t, out, "Removed "+filepath.Join(f.bin, "ccmorph")+".")
		uninstallRequireLine(t, out, "  "+f.config+"  (2 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)")

		assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
		assertNoFile(t, filepath.Join(f.bin, ".ccmorph-libdir"))
		if readInstallFile(t, filepath.Join(f.bin, "ccrelay")) != "mine\n" {
			t.Fatalf("neighbour ccrelay was touched")
		}
		if readInstallFile(t, filepath.Join(f.config, "work.conf")) != "api_key=secret\n" {
			t.Fatalf("profile conf was touched")
		}
		if readInstallFile(t, filepath.Join(f.config, "local.sh")) != "export LOCAL=1\n" {
			t.Fatalf("local.sh was touched")
		}
		if readInstallFile(t, session) != "{\"type\":\"user\"}\n" {
			t.Fatalf("shared history was touched")
		}
		got := readInstallFile(t, known)
		if !strings.Contains(got, fmt.Sprintf("%q", claudePlugin)) {
			t.Fatalf("plugin index was not repaired: %s", got)
		}
		if strings.Contains(got, profilePlugin) {
			t.Fatalf("plugin index still points through the profile: %s", got)
		}
	})

	t.Run("resolves the config root through the command symlink", func(t *testing.T) {
		f := newUninstallFixture(t)
		xdg := filepath.Join(f.base, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		envConfig := filepath.Join(xdg, "ccmorph")
		recorded := filepath.Join(f.base, "recorded", "ccmorph")
		uninstallAddCore(t, recorded)
		writeInstallFile(t, filepath.Join(recorded, "prior.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(recorded, "bin", "ccmorph"), "#!/bin/sh\nexit 0\n", 0o755)
		profilePlugin := filepath.Join(recorded, "profiles", "prior", "plugins", "marketplaces", "example")
		writeInstallFile(t, filepath.Join(profilePlugin, "marker"), "x\n", 0o644)
		claudePlugin := filepath.Join(paths.ClaudeHome(), "plugins", "marketplaces", "example")
		writeInstallFile(t, filepath.Join(claudePlugin, "marker"), "x\n", 0o644)
		known := filepath.Join(paths.ClaudeHome(), "plugins", "known_marketplaces.json")
		writeInstallFile(t, known, fmt.Sprintf(`{"example": {"installLocation": %q}}`+"\n", profilePlugin), 0o644)
		if err := os.MkdirAll(f.bin, 0o755); err != nil {
			t.Fatalf("mkdir bin: %v", err)
		}
		if err := os.Symlink(filepath.Join(recorded, "bin", "ccmorph"), filepath.Join(f.bin, "ccmorph")); err != nil {
			t.Fatalf("symlink command: %v", err)
		}

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "  "+recorded+"  (the installed code, and 1 profile(s), their credentials and session history, from before the state root was redirected)")
		uninstallRequireLine(t, out, "  rm -rf "+envConfig+" "+recorded)
		uninstallRequireContains(t, out, "  "+envConfig+"  (0 profiles, their credentials and session history)")
		assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
		if readInstallFile(t, filepath.Join(recorded, "prior.conf")) != "type=sub\n" {
			t.Fatalf("recorded profile was touched")
		}
		got := readInstallFile(t, known)
		if !strings.Contains(got, fmt.Sprintf("%q", claudePlugin)) || strings.Contains(got, profilePlugin) {
			t.Fatalf("plugin index was not repaired for the recorded profile home: %s", got)
		}
	})

	t.Run("resolves the config root through the legacy libdir record", func(t *testing.T) {
		f := newUninstallFixture(t)
		xdg := filepath.Join(f.base, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		envConfig := filepath.Join(xdg, "ccmorph")
		recorded := filepath.Join(f.base, "recorded", "ccmorph")
		writeInstallFile(t, filepath.Join(recorded, "work.conf"), "type=sub\n", 0o600)
		writeInstallFile(t, filepath.Join(f.base, "recorded", "libexec", "marker"), "x\n", 0o755)
		writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), recorded+"/anything\n", 0o644)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "  "+envConfig+"  (0 profiles, their credentials and session history)")
		uninstallRequireLine(t, out, "  "+recorded+"  (the installed code, and 1 profile(s), their credentials and session history, from before the state root was redirected)")
		uninstallRequireLine(t, out, "  rm -rf "+envConfig+" "+recorded)
		assertNoFile(t, filepath.Join(f.bin, ".ccmorph-libdir"))
		if readInstallFile(t, filepath.Join(recorded, "work.conf")) != "type=sub\n" {
			t.Fatalf("profile was touched")
		}
	})
}

func TestUninstallRootsCollectsRetainedInventory(t *testing.T) {
	f := newUninstallFixture(t)
	state := filepath.Join(f.base, "state root")
	t.Setenv("CCMORPH_STATE_DIR", state)
	uninstallAddCore(t, f.config)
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
	if plan.Profiles != 2 || len(plan.ProfileConfs) != 2 {
		t.Fatalf("profiles = %d (%v), want 2", plan.Profiles, plan.ProfileConfs)
	}
	if plan.PriorProfiles != 1 || len(plan.PriorProfileConfs) != 1 {
		t.Fatalf("prior profiles = %d (%v), want 1", plan.PriorProfiles, plan.PriorProfileConfs)
	}
	wantKeychain := []string{"work.api_key", "team.token", "prior.token"}
	if strings.Join(plan.CredentialRefs, ",") != strings.Join(wantKeychain, ",") {
		t.Fatalf("credential refs = %v, want %v", plan.CredentialRefs, wantKeychain)
	}

	code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Darwin")
	if code != 0 {
		t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
	}
	uninstallRequireLine(t, out, "  "+state+"  (2 profiles, their credentials and session history)")
	uninstallRequireLine(t, out, "  "+f.config+"  (the installed code, and 1 profile(s), their credentials and session history, from before the state root was redirected)")
	uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a work.api_key")
	uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a team.token")
	uninstallRequireLine(t, out, "  security delete-generic-password -s ccmorph -a prior.token")
	uninstallRejectContains(t, out, "legacy ccmorph block")
	if readInstallFile(t, rcPath) != rcBody {
		t.Fatalf(".zshrc was edited")
	}
	if readInstallFile(t, filepath.Join(state, "local.sh")) != "export STATE_LOCAL=1\n" {
		t.Fatalf("state local.sh was touched")
	}
	if readInstallFile(t, filepath.Join(f.config, "local.sh")) != "export CODE_LOCAL=1\n" {
		t.Fatalf("prior local.sh was touched")
	}
	uninstallRejectContains(t, out, "  "+state+"  (0 profiles")
}

func TestUninstallRootsSymlinkChainsAndNotes(t *testing.T) {
	t.Run("live chain names target and stays note", func(t *testing.T) {
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
		target := filepath.Join(f.base, "elsewhere", "data")
		writeInstallFile(t, filepath.Join(target, "team.conf"), "type=sub\n", 0o600)
		hop := filepath.Join(f.base, "hop")
		link := filepath.Join(f.base, "state-link")
		if err := os.Symlink(target, hop); err != nil {
			t.Fatalf("symlink hop: %v", err)
		}
		if err := os.Symlink(hop, link); err != nil {
			t.Fatalf("symlink state: %v", err)
		}
		t.Setenv("CCMORPH_STATE_DIR", link)
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatalf("resolve target: %v", err)
		}

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "  "+real+"  (1 profiles, their credentials and session history)")
		uninstallRequireLine(t, out, link+" is a symlink to "+real+" and stays: it is yours to remove.")
		uninstallRequireLine(t, out, "  rm -rf "+real+" "+f.config)
		if strings.Contains(out, "  rm -rf "+link) {
			t.Fatalf("rm line names symlink instead of target:\n%s", out)
		}
		if readInstallFile(t, filepath.Join(target, "team.conf")) != "type=sub\n" {
			t.Fatalf("target data was touched")
		}
	})

	t.Run("dangling link keeps normalized spelling without trailing slash", func(t *testing.T) {
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
		want := filepath.Join(f.base, "unmounted", "state")
		link := filepath.Join(f.base, "state-link")
		if err := os.Symlink(want, link); err != nil {
			t.Fatalf("symlink state: %v", err)
		}
		t.Setenv("CCMORPH_STATE_DIR", link+"/")

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, link+" is a symlink to "+want+", which does not exist now: nothing there is counted above, and the rm removes only the link.")
		uninstallRequireLine(t, out, "  rm -rf "+link+" "+f.config)
		if strings.Contains(out, "  rm -rf "+link+"/") {
			t.Fatalf("rm line kept a trailing slash on a dangling link:\n%s", out)
		}
		ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
		if err != nil {
			t.Fatalf("resolveUninstallContext: %v", err)
		}
		collector := &uninstallCollector{ctx: ctx}
		if got := collector.unlinked(link + "/"); got != link {
			t.Fatalf("unlinked(link+/) = %q, want normalized %q", got, link)
		}
		if len(collector.links) != 1 || !strings.Contains(collector.links[0], link+" is a symlink to "+want) {
			t.Fatalf("unlinked(link+/) notes = %q", collector.links)
		}
	})

	t.Run("unreadable target is named unread and not counted", func(t *testing.T) {
		f := newUninstallFixture(t)
		uninstallAddCore(t, f.config)
		locked := filepath.Join(f.base, "locked")
		data := filepath.Join(locked, "state")
		writeInstallFile(t, filepath.Join(data, "profiles", "team", "marker"), "x\n", 0o644)
		writeInstallFile(t, filepath.Join(data, "team.conf"), "type=sub\n", 0o600)
		link := filepath.Join(f.base, "state-link")
		if err := os.Symlink(data, link); err != nil {
			t.Fatalf("symlink state: %v", err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatalf("chmod locked: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if installCanExecute(locked) {
			t.Skip("this user reads through mode 000")
		}
		t.Setenv("CCMORPH_STATE_DIR", link)

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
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
		uninstallAddCore(t, f.config)
		usage := filepath.Join(f.home, ".local", "state", "ccmorph")
		usageWant := filepath.Join(f.base, "unmounted", "usage")
		if err := os.MkdirAll(filepath.Dir(usage), 0o755); err != nil {
			t.Fatalf("mkdir usage parent: %v", err)
		}
		if err := os.Symlink(usageWant, usage); err != nil {
			t.Fatalf("symlink usage: %v", err)
		}
		moved := filepath.Join(f.base, "moved-store", "projects")
		writeInstallFile(t, filepath.Join(moved, "session.jsonl"), "{}\n", 0o644)
		historyLink := filepath.Join(paths.ClaudeHome(), "projects")
		if err := os.MkdirAll(paths.ClaudeHome(), 0o755); err != nil {
			t.Fatalf("mkdir claude home: %v", err)
		}
		if err := os.Symlink(moved, historyLink); err != nil {
			t.Fatalf("symlink history: %v", err)
		}
		realMoved, err := filepath.EvalSymlinks(moved)
		if err != nil {
			t.Fatalf("resolve moved store: %v", err)
		}

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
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
			t.Fatalf("symlink projects: %v", err)
		}
		realClaude, err := filepath.EvalSymlinks(claude)
		if err != nil {
			t.Fatalf("resolve claude home: %v", err)
		}

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
		}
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

		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q\n%s", code, errOut, out)
		}
		uninstallRequireLine(t, out, "Removed "+filepath.Join(f.bin, "ccmorph")+".")
		uninstallRequireContains(t, out, "  "+f.config+"  (1 profiles, their credentials and session history)")
		assertNoFile(t, filepath.Join(f.bin, "ccmorph"))
		if readInstallFile(t, filepath.Join(f.config, "work.conf")) != "type=sub\n" {
			t.Fatalf("profile was touched")
		}
	})

	t.Run("parse accepts --uninstall", func(t *testing.T) {
		got, err := parseInstallArgs([]string{"--uninstall", "--os", "Darwin"})
		if err != nil {
			t.Fatalf("parseInstallArgs: %v", err)
		}
		if !got.uninstall || got.osName != "Darwin" || got.arch != runtime.GOARCH {
			t.Fatalf("parsed args = %#v", got)
		}
		plain, err := parseInstallArgs(nil)
		if err != nil {
			t.Fatalf("parseInstallArgs(nil): %v", err)
		}
		if plain.uninstall {
			t.Fatalf("default uninstall = true, want false")
		}
	})

	t.Run("bad arguments still exit 2 before touching the command", func(t *testing.T) {
		f := newUninstallFixture(t)
		command := filepath.Join(f.bin, "ccmorph")
		writeInstallFile(t, command, "#!/bin/sh\nexit 0\n", 0o755)
		for _, args := range [][]string{
			{"--uninstall", "--bogus"},
			{"--uninstall", "positional"},
		} {
			code, out, errOut := uninstallRunInstallMain(t, args...)
			if code != 2 {
				t.Fatalf("InstallMain(%v) = %d, want 2", args, code)
			}
			if out != "" {
				t.Fatalf("InstallMain(%v) stdout = %q, want empty", args, out)
			}
			if !strings.HasPrefix(errOut, "ccmorph install: ") {
				t.Fatalf("InstallMain(%v) stderr = %q", args, errOut)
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
		code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "MINGW64_NT-10.0")
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if out != "" {
			t.Fatalf("stdout = %q, want empty", out)
		}
		if errOut != want {
			t.Fatalf("stderr = %q, want %q", errOut, want)
		}
		if readInstallFile(t, command) != "#!/bin/sh\nexit 0\n" {
			t.Fatalf("command was touched on Windows refusal")
		}
	})
}

func TestUninstallOverridePreservesSymlinkDotDotAndTrailingSlashes(t *testing.T) {
	// Mirrors tests/install_test.zsh:1374-1412: alias -> actual/child,
	// ~/.claude -> state -> native, CCMORPH_STATE_DIR=alias/../state{,/,/.}.
	// Physical kernel resolution selects actual/state; lexical filepath.Clean
	// would collapse alias/.. and misidentify the ~/.claude hop link `state`.
	for _, suffix := range []string{"alias/../state", "alias/../state/", "alias/../state/."} {
		t.Run(suffix, func(t *testing.T) {
			f := newUninstallFixture(t)
			actualChild := filepath.Join(f.base, "actual", "child")
			actualState := filepath.Join(f.base, "actual", "state")
			native := filepath.Join(f.base, "native")
			if err := os.MkdirAll(actualChild, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(actualState, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(native, 0o755); err != nil {
				t.Fatal(err)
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
			alias := filepath.Join(f.base, "alias")
			if err := os.Symlink(actualChild, alias); err != nil {
				t.Fatal(err)
			}

			override := f.base + "/" + suffix
			t.Setenv("CCMORPH_STATE_DIR", override)

			ctx, err := resolveUninstallContext(installArgs{osName: "Linux"})
			if err != nil {
				t.Fatalf("resolveUninstallContext: %v", err)
			}
			plan := discoverUninstall(ctx)
			if plan.Profiles != 1 {
				t.Fatalf("Profiles = %d, want 1 (from actual/state, not native)", plan.Profiles)
			}
			wantResolved, err := filepath.EvalSymlinks(actualState)
			if err != nil {
				t.Fatal(err)
			}
			if plan.StateRootResolved != wantResolved {
				t.Fatalf("StateRootResolved = %q, want %q", plan.StateRootResolved, wantResolved)
			}
			if len(plan.Links) != 0 {
				t.Fatalf("Links = %v, want empty (actual/state is a directory, not the ~/.claude hop link)", plan.Links)
			}
			wantNamed := strings.TrimSuffix(override, "/.")
			if plan.Named != wantNamed {
				t.Fatalf("Named = %q, want %q", plan.Named, wantNamed)
			}
			if len(plan.Rm) == 0 || plan.Rm[0] != wantNamed {
				t.Fatalf("Rm = %v, want first operand %q", plan.Rm, wantNamed)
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
		xdg := filepath.Join(f.base, "xdg")
		st := filepath.Join(f.base, "st")
		if err := os.MkdirAll(xdg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(st, 0o755); err != nil {
			t.Fatal(err)
		}
		claudeDir := filepath.Join(f.home, ".claude")
		if err := os.MkdirAll(claudeDir, 0o755); err != nil {
			t.Fatal(err)
		}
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
			t.Fatalf("resolveUninstallContext: %v", err)
		}
		plan := discoverUninstall(ctx)
		wantCfgLink := filepath.Join(xdg, "ccmorph")
		wantStLink := filepath.Join(st, "ccmorph")
		if plan.Named != wantCfgLink {
			t.Fatalf("Named = %q, want %q", plan.Named, wantCfgLink)
		}
		if plan.StateNamed != wantStLink {
			t.Fatalf("StateNamed = %q, want %q", plan.StateNamed, wantStLink)
		}
	})
}
