package cli

// Provider directory discovery and sign-in notice helpers: what sign-ins
// the machine offers, and the one table naming how each provider signs in,
// which decides what the picker row, help add and the login notice each
// say about it. Moved verbatim from add.go (GH-1699); behavior unchanged.

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
)

const quickProbeTimeout = 5 * time.Second

func quickProbeCmd(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

// addProvidersIn lists installed CLI drivers plus cliproxyapi logins. ok is
// whether cliproxyapi is installed, so the menu can offer the step that turns
// on the cliproxyapi browser/device logins (#283).
func addProvidersIn(dir string) ([]string, bool) {
	out := bridge.InstalledCLIProvidersIn(dir)
	list, ok := providerList()
	if ok {
		for _, p := range list {
			if p != "claude" && bridge.BridgeDriverForIn(dir, p).VerifyLogin == nil {
				out = append(out, p)
			}
		}
	}
	return out, ok
}

// providerList is _ccm_provider_list: the -<name>-login flags cliproxyapi offers.
func providerList() ([]string, bool) {
	bin, err := exec.LookPath("cliproxyapi")
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), quickProbeTimeout)
	defer cancel()
	out, _ := quickProbeCmd(ctx, bin, "--help").CombinedOutput()
	var list []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "-login") {
			continue
		}
		line = strings.TrimLeft(line, " \t")
		line = strings.TrimPrefix(line, "-")
		// The leading dash the trim removes can itself be the row's only
		// -login marker (a bridge flag like -login-proxy string, #456): with
		// none left the row is not a provider login, never a slice at -1.
		at := strings.Index(line, "-login")
		if at < 0 {
			continue
		}
		line = line[:at]
		if line != "" && !strings.Contains(line, "device") {
			list = append(list, line)
		}
	}
	return list, true
}

// signInMode is how a provider login completes: in a browser, with a device
// code (which can itself open a browser), or in a way this build cannot name
// until the bridge says. A discovered provider is never assumed to be a paste
// flow: only the three core methods are offline pastes.
type signInMode int

const (
	signInBrowser signInMode = iota
	signInDevice
	signInCLI
	signInUnknown
)

// providerSignInModeIn names a provider row's method and the product or plan it
// signs in to. It is the one table the picker row, help add and the login
// notice share, so the three screens cannot disagree about which logins open a
// browser and which need a device code.
func providerSignInModeIn(dir, provider string) (mode signInMode, product string) {
	if driver := bridge.BridgeDriverForIn(dir, provider); driver.CLIName != "" {
		return signInCLI, driver.CLIName
	}
	switch provider {
	case "antigravity":
		return signInBrowser, "Google Antigravity"
	case "codex":
		return signInBrowser, "ChatGPT (Codex)"
	case "devin":
		return signInBrowser, "Devin account"
	case "kimi-ai":
		return signInDevice, "kimi.ai account"
	case "kimi":
		return signInDevice, "kimi.com account"
	case "meta":
		return signInDevice, "Meta AI"
	case "xai":
		return signInDevice, "xAI (Grok)"
	}
	return signInUnknown, providerLabel(dir, provider)
}

// providerDetail is the sign-in row's second column: the side effect and
// method first — a browser sign-in, or a device code that may open a browser,
// both through cliproxyapi — and then the account or plan it lands in, so two
// rows with the same label still differ (#283), the prerequisite is visible
// before the choice, and the row's fitter cannot cut the browser warning away
// (#1210). An unknown discovered provider names both possible methods and owns
// up that the bridge decides.
func providerDetail(dir, p string) string {
	switch mode, product := providerSignInModeIn(dir, p); mode {
	case signInBrowser:
		return "Browser via cliproxyapi: " + product
	case signInDevice:
		return "May open a browser: device code via cliproxyapi: " + product
	case signInCLI:
		return "CLI sign-in via " + bridge.BridgeDriverForIn(dir, p).DisplayBinary() + ": " + product
	}
	return "Browser/device, may open a browser, cliproxyapi: " + providerLabel(dir, p)
}

// providerSignInHelpGroups is help add's provider list, grouped by the method
// each discovered login uses. Every group names its prerequisite (agy or
// cliproxyapi); the device group says it can open a browser, the one side
// effect a scripted reader must know before choosing.
func providerSignInHelpGroups(dir string, providers []string) []string {
	var out []string
	groups := map[signInMode][]string{}
	for _, p := range providers {
		mode, _ := providerSignInModeIn(dir, p)
		if mode == signInCLI {
			out = append(out, "CLI sign-in through "+bridge.BridgeDriverForIn(dir, p).DisplayBinary()+": "+providerLabel(dir, p)+".")
			continue
		}
		groups[mode] = append(groups[mode], providerLabel(dir, p))
	}
	if names := groups[signInBrowser]; len(names) > 0 {
		out = append(out, "Browser sign-in through cliproxyapi: "+strings.Join(names, ", ")+".")
	}
	if names := groups[signInDevice]; len(names) > 0 {
		out = append(out, "Device-code sign-in through cliproxyapi (may open a browser): "+
			strings.Join(names, ", ")+".")
	}
	if names := groups[signInUnknown]; len(names) > 0 {
		out = append(out, "Browser or device sign-in through cliproxyapi: "+
			strings.Join(names, ", ")+".")
	}
	return out
}

// providerSignInNotice is the line that precedes a provider login: it says
// which method is starting before the side effect lands. A known browser flow
// opens the browser; a known device flow may do so; an unknown one is named
// for both.
func providerSignInNotice(dir, provider string) string {
	switch mode, product := providerSignInModeIn(dir, provider); mode {
	case signInBrowser:
		return "Opening your browser to sign in to " + product
	case signInDevice:
		return "Starting device sign-in to " + product + " (may open a browser)"
	case signInCLI:
		return "Checking " + product + " (" + bridge.BridgeDriverForIn(dir, provider).DisplayBinary() + ") sign-in"
	}
	return "Starting sign-in to " + providerLabel(dir, provider) + " (may open a browser)"
}
