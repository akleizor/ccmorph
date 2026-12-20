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
	low := normChoice(spec)
	if low == "off" || low == "none" {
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

func routerSet(args []string, stdout, stderr io.Writer) int {
	var file, url *string
	rulers := map[string]string{}
	var profileName, classVal, classifierVal string
	var setClass, setReserved, reservedVal, setClassifier bool
	nextVal := func(i *int, flag string) (string, int) {
		if *i+1 >= len(args) {
			return "", needsValue(stderr, flag)
		}
		if strings.HasPrefix(args[*i+1], "-") {
			return "", needsValueNotOption(stderr, flag, args[*i+1])
		}
		*i++
		return args[*i], 0
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-h", "--help":
			fmt.Fprint(stdout, SetHelp)
			return 0
		case "--benchmarks-file", "--benchmarks-url", "--ruler":
			v, code := nextVal(&i, a)
			if code != 0 {
				return code
			}
			if a == "--benchmarks-file" {
				file = &v
				continue
			}
			if a == "--benchmarks-url" {
				url = &v
				continue
			}
			key, id, ok := strings.Cut(v, "=")
			domain, tier, hasTier := strings.Cut(key, ":")
			if hasTier && slices.Contains(Domains, domain) && !IsTiered(domain) {
				fmt.Fprintf(stderr, "ccmorph: router: domain %q is not tiered; use %s=MODEL\n", domain, domain)
				return 2
			}
			valid := hasTier && IsTiered(domain) && slices.Contains(Tiers, tier) || !hasTier && (slices.Contains(Tiers, key) || slices.Contains(Domains, key) && !IsTiered(key))
			if !ok || !valid || strings.Contains(id, "=") || id != "" && benchmarkID(id) == "" {
				fmt.Fprintln(stderr, "ccmorph: router: --ruler needs flat-domain=MODEL, tier=MODEL or tiered-domain:tier=MODEL")
				return 2
			}
			rulers[key] = id
		case "--class":
			v, code := nextVal(&i, "--class")
			if code != 0 {
				return code
			}
			classVal, setClass = strings.ToLower(v), true
		case "--reserved":
			setReserved, reservedVal = true, true
		case "--no-reserved":
			setReserved, reservedVal = true, false
		case "--classifier":
			v, code := nextVal(&i, "--classifier")
			if code != 0 {
				return code
			}
			classifierVal, setClassifier = v, true
		default:
			if strings.HasPrefix(a, "-") || profileName != "" {
				return refuse(stderr, a)
			}
			profileName = a
		}
	}
	if file != nil || url != nil || len(rulers) > 0 {
		if profileName != "" || setClass || setReserved || setClassifier {
			fmt.Fprint(stderr, SetHelp)
			return 2
		}
		if err := setBenchmarks(file, url, rulers); err != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", err)
			return 1
		}
		fmt.Fprintln(stdout, "Benchmark settings updated.")
		return 0
	}
	if !setClass && !setReserved && !setClassifier {
		fmt.Fprintln(stderr, "ccmorph: router: set needs --class, --reserved/--no-reserved, --classifier, --benchmarks-file, or --ruler")
		fmt.Fprint(stderr, SetHelp)
		return 2
	}
	if (setClass || setReserved) && profileName == "" {
		fmt.Fprintln(stderr, "ccmorph: router: set needs a profile name")
		fmt.Fprint(stderr, SetHelp)
		return 2
	}
	names := profileNames()
	if profileName != "" && !knownRouterProfile(profileName) {
		fmt.Fprintf(stderr, "ccmorph: router: unknown profile '%s'\n", profileName)
		return 1
	}
	if setClass && classVal != "auto" && !slices.Contains(ValidClasses, classVal) {
		fmt.Fprintf(stderr, "ccmorph: router: --class must be one of %s or auto (got %q)\n", strings.Join(ValidClasses, ", "), classVal)
		return 2
	}
	var clsCfg *ClassifierConfig
	if setClassifier {
		var err error
		if clsCfg, err = parseClassifier(classifierVal, names); err != nil {
			fmt.Fprintf(stderr, "ccmorph: router: %v\n", err)
			return 1
		}
	}
	if setClass || setReserved {
		var classPtr *string
		if setClass {
			v := classVal
			if v == "auto" {
				v = ""
			}
			classPtr = &v
		}
		var resPtr *bool
		if setReserved {
			resPtr = &reservedVal
		}
		if err := SetProfileSettings(profileName, classPtr, resPtr); err != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", err)
			return 1
		}
		var parts []string
		if setClass {
			parts = append(parts, "class="+classVal)
		}
		if setReserved {
			if reservedVal {
				parts = append(parts, "reserved")
			} else {
				parts = append(parts, "not reserved")
			}
		}
		fmt.Fprintf(stdout, "%s updated (%s).\n", profileName, strings.Join(parts, ", "))
	}
	if setClassifier {
		if err := SetClassifier(clsCfg); err != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", err)
			return 1
		}
		if clsCfg == nil {
			fmt.Fprintln(stdout, "Classifier cleared (using keyword rules).")
		} else if clsCfg.Model != "" {
			fmt.Fprintf(stdout, "Classifier set to %s:%s.\n", clsCfg.Profile, clsCfg.Model)
		} else {
			fmt.Fprintf(stdout, "Classifier set to %s.\n", clsCfg.Profile)
		}
	}
	return 0
}

func routerSetup(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	yes := false
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprint(stdout, SetupHelp)
			return 0
		case "--yes", "-y":
			yes = true
		default:
			return refuse(stderr, a)
		}
	}
	names := profileNames()
	if len(names) == 0 {
		fmt.Fprintln(stderr, "No profiles found. Add at least two profiles first with: ccmorph add <name>")
		return 1
	}
	c, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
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
		name, role, class string
		fields            map[string]string
	}
	var items []setupItem
	ps, _ := Profiles(c, false, true, nil)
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
		for _, p := range byConf[name] {
			role := p.Class
			if p.Reserved {
				role += ", reserved"
			} else if !p.Enabled {
				role += ", disabled"
			}
			items = append(items, setupItem{name: p.Name, role: role, class: p.Class, fields: s.fields})
		}
	}
	fmt.Fprintf(stdout, "Found %d profile(s):\n", len(items))
	for _, it := range items {
		if !interactive {
			fmt.Fprintf(stdout, "  %-12s %s\n", it.name, it.role)
			continue
		}
		hint := ""
		if it.fields["type"] == "apikey" && strings.TrimSpace(it.fields["base_url"]) != "" && it.class == "api" {
			hint = " (type 'free' if this gateway costs nothing)"
		}
		ans := strings.ToLower(ask(fmt.Sprintf("  %s [%s]%s — Enter to keep, or free/subscription/budget/api/reserved/disable: ", it.name, it.role, hint)))
		var saveErr error
		switch ans {
		case "":
		case "reserved":
			res := true
			saveErr = SetProfileSettings(it.name, nil, &res)
		case "disable":
			saveErr = SetProfileEnabled(it.name, false)
		case "free", "subscription", "budget", "api":
			cls := ans
			saveErr = SetProfileSettings(it.name, &cls, nil)
		default:
			fmt.Fprintf(stdout, "  keeping %s as %s\n", it.name, it.role)
		}
		if saveErr != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", saveErr)
			return 1
		}
	}

	// Step 2: optional built-in profile-backed classifier.
	if c.Decider.set() {
		fmt.Fprintln(stdout, "Task classifier: keeping configured external decider.")
	} else if len(apiProfiles) > 0 {
		if interactive {
			fmt.Fprintln(stdout, "\nOptional task classifier (uses an existing API-key profile for task domain/tier & unknown models):")
			fmt.Fprintln(stdout, "  0) keyword rules only (offline, $0)")
			for i, p := range apiProfiles {
				fmt.Fprintf(stdout, "  %d) %s\n", i+1, p)
			}
			cur := "0"
			if c.Classifier.set() {
				cur = c.Classifier.Profile
			}
			ans := ask(fmt.Sprintf("Choose classifier [%s]: ", cur))
			if ans != "" {
				spec := ans
				if ans == "0" {
					spec = "off"
				} else if idx, err := strconv.Atoi(ans); err == nil && idx >= 1 && idx <= len(apiProfiles) {
					spec = apiProfiles[idx-1]
				}
				cand, perr := parseClassifier(spec, names)
				if perr != nil {
					fmt.Fprintf(stderr, "ccmorph: router: %v (keeping keyword rules)\n", perr)
				} else if err := SetClassifier(cand); err != nil {
					fmt.Fprintln(stderr, "ccmorph: router:", err)
					return 1
				}
			}
		}
	} else {
		fmt.Fprintln(stdout, "Task classifier: keyword rules (add an API-key profile anytime and run `ccmorph router set --classifier <profile>`).")
	}

	// Step 3: enable router and show live status.
	if err := SetEnabled(true); err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 1
	}
	fmt.Fprintln(stdout, "\nRouter enabled. New sessions started with `ccmorph run` will route subagents automatically.")
	fmt.Fprintln(stdout, "Check a sample pick anytime: ccmorph router dispatch --dry-run --explain \"fix a bug\"")
	fmt.Fprintln(stdout)
	return status(stdout, stderr)
}
