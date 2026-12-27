package cli

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

func installTestWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func installTestFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read dir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestInstallLayoutRoots(t *testing.T) {
	base := t.TempDir()
	realSource := filepath.Join(base, "real-source")
	installTestWrite(t, filepath.Join(realSource, "install.sh"), "#!/bin/sh\n", 0o755)
	if err := os.Symlink(realSource, filepath.Join(base, "source-alias")); err != nil {
		t.Fatal(err)
	}
	scriptAlias := filepath.Join(base, "source-alias", "install.sh")
	if err := os.Symlink(scriptAlias, filepath.Join(base, "install-link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	home := filepath.Join(base, "home with space")
	xdg := filepath.Join(base, "xdg-root")

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("CCMORPH_STATE_DIR", filepath.Join(base, "state-only"))
	layout, err := ResolveInstallLayout(filepath.Join(base, "install-link"))
	if err != nil {
		t.Fatalf("ResolveInstallLayout: %v", err)
	}
	if want := paths.Resolve(realSource); layout.SourceRoot != want {
		t.Fatalf("SourceRoot = %q, want %q", layout.SourceRoot, want)
	}
	if got, want := InstallSourceRoot("./source-alias/install.sh"), paths.Resolve(realSource); got != want {
		t.Fatalf("relative script SourceRoot = %q, want %q", got, want)
	}
	if got, want := InstallSourceRoot(scriptAlias), paths.Resolve(realSource); got != want {
		t.Fatalf("symlinked script SourceRoot = %q, want %q", got, want)
	}
	if want := xdg + "/ccmorph"; layout.ConfigRoot != want {
		t.Fatalf("ConfigRoot = %q, want %q", layout.ConfigRoot, want)
	}
	if want := home + "/.local/bin"; layout.BinRoot != want {
		t.Fatalf("BinRoot = %q, want %q", layout.BinRoot, want)
	}

	t.Setenv("XDG_CONFIG_HOME", xdg+"/")
	if got, want := InstallConfigRoot(), xdg+"//ccmorph"; got != want {
		t.Fatalf("trailing-slash ConfigRoot = %q, want literal %q", got, want)
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	if got, want := InstallConfigRoot(), home+"/.config/ccmorph"; got != want {
		t.Fatalf("fallback ConfigRoot = %q, want %q", got, want)
	}
	if got, want := InstallBinRoot(), home+"/.local/bin"; got != want {
		t.Fatalf("fallback BinRoot = %q, want %q (spaces stay intact)", got, want)
	}

	t.Setenv("HOME", "")
	if _, err := ResolveInstallLayout(filepath.Join(base, "install-link")); err == nil || !strings.Contains(err.Error(), "cannot resolve the config directory") {
		t.Fatalf("unset HOME/XDG_CONFIG_HOME error = %v, want refusal", err)
	}
	if _, err := ResolveInstallLayout(""); err == nil || !strings.Contains(err.Error(), "no installer path") {
		t.Fatalf("empty installer path error = %v, want refusal", err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", home)
	if err := os.Unsetenv("HOME"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveInstallLayout(filepath.Join(base, "install-link")); err == nil || !strings.Contains(err.Error(), "cannot resolve the bin directory") {
		t.Fatalf("XDG set with unset HOME error = %v, want bin refusal", err)
	}
	if _, ok := os.LookupEnv("HOME"); ok {
		t.Fatal("ResolveInstallLayout resolved HOME from the account home and re-exported it")
	}
	if got := InstallBinRoot(); got != "" {
		t.Fatalf("InstallBinRoot with HOME unset = %q, want empty", got)
	}
	if _, ok := os.LookupEnv("HOME"); ok {
		t.Fatal("InstallBinRoot re-exported HOME")
	}
}

func TestInstallPlatformArtifact(t *testing.T) {
	t.Run("platform-specific preferred and plain fallback", func(t *testing.T) {
		src := t.TempDir()
		libexec := filepath.Join(src, "libexec")
		plain := filepath.Join(libexec, "ccmorph-core")
		specific := filepath.Join(libexec, "ccmorph-core-linux-amd64")
		installTestWrite(t, plain, "plain\n", 0o755)
		if got, err := InstallCoreArtifact(src, "Linux", "x86_64"); err != nil || got != plain {
			t.Fatalf("plain selection = %q, %v; want %q", got, err, plain)
		}
		installTestWrite(t, specific, "specific\n", 0o755)
		if got, err := InstallCoreArtifact(src, "Linux", "x86_64"); err != nil || got != specific {
			t.Fatalf("platform selection = %q, %v; want %q", got, err, specific)
		}
		if got := InstallPlatformArtifact(src, "ccmorph-core", "linux", "aarch64"); got != plain {
			t.Fatalf("aarch64 fallback = %q, want plain %q", got, plain)
		}
		arm := filepath.Join(libexec, "ccmorph-core-linux-arm64")
		installTestWrite(t, arm, "arm\n", 0o755)
		if got := InstallPlatformArtifact(src, "ccmorph-core", "linux", "aarch64"); got != arm {
			t.Fatalf("aarch64 mapping = %q, want %q", got, arm)
		}
	})

	t.Run("non-executable platform file falls through to plain", func(t *testing.T) {
		src := t.TempDir()
		libexec := filepath.Join(src, "libexec")
		plain := filepath.Join(libexec, "ccmorph-core")
		platform := filepath.Join(libexec, "ccmorph-core-linux-amd64")
		installTestWrite(t, plain, "plain\n", 0o755)
		installTestWrite(t, platform, "not exec\n", 0o644)
		if got, err := InstallCoreArtifact(src, "linux", "amd64"); err != nil || got != plain {
			t.Fatalf("non-exec platform selection = %q, %v; want %q", got, err, plain)
		}
		if os.Geteuid() != 0 {
			// Owner bits apply to this process, so group/other x bits do not
			// make the file executable for the installer (shell -x / X_OK).
			if err := os.Chmod(platform, 0o011); err != nil {
				t.Fatal(err)
			}
			if got, err := InstallCoreArtifact(src, "linux", "amd64"); err != nil || got != plain {
				t.Fatalf("owner-non-exec platform selection = %q, %v; want %q", got, err, plain)
			}
		}
	})

	t.Run("missing core refuses without building", func(t *testing.T) {
		src := t.TempDir()
		libexec := filepath.Join(src, "libexec")
		if err := os.MkdirAll(libexec, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBin := filepath.Join(t.TempDir(), "bin")
		marker := filepath.Join(t.TempDir(), "invoked")
		for _, tool := range []string{"make", "go"} {
			installTestWrite(t, filepath.Join(fakeBin, tool),
				"#!/bin/sh\nprintf '%s\\n' \"$0\" >> "+marker+"\nexit 0\n", 0o755)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		core, err := InstallCoreArtifact(src, "Linux", "x86_64")
		if err == nil || core != "" {
			t.Fatalf("missing core = %q, %v; want refusal", core, err)
		}
		want := "No ccmorph-core binary for linux-amd64 beside this installer.\n" +
			"  From a checkout: run 'make shim' (needs Go), then re-run ./install.sh.\n" +
			"  Otherwise install a release: it ships the binary for your platform.\n" +
			"  Nothing was changed."
		if err.Error() != want {
			t.Fatalf("missing core error = %q, want %q", err.Error(), want)
		}
		var missing *InstallMissingCoreError
		if !errors.As(err, &missing) || missing.OS != "linux" || missing.Arch != "amd64" {
			t.Fatalf("missing core error type = %#v, want normalized linux/amd64", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("build tool invoked while selecting a missing core: %v", statErr)
		}
		if entries := installTestFiles(t, libexec); len(entries) != 0 {
			t.Fatalf("libexec changed after missing-core selection: %v", entries)
		}
		if _, statErr := os.Stat(filepath.Join(libexec, "ccmorph-core")); !os.IsNotExist(statErr) {
			t.Fatalf("missing core was created: %v", statErr)
		}
	})

	t.Run("host selection and optional driver", func(t *testing.T) {
		src := t.TempDir()
		libexec := filepath.Join(src, "libexec")
		hostCore := filepath.Join(libexec, "ccmorph-core-"+runtime.GOOS+"-"+runtime.GOARCH)
		installTestWrite(t, hostCore, "core\n", 0o755)
		if got, err := InstallCoreArtifactHost(src); err != nil || got != hostCore {
			t.Fatalf("host core = %q, %v; want %q", got, err, hostCore)
		}
		plainDriver := filepath.Join(libexec, "ccmorph-driver-agy")
		installTestWrite(t, plainDriver, "driver\n", 0o755)
		if got := InstallDriverArtifactHost(src); got != plainDriver {
			t.Fatalf("host plain driver = %q, want %q", got, plainDriver)
		}
		hostDriver := filepath.Join(libexec, "ccmorph-driver-agy-"+runtime.GOOS+"-"+runtime.GOARCH)
		installTestWrite(t, hostDriver, "driver platform\n", 0o755)
		if got := InstallDriverArtifactHost(src); got != hostDriver {
			t.Fatalf("host platform driver = %q, want %q", got, hostDriver)
		}
		if err := os.Remove(hostDriver); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(plainDriver); err != nil {
			t.Fatal(err)
		}
		if got := InstallDriverArtifactHost(src); got != "" {
			t.Fatalf("missing driver = %q, want empty", got)
		}
	})
}

func TestInstallManifestAndPriorSnapshot(t *testing.T) {
	t.Run("manifest is the explicit install allowlist", func(t *testing.T) {
		want := []InstallManifestEntry{
			{Rel: "install.sh", Executable: true},
			{Rel: "share/usage-export", Executable: true},
			{Rel: "share/model-catalogue.json"},
			{Rel: "share/drivers/agy.json"},
			{Rel: "share/benchmarks.json"},
			{Rel: "share/window-sources.json"},
			{Rel: "share/provider-presets.tsv"},
			{Rel: "share/claude-plugin/.claude-plugin/plugin.json"},
			{Rel: "share/claude-plugin/commands/hop.md"},
			{Rel: "share/claude-plugin/commands/profile.md"},
			{Rel: "share/claude-plugin/hooks/hooks.json"},
			{Rel: "share/claude-plugin-router/.claude-plugin/plugin.json"},
			{Rel: "share/claude-plugin-router/hooks/hooks.json"},
			{Rel: "share/claude-plugin-router/skills/router/SKILL.md"},
			{Rel: "share/zsh/site-functions/_ccmorph"},
			{Rel: "share/local.sh.example", DestRel: "local.sh.example"},
			{Rel: "share/profile.conf.example", DestRel: "profile.conf.example"},
		}
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("cannot locate test source")
		}
		repo := filepath.Dir(filepath.Dir(file))
		script, err := os.ReadFile(filepath.Join(repo, "install.sh"))
		if err != nil {
			t.Fatalf("read install.sh: %v", err)
		}
		text := string(script)
		if strings.Contains(text, "EXECUTABLES=") || strings.Contains(text, "DATA_FILES=") {
			t.Fatal("install.sh still carries a shell manifest list; Go owns the allowlist")
		}
		got := InstallManifest()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("InstallManifest() = %#v, want %#v", got, want)
		}
		seen := make(map[string]bool)
		for _, entry := range got {
			if seen[entry.Rel] {
				t.Fatalf("duplicate manifest entry %q", entry.Rel)
			}
			seen[entry.Rel] = true
			if !paths.IsFile(filepath.Join(repo, entry.Rel)) {
				t.Fatalf("manifest entry %q is missing from the source tree", entry.Rel)
			}
		}
		if seen["bin/ccmorph"] || seen["libexec/ccmorph-core"] {
			t.Fatalf("manifest includes a linked or artifact binary: %#v", got)
		}
		got[0].Rel = "mutated"
		if InstallManifest()[0].Rel != "install.sh" {
			t.Fatal("InstallManifest returned shared storage")
		}
	})

	t.Run("prior version and fallback", func(t *testing.T) {
		cfg := t.TempDir()
		if got := InstallPriorVersion(cfg); got != "" {
			t.Fatalf("empty config version = %q, want empty", got)
		}
		core := filepath.Join(cfg, "libexec", "ccmorph-core")
		installTestWrite(t, core, "#!/bin/sh\nprintf 'ccmorph 1.2.3\\n\\n'\n", 0o755)
		if got := InstallPriorVersion(cfg); got != "1.2.3" {
			t.Fatalf("core version = %q, want 1.2.3", got)
		}
		script := filepath.Join(cfg, "lib", "ccmorph.sh")
		installTestWrite(t, script, "#!/bin/sh\n# header\n_CCMORPH_VERSION=\"0.5.0\"\n_CCMORPH_VERSION=\"0.4.0\"\n", 0o644)
		installTestWrite(t, core, "#!/bin/sh\nprintf 'ccmorph 9.9.9\\n'\nexit 1\n", 0o755)
		if got := InstallPriorVersion(cfg); got != "0.5.0" {
			t.Fatalf("failed core fallback = %q, want 0.5.0", got)
		}
		installTestWrite(t, core, "#!/bin/sh\nprintf 'ccmorph \\n'\n", 0o755)
		if got := InstallPriorVersion(cfg); got != "0.5.0" {
			t.Fatalf("empty version fallback = %q, want 0.5.0", got)
		}
		installTestWrite(t, core, "#!/bin/sh\nprintf 'ccmorph 8.8.8\\n'\n", 0o755)
		if err := os.Chmod(core, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := InstallPriorVersion(cfg); got != "0.5.0" {
			t.Fatalf("non-executable core fallback = %q, want 0.5.0", got)
		}
		installTestWrite(t, script, "_CCMORPH_VERSION_OTHER=1\n", 0o644)
		if got := InstallPriorVersion(cfg); got != "" {
			t.Fatalf("script without version = %q, want empty", got)
		}
	})

	t.Run("prior profiles and snapshot", func(t *testing.T) {
		cfg := t.TempDir()
		if snap := ReadInstallSnapshot(cfg); snap.PriorVersion != "" || snap.PriorProfiles != 0 || snap.IsUpdate {
			t.Fatalf("empty snapshot = %#v, want zero", snap)
		}
		installTestWrite(t, filepath.Join(cfg, "one.conf"), "model=opus\n", 0o600)
		shared := filepath.Join(t.TempDir(), "shared")
		installTestWrite(t, shared, "model=sonnet\n", 0o600)
		if err := os.Symlink(shared, filepath.Join(cfg, "two.conf")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(cfg, "broken.conf")); err != nil {
			t.Fatal(err)
		}
		installTestWrite(t, filepath.Join(cfg, ".hidden.conf"), "model=haiku\n", 0o600)
		if err := os.Mkdir(filepath.Join(cfg, "dir.conf"), 0o755); err != nil {
			t.Fatal(err)
		}
		installTestWrite(t, filepath.Join(cfg, "ignored.conf.bak"), "x\n", 0o600)
		if got := InstallPriorProfiles(cfg); got != 3 {
			t.Fatalf("InstallPriorProfiles = %d, want 3 (one, symlink target, directory; hidden/broken ignored)", got)
		}
		snap := ReadInstallSnapshot(cfg)
		if snap.PriorVersion != "" || snap.PriorProfiles != 3 || !snap.IsUpdate {
			t.Fatalf("profile-only snapshot = %#v", snap)
		}
		installTestWrite(t, filepath.Join(cfg, "libexec", "ccmorph-core"), "#!/bin/sh\nprintf 'ccmorph 2.0.0\\n'\n", 0o755)
		snap = ReadInstallSnapshot(cfg)
		if snap.PriorVersion != "2.0.0" || snap.PriorProfiles != 3 || !snap.IsUpdate {
			t.Fatalf("version snapshot = %#v", snap)
		}
	})

	t.Run("snapshot update flag with version only", func(t *testing.T) {
		cfg := t.TempDir()
		installTestWrite(t, filepath.Join(cfg, "libexec", "ccmorph-core"), "#!/bin/sh\nprintf 'ccmorph 3.1.0\\n'\n", 0o755)
		snap := ReadInstallSnapshot(cfg)
		if snap.PriorVersion != "3.1.0" || snap.PriorProfiles != 0 || !snap.IsUpdate {
			t.Fatalf("version-only snapshot = %#v", snap)
		}
	})
}
