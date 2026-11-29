package util

import "testing"

func TestCurlIPv4(t *testing.T) {
	cases := map[string]string{
		"127.1": "127.0.0.1", "127.0.1": "127.0.0.1", "2130706433": "127.0.0.1",
		"0x7f000001": "127.0.0.1", "017700000001": "127.0.0.1", "0x7f.1": "127.0.0.1",
		"0x7F.0.0.1": "127.0.0.1", "0X7F.1": "127.0.0.1", "0177.0.0.1": "127.0.0.1", "127.000.000.001": "127.0.0.1",
		"127.0.0.0x1": "127.0.0.1", "127.256": "127.0.1.0", "10.1": "10.0.0.1", "0": "0.0.0.0",
		"255.16777215": "255.255.255.255", "4294967295": "255.255.255.255",
		"0x": "", "08": "", "1.2.3.4.5": "", "127..1": "", "256.1": "", "127.16777216": "",
		"4294967296": "", "+1": "", "1_0": "", "0b1": "", "0o7": "", "": "",
	}
	for input, want := range cases {
		t.Run(input, func(t *testing.T) {
			addr, ok := curlIPv4(input)
			if ok != (want != "") || addr.IsValid() != ok || (ok && addr.String() != want) {
				t.Fatalf("curlIPv4(%q) = (%s, %v), want %q", input, addr, ok, want)
			}
		})
	}
}

// TestPlainHTTPHost pins the one host predicate add and doctor share (GH-1086):
// the exact hostname a plaintext-transport warning may print, and silence for
// loopback http and for https. NO_PROXY is "everything exempt": the predicate
// asks whether the endpoint is away from this machine, never whether a proxy
// happens to reach it, so the environment's exemptions must not answer for it.
func TestPlainHTTPHost(t *testing.T) {
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
	type testCase struct {
		name string
		base string
		host string
		warn bool
	}
	cases := []testCase{
		// Remote http: the host alone, even where a login, port, path, query or
		// fragment rides along.
		{"lan-ipv4", "http://10.0.0.1:8080", "10.0.0.1", true},
		{"lan-ipv6", "http://[fd00::1]:8080", "fd00::1", true},
		{"userinfo-path-query-fragment", "http://login-canary:p%40ss@gw.example.invalid:8080/path-canary?x=query-canary#fragment-canary", "gw.example.invalid", true},
		{"raw-caret-userinfo", "http://login-canary:p^ss@10.0.0.1:8080", "10.0.0.1", true},
		{"raw-percent-userinfo", "http://login-canary:p%ss@10.0.0.1:8080", "10.0.0.1", true},
		{"raw-space-userinfo", "http://login-canary:p ss@10.0.0.1:8080", "10.0.0.1", true},
		{"at-in-path", "http://gw.example.invalid/p@th", "gw.example.invalid", true},
		{"remote-uppercase-scheme", "HTTP://10.0.0.1:8080", "10.0.0.1", true},

		// Loopback http is the local-gateway case: always silent.
		{"localhost-trailing-dot", "http://LOCALHOST.:8080", "", false},
		{"loopback-127-8", "http://127.42.0.9:8080", "", false},
		{"loopback-ipv6", "http://[::1]:8080", "", false},
		{"loopback-ipv6-scoped", "http://[::1%25lo0]:8080", "", false},
		{"loopback-ipv4-mapped", "http://[::ffff:127.42.0.9]:8080", "", false},
		{"loopback-recovered-userinfo", "http://login-canary:p^ss@127.0.0.1:8080", "", false},

		// https is encrypted; the remaining shapes name no HTTP host at all.
		{"https", "https://gw.example.invalid:8443", "", false},
		{"blank", "", "", false},
		{"hostless-authority", "http://user:pw@:8080", "", false},
		{"scheme-relative", "//gw.example.invalid:8080", "", false},
		{"invalid-port", "http://gw.example.invalid:bad/path-canary", "", false},
		{"invalid-authority-at-in-path", "http://gw.example.invalid:bad/p@th", "", false},
		{"curl-extra-slash", "http:///gw.example.invalid:8080", "gw.example.invalid", true},
		{"curl-too-many-slashes", "http:////gw.example.invalid:8080", "", false},
		{"raw-caret-and-at-in-path", "http://login-canary:p^ss@gw.example.invalid/p@th", "gw.example.invalid", true},
		{"at-in-query", "http://gw.example.invalid?next=@else.invalid", "gw.example.invalid", true},
		{"at-in-fragment", "http://gw.example.invalid#@else.invalid", "gw.example.invalid", true},
		{"raw-caret-and-at-in-query", "http://u:p^ss@gw.example.invalid?next=@else.invalid", "gw.example.invalid", true},
		{"raw-caret-and-at-in-fragment", "http://u:p^ss@gw.example.invalid#@else.invalid", "gw.example.invalid", true},
		{"escaped-remote-host", "http://u:p^ss@%31%30.0.0.1:8080/p@th", "10.0.0.1", true},
		{"escaped-remote-host-alone", "http://%31%30.0.0.1:8080", "10.0.0.1", true},
		{"remote-short-ipv4", "http://10.1:8080", "10.1", true},
		{"localhost-prefix", "http://localhost.evil.invalid:8080", "localhost.evil.invalid", true},
		{"localhost-without-label-boundary", "http://notlocalhost:8080", "notlocalhost", true},
		{"localhost-subdomain", "http://gw.localhost:8080", "", false},
		{"localhost-subdomain-case", "http://FOO.LocalHost:8080", "", false},
		{"localhost-subdomain-trailing-dot", "http://x.localhost.:8080", "", false},
		{"loopback-mapped-hex", "http://[::ffff:7f00:1]:8080", "", false},
		{"loopback-expanded-ipv6", "http://[0:0:0:0:0:0:0:1]:8080", "", false},
		{"loopback-trailing-dot", "http://127.0.0.1.:8080", "", false},
		{"loopback-escaped", "http://%31%32%37.0.0.1:8080", "", false},
		{"loopback-recovered-userinfo-and-path", "http://login-canary:p^ss@127.1:8080/p@th", "", false},
		{"unspecified-ipv4", "http://0.0.0.0:8080", "", false},
		{"unspecified-ipv6", "http://[::]:8080", "", false},
		{"unspecified-ipv4-mapped", "http://[::ffff:0.0.0.0]:8080", "", false},
		{"raw-hash-in-userinfo", "http://u:p#ss@10.0.0.1:8080", "", false},
		{"raw-slash-in-userinfo", "http://u:p/ss@10.0.0.1:8080", "", false},
		{"escaped-slash-in-host", "http://gw%2Fx.invalid:8080", "", false},
		{"escaped-at-in-host", "http://a%40b.invalid:8080", "", false},
		{"escaped-colon-in-host", "http://gw.invalid%3A8080", "", false},
		{"escaped-port", "http://%67w.invalid:%38%30", "", false},
		{"escaped-space-in-host", "http://gw.invalid%20/path", "", false},
		{"escaped-unicode-space-in-host", "http://gw%E2%80%83.invalid:8080", "", false},
		{"malformed-host-escape", "http://%zz.invalid:8080", "", false},
		{"ipv6-raw-zone", "http://[fe80::1234%en0]:8080", "fe80::1234", true},
		{"ipv6-escaped-zone-remote", "http://[fe80::1234%25en0]:8080", "fe80::1234", true},
		{"ipv6-raw-zone-trailing", "http://[fe80::1%en0:1]", "fe80::1", true},
		{"ipv6-raw-zone-odd-chars", "http://[fe80::1%e!n]:1", "fe80::1", true},
		{"loopback-ipv6-raw-zone", "http://[::1%lo0]:8080", "", false},
		{"host-go-refuses", "http://gw|x.invalid:8080", "gw|x.invalid", true},
		{"host-go-refuses-escaped", "http://gw%7Cx.invalid:8080", "gw|x.invalid", true},
		{"host-go-refuses-login-and-path", "http://login-canary:p^ss@gw|x.invalid:8080/p@th", "gw|x.invalid", true},
		{"unterminated-bracket", "http://[fe80::1234%en0:8080", "", false},
		{"host-control", "http://gw|x\x01.invalid:8080", "", false},
		{"host-space", "http://gw|x .invalid:8080", "", false},
	}
	for _, host := range []string{
		"127.1", "127.0.1", "2130706433", "0x7f000001", "017700000001",
		"0x7f.1", "0x7F.0.0.1", "0177.0.0.1", "127.000.000.001", "127.0.0.0x1", "127.256", "0",
	} {
		cases = append(cases, testCase{"local-ipv4-" + host, "http://" + host + ":8080", "", false})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host, warn := PlainHTTPHost(c.base)
			if host != c.host || warn != c.warn {
				t.Fatalf("PlainHTTPHost(%q) = (%q, %v), want (%q, %v)", c.base, host, warn, c.host, c.warn)
			}
		})
	}
}

func TestPlainHTTPHostMatrix(t *testing.T) {
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
	hosts := map[string]string{
		"10.0.0.1": "10.0.0.1", "gw.example.invalid": "gw.example.invalid", "[fd00::1]": "fd00::1",
		"[fe80::1234%en0]": "fe80::1234", "[fe80::1234%25en0]": "fe80::1234",
		"gw|x.invalid": "gw|x.invalid", "%31%30.0.0.1": "10.0.0.1",
		"127.0.0.1": "", "127.1": "", "0x7f.1": "", "localhost": "", "gw.localhost": "",
		"[::1]": "", "[::1%lo0]": "", "[::1%25lo0]": "", "[::ffff:127.0.0.1]": "",
		"0.0.0.0": "", "%31%32%37.0.0.1": "",
	}
	logins := []string{"", "login-canary@", "login-canary:p^ss@", "login-canary:p%ss@", "login-canary:p{x}@"}
	for spelling, want := range hosts {
		for _, login := range logins {
			for _, port := range []string{"", ":8080"} {
				for _, suffix := range []string{"", "/p@th", "?next=@else.invalid", "#@else.invalid"} {
					base := "http://" + login + spelling + port + suffix
					if host, warn := PlainHTTPHost(base); host != want || warn != (want != "") {
						t.Errorf("PlainHTTPHost(%q) = (%q, %t), want (%q, %t)", base, host, warn, want, want != "")
					}
				}
			}
		}
	}
}
