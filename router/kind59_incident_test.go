package router

import "testing"

// TestKind59StaleSwitchUsesTheEdgeRoute replays the 2026-11-24 incident (#1187,
// kind 59): the switch file names a profile that was once switched in, and the
// edge has published nothing saying it still serves it — the proxy fell back to
// its route the moment the handoff was gone, while the router's ported reader
// still answered the word and built aliases from a profile no longer served.
// The hook's answer must be the route this session's proxy will actually serve.
// Portable by design: hookEnv, edgeSession and SessionProfile are the calls as
// they stood at the incident commit 274bb5c, where this assertion fails with
// got "switched_in" — red there and at the pinned base, green on the branch
// that reads the word through the edge owner and requires the held evidence.
func TestKind59StaleSwitchUsesTheEdgeRoute(t *testing.T) {
	root := hookEnv(t, true)
	// The global switch word names a valid profile, and an edge record holds
	// this session's proxy port under the route llmgate. No handoff waits and
	// no proxy has published holding switched_in: the word is stale.
	edgeSession(t, root, "switched_in", map[string]int{"llmgate": 47670})
	if got, want := SessionProfile(), "llmgate"; got != want {
		t.Fatalf("got %q, want %q: kind 59: the router trusted a switch word without the proxy's endpoint evidence; fix: use agentproxy's switch selection and require this edge's acknowledged hold before using switched-profile aliases", got, want)
	}
}
