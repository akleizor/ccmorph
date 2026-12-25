package util

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// The two rules the Remote Control add-on had its own reader for, as
// `ccmorph-core util <verb>` words beside the edge rules of the previous
// change. The add-on is Python on a 3.8 floor; these let it stop re-deciding
// in Python what the Go core already decides, as #555 did for the installer's
// completion scan.
//
//	rc-conf <profile> <field>...   0: one line per field asked, "<field>=<value>"
//	                               1: the conf cannot be read as the launch reads it
//	rc-probe <pid>                 0: "alive", "gone" or "unknown"
//	rc-bridge-refusal <profile>    0: why a provider profile's bridge cannot start, or nothing
//
// rc-conf prints only the fields its caller names, and refuses to print a
// secret whatever it is asked for: profile.Read resolves `api_key` and `token`
// out of the login keychain, and a value that left this process could reach a
// log, a `ps` row or a supervisor's stderr. The add-on needs `type` and
// `model`; nothing it needs is a secret. That is why it is not the existing
// `profile-read`, which answers the launch with every field, secrets among
// them, NUL-separated for zsh: one reader (profile.Read), two callers that may
// see different amounts of it.
//
// They live in util, not in agentproxy beside the edge verbs: profile and
// util/proc are leaves util already imports, so the words reach their owners
// without the registration seam the edge rules need (ADR 0001).

// confSecrets are the fields rc-conf will not print under any name. They are
// secrets wherever they are read from, so this is a property of the field, not
// of the caller: a caller that asks for one has a bug, and the verb says so
// rather than answering.
var confSecrets = map[string]bool{"api_key": true, "token": true}

// rcConf prints the named fields of a profile's conf, read by the launch's own
// reader (profile.Read, whose syntax is profile.ParseConf).
//
// A field the conf does not carry prints as empty, which is what the add-on's
// own reader answered for a missing line. A conf the launch would refuse is no
// answer at all: the add-on's reader took the first `key=` line and stripped
// the value, so it could count a profile the launch refuses as an account, and
// read a value the launch would never pass on. Exit 1 is that refusal, with the
// reason on stderr, which the add-on already treats as "no field" (GH-845: one
// damaged profile file must not end the supervisor's tick).
//
// The conf is read, never written: profile.Read's `secure` would chmod 600 a
// file this verb only looks at.
func rcConf(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-conf <profile> <field>...")
		return 2
	}
	name, fields := args[0], args[1:]
	for _, f := range fields {
		if confSecrets[f] {
			fmt.Fprintf(errw, "rc-conf: %s is a secret and is never printed\n", f)
			return 2
		}
		if f == "" || strings.ContainsAny(f, "=\r\n") {
			fmt.Fprintln(errw, "rc-conf: a field is one conf key")
			return 2
		}
	}
	conf, err := profile.Read(paths.ProfileRoot(), name, false, profile.Defaults(), func(string) {})
	if err != nil {
		fmt.Fprintln(errw, "rc-conf:", err)
		return 1
	}
	for _, f := range fields {
		value := conf[f]
		// Derived from the validated profile, never a user-supplied stamp.
		if f == "bridge_core_stamped" {
			value = strconv.FormatBool(conf["type"] == "provider" && BridgeDriverForIn(paths.ProfileRoot(), conf["provider"]).CoreStamped)
		}
		fmt.Fprintf(out, "%s=%s\n", f, value)
	}
	return 0
}

// rcBridgeRefusal prints why a provider profile's bridge cannot start at all,
// in the words its own launch would say (cli/run_bridge.go providerStartRefusal
// through bridgeRefusal), or nothing when it can start. The Remote Control
// supervisor asks this before re-handing a session word, so a word whose bridge
// cannot start is parked instead of dispatched again forever (GH-1813). Only a
// readable provider profile starts a bridge: another type, a missing conf or a
// conf the launch refuses is no bridge refusal by this rule.
func rcBridgeRefusal(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-bridge-refusal <profile>")
		return 2
	}
	name := args[0]
	conf, err := profile.Read(paths.ProfileRoot(), name, false, profile.Defaults(), func(string) {})
	if err != nil || conf["type"] != "provider" {
		return 0
	}
	if why := BridgeRefusal(paths.ProfileRoot(), name); why != "" {
		fmt.Fprintln(out, why)
	}
	return 0
}

// rcProbe prints how the pid answers a liveness probe: "alive", "gone" or
// "unknown". It is proc.Probe, the one Go liveness rule, so the add-on's six
// hand-rolled `os.kill(pid, 0)` probes stop each deciding what EPERM means.
// Each caller still states how it reads "unknown" — that reading is the
// caller's, not the probe's (ADR 0001).
func rcProbe(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-probe <pid>")
		return 2
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil {
		fmt.Fprintln(errw, "rc-probe: pid must be a number")
		return 2
	}
	switch proc.Probe(pid) {
	case proc.Alive:
		fmt.Fprintln(out, "alive")
	case proc.Gone:
		fmt.Fprintln(out, "gone")
	default:
		fmt.Fprintln(out, "unknown")
	}
	return 0
}
