package cli

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// uninstallGuard is the Go port of install.sh's #810 rm-operand gate
// (install.sh:708-1046): the last word on the printed rm, whatever produced an
// operand. Following the printed `rm -rf` must never delete or unlink what
// native claude reads through ~/.claude, and nothing binds the home or an
// ancestor of it.
type uninstallGuard struct {
	home         string
	claudeRoot   string
	pHome        string
	pClaude      string
	trees        []string
	dep          []string
	depSet       map[string]bool
	anc          []string
	unbounded    string
	unboundedVia string
}

func guardUninstallPlan(plan *uninstallPlan) {
	g := newUninstallGuard(plan)
	g.collect()
	plan.Rm, plan.Links = g.judge(plan.Rm, plan.Links)
}

func newUninstallGuard(plan *uninstallPlan) *uninstallGuard {
	home := plan.Home
	claudeRoot := plan.ClaudeRoot
	if claudeRoot == "" {
		claudeRoot = installJoin(home, ".claude")
	}
	pClaude := uninstallPhysicalAbs(claudeRoot)
	return &uninstallGuard{
		home:       home,
		claudeRoot: claudeRoot,
		pHome:      uninstallPhysicalAbs(home),
		pClaude:    pClaude,
		trees:      []string{pClaude},
		depSet:     make(map[string]bool),
	}
}

func uninstallHistoryStoreName(rel string) bool {
	rel = strings.ToLower(rel)
	return rel == "history.jsonl" || rel == "projects" || rel == "paste-cache"
}

// quiet reports whether an entry lies inside a tree, outside the history
// stores: an operand above it is inside that tree, or is it, and is refused
// for that already, so the entry needs no record. A history-store entry is
// recorded: the rm may name a store, never one native claude is reached
// through.
func (g *uninstallGuard) quiet(entry string) bool {
	for _, t := range g.trees {
		if !strings.HasPrefix(entry, t+"/") {
			continue
		}
		if t == g.pClaude {
			rel := strings.TrimPrefix(entry, t+"/")
			if i := strings.IndexByte(rel, '/'); i >= 0 {
				rel = rel[:i]
			}
			if uninstallHistoryStoreName(rel) {
				continue
			}
		}
		return true
	}
	return false
}

func (g *uninstallGuard) addDep(entry string) {
	if g.quiet(entry) || g.depSet[entry] {
		return
	}
	g.depSet[entry] = true
	g.dep = append(g.dep, entry)
}

// walk records in dep every entry the kernel visits resolving path, each as
// its physical parent plus its own name. A `..` steps to the physical parent;
// a relative target is read from the link's own directory. At most 40 links
// (the kernel's own limit); a link that cannot be read ends the walk.
func (g *uninstallGuard) walk(base, path string) {
	cur := base
	if strings.HasPrefix(path, "/") {
		cur = "/"
	}
	rest := path
	hops := 0
	for rest != "" {
		var component string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			component, rest = rest[:i], rest[i+1:]
		} else {
			component, rest = rest, ""
		}
		switch component {
		case "", ".":
			continue
		case "..":
			cur = installPathDir(cur)
			continue
		}
		n := cur + "/" + component
		if cur == "/" {
			n = "/" + component
		}
		g.addDep(n)
		if paths.IsSymlink(n) {
			hops++
			if hops > 40 {
				return
			}
			target, err := os.Readlink(n)
			if err != nil || target == "" {
				return
			}
			if strings.HasPrefix(target, "/") {
				cur = "/"
			}
			if rest == "" {
				rest = target
			} else {
				rest = target + "/" + rest
			}
		} else {
			cur = n
		}
	}
}

func uninstallSameFile(a, b string) bool {
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(sa, sb)
}

// sameEntry reports whether two entries as walk records them are one entry:
// the same spelling; the same name, in any case, in one directory (a
// case-folding volume reads them as one); or, when neither is a link, one
// file by identity (a firmlink or a bind mount).
func uninstallSameEntry(a, b string) bool {
	if a == b {
		return true
	}
	t1 := strings.ToLower(installPathBase(a))
	t2 := strings.ToLower(installPathBase(b))
	if t1 == t2 && uninstallSameFile(installPathDir(a), installPathDir(b)) {
		return true
	}
	return !paths.IsSymlink(a) && !paths.IsSymlink(b) && uninstallSameFile(a, b)
}

// holdsHome reports whether path is the home or a directory above it.
func (g *uninstallGuard) holdsHome(path string) bool {
	a := g.pHome
	for {
		if uninstallSameFile(a, path) {
			return true
		}
		if a == "/" {
			return false
		}
		a = installPathDir(a)
	}
}

func (g *uninstallGuard) inTree(a string) bool {
	for _, t := range g.trees {
		if a == t {
			return true
		}
		if !strings.HasPrefix(a, t+"/") {
			continue
		}
		if t == g.pClaude {
			rel := strings.TrimPrefix(a, t+"/")
			if i := strings.IndexByte(rel, '/'); i >= 0 {
				rel = rel[:i]
			}
			if uninstallHistoryStoreName(rel) {
				continue
			}
		}
		return true
	}
	b := ""
	for {
		for _, t := range g.trees {
			if !uninstallSameFile(a, t) {
				continue
			}
			if t == g.pClaude && b != "" {
				if uninstallHistoryStoreName(installPathBase(b)) {
					continue
				}
			}
			return true
		}
		if a == "/" {
			return false
		}
		b = a
		a = installPathDir(a)
	}
}

func uninstallFindLinks(root string) []string {
	var links []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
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
	claudeJSON := installJoin(g.home, ".claude.json")
	for _, x := range []string{g.home, g.claudeRoot, plugins, claudeJSON} {
		g.walk(base, x)
	}

	if g.holdsHome(g.pClaude) {
		g.unbounded = g.pClaude
		g.unboundedVia = installJoin(g.home, ".claude")
	}
	for treeIdx := 0; g.unbounded == ""; {
		if treeIdx >= len(g.trees) {
			break
		}
		t := g.trees[treeIdx]
		treeIdx++
		var links []string
		entries, err := os.ReadDir(t)
		if err == nil {
			for _, entry := range entries {
				if t == g.pClaude {
					switch entry.Name() {
					case "history.jsonl", "projects", "paste-cache":
						continue
					}
				}
				full := t + "/" + entry.Name()
				if t == "/" {
					full = "/" + entry.Name()
				}
				if !paths.Exists(full) && !paths.IsSymlink(full) {
					continue
				}
				info, err := os.Lstat(full)
				if err != nil {
					continue
				}
				if info.Mode()&os.ModeSymlink != 0 {
					links = append(links, full)
				} else if info.IsDir() {
					links = append(links, uninstallFindLinks(full)...)
				}
			}
		}
		for _, link := range links {
			g.walk(installPathDir(link), installPathBase(link))
			target := uninstallPhysicalAbs(link)
			if !paths.Exists(target) {
				continue
			}
			if g.holdsHome(target) {
				g.unbounded = target
				g.unboundedVia = link
				break
			}
			if g.inTree(target) {
				continue
			}
			g.trees = append(g.trees, target)
		}
	}

	seen := make(map[string]bool)
	for _, x := range g.dep {
		for x != "/" && !seen[x] {
			seen[x] = true
			g.anc = append(g.anc, x)
			x = installPathDir(x)
		}
	}
}

// rmReach returns the physical path `rm -rf` on an operand deletes: the link
// entry alone for a symlink spelled without a trailing slash, else the tree
// the spelling resolves to (physical, never lexical `..`).
func uninstallGuardRmReach(operand string) string {
	if !strings.HasSuffix(operand, "/") && paths.IsSymlink(operand) {
		h := uninstallPhysicalAbs(installPathDir(operand))
		t := installPathBase(operand)
		if h == "/" {
			return "/" + t
		}
		return h + "/" + t
	}
	return uninstallPhysicalAbs(operand)
}

func (g *uninstallGuard) reachesNative(r string) bool {
	if r == "/" {
		return true
	}
	for _, a := range g.anc {
		if uninstallSameEntry(a, r) {
			return true
		}
	}
	a := r
	for a != "/" {
		e := installPathDir(a)
		for _, t := range g.trees {
			if !uninstallSameFile(e, t) {
				continue
			}
			if a == r && t == g.pClaude {
				if uninstallHistoryStoreName(installPathBase(a)) {
					continue
				}
			}
			return true
		}
		a = e
	}
	return false
}

func dropLinkPrefix(links []string, prefix string) []string {
	out := links[:0]
	for _, line := range links {
		if strings.HasPrefix(line, prefix) {
			continue
		}
		out = append(out, line)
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
			why = why + " (a symlink to " + uninstallPhysicalAbs(operand) + ")"
		}
		links = append(links, fmt.Sprintf("%s is left off the rm: rm -rf on it would delete %s, which native claude reads: it is the home, ~/.claude or ~/.claude.json, holds one of them, lies inside ~/.claude or what a link in it leads to, or is a link or directory on the way to one of them; what ccmorph wrote there stays: remove it by hand.", operand, why))
	}
	return kept, links
}
