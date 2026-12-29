package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// ExternalDriverSpec is the versioned, external process contract.
type ExternalDriverSpec struct {
	SchemaVersion           int      `json:"schema_version"`
	Provider                string   `json:"provider"`
	Name                    string   `json:"name"`
	Binary                  string   `json:"binary"`
	RequiresBinary          string   `json:"requires_binary"`
	QuotaCommand            string   `json:"quota_command"`
	VersionStamped          bool     `json:"version_stamped"`
	CheckTimeoutSec         int      `json:"check_timeout_sec"`
	VerifyLoginArgs         []string `json:"verify_login_args"`
	UsesAuthDir             bool     `json:"uses_auth_dir"`
	UsesDiscoveredCatalog   bool     `json:"uses_discovered_catalog"`
	OwnsPlaceholderThinking bool     `json:"owns_placeholder_thinking"`
	externalLaunchSpec
}

// Embedded to keep the version 1 JSON contract flat.
type externalLaunchSpec struct {
	StartArgs       []string `json:"start_args"`
	KeyEnv          string   `json:"key_env"`
	HealthPath      string   `json:"health_path"`
	ReadyTimeoutSec int      `json:"ready_timeout_sec"`
	EnvPrefixes     []string `json:"env_prefixes"`
}

// Search the installation before the selected state directory, never the ambient home.
func driverDirs(stateDir string) []string {
	dirs := []string{filepath.Join(paths.LibDir(), "..", "share", "drivers")}
	if stateDir != "" {
		dirs = append(dirs, filepath.Join(stateDir, "drivers"))
	}
	return dirs
}

// AllBridgeDriversIn returns built-ins, bundled manifests, then user manifests.
func AllBridgeDriversIn(stateDir string) []BridgeDriver {
	drivers := slices.Clone(bridgeDrivers)
	seen := map[string]bool{}
	for _, dir := range driverDirs(stateDir) {
		if paths.IsSymlink(dir) {
			continue
		}
		files, _ := os.ReadDir(dir)
		for _, file := range files {
			provider, ok := strings.CutSuffix(file.Name(), ".json")
			if !ok || seen[provider] {
				continue
			}
			if d, ok := readDriver(dir, provider); ok {
				drivers = append(drivers, d)
				seen[provider] = true
			}
		}
	}
	return drivers
}

func externalDriver(stateDir, provider string) (BridgeDriver, bool) {
	for _, dir := range driverDirs(stateDir) {
		if d, ok := readDriver(dir, provider); ok {
			return d, true
		}
	}
	return BridgeDriver{}, false
}

func readDriver(dir, provider string) (BridgeDriver, bool) {
	if !profile.ValidName(provider) || provider == "cliproxyapi" {
		return BridgeDriver{}, false
	}
	path := filepath.Join(dir, provider+".json")
	if paths.IsSymlink(dir) || paths.IsSymlink(path) || !paths.IsFile(path) {
		return BridgeDriver{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return BridgeDriver{}, false
	}
	defer f.Close()
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit {
		return BridgeDriver{}, false
	}
	spec := ExternalDriverSpec{
		externalLaunchSpec: externalLaunchSpec{KeyEnv: "CCMORPH_BRIDGE_KEY", HealthPath: "/health", ReadyTimeoutSec: 60},
		CheckTimeoutSec:    60, UsesDiscoveredCatalog: true,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&spec) != nil || dec.Decode(new(any)) != io.EOF || !spec.valid(provider) {
		return BridgeDriver{}, false
	}
	return spec.driver(), true
}

var (
	keyName      = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	prefixName   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_$`)
	placeholders = regexp.MustCompile(`\{\{(port|tmp|profile|auth_dir|bridge_state)\}\}`)
)

func executableName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsRune(name, 0) && strings.IndexFunc(name, unicode.IsSpace) < 0
}

func (s ExternalDriverSpec) valid(provider string) bool {
	if s.SchemaVersion != 1 || s.Provider != provider || strings.TrimSpace(s.Name) == "" || strings.IndexFunc(s.Name, unicode.IsControl) >= 0 {
		return false
	}
	if !s.validExecutables() {
		return false
	}
	if !validDriverKeyEnv(s.KeyEnv) {
		return false
	}
	if !strings.HasPrefix(s.HealthPath, "/") || strings.Contains(s.HealthPath, "..") || strings.ContainsAny(s.HealthPath, "?#\x00\r\n") {
		return false
	}
	if s.ReadyTimeoutSec < 1 || s.ReadyTimeoutSec > 600 || s.CheckTimeoutSec < 1 || s.CheckTimeoutSec > 600 {
		return false
	}
	return validDriverEnvPrefixes(s.EnvPrefixes) && validDriverStartArgs(s.StartArgs)
}

func (s ExternalDriverSpec) validExecutables() bool {
	if (s.RequiresBinary != "" && !executableName(s.RequiresBinary)) || (s.QuotaCommand != "" && !executableName(s.QuotaCommand)) {
		return false
	}
	if !executableName(s.Binary) && (!filepath.IsAbs(s.Binary) || strings.IndexFunc(s.Binary, unicode.IsSpace) >= 0 || strings.ContainsRune(s.Binary, 0)) {
		return false
	}
	return true
}

func validDriverKeyEnv(key string) bool {
	if !keyName.MatchString(key) || key == "PATH" || key == "HOME" ||
		strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") || profile.ReservedChildKey(key) {
		return false
	}
	return true
}

func validDriverEnvPrefixes(prefixes []string) bool {
	for _, p := range prefixes {
		if !prefixName.MatchString(p) {
			return false
		}
		for _, reserved := range []string{"CCMORPH_", "ANTHROPIC_", "CLAUDE_", "AWS_", "OPENAI_", "GOOGLE_", "GEMINI_", "LD_", "DYLD_"} {
			if strings.HasPrefix(p, reserved) {
				return false
			}
		}
	}
	return true
}

func validDriverStartArgs(args []string) bool {
	hasTmp := false
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) || strings.Contains(placeholders.ReplaceAllString(arg, ""), "{{") {
			return false
		}
		hasTmp = hasTmp || strings.Contains(arg, "{{tmp}}")
	}
	return hasTmp
}

func (s *ExternalDriverSpec) driver() BridgeDriver {
	d := BridgeDriver{
		provider: s.Provider, Binary: s.Binary, CLIName: s.Name, DisplayName: s.Name, external: s,
		bridgeLifecycle: bridgeLifecycle{Start: startExternalBridge},
		UsesAuthDir:     s.UsesAuthDir, UsesDiscoveredCatalog: s.UsesDiscoveredCatalog, OwnsPlaceholderThinking: s.OwnsPlaceholderThinking,
		QuotaCommand: s.QuotaCommand, CoreStamped: s.VersionStamped,
		CheckTimeout: time.Duration(s.CheckTimeoutSec) * time.Second,
	}
	if s.VersionStamped {
		d.stale = func(argv []string, port, tmp, _, id, coreVersion string, hasID, held bool) bool {
			if !hasID {
				id, hasID = probeHealthPath(port, s.HealthPath)
			}
			if !hasID {
				return false
			}
			bin, why := d.LookupBinary()
			if why != "" {
				return false
			}
			return staleIdentity(argv[len(argv)-len(s.StartArgs)-1], tmp, id, BinaryIdentity(bin, coreVersion), held)
		}
	}
	d.VerifyLogin = s.verifyLogin
	d.matchesArgv = s.matchesArgv
	d.ownsArgv = s.ownsArgv
	base := filepath.Base(s.Binary)
	d.namesDir = func(line, tmp string) bool {
		if !strings.Contains(line, tmp) {
			return false
		}
		return slices.ContainsFunc(strings.Fields(line), func(word string) bool { return filepath.Base(word) == base })
	}
	return d
}

func (s *ExternalDriverSpec) verifyLogin(ctx context.Context, bin string) bool {
	if len(s.VerifyLoginArgs) == 0 {
		_, err := exec.LookPath(bin)
		return err == nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.CheckTimeoutSec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, s.VerifyLoginArgs...)
	// Give the driver a chance to reap helpers in separate process groups.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = profile.ChildEnv(os.Environ(), nil, s.EnvPrefixes)
	return cmd.Run() == nil
}

// Match the executable and static argv before using the scratch operand as
// proof of ownership. Interpreted executables may have a shebang prefix.
func (s *ExternalDriverSpec) matchesArgv(argv []string) bool {
	i := len(argv) - len(s.StartArgs) - 1
	if i < 0 || filepath.Base(argv[i]) != filepath.Base(s.Binary) {
		return false
	}
	for j, pattern := range s.StartArgs {
		value := argv[i+1+j]
		if at := placeholders.FindStringIndex(pattern); at != nil {
			if !strings.HasPrefix(value, pattern[:at[0]]) {
				return false
			}
		} else if value != pattern {
			return false
		}
	}
	return true
}

func (s *ExternalDriverSpec) ownsArgv(argv []string, tmp string) bool {
	if tmp == "" || !s.matchesArgv(argv) {
		return false
	}
	for i, arg := range s.StartArgs {
		if !strings.Contains(arg, "{{tmp}}") {
			continue
		}
		value := argv[len(argv)-len(s.StartArgs)+i]
		pattern := strings.ReplaceAll(arg, "{{tmp}}", tmp)
		if !placeholders.MatchString(pattern) {
			return value == pattern
		}
		return strings.Contains(value, tmp)
	}
	return false
}

func startExternalBridge(d BridgeDriver, l bridgeLaunch) int {
	bin, why := d.LookupBinary()
	if why != "" {
		fmt.Fprintln(l.errw, "ccmorph: "+why)
		bridgeStop(0, l.tmp, "")
		return 1
	}
	s := d.external
	port := strconv.Itoa(l.port)
	auth := ""
	if d.UsesAuthDir {
		auth = l.authDir
	}
	replace := strings.NewReplacer(
		"{{port}}", port, "{{tmp}}", l.tmp, "{{profile}}", l.profile,
		"{{auth_dir}}", l.authDir, "{{bridge_state}}", BridgeFiles(filepath.Dir(l.authDir), l.profile)[0],
	)
	args := make([]string, len(s.StartArgs))
	for i, arg := range s.StartArgs {
		args[i] = replace.Replace(arg)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = profile.ChildEnv(os.Environ(), nil, s.EnvPrefixes)
	// A legacy system-prompt opt-in maps only into a declared driver namespace.
	for _, prefix := range s.EnvPrefixes {
		name := prefix + "SYSTEM_PROMPT"
		if _, set := os.LookupEnv(name); !set {
			if v, ok := os.LookupEnv("CCMORPH_" + name); ok {
				cmd.Env = append(cmd.Env, name+"="+v)
			}
		}
	}
	cmd.Env = append(cmd.Env, s.KeyEnv+"="+l.key)
	return serveBridge(l.profile, cmd, l.port, l.key, l.tmp, l.logPath, time.Duration(s.ReadyTimeoutSec)*time.Second,
		func() bool { _, ok := probeHealthPath(port, s.HealthPath); return ok },
		func(pid int) { bridgeStop(pid, l.tmp, auth) }, l.out, l.errw)
}
