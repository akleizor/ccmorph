package cli

import (
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

func renderUninstallReport(w io.Writer, plan *uninstallPlan) {
	rootLabel := fmt.Sprintf("%d profiles, their credentials and session history", plan.Profiles)
	if !plan.Redirected && paths.IsDir(installJoin(plan.ConfigRoot, "libexec")) {
		rootLabel += ", and ccmorph's own program files: bin, libexec, share, install.sh"
	}
	if slices.Contains(plan.Unread, plan.Named) {
		rootLabel = "not read, so its profiles, credentials and session history are not counted"
	}
	fmt.Fprintln(w, "Kept, because they are yours:")
	fmt.Fprintf(w, "  %s  (%s)\n", plan.Named, rootLabel)

	codeLabel := "the installed code"
	if plan.PriorProfiles > 0 {
		codeLabel = fmt.Sprintf("the installed code, and %d profile(s), their credentials and session history, from before the state root was redirected", plan.PriorProfiles)
	}
	if paths.IsDir(plan.ConfigRoot) && plan.Redirected {
		fmt.Fprintf(w, "  %s  (%s)\n", plan.CodeDir, codeLabel)
	}
	if len(plan.History) > 0 {
		fmt.Fprintf(w, "  %s  (shared session history, shared with claude)\n", strings.Join(plan.History, ", "))
	}
	if plan.HasState {
		fmt.Fprintf(w, "  %s  (usage receipts)\n", plan.StateNamed)
	}
	if len(plan.CredentialRefs) > 0 {
		fmt.Fprintf(w, "  macOS keychains  (%d ccmorph item(s))\n", len(plan.CredentialRefs))
	}
	if len(plan.Rm) > 0 || len(plan.CredentialRefs) > 0 {
		fmt.Fprintln(w, "To remove those too:")
	}
	if len(plan.Rm) > 0 {
		quoted := make([]string, len(plan.Rm))
		for i, operand := range plan.Rm {
			quoted[i] = installShellQuote(operand)
		}
		fmt.Fprintf(w, "  rm -rf %s\n", strings.Join(quoted, " "))
	}

	loginKeychain := ""
	if uninstallHasLoginRef(plan.CredentialRefs) {
		loginKeychain = uninstallLoginKeychain()
	}
	for _, ref := range plan.CredentialRefs {
		if strings.HasPrefix(ref, "login.") {
			if loginKeychain != "" {
				fmt.Fprintf(w, "  security delete-generic-password -s ccmorph -a %s %s\n", installShellQuote(ref), installShellQuote(loginKeychain))
			} else {
				fmt.Fprintf(w, "  In Keychain Access, remove service ccmorph, account %s, from the login keychain.\n", ref)
			}
		} else {
			fmt.Fprintf(w, "  security delete-generic-password -s ccmorph -a %s\n", installShellQuote(ref))
		}
	}
	for _, note := range plan.Links {
		fmt.Fprintln(w, note)
	}
	fmt.Fprintf(w, "Plugins installed from a profile live in %s and keep working in claude.\n", installJoin(plan.ClaudeRoot, "plugins"))
	fmt.Fprintln(w, "Open a new shell to finish.")
}

func uninstallHasLoginRef(refs []string) bool {
	for _, ref := range refs {
		if strings.HasPrefix(ref, "login.") {
			return true
		}
	}
	return false
}

func uninstallLoginKeychain() string {
	out, err := exec.Command("security", "login-keychain").Output()
	value := strings.TrimRight(string(out), "\n")
	if err == nil {
		if i := strings.IndexByte(value, '"'); i >= 0 {
			value = value[i+1:]
		}
		value = strings.TrimSuffix(value, "\"")
	}
	if !strings.HasPrefix(value, "/") || strings.Contains(value, "\n") {
		return ""
	}
	return value
}
