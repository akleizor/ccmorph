package router

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// ValidClasses are the profile classes accepted by `ccmorph router set --class`.
var ValidClasses = []string{"free", "subscription", "budget", "api"}

const SetHelp = `usage: ccmorph router set <profile> [--class free|subscription|budget|api|auto] [--reserved|--no-reserved]
       ccmorph router set [--benchmarks-file PATH] [--benchmarks-url URL] [--ruler KEY=MODEL ...]
       ccmorph router set --classifier <profile>[:<model>]|off

Configure one profile's routing class or reserved flag, or pick a built-in
profile-backed task classifier, without editing router.json by hand.

  --benchmarks-file PATH  benchmark snapshot JSON; "" clears it
  --benchmarks-url URL    benchmark source URL; "" clears it
  --ruler KEY=MODEL       override a flat domain, tier or domain:tier floor (writing=MODEL, mid=MODEL,
                          code:small=MODEL); KEY= clears an override
  --class C       free, subscription, budget, api, or auto (revert to profile default)
  --reserved      keep this profile for interactive sessions only (skip in router)
  --no-reserved   clear the reserved flag on this profile
  --classifier X  use an API-key profile (or profile:model) for task classification
                  and unknown-model labeling, or "off" to use keyword rules only
`

const SetupHelp = `usage: ccmorph router setup [--yes]

Interactive 3-step setup for the subagent router:
  1. Confirm each profile's class (free, subscription, budget, api) or mark reserved.
  2. Optionally choose an API-key profile as the built-in task classifier.
  3. Save router.json, enable routing, and print router status.

  --yes  accept detected defaults without prompting (non-interactive)
`

// parseClassifier validates a "<profile>[:<model>]" or "off"/"none" spec.
func parseClassifier(spec string, names []string) (*ClassifierConfig, error) {
	if low := normChoice(spec); low == "off" || low == "none" {
		return nil, nil
	}
	prof, mod, _ := strings.Cut(spec, ":")
	if !slices.Contains(names, prof) {
		return nil, fmt.Errorf("unknown classifier profile '%s'", prof)
	}
	cand := &ClassifierConfig{Profile: prof, Model: strings.TrimSpace(mod)}
	if _, err := resolveClassifier(cand, false); err != nil {
		return nil, err
	}
	return cand, nil
}

func optStr(seen map[string]bool, key string, val *string) *string {
	if seen[key] {
		return val
	}
	return nil
}

func parseRuler(v string, rulers map[string]string, stderr io.Writer) int {
	key, id, ok := strings.Cut(v, "=")
	domain, tier, hasTier := strings.Cut(key, ":")
	if hasTier && slices.Contains(Domains, domain) && !IsTiered(domain) {
		return errf(stderr, 2, "domain %q is not tiered; use %s=MODEL", domain, domain)
	}
	valid := hasTier && IsTiered(domain) && slices.Contains(Tiers, tier) ||
		!hasTier && (slices.Contains(Tiers, key) || slices.Contains(Domains, key) && !IsTiered(key))
	if !ok || !valid || strings.Contains(id, "=") || id != "" && benchmarkID(id) == "" {
		return errf(stderr, 2, "--ruler needs flat-domain=MODEL, tier=MODEL or tiered-domain:tier=MODEL")
	}
	rulers[key] = id
	return 0
}

func routerSet(args []string, stdout, stderr io.Writer) int {
	var fileVal, urlVal, classVal, classifierVal string
	rulers := make(map[string]string)
	var setReserved, reservedVal bool
	pos, _, seen, code := parseFlags(args, stdout, stderr, flagSpec{
		vals: map[string]*string{
			"--benchmarks-file": &fileVal, "--benchmarks-url": &urlVal,
			"--class": &classVal, "--classifier": &classifierVal,
		},
		parse: map[string]func(string) int{"--ruler": func(v string) int { return parseRuler(v, rulers, stderr) }},
		actions: map[string]func(){
			"--reserved":    func() { setReserved, reservedVal = true, true },
			"--no-reserved": func() { setReserved, reservedVal = true, false },
		},
		help: SetHelp, pos: 1,
	})
	if code != 0 {
		return max(0, code)
	}
	profileName := ""
	if len(pos) > 0 {
		profileName = pos[0]
	}
	setClass, setClassifier := seen["--class"], seen["--classifier"]
	classVal = strings.ToLower(classVal)
	file, url := optStr(seen, "--benchmarks-file", &fileVal), optStr(seen, "--benchmarks-url", &urlVal)
	helpErr := func(msg string) int {
		if msg != "" {
			errf(stderr, 2, "%s", msg)
		}
		fmt.Fprint(stderr, SetHelp)
		return 2
	}
	if file != nil || url != nil || len(rulers) > 0 {
		if profileName != "" || setClass || setReserved || setClassifier {
			return helpErr("")
		}
		if err := setBenchmarks(file, url, rulers); err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintln(stdout, "Benchmark settings updated.")
		return 0
	}
	if !setClass && !setReserved && !setClassifier {
		return helpErr("set needs --class, --reserved/--no-reserved, --classifier, --benchmarks-file, or --ruler")
	}
	if (setClass || setReserved) && profileName == "" {
		return helpErr("set needs a profile name")
	}
	if profileName != "" && !knownRouterProfile(profileName) {
		return errf(stderr, 1, "unknown profile '%s'", profileName)
	}
	if setClass && classVal != "auto" && !slices.Contains(ValidClasses, classVal) {
		return errf(stderr, 2, "--class must be one of %s or auto (got %q)", strings.Join(ValidClasses, ", "), classVal)
	}
	var clsCfg *ClassifierConfig
	if setClassifier {
		var err error
		if clsCfg, err = parseClassifier(classifierVal, profileNames()); err != nil {
			return fail(stderr, err)
		}
	}
	if setClass || setReserved {
		var classPtr *string
		var resPtr *bool
		var parts []string
		if setClass {
			v := pickStr(classVal == "auto", "", classVal)
			classPtr, parts = &v, append(parts, "class="+classVal)
		}
		if setReserved {
			resPtr, parts = &reservedVal, append(parts, pickStr(reservedVal, "reserved", "not reserved"))
		}
		if err := SetProfileSettings(profileName, classPtr, resPtr); err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintf(stdout, "%s updated (%s).\n", profileName, strings.Join(parts, ", "))
	}
	if setClassifier {
		if err := SetClassifier(clsCfg); err != nil {
			return fail(stderr, err)
		}
		if clsCfg == nil {
			fmt.Fprintln(stdout, "Classifier cleared (using keyword rules).")
		} else {
			fmt.Fprintf(stdout, "Classifier set to %s.\n", clsCfg.Profile+pickStr(clsCfg.Model != "", ":"+clsCfg.Model, ""))
		}
	}
	return 0
}

func routerSetup(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	yes := false
	if _, _, _, code := parseFlags(args, stdout, stderr, flagSpec{
		bools: map[string]*bool{"--yes": &yes, "-y": &yes}, help: SetupHelp,
	}); code != 0 {
		return max(0, code)
	}
	names := profileNames()
	if len(names) == 0 {
		fmt.Fprintln(stderr, "No profiles found. Add at least two profiles first with: ccmorph add <name>")
		return 1
	}
	c, ps, _, _, ok := loadRouterState(stderr, false, false)
	if !ok {
		return 1
	}
	interactive := !yes && stdinIsTerminal(stdin)
	var reader *bufio.Reader
	if interactive {
		reader = bufio.NewReader(stdin)
	}
	ask := func(prompt string) string {
		fmt.Fprint(stdout, prompt)
		line, _ := reader.ReadString('\n')
		return strings.TrimSpace(line)
	}
	var apiProfiles []string
	type setupItem struct {
		name, role string
		gwHint     bool
	}
	var items []setupItem
	byConf := map[string][]Profile{}
	for _, p := range ps {
		byConf[p.ConfName()] = append(byConf[p.ConfName()], p)
	}
	for _, name := range names {
		s, err := readServed(name)
		if err != nil {
			fmt.Fprintln(stdout, "  "+profileRefusalNotice(name, err))
			continue
		}
		if _, cerr := classifierTargetFromFields(name, "", s.fields, false); cerr == nil {
			apiProfiles = append(apiProfiles, name)
		}
		isApikeyGW := s.fields["type"] == "apikey" && strings.TrimSpace(s.fields["base_url"]) != ""
		for _, p := range byConf[name] {
			role := p.Class
			if p.Reserved {
				role += ", reserved"
			} else if !p.Enabled {
				role += ", disabled"
			}
			items = append(items, setupItem{name: p.Name, role: role, gwHint: isApikeyGW && p.Class == "api"})
		}
	}
	fmt.Fprintf(stdout, "Found %d profile(s):\n", len(items))
	for _, it := range items {
		if !interactive {
			fmt.Fprintf(stdout, "  %-12s %s\n", it.name, it.role)
			continue
		}
		hint := pickStr(it.gwHint, " (type 'free' if this gateway costs nothing)", "")
		ans := strings.ToLower(ask(fmt.Sprintf("  %s [%s]%s — Enter to keep, or free/subscription/budget/api/reserved/disable: ", it.name, it.role, hint)))
		var saveErr error
		switch ans {
		case "":
		case "reserved":
			res := true
			saveErr = SetProfileSettings(it.name, nil, &res)
		case "disable":
			saveErr = SetProfileEnabled(it.name, false)
		default:
			if slices.Contains(ValidClasses, ans) {
				saveErr = SetProfileSettings(it.name, &ans, nil)
			} else {
				fmt.Fprintf(stdout, "  keeping %s as %s\n", it.name, it.role)
			}
		}
		if saveErr != nil {
			return fail(stderr, saveErr)
		}
	}
	// Step 2: optional built-in profile-backed classifier.
	switch {
	case c.Decider.set():
		fmt.Fprintln(stdout, "Task classifier: keeping configured external decider.")
	case len(apiProfiles) == 0:
		fmt.Fprintln(stdout, "Task classifier: keyword rules (add an API-key profile anytime and run `ccmorph router set --classifier <profile>`).")
	case interactive:
		fmt.Fprintln(stdout, "\nOptional task classifier (uses an existing API-key profile for task domain/tier & unknown models):")
		fmt.Fprintln(stdout, "  0) keyword rules only (offline, $0)")
		for i, p := range apiProfiles {
			fmt.Fprintf(stdout, "  %d) %s\n", i+1, p)
		}
		cur := "0"
		if c.Classifier.set() {
			cur = c.Classifier.Profile
		}
		if ans := ask(fmt.Sprintf("Choose classifier [%s]: ", cur)); ans != "" {
			spec := ans
			if ans == "0" {
				spec = "off"
			} else if idx, err := strconv.Atoi(ans); err == nil && idx >= 1 && idx <= len(apiProfiles) {
				spec = apiProfiles[idx-1]
			}
			if cand, perr := parseClassifier(spec, names); perr != nil {
				errf(stderr, 1, "%v (keeping keyword rules)", perr)
			} else if err := SetClassifier(cand); err != nil {
				return fail(stderr, err)
			}
		}
	}
	// Step 3: enable router and show live status.
	if err := SetEnabled(true); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout, "\nRouter enabled. New sessions started with `ccmorph run` will route subagents automatically.")
	fmt.Fprintln(stdout, "Check a sample pick anytime: ccmorph router dispatch --dry-run --explain \"fix a bug\"")
	fmt.Fprintln(stdout)
	return status(stdout, stderr)
}
