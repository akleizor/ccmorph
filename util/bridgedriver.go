package util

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

	"github.com/akleizor/ccmorph/util/paths"
)

type bridgeLaunch struct {
	profile, bin, authDir, confPath, logPath string
	port                                     int
	key, tmp                                 string
	out, errw                                io.Writer
}

// BridgeDriver describes a managed daemon, not an HTTP dialect. A blank provider
// is the fallback for logins discovered from the external bridge's help.
type BridgeDriver struct {
	external                *ExternalDriverSpec
	provider                string
	missingBinary           func() string
	Binary                  string
	CLIName                 string
	DisplayName             string
	Start                   func(BridgeDriver, bridgeLaunch) int
	matchesArgv             func([]string) bool
	ownsArgv                func([]string, string) bool
	namesDir                func(string, string) bool
	stale                   func(argv []string, port, tmp, confPath, coreID string, hasCoreID, held bool) bool
	replaceBeforeStart      bool
	UsesAuthDir             bool
	CoreStamped             bool
	OwnsPlaceholderThinking bool
	CheckTimeout            time.Duration
	VerifyLogin             func(context.Context, string) bool
	QuotaCommand            string
	UsesDiscoveredCatalog   bool
}

// BridgeScratchPrefix is the shared base prefix for managed bridge scratch dirs.
const BridgeScratchPrefix = "ccmorph-bridge-"

func bridgeScratchPrefix() string { return BridgeScratchPrefix + strconv.Itoa(os.Getuid()) + "-" }

const agyServe = "agy-serve"

var bridgeDrivers = []BridgeDriver{
	{
		provider: "agy", Binary: "agy", CLIName: "Antigravity CLI", Start: startAgyBridge,
		missingBinary: func() string { return "agy not found on PATH — install the Antigravity CLI" },
		matchesArgv:   func(argv []string) bool { return len(argv) >= 2 && argv[1] == agyServe },
		ownsArgv: func(argv []string, tmp string) bool {
			for i := 0; i+1 < len(argv); i++ {
				if argv[i] == "--tmp" && argv[i+1] == tmp {
					return true
				}
			}
			return false
		},
		namesDir: func(line, tmp string) bool {
			if !hasDirArg(line, "--tmp", tmp) && !hasDirArg(line, "-tmp", tmp) {
				return false
			}
			words := strings.Fields(line)
			return len(words) >= 2 && isLauncherComm(filepath.Base(words[0])) && words[1] == agyServe
		},
		stale: staleCoreBridge, CoreStamped: true, OwnsPlaceholderThinking: true,
		CheckTimeout: 5 * time.Minute, UsesDiscoveredCatalog: true, QuotaCommand: "agy",
		VerifyLogin: func(ctx context.Context, bin string) bool {
			models, err := AgyModels(ctx, bin)
			return err == nil && len(models) > 0
		},
	},
	{
		Binary: "cliproxyapi", Start: startClipBridge,
		missingBinary: func() string { return "cliproxyapi not found — install it: " + gatewayInstallStep() },
		ownsArgv:      func(argv []string, tmp string) bool { return slices.Contains(argv, filepath.Join(tmp, "config.yaml")) },
		namesDir:      func(line, tmp string) bool { return strings.Contains(line, filepath.Join(tmp, "config.yaml")) },
		stale:         staleProxy, replaceBeforeStart: true, UsesAuthDir: true,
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

// InstalledCLIProviders excludes browser/device logins, discovered separately.
func InstalledCLIProviders() []string {
	return InstalledCLIProvidersIn("")
}

func InstalledCLIProvidersIn(stateDir string) []string {
	var names []string
	for _, d := range AllBridgeDriversIn(stateDir) {
		if d.VerifyLogin == nil {
			continue
		}
		if _, err := exec.LookPath(d.Binary); err == nil {
			names = append(names, d.provider)
		}
	}
	return names
}

func (d BridgeDriver) LookupBinary() (path, refusal string) {
	bin, err := exec.LookPath(d.Binary)
	if err == nil {
		return bin, ""
	}
	return "", d.missingBinary()
}

func (d BridgeDriver) CheckPrereq(dir, name string) (path, refusal string) {
	bin, why := d.LookupBinary()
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
	if fi, err := os.Stat(auth); err != nil || !fi.IsDir() {
		return "", "no auth directory for '" + name + "' — run: ccmorph login " + name
	}
	return bin, ""
}

// A live handle may predate a conf edit or rename. Identify the process
// from its own argv; never use the current profile to authorize retirement.
func driverForArgvIn(stateDir string, argv []string) BridgeDriver {
	for _, d := range AllBridgeDriversIn(stateDir) {
		if d.matchesArgv != nil && d.matchesArgv(argv) {
			return d
		}
	}
	return BridgeDriverFor("")
}

func (d BridgeDriver) answers(port, key string) (answered bool, coreID string, hasCoreID bool) {
	// Health avoids slow listings; older daemons may only list.
	if d.external != nil {
		id, ok := probeHealthPath(port, d.external.HealthPath)
		return ok, id, id != ""
	}
	if d.CoreStamped {
		if id, ok := probeAgyCore(port); ok {
			return true, id, true
		}
	}
	return probeBridge(port, key), "", false
}

func staleDriver(argv []string, argvOK bool, port, tmp, confPath, coreID string, hasCoreID, held bool) (BridgeDriver, bool) {
	if !argvOK || tmp == "" {
		return BridgeDriver{}, false
	}
	d := driverForArgvIn(filepath.Dir(confPath), argv)
	return d, d.stale != nil && !(held && d.replaceBeforeStart) && d.ownsArgv(argv, tmp) && d.stale(argv, port, tmp, confPath, coreID, hasCoreID, held)
}

// probeAgyCore reads a live agy-serve bridge's /health response and binary
// identity header; ok is false on any transport error or non-200 status so a
// transient probe blip never marks a healthy bridge stale.
var probeAgyCore = probeHealth

// selfCoreID returns this ccmorph-core binary's identity; a test swaps it to
// model a binary upgrade without replacing the test binary on disk.
var selfCoreID = CurrentCoreIdentity

func staleCoreBridge(argv []string, port, tmp, _, coreID string, hasCoreID, held bool) bool {
	want := selfCoreID()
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
	if IsCoreIdentityOlder(got, want) {
		return true
	}
	// If the live bridge's own binary path was removed from disk (e.g. Cellar
	// cleanup after reinstall/downgrade) and its identity differs from ours,
	// replace it even when semver/mtime did not strictly increase.
	if got != want && filepath.IsAbs(argv[0]) {
		_, err := os.Stat(argv[0])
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

func staleProxy(_ []string, _, tmp, confPath, _ string, _, _ bool) bool {
	raw, err := os.ReadFile(filepath.Join(tmp, "config.yaml"))
	if err != nil {
		return false
	}
	return parseConfigProxy(string(raw)) != ProviderProxy(confPath)
}
