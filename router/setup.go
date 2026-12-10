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
       ccmorph router set --classifier <profile>[:<model>]|off

Configure one profile's routing class or reserved flag, or pick a built-in
profile-backed task classifier, without editing router.json by hand.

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

func routerSet(args []string, stdout, stderr io.Writer) int {
	var profileName, classVal, classifierVal string
	var setClass, setReserved, reservedVal, setClassifier bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-h", "--help":
			fmt.Fprint(stdout, SetHelp)
			return 0
		case "--class":
			if i+1 >= len(args) {
				return needsValue(stderr, "--class")
			}
			if strings.HasPrefix(args[i+1], "-") {
				return needsValueNotOption(stderr, "--class", args[i+1])
			}
			i++
			classVal, setClass = strings.ToLower(args[i]), true
		case "--reserved":
			setReserved, reservedVal = true, true
		case "--no-reserved":
			setReserved, reservedVal = true, false
		case "--classifier":
			if i+1 >= len(args) {
				return needsValue(stderr, "--classifier")
			}
			if strings.HasPrefix(args[i+1], "-") {
				return needsValueNotOption(stderr, "--classifier", args[i+1])
			}
			i++
			classifierVal, setClassifier = args[i], true
		default:
			if strings.HasPrefix(a, "-") {
				return refuse(stderr, a)
			}
			if profileName != "" {
				return refuse(stderr, a)
			}
			profileName = a
		}
	}
	if !setClass && !setReserved && !setClassifier {
		fmt.Fprintln(stderr, "ccmorph: router: set needs --class, --reserved/--no-reserved, or --classifier")
		fmt.Fprint(stderr, SetHelp)
		return 2
	}
	if (setClass || setReserved) && profileName == "" {
		fmt.Fprintln(stderr, "ccmorph: router: set needs a profile name")
		fmt.Fprint(stderr, SetHelp)
		return 2
	}
	names := profileNames()
	if profileName != "" && !slices.Contains(names, profileName) {
		fmt.Fprintf(stderr, "ccmorph: router: unknown profile '%s'\n", profileName)
		return 1
	}
	if setClass {
		if classVal != "auto" && !slices.Contains(ValidClasses, classVal) {
			fmt.Fprintf(stderr, "ccmorph: router: --class must be one of %s or auto (got %q)\n", strings.Join(ValidClasses, ", "), classVal)
			return 2
		}
	}
	var clsCfg *ClassifierConfig
	if setClassifier {
		low := strings.ToLower(strings.TrimSpace(classifierVal))
		if low != "off" && low != "none" {
			prof, mod, _ := strings.Cut(classifierVal, ":")
			if !slices.Contains(names, prof) {
				fmt.Fprintf(stderr, "ccmorph: router: unknown classifier profile '%s'\n", prof)
				return 1
			}
			cand := &ClassifierConfig{Profile: prof, Model: strings.TrimSpace(mod)}
			if _, _, _, _, err := classifierEndpoint(cand); err != nil {
				fmt.Fprintf(stderr, "ccmorph: router: %v\n", err)
				return 1
			}
			clsCfg = cand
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
			if classVal == "auto" {
				parts = append(parts, "class=auto")
			} else {
				parts = append(parts, "class="+classVal)
			}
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
	fmt.Fprintf(stdout, "Found %d profile(s):\n", len(names))
	for _, name := range names {
		s, err := readServed(name)
		if err != nil {
			fmt.Fprintln(stdout, "  "+profileRefusalNotice(name, err))
			continue
		}
		pc := c.Profiles[name]
		curClass := s.class
		if pc.Class != "" {
			curClass = pc.Class
		}
		role := curClass
		if pc.Reserved {
			role += ", reserved"
		} else if pc.Disabled {
			role += ", disabled"
		}
		if _, _, _, _, cerr := classifierEndpoint(&ClassifierConfig{Profile: name}); cerr == nil {
			apiProfiles = append(apiProfiles, name)
		}
		if !interactive {
			fmt.Fprintf(stdout, "  %-12s %s\n", name, role)
			continue
		}
		hint := ""
		if s.fields["type"] == "apikey" && strings.TrimSpace(s.fields["base_url"]) != "" && curClass == "api" {
			hint = " (type 'free' if this gateway costs nothing)"
		}
		ans := strings.ToLower(ask(fmt.Sprintf("  %s [%s]%s — Enter to keep, or free/subscription/budget/api/reserved/disable: ", name, role, hint)))
		switch ans {
		case "":
		case "reserved":
			res := true
			if err := SetProfileSettings(name, nil, &res); err != nil {
				fmt.Fprintln(stderr, "ccmorph: router:", err)
				return 1
			}
		case "disable", "disabled":
			if err := SetProfileEnabled(name, false); err != nil {
				fmt.Fprintln(stderr, "ccmorph: router:", err)
				return 1
			}
		case "enable", "enabled":
			if err := SetProfileEnabled(name, true); err != nil {
				fmt.Fprintln(stderr, "ccmorph: router:", err)
				return 1
			}
		case "free", "subscription", "budget", "api":
			cls := ans
			res := false
			if err := SetProfileSettings(name, &cls, &res); err != nil {
				fmt.Fprintln(stderr, "ccmorph: router:", err)
				return 1
			}
		default:
			fmt.Fprintf(stdout, "  keeping %s as %s\n", name, role)
		}
	}

	// Step 2: optional built-in profile-backed classifier.
	if c.Decider != nil && c.Decider.URL != "" {
		fmt.Fprintln(stdout, "Task classifier: keeping configured external decider.")
	} else if len(apiProfiles) > 0 {
		if interactive {
			fmt.Fprintln(stdout, "\nOptional task classifier (uses an existing API-key profile for task kind/tier & unknown models):")
			fmt.Fprintln(stdout, "  0) keyword rules only (offline, $0)")
			for i, p := range apiProfiles {
				fmt.Fprintf(stdout, "  %d) %s\n", i+1, p)
			}
			cur := "0"
			if c.Classifier != nil && c.Classifier.Profile != "" {
				cur = c.Classifier.Profile
			}
			ans := ask(fmt.Sprintf("Choose classifier [%s]: ", cur))
			if ans == "0" || strings.EqualFold(ans, "off") || strings.EqualFold(ans, "none") {
				if err := SetClassifier(nil); err != nil {
					fmt.Fprintln(stderr, "ccmorph: router:", err)
					return 1
				}
			} else if ans != "" {
				picked := ans
				if idx, err := strconv.Atoi(ans); err == nil && idx >= 1 && idx <= len(apiProfiles) {
					picked = apiProfiles[idx-1]
				}
				prof, mod, _ := strings.Cut(picked, ":")
				cand := &ClassifierConfig{Profile: prof, Model: strings.TrimSpace(mod)}
				if _, _, _, _, err := classifierEndpoint(cand); err != nil {
					fmt.Fprintf(stderr, "ccmorph: router: %v (keeping keyword rules)\n", err)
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
