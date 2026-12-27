package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// InstallLayout is where an install comes from and where it goes, using
// install.sh's spellings so the Go installer and the script name one layout.
type InstallLayout struct {
	SourceRoot string
	ConfigRoot string
	BinRoot    string
}

// InstallSourceRoot is the directory holding the installer script after its
// own path and every symlink along it have been resolved.
func InstallSourceRoot(scriptPath string) string {
	if scriptPath == "" {
		return ""
	}
	return installPathDir(installResolvePhysical(scriptPath))
}

// InstallConfigRoot is the config directory as install.sh builds it:
// ${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph, spelled literally rather than
// cleaned, and not moved by CCMORPH_STATE_DIR.
func InstallConfigRoot() string {
	return strings.TrimSuffix(paths.InstallerSpelling(""), "/")
}

// InstallBinRoot is where the ccmorph command link goes: $HOME/.local/bin,
// expanded directly like install.sh under set -u. It never falls back to the
// account home or re-exports HOME, and answers "" when HOME names no root.
func InstallBinRoot() string {
	home := os.Getenv("HOME")
	if home == "" {
		return ""
	}
	return home + "/.local/bin"
}

// ResolveInstallLayout computes the source, config and bin roots for an
// installer run from scriptPath.
func ResolveInstallLayout(scriptPath string) (InstallLayout, error) {
	if scriptPath == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the source root: no installer path")
	}
	layout, err := installDestinationRoots()
	if err == nil {
		layout.SourceRoot = InstallSourceRoot(scriptPath)
	}
	return layout, err
}

func installDestinationRoots() (InstallLayout, error) {
	configRoot := InstallConfigRoot()
	if configRoot == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the config directory: XDG_CONFIG_HOME and HOME are unset")
	}
	binRoot := InstallBinRoot()
	if binRoot == "" {
		return InstallLayout{}, fmt.Errorf("ccmorph install: cannot resolve the bin directory: HOME is unset")
	}
	return InstallLayout{
		ConfigRoot: configRoot,
		BinRoot:    binRoot,
	}, nil
}

func installPlatformNames(osName, arch string) (string, string) {
	osName = strings.ToLower(osName)
	switch arch {
	case "x86_64":
		arch = "amd64"
	case "aarch64":
		arch = "arm64"
	}
	return osName, arch
}

// installCanExecute is the shell's -x test: whether this process may execute
// the path, following links, not merely whether some mode bit is set.
func installCanExecute(path string) bool {
	return syscall.Access(path, 1) == nil // X_OK
}

// InstallPlatformArtifact finds an executable built for the platform beside
// the installer, preferring <name>-<os>-<arch> and falling back to <name>.
// It only looks; it never builds a missing binary.
func InstallPlatformArtifact(sourceRoot, name, osName, arch string) string {
	osName, arch = installPlatformNames(osName, arch)
	return installPlatformArtifact(sourceRoot, name, osName, arch)
}

func installPlatformArtifact(sourceRoot, name, osName, arch string) string {
	for _, file := range []string{name + "-" + osName + "-" + arch, name} {
		candidate := sourceRoot + "/libexec/" + file
		if paths.IsFile(candidate) && installCanExecute(candidate) {
			return candidate
		}
	}
	return ""
}

// InstallMissingCoreError is the refusal install.sh prints when no core binary
// is present beside the installer.
type InstallMissingCoreError struct {
	OS   string
	Arch string
}

func (e *InstallMissingCoreError) Error() string {
	return fmt.Sprintf("No ccmorph-core binary for %s-%s beside this installer.\n"+
		"  From a checkout: run 'make shim' (needs Go), then re-run ./install.sh.\n"+
		"  Otherwise install a release: it ships the binary for your platform.\n"+
		"  Nothing was changed.", e.OS, e.Arch)
}

// InstallCoreArtifact selects the ccmorph-core binary for a platform.
func InstallCoreArtifact(sourceRoot, osName, arch string) (string, error) {
	osName, arch = installPlatformNames(osName, arch)
	if found := installPlatformArtifact(sourceRoot, "ccmorph-core", osName, arch); found != "" {
		return found, nil
	}
	return "", &InstallMissingCoreError{OS: osName, Arch: arch}
}

// InstallCoreArtifactHost selects ccmorph-core for the running platform.
func InstallCoreArtifactHost(sourceRoot string) (string, error) {
	return InstallCoreArtifact(sourceRoot, runtime.GOOS, runtime.GOARCH)
}

// InstallDriverArtifact selects the optional agy driver binary for a platform,
// returning "" when neither candidate is present and executable.
func InstallDriverArtifact(sourceRoot, osName, arch string) string {
	return InstallPlatformArtifact(sourceRoot, "ccmorph-driver-agy", osName, arch)
}

// InstallDriverArtifactHost selects the optional agy driver for the running
// platform.
func InstallDriverArtifactHost(sourceRoot string) string {
	return InstallDriverArtifact(sourceRoot, runtime.GOOS, runtime.GOARCH)
}

// InstallManifestEntry is one source-root file the installer copies into the
// config root. DestRel overrides Rel when the installed path differs from the
// source path (for example share/local.sh.example -> local.sh.example).
type InstallManifestEntry struct {
	Rel        string
	DestRel    string
	Executable bool
}

// Dest returns the installed relative path under the config root.
func (e InstallManifestEntry) Dest() string {
	if e.DestRel != "" {
		return e.DestRel
	}
	return e.Rel
}

var installManifest = []InstallManifestEntry{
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

// InstallManifest returns the explicit allowlist of files copied from the
// source root, in order: executables, data files, then examples. It is the
// sole manifest; install.sh is a thin bootstrapper and carries no list.
func InstallManifest() []InstallManifestEntry {
	out := make([]InstallManifestEntry, len(installManifest))
	copy(out, installManifest)
	return out
}

// InstallPriorVersion is the installed version read before anything is
// written: the core's own --version answer, else the first version line in
// lib/ccmorph.sh left by an older release.
func InstallPriorVersion(configRoot string) string {
	if version := installCoreVersion(configRoot + "/libexec/ccmorph-core"); version != "" {
		return version
	}
	script := configRoot + "/lib/ccmorph.sh"
	if !paths.IsFile(script) {
		return ""
	}
	data, err := os.ReadFile(script)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "_CCMORPH_VERSION=") {
			value := strings.TrimPrefix(line, "_CCMORPH_VERSION=")
			return strings.ReplaceAll(value, "\"", "")
		}
	}
	return ""
}

func installCoreVersion(core string) string {
	if !installCanExecute(core) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, core, "--version").Output()
	if err != nil {
		return ""
	}
	version := strings.TrimRight(string(out), "\n")
	return strings.TrimPrefix(version, "ccmorph ")
}

// InstallPriorProfiles counts the profile conf files already in configRoot,
// matching install.sh's non-hidden *.conf glob and existence test.
func InstallPriorProfiles(configRoot string) int {
	entries, err := os.ReadDir(configRoot)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
			continue
		}
		if paths.Exists(configRoot + "/" + name) {
			count++
		}
	}
	return count
}

// InstallSnapshot is the prior state install.sh reads before writing.
type InstallSnapshot struct {
	PriorVersion  string
	PriorProfiles int
	IsUpdate      bool
}

func (s InstallSnapshot) versionChanges(newVersion string) bool {
	return s.PriorVersion != "" && s.PriorVersion != newVersion
}

// ReadInstallSnapshot captures the prior installed version and profile count.
func ReadInstallSnapshot(configRoot string) InstallSnapshot {
	version := InstallPriorVersion(configRoot)
	profiles := InstallPriorProfiles(configRoot)
	return InstallSnapshot{
		PriorVersion:  version,
		PriorProfiles: profiles,
		IsUpdate:      version != "" || profiles > 0,
	}
}
