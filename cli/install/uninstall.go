package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

type uninstallPlanFilter func(*uninstallPlan)

type uninstallContext struct {
	opts                                           installArgs
	home, homeResolved, claudeRoot, claudeResolved string
	nativeClaudeResolved                           string
	pluginsResolved, configRoot, configResolved    string
	binRoot, stateRoot, stateResolved, usageRoot   string
	redirected                                     bool
}

type uninstallPlan struct {
	Home, ClaudeRoot, ConfigRoot    string
	Redirected, UsingCcmorphHome    bool
	Profiles, PriorProfiles         int
	ProfileConfs, PriorProfileConfs []string
	Named, CodeDir, StateNamed      string
	HasState                        bool
	Rm                              []string
	preserve                        uninstallPreservation
}

type uninstallPreservation struct {
	Links, Unread, UnreadConfs, History, CredentialRefs []string
}

func runUninstall(opts installArgs, stdout, stderr io.Writer, guard uninstallPlanFilter) int {
	ctx, err := resolveUninstallContext(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if failed := uninstallRepairPlugins(ctx); failed != "" {
		fmt.Fprintf(stderr, "ccmorph uninstall: could not repair plugin index under %s; nothing was removed. Fix permissions or the index file and retry.\n", failed)
		return 1
	}
	for _, name := range []string{"ccmorph", ".ccmorph-libdir"} {
		if err := installRemoveFile(installJoin(ctx.binRoot, name)); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "Removed %s.\n", installJoin(ctx.binRoot, "ccmorph"))
	plan := discoverUninstall(ctx)
	if guard != nil {
		guard(plan)
	}
	renderUninstallReport(stdout, plan)
	return 0
}

func resolveUninstallContext(opts installArgs) (*uninstallContext, error) {
	configRoot := installConfigRoot()
	if configRoot == "" {
		return nil, fmt.Errorf("ccmorph install: cannot resolve the config directory: XDG_CONFIG_HOME and HOME are unset")
	}
	binRoot := installBinRoot()
	if binRoot == "" {
		return nil, fmt.Errorf("ccmorph install: cannot resolve the bin directory: HOME is unset")
	}
	if !paths.IsDir(installJoin(configRoot, "libexec")) {
		if resolved := uninstallConfigFallback(binRoot); resolved != "" {
			configRoot = resolved
		}
	}
	home := paths.Home()
	homeResolved := uninstallPhysicalAbs(home)
	claudeRoot := paths.ClaudeHomeSpelling()
	stateRoot := paths.ProfileRootSpelling()
	configResolved := uninstallPhysicalAbs(configRoot)
	stateResolved := uninstallPhysicalAbs(stateRoot)
	claudeResolved := uninstallPhysicalAbs(claudeRoot)
	nativeClaudeResolved := claudeResolved
	if native := paths.ClaudeHomeFor(home); native != claudeRoot {
		nativeClaudeResolved = uninstallPhysicalAbs(native)
	}
	ctx := &uninstallContext{
		opts: opts, home: home, homeResolved: homeResolved, claudeRoot: claudeRoot,
		claudeResolved:       claudeResolved,
		nativeClaudeResolved: nativeClaudeResolved,
		pluginsResolved:      uninstallPhysicalAbs(installJoin(claudeRoot, "plugins")),
		configRoot:           configRoot, configResolved: configResolved, binRoot: binRoot,
		stateRoot: stateRoot, stateResolved: stateResolved, usageRoot: paths.StateDirSpelling(),
	}
	ctx.redirected = !ctx.hostConfigOutsideSandbox() && stateResolved != configResolved
	return ctx, nil
}

// uninstallConfigFallback finds the install root through the command symlink or
// the legacy .ccmorph-libdir record when the environment names no libexec.
func uninstallConfigFallback(binRoot string) string {
	if command := installJoin(binRoot, "ccmorph"); paths.IsSymlink(command) {
		target, err := os.Readlink(command)
		if err == nil && strings.HasPrefix(target, "/") {
			for _, suffix := range []string{"/libexec/ccmorph-core", "/bin/ccmorph"} {
				if len(target) > len(suffix) && strings.HasSuffix(target, suffix) {
					candidate := installPathDir(installPathDir(target))
					if paths.IsDir(installJoin(candidate, "libexec")) {
						return candidate
					}
				}
			}
		}
	}
	data, err := paths.ReadRegularFile(installJoin(binRoot, ".ccmorph-libdir"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	line = strings.Trim(line, " \t")
	if !strings.HasPrefix(line, "/") {
		return ""
	}
	candidate := installPathDir(line)
	if !paths.IsDir(installJoin(candidate, "libexec")) {
		return ""
	}
	return candidate
}

func (ctx *uninstallContext) hostConfigOutsideSandbox() bool {
	box := paths.CcmorphHomeSpelling()
	if box == "" {
		return false
	}
	boxResolved := uninstallPhysicalAbs(box)
	return ctx.configResolved != boxResolved && !strings.HasPrefix(ctx.configResolved, boxResolved+"/")
}

func (ctx *uninstallContext) claudeAliasesNative() bool {
	return paths.CcmorphHomeSpelling() != "" &&
		(ctx.claudeResolved == ctx.nativeClaudeResolved || paths.SameFile(ctx.claudeResolved, ctx.nativeClaudeResolved))
}

func (ctx *uninstallContext) usingCcmorphHomeClaude() bool {
	return paths.CcmorphHomeSpelling() != "" &&
		ctx.claudeResolved != ctx.nativeClaudeResolved && !paths.SameFile(ctx.claudeResolved, ctx.nativeClaudeResolved)
}

func uninstallRepairPlugins(ctx *uninstallContext) string {
	claudeHomes := []string{paths.AnchorPath(ctx.claudeRoot)}
	if native := paths.AnchorPath(paths.ClaudeHomeFor(ctx.home)); native != claudeHomes[0] {
		claudeHomes = append(claudeHomes, native)
	}
	roots := []string{ctx.stateRoot, paths.AnchorPath(ctx.stateRoot), ctx.stateResolved}
	if !ctx.hostConfigOutsideSandbox() || ctx.configResolved == ctx.stateResolved {
		roots = append(roots, ctx.configRoot, paths.AnchorPath(ctx.configRoot), ctx.configResolved)
	}
	seen := map[string]bool{}
	for _, root := range roots {
		home := installJoin(root, "profiles")
		if seen[home] {
			continue
		}
		seen[home] = true
		for _, claudeHome := range claudeHomes {
			if !store.NormalizePluginIndexIn(claudeHome, home) {
				return installJoin(claudeHome, "plugins")
			}
		}
	}
	return ""
}

func discoverUninstall(ctx *uninstallContext) *uninstallPlan {
	planConfigRoot := ctx.configRoot
	if ctx.hostConfigOutsideSandbox() {
		planConfigRoot = ctx.stateRoot
	}
	plan := &uninstallPlan{
		Home: ctx.home, ClaudeRoot: ctx.claudeRoot, ConfigRoot: planConfigRoot,
		Redirected: ctx.redirected, UsingCcmorphHome: ctx.usingCcmorphHomeClaude(),
	}
	var stateReadable bool
	plan.ProfileConfs, stateReadable = uninstallConfFiles(ctx.stateRoot)
	plan.Profiles = len(plan.ProfileConfs)
	priorReadable := true
	if ctx.redirected {
		plan.PriorProfileConfs, priorReadable = uninstallConfFiles(ctx.configRoot)
		plan.PriorProfiles = len(plan.PriorProfileConfs)
	}
	collector := &uninstallCollector{ctx: ctx}
	discoverUninstallRoots(ctx, collector, plan, stateReadable, priorReadable)
	plan.StateNamed = ctx.usageRoot
	plan.HasState = paths.IsDir(ctx.usageRoot) || paths.IsSymlink(ctx.usageRoot)
	if plan.HasState {
		plan.StateNamed = collector.unlinked(ctx.usageRoot)
		plan.Rm = append(plan.Rm, plan.StateNamed)
	}
	if !ctx.claudeAliasesNative() {
		for _, name := range []string{"history.jsonl", "projects", "paste-cache"} {
			store := installJoin(ctx.claudeRoot, name)
			if !paths.Exists(store) && !paths.IsSymlink(store) {
				continue
			}
			named := collector.historyNamed(name, store)
			plan.preserve.History = append(plan.preserve.History, named)
			plan.Rm = append(plan.Rm, named)
		}
	}
	plan.preserve.Links, plan.preserve.Unread = collector.links, collector.unread
	if installOSIsDarwin(ctx.opts.osName) {
		plan.preserve.CredentialRefs, plan.preserve.UnreadConfs = uninstallKeychainRefs(plan)
	}
	return plan
}

func discoverUninstallRoots(ctx *uninstallContext, collector *uninstallCollector, plan *uninstallPlan, stateReadable, priorReadable bool) {
	if ctx.hostConfigOutsideSandbox() {
		plan.Named = collector.unlinked(ctx.stateRoot)
		plan.CodeDir = plan.Named
	} else if !ctx.redirected {
		plan.CodeDir = collector.unlinked(ctx.configRoot)
		plan.Named = plan.CodeDir
	} else {
		plan.Named = collector.unlinked(ctx.stateRoot)
		plan.CodeDir = collector.unlinked(ctx.configRoot)
	}
	if !stateReadable && !slices.Contains(collector.unread, plan.Named) {
		collector.unread = append(collector.unread, plan.Named)
	}
	if !priorReadable && !slices.Contains(collector.unread, plan.CodeDir) {
		collector.unread = append(collector.unread, plan.CodeDir)
	}
	plan.Rm = []string{plan.Named}
	if ctx.redirected && paths.IsDir(ctx.configRoot) {
		plan.Rm = append(plan.Rm, plan.CodeDir)
	}
}

func uninstallConfFiles(root string) ([]string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, errors.Is(err, os.ErrNotExist)
	}
	var confs []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
			continue
		}
		path := installJoin(root, name)
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, false
		}
		confs = append(confs, path)
	}
	return confs, true
}

func uninstallKeychainRefs(plan *uninstallPlan) ([]string, []string) {
	var refs, unread []string
	groups := [][]string{plan.ProfileConfs}
	if plan.Redirected {
		groups = append(groups, plan.PriorProfileConfs)
	}
	for _, files := range groups {
		for _, file := range files {
			data, err := paths.ReadRegularFile(file)
			if err != nil {
				unread = append(unread, file)
				continue
			}
			var fileRefs []string
			parseErr := profile.ParseConf(strings.TrimSuffix(filepath.Base(file), ".conf"), string(data), func(k, v string) error {
				if k == "api_key" || k == "token" {
					if account, ok := profile.CutKeychainRef(v); ok {
						fileRefs = append(fileRefs, account)
					}
				}
				return nil
			})
			if parseErr != nil {
				unread = append(unread, file)
				continue
			}
			refs = append(refs, fileRefs...)
		}
	}
	return refs, unread
}

type uninstallCollector struct {
	ctx    *uninstallContext
	links  []string
	unread []string
}

func (c *uninstallCollector) note(entry, target, rest string) {
	c.links = append(c.links, entry+" is a symlink to "+target+rest)
}

func (ctx *uninstallContext) overlapsClaude(path string) bool {
	return uninstallInLayer(path, ctx.claudeResolved) || uninstallInLayer(path, ctx.nativeClaudeResolved)
}

func (c *uninstallCollector) unlinked(spelling string) string {
	entry, label := uninstallLeaf(spelling)
	if !paths.IsSymlink(entry) {
		return label
	}
	if paths.Exists(entry) {
		target := uninstallAbs(entry)
		if c.ctx.overlapsClaude(target) {
			c.note(entry, target, ", which sits inside ~/.claude or contains it: naming it would remove native claude's own files, so the rm removes only the link; "+target+" stays: it is yours to resolve.")
			return entry
		}
		c.note(entry, target, " and stays: it is yours to remove.")
		return target
	}
	first, reach := uninstallReach(entry)
	if reach == "ok" {
		reach = ""
	}
	switch reach {
	case "ENOENT", "ENOTDIR", "ELOOP":
		if first == "" {
			first = "an unreadable target"
		}
		c.note(entry, first, ", which does not exist now: nothing there is counted above, and the rm removes only the link.")
		return entry
	}
	source := first
	if source == "" {
		source = entry
	}
	if first == "" {
		first = "an unreadable target"
	}
	if reach == "" {
		reach = "unknown error"
	}
	targetPath := uninstallLexicalAbs(source)
	if c.ctx.overlapsClaude(targetPath) {
		c.unread = append(c.unread, entry)
		c.note(entry, first, ", which could not be reached ("+reach+") and may be or contain ~/.claude: nothing in it is named, and the rm removes only the link; it is yours to resolve.")
		return entry
	}
	c.unread = append(c.unread, targetPath)
	c.note(entry, first, ", which could not be reached ("+reach+"): nothing in it could be read or counted above, and the rm names it unread; the link stays: it is yours to remove.")
	return targetPath
}

func (c *uninstallCollector) historyNamed(name, store string) string {
	if !paths.IsSymlink(store) {
		return store
	}
	if paths.Exists(store) {
		target := uninstallAbs(store)
		if uninstallHistoryOK(target, name, c.ctx) {
			c.note(store, target, " and stays: it is yours to remove.")
			return target
		}
		c.note(store, target, ", which this report cannot vouch for as session history: the rm removes only the link; "+target+" stays: it is yours to check.")
		return store
	}
	raw, err := os.Readlink(store)
	if err != nil || raw == "" {
		raw = "an unreadable target"
	}
	c.note(store, raw, ", which could not be followed (it does not exist now, or could not be read): nothing there is counted, and the rm removes only the link.")
	return store
}

func uninstallHistoryOK(target, name string, ctx *uninstallContext) bool {
	if ctx.claudeAliasesNative() || target == "/" || installPathBase(target) != name {
		return false
	}
	if name == "history.jsonl" {
		if !paths.IsFile(target) {
			return false
		}
	} else if !paths.IsDir(target) {
		return false
	}
	if strings.HasPrefix(target, ctx.claudeResolved+"/") || strings.HasPrefix(target, ctx.nativeClaudeResolved+"/") {
		return false
	}
	for _, protected := range []string{ctx.homeResolved, ctx.claudeResolved, ctx.nativeClaudeResolved, ctx.pluginsResolved} {
		if target == protected || strings.HasPrefix(protected, target+"/") {
			return false
		}
	}
	return true
}

func uninstallInLayer(target, claude string) bool {
	for _, candidate := range []string{target, uninstallAbs(target)} {
		if candidate == "/" || candidate == claude || strings.HasPrefix(candidate, claude+"/") || strings.HasPrefix(claude, candidate+"/") {
			return true
		}
	}
	return false
}

// uninstallLeaf returns the physical entry the spelling names without following
// its last component (so a leaf link is found as a link), and the label the
// report and rm keep for it.
func uninstallLeaf(spelling string) (string, string) {
	label := spelling
	for strings.HasSuffix(label, "/.") {
		label = strings.TrimSuffix(label, "/.")
	}
	s := strings.TrimSuffix(spelling, "/")
	for strings.HasSuffix(s, "/.") {
		s = strings.TrimSuffix(strings.TrimSuffix(s, "/."), "/")
	}
	if s == "" || s == "/" {
		return "/", label
	}
	if installPathBase(s) == ".." {
		return uninstallPhysicalAbs(s), label
	}
	head := installPathDir(s)
	if slices.Contains(strings.Split(head, "/"), "..") {
		head = uninstallPhysicalAbs(head)
	} else {
		head = uninstallLexicalAbs(head)
	}
	return uninstallChild(head, installPathBase(s)), label
}

func uninstallAbs(path string) string {
	return uninstallPhysicalAbs(uninstallLexicalAbs(path))
}

func uninstallLexicalAbs(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

func uninstallChild(dir, base string) string {
	if dir == "/" {
		return "/" + base
	}
	return dir + "/" + base
}

func uninstallPhysicalAbs(path string) string {
	base := "/"
	if !strings.HasPrefix(path, "/") {
		if cwd, err := os.Getwd(); err == nil && cwd != "" {
			base = cwd
		}
	}
	return uninstallWalk(base, path, nil)
}

// uninstallWalk resolves path's components physically, recording each visited
// entry through visit when set. Symlinks resolve from their own directory; at
// most 40 links are followed (the kernel's limit).
func uninstallWalk(base, path string, visit func(string)) string {
	cur := base
	if strings.HasPrefix(path, "/") {
		cur = "/"
	}
	rest, hops := path, 0
	for rest != "" {
		component := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			component, rest = rest[:i], rest[i+1:]
		} else {
			rest = ""
		}
		switch component {
		case "", ".":
		case "..":
			cur = installPathDir(cur)
		default:
			next := uninstallChild(cur, component)
			if visit != nil {
				visit(next)
			}
			if !paths.IsSymlink(next) {
				cur = next
				continue
			}
			hops++
			target, err := os.Readlink(next)
			if hops > 40 || err != nil || target == "" {
				if visit != nil {
					return cur
				}
				cur = next
				continue
			}
			if strings.HasPrefix(target, "/") {
				cur = "/"
			}
			if rest == "" {
				rest = target
			} else {
				rest = target + "/" + rest
			}
		}
	}
	return cur
}

func uninstallReach(link string) (string, string) {
	first := ""
	if target, err := os.Readlink(link); err == nil && target != "" {
		first = target
		if !strings.HasPrefix(target, "/") {
			first = installPathDir(link) + "/" + target
		}
	}
	_, err := os.Stat(link)
	switch {
	case err == nil:
		return first, "ok"
	case errors.Is(err, syscall.ELOOP):
		return first, "ELOOP"
	case errors.Is(err, syscall.ENOTDIR):
		return first, "ENOTDIR"
	case errors.Is(err, syscall.EACCES):
		return first, "EACCES"
	case errors.Is(err, syscall.ENOENT):
		return first, "ENOENT"
	}
	return first, ""
}

func renderUninstallReport(w io.Writer, plan *uninstallPlan) {
	rootLabel := fmt.Sprintf("%d profiles, their credentials and session history", plan.Profiles)
	if !plan.Redirected && paths.IsDir(installJoin(plan.ConfigRoot, "libexec")) {
		rootLabel += ", and ccmorph's own program files: bin, libexec, share, install.sh"
	}
	if slices.Contains(plan.preserve.Unread, plan.Named) {
		rootLabel = "not read, so its profiles, credentials and session history are not counted"
	}
	fmt.Fprintln(w, "Kept, because they are yours:")
	fmt.Fprintf(w, "  %s  (%s)\n", plan.Named, rootLabel)
	if paths.IsDir(plan.ConfigRoot) && plan.Redirected {
		codeLabel := "the installed code"
		if slices.Contains(plan.preserve.Unread, plan.CodeDir) {
			codeLabel = "the installed code (directory not read, so prior profiles and keychain items are not counted)"
		} else if plan.PriorProfiles > 0 {
			codeLabel = fmt.Sprintf("the installed code, and %d profile(s), their credentials and session history, from before the state root was redirected", plan.PriorProfiles)
		}
		fmt.Fprintf(w, "  %s  (%s)\n", plan.CodeDir, codeLabel)
	}
	if len(plan.preserve.History) > 0 {
		fmt.Fprintf(w, "  %s  (shared session history, shared with claude)\n", strings.Join(plan.preserve.History, ", "))
	}
	if plan.HasState {
		fmt.Fprintf(w, "  %s  (usage receipts)\n", plan.StateNamed)
	}
	if len(plan.preserve.CredentialRefs) > 0 {
		fmt.Fprintf(w, "  macOS keychains  (%d ccmorph item(s))\n", len(plan.preserve.CredentialRefs))
	}
	for _, conf := range plan.preserve.UnreadConfs {
		fmt.Fprintf(w, "  %s  (not read — check for macOS keychain items manually)\n", conf)
	}
	renderUninstallRemoval(w, plan)
	for _, note := range plan.preserve.Links {
		fmt.Fprintln(w, note)
	}
	if plan.UsingCcmorphHome {
		native := paths.ClaudeHomeFor(plan.Home)
		fmt.Fprintf(w, "Plugins installed from a profile live in %s (under CCMORPH_HOME; native claude reads %s).\n", installJoin(plan.ClaudeRoot, "plugins"), installJoin(native, "plugins"))
	} else {
		fmt.Fprintf(w, "Plugins installed from a profile live in %s and keep working in claude.\n", installJoin(plan.ClaudeRoot, "plugins"))
	}
	fmt.Fprintln(w, "Open a new shell to finish.")
}

func renderUninstallRemoval(w io.Writer, plan *uninstallPlan) {
	if len(plan.Rm) > 0 || len(plan.preserve.CredentialRefs) > 0 {
		fmt.Fprintln(w, "To remove those too:")
	}
	if len(plan.Rm) > 0 {
		quoted := make([]string, len(plan.Rm))
		for i, operand := range plan.Rm {
			quoted[i] = paths.ShellQuotePath(operand)
		}
		fmt.Fprintf(w, "  rm -rf %s\n", strings.Join(quoted, " "))
	}
	loginKeychain := ""
	if uninstallHasLoginRef(plan.preserve.CredentialRefs) {
		loginKeychain = uninstallLoginKeychain()
	}
	for _, ref := range plan.preserve.CredentialRefs {
		switch {
		case !profile.IsLoginKeychainAccount(ref):
			fmt.Fprintf(w, "  security delete-generic-password -s ccmorph -a %s\n", paths.ShellQuotePath(ref))
		case loginKeychain != "":
			fmt.Fprintf(w, "  security delete-generic-password -s ccmorph -a %s %s\n", paths.ShellQuotePath(ref), paths.ShellQuotePath(loginKeychain))
		default:
			fmt.Fprintf(w, "  In Keychain Access, remove service ccmorph, account %s, from the login keychain.\n", ref)
		}
	}
}

func uninstallHasLoginRef(refs []string) bool {
	return slices.ContainsFunc(refs, profile.IsLoginKeychainAccount)
}

func uninstallLoginKeychain() string {
	ctx, cancel := context.WithTimeout(context.Background(), profile.KeychainTimeout)
	defer cancel()
	out, err := proc.RunOutput(ctx, "security", "login-keychain")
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
