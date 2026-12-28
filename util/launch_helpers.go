package util

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/wire"
)

// LaunchEnv is the profile's launch env pointed at the local bridge (base and key,
// added when missing) or at the adapter (base only), plus the task tags the gateway
// shim records when their shapes are valid on an adapter launch. Entries come back
// in order. An empty bridgePort means no bridge.
//
// The bridge key is never an operand of anything: a credential on a command line
// is visible to anything running as this user (.github/SECURITY.md).
func LaunchEnv(env []string, bridgePort, bridgeKey string, adapter bool, adapterPort, task, attempt, parent string) []string {
	env = append([]string{}, env...)
	set := func(key, val string, add bool) {
		for i, e := range env {
			if strings.HasPrefix(e, key+"=") {
				env[i] = key + "=" + val
				return
			}
		}
		if add {
			env = append(env, key+"="+val)
		}
	}
	if bridgePort != "" {
		set("ANTHROPIC_BASE_URL", "http://127.0.0.1:"+bridgePort, true)
		set("ANTHROPIC_API_KEY", bridgeKey, true)
	}
	if adapter && adapterPort != "" {
		// Only what Claude Code sees; the profile keeps its real base_url.
		set("ANTHROPIC_BASE_URL", "http://127.0.0.1:"+adapterPort, false)
	}
	var hdrs []string
	if wire.ValidTaskTag(task) {
		hdrs = append(hdrs, "x-ccmorph-task: "+task)
	}
	if wire.ValidAttemptTag(attempt) {
		hdrs = append(hdrs, "x-ccmorph-attempt: "+attempt)
	}
	if wire.ValidTaskTag(parent) {
		hdrs = append(hdrs, "x-ccmorph-parent: "+parent)
	}
	if adapter && len(hdrs) > 0 {
		env = append(env, "ANTHROPIC_CUSTOM_HEADERS="+strings.Join(hdrs, "\n"))
	}
	return env
}

// MaskOn reads env.CCMORPH_MASK the way the shim does (shim/main.go Listen):
// "1" and "on" turn masking on, "", "0" and "off" leave it off, and any other
// value the shim refuses when the route it fronts starts (#293).
func MaskOn(v string) (on, bad bool) {
	switch strings.TrimSpace(v) {
	case "1", "on":
		return true, false
	case "", "0", "off":
		return false, false
	default:
		return false, true
	}
}

// Maskable is whether a profile of type typ on endpoint base is fronted by the
// shim that masks: an apikey profile on a gateway endpoint, whose launch starts
// the adapter, and every route the adapter serves goes through the shim. A
// subscription, a direct api.anthropic.com connection and a provider's own
// bridge reach their backend without it (docs/guide.md, Secret masking).
func Maskable(typ, base string) bool {
	return typ == "apikey" && !NativeBase(base)
}

var loopbackProxy = regexp.MustCompile(`^http://127\.0\.0\.1:([0-9]+)/?$`)

// LoopbackProxyPort is the port of HTTPS_PROXY (or https_proxy) when it is
// http://127.0.0.1:<port>, the shape of a Remote Control edge's proxy.
func LoopbackProxyPort() (int, bool) {
	proxy := os.Getenv("HTTPS_PROXY")
	if proxy == "" {
		proxy = os.Getenv("https_proxy")
	}
	m := loopbackProxy.FindStringSubmatch(proxy)
	if m == nil {
		return 0, false
	}
	p, err := strconv.Atoi(m[1])
	return p, err == nil && p > 0 && p <= 65535
}

// SkipNotice is the one line a reader says for a profile whose conf it cannot
// read: the name it skipped and the repair that would load it again (GH-839).
// The cli listings, the router's notes and its hook's stderr each call this one,
// so the sentence cannot drift between the surfaces that name a refused conf
// (GH-1138). repair is the caller's: the cli spells it through its launcher
// (a stem with no private state of its own names the file, not a profile);
// elsewhere it is profile.Repair. The "ccmorph: " a cli listing puts before its
// lines belongs to the caller's surface, not to this sentence.
func SkipNotice(name, repair string) string {
	return "skipping invalid profile '" + name + "' — " + repair
}

// Advise wraps msg as the SessionStart hook's systemMessage.
func Advise(msg string) string {
	o := ordjson.New()
	o.Set("systemMessage", msg)
	return jsonOut(o)
}

// fzfProjectPage is fzf's project page: the install step on a machine whose
// PATH holds none of the package managers the installer's table knows.
const fzfProjectPage = "https://github.com/junegunn/fzf"

// fzfSteps is the installer's package-manager hint table for fzf, now owned
// solely by Go: the first manager on PATH, in this probe order, names the
// command it takes. install.sh is a thin bootstrapper and carries no copy.
var fzfSteps = []struct{ probe, step string }{
	{"brew", "brew install fzf"},
	{"apt-get", "sudo apt-get install -y fzf"},
	{"dnf", "sudo dnf install -y fzf"},
	{"apk", "sudo apk add fzf"},
	{"pacman", "sudo pacman -S fzf"},
	{"zypper", "sudo zypper install -y fzf"},
}

// FzfInstallStep is the one step that installs fzf on this machine (#387):
// the first package-manager command the PATH answers, else the project page.
// The installer's hint reads this same table, so the picker's hint and the
// installer name one step for the same machine, never a command it cannot
// run (#369).
func FzfInstallStep() string {
	for _, pm := range fzfSteps {
		if _, err := exec.LookPath(pm.probe); err == nil {
			return pm.step
		}
	}
	return fzfProjectPage
}
