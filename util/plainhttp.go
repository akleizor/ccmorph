package util

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/akleizor/ccmorph/netroute"
)

// PlainHTTPHost names the host, and only the host, of an HTTP endpoint for
// which add and doctor should warn that the API key travels unencrypted.
// The fallback uses only the host position of curl's authority, after the
// login, so hosts Go rejects cannot silently bypass the warning.
func PlainHTTPHost(base string) (host string, unencrypted bool) {
	scheme, authority, ok := strings.Cut(strings.TrimSpace(base), "://")
	if !ok || !strings.EqualFold(scheme, "http") {
		return "", false
	}
	// Curl accepts one extra slash after the scheme, but not two.
	authority = strings.TrimPrefix(authority, "/")
	// Curl ends the authority here. Give netroute.Parse only that authority so
	// it can recover raw userinfo without mistaking a path or query @ for it.
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	start := strings.LastIndexByte(authority, '@') + 1
	hostport := authority[start:]
	bracketed := strings.HasPrefix(hostport, "[")
	if bracketed {
		end := strings.IndexByte(hostport, ']')
		if end < 0 {
			return "", false
		}
		// The zone identifies a local interface, not the destination host.
		// Remove it before parsing whether its introducer is % or %25.
		if zone := strings.IndexByte(hostport[:end], '%'); zone >= 0 {
			hostport = hostport[:zone] + hostport[end:]
		}
	} else {
		// Curl decodes the hostname, not the port or a bracketed IPv6 literal.
		// Do not let a decoded delimiter change the authority when Go parses it.
		name, port, hasPort := strings.Cut(hostport, ":")
		if strings.Contains(name, "%") {
			decoded, err := url.PathUnescape(name)
			if err != nil || strings.ContainsAny(decoded, `/\?#@[]:%`) ||
				unsafeHTTPHost(decoded) {
				return "", false
			}
			hostport = decoded
			if hasPort {
				hostport += ":" + port
			}
		}
	}
	if u := netroute.Parse("http://" + authority[:start] + hostport); u != nil {
		host = u.Hostname()
	} else if !bracketed {
		// Curl accepts some host spellings (such as a literal pipe) that
		// Go refuses. Don't mistake a malformed port for part of the host.
		name, port, _ := strings.Cut(hostport, ":")
		if strings.Trim(port, "0123456789") == "" && !unsafeHTTPHost(name) {
			host = name
		}
	}
	if host == "" || isLocalHTTPHost(host) {
		return "", false
	}
	return host, true
}

func unsafeHTTPHost(host string) bool {
	return strings.IndexFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0
}

func isLocalHTTPHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	addr, ok := curlIPv4(host)
	return ok && (addr.IsLoopback() || addr.IsUnspecified())
}

// curlIPv4 reads curl's legacy one- to four-part IPv4 literals. Each leading
// part occupies one byte; the last part fills the remaining bytes.
func curlIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var packed uint64
	for i, part := range parts {
		base := 10
		if len(part) >= 2 && strings.EqualFold(part[:2], "0x") {
			base, part = 16, part[2:]
		} else if len(part) > 1 && part[0] == '0' {
			base, part = 8, part[1:]
		}
		bits := 8
		if i == len(parts)-1 {
			bits = 8 * (5 - len(parts))
		}
		n, err := strconv.ParseUint(part, base, bits)
		if err != nil {
			return netip.Addr{}, false
		}
		packed = packed<<bits | n
	}
	return netip.AddrFrom4([4]byte{byte(packed >> 24), byte(packed >> 16), byte(packed >> 8), byte(packed)}), true
}
