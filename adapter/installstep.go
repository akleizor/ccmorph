package adapter

import "os/exec"

// clipProjectPage is cliproxyapi's project page: the install step on a machine
// with no Homebrew, the same place install.sh sends a person there.
const clipProjectPage = "https://github.com/router-for-me/CLIProxyAPI"

// ClipInstallStep is the one step that installs cliproxyapi on this machine
// (#369): the brew command where Homebrew is on PATH; where it is not, the
// same answer install.sh gives — the project page with the brew command
// beside it, so a brew-first reader who has not put brew on this PATH yet
// still gets the command the README names (GH-1041). The installer, `ccmorph
// add`, `ccmorph run` and `ccmorph doctor` name one answer for the same
// machine.
func ClipInstallStep() string {
	if _, err := exec.LookPath("brew"); err == nil {
		return "brew install cliproxyapi"
	}
	return "brew install cliproxyapi (or see " + clipProjectPage + ")"
}
