package bridge

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

type bridgeLaunch struct {
	profile, bin, authDir, confPath, logPath string
	port                                     int
	key, tmp                                 string
	out, errw                                io.Writer
	hooks                                    GatewayHooks
	sig                                      <-chan os.Signal
}

// BridgeDriver describes a managed daemon, not an HTTP dialect. A blank provider
// is the fallback for logins discovered from the external bridge's help.
type BridgeDriver struct {
	external                *ExternalDriverSpec
	provider                string
	Binary                  string
	CLIName                 string
	DisplayName             string
	UsesAuthDir             bool
	CoreStamped             bool
	OwnsPlaceholderThinking bool
	CheckTimeout            time.Duration
	VerifyLogin             func(context.Context, string) bool
	QuotaCommand            string
	UsesDiscoveredCatalog   bool
	lifecycle               bridgeLifecycle
}

type bridgeLifecycle struct {
	Start              func(BridgeDriver, bridgeLaunch) int
	matchesArgv        func([]string) bool
	ownsArgv           func([]string, string) bool
	namesDir           func(string, string) bool
	stale              func(argv []string, port, tmp, confPath, coreID, coreVersion string, hasCoreID, held bool) bool
	replaceBeforeStart bool
}

// BridgeScratchPrefix is the shared base prefix for managed bridge scratch dirs.
const BridgeScratchPrefix = "ccmorph-bridge-"

func bridgeScratchPrefix() string { return BridgeScratchPrefix + strconv.Itoa(os.Getuid()) + "-" }

const agyServe = "agy-serve"

var bridgeDrivers = []BridgeDriver{
	{
		Binary: "cliproxyapi", UsesAuthDir: true,
		lifecycle: bridgeLifecycle{
			Start:    startClipBridge,
			ownsArgv: func(argv []string, tmp string) bool { return slices.Contains(argv, filepath.Join(tmp, "config.yaml")) },
			namesDir: func(line, tmp string) bool { return strings.Contains(line, filepath.Join(tmp, "config.yaml")) },
			stale:    staleProxy, replaceBeforeStart: true,
		},
	},
}

// BridgeDriverFor returns a copy: a provider may use discovery even when
// other logins served by the same daemon do not.
func BridgeDriverFor(provider string) BridgeDriver {
	return BridgeDriverForIn("", provider)
}

// BridgeDriverForIn consults only the given state directory, never the ambient home.
func BridgeDriverForIn(stateDir, provider string) BridgeDriver {
	var fallback BridgeDriver
	for _, d := range bridgeDrivers {
		if d.provider == "" {
			fallback = d
		} else if d.provider == provider {
			return d
		}
	}
	if d, ok := externalDriver(stateDir, provider); ok {
		return d
	}
	fallback.UsesDiscoveredCatalog = provider == "antigravity"
	return fallback
}

func BridgeDriverForConf(path string) BridgeDriver {
	return BridgeDriverForIn(filepath.Dir(path), ProviderOf(path))
}

// BridgeRefusal is why a profile's bridge cannot start at all, in the words its
// own launch would say; "" when the prerequisites are there. cli's bridgeRefusal
// and rc.ProviderStartRefusal both ask here, so the supervisor and the launch
// cannot disagree (GH-1813).
func BridgeRefusal(dir, name string) string {
	_, why := BridgeDriverForConf(filepath.Join(dir, name+".conf")).CheckPrereq(dir, name)
	return why
}

// InstalledCLIProvidersIn excludes browser/device logins, discovered separately.
func InstalledCLIProvidersIn(stateDir string) []string {
	var names []string
	for _, d := range AllBridgeDriversIn(stateDir) {
		if d.VerifyLogin == nil {
			continue
		}
		if _, why := d.LookupBinary(); why == "" {
			names = append(names, d.provider)
		}
	}
	return names
}

// DisplayBinary is the command a user installs or runs to sign in.
func (d BridgeDriver) DisplayBinary() string {
	if d.external != nil && d.external.RequiresBinary != "" {
		return d.external.RequiresBinary
	}
	return d.Binary
}

func (d BridgeDriver) LookupBinary() (path, refusal string) {
	return d.LookupBinaryWith(nil)
}

// LookupBinaryWith uses the supplied install advice for the built-in gateway.
func (d BridgeDriver) LookupBinaryWith(installStep func() string) (path, refusal string) {
	if d.external != nil && d.external.RequiresBinary != "" {
		if _, err := exec.LookPath(d.external.RequiresBinary); err != nil {
			return "", d.external.RequiresBinary + " not found on PATH — install the " + d.CLIName
		}
	}
	if d.external != nil && !filepath.IsAbs(d.Binary) {
		if bin, err := exec.LookPath(filepath.Join(filepath.Dir(paths.LibDir()), "libexec", d.Binary)); err == nil {
			return bin, ""
		}
	}
	if bin, err := exec.LookPath(d.Binary); err == nil {
		return bin, ""
	}
	if d.external != nil {
		return "", d.Binary + " not found — install " + d.CLIName
	}
	if installStep == nil {
		installStep = defaultClipInstallStep
	}
	return "", "cliproxyapi not found — install it: " + installStep()
}

// Keep the default hint consistent with add, doctor, and the installer.
func defaultClipInstallStep() string {
	if _, err := exec.LookPath("brew"); err == nil {
		return "brew install cliproxyapi"
	}
	return "brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"
}

func (d BridgeDriver) CheckPrereq(dir, name string) (path, refusal string) {
	return d.CheckPrereqWith(dir, name, nil)
}

// CheckPrereqWith checks the binary and profile auth with explicit install advice.
func (d BridgeDriver) CheckPrereqWith(dir, name string, installStep func() string) (path, refusal string) {
	bin, why := d.LookupBinaryWith(installStep)
	if why != "" || !d.UsesAuthDir {
		return bin, why
	}
	root := filepath.Join(dir, "auth")
	if paths.IsSymlink(root) {
		return "", "auth directory root is a symlink, refusing: " + root
	}
	auth := filepath.Join(root, name)
	if paths.IsSymlink(auth) {
		return "", "auth directory for '" + name + "' is a symlink, refusing: " + auth
	}
	if !paths.IsDir(auth) {
		return "", "no auth directory for '" + name + "' — run: ccmorph login " + name
	}
	return bin, ""
}

// A live handle may predate a conf edit or rename. Identify the process
// from its own argv; never use the current profile to authorize retirement.
func driverForArgvIn(stateDir string, argv []string) BridgeDriver {
	// A pre-extraction daemon can still have active holders after an upgrade.
	if len(argv) >= 2 && argv[1] == agyServe && util.IsLauncherComm(filepath.Base(argv[0])) {
		d := BridgeDriverFor(strings.TrimSuffix(agyServe, "-serve"))
		d.external = nil
		d.CoreStamped = true
		d.lifecycle.ownsArgv = func(argv []string, tmp string) bool {
			for i := 2; i+1 < len(argv); i++ {
				if argv[i] == "--tmp" && argv[i+1] == tmp {
					return true
				}
			}
			return false
		}
		d.lifecycle.stale = staleCoreBridge
		return d
	}
	for _, d := range AllBridgeDriversIn(stateDir) {
		if d.lifecycle.matchesArgv != nil && d.lifecycle.matchesArgv(argv) {
			return d
		}
	}
	return BridgeDriverFor("")
}

func (d BridgeDriver) answers(port, key string) (answered bool, coreID string, hasCoreID bool) {
	// Health avoids slow listings; older daemons may only list.
	if d.external != nil {
		id, ok := probeHealthPath(port, d.external.launch.HealthPath)
		return ok, id, ok
	}
	if d.CoreStamped {
		if id, ok := probeAgyCore(port); ok {
			return true, id, true
		}
	}
	return probeBridge(port, key), "", false
}

func staleDriver(argv []string, argvOK bool, port, tmp, confPath, coreID, coreVersion string, hasCoreID, held bool) (BridgeDriver, bool) {
	if !argvOK || tmp == "" {
		return BridgeDriver{}, false
	}
	d := driverForArgvIn(filepath.Dir(confPath), argv)
	return d, d.lifecycle.stale != nil && !(held && d.lifecycle.replaceBeforeStart) && d.lifecycle.ownsArgv(argv, tmp) && d.lifecycle.stale(argv, port, tmp, confPath, coreID, coreVersion, hasCoreID, held)
}

// probeAgyCore reads a live agy-serve bridge's /health response and binary
// identity header; ok is false on any transport error or non-200 status so a
// transient probe blip never marks a healthy bridge stale.
var probeAgyCore = probeHealth

// selfCoreID returns this ccmorph-core binary's identity; a test swaps it to
// model a binary upgrade without replacing the test binary on disk.
var selfCoreID = CurrentCoreIdentity

func staleCoreBridge(argv []string, port, tmp, _, coreID, coreVersion string, hasCoreID, held bool) bool {
	want := selfCoreID(coreVersion)
	if want == "" {
		return false
	}
	got, ok := coreID, hasCoreID
	if !ok {
		got, ok = probeAgyCore(port)
		if !ok {
			return false
		}
	}
	return staleIdentity(argv[0], tmp, got, want, held)
}

func staleIdentity(executable, tmp, got, want string, held bool) bool {
	if IsCoreIdentityOlder(got, want) {
		return true
	}
	// If the live bridge's own binary path was removed from disk (e.g. Cellar
	// cleanup after reinstall/downgrade) and its identity differs from ours,
	// replace it even when semver/mtime did not strictly increase.
	if got != want && filepath.IsAbs(executable) {
		_, err := os.Stat(executable)
		return os.IsNotExist(err)
	}
	// An idle bridge whose managed scratch dir vanished cannot hold a new
	// instance lock (#1550). Never supersede while another session still holds
	// the live bridge (its missing .holders would let it self-retire under the
	// active session), never downgrade a newer live build, and never treat a
	// permissions error as loss.
	if !held && got == want && strings.HasPrefix(filepath.Base(tmp), bridgeScratchPrefix()) {
		_, err := os.Stat(tmp)
		return os.IsNotExist(err)
	}
	return false
}

func staleProxy(_ []string, _, tmp, confPath, _, _ string, _, _ bool) bool {
	raw, err := os.ReadFile(filepath.Join(tmp, "config.yaml"))
	if err != nil {
		return false
	}
	return parseConfigProxy(string(raw)) != ProviderProxy(confPath)
}
