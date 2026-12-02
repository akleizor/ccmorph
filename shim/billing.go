package shim

import (
	"net/url"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/billingheader"
)

// anthropicHost is the first-party endpoint, which takes the session's body as
// it is; only a gateway needs the billing text stabilised.
const anthropicHost = "api.anthropic.com"

// directGateway is whether the relay target is another endpoint and not the
// adapter's translator. An invalid or hostless target is left alone, and so is
// api.anthropic.com however it is spelled (case, one trailing dot, a port).
// Loopback does not identify the translator: an actual loopback gateway is a
// gateway.
func directGateway(target string) bool {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" {
		return false
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") != anthropicHost
}

// stabilizeBilling drops the per-request assignments from every string text of
// the top-level system array, splicing only the changed literals so every
// other byte of the body is forwarded as it came. It returns the new body and
// whether anything changed.
func stabilizeBilling(d *doc) ([]byte, bool) {
	if d == nil {
		return nil, false
	}
	sp, ok := d.last("system")
	if !ok || d.b[sp.Start] != '[' {
		return nil, false
	}
	blocks, _ := Array(d.b, sp.Start)
	var edits []Edit
	for _, blk := range blocks {
		if d.b[blk.Start] != '{' {
			continue
		}
		ms, _ := Object(d.b, blk.Start)
		tsp, ok := lastMember(ms, "text")
		if !ok {
			continue
		}
		text, ok := str(d.b, tsp)
		if !ok {
			continue
		}
		if stable := billingheader.Stable(text); stable != text {
			edits = append(edits, Edit{Start: tsp.Start, End: tsp.End, Raw: ordjson.Marshal(stable, false)})
		}
	}
	if len(edits) == 0 {
		return nil, false
	}
	return Apply(d.b, edits), true
}
