package agentproxy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/akleizor/ccmorph/util/daemonclient"
)

func TestEdgeDaemonHandoffsAudit39(t *testing.T) {
	for _, mode := range []string{"recover", "direct", "lost", "stale"} {
		t.Run(mode, func(t *testing.T) {
			lost, nextLost, watching, exited, rel1, rel2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			l1, l2 := daemonclient.NewDaemonLease(0, "", lost, func() { close(rel1) }), daemonclient.NewDaemonLease(0, "", nextLost, func() { close(rel2) })
			r := newEdgeRig(t, nil)
			r.e.Parent, r.e.ParentStarted = os.Getpid(), "audit-39"
			path := filepath.Join(r.bridge, "switch-gw.json")
			srv, reqs, _ := stub(t, false, "", r.proof)
			t.Cleanup(func() { srv.Close(); r.e.Stop() })
			firstCall, held := true, any(nil) // recovery watcher starts only after the first acquisition
			r.e.handoffs.leaseFn = func(ctx context.Context, _, _ string) (string, lease, error) {
				switch {
				case firstCall:
					firstCall = false
					return srv.URL, l1, nil
				case mode == "recover" && !closed(nextLost):
					return r.otherU, l2, nil
				case mode == "lost":
					return "", nil, os.ErrNotExist
				}
				close(watching)
				<-ctx.Done()
				close(exited)
				if mode == "stale" {
					return "http://127.0.0.1:2", l2, nil // late success racing cancellation must be released
				}
				return "", nil, ctx.Err()
			}
			post := func(label string, ch chan got) {
				if s, _ := r.post(t, msgs, "", "", "sonnet", label); s != 200 || (ch != nil && r.expect(t, ch, label).key != "gw-key") {
					t.Fatalf("%s: HTTP %d or unexpected key", label, s)
				}
			}
			if mode == "recover" {
				post("direct", nil)
			}
			write(t, path, []byte(`{"upstream":"http://127.0.0.1:1","key":"gw-key","daemon":true,"model":"leased-model","id":"h1","edge":`+itoa(r.e.Parent)+`,"edge_started":`+quote(r.e.ParentStarted)+`}`))
			if mode == "recover" {
				r.word(t, "gw")
				post("first", reqs)
				srv.Close()
			} else {
				r.e.handoffs.take(r.e, "gw")
			}
			if mode == "direct" {
				before := heldProfiles(t, r.bridge, r.e.Parent)["gw"]
				write(t, path, handoff("http://127.0.0.1:2", "direct-key", "h2", r.e.Parent, r.e.ParentStarted))
				r.e.handoffs.take(r.e, "gw")
				if after := heldProfiles(t, r.bridge, r.e.Parent)["gw"]; before != "h1" || !closed(rel1) || after != "h2" {
					t.Fatalf("before=%v rel=%v after=%v", before, closed(rel1), after)
				}
				return
			}
			close(lost)
			if mode == "lost" {
				waitFor(t, "held removal", func() bool { _, ok := heldProfiles(t, r.bridge, r.e.Parent)["gw"]; return !ok })
				if _, ok := r.e.lookup("gw"); ok || !closed(rel1) {
					t.Fatalf("lookup=%v rel=%v", ok, closed(rel1))
				}
				return
			}
			if mode == "recover" {
				waitFor(t, "recovered endpoint", func() bool { ep, ok := r.e.lookup("gw"); return ok && ep.upstream == r.otherU })
				post("recovered", r.other)
				held = heldProfiles(t, r.bridge, r.e.Parent)["gw"]
				close(nextLost)
			}
			waitFor(t, "watcher", func() bool { return closed(watching) })
			if mode == "stale" {
				write(t, path, handoff("http://127.0.0.1:3", "direct-key", "h2", r.e.Parent, r.e.ParentStarted))
				r.e.handoffs.take(r.e, "gw")
				waitFor(t, "recovery cancel", func() bool { return closed(exited) })
			}
			r.e.Stop()
			ep, ok := r.e.lookup("gw")
			if !closed(exited) || !closed(rel2) || (mode == "recover" && (held != "h1" || !closed(rel1))) || (mode == "stale" && (!ok || ep.upstream != "http://127.0.0.1:3")) {
				t.Fatalf("mode=%s held=%v exited=%v rel1=%v rel2=%v ok=%v upstream=%q", mode, held, closed(exited), closed(rel1), closed(rel2), ok, ep.upstream)
			}
		})
	}
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
