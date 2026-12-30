package install

import (
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/util"
)

// installCheckClaude is the required-dependency gate: Claude Code is named,
// never installed by the installer.
func installCheckClaude(stdout io.Writer) bool {
	if _, err := exec.LookPath("claude"); err == nil {
		return false
	}
	fmt.Fprintln(stdout, "Missing required dependencies:")
	fmt.Fprintln(stdout, "  - claude (Claude Code CLI)")
	fmt.Fprintln(stdout, ops.ClaudeMissing)
	fmt.Fprintln(stdout, "Install those first, then re-run.")
	return true
}

// installPackageCommand keeps only real package-manager install steps; a
// project URL is not something the installer can offer to run.
func installPackageCommand(step string) []string {
	if step == "" || strings.HasPrefix(step, "http://") || strings.HasPrefix(step, "https://") {
		return nil
	}
	return strings.Fields(step)
}

func (r *installRun) checkDependencies() int {
	if installCheckClaude(r.stdout) {
		return 1
	}

	if _, err := exec.LookPath("cliproxyapi"); err != nil {
		fmt.Fprintln(r.stdout, "note: cliproxyapi not found.")
		fmt.Fprintln(r.stdout, "  It is optional — needed only for browser or device-code sign-in")
		fmt.Fprintln(r.stdout, "  through a provider bridge. API-key gateways work without it.")
		if _, err := exec.LookPath("brew"); err == nil {
			r.offerPackageStep(adapter.ClipInstallStep())
		} else {
			fmt.Fprintln(r.stdout, "  No brew on PATH — "+adapter.ClipInstallStep())
		}
	}

	if _, err := exec.LookPath("fzf"); err != nil {
		fmt.Fprintln(r.stdout, "note: fzf not found — interactive pickers will use numbered menus.")
		fmt.Fprintln(r.stdout, "  Install fzf for searchable lists; explicit command-line values also work.")
		r.offerPackageStep(ops.FzfInstallStep())
	}
	return 0
}

func installIsTerminal(v any) bool {
	f, ok := v.(interface{ Fd() uintptr })
	return ok && util.IsTerminal(int(f.Fd()))
}

func (r *installRun) interactive() bool {
	if r.interactiveOverride != nil {
		return *r.interactiveOverride
	}
	check := r.terminalCheck
	if check == nil {
		check = installIsTerminal
	}
	return check(r.stdin) && check(r.stderr)
}

func installReadLine(r io.Reader) (string, error) {
	if r == nil {
		return "", io.EOF
	}
	var line []byte
	var one [1]byte
	for {
		n, err := r.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				return string(line), nil
			}
			line = append(line, one[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}

func (r *installRun) offerPackageStep(step string) {
	if cmd := installPackageCommand(step); cmd != nil {
		r.offer(cmd)
	}
}

// offer asks before running an optional install command. It never runs
// unless both stdin and stderr are terminals and the answer is y or yes;
// declining is a normal outcome and never aborts the install.
func (r *installRun) offer(argv []string) bool {
	joined := strings.Join(argv, " ")
	if !r.interactive() {
		fmt.Fprintf(r.stdout, "  non-interactive — skipped. Run yourself: %s\n", joined)
		return false
	}
	fmt.Fprintf(r.stdout, "Install now? %s [y/N] ", joined)
	answer, _ := installReadLine(r.stdin)
	// POSIX `read -r answer` with default IFS trims leading/trailing spaces and tabs.
	if lowered := strings.ToLower(strings.Trim(answer, " \t")); lowered != "y" && lowered != "yes" {
		fmt.Fprintf(r.stdout, "  skipped. Run yourself when ready: %s\n", joined)
		return false
	}
	if err := r.runInstallCommand(argv, nil); err != nil {
		fmt.Fprintf(r.stdout, "  '%s' failed — install it by hand, then re-run this installer.\n", joined)
		return false
	}
	return true
}
