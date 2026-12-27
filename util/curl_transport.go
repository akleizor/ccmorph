package util

import (
	"io"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
)

// IsLoopbackURL reports whether raw parses as an http/https URL targeting this
// machine's loopback (127.0.0.0/8, ::1, or localhost). curl does not exempt
// numeric loopback from all_proxy/http_proxy, so curlFed bypasses ambient
// proxies for these targets only (#1243).
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackURL(raw string) bool { return IsLoopbackURL(raw) }

// curlArgsFor prefixes args with `--noproxy *` when any URL argument targets
// this machine's loopback, leaving non-loopback requests untouched so proxied
// gateways keep using the ambient proxy (#1243).
func curlArgsFor(args []string) []string {
	for _, a := range args {
		if isLoopbackURL(a) {
			out := make([]string, 0, len(args)+2)
			out = append(out, "--noproxy", "*")
			return append(out, args...)
		}
	}
	return args
}

// curlCmd is the one exec.Command("curl", ...) builder in the codebase:
// credentials and proxy directives ride stdin (-K -), and any loopback target
// in args carries --noproxy * so neither curlFed nor reachDial can route a
// local bridge key through an ambient proxy (#1243, #1290).
func curlCmd(config string, args []string) *exec.Cmd {
	cmd := exec.Command("curl", append([]string{"-K", "-"}, curlArgsFor(args)...)...)
	cmd.Stdin = strings.NewReader(config)
	return cmd
}

// curlFed runs curl with a credential fed through its stdin config (-K -), so
// a credential never appears on a command line.
// shortcut: curl is the transport so the gateway test stubs keep answering; move to
// net/http when those fixtures become a loopback server.
func curlFed(config string, args []string, errw io.Writer) (string, error) {
	cmd := curlCmd(config, args)
	cmd.Stderr = errw
	b, err := cmd.Output()
	return string(b), err
}

// escCred escapes a credential for one line of curl's stdin config.
func escCred(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
}

// curlKeyed sends both credential headers, because a gateway may take either.
func curlKeyed(key string, args []string, errw io.Writer) (string, error) {
	return curlFed(keyedConfig(key), args, errw)
}

// keyedConfig is the curl stdin config carrying both credential headers.
func keyedConfig(key string) string {
	esc := escCred(key)
	return "header = \"x-api-key: " + esc + "\"\nheader = \"Authorization: Bearer " + esc + "\"\n"
}

// curlBearer sends only the Bearer header an OAuth token travels as.
func curlBearer(token string, args []string, errw io.Writer) (string, error) {
	return curlFed("header = \"Authorization: Bearer "+escCred(token)+"\"\n", args, errw)
}

var refused = regexp.MustCompile(`returned error: ([0-9]{3})`)
