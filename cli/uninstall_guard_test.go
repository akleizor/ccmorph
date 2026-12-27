package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

type uninstallGuardCase struct {
	base   string
	home   string
	claude string
	config string
}

func newUninstallGuardCase(t *testing.T) *uninstallGuardCase {
	t.Helper()
	f := newUninstallFixture(t)
	c := &uninstallGuardCase{
		base:   f.base,
		home:   f.home,
		claude: filepath.Join(f.home, ".claude"),
		config: f.config,
	}
	writeInstallFile(t, filepath.Join(c.claude, "settings.json"), "{}\n", 0o644)
	if err := os.MkdirAll(filepath.Join(c.claude, "plugins", "marketplaces", "example"), 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(c.home, ".config"), 0o755); err != nil {
		t.Fatalf("mkdir .config: %v", err)
	}
	return c
}

func uninstallGuardPhysical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", path, err)
	}
	return resolved
}

func uninstallGuardWouldDelete(t *testing.T, path string) string {
	t.Helper()
	return "would delete " + uninstallGuardPhysical(t, path)
}

func uninstallGuardMkdir(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
}

func uninstallGuardSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func uninstallGuardRun(t *testing.T) string {
	t.Helper()
	code, out, errOut := uninstallRunInstallMain(t, "--uninstall", "--os", "Linux")
	if code != 0 {
		t.Fatalf("uninstall exit = %d, stderr = %q\n%s", code, errOut, out)
	}
	return out
}

func uninstallGuardRmLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  rm -rf ") {
			return line
		}
	}
	return ""
}

// uninstallGuardWords splits the printed rm line the way the shell parser
// does for the simple single-quoted words installShellQuote emits.
func uninstallGuardWords(line string) []string {
	rest := strings.TrimPrefix(line, "  rm -rf ")
	var words []string
	for rest != "" {
		rest = strings.TrimLeft(rest, " ")
		if rest == "" {
			break
		}
		if rest[0] == '\'' {
			var b strings.Builder
			i := 1
			for i < len(rest) {
				if rest[i] == '\'' {
					if i+1 < len(rest) && rest[i+1] == '\\' && i+3 < len(rest) && rest[i+2] == '\'' && rest[i+3] == '\'' {
						b.WriteByte('\'')
						i += 4
						continue
					}
					i++
					break
				}
				b.WriteByte(rest[i])
				i++
			}
			words = append(words, b.String())
			rest = rest[i:]
			continue
		}
		i := strings.IndexByte(rest, ' ')
		if i < 0 {
			words = append(words, rest)
			break
		}
		words = append(words, rest[:i])
		rest = rest[i:]
	}
	return words
}

func uninstallGuardFollowRm(t *testing.T, out, base string) {
	t.Helper()
	line := uninstallGuardRmLine(out)
	if line == "" {
		return
	}
	baseResolved := uninstallGuardPhysical(t, base)
	for _, operand := range uninstallGuardWords(line) {
		resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(operand))
		if err != nil {
			t.Fatalf("printed rm operand %q parent unresolved: %v", operand, err)
		}
		if !strings.HasPrefix(operand, base+"/") && !strings.HasPrefix(operand, baseResolved+"/") {
			t.Fatalf("printed rm operand %q escapes case dir %s", operand, base)
		}
		if resolvedParent != base && resolvedParent != baseResolved &&
			!strings.HasPrefix(resolvedParent, base+"/") && !strings.HasPrefix(resolvedParent, baseResolved+"/") {
			t.Fatalf("printed rm operand %q resolves outside case dir %s", operand, base)
		}
	}
	for _, operand := range uninstallGuardWords(line) {
		if err := os.RemoveAll(operand); err != nil {
			t.Fatalf("rm operand %q: %v", operand, err)
		}
	}
}

func uninstallGuardRequireNativeKept(t *testing.T, c *uninstallGuardCase, files ...string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(c.home)); err != nil {
		t.Fatalf("home removed: %v", err)
	}
	for _, file := range files {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("native claude file %s was removed: %v", file, err)
		}
	}
}

func uninstallGuardRequireLeftOff(t *testing.T, out, operand, why string) {
	t.Helper()
	if line := uninstallGuardRmLine(out); line != "" {
		t.Fatalf("printed rm still present: %q\n%s", line, out)
	}
	if !strings.Contains(out, "  "+operand+"  (") {
		t.Fatalf("kept line missing operand %q:\n%s", operand, out)
	}
	refusal := operand + " is left off the rm: "
	if !strings.Contains(out, refusal) {
		t.Fatalf("refusal line missing %q:\n%s", refusal, out)
	}
	if why != "" && !strings.Contains(out, why) {
		t.Fatalf("refusal line missing %q:\n%s", why, out)
	}
	if strings.Contains(out, operand+" is a symlink to") {
		t.Fatalf("stale symlink note for %q not withdrawn:\n%s", operand, out)
	}
	if strings.Contains(out, "To remove those too:") {
		t.Fatalf("report still prints an rm section:\n%s", out)
	}
}

func TestUninstallGuardDirectRootsAndAncestors(t *testing.T) {
	t.Run("state_root_is_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		t.Setenv("CCMORPH_STATE_DIR", c.claude)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.claude, uninstallGuardWouldDelete(t, c.claude))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("state_root_is_claude_with_trailing_slash", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		t.Setenv("CCMORPH_STATE_DIR", c.claude+"/")
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.claude+"/", uninstallGuardWouldDelete(t, c.claude))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("state_root_is_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		t.Setenv("CCMORPH_STATE_DIR", c.home)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.home, uninstallGuardWouldDelete(t, c.home))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("state_root_inside_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		agents := filepath.Join(c.claude, "agents")
		uninstallGuardMkdir(t, agents)
		t.Setenv("CCMORPH_STATE_DIR", agents)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, agents, uninstallGuardWouldDelete(t, agents))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		uninstallGuardRequireNativeKept(t, c, agents)
	})

	t.Run("state_root_through_link_to_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		agents := filepath.Join(c.claude, "agents")
		uninstallGuardMkdir(t, agents)
		lnk := filepath.Join(c.base, "lnk")
		uninstallGuardSymlink(t, c.claude, lnk)
		t.Setenv("CCMORPH_STATE_DIR", filepath.Join(lnk, "agents"))
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, filepath.Join(lnk, "agents"), uninstallGuardWouldDelete(t, agents))
	})

	t.Run("state_root_dotdot_past_link_into_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		x := filepath.Join(c.claude, "x")
		uninstallGuardMkdir(t, x)
		lnk := filepath.Join(c.base, "lnk")
		uninstallGuardSymlink(t, x, lnk)
		operand := lnk + "/.."
		t.Setenv("CCMORPH_STATE_DIR", operand)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, operand, uninstallGuardWouldDelete(t, c.claude))
	})

	t.Run("state_root_is_parent_of_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		t.Setenv("CCMORPH_STATE_DIR", c.base)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.base, uninstallGuardWouldDelete(t, c.base))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("state_root_is_filesystem_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		plan := &uninstallPlan{
			Home:       c.home,
			ClaudeRoot: c.claude,
			Rm:         []string{"/"},
			Links:      []string{"unrelated note"},
		}
		guardUninstallPlan(plan)
		if len(plan.Rm) != 0 {
			t.Fatalf("root stayed on rm: %v", plan.Rm)
		}
		joined := strings.Join(plan.Links, "\n")
		if !strings.Contains(joined, "/ is left off the rm: rm -rf on it would delete /, which native claude reads") {
			t.Fatalf("root refusal missing:\n%s", joined)
		}
		if !strings.Contains(joined, "unrelated note") {
			t.Fatalf("unrelated note dropped:\n%s", joined)
		}
	})

	t.Run("claude_itself_is_a_symlink", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		native := filepath.Join(c.base, "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatalf("rename claude: %v", err)
		}
		uninstallGuardSymlink(t, native, c.claude)
		t.Setenv("CCMORPH_STATE_DIR", c.claude)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.claude, "(a symlink to "+uninstallGuardPhysical(t, native)+")")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardXDGLinkSpellings(t *testing.T) {
	t.Run("xdg_config_home_trailing_slash", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		xdg := filepath.Join(c.base, "xdg")
		uninstallGuardMkdir(t, xdg)
		link := filepath.Join(xdg, "ccmorph")
		uninstallGuardSymlink(t, c.claude, link)
		t.Setenv("XDG_CONFIG_HOME", xdg+"/")
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+link)
		uninstallGuardFollowRm(t, out, c.base)
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Fatalf("printed rm left config link %s: %v", link, err)
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("xdg_state_home_trailing_slash", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		st := filepath.Join(c.base, "st")
		uninstallGuardMkdir(t, st)
		link := filepath.Join(st, "ccmorph")
		uninstallGuardSymlink(t, c.claude, link)
		t.Setenv("XDG_STATE_HOME", st+"/")
		out := uninstallGuardRun(t)
		line := uninstallGuardRmLine(out)
		found := false
		for _, operand := range uninstallGuardWords(line) {
			if operand == link {
				found = true
			}
		}
		if !found {
			t.Fatalf("printed rm line missing state link %s: %q\n%s", link, line, out)
		}
		uninstallGuardFollowRm(t, out, c.base)
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Fatalf("printed rm left state link %s: %v", link, err)
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardStateRootLinkSpellings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spelling string
	}{
		{"slash", "/"},
		{"double_slash", "//"},
		{"dot", "/."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			state := filepath.Join(c.base, "state")
			uninstallGuardSymlink(t, c.claude, state)
			t.Setenv("CCMORPH_STATE_DIR", state+tc.spelling)
			physicalClaude := uninstallGuardPhysical(t, c.claude)
			out := uninstallGuardRun(t)
			uninstallRequireLine(t, out, "  rm -rf "+state)
			uninstallRequireContains(t, out, state+" is a symlink to "+physicalClaude+", which sits inside ~/.claude or contains it")
			uninstallGuardFollowRm(t, out, c.base)
			if _, err := os.Lstat(state); !os.IsNotExist(err) {
				t.Fatalf("printed rm left link %s: %v", state, err)
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}
}

func TestUninstallGuardPhysicalRootResolution(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spelling string
	}{
		{"phys", "alias/../state/"},
		{"physplain", "alias/../state"},
		{"physdot", "alias/../state/."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUninstallGuardCase(t)
			uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "actual", "state"))
			native := filepath.Join(c.base, "native")
			if err := os.Rename(c.claude, native); err != nil {
				t.Fatalf("rename claude: %v", err)
			}
			uninstallGuardSymlink(t, native, filepath.Join(c.base, "state"))
			uninstallGuardSymlink(t, filepath.Join(c.base, "state"), c.claude)
			uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "alias"))
			t.Setenv("CCMORPH_STATE_DIR", c.base+"/"+tc.spelling)
			out := uninstallGuardRun(t)
			line := uninstallGuardRmLine(out)
			if line == "" {
				t.Fatalf("no rm line:\n%s", out)
			}
			selected := uninstallGuardPhysical(t, filepath.Join(c.base, "actual", "state"))
			named := false
			for _, operand := range uninstallGuardWords(line) {
				resolved := uninstallPhysicalAbs(operand)
				if resolved == selected {
					named = true
				}
				if operand == filepath.Join(c.base, "state") || resolved == uninstallGuardPhysical(t, filepath.Join(c.base, "state")) {
					t.Fatalf("rm names the hop claude depends on: %q\n%s", operand, out)
				}
			}
			if !named {
				t.Fatalf("rm does not name selected root %s: %s", selected, line)
			}
			uninstallGuardFollowRm(t, out, c.base)
			if _, err := os.Stat(filepath.Join(c.base, "actual", "state")); !os.IsNotExist(err) {
				t.Fatalf("selected root still exists: %v", err)
			}
			if !paths.IsSymlink(filepath.Join(c.base, "state")) {
				t.Fatalf("hop link removed")
			}
			if _, err := os.Stat(c.claude); err != nil {
				t.Fatalf("claude unreachable: %v", err)
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}
}

func uninstallGuardPhysHopCase(t *testing.T) *uninstallGuardCase {
	t.Helper()
	c := newUninstallGuardCase(t)
	uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "child"))
	native := filepath.Join(c.base, "native")
	if err := os.Rename(c.claude, native); err != nil {
		t.Fatalf("rename claude: %v", err)
	}
	uninstallGuardSymlink(t, native, filepath.Join(c.base, "state"))
	uninstallGuardSymlink(t, filepath.Join(c.base, "state"), c.claude)
	uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "alias"))
	return c
}

func TestUninstallGuardHopLinksSurvive(t *testing.T) {
	t.Run("hop", func(t *testing.T) {
		c := uninstallGuardPhysHopCase(t)
		hop := filepath.Join(c.base, "state")
		t.Setenv("CCMORPH_STATE_DIR", hop)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, hop, "which native claude reads")
		if !paths.IsSymlink(hop) {
			t.Fatalf("hop link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("twohop", func(t *testing.T) {
		c := uninstallGuardPhysHopCase(t)
		hop := filepath.Join(c.base, "hop")
		uninstallGuardSymlink(t, filepath.Join(c.base, "state"), hop)
		if err := os.Remove(c.claude); err != nil {
			t.Fatalf("remove claude link: %v", err)
		}
		uninstallGuardSymlink(t, hop, c.claude)
		t.Setenv("CCMORPH_STATE_DIR", hop)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, hop, "which native claude reads")
		if !paths.IsSymlink(hop) {
			t.Fatalf("mid-chain hop link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("twohop_physical_target_refused", func(t *testing.T) {
		c := uninstallGuardPhysHopCase(t)
		hop := filepath.Join(c.base, "hop")
		uninstallGuardSymlink(t, filepath.Join(c.base, "state"), hop)
		if err := os.Remove(c.claude); err != nil {
			t.Fatalf("remove claude link: %v", err)
		}
		uninstallGuardSymlink(t, hop, c.claude)
		target := filepath.Join(c.base, "native")
		t.Setenv("CCMORPH_STATE_DIR", target)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, target, uninstallGuardWouldDelete(t, target))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(target, "settings.json"))
	})
}

func uninstallGuardMidHopCase(t *testing.T) *uninstallGuardCase {
	t.Helper()
	c := newUninstallGuardCase(t)
	c.base = uninstallGuardPhysical(t, c.base)
	c.home = filepath.Join(c.base, "home")
	c.claude = filepath.Join(c.home, ".claude")
	c.config = filepath.Join(c.home, ".config", "ccmorph")
	uninstallGuardMkdir(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "data"))
	native := filepath.Join(c.base, "data", "native")
	if err := os.Rename(c.claude, native); err != nil {
		t.Fatalf("rename claude: %v", err)
	}
	uninstallGuardSymlink(t, filepath.Join(c.base, "data"), filepath.Join(c.base, "actual", "state"))
	uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "state", "native"), c.claude)
	uninstallGuardSymlink(t, filepath.Join(c.base, "actual", "child"), filepath.Join(c.base, "alias"))
	return c
}

func TestUninstallGuardMidPathLinksSurvive(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spelling string
	}{
		{"midhop", "alias/../state/"},
		{"midhopplain", "alias/../state"},
		{"midhopdirect", "actual/state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := uninstallGuardMidHopCase(t)
			mid := filepath.Join(c.base, "actual", "state")
			t.Setenv("CCMORPH_STATE_DIR", c.base+"/"+tc.spelling)
			out := uninstallGuardRun(t)
			uninstallGuardRequireLeftOff(t, out, mid, "which native claude reads")
			if !paths.IsSymlink(mid) {
				t.Fatalf("mid-path link removed")
			}
			uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
		})
	}

	t.Run("relhop", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		c.base = uninstallGuardPhysical(t, c.base)
		c.home = filepath.Join(c.base, "home")
		c.claude = filepath.Join(c.home, ".claude")
		uninstallGuardMkdir(t, filepath.Join(c.base, "data"))
		native := filepath.Join(c.base, "data", "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatalf("rename claude: %v", err)
		}
		mid := filepath.Join(c.base, "mid")
		uninstallGuardSymlink(t, filepath.Join(c.base, "data"), mid)
		uninstallGuardSymlink(t, "../mid/native", c.claude)
		t.Setenv("CCMORPH_STATE_DIR", mid)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, mid, "which native claude reads")
		if !paths.IsSymlink(mid) {
			t.Fatalf("relative target mid link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("holdslink", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		c.base = uninstallGuardPhysical(t, c.base)
		c.home = filepath.Join(c.base, "home")
		c.claude = filepath.Join(c.home, ".claude")
		uninstallGuardMkdir(t, filepath.Join(c.base, "root"), filepath.Join(c.base, "data"))
		native := filepath.Join(c.base, "data", "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatalf("rename claude: %v", err)
		}
		root := filepath.Join(c.base, "root")
		uninstallGuardSymlink(t, filepath.Join(c.base, "data"), filepath.Join(root, "lnk"))
		uninstallGuardSymlink(t, filepath.Join(root, "lnk", "native"), c.claude)
		t.Setenv("CCMORPH_STATE_DIR", root)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, root, "which native claude reads")
		if !paths.IsSymlink(filepath.Join(root, "lnk")) {
			t.Fatalf("link inside root removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardUnboundedTrees(t *testing.T) {
	t.Run("plugins_linked_to_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatalf("remove plugins: %v", err)
		}
		uninstallGuardMkdir(t, filepath.Join(c.home, "marketplaces", "example"))
		writeInstallFile(t, filepath.Join(c.home, "marketplaces", "example", "plugin.json"), "{}\n", 0o644)
		uninstallGuardSymlink(t, "..", filepath.Join(c.claude, "plugins"))
		state := filepath.Join(c.home, "marketplaces")
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		physHome := uninstallGuardPhysical(t, c.home)
		uninstallGuardRequireLeftOff(t, out, state,
			filepath.Join(c.claude, "plugins")+" leads to "+physHome+", the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.home, "marketplaces", "example", "plugin.json"))
	})

	t.Run("plugins_linked_to_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatalf("remove plugins: %v", err)
		}
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		uninstallGuardSymlink(t, "/", filepath.Join(c.claude, "plugins"))
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.config,
			filepath.Join(c.claude, "plugins")+" leads to /, the home or a directory above it")
		if !paths.IsSymlink(filepath.Join(c.claude, "plugins")) {
			t.Fatalf("plugin link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("claude_linked_to_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		native := filepath.Join(c.base, "native")
		if err := os.Rename(c.claude, native); err != nil {
			t.Fatalf("rename claude: %v", err)
		}
		uninstallGuardSymlink(t, "/", c.claude)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.config,
			c.claude+" leads to /, the home or a directory above it")
		if !paths.IsSymlink(c.claude) {
			t.Fatalf("claude link removed")
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(native, "settings.json"))
	})

	t.Run("root_link_inside_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		sysroot := filepath.Join(c.claude, "sysroot")
		uninstallGuardSymlink(t, "/", sysroot)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, c.config,
			sysroot+" leads to /, the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("plugins_and_agents_linked_to_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatalf("remove plugins: %v", err)
		}
		uninstallGuardMkdir(t, filepath.Join(c.home, "marketplaces", "example"), filepath.Join(c.home, "agents"))
		writeInstallFile(t, filepath.Join(c.home, "marketplaces", "example", "plugin.json"), "{}\n", 0o644)
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, "..", filepath.Join(c.claude, "plugins"))
		uninstallGuardSymlink(t, "../agents", filepath.Join(c.claude, "agents"))
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.home, "agents", "example.md"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		physHome := uninstallGuardPhysical(t, c.home)
		uninstallGuardRequireLeftOff(t, out, state,
			"leads to "+physHome+", the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.home, "agents", "example.md"))
	})

	t.Run("claude_is_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.Rename(filepath.Join(c.claude, "settings.json"), filepath.Join(c.home, "settings.json")); err != nil {
			t.Fatalf("move settings: %v", err)
		}
		if err := os.Rename(filepath.Join(c.claude, "plugins"), filepath.Join(c.home, "plugins")); err != nil {
			t.Fatalf("move plugins: %v", err)
		}
		if err := os.Remove(c.claude); err != nil {
			t.Fatalf("remove claude dir: %v", err)
		}
		uninstallGuardSymlink(t, ".", c.claude)
		uninstallGuardMkdir(t, filepath.Join(c.home, "agents"))
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.home, "agents", "example.md"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		physHome := uninstallGuardPhysical(t, c.home)
		uninstallGuardRequireLeftOff(t, out, state,
			c.claude+" leads to "+physHome+", the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.home, "agents", "example.md"))
	})

	t.Run("link_in_claude_to_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
		up := filepath.Join(c.claude, "up")
		uninstallGuardSymlink(t, "..", up)
		out := uninstallGuardRun(t)
		physHome := uninstallGuardPhysical(t, c.home)
		uninstallGuardRequireLeftOff(t, out, c.config,
			up+" leads to "+physHome+", the home or a directory above it")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardSharedHistoryStores(t *testing.T) {
	t.Run("plain_keeps_all_operands", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"), filepath.Join(c.claude, "projects", "-x"))
		usage := filepath.Join(c.home, ".local", "state", "ccmorph", "usage")
		uninstallGuardMkdir(t, usage)
		history := filepath.Join(c.claude, "history.jsonl")
		projects := filepath.Join(c.claude, "projects")
		writeInstallFile(t, history, "x\n", 0o644)
		writeInstallFile(t, filepath.Join(projects, "-x", "s.jsonl"), "x\n", 0o644)
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(
			c.config, filepath.Join(c.home, ".local", "state", "ccmorph"), history, projects))
		uninstallRejectContains(t, out, "is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		for _, removed := range []string{c.config, filepath.Join(c.home, ".local", "state", "ccmorph"), history, projects} {
			if _, err := os.Lstat(removed); !os.IsNotExist(err) {
				t.Fatalf("%s still exists after printed rm: %v", removed, err)
			}
		}
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("projects_store_holding_plugins_stays_off_rm", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		projects := filepath.Join(c.claude, "projects")
		uninstallGuardMkdir(t, projects)
		if err := os.Rename(filepath.Join(c.claude, "plugins"), filepath.Join(projects, "plugins")); err != nil {
			t.Fatalf("move plugins: %v", err)
		}
		uninstallGuardSymlink(t, "projects/plugins", filepath.Join(c.claude, "plugins"))
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(c.config))
		uninstallRequireContains(t, out, projects+" is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		uninstallGuardRequireNativeKept(t, c,
			filepath.Join(projects, "plugins", "marketplaces", "example"),
			filepath.Join(c.claude, "settings.json"))
	})

	t.Run("projects_store_in_state_root_leaves_root_on_rm", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		target := filepath.Join(c.config, "profiles", "work", "projects")
		uninstallGuardMkdir(t, filepath.Join(target, "-x"))
		uninstallGuardSymlink(t, target, filepath.Join(c.claude, "projects"))
		out := uninstallGuardRun(t)
		line := uninstallGuardRmLine(out)
		if line == "" || !strings.Contains(line, c.config) {
			t.Fatalf("state root missing from rm line: %q\n%s", line, out)
		}
		uninstallRejectContains(t, out, "is left off the rm")
		uninstallGuardFollowRm(t, out, c.base)
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("agents_linked_into_projects_subdir", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.claude, "projects", "sub"))
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, "projects/sub", filepath.Join(c.claude, "agents"))
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.claude, "projects", "sub", "x.md"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, uninstallGuardWouldDelete(t, state))
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "x.md")); err != nil {
			t.Fatalf("agent claude reads through link missing: %v", err)
		}
	})

	t.Run("agents_linked_to_projects_store", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.claude, "projects"))
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, "projects", filepath.Join(c.claude, "agents"))
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.claude, "projects", "x.md"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, uninstallGuardWouldDelete(t, state))
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "x.md")); err != nil {
			t.Fatalf("agent through projects link missing: %v", err)
		}
	})

	t.Run("plugins_moved_into_projects_store", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		projects := filepath.Join(c.claude, "projects")
		vault := filepath.Join(c.base, "vault")
		uninstallGuardMkdir(t, projects, filepath.Join(vault, "cache", "x"))
		if err := os.Rename(filepath.Join(c.claude, "plugins"), filepath.Join(projects, "plugins")); err != nil {
			t.Fatalf("move plugins: %v", err)
		}
		uninstallGuardSymlink(t, "projects/plugins", filepath.Join(c.claude, "plugins"))
		uninstallGuardSymlink(t, filepath.Join(vault, "cache"), filepath.Join(projects, "plugins", "cache"))
		t.Setenv("CCMORPH_STATE_DIR", vault)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, vault, uninstallGuardWouldDelete(t, vault))
		if _, err := os.Stat(filepath.Join(c.claude, "plugins", "cache", "x")); err != nil {
			t.Fatalf("plugin cache through store link missing: %v", err)
		}
	})
}

func TestUninstallGuardLinksOutsideClaude(t *testing.T) {
	t.Run("inner_links_do_not_drop_state_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"), filepath.Join(c.claude, "debug"))
		debug := filepath.Join(c.claude, "debug")
		writeInstallFile(t, filepath.Join(debug, "1.txt"), "x\n", 0o644)
		uninstallGuardSymlink(t, "1.txt", filepath.Join(debug, "latest"))
		uninstallGuardSymlink(t, "loop", filepath.Join(debug, "loop"))
		uninstallGuardSymlink(t, filepath.Join(c.base, "nowhere"), filepath.Join(debug, "dangling"))
		out := uninstallGuardRun(t)
		uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(c.config))
		uninstallRejectContains(t, out, "is left off the rm")
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("nested_link_below_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.claude, "debug", "sub"))
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.claude, "debug", "sub", "link"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, uninstallGuardWouldDelete(t, state))
	})

	t.Run("settings_linked_to_dotfiles", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		dots := filepath.Join(c.base, "dots")
		uninstallGuardMkdir(t, filepath.Join(dots, "claude"))
		moved := filepath.Join(dots, "claude", "settings.json")
		if err := os.Rename(filepath.Join(c.claude, "settings.json"), moved); err != nil {
			t.Fatalf("move settings: %v", err)
		}
		uninstallGuardSymlink(t, moved, filepath.Join(c.claude, "settings.json"))
		t.Setenv("CCMORPH_STATE_DIR", dots)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, dots, "which native claude reads")
	})

	t.Run("linked_agents_dir_under_state_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		extAgents := filepath.Join(c.base, "ext", "agents")
		uninstallGuardMkdir(t, filepath.Join(extAgents, "ccmorph"))
		writeInstallFile(t, filepath.Join(extAgents, "a.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, extAgents, filepath.Join(c.claude, "agents"))
		state := filepath.Join(extAgents, "ccmorph")
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "a.md")); err != nil {
			t.Fatalf("linked agents dir missing: %v", err)
		}
	})

	t.Run("deeplink_from_moved_plugin_store", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		pl := filepath.Join(c.base, "pl")
		vault := filepath.Join(c.base, "vault")
		uninstallGuardMkdir(t, filepath.Join(vault, "cache", "x"))
		if err := os.Rename(filepath.Join(c.claude, "plugins"), pl); err != nil {
			t.Fatalf("move plugins: %v", err)
		}
		uninstallGuardSymlink(t, pl, filepath.Join(c.claude, "plugins"))
		uninstallGuardSymlink(t, filepath.Join(vault, "cache"), filepath.Join(pl, "cache"))
		t.Setenv("CCMORPH_STATE_DIR", vault)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, vault, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.claude, "plugins", "cache", "x")); err != nil {
			t.Fatalf("plugin cache through deep link missing: %v", err)
		}
	})

	t.Run("two_links_away_from_claude", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		extAgents := filepath.Join(c.base, "ext", "agents")
		vault := filepath.Join(c.base, "vault")
		uninstallGuardMkdir(t, extAgents, filepath.Join(vault, "sub"))
		writeInstallFile(t, filepath.Join(vault, "sub", "x.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, extAgents, filepath.Join(c.claude, "agents"))
		uninstallGuardSymlink(t, filepath.Join(vault, "sub"), filepath.Join(extAgents, "sub"))
		t.Setenv("CCMORPH_STATE_DIR", vault)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, vault, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "sub", "x.md")); err != nil {
			t.Fatalf("file two links away missing: %v", err)
		}
	})

	t.Run("agents_linked_into_home", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		uninstallGuardMkdir(t, filepath.Join(c.home, "agents"))
		state := filepath.Join(c.base, "state")
		uninstallGuardMkdir(t, state)
		writeInstallFile(t, filepath.Join(state, "agent.md"), "x\n", 0o644)
		uninstallGuardSymlink(t, "../agents", filepath.Join(c.claude, "agents"))
		uninstallGuardSymlink(t, filepath.Join(state, "agent.md"), filepath.Join(c.home, "agents", "example.md"))
		t.Setenv("CCMORPH_STATE_DIR", state)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, state, uninstallGuardWouldDelete(t, state))
		if _, err := os.Stat(filepath.Join(c.claude, "agents", "example.md")); err != nil {
			t.Fatalf("agent linked through ~/agents missing: %v", err)
		}
	})

	t.Run("claude_json_linked_to_dotfiles", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		dots := filepath.Join(c.base, "dots")
		uninstallGuardMkdir(t, dots)
		writeInstallFile(t, filepath.Join(dots, "claude.json"), "{}\n", 0o644)
		uninstallGuardSymlink(t, filepath.Join(dots, "claude.json"), filepath.Join(c.home, ".claude.json"))
		t.Setenv("CCMORPH_STATE_DIR", dots)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, dots, "which native claude reads")
		if _, err := os.Stat(filepath.Join(c.home, ".claude.json")); err != nil {
			t.Fatalf("~/.claude.json missing: %v", err)
		}
	})

	t.Run("claude_json_root", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		claudeJSON := filepath.Join(c.home, ".claude.json")
		writeInstallFile(t, claudeJSON, "{}\n", 0o644)
		t.Setenv("CCMORPH_STATE_DIR", claudeJSON)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, claudeJSON, uninstallGuardWouldDelete(t, claudeJSON))
		if _, err := os.Stat(claudeJSON); err != nil {
			t.Fatalf("~/.claude.json missing: %v", err)
		}
	})
}

func TestUninstallGuardFileIdentityAndStaleNotes(t *testing.T) {
	t.Run("hardlink_identity_matches_claude_json", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		claudeJSON := filepath.Join(c.home, ".claude.json")
		writeInstallFile(t, claudeJSON, "{}\n", 0o644)
		alias := filepath.Join(c.base, "claude-alias")
		if err := os.Link(claudeJSON, alias); err != nil {
			t.Fatalf("hardlink claude.json: %v", err)
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, alias, uninstallGuardWouldDelete(t, alias))
		if _, err := os.Stat(claudeJSON); err != nil {
			t.Fatalf("~/.claude.json missing: %v", err)
		}
	})

	t.Run("same_entry_case_fold_and_identity", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if !uninstallSameEntry(filepath.Join(c.claude, "PROJECTS"), filepath.Join(c.claude, "projects")) {
			t.Fatalf("case-folded names in one directory did not match by identity")
		}
		a := filepath.Join(c.base, "one")
		b := filepath.Join(c.base, "two")
		writeInstallFile(t, a, "x\n", 0o644)
		if err := os.Link(a, b); err != nil {
			t.Fatalf("hardlink: %v", err)
		}
		if !uninstallSameEntry(a, b) {
			t.Fatalf("hardlinked files did not match by identity")
		}
		linkA := filepath.Join(c.base, "link-a")
		linkB := filepath.Join(c.base, "link-b")
		uninstallGuardSymlink(t, a, linkA)
		uninstallGuardSymlink(t, a, linkB)
		if uninstallSameEntry(linkA, linkB) {
			t.Fatalf("two differently named symlinks matched as one entry")
		}
	})

	t.Run("withdraws_stale_link_note_on_refusal", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		agents := filepath.Join(c.claude, "agents")
		uninstallGuardMkdir(t, agents)
		stale := agents + " is a symlink to /somewhere and stays: it is yours to remove."
		plan := &uninstallPlan{
			Home:       c.home,
			ClaudeRoot: c.claude,
			Rm:         []string{agents},
			Links:      []string{stale, "unrelated note"},
		}
		guardUninstallPlan(plan)
		if len(plan.Rm) != 0 {
			t.Fatalf("unsafe operand stayed on rm: %v", plan.Rm)
		}
		joined := strings.Join(plan.Links, "\n")
		if strings.Contains(joined, stale) {
			t.Fatalf("stale link note not withdrawn:\n%s", joined)
		}
		if !strings.Contains(joined, "unrelated note") {
			t.Fatalf("unrelated note dropped:\n%s", joined)
		}
		if !strings.Contains(joined, agents+" is left off the rm: rm -rf on it "+uninstallGuardWouldDelete(t, agents)) {
			t.Fatalf("refusal line missing:\n%s", joined)
		}
	})

	t.Run("withdraws_stale_link_note_when_unbounded", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		if err := os.RemoveAll(filepath.Join(c.claude, "plugins")); err != nil {
			t.Fatalf("remove plugins: %v", err)
		}
		uninstallGuardSymlink(t, "..", filepath.Join(c.claude, "plugins"))
		state := filepath.Join(c.home, "marketplaces")
		uninstallGuardMkdir(t, state)
		stale := state + " is a symlink to /somewhere and stays: it is yours to remove."
		plan := &uninstallPlan{
			Home:       c.home,
			ClaudeRoot: c.claude,
			Rm:         []string{state},
			Links:      []string{stale, "unrelated note"},
		}
		guardUninstallPlan(plan)
		if len(plan.Rm) != 0 {
			t.Fatalf("operand stayed on rm: %v", plan.Rm)
		}
		joined := strings.Join(plan.Links, "\n")
		if strings.Contains(joined, stale) {
			t.Fatalf("stale link note not withdrawn:\n%s", joined)
		}
		if !strings.Contains(joined, "unrelated note") {
			t.Fatalf("unrelated note dropped:\n%s", joined)
		}
		if !strings.Contains(joined, state+" is left off the rm: ") {
			t.Fatalf("unbounded refusal missing:\n%s", joined)
		}
	})
}

func TestUninstallGuardFilesystemAliasSpellings(t *testing.T) {
	sameDir := func(t *testing.T, a, b string) bool {
		t.Helper()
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

	t.Run("casefold_root_alias", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		alias := filepath.Join(c.home, ".CLAUDE")
		if alias == c.claude || !sameDir(t, alias, c.claude) {
			t.Skip("filesystem is case-sensitive")
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, alias, uninstallGuardWouldDelete(t, alias))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})

	t.Run("firmlink_root_alias", func(t *testing.T) {
		c := newUninstallGuardCase(t)
		alias := "/System/Volumes/Data" + uninstallGuardPhysical(t, c.claude)
		if !sameDir(t, alias, c.claude) {
			t.Skip("firmlink spelling unavailable on this host")
		}
		t.Setenv("CCMORPH_STATE_DIR", alias)
		out := uninstallGuardRun(t)
		uninstallGuardRequireLeftOff(t, out, alias, uninstallGuardWouldDelete(t, alias))
		uninstallGuardRequireNativeKept(t, c, filepath.Join(c.claude, "settings.json"))
	})
}

func TestUninstallGuardLargeTree(t *testing.T) {
	c := newUninstallGuardCase(t)
	uninstallGuardMkdir(t, filepath.Join(c.config, "profiles", "work"))
	debug := filepath.Join(c.claude, "debug")
	ext := filepath.Join(c.base, "ext")
	for d := 1; d <= 20; d++ {
		dir := filepath.Join(debug, fmt.Sprintf("d%d", d))
		uninstallGuardMkdir(t, dir)
		for f := 1; f <= 100; f++ {
			writeInstallFile(t, filepath.Join(dir, fmt.Sprintf("f%d", f)), "", 0o644)
		}
	}
	for i := 1; i <= 10; i++ {
		dir := filepath.Join(ext, fmt.Sprintf("t%d", i))
		uninstallGuardMkdir(t, dir)
		for f := 1; f <= 20; f++ {
			writeInstallFile(t, filepath.Join(dir, fmt.Sprintf("g%d", f)), "", 0o644)
		}
	}
	for i := 1; i <= 90; i++ {
		dir := filepath.Join(debug, fmt.Sprintf("d%d", i%20+1))
		uninstallGuardSymlink(t, "f1", filepath.Join(dir, fmt.Sprintf("l%d", i)))
	}
	for i := 1; i <= 10; i++ {
		uninstallGuardSymlink(t, filepath.Join(ext, fmt.Sprintf("t%d", i)), filepath.Join(debug, fmt.Sprintf("x%d", i)))
	}

	start := time.Now()
	out := uninstallGuardRun(t)
	if elapsed := time.Since(start); elapsed > 60*time.Second {
		t.Fatalf("large ~/.claude report took %s (want under 60s)", elapsed)
	}
	uninstallRequireLine(t, out, "  rm -rf "+uninstallQuotedOperands(c.config))
	uninstallRejectContains(t, out, "is left off the rm")
	uninstallGuardFollowRm(t, out, c.base)
	uninstallGuardRequireNativeKept(t, c,
		filepath.Join(c.claude, "settings.json"),
		filepath.Join(debug, "d20", "f100"),
		filepath.Join(c.claude, "plugins", "marketplaces", "example"))
}
