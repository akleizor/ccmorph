package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// installHintContext is the environment the post-install hints inspect. It is
// read once by the install run so tests can pin each value without a real home.
type installHintContext struct {
	configRoot   string
	binRoot      string
	osName       string
	home         string
	shell        string
	pathEnv      string
	fpath        string
	zdotdir      string
	readFile     func(string) ([]byte, error)
	compinitScan func([]byte) (runs, known bool)
}

func installReadHintFile(ctx installHintContext, path string) ([]byte, error) {
	if ctx.readFile != nil {
		return ctx.readFile(path)
	}
	return os.ReadFile(path)
}

func installZDotOrHome(ctx installHintContext) string {
	if ctx.zdotdir != "" {
		return ctx.zdotdir
	}
	return ctx.home
}

func installZshrcPath(ctx installHintContext) string {
	return installJoin(installZDotOrHome(ctx), ".zshrc")
}

func installShellName(shell string) string {
	if shell == "" {
		return ""
	}
	return installPathBase(shell)
}

func installOSIsDarwin(osName string) bool {
	return strings.EqualFold(osName, "Darwin")
}

// installShellQuote is install.sh's _shq: bare when the directory needs no
// quoting, otherwise one single-quoted shell word.
func installShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		safe := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("_./:@%+=-", c) >= 0
		if !safe {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func installLegacyBlockHint(w io.Writer, ctx installHintContext) bool {
	rcPath := installZshrcPath(ctx)
	if !paths.IsFile(rcPath) {
		return false
	}
	data, err := installReadHintFile(ctx, rcPath)
	if err != nil || !strings.Contains(string(data), "# >>> ccmorph >>>") {
		return false
	}
	fmt.Fprintf(w, "Found a legacy ccmorph block in %s; remove it by hand if desired.\n", rcPath)
	return true
}

// installPathHint prints the PATH advice when binRoot is absent from PATH
// (literal colon-delimited membership, like install.sh) and returns the
// spelling the closing Check line should use.
func installPathHint(w io.Writer, ctx installHintContext) string {
	if strings.Contains(":"+ctx.pathEnv+":", ":"+ctx.binRoot+":") {
		return "ccmorph"
	}
	ccmorphCmd := ctx.binRoot + "/ccmorph"
	rcLine := `export PATH="` + ctx.binRoot + `:$PATH"`
	var rcFile string
	switch installShellName(ctx.shell) {
	case "fish":
		rcFile = ctx.home + "/.config/fish/config.fish"
		rcLine = "fish_add_path " + ctx.binRoot
	case "bash":
		if installOSIsDarwin(ctx.osName) {
			rcFile = ctx.home + "/.bash_profile"
		} else {
			rcFile = ctx.home + "/.bashrc"
		}
	default:
		rcFile = installZshrcPath(ctx)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s is not on your PATH, so 'ccmorph' will not be found yet.\n", ctx.binRoot)
	fmt.Fprintf(w, "  Add this line to %s yourself, then open a new terminal:\n", rcFile)
	fmt.Fprintf(w, "  %s\n", rcLine)
	return ccmorphCmd
}

// installCompletionHint ports install.sh's zsh completion advice, asking
// util.FpathBound and util.CompinitRuns for the two halves doctor also asks.
func installCompletionHint(w io.Writer, ctx installHintContext) bool {
	switch installShellName(ctx.shell) {
	case "bash", "fish":
		return false
	}
	compDir := ctx.configRoot + "/share/zsh/site-functions"
	zshrc := installZshrcPath(ctx)
	rc, _ := installReadHintFile(ctx, zshrc)
	bound := util.FpathBound(rc, compDir, ctx.fpath)
	compinitRuns, compinitKnown := false, true
	if paths.IsFile(zshrc) {
		if ctx.compinitScan != nil {
			compinitRuns, compinitKnown = ctx.compinitScan(rc)
		} else {
			compinitRuns = util.CompinitRuns(rc)
		}
	}
	if bound && compinitRuns {
		return false
	}
	fmt.Fprintln(w)
	quoted := installShellQuote(compDir)
	switch {
	case compinitRuns:
		fmt.Fprintf(w, "Tab completion for ccmorph is in %s, which zsh does not search yet.\n", compDir)
		fmt.Fprintf(w, "  Add this line to %s yourself, above the line that runs compinit (or loads Oh My Zsh); Tab completes in the next zsh you start:\n", zshrc)
		fmt.Fprintf(w, "  fpath=(%s $fpath)\n", quoted)
	case bound:
		if compinitKnown {
			fmt.Fprintf(w, "%s puts %s on fpath, but nothing in it starts zsh's completion system.\n", zshrc, compDir)
		} else {
			fmt.Fprintf(w, "%s puts %s on fpath, but whether it starts zsh's completion system could not be checked.\n", zshrc, compDir)
		}
		fmt.Fprintf(w, "  Add this line to %s yourself, under the fpath line; Tab completes in the next zsh you start:\n", zshrc)
		fmt.Fprintln(w, "  autoload -Uz compinit && compinit")
	default:
		if compinitKnown {
			fmt.Fprintf(w, "Tab completion for ccmorph is in %s, which zsh does not search — and nothing starts zsh's completion system.\n", compDir)
		} else {
			fmt.Fprintf(w, "Tab completion for ccmorph is in %s, which zsh does not search — and whether zsh's completion system starts could not be checked.\n", compDir)
		}
		fmt.Fprintf(w, "  Add these two lines to %s yourself; Tab completes in the next zsh you start:\n", zshrc)
		fmt.Fprintf(w, "  fpath=(%s $fpath)\n", quoted)
		fmt.Fprintln(w, "  autoload -Uz compinit && compinit")
	}
	return true
}

// installClosingReport prints the final block: what survived an update, the
// Check line and, only on a fresh install, the Next step.
func installClosingReport(w io.Writer, ctx installHintContext, snapshot InstallSnapshot, newVersion, ccmorphCmd string) {
	fmt.Fprintln(w)
	if snapshot.IsUpdate {
		if snapshot.PriorVersion != "" && snapshot.PriorVersion != newVersion {
			fmt.Fprintf(w, "Done. Updated ccmorph %s -> %s.\n", snapshot.PriorVersion, newVersion)
		} else {
			fmt.Fprintf(w, "Done. ccmorph %s reinstalled in place.\n", newVersion)
		}
		var kept []string
		if snapshot.PriorProfiles > 0 {
			kept = append(kept, fmt.Sprintf("%d profile(s)", snapshot.PriorProfiles))
		}
		if paths.IsFile(ctx.configRoot + "/local.sh") {
			kept = append(kept, "local.sh overrides")
		}
		if len(kept) > 0 {
			fmt.Fprintf(w, "Preserved: %s\n", strings.Join(kept, ", "))
		}
		fmt.Fprintln(w, "The new code is live immediately — ccmorph reads it on each run.")
	} else {
		fmt.Fprintln(w, "Done. ccmorph is installed (no profiles — fresh install).")
	}
	fmt.Fprintf(w, "Check:  %s doctor\n", ccmorphCmd)
	if !snapshot.IsUpdate && ccmorphCmd != "ccmorph" {
		fmt.Fprintln(w, "Run the next step in the new terminal above — this one cannot find 'ccmorph' yet:")
	}
	if !snapshot.IsUpdate {
		fmt.Fprintln(w, "Next:   ccmorph add <name>")
	}
}
