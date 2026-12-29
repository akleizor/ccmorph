package util

import (
	"os"
	"regexp"
	"strconv"

	"github.com/akleizor/ccmorph/util/wire"
)

// RCGatewayDown is the exit status for a gateway that did not answer (EX_TEMPFAIL),
// distinct from a refused configuration, so a caller or router dispatch can retry it.
const RCGatewayDown = 75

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

// NativeBase lists the endpoints that need no adapter: launch treats these as
// Anthropic's own, where only the key is in question.
func NativeBase(base string) bool {
	return base == "" || base == wire.AnthropicBaseURL || base == wire.AnthropicBaseURL+"/"
}

// NoModelReason is why a gateway profile with no saved model cannot start
// without a terminal, and the fix: the adapter's refusal and doctor's note.
func NoModelReason(name string) string {
	return name + " has no saved model, and this gateway's model list does not say which request format its models use; list them: ccmorph models " + name +
		", then save one: ccmorph set " + name + " model <model-id> (the next launch may send a few short test requests to learn its format and may incur a charge)"
}
