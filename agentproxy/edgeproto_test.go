package agentproxy

import (
	"strings"
	"testing"
)

func TestParseEdgeReadiness(t *testing.T) {
	const direct = "https://api.example.test"
	const leased = "http://127.0.0.1:4321"
	ready := FormatEdgeReady(42, 1234)
	upstream := FormatEdgeUpstream(leased)
	if ready != "READY pid=42 port=1234\n" || upstream != "UPSTREAM http://127.0.0.1:4321\n" {
		t.Fatalf("wire output changed: %q %q", ready, upstream)
	}
	directRoute := EdgeReadinessExpect{PID: 42, Upstream: direct}
	daemonRoute := EdgeReadinessExpect{PID: 42, Port: 1234, DaemonMode: true}
	for _, tc := range []struct {
		name, data string
		expect     EdgeReadinessExpect
		port       int
		upstream   string
		err        string
	}{
		{"direct with auto port", ready, directRoute, 1234, direct, ""},
		{"leased with fixed port", ready + upstream, daemonRoute, 1234, leased, ""},
		{"unfinished readiness", strings.TrimSuffix(ready, "\n"), directRoute, 0, "", ""},
		{"unfinished upstream", ready + strings.TrimSuffix(upstream, "\n"), daemonRoute, 0, "", ""},
		{"malformed readiness", "not ready\n", directRoute, 0, "", "proxy gave an invalid readiness line"},
		{"wrong pid", FormatEdgeReady(41, 1234), directRoute, 0, "", "proxy gave an invalid readiness line"},
		{"zero port", FormatEdgeReady(42, 0), directRoute, 0, "", "proxy gave an invalid readiness line"},
		{"port overflow", FormatEdgeReady(42, 65536), directRoute, 0, "", "proxy gave an invalid readiness line"},
		{"wrong fixed port", FormatEdgeReady(42, 1235), daemonRoute, 0, "", "proxy gave an invalid readiness line"},
		{"wrong upstream prefix", ready + leased + "\n", daemonRoute, 0, "", "proxy gave an invalid upstream line"},
		{"malformed upstream", ready + FormatEdgeUpstream("://broken"), daemonRoute, 0, "", "proxy gave an invalid upstream line"},
		{"missing upstream host", ready + FormatEdgeUpstream("/relative"), daemonRoute, 0, "", "proxy gave an invalid upstream line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, upstream, complete, err := ParseEdgeReadiness([]byte(tc.data), tc.expect)
			var errText string
			if err != nil {
				errText = err.Error()
			}
			if port != tc.port || upstream != tc.upstream || complete != (tc.port != 0) || errText != tc.err {
				t.Fatalf("readiness = (%d, %q, %t, %v), want (%d, %q, %t, %q)", port, upstream, complete, err, tc.port, tc.upstream, tc.port != 0, tc.err)
			}
		})
	}
}
