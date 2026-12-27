package util

import "os/exec"

// fzfProjectPage is fzf's project page: the install step on a machine whose
// PATH holds none of the package managers the installer's table knows.
const fzfProjectPage = "https://github.com/junegunn/fzf"

// fzfSteps is the installer's package-manager hint table for fzf, now owned
// solely by Go: the first manager on PATH, in this probe order, names the
// command it takes. install.sh is a thin bootstrapper and carries no copy.
var fzfSteps = []struct{ probe, step string }{
	{"brew", "brew install fzf"},
	{"apt-get", "sudo apt-get install -y fzf"},
	{"dnf", "sudo dnf install -y fzf"},
	{"apk", "sudo apk add fzf"},
	{"pacman", "sudo pacman -S fzf"},
	{"zypper", "sudo zypper install -y fzf"},
}

// FzfInstallStep is the one step that installs fzf on this machine (#387):
// the first package-manager command the PATH answers, else the project page.
// The installer's hint reads this same table, so the picker's hint and the
// installer name one step for the same machine, never a command it cannot
// run (#369).
func FzfInstallStep() string {
	for _, pm := range fzfSteps {
		if _, err := exec.LookPath(pm.probe); err == nil {
			return pm.step
		}
	}
	return fzfProjectPage
}
