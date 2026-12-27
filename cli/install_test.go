package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func installBool(v bool) *bool { return &v }

func writeInstallFile(t *testing.T, path, body string, mode os.FileMode) {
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

func writeInstallStub(t *testing.T, path string) {
	t.Helper()
	writeInstallFile(t, path, "#!/bin/sh\nprintf '%s\\n' \"$0\" >> \"$CCMORPH_TEST_STUB_LOG\" 2>/dev/null\nexit 0\n", 0o755)
}

func installCoreScript(version string, failSecure bool) string {
	secure := `  {
    printf 'argv:'
    for arg in "$@"; do printf ' <%s>' "$arg"; done
    printf '\n'
    printf 'STATE=%s\nLIB=%s\n' "$CCMORPH_STATE_DIR" "$CCMORPH_LIB_DIR"
  } > "$CCMORPH_TEST_MARKER"
  exit 0`
	if failSecure {
		secure = "  exit 9"
	}
	return `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf 'ccmorph %s\n' '` + version + `'
  exit 0
fi
if [ "$1" = "_secure" ] || { [ "$1" = "ccmorph" ] && [ "$2" = "_secure" ]; }; then
` + secure + `
fi
exit 0
`
}

func populateInstallSource(t *testing.T, src, coreVersion string, failSecure bool) {
	t.Helper()
	for _, entry := range InstallManifest() {
		body := "# " + entry.Rel + "\n"
		mode := os.FileMode(0o644)
		if entry.Executable {
			body = "#!/bin/sh\n# " + entry.Rel + "\n"
			mode = 0o755
		}
		writeInstallFile(t, filepath.Join(src, entry.Rel), body, mode)
	}
	writeInstallFile(t, filepath.Join(src, "lib", "ccmorph.sh"), "_CCMORPH_VERSION=\"0.0.0\"\n", 0o644)
	writeInstallFile(t, filepath.Join(src, "libexec", "ccmorph-core"), installCoreScript(coreVersion, failSecure), 0o755)
}

type installFixture struct {
	base      string
	src       string
	home      string
	config    string
	bin       string
	helperBin string
	marker    string
	osName    string
	arch      string
}

func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	base := t.TempDir()
	return newInstallFixtureAt(t, base, "Linux", "x86_64")
}

func newInstallFixtureAt(t *testing.T, base, osName, arch string) *installFixture {
	t.Helper()
	f := &installFixture{
		base:      base,
		src:       filepath.Join(base, "source root with space"),
		home:      filepath.Join(base, "home with space"),
		helperBin: filepath.Join(base, "helper bin"),
		marker:    filepath.Join(base, "secure marker"),
		osName:    osName,
		arch:      arch,
	}
	f.config = filepath.Join(f.home, ".config", "ccmorph")
	f.bin = filepath.Join(f.home, ".local", "bin")
	populateInstallSource(t, f.src, "2.0.0", false)
	for _, tool := range []string{"claude", "cliproxyapi", "fzf"} {
		writeInstallStub(t, filepath.Join(f.helperBin, tool))
	}
	f.setEnv(t)
	return f
}

func (f *installFixture) setEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PATH", f.helperBin)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("FPATH", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("CCMORPH_LIB_DIR", "")
	t.Setenv("CCMORPH_TEST_MARKER", f.marker)
}

func (f *installFixture) args() []string {
	return []string{"--source-root", f.src, "--os", f.osName, "--arch", f.arch}
}

func (f *installFixture) install(t *testing.T) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := InstallMain(f.args(), strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func readInstallFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists, want absent (err=%v)", path, err)
	}
}

func TestInstallMainArgumentParsing(t *testing.T) {
	t.Run("defaults and both flag forms", func(t *testing.T) {
		got, err := parseInstallArgs(nil)
		if err != nil {
			t.Fatalf("parseInstallArgs(nil): %v", err)
		}
		if got.sourceRoot != "" || got.osName != runtime.GOOS || got.arch != runtime.GOARCH {
			t.Fatalf("defaults = %#v", got)
		}
		got, err = parseInstallArgs([]string{"--source-root", "/a", "--os", "Linux", "--arch", "x86_64"})
		if err != nil {
			t.Fatalf("space form: %v", err)
		}
		if got.sourceRoot != "/a" || got.osName != "Linux" || got.arch != "x86_64" {
			t.Fatalf("space form = %#v", got)
		}
		got, err = parseInstallArgs([]string{"--source-root=/b c", "--os=Darwin", "--arch=arm64"})
		if err != nil {
			t.Fatalf("equals form: %v", err)
		}
		if got.sourceRoot != "/b c" || got.osName != "Darwin" || got.arch != "arm64" {
			t.Fatalf("equals form = %#v", got)
		}
		for _, args := range [][]string{
			{"--bogus"},
			{"positional"},
			{"--source-root"},
			{"--os"},
			{"--arch"},
			{"--source-root="},
			{"--os="},
			{"--arch="},
		} {
			if _, err := parseInstallArgs(args); err == nil || !strings.HasPrefix(err.Error(), "ccmorph install: ") {
				t.Errorf("parseInstallArgs(%v) error = %v, want ccmorph install refusal", args, err)
			}
		}
	})

	t.Run("bad arguments exit 2 before any write", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		for _, args := range [][]string{
			{"--bogus"},
			{"extra"},
			{"--source-root"},
			{"--os"},
			{"--arch"},
			{"--source-root="},
			{"--os="},
			{"--arch="},
		} {
			var out, errOut bytes.Buffer
			code := InstallMain(args, strings.NewReader(""), &out, &errOut)
			if code != 2 {
				t.Errorf("InstallMain(%v) = %d, want 2", args, code)
			}
			if out.Len() != 0 {
				t.Errorf("InstallMain(%v) stdout = %q, want empty", args, out.String())
			}
			if !strings.HasPrefix(errOut.String(), "ccmorph install: ") {
				t.Errorf("InstallMain(%v) stderr = %q", args, errOut.String())
			}
		}
		assertNoFile(t, filepath.Join(home, ".config"))
		assertNoFile(t, filepath.Join(home, ".local", "bin"))
	})

	t.Run("Windows names are refused with install.sh wording", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		const want = "ccmorph runs on macOS and Linux, including WSL. On Windows, open a WSL shell and run this again there.\n"
		for _, osName := range []string{"windows", "Windows", "MINGW64_NT-10.0", "msys2", "CYGWIN_NT-10.0"} {
			var out, errOut bytes.Buffer
			code := InstallMain([]string{"--source-root", filepath.Join(base, "src"), "--os", osName, "--arch", "amd64"},
				strings.NewReader(""), &out, &errOut)
			if code != 1 {
				t.Errorf("os %q: code = %d, want 1", osName, code)
			}
			if out.Len() != 0 {
				t.Errorf("os %q: stdout = %q, want empty", osName, out.String())
			}
			if errOut.String() != want {
				t.Errorf("os %q: stderr = %q, want %q", osName, errOut.String(), want)
			}
		}
		assertNoFile(t, filepath.Join(home, ".config"))
		assertNoFile(t, filepath.Join(home, ".local", "bin"))
	})
}

func TestInstallMainSupportsInstallProbe(t *testing.T) {
	t.Run("parser accepts the capability flag", func(t *testing.T) {
		got, err := parseInstallArgs([]string{"--supports-install"})
		if err != nil {
			t.Fatalf("parseInstallArgs: %v", err)
		}
		if !got.supportsInstall || got.uninstall || got.sourceRoot != "" {
			t.Fatalf("parsed = %#v, want only supportsInstall set", got)
		}
		got, err = parseInstallArgs([]string{"--supports-install", "--uninstall", "--os", "Darwin"})
		if err != nil {
			t.Fatalf("parseInstallArgs combined: %v", err)
		}
		if !got.supportsInstall || !got.uninstall || got.osName != "Darwin" {
			t.Fatalf("parsed combined = %#v", got)
		}
		if _, err := parseInstallArgs([]string{"--supports-install", "--bogus"}); err == nil {
			t.Fatal("parseInstallArgs accepted an unknown argument beside --supports-install")
		}
	})

	t.Run("probe exits 0 with no output and no writes", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "missing home")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("CCMORPH_STATE_DIR", "")
		cases := [][]string{
			{"--supports-install"},
			{"--supports-install", "--os", "windows"},
			{"--supports-install", "--uninstall"},
			{"--supports-install", "--source-root", filepath.Join(base, "no source"), "--os", "windows", "--arch", "arm64"},
		}
		for _, args := range cases {
			var out, errOut bytes.Buffer
			code := InstallMain(args, strings.NewReader(""), &out, &errOut)
			if code != 0 {
				t.Errorf("InstallMain(%v) = %d, want 0", args, code)
			}
			if out.Len() != 0 || errOut.Len() != 0 {
				t.Errorf("InstallMain(%v) output = stdout %q stderr %q, want both empty", args, out.String(), errOut.String())
			}
			if _, err := os.Lstat(home); !os.IsNotExist(err) {
				t.Errorf("InstallMain(%v) touched HOME: %v", args, err)
			}
		}
	})

	t.Run("bad arguments beside the probe still exit 2", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		var out, errOut bytes.Buffer
		code := InstallMain([]string{"--supports-install", "--bogus"}, strings.NewReader(""), &out, &errOut)
		if code != 2 {
			t.Fatalf("code = %d, want 2", code)
		}
		if out.Len() != 0 || !strings.HasPrefix(errOut.String(), "ccmorph install: ") {
			t.Fatalf("stdout %q stderr %q", out.String(), errOut.String())
		}
		if _, err := os.Lstat(home); !os.IsNotExist(err) {
			t.Fatalf("bad probe argv touched HOME: %v", err)
		}
	})
}

func TestInstallMainFreshInstallFlow(t *testing.T) {
	f := newInstallFixture(t)
	// Inherited secure variables must be overridden by the installer.
	t.Setenv("CCMORPH_STATE_DIR", "/inherited/state")
	t.Setenv("CCMORPH_LIB_DIR", "/inherited/lib")

	// Dead wiring and retired helpers disappear; the adapter survives.
	writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), "/old/config\n", 0o644)
	writeInstallFile(t, filepath.Join(f.config, "share", "claude-plugin-router", ".mcp.json"), "{}\n", 0o644)
	for _, helper := range []string{"model-window", "settings-compose", "refresh-model-registry", "gateway-shim", "ccmorph-adapter"} {
		writeInstallFile(t, filepath.Join(f.config, "libexec", helper), "#!/bin/sh\n# "+helper+"\n", 0o755)
	}
	// Prefer the platform-specific driver when both exist.
	writeInstallFile(t, filepath.Join(f.src, "libexec", "ccmorph-driver-agy"), "#!/bin/sh\n# plain driver\n", 0o755)
	writeInstallFile(t, filepath.Join(f.src, "libexec", "ccmorph-driver-agy-linux-amd64"), "#!/bin/sh\n# preferred driver\n", 0o755)

	code, out, errOut := f.install(t)
	if code != 0 {
		t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if errOut != "" {
		t.Fatalf("stderr = %q, want empty", errOut)
	}
	for _, entry := range InstallManifest() {
		dst := filepath.Join(f.config, filepath.FromSlash(entry.Dest()))
		src := filepath.Join(f.src, filepath.FromSlash(entry.Rel))
		if got, want := readInstallFile(t, dst), readInstallFile(t, src); got != want {
			t.Errorf("%s content = %q, want %q", entry.Rel, got, want)
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatalf("stat %s: %v", dst, err)
		}
		if entry.Executable && info.Mode()&0o111 == 0 {
			t.Errorf("%s mode = %v, want executable", entry.Rel, info.Mode())
		}
	}
	coreDst := filepath.Join(f.config, "libexec", "ccmorph-core")
	binAtConfig := filepath.Join(f.config, "bin", "ccmorph")
	binLink := filepath.Join(f.bin, "ccmorph")
	coreInfo, err := os.Stat(coreDst)
	if err != nil || coreInfo.Mode()&0o111 == 0 {
		t.Fatalf("core stat = %v, %v; want executable", coreInfo, err)
	}
	configBinInfo, err := os.Stat(binAtConfig)
	if err != nil || !os.SameFile(coreInfo, configBinInfo) {
		t.Fatalf("config bin/ccmorph is not a hardlink to core (err=%v)", err)
	}
	target, err := os.Readlink(binLink)
	if err != nil {
		t.Fatalf("readlink %s: %v", binLink, err)
	}
	if target != binAtConfig {
		t.Errorf("bin symlink target = %q, want %q", target, binAtConfig)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-driver-agy")); !strings.Contains(got, "preferred driver") {
		t.Errorf("driver content = %q, want preferred platform build", got)
	}
	assertNoFile(t, filepath.Join(f.bin, ".ccmorph-libdir"))
	assertNoFile(t, filepath.Join(f.config, "share", "claude-plugin-router", ".mcp.json"))
	for _, helper := range []string{"model-window", "settings-compose", "refresh-model-registry", "gateway-shim"} {
		assertNoFile(t, filepath.Join(f.config, "libexec", helper))
	}
	adapter := filepath.Join(f.config, "libexec", "ccmorph-adapter")
	if got := readInstallFile(t, adapter); !strings.Contains(got, "ccmorph-adapter") {
		t.Errorf("adapter content = %q, want preserved", got)
	}
	if info, err := os.Stat(adapter); err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("adapter mode = %v, %v; want executable", info, err)
	}

	marker := readInstallFile(t, f.marker)
	if !strings.Contains(marker, "argv: <ccmorph> <_secure>") {
		t.Errorf("secure argv marker = %q, want ccmorph _secure", marker)
	}
	if want := "STATE=" + f.config + "\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
	if want := "LIB=" + installResolvePhysical(f.src) + "/lib\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
	wantLine := "Installed infrastructure to " + f.config + " and the ccmorph command to " + f.bin + "\n"
	if !strings.Contains(out, wantLine) {
		t.Errorf("stdout missing %q:\n%s", wantLine, out)
	}
	for _, rc := range []string{".zshrc", ".bashrc", ".bash_profile"} {
		assertNoFile(t, filepath.Join(f.home, rc))
	}
}

func TestInstallMainInPlaceSkipsManifestCopies(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	src := filepath.Join(home, ".config", "ccmorph")
	f := &installFixture{
		base:      base,
		src:       src,
		home:      home,
		config:    src,
		bin:       filepath.Join(home, ".local", "bin"),
		helperBin: filepath.Join(base, "helper"),
		marker:    filepath.Join(base, "marker"),
		osName:    "Linux",
		arch:      "x86_64",
	}
	populateInstallSource(t, src, "2.0.0", false)
	for _, tool := range []string{"claude", "cliproxyapi", "fzf"} {
		writeInstallStub(t, filepath.Join(f.helperBin, tool))
	}
	f.setEnv(t)

	// Make manifest executables non-executable to observe the chmod pass.
	for _, rel := range []string{"install.sh", "share/usage-export"} {
		if err := os.Chmod(filepath.Join(src, filepath.FromSlash(rel)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeInstallFile(t, filepath.Join(src, "libexec", "ccmorph-driver-agy"), "#!/bin/sh\n# driver\n", 0o755)
	// The command already installed beside the source tree, used by _secure.
	writeInstallFile(t, filepath.Join(src, "bin", "ccmorph"), `#!/bin/sh
printf 'argv: <%s>\nSTATE=%s\nLIB=%s\n' "$1" "$CCMORPH_STATE_DIR" "$CCMORPH_LIB_DIR" > "$CCMORPH_TEST_MARKER"
`, 0o755)
	writeInstallFile(t, filepath.Join(src, "libexec", "model-window"), "old\n", 0o755)

	before := map[string]os.FileInfo{}
	for _, entry := range InstallManifest() {
		path := filepath.Join(src, filepath.FromSlash(entry.Rel))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		before[entry.Rel] = info
	}

	code, out, errOut := f.install(t)
	if code != 0 {
		t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, entry := range InstallManifest() {
		path := filepath.Join(src, filepath.FromSlash(entry.Rel))
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before[entry.Rel], after) {
			t.Errorf("%s was recopied in place; inode changed", entry.Rel)
		}
		if entry.Executable && after.Mode()&0o111 == 0 {
			t.Errorf("%s mode = %v, want executable after chmod", entry.Rel, after.Mode())
		}
	}
	for _, rel := range []string{"libexec/ccmorph-core", "libexec/ccmorph-driver-agy"} {
		info, err := os.Stat(filepath.Join(src, rel))
		if err != nil || info.Mode()&0o111 == 0 {
			t.Errorf("%s mode = %v, %v; want executable", rel, info, err)
		}
	}
	link := filepath.Join(f.bin, "ccmorph")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink %s: %v", link, err)
	}
	if want := filepath.Join(src, "bin", "ccmorph"); target != want {
		t.Errorf("bin symlink = %q, want %q", target, want)
	}
	assertNoFile(t, filepath.Join(src, "libexec", "model-window"))
	marker := readInstallFile(t, f.marker)
	if !strings.Contains(marker, "argv: <_secure>") {
		t.Errorf("marker = %q, want _secure run from source bin", marker)
	}
	if want := "STATE=" + src + "\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
	if want := "LIB=" + installResolvePhysical(src) + "/lib\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
}

func TestInstallMainReleaseShapeUsesVersionFileAndPlacedCommand(t *testing.T) {
	base := filepath.Join(t.TempDir(), "space base")
	f := &installFixture{
		base:      base,
		src:       filepath.Join(base, "release root with space"),
		home:      filepath.Join(base, "home with space"),
		helperBin: filepath.Join(base, "helper bin"),
		marker:    filepath.Join(base, "secure marker"),
		osName:    "Linux",
		arch:      "x86_64",
	}
	f.config = filepath.Join(f.home, ".config", "ccmorph")
	f.bin = filepath.Join(f.home, ".local", "bin")
	for _, entry := range InstallManifest() {
		body := "# " + entry.Rel + "\n"
		mode := os.FileMode(0o644)
		if entry.Executable {
			body = "#!/bin/sh\n# " + entry.Rel + "\n"
			mode = 0o755
		}
		writeInstallFile(t, filepath.Join(f.src, filepath.FromSlash(entry.Rel)), body, mode)
	}
	writeInstallFile(t, filepath.Join(f.src, "cli", "version.go"), "package cli\n\nconst Version = \"3.4.5\"\n", 0o644)
	writeInstallFile(t, filepath.Join(f.src, "lib", "ccmorph.sh"), "_CCMORPH_VERSION=\"0.0.0\"\n", 0o644)
	writeInstallFile(t, filepath.Join(f.src, "libexec", "ccmorph-core-linux-amd64"), installCoreScript("3.4.5", false), 0o755)
	assertNoFile(t, filepath.Join(f.src, "libexec", "ccmorph-core"))
	for _, tool := range []string{"claude", "cliproxyapi", "fzf"} {
		writeInstallStub(t, filepath.Join(f.helperBin, tool))
	}
	f.setEnv(t)
	t.Setenv("CCMORPH_STATE_DIR", "/wrong state")
	t.Setenv("CCMORPH_LIB_DIR", "/wrong lib")
	// Prior install gives the banner both versions.
	writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nprintf 'ccmorph 1.0.0\\n'\n", 0o755)

	if got := installSourceVersion(f.src); got != "3.4.5" {
		t.Fatalf("installSourceVersion = %q, want 3.4.5", got)
	}
	code, out, errOut := f.install(t)
	if code != 0 {
		t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "Updating ccmorph 1.0.0 -> 3.4.5\n") {
		t.Errorf("stdout missing update banner:\n%s", out)
	}
	wantInstalled := "Installed infrastructure to " + f.config + " and the ccmorph command to " + f.bin + "\n"
	if !strings.Contains(out, wantInstalled) {
		t.Errorf("stdout missing %q:\n%s", wantInstalled, out)
	}
	marker := readInstallFile(t, f.marker)
	if !strings.Contains(marker, "argv: <_secure>") {
		t.Errorf("marker = %q, want placed command run with _secure", marker)
	}
	if want := "STATE=" + f.config + "\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
	if want := "LIB=" + f.config + "/lib\n"; !strings.Contains(marker, want) {
		t.Errorf("marker = %q, want %q", marker, want)
	}
	if strings.Contains(marker, "/wrong") {
		t.Errorf("marker kept inherited secure env: %q", marker)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core")); got != readInstallFile(t, filepath.Join(f.src, "libexec", "ccmorph-core-linux-amd64")) {
		t.Errorf("installed core is not the platform artifact")
	}
}

func TestInstallMainMissingCoreChangesNothing(t *testing.T) {
	f := newInstallFixture(t)
	if err := os.Remove(filepath.Join(f.src, "libexec", "ccmorph-core")); err != nil {
		t.Fatal(err)
	}
	writeInstallFile(t, filepath.Join(f.config, "local.sh"), "export KEEP=1\n", 0o644)
	writeInstallFile(t, filepath.Join(f.bin, "keep"), "keep\n", 0o644)

	code, out, errOut := f.install(t)
	if code != 1 {
		t.Fatalf("InstallMain = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	wantErr := (&InstallMissingCoreError{OS: "linux", Arch: "amd64"}).Error() + "\n"
	if out != wantErr {
		t.Errorf("stdout = %q, want exact refusal %q", out, wantErr)
	}
	if errOut != "" {
		t.Errorf("stderr = %q, want empty", errOut)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "local.sh")); got != "export KEEP=1\n" {
		t.Errorf("existing local.sh changed to %q", got)
	}
	if got := readInstallFile(t, filepath.Join(f.bin, "keep")); got != "keep\n" {
		t.Errorf("existing bin file changed to %q", got)
	}
	assertNoFile(t, filepath.Join(f.config, "install.sh"))
	assertNoFile(t, f.marker)
}

func TestInstallMainUpdatePreservesStateModesAndHelpers(t *testing.T) {
	f := newInstallFixture(t)
	// Prior installed core outranks the older lib/ccmorph.sh line.
	writeInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-core"), "#!/bin/sh\nprintf 'ccmorph 1.0.0\\n'\n", 0o755)
	writeInstallFile(t, filepath.Join(f.config, "lib", "ccmorph.sh"), "_CCMORPH_VERSION=\"0.9.9\"\n", 0o644)
	writeInstallFile(t, filepath.Join(f.config, "work.conf"), "model=opus\n", 0o600)
	writeInstallFile(t, filepath.Join(f.config, "personal.conf"), "model=sonnet\n", 0o600)
	writeInstallFile(t, filepath.Join(f.config, "local.sh"), "export KEEP=1\n", 0o644)
	catalogue := filepath.Join(f.config, "share", "model-catalogue.json")
	sources := filepath.Join(f.config, "share", "window-sources.json")
	writeInstallFile(t, catalogue, "stale catalogue\n", 0o640)
	writeInstallFile(t, sources, "stale sources\n", 0o620)
	for _, helper := range []string{"model-window", "settings-compose", "refresh-model-registry", "gateway-shim", "ccmorph-adapter"} {
		writeInstallFile(t, filepath.Join(f.config, "libexec", helper), "#!/bin/sh\n# "+helper+"\n", 0o755)
	}
	if err := os.Chmod(catalogue, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sources, 0o620); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := f.install(t)
	if code != 0 {
		t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "Updating ccmorph 1.0.0 -> 2.0.0\n") {
		t.Errorf("stdout missing cross-version banner:\n%s", out)
	}
	if !strings.Contains(out, "Done. Updated ccmorph 1.0.0 -> 2.0.0.\n") {
		t.Errorf("stdout missing updated report:\n%s", out)
	}
	if !strings.Contains(out, "Preserved: 2 profile(s), local.sh overrides\n") {
		t.Errorf("stdout missing preserved report:\n%s", out)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "work.conf")); got != "model=opus\n" {
		t.Errorf("work.conf = %q", got)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "personal.conf")); got != "model=sonnet\n" {
		t.Errorf("personal.conf = %q", got)
	}
	if got := readInstallFile(t, filepath.Join(f.config, "local.sh")); got != "export KEEP=1\n" {
		t.Errorf("local.sh = %q", got)
	}
	if got := readInstallFile(t, catalogue); got != readInstallFile(t, filepath.Join(f.src, "share", "model-catalogue.json")) {
		t.Errorf("catalogue content was not refreshed: %q", got)
	}
	if got := readInstallFile(t, sources); got != readInstallFile(t, filepath.Join(f.src, "share", "window-sources.json")) {
		t.Errorf("window-sources content was not refreshed: %q", got)
	}
	if info, _ := os.Stat(catalogue); info.Mode().Perm() != 0o640 {
		t.Errorf("catalogue mode = %o, want 640", info.Mode().Perm())
	}
	if info, _ := os.Stat(sources); info.Mode().Perm() != 0o620 {
		t.Errorf("window-sources mode = %o, want 620", info.Mode().Perm())
	}
	for _, helper := range []string{"model-window", "settings-compose", "refresh-model-registry", "gateway-shim"} {
		assertNoFile(t, filepath.Join(f.config, "libexec", helper))
	}
	if got := readInstallFile(t, filepath.Join(f.config, "libexec", "ccmorph-adapter")); !strings.Contains(got, "ccmorph-adapter") {
		t.Errorf("adapter not preserved: %q", got)
	}

	t.Run("lib/ccmorph.sh fallback", func(t *testing.T) {
		f2 := newInstallFixture(t)
		writeInstallFile(t, filepath.Join(f2.config, "libexec", "ccmorph-core"), "#!/bin/sh\nexit 2\n", 0o755)
		writeInstallFile(t, filepath.Join(f2.config, "lib", "ccmorph.sh"), "_CCMORPH_VERSION=\"0.5.44\"\n", 0o644)
		code, out, errOut := f2.install(t)
		if code != 0 {
			t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
		}
		if !strings.Contains(out, "Updating ccmorph 0.5.44 -> 2.0.0\n") {
			t.Errorf("stdout missing fallback banner:\n%s", out)
		}
		if !strings.Contains(out, "Done. Updated ccmorph 0.5.44 -> 2.0.0.\n") {
			t.Errorf("stdout missing fallback closing line:\n%s", out)
		}
	})
}

func TestInstallMainCopyModeWarningDoesNotAbort(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	writeInstallFile(t, src, "new bytes\n", 0o644)
	writeInstallFile(t, dst, "old bytes\n", 0o640)
	warning, err := installReplaceFileWith(src, dst, func(string, os.FileMode) error {
		return errors.New("chmod refused")
	})
	if err != nil {
		t.Fatalf("installReplaceFileWith: %v", err)
	}
	wantWarning := "  could not copy the mode of " + dst + " to the updated file"
	if warning != wantWarning {
		t.Fatalf("warning = %q, want %q", warning, wantWarning)
	}
	if got := readInstallFile(t, dst); got != "new bytes\n" {
		t.Errorf("destination = %q, want new bytes", got)
	}
	var out bytes.Buffer
	if code := (&installRun{stdout: &out}).failPlacement(warning, nil); code != 0 {
		t.Fatalf("failPlacement warning code = %d, want 0", code)
	}
	if out.String() != warning+"\n" {
		t.Errorf("warning output = %q, want %q", out.String(), warning+"\n")
	}
}

func TestInstallMainFailuresStopBeforeSuccess(t *testing.T) {
	t.Run("failed placement", func(t *testing.T) {
		f := newInstallFixture(t)
		if err := os.Remove(filepath.Join(f.src, "share", "benchmarks.json")); err != nil {
			t.Fatal(err)
		}
		writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), "/old\n", 0o644)
		code, out, errOut := f.install(t)
		if code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
		want := "ccmorph install: could not place " + filepath.Join(f.config, "share", "benchmarks.json") + "\n"
		if errOut != want {
			t.Errorf("stderr = %q, want %q", errOut, want)
		}
		if strings.Contains(out, "Installed infrastructure") {
			t.Errorf("stdout printed success:\n%s", out)
		}
		assertNoFile(t, f.marker)
		if _, err := os.Lstat(filepath.Join(f.bin, ".ccmorph-libdir")); err != nil {
			t.Errorf("later dead-wiring cleanup ran after placement failure: %v", err)
		}
	})

	t.Run("failed hardlink", func(t *testing.T) {
		f := newInstallFixture(t)
		writeInstallFile(t, filepath.Join(f.config, "bin", "ccmorph", "keep"), "occupied\n", 0o644)
		code, out, errOut := f.install(t)
		if code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
		want := "ccmorph install: could not place " + filepath.Join(f.config, "bin", "ccmorph") + "\n"
		if errOut != want {
			t.Errorf("stderr = %q, want %q", errOut, want)
		}
		if strings.Contains(out, "Installed infrastructure") {
			t.Errorf("stdout printed success:\n%s", out)
		}
		assertNoFile(t, f.marker)
	})

	t.Run("failed symlink", func(t *testing.T) {
		f := newInstallFixture(t)
		writeInstallFile(t, filepath.Join(f.bin, "ccmorph", "keep"), "occupied\n", 0o644)
		writeInstallFile(t, filepath.Join(f.bin, ".ccmorph-libdir"), "/old\n", 0o644)
		code, out, errOut := f.install(t)
		if code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
		want := "ccmorph install: could not place " + filepath.Join(f.bin, "ccmorph") + "\n"
		if errOut != want {
			t.Errorf("stderr = %q, want %q", errOut, want)
		}
		if strings.Contains(out, "Installed infrastructure") {
			t.Errorf("stdout printed success:\n%s", out)
		}
		assertNoFile(t, f.marker)
		if _, err := os.Lstat(filepath.Join(f.bin, ".ccmorph-libdir")); err != nil {
			t.Errorf("later cleanup ran after symlink failure: %v", err)
		}
	})

	t.Run("failed chmod", func(t *testing.T) {
		f := newInstallFixture(t)
		writeInstallFile(t, filepath.Join(f.config, "libexec", "model-window"), "old\n", 0o755)
		var out, errOut bytes.Buffer
		r := &installRun{
			args:                installArgs{sourceRoot: installResolvePhysical(f.src), osName: f.osName, arch: f.arch},
			layout:              InstallLayout{SourceRoot: installResolvePhysical(f.src), ConfigRoot: f.config, BinRoot: f.bin},
			stdin:               strings.NewReader(""),
			stdout:              &out,
			stderr:              &errOut,
			interactiveOverride: installBool(false),
			chmodExecutable: func(path string) error {
				if strings.HasSuffix(path, "/install.sh") || strings.HasSuffix(path, string(filepath.Separator)+"install.sh") {
					return errors.New("ccmorph install: could not place " + path)
				}
				return installAddExecutable(path)
			},
		}
		if code := r.run(); code != 1 {
			t.Fatalf("run = %d, want 1", code)
		}
		want := "ccmorph install: could not place " + filepath.Join(f.config, "install.sh") + "\n"
		if errOut.String() != want {
			t.Errorf("stderr = %q, want %q", errOut.String(), want)
		}
		if strings.Contains(out.String(), "Installed infrastructure") {
			t.Errorf("stdout printed success:\n%s", out.String())
		}
		assertNoFile(t, f.marker)
		if _, err := os.Lstat(filepath.Join(f.config, "libexec", "model-window")); err != nil {
			t.Errorf("later helper cleanup ran after chmod failure: %v", err)
		}
	})

	t.Run("failed secure", func(t *testing.T) {
		f := newInstallFixture(t)
		writeInstallFile(t, filepath.Join(f.src, "libexec", "ccmorph-core"), installCoreScript("2.0.0", true), 0o755)
		writeInstallFile(t, filepath.Join(f.config, "libexec", "model-window"), "old\n", 0o755)
		code, out, errOut := f.install(t)
		if code != 1 {
			t.Fatalf("code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
		}
		if strings.Contains(out, "Installed infrastructure") {
			t.Errorf("stdout printed success:\n%s", out)
		}
		assertNoFile(t, f.marker)
		if _, err := os.Lstat(filepath.Join(f.config, "libexec", "model-window")); err != nil {
			t.Errorf("later helper cleanup ran after _secure failure: %v", err)
		}
	})
}

func TestInstallMainMissingClaudeWritesNothing(t *testing.T) {
	f := newInstallFixture(t)
	emptyBin := filepath.Join(f.base, "no claude bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeInstallStub(t, filepath.Join(emptyBin, "brew"))
	t.Setenv("PATH", emptyBin)
	code, out, errOut := f.install(t)
	if code != 1 {
		t.Fatalf("InstallMain = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if errOut != "" {
		t.Errorf("stderr = %q, want empty", errOut)
	}
	for _, want := range []string{
		"Missing required dependencies:\n",
		"  - claude (Claude Code CLI)\n",
		"Claude Code is not installed or not on the PATH — install it: https://docs.anthropic.com/en/docs/claude-code/setup\n",
		"Install those first, then re-run.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	assertNoFile(t, f.config)
	assertNoFile(t, f.bin)
	assertNoFile(t, f.marker)
}

func TestInstallMainDoesNotExposePublicInstallVerb(t *testing.T) {
	if ownVerbs["install"] {
		t.Error("ownVerbs exposes install; it is internal to ccmorph-core only")
	}
	if _, ok := verbArity["install"]; ok {
		t.Error("verbArity exposes install; it is internal to ccmorph-core only")
	}
	for _, verb := range unboundedVerbs {
		if verb == "install" {
			t.Error("unboundedVerbs exposes install; it is internal to ccmorph-core only")
		}
	}
	for _, verb := range realVerbs {
		if verb == "install" {
			t.Error("realVerbs exposes install; it is internal to ccmorph-core only")
		}
	}
}

func TestInstallAddExecutableRespectsUmask(t *testing.T) {
	cases := []struct {
		name  string
		umask int
		start os.FileMode
		want  os.FileMode
	}{
		{name: "umask 077 adds user exec only", umask: 0o077, start: 0o600, want: 0o700},
		{name: "umask 027 adds user and group exec", umask: 0o027, start: 0o640, want: 0o750},
		{name: "umask 022 adds all exec bits", umask: 0o022, start: 0o644, want: 0o755},
		{name: "umask 077 preserves existing exec bits", umask: 0o077, start: 0o755, want: 0o755},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := syscall.Umask(tc.umask)
			defer syscall.Umask(old)
			p := filepath.Join(t.TempDir(), "tool")
			writeInstallFile(t, p, "#!/bin/sh\n", tc.start)
			if err := installAddExecutable(p); err != nil {
				t.Fatalf("installAddExecutable: %v", err)
			}
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.want {
				t.Fatalf("mode = %04o, want %04o", got, tc.want)
			}
		})
	}

	t.Run("fresh install under umask 077 keeps executable files 0700", func(t *testing.T) {
		f := newInstallFixture(t)
		srcExport := filepath.Join(f.src, "share", "usage-export")
		if err := os.Chmod(srcExport, 0o600); err != nil {
			t.Fatal(err)
		}
		old := syscall.Umask(0o077)
		defer syscall.Umask(old)
		code, out, errOut := f.install(t)
		if code != 0 {
			t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
		}
		info, err := os.Stat(filepath.Join(f.config, "share", "usage-export"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("installed mode = %04o, want 0700", got)
		}
	})
}
