package agentproxy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestEdgeSessionProfileUsesTheOwnersSelectionAndHeldEvidence pins the hook's
// read-only view of the edge's switch (#1187): the word comes from the same
// selection the proxy routes by — this session's own word, else the shared
// switch — and a name is believed only on the evidence the proxy itself
// publishes: held.<pid>.json naming this edge's pid, its current start and a
// nonempty handoff id. The 2026-11-24 incident was a second reader believing
// the word alone (kind 59); every "want the route" row below is that mistake's
// answer refused. No live provider: positive identity is this test process,
// its start read by ProcStarted, and the snapshots written by PublishHeld.
func TestEdgeSessionProfileUsesTheOwnersSelectionAndHeldEvidence(t *testing.T) {
	me := os.Getpid()
	myStart, ok := ProcStarted(me)
	if !ok {
		t.Fatalf("this process's own start cannot be read; the held-evidence cases cannot mean anything")
	}
	const port = 47670 // never bound: it is only ever named in a record and in env

	rec := func(t *testing.T, path, body string) {
		t.Helper()
		write(t, path, []byte(body))
	}
	bridgeIn := func(t *testing.T, dir string) string {
		t.Helper()
		bridge := filepath.Join(dir, "profiles", ".rc-bridge")
		if err := os.MkdirAll(filepath.Join(bridge, "edges"), 0o700); err != nil {
			t.Fatal(err)
		}
		return bridge
	}
	// fixture plants the standard bridge: route llmgate holds the port, its
	// edge is this live process, and the shared word is word (absent when "").
	fixture := func(t *testing.T, dir, word string) string {
		t.Helper()
		b := bridgeIn(t, dir)
		rec(t, filepath.Join(b, "edges", "llmgate.json"), fmt.Sprintf(`{"pid":%d,"port":%d}`, me, port))
		if word != "" {
			rec(t, filepath.Join(b, "inference"), word+"\n")
		}
		return b
	}
	sessionsDir := func(t *testing.T, b string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(b, "sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// publish is this bridge's edge proxy (pid me, start myStart) publishing
	// the words it holds; PublishHeld is the owner's own writer.
	publish := func(t *testing.T, b string, words map[string]string) {
		t.Helper()
		e := NewEdge(&Edge{Inference: filepath.Join(b, "inference"), Parent: me, ParentStarted: myStart})
		e.handoffs.mu.Lock()
		for w, id := range words {
			e.handoffs.held[w] = id
		}
		e.handoffs.mu.Unlock()
		if err := e.PublishHeld(); err != nil {
			t.Fatal(err)
		}
	}
	// heldBy writes held.<pid>.json by hand: evidence a proxy never published.
	heldBy := func(t *testing.T, b string, pid int, body string) {
		t.Helper()
		rec(t, filepath.Join(b, fmt.Sprintf("held.%d.json", pid)), body)
	}
	held := func(t *testing.T, b string, body string) { heldBy(t, b, me, body) }

	for _, c := range []struct {
		name     string
		evidence string
		give     func(t *testing.T, dir string) string
		session  string
		want     string
		after    func(t *testing.T, b string)
	}{
		{
			name: "shared route word", evidence: "switch word 'route', one edge record",
			give: func(t *testing.T, dir string) string { return fixture(t, dir, "route") },
			want: "llmgate",
		},
		{
			name: "shared account word", evidence: "switch word 'account'",
			give: func(t *testing.T, dir string) string { return fixture(t, dir, "account") },
			want: "acct",
		},
		{
			name: "no switch file", evidence: "the default answer",
			give: func(t *testing.T, dir string) string { return fixture(t, dir, "") },
			want: "llmgate",
		},
		{
			name: "malformed word", evidence: "a word no switch accepts",
			give: func(t *testing.T, dir string) string { return fixture(t, dir, "not a word!") },
			want: "llmgate",
		},
		{
			name: "named word with no published hold", evidence: "the stale word: switched in on disk, held by nobody",
			give: func(t *testing.T, dir string) string { return fixture(t, dir, "there") },
			want: "llmgate",
		},
		{
			name: "named word the edge published", evidence: "held record with a nonempty handoff id",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				publish(t, b, map[string]string{"there": "h-1"})
				return b
			},
			want: "there",
		},
		{
			name: "empty snapshot after the edge restarted", evidence: "the proxy's own held record, holding nothing",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				publish(t, b, nil)
				return b
			},
			want: "llmgate",
		},
		{
			name: "snapshot names another edge", evidence: "held record whose edge is not the port's pid",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, fmt.Sprintf(`{"edge":%d,"edge_started":%q,"profiles":{"there":"h"}}`, me+1, myStart))
				return b
			},
			want: "llmgate",
		},
		{
			name: "snapshot names an earlier start", evidence: "a recycled pid's old proxy still claiming the hold",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, fmt.Sprintf(`{"edge":%d,"edge_started":"an earlier start","profiles":{"there":"h"}}`, me))
				return b
			},
			want: "llmgate",
		},
		{
			name: "snapshot without a start it could name", evidence: "edge_started absent: a proxy predating handoffs that name starts",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, fmt.Sprintf(`{"edge":%d,"profiles":{"there":"h"}}`, me))
				return b
			},
			want: "llmgate",
		},
		{
			name: "no readable start for the record's pid", evidence: "a held record for a number no live process holds",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), fmt.Sprintf(`{"pid":%d,"port":%d}`, 2147483647, port))
				rec(t, filepath.Join(b, "inference"), "there\n")
				heldBy(t, b, 2147483647, `{"edge":2147483647,"edge_started":"whatever","profiles":{"there":"h"}}`)
				return b
			},
			want: "llmgate",
		},
		{
			name: "malformed held record", evidence: "bytes that are not the snapshot's shape",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, "not json at all")
				return b
			},
			want: "llmgate",
		},
		{
			name: "empty handoff id", evidence: "a profiles entry that acknowledges nothing",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, fmt.Sprintf(`{"edge":%d,"edge_started":%q,"profiles":{"there":""}}`, me, myStart))
				return b
			},
			want: "llmgate",
		},
		{
			name: "handoff id that is not a string", evidence: "a snapshot number where the contract names a string",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				held(t, b, fmt.Sprintf(`{"edge":%d,"edge_started":%q,"profiles":{"there":42}}`, me, myStart))
				return b
			},
			want: "llmgate",
		},
		{
			name: "pending handoff never acknowledged", evidence: "switch-<profile>.json waiting with no proxy having taken it",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				body, _ := json.Marshal(map[string]any{"upstream": "http://127.0.0.1:60999", "key": "k", "id": "h", "edge": me, "edge_started": myStart})
				rec(t, filepath.Join(b, "switch-there.json"), string(body))
				return b
			},
			want: "llmgate",
			after: func(t *testing.T, b string) {
				if _, err := os.Stat(filepath.Join(b, "switch-there.json")); err != nil {
					t.Errorf("the hook's view took or removed the pending handoff: %v — it must read only", err)
				}
			},
		},
		{
			name: "session word by its literal id", evidence: "sessions/s1 says route while the shared word says account",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "account")
				sessionsDir(t, b)
				rec(t, filepath.Join(b, "sessions", "s1"), "route\n")
				return b
			},
			session: "s1", want: "llmgate",
		},
		{
			name: "session word by its derived id", evidence: "sessions/cse_mine says account while the shared word says route",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "route")
				sessionsDir(t, b)
				rec(t, filepath.Join(b, "sessions", "cse_mine"), "account\n")
				return b
			},
			session: headerID("cse_mine"), want: "acct",
		},
		{
			name: "unrelated session falls back to the shared word", evidence: "no file for this session; shared word account",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "account")
				sessionsDir(t, b)
				rec(t, filepath.Join(b, "sessions", "s1"), "route\n")
				return b
			},
			session: "s9", want: "acct",
		},
		{
			name: "invalid session id answers the shared word", evidence: "a session id no file could be named by; shared word route",
			give:    func(t *testing.T, dir string) string { return fixture(t, dir, "route") },
			session: "../s1", want: "llmgate",
		},
		{
			name: "legacy record read by its file base", evidence: `edges/llmgate.json with no route field`,
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), fmt.Sprintf(`{"pid":%d,"port":%d}`, me, port))
				return b
			},
			want: "llmgate",
		},
		{
			name: "record under a root holding a bracket", evidence: "the glob quote keeps a user-spelled state root literal",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, filepath.Join(dir, "state[6"))
				rec(t, filepath.Join(b, "edges", "llmgate.json"), `{"pid":1,"port":47670}`)
				return b
			},
			want: "llmgate",
		},
		{
			name: "declared route that is not its own file base", evidence: "a case twin's name: the record names no edge here",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), `{"port":47670,"route":"other"}`)
				return b
			},
			want: "",
		},
		{
			name: "declared route that is not a name", evidence: `route "bad name!" cannot name an edge`,
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), `{"port":47670,"route":"bad name!"}`)
				return b
			},
			want: "",
		},
		{
			name: "legacy record with an unusable file base", evidence: "a base that could never be a route's name",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "weird name.json"), `{"port":47670}`)
				return b
			},
			want: "",
		},
		{
			name: "no record holds this port", evidence: "the only record names another port",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), `{"pid":1,"port":47100}`)
				return b
			},
			want: "",
		},
		{
			name: "a FIFO planted as the switch file", evidence: "a word-name a hook must never wait a reader for",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				p := filepath.Join(b, "inference")
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(p, 0o600); err != nil {
					t.Skipf("mkfifo here: %v", err)
				}
				return b
			},
			want: "llmgate",
		},
		{
			name: "a FIFO planted as the held record", evidence: "a hold-name a hook must never wait a reader for",
			give: func(t *testing.T, dir string) string {
				b := fixture(t, dir, "there")
				p := filepath.Join(b, fmt.Sprintf("held.%d.json", me))
				if err := syscall.Mkfifo(p, 0o600); err != nil {
					t.Skipf("mkfifo here: %v", err)
				}
				return b
			},
			want: "llmgate",
		},
		{
			name: "two records claim this port", evidence: "no winner may be picked between them",
			give: func(t *testing.T, dir string) string {
				b := bridgeIn(t, dir)
				rec(t, filepath.Join(b, "edges", "llmgate.json"), `{"pid":1,"port":47670}`)
				rec(t, filepath.Join(b, "edges", "other.json"), `{"pid":2,"port":47670}`)
				return b
			},
			want: "",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := c.give(t, t.TempDir())
			if got := EdgeSessionProfile(b, c.session, "acct", port); got != c.want {
				t.Errorf("kind 59: %s: EdgeSessionProfile = %q, want %q — evidence: %s; fix: read the words through agentproxy's switch selection and believe a named profile only on the edge's published hold (held.<pid>.json naming this edge, its current start and a nonempty handoff id), never on the word alone", c.name, got, c.want, c.evidence)
			}
			if c.after != nil {
				c.after(t, b)
			}
		})
	}
}

// TestEdgeRouteNamesTheOneEdgeHoldingThePort pins the exported lookup the
// router's edge-word comparison now shares: one usable record names the route,
// anything else names none.
func TestEdgeRouteNamesTheOneEdgeHoldingThePort(t *testing.T) {
	bridge := filepath.Join(t.TempDir(), ".rc-bridge")
	if err := os.MkdirAll(filepath.Join(bridge, "edges"), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := func(t *testing.T, base, body string) {
		t.Helper()
		write(t, filepath.Join(bridge, "edges", base), []byte(body))
	}
	rec(t, "llmgate.json", `{"pid":1,"port":47670}`)
	if got := EdgeRoute(bridge, 47670); got != "llmgate" {
		t.Errorf("one record holds the port: got %q, want llmgate — fix: keep the one port lookup in this package", got)
	}
	rec(t, "other.json", `{"pid":2,"port":47670}`)
	if got := EdgeRoute(bridge, 47670); got != "" {
		t.Errorf("two usable records claim the port and one was picked (%q): want no winner — fix: answer no route when the port's owner is ambiguous", got)
	}
	if got := EdgeRoute(bridge, 47100); got != "" {
		t.Errorf("no record holds the port: got %q, want \"\"", got)
	}
}
