package cli

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// uninstallPlanFilter is the seam for the native-layer safety guard ported in
// SLIM-11: it may filter or rewrite candidates before the report is rendered.
type uninstallPlanFilter func(*uninstallPlan)

type uninstallContext struct {
	opts            installArgs
	home            string
	homeResolved    string
	claudeRoot      string
	claudeResolved  string
	pluginsResolved string
	configRoot      string
	configResolved  string
	binRoot         string
	stateRoot       string
	stateResolved   string
	usageRoot       string
	redirected      bool
}

type uninstallPlan struct {
	Home               string
	ClaudeRoot         string
	ConfigRoot         string
	ConfigRootResolved string
	BinRoot            string
	StateRoot          string
	StateRootResolved  string
	UsageRoot          string
	OSName             string
	Redirected         bool
	Profiles           int
	ProfileConfs       []string
	PriorProfiles      int
	PriorProfileConfs  []string
	Named              string
	CodeDir            string
	Rm                 []string
	Links              []string
	Unread             []string
	History            []string
	HasState           bool
	StateNamed         string
	CredentialRefs     []string
}

func runUninstall(opts installArgs, stdout, stderr io.Writer, guard uninstallPlanFilter) int {
	ctx, err := resolveUninstallContext(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	uninstallRepairPlugins(ctx)
	if err := installRemoveFile(installJoin(ctx.binRoot, "ccmorph")); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := installRemoveFile(installJoin(ctx.binRoot, ".ccmorph-libdir")); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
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
	configRoot := InstallConfigRoot()
	if configRoot == "" {
		return nil, fmt.Errorf("ccmorph install: cannot resolve the config directory: XDG_CONFIG_HOME and HOME are unset")
	}
	binRoot := InstallBinRoot()
	if binRoot == "" {
		return nil, fmt.Errorf("ccmorph install: cannot resolve the bin directory: HOME is unset")
	}
	if !paths.IsDir(installJoin(configRoot, "libexec")) {
		if resolved, ok := uninstallConfigFromCommand(binRoot); ok {
			configRoot = resolved
		}
	}
	if !paths.IsDir(installJoin(configRoot, "libexec")) {
		if resolved, ok := uninstallConfigFromRecord(binRoot); ok {
			configRoot = resolved
		}
	}

	home := paths.Home()
	homeResolved := uninstallPhysicalAbs(home)
	claudeRoot := installJoin(home, ".claude")
	claudeResolved := uninstallPhysicalAbs(installJoin(homeResolved, ".claude"))
	pluginsResolved := uninstallPhysicalAbs(installJoin(claudeRoot, "plugins"))
	stateRoot := paths.ProfileRootSpelling()
	stateResolved := uninstallPhysicalAbs(stateRoot)
	configResolved := uninstallPhysicalAbs(configRoot)
	return &uninstallContext{
		opts:            opts,
		home:            home,
		homeResolved:    homeResolved,
		claudeRoot:      claudeRoot,
		claudeResolved:  claudeResolved,
		pluginsResolved: pluginsResolved,
		configRoot:      configRoot,
		configResolved:  configResolved,
		binRoot:         binRoot,
		stateRoot:       stateRoot,
		stateResolved:   stateResolved,
		usageRoot:       paths.StateDirSpelling(),
		redirected:      stateResolved != configResolved,
	}, nil
}

func uninstallConfigFromCommand(binRoot string) (string, bool) {
	command := installJoin(binRoot, "ccmorph")
	if !paths.IsSymlink(command) {
		return "", false
	}
	target, err := os.Readlink(command)
	if err != nil || target == "" {
		return "", false
	}
	matched := false
	for _, suffix := range []string{"/libexec/ccmorph-core", "/bin/ccmorph"} {
		if strings.HasPrefix(target, "/") && len(target) > len(suffix) && strings.HasSuffix(target, suffix) {
			matched = true
			break
		}
	}
	if !matched {
		return "", false
	}
	candidate := installPathDir(installPathDir(target))
	if !paths.IsDir(installJoin(candidate, "libexec")) {
		return "", false
	}
	return candidate, true
}

func uninstallConfigFromRecord(binRoot string) (string, bool) {
	record := installJoin(binRoot, ".ccmorph-libdir")
	data, err := os.ReadFile(record)
	if err != nil {
		return "", false
	}
	line := string(data)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.Trim(line, " \t")
	if !strings.HasPrefix(line, "/") {
		return "", false
	}
	candidate := installPathDir(line)
	if !paths.IsDir(installJoin(candidate, "../libexec")) {
		return "", false
	}
	return candidate, true
}

func uninstallRepairPlugins(ctx *uninstallContext) {
	if !installCanExecute(installJoin(installJoin(ctx.configRoot, "libexec"), "ccmorph-core")) {
		return
	}
	var homes []string
	for _, root := range []string{ctx.stateRoot, ctx.configRoot, ctx.stateResolved, ctx.configResolved} {
		home := installJoin(root, "profiles")
		if !slices.Contains(homes, home) {
			homes = append(homes, home)
		}
	}
	for _, home := range homes {
		util.NormalizePluginIndex(ctx.home, home)
	}
}

func discoverUninstall(ctx *uninstallContext) *uninstallPlan {
	plan := &uninstallPlan{
		Home:               ctx.home,
		ClaudeRoot:         ctx.claudeRoot,
		ConfigRoot:         ctx.configRoot,
		ConfigRootResolved: ctx.configResolved,
		BinRoot:            ctx.binRoot,
		StateRoot:          ctx.stateRoot,
		StateRootResolved:  ctx.stateResolved,
		UsageRoot:          ctx.usageRoot,
		OSName:             ctx.opts.osName,
		Redirected:         ctx.redirected,
	}
	plan.ProfileConfs = uninstallConfFiles(ctx.stateRoot)
	plan.Profiles = len(plan.ProfileConfs)
	if ctx.redirected {
		plan.PriorProfileConfs = uninstallConfFiles(ctx.configRoot)
		plan.PriorProfiles = len(plan.PriorProfileConfs)
	}

	collector := &uninstallCollector{ctx: ctx, plan: plan}
	plan.Named = collector.unlinked(ctx.stateRoot)
	plan.CodeDir = collector.unlinked(ctx.configRoot)
	if !ctx.redirected {
		plan.Named = plan.CodeDir
	}
	plan.Rm = []string{plan.Named}
	if ctx.redirected && paths.IsDir(ctx.configRoot) {
		plan.Rm = append(plan.Rm, plan.CodeDir)
	}
	plan.StateNamed = ctx.usageRoot
	plan.HasState = paths.IsDir(ctx.usageRoot) || paths.IsSymlink(ctx.usageRoot)
	if plan.HasState {
		plan.StateNamed = collector.unlinked(ctx.usageRoot)
		plan.Rm = append(plan.Rm, plan.StateNamed)
	}
	for _, name := range []string{"history.jsonl", "projects", "paste-cache"} {
		store := installJoin(ctx.claudeRoot, name)
		if !paths.Exists(store) && !paths.IsSymlink(store) {
			continue
		}
		named := collector.historyNamed(name, store)
		plan.History = append(plan.History, named)
		plan.Rm = append(plan.Rm, named)
	}
	plan.Links = collector.links
	plan.Unread = collector.unreadList
	if installOSIsDarwin(ctx.opts.osName) {
		plan.CredentialRefs = uninstallKeychainRefs(plan)
	}
	return plan
}

func uninstallConfFiles(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var confs []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
			continue
		}
		path := installJoin(root, name)
		if !paths.Exists(path) {
			continue
		}
		confs = append(confs, path)
	}
	return confs
}

func uninstallKeychainRefs(plan *uninstallPlan) []string {
	var refs []string
	read := func(files []string) {
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				ref, ok := uninstallKeychainRef(line)
				if ok {
					refs = append(refs, ref)
				}
			}
		}
	}
	read(plan.ProfileConfs)
	if plan.Redirected {
		read(plan.PriorProfileConfs)
	}
	return refs
}

func uninstallKeychainRef(line string) (string, bool) {
	prefix := "key" + "chain:"
	for _, key := range []string{"api_key=", "token="} {
		if strings.HasPrefix(line, key+prefix) {
			ref := strings.TrimPrefix(line, key+prefix)
			return ref, ref != ""
		}
	}
	return "", false
}

type uninstallCollector struct {
	ctx        *uninstallContext
	plan       *uninstallPlan
	links      []string
	unreadList []string
}

func (c *uninstallCollector) addLink(note string) {
	c.links = append(c.links, note)
}

func (c *uninstallCollector) addUnread(path string) {
	c.unreadList = append(c.unreadList, path)
}

func (c *uninstallCollector) unlinked(spelling string) string {
	entry, label := uninstallLeaf(spelling)
	reply := label
	if !paths.IsSymlink(entry) {
		return reply
	}
	if paths.Exists(entry) {
		target := uninstallAbs(entry)
		if uninstallInLayer(target, c.ctx.claudeResolved) {
			c.addLink(entry + " is a symlink to " + target + ", which sits inside ~/.claude or contains it: naming it would remove native claude's own files, so the rm removes only the link; " + target + " stays: it is yours to resolve.")
			return entry
		}
		c.addLink(entry + " is a symlink to " + target + " and stays: it is yours to remove.")
		return target
	}
	first, reach := uninstallReach(entry)
	if reach == "ok" {
		reach = ""
	}
	switch reach {
	case "ENOENT", "ENOTDIR", "ELOOP":
		target := first
		if target == "" {
			target = "an unreadable target"
		}
		c.addLink(entry + " is a symlink to " + target + ", which does not exist now: nothing there is counted above, and the rm removes only the link.")
		return entry
	default:
		source := first
		if source == "" {
			source = entry
		}
		targetPath := uninstallLexicalAbs(source)
		targetLabel := first
		if targetLabel == "" {
			targetLabel = "an unreadable target"
		}
		reason := reach
		if reason == "" {
			reason = "unknown error"
		}
		if uninstallInLayer(targetPath, c.ctx.claudeResolved) {
			c.addUnread(entry)
			c.addLink(entry + " is a symlink to " + targetLabel + ", which could not be reached (" + reason + ") and may be or contain ~/.claude: nothing in it is named, and the rm removes only the link; it is yours to resolve.")
			return entry
		}
		c.addUnread(targetPath)
		c.addLink(entry + " is a symlink to " + targetLabel + ", which could not be reached (" + reason + "): nothing in it could be read or counted above, and the rm names it unread; the link stays: it is yours to remove.")
		return targetPath
	}
}

func (c *uninstallCollector) historyNamed(name, store string) string {
	if !paths.IsSymlink(store) {
		return store
	}
	if paths.Exists(store) {
		target := uninstallAbs(store)
		if uninstallHistoryOK(target, name, c.ctx) {
			c.addLink(store + " is a symlink to " + target + " and stays: it is yours to remove.")
			return target
		}
		c.addLink(store + " is a symlink to " + target + ", which this report cannot vouch for as session history: the rm removes only the link; " + target + " stays: it is yours to check.")
		return store
	}
	raw, err := os.Readlink(store)
	if err != nil {
		raw = ""
	}
	target := raw
	if target == "" {
		target = "an unreadable target"
	}
	c.addLink(store + " is a symlink to " + target + ", which could not be followed (it does not exist now, or could not be read): nothing there is counted, and the rm removes only the link.")
	return store
}

func uninstallHistoryOK(target, name string, ctx *uninstallContext) bool {
	if target == "/" {
		return false
	}
	if installPathBase(target) != name {
		return false
	}
	if name == "history.jsonl" {
		if !paths.IsFile(target) {
			return false
		}
	} else if !paths.IsDir(target) {
		return false
	}
	if strings.HasPrefix(target, ctx.claudeResolved+"/") {
		return false
	}
	for _, protected := range []string{ctx.homeResolved, ctx.claudeResolved, ctx.pluginsResolved} {
		if target == protected || strings.HasPrefix(protected, target+"/") {
			return false
		}
	}
	return true
}

func uninstallInLayer(target, claude string) bool {
	resolved := uninstallAbs(target)
	for _, candidate := range []string{target, resolved} {
		if candidate == "/" || candidate == claude {
			return true
		}
		if strings.HasPrefix(candidate, claude+"/") {
			return true
		}
		if strings.HasPrefix(claude, candidate+"/") {
			return true
		}
	}
	return false
}

func uninstallLeaf(spelling string) (string, string) {
	label := spelling
	for strings.HasSuffix(label, "/.") {
		label = strings.TrimSuffix(label, "/.")
	}
	s := spelling
	for {
		s = strings.TrimSuffix(s, "/")
		if strings.HasSuffix(s, "/.") {
			s = strings.TrimSuffix(s, "/.")
			continue
		}
		break
	}
	if s == "" || s == "/" {
		return "/", label
	}
	if installPathBase(s) == ".." {
		return uninstallPhysicalAbs(s), label
	}
	head := installPathDir(s)
	if slices.Contains(strings.Split(head, "/"), "..") {
		if head != "/" {
			head = uninstallPhysicalAbs(head)
		} else {
			head = uninstallLexicalAbs(head)
		}
	} else {
		head = uninstallLexicalAbs(head)
	}
	base := installPathBase(s)
	if head == "/" {
		return "/" + base, label
	}
	return head + "/" + base, label
}

func uninstallAbs(path string) string {
	return uninstallPhysicalAbs(uninstallLexicalAbs(path))
}

func uninstallLexicalAbs(path string) string {
	rest := path
	if !strings.HasPrefix(path, "/") {
		cwd, err := os.Getwd()
		if err != nil || cwd == "" {
			cwd = "/"
		}
		rest = cwd + "/" + path
	}
	out := ""
	for rest != "" {
		var component string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			component = rest[:i]
			rest = rest[i+1:]
		} else {
			component = rest
			rest = ""
		}
		switch component {
		case "", ".":
		case "..":
			if i := strings.LastIndexByte(out, '/'); i >= 0 {
				out = out[:i]
			}
		default:
			out += "/" + component
		}
	}
	if out == "" {
		return "/"
	}
	return out
}

func uninstallPhysicalAbs(path string) string {
	cur := "/"
	if !strings.HasPrefix(path, "/") {
		cwd, err := os.Getwd()
		if err != nil || cwd == "" {
			cwd = "/"
		}
		cur = cwd
	}
	rest := path
	hops := 0
	for rest != "" {
		var component string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			component = rest[:i]
			rest = rest[i+1:]
		} else {
			component = rest
			rest = ""
		}
		switch component {
		case "", ".":
			continue
		case "..":
			cur = installPathDir(cur)
			continue
		}
		next := cur + "/" + component
		if cur == "/" {
			next = "/" + component
		}
		if paths.IsSymlink(next) {
			hops++
			if hops <= 40 {
				target, err := os.Readlink(next)
				if err == nil && target != "" {
					if strings.HasPrefix(target, "/") {
						cur = "/"
					} else {
						cur = installPathDir(next)
					}
					if rest == "" {
						rest = target
					} else {
						rest = target + "/" + rest
					}
					continue
				}
			}
			cur = next
			continue
		}
		cur = next
	}
	return cur
}

func uninstallReach(link string) (string, string) {
	first := ""
	t := link
	hops := 0
	for paths.IsSymlink(t) {
		hops++
		if hops > 40 {
			return first, "ELOOP"
		}
		target, err := os.Readlink(t)
		if err != nil || target == "" {
			head := installPathDir(t)
			if paths.IsDir(head) && installCanExecute(head) {
				return first, "ENOENT"
			}
			return first, ""
		}
		if !strings.HasPrefix(target, "/") {
			target = installPathDir(t) + "/" + target
		}
		if first == "" {
			first = target
		}
		t = target
	}
	if paths.Exists(t) {
		return first, "ok"
	}
	cur := "/"
	if !strings.HasPrefix(t, "/") {
		cwd, err := os.Getwd()
		if err != nil || cwd == "" {
			cwd = "/"
		}
		cur = cwd
	}
	rest := t
	for rest != "" {
		var component string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			component = rest[:i]
			rest = rest[i+1:]
		} else {
			component = rest
			rest = ""
		}
		if paths.IsDir(cur) && !installCanExecute(cur) {
			return first, "EACCES"
		}
		switch component {
		case "", ".":
			continue
		case "..":
			cur = installPathDir(cur)
			continue
		}
		next := cur + "/" + component
		if cur == "/" {
			next = "/" + component
		}
		if rest == "" {
			if paths.Exists(next) {
				return first, "ok"
			}
			if paths.IsDir(cur) && installCanExecute(cur) {
				return first, "ENOENT"
			}
			return first, "EACCES"
		}
		if paths.Exists(next) {
			if paths.IsDir(next) {
				cur = next
				continue
			}
			return first, "ENOTDIR"
		}
		if paths.IsDir(cur) && installCanExecute(cur) {
			return first, "ENOENT"
		}
		return first, "EACCES"
	}
	if paths.IsDir(cur) && installCanExecute(cur) {
		return first, "ok"
	}
	return first, "EACCES"
}
