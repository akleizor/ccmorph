package install

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// uninstallGuard is the #810 rm-operand gate: the last word on the printed
// rm, whatever produced an operand. Following the printed `rm -rf` must never
// delete or unlink what native claude reads through ~/.claude, and nothing
// binds the home or an ancestor of it.
type uninstallGuard struct {
	home, claudeRoot, pHome, pClaude, pNativeClaude string
	trees                                           []string
	dep                                             map[string]bool
	unbounded, unboundedVia                         string
	exemptHistory                                   bool
}

func guardUninstallPlan(plan *uninstallPlan) {
	g := newUninstallGuard(plan)
	g.collect()
	plan.Rm, plan.preserve.Links = g.judge(plan.Rm, plan.preserve.Links)
}

func newUninstallGuard(plan *uninstallPlan) *uninstallGuard {
	nativeClaude := paths.ClaudeHomeFor(plan.Home)
	claudeRoot := plan.ClaudeRoot
	if claudeRoot == "" {
		claudeRoot = nativeClaude
	}
	pClaude := uninstallPhysicalAbs(claudeRoot)
	pNativeClaude := pClaude
	if nativeClaude != claudeRoot {
		pNativeClaude = uninstallPhysicalAbs(nativeClaude)
	}
	distinct := pNativeClaude != pClaude && !paths.SameFile(pNativeClaude, pClaude)
	trees := []string{pClaude}
	if distinct {
		trees = append(trees, pNativeClaude)
	}
	return &uninstallGuard{
		home: plan.Home, claudeRoot: claudeRoot,
		pHome: uninstallPhysicalAbs(plan.Home), pClaude: pClaude, pNativeClaude: pNativeClaude,
		trees: trees, dep: make(map[string]bool),
		exemptHistory: claudeRoot == nativeClaude || distinct,
	}
}

func uninstallHistoryStoreName(rel string) bool {
	rel = strings.ToLower(rel)
	return rel == "history.jsonl" || rel == "projects" || rel == "paste-cache"
}

// uninstallHistoryTop reports whether entry lies in a top-level history store
// directly under tree.
func uninstallHistoryTop(entry, tree string) bool {
	rel := strings.TrimPrefix(entry, tree+"/")
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		rel = rel[:i]
	}
	return uninstallHistoryStoreName(rel)
}

func (g *uninstallGuard) walk(base, path string) {
	uninstallWalk(base, path, func(entry string) { g.dep[entry] = true })
}

// uninstallSameEntry reports whether two entries as walk records them are one
// entry: the same spelling; the same name, in any case, in one directory; or,
// when neither is a link, one file by identity (a firmlink or a bind mount).
func uninstallSameEntry(a, b string) bool {
	if a == b {
		return true
	}
	if strings.EqualFold(installPathBase(a), installPathBase(b)) && paths.SameFile(installPathDir(a), installPathDir(b)) {
		return true
	}
	return !paths.IsSymlink(a) && !paths.IsSymlink(b) && paths.SameFile(a, b)
}

// holdsHome reports whether path is the home or a directory above it.
func (g *uninstallGuard) holdsHome(path string) bool {
	for a := g.pHome; ; a = installPathDir(a) {
		if paths.SameFile(a, path) {
			return true
		}
		if a == "/" {
			return false
		}
	}
}

func (g *uninstallGuard) inTree(a string) bool {
	for _, t := range g.trees {
		if a == t {
			return true
		}
		if strings.HasPrefix(a, t+"/") {
			if g.exemptHistory && t == g.pClaude && uninstallHistoryTop(a, t) {
				continue
			}
			return true
		}
	}
	b := ""
	for {
		for _, t := range g.trees {
			if !paths.SameFile(a, t) {
				continue
			}
			if g.exemptHistory && t == g.pClaude && b != "" && uninstallHistoryStoreName(installPathBase(b)) {
				continue
			}
			return true
		}
		if a == "/" {
			return false
		}
		b, a = a, installPathDir(a)
	}
}

func (g *uninstallGuard) linksIn(t string) []string {
	var links []string
	_ = filepath.WalkDir(t, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if g.exemptHistory && t == g.pClaude && installPathDir(path) == t && uninstallHistoryStoreName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			links = append(links, path)
		}
		return nil
	})
	return links
}

func (g *uninstallGuard) collect() {
	base, err := os.Getwd()
	if err != nil || base == "" {
		base = "/"
	}
	base = uninstallPhysicalAbs(base)
	plugins := installJoin(g.claudeRoot, "plugins")
	protected := []string{g.home, g.claudeRoot, plugins, installJoin(g.home, ".claude.json")}
	if native := paths.ClaudeHomeFor(g.home); native != g.claudeRoot {
		protected = append(protected, native, installJoin(native, "plugins"))
	}
	for _, x := range protected {
		g.walk(base, x)
	}
	if g.holdsHome(g.pClaude) {
		g.unbounded, g.unboundedVia = g.pClaude, g.claudeRoot
	} else if g.pNativeClaude != g.pClaude && g.holdsHome(g.pNativeClaude) {
		g.unbounded, g.unboundedVia = g.pNativeClaude, paths.ClaudeHomeFor(g.home)
	}
	for i := 0; i < len(g.trees) && g.unbounded == ""; i++ {
		for _, link := range g.linksIn(g.trees[i]) {
			g.walk(installPathDir(link), installPathBase(link))
			target := uninstallPhysicalAbs(link)
			if !paths.Exists(target) {
				continue
			}
			if g.holdsHome(target) {
				g.unbounded, g.unboundedVia = target, link
				break
			}
			if !g.inTree(target) {
				g.trees = append(g.trees, target)
			}
		}
	}
}

// uninstallGuardRmReach returns the physical path `rm -rf` on an operand
// deletes: the link entry alone for a symlink spelled without a trailing
// slash, else the tree the spelling resolves to (physical, never lexical ..).
func uninstallGuardRmReach(operand string) string {
	if !strings.HasSuffix(operand, "/") && paths.IsSymlink(operand) {
		return uninstallChild(uninstallPhysicalAbs(installPathDir(operand)), installPathBase(operand))
	}
	return uninstallPhysicalAbs(operand)
}

func (g *uninstallGuard) reachesNative(r string) bool {
	if r == "/" {
		return true
	}
	for d := range g.dep {
		for a := d; a != "/" && a != "."; a = installPathDir(a) {
			if uninstallSameEntry(a, r) {
				return true
			}
		}
	}
	for a := r; a != "/"; a = installPathDir(a) {
		e := installPathDir(a)
		for _, t := range g.trees {
			if !paths.SameFile(e, t) {
				continue
			}
			if a == r && t == g.pClaude && uninstallHistoryStoreName(installPathBase(a)) {
				continue
			}
			return true
		}
	}
	return false
}

func dropLinkPrefix(links []string, prefix string) []string {
	out := links[:0]
	for _, line := range links {
		if !strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

func (g *uninstallGuard) judge(rm, links []string) ([]string, []string) {
	kept := make([]string, 0, len(rm))
	links = append([]string(nil), links...)
	for _, operand := range rm {
		if g.unbounded != "" {
			links = dropLinkPrefix(links, operand+" is a symlink to ")
			links = append(links, fmt.Sprintf("%s is left off the rm: %s leads to %s, the home or a directory above it, and what native claude reads through it cannot be searched, so nothing is put on the rm; what ccmorph wrote there stays: remove it by hand.", operand, g.unboundedVia, g.unbounded))
			continue
		}
		reach := uninstallGuardRmReach(operand)
		if !g.reachesNative(reach) {
			kept = append(kept, operand)
			continue
		}
		links = dropLinkPrefix(links, operand+" is a symlink to ")
		why := reach
		if !strings.HasSuffix(operand, "/") && paths.IsSymlink(operand) {
			why += " (a symlink to " + uninstallPhysicalAbs(operand) + ")"
		}
		links = append(links, fmt.Sprintf("%s is left off the rm: rm -rf on it would delete %s, which native claude reads: it is the home, ~/.claude or ~/.claude.json, holds one of them, lies inside ~/.claude or what a link in it leads to, or is a link or directory on the way to one of them; what ccmorph wrote there stays: remove it by hand.", operand, why))
	}
	return kept, links
}
