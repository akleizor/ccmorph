package agentproxy

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/akleizor/ccmorph/util/daemonclient"
)

func TestEdgeRecoversSwitchedLeaseAudit39(t *testing.T) {
	lost, nextLost := make(chan struct{}), make(chan struct{})
	firstReleased, nextReleased := make(chan struct{}), make(chan struct{})
	watchingNext, recoveryExited := make(chan struct{}), make(chan struct{})
	r := newEdgeRig(t, nil)
	first, requests, _ := stub(t, false, "", r.proof)
	firstLease := daemonclient.NewDaemonLease(0, "", lost, func() { close(firstReleased) })
	nextLease := daemonclient.NewDaemonLease(0, "", nextLost, func() { close(nextReleased) })
	firstAttempt := true // the recovery watcher starts only after the first acquisition
	r.e.handoffs.leaseFn = func(ctx context.Context, _, _ string) (string, lease, error) {
		if firstAttempt {
			firstAttempt = false
			return first.URL, firstLease, nil
		}
		if channelClosed(nextLost) {
			close(watchingNext)
			<-ctx.Done()
			close(recoveryExited)
			return "", nil, ctx.Err()
		}
		return r.otherU, nextLease, nil
	}
	t.Cleanup(r.e.Stop)
	r.e.Parent, r.e.ParentStarted = os.Getpid(), "audit-39"
	if status, _ := r.post(t, msgs, "", "", "sonnet", "direct route"); status != http.StatusOK {
		t.Fatalf("direct route: HTTP %d", status)
	}
	write(t, filepath.Join(r.bridge, "switch-gw.json"), audit39DaemonHandoff(r.e))
	r.word(t, "gw")
	if status, _ := r.post(t, msgs, "", "", "sonnet", "first lease"); status != http.StatusOK {
		t.Fatalf("first lease: HTTP %d", status)
	}
	if req := r.expect(t, requests, "first leased upstream"); req.key != "gw-key" {
		t.Fatalf("first leased upstream received key %q", req.key)
	}
	first.Close()
	close(lost)
	waitFor(t, "the recovered endpoint", func() bool {
		ep, ok := r.e.lookup("gw")
		return ok && ep.upstream == r.otherU
	})
	if status, _ := r.post(t, msgs, "", "", "sonnet", "recovered lease"); status != http.StatusOK {
		t.Fatalf("recovered lease: HTTP %d", status)
	}
	if req := r.expect(t, r.other, "recovered leased upstream"); req.key != "gw-key" {
		t.Fatalf("recovered leased upstream received key %q", req.key)
	}
	if got := heldProfiles(t, r.bridge, r.e.Parent)["gw"]; got != "h1" {
		t.Fatalf("recovery changed the held handoff ID to %v", got)
	}
	close(nextLost)
	waitFor(t, "the replacement lease watcher", func() bool { return channelClosed(watchingNext) })
	r.e.Stop()
	if !channelClosed(recoveryExited) {
		t.Fatal("edge shutdown returned before recovery exited")
	}
	assertLeaseReleased(t, firstReleased)
	assertLeaseReleased(t, nextReleased)
}

func TestEdgeDirectReplacementReleasesLeaseAudit39(t *testing.T) {
	e, bridge := proxyOf(t, 500, "audit-39")
	t.Cleanup(e.Stop)
	released := make(chan struct{})
	l := daemonclient.NewDaemonLease(0, "", make(chan struct{}), func() { close(released) })
	e.handoffs.leaseFn = func(_ context.Context, _, _ string) (string, lease, error) {
		return "http://127.0.0.1:1", l, nil
	}
	path := filepath.Join(bridge, "switch-gw.json")
	write(t, path, audit39DaemonHandoff(e))
	e.handoffs.take(e, "gw")
	if got := heldProfiles(t, bridge, e.Parent)["gw"]; got != "h1" {
		t.Fatalf("initial held ID = %v, want h1", got)
	}
	write(t, path, handoff("http://127.0.0.1:2", "direct-key", "h2", e.Parent, e.ParentStarted))
	e.handoffs.take(e, "gw")
	assertLeaseReleased(t, released)
	if got := heldProfiles(t, bridge, e.Parent)["gw"]; got != "h2" {
		t.Fatalf("replacement held ID = %v, want h2", got)
	}
}

func TestEdgeRemovesLostProfileFromHeldAudit39(t *testing.T) {
	e, bridge := proxyOf(t, 500, "audit-39")
	t.Cleanup(e.Stop)
	lost, released := make(chan struct{}), make(chan struct{})
	l := daemonclient.NewDaemonLease(0, "", lost, func() { close(released) })
	e.handoffs.leaseFn = func(_ context.Context, _, _ string) (string, lease, error) {
		select {
		case <-lost:
			return "", nil, os.ErrNotExist
		default:
			return "http://127.0.0.1:1", l, nil
		}
	}
	write(t, filepath.Join(bridge, "switch-gw.json"), audit39DaemonHandoff(e))
	e.handoffs.take(e, "gw")
	close(lost)
	waitFor(t, "the removed held profile", func() bool {
		_, held := heldProfiles(t, bridge, e.Parent)["gw"]
		return !held
	})
	if _, ok := e.lookup("gw"); ok {
		t.Fatal("the edge still routes to the lost profile")
	}
	assertLeaseReleased(t, released)
}

func TestEdgeCancelsStaleLeaseRecoveryAudit39(t *testing.T) {
	e, bridge := proxyOf(t, 500, "audit-39")
	t.Cleanup(e.Stop)
	lost, started, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	released := make(chan struct{})
	l := daemonclient.NewDaemonLease(0, "", lost, nil)
	late := daemonclient.NewDaemonLease(0, "", make(chan struct{}), func() { close(released) })
	e.handoffs.leaseFn = func(ctx context.Context, _, _ string) (string, lease, error) {
		select {
		case <-lost:
			close(started)
			<-ctx.Done()
			close(canceled)
			// A successful response can race with cancellation. The stale
			// result must be released, not installed over the new handoff.
			return "http://127.0.0.1:2", late, nil
		default:
			return "http://127.0.0.1:1", l, nil
		}
	}
	path := filepath.Join(bridge, "switch-gw.json")
	write(t, path, audit39DaemonHandoff(e))
	e.handoffs.take(e, "gw")
	close(lost)
	waitFor(t, "recovery to start", func() bool { return channelClosed(started) })
	const direct = "http://127.0.0.1:3"
	write(t, path, handoff(direct, "direct-key", "h2", e.Parent, e.ParentStarted))
	e.handoffs.take(e, "gw")
	waitFor(t, "replacement to cancel recovery", func() bool { return channelClosed(canceled) })
	e.Stop()
	assertLeaseReleased(t, released)
	if ep, ok := e.lookup("gw"); !ok || ep.upstream != direct {
		t.Fatal("stale recovery displaced the direct endpoint")
	}
}

func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func audit39DaemonHandoff(e *Edge) []byte {
	return []byte(`{"upstream":"http://127.0.0.1:1","key":"gw-key","daemon":true,"model":"leased-model","id":"h1","edge":` + itoa(e.Parent) + `,"edge_started":` + quote(e.ParentStarted) + `}`)
}

func assertLeaseReleased(t *testing.T, released <-chan struct{}) {
	t.Helper()
	select {
	case <-released:
	default:
		t.Fatal("daemon lease was not released")
	}
}
