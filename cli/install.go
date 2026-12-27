package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

// installArgs is the parsed form of `ccmorph-core install`: an internal
// entrypoint install.sh's local path hands the source root and platform to.
type installArgs struct {
	sourceRoot      string
	osName          string
	arch            string
	uninstall       bool
	supportsInstall bool
}

// installRun carries one install's inputs and writers. It exists so the
// dependency and hint stages can be exercised without touching a real home.
type installRun struct {
	args                installArgs
	layout              InstallLayout
	stdin               io.Reader
	stdout              io.Writer
	stderr              io.Writer
	snapshot            InstallSnapshot
	newVer              string
	interactiveOverride *bool
	terminalCheck       func(any) bool
	chmodExecutable     func(string) error
}

// InstallMain is the internal `ccmorph-core install` entrypoint. It returns
// the process exit code rather than calling os.Exit so tests can drive it.
func InstallMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return installMainWith(args, stdin, stdout, stderr, nil)
}

// installMainWith is InstallMain with an optional interactive override for
// tests; production passes nil and asks whether stdin and stderr are terminals.
func installMainWith(args []string, stdin io.Reader, stdout, stderr io.Writer, interactive *bool) int {
	opts, err := parseInstallArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	// Capability probe for install.sh's installed-core fallback: answer before
	// touching the platform, filesystem, or uninstall/install paths.
	if opts.supportsInstall {
		return 0
	}
	if installIsWindowsOS(opts.osName) {
		fmt.Fprintln(stderr, "ccmorph runs on macOS and Linux, including WSL. On Windows, open a WSL shell and run this again there.")
		return 1
	}
	if opts.uninstall {
		return runUninstall(opts, stdout, stderr, guardUninstallPlan)
	}
	layout, err := installResolveLayout(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	opts.sourceRoot = layout.SourceRoot
	r := &installRun{
		args:                opts,
		layout:              layout,
		stdin:               stdin,
		stdout:              stdout,
		stderr:              stderr,
		interactiveOverride: interactive,
	}
	return r.run()
}

func parseInstallArgs(args []string) (installArgs, error) {
	opts := installArgs{osName: runtime.GOOS, arch: runtime.GOARCH}
	sourceSet, osSet, archSet := false, false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--uninstall":
			opts.uninstall = true
		case arg == "--supports-install":
			opts.supportsInstall = true
		case arg == "--source-root":
			i++
			if i >= len(args) {
				return opts, fmt.Errorf("ccmorph install: --source-root requires a value")
			}
			opts.sourceRoot, sourceSet = args[i], true
		case strings.HasPrefix(arg, "--source-root="):
			opts.sourceRoot, sourceSet = strings.TrimPrefix(arg, "--source-root="), true
		case arg == "--os":
			i++
			if i >= len(args) {
				return opts, fmt.Errorf("ccmorph install: --os requires a value")
			}
			opts.osName, osSet = args[i], true
		case strings.HasPrefix(arg, "--os="):
			opts.osName, osSet = strings.TrimPrefix(arg, "--os="), true
		case arg == "--arch":
			i++
			if i >= len(args) {
				return opts, fmt.Errorf("ccmorph install: --arch requires a value")
			}
			opts.arch, archSet = args[i], true
		case strings.HasPrefix(arg, "--arch="):
			opts.arch, archSet = strings.TrimPrefix(arg, "--arch="), true
		default:
			return opts, fmt.Errorf("ccmorph install: unknown argument %q", arg)
		}
	}
	if sourceSet && opts.sourceRoot == "" {
		return opts, fmt.Errorf("ccmorph install: --source-root requires a non-empty value")
	}
	if osSet && opts.osName == "" {
		return opts, fmt.Errorf("ccmorph install: --os requires a non-empty value")
	}
	if archSet && opts.arch == "" {
		return opts, fmt.Errorf("ccmorph install: --arch requires a non-empty value")
	}
	return opts, nil
}

func installIsWindowsOS(osName string) bool {
	name := strings.ToLower(osName)
	return name == "windows" || strings.HasPrefix(name, "mingw") ||
		strings.HasPrefix(name, "msys") || strings.HasPrefix(name, "cygwin")
}

func installResolveLayout(opts installArgs) (InstallLayout, error) {
	source := opts.sourceRoot
	if source == "" {
		source = installExecutableSourceRoot()
	}
	if source == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the source root: no --source-root and no install directory beside the executable")
	}
	configRoot := InstallConfigRoot()
	if configRoot == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the config directory: XDG_CONFIG_HOME and HOME are unset")
	}
	binRoot := InstallBinRoot()
	if binRoot == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the bin directory: HOME is unset")
	}
	return InstallLayout{
		SourceRoot: installResolvePhysical(source),
		ConfigRoot: configRoot,
		BinRoot:    binRoot,
	}, nil
}

// installExecutableSourceRoot finds the source root when an install core is
// invoked without --source-root: an installed or checkout core lives under
// <root>/libexec/ or <root>/bin/.
func installExecutableSourceRoot() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	if physical, err := filepath.EvalSymlinks(exe); err == nil {
		exe = physical
	}
	dir := filepath.Dir(exe)
	switch filepath.Base(dir) {
	case "libexec", "bin":
		return filepath.Dir(dir)
	}
	return ""
}

// installResolvePhysical is the installer's `${path:A}`: absolute with every
// symlink followed when the path exists, kept lexical otherwise.
func installResolvePhysical(path string) string {
	resolved, err := filepath.Abs(path)
	if err != nil {
		resolved = path
	}
	if physical, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = physical
	}
	for len(resolved) > 1 && strings.HasSuffix(resolved, "/") {
		resolved = resolved[:len(resolved)-1]
	}
	return resolved
}

func installPhysicalPath(path string) string {
	if physical, err := filepath.EvalSymlinks(path); err == nil {
		return physical
	}
	return path
}

func installPhysicalConfigPath(configRoot, rel string) string {
	root := configRoot
	if physical, err := filepath.EvalSymlinks(configRoot); err == nil {
		root = physical
	}
	return installJoin(root, rel)
}

// installSourceVersion is install.sh's NEW_VERSION: the source core's own
// --version answer when the plain core is executable, else cli/version.go.
func installSourceVersion(sourceRoot string) string {
	plain := sourceRoot + "/libexec/ccmorph-core"
	if installCanExecute(plain) {
		if version := installCoreVersion(plain); version != "" {
			return version
		}
	}
	data, err := os.ReadFile(sourceRoot + "/cli/version.go")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, `const Version = "`); ok {
			if value, ok := strings.CutSuffix(rest, `"`); ok {
				return value
			}
		}
	}
	return ""
}

var installUmaskMu sync.Mutex

// installCurrentUmask reads the process file mode creation mask without leaving
// it changed. It momentarily installs 0077 rather than 0000 so concurrent
// creators never observe a weaker mask.
func installCurrentUmask() os.FileMode {
	installUmaskMu.Lock()
	defer installUmaskMu.Unlock()
	m := syscall.Umask(0o077)
	syscall.Umask(m)
	return os.FileMode(m)
}

// installAddExecutable mirrors POSIX `chmod +x`: add execute bits not cleared
// by the caller's umask while preserving every bit already set on the file.
func installAddExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return installPlaceError(path)
	}
	bits := os.FileMode(0o111) &^ installCurrentUmask()
	if err := os.Chmod(path, installCopyPermissions(info.Mode())|bits); err != nil {
		return installPlaceError(path)
	}
	return nil
}

func (r *installRun) addExecutable(path string) error {
	if r.chmodExecutable != nil {
		return r.chmodExecutable(path)
	}
	return installAddExecutable(path)
}

// installRemoveFile is install.sh's `rm -f` for a single path: a missing path
// is fine, and a directory is refused rather than removed.
func installRemoveFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ccmorph install: could not remove %s", path)
	}
	if info.IsDir() {
		return fmt.Errorf("ccmorph install: could not remove %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ccmorph install: could not remove %s", path)
	}
	return nil
}

func installSecureEnv(configRoot, secureLib string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CCMORPH_STATE_DIR=") || strings.HasPrefix(kv, "CCMORPH_LIB_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CCMORPH_STATE_DIR="+configRoot, "CCMORPH_LIB_DIR="+secureLib)
}

func (r *installRun) runInstallCommand(argv []string, env []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	// Hand a real terminal straight through (sudo needs it), but never let
	// os/exec's pipe copier drain a non-file stdin and eat later prompt answers.
	if f, ok := r.stdin.(*os.File); ok {
		cmd.Stdin = f
	}
	cmd.Stdout = r.stdout
	cmd.Stderr = r.stderr
	if env != nil {
		cmd.Env = env
	}
	return cmd.Run()
}

var installLayoutDirs = []string{
	"bin",
	"lib",
	"libexec",
	"share/drivers",
	"share/claude-plugin/.claude-plugin",
	"share/claude-plugin/commands",
	"share/claude-plugin/hooks",
	"share/claude-plugin-router/.claude-plugin",
	"share/claude-plugin-router/hooks",
	"share/claude-plugin-router/skills/router",
	"share/zsh/site-functions",
}

func (r *installRun) failPlacement(warning string, err error) int {
	if warning != "" {
		fmt.Fprintln(r.stdout, warning)
	}
	if err != nil {
		fmt.Fprintln(r.stderr, err.Error())
		return 1
	}
	return 0
}

func (r *installRun) run() int {
	sourceRoot := r.layout.SourceRoot
	configRoot := r.layout.ConfigRoot
	binRoot := r.layout.BinRoot

	// Prior state is read before anything is written so the closing report
	// can name what survived.
	r.snapshot = ReadInstallSnapshot(configRoot)
	r.newVer = installSourceVersion(sourceRoot)
	if r.snapshot.IsUpdate {
		if r.snapshot.PriorVersion != "" && r.snapshot.PriorVersion != r.newVer {
			fmt.Fprintf(r.stdout, "Updating ccmorph %s -> %s\n", r.snapshot.PriorVersion, r.newVer)
		} else {
			fmt.Fprintf(r.stdout, "Re-running ccmorph %s installer (update in place)\n", r.newVer)
		}
	}

	if code := r.checkDependencies(); code != 0 {
		return code
	}

	coreSrc, err := InstallCoreArtifact(sourceRoot, r.args.osName, r.args.arch)
	if err != nil {
		fmt.Fprintln(r.stdout, err.Error())
		return 1
	}

	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		fmt.Fprintf(r.stderr, "ccmorph install: cannot create %s\n", configRoot)
		return 1
	}
	if err := os.MkdirAll(binRoot, 0o755); err != nil {
		fmt.Fprintf(r.stderr, "ccmorph install: cannot create %s\n", binRoot)
		return 1
	}

	same := InstallSameDirectory(sourceRoot, configRoot)
	if !same {
		for _, dir := range installLayoutDirs {
			if err := os.MkdirAll(installJoin(configRoot, dir), 0o755); err != nil {
				fmt.Fprintf(r.stderr, "ccmorph install: cannot create %s\n", installJoin(configRoot, dir))
				return 1
			}
		}
		for _, entry := range InstallManifest() {
			warning, err := InstallReplaceFile(installJoin(sourceRoot, entry.Rel), installJoin(configRoot, entry.Dest()))
			if code := r.failPlacement(warning, err); code != 0 {
				return code
			}
		}
	}

	for _, entry := range InstallManifest() {
		if !entry.Executable {
			continue
		}
		if err := r.addExecutable(installJoin(configRoot, entry.Dest())); err != nil {
			fmt.Fprintln(r.stderr, err.Error())
			return 1
		}
	}

	if driver := InstallDriverArtifact(sourceRoot, r.args.osName, r.args.arch); driver != "" {
		dst := configRoot + "/libexec/ccmorph-driver-agy"
		if installPhysicalPath(driver) != installPhysicalConfigPath(configRoot, "libexec/ccmorph-driver-agy") {
			warning, err := InstallReplaceFile(driver, dst)
			if code := r.failPlacement(warning, err); code != 0 {
				return code
			}
		}
		if err := r.addExecutable(dst); err != nil {
			fmt.Fprintln(r.stderr, err.Error())
			return 1
		}
	}

	coreDst := configRoot + "/libexec/ccmorph-core"
	if installPhysicalPath(coreSrc) != installPhysicalConfigPath(configRoot, "libexec/ccmorph-core") {
		warning, err := InstallReplaceFile(coreSrc, coreDst)
		if code := r.failPlacement(warning, err); code != 0 {
			return code
		}
	}
	if err := r.addExecutable(coreDst); err != nil {
		fmt.Fprintln(r.stderr, err.Error())
		return 1
	}

	if !same {
		if err := InstallHardlink(coreDst, configRoot+"/bin/ccmorph"); err != nil {
			fmt.Fprintln(r.stderr, err.Error())
			return 1
		}
	}
	if err := InstallSymlink(configRoot+"/bin/ccmorph", binRoot+"/ccmorph"); err != nil {
		fmt.Fprintln(r.stderr, err.Error())
		return 1
	}

	for _, dead := range []string{binRoot + "/.ccmorph-libdir", configRoot + "/share/claude-plugin-router/.mcp.json"} {
		if err := installRemoveFile(dead); err != nil {
			fmt.Fprintln(r.stderr, err.Error())
			return 1
		}
	}

	secureLib := sourceRoot + "/lib"
	if !installCanExecute(sourceRoot + "/libexec/ccmorph-core") {
		secureLib = configRoot + "/lib"
	}
	secureRoot := installPathDir(secureLib)
	var secureArgv []string
	if installCanExecute(secureRoot + "/bin/ccmorph") {
		secureArgv = []string{secureRoot + "/bin/ccmorph", "_secure"}
	} else {
		secureArgv = []string{secureRoot + "/libexec/ccmorph-core", "ccmorph", "_secure"}
	}
	if err := r.runInstallCommand(secureArgv, installSecureEnv(configRoot, secureLib)); err != nil {
		return 1
	}

	for _, name := range []string{"model-window", "settings-compose", "refresh-model-registry", "gateway-shim"} {
		path := configRoot + "/libexec/" + name
		if err := installRemoveFile(path); err != nil {
			fmt.Fprintln(r.stderr, err.Error())
			return 1
		}
	}

	fmt.Fprintf(r.stdout, "Installed infrastructure to %s and the ccmorph command to %s\n", configRoot, binRoot)

	ctx := r.hintContext()
	installLegacyBlockHint(r.stdout, ctx)
	ccmorphCmd := installPathHint(r.stdout, ctx)
	installCompletionHint(r.stdout, ctx)
	installClosingReport(r.stdout, ctx, r.snapshot, r.newVer, ccmorphCmd)
	return 0
}

func (r *installRun) hintContext() installHintContext {
	return installHintContext{
		configRoot: r.layout.ConfigRoot,
		binRoot:    r.layout.BinRoot,
		osName:     r.args.osName,
		home:       os.Getenv("HOME"),
		shell:      os.Getenv("SHELL"),
		pathEnv:    os.Getenv("PATH"),
		fpath:      os.Getenv("FPATH"),
		zdotdir:    os.Getenv("ZDOTDIR"),
	}
}
