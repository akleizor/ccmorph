package rc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
)

func TestTicketOrderAndOvertaken(t *testing.T) {
	ctx := context.Background()
	bridge := filepath.Join(t.TempDir(), "bridge")
	word := agentproxy.InferencePath(bridge)

	t1, err := TakeTicket(ctx, word)
	if err != nil || t1 != 1 {
		t.Fatalf("first TakeTicket = (%d, %v), want (1, nil)", t1, err)
	}
	t2, err := TakeTicket(ctx, word)
	if err != nil || t2 != 2 {
		t.Fatalf("second TakeTicket = (%d, %v), want (2, nil)", t2, err)
	}

	// Verify exact Python-compatible .inference.seq JSON format.
	seqBytes, err := os.ReadFile(filepath.Join(bridge, ".inference.seq"))
	if err != nil {
		t.Fatalf("read .inference.seq: %v", err)
	}
	var seq map[string]int
	if err := json.Unmarshal(seqBytes, &seq); err != nil {
		t.Fatalf("unmarshal .inference.seq: %v", err)
	}
	if seq["next"] != 3 || seq["landed"] != 0 {
		t.Fatalf(".inference.seq = %v, want next=3 landed=0", seq)
	}

	// Later ticket lands first.
	ok, err := LandWord(ctx, "newer", t2, word)
	if err != nil || !ok {
		t.Fatalf("LandWord(t2) = (%v, %v), want (true, nil)", ok, err)
	}
	over, err := Overtaken(ctx, t1, word)
	if err != nil || !over {
		t.Fatalf("Overtaken(t1) = (%v, %v), want (true, nil)", over, err)
	}
	over2, err := Overtaken(ctx, t2, word)
	if err != nil || over2 {
		t.Fatalf("Overtaken(t2) = (%v, %v), want (false, nil)", over2, err)
	}

	// Earlier ticket must not overwrite the newer word.
	ok, err = LandWord(ctx, "older", t1, word)
	if err != nil || ok {
		t.Fatalf("LandWord(t1) = (%v, %v), want (false, nil)", ok, err)
	}
	if got := ReadInference(word); got != "newer" {
		t.Fatalf("ReadInference after overtaken LandWord = %q, want newer", got)
	}

	// Shared vs session semantics via Land: nil ticket writes session file directly
	// without touching shared inference or its ticket ledger.
	sess, err := SessionInferencePath(bridge, "cse_01SESSION")
	if err != nil {
		t.Fatalf("SessionInferencePath: %v", err)
	}
	ok, err = Land(ctx, "session-only", nil, sess)
	if err != nil || !ok {
		t.Fatalf("Land(session, nil) = (%v, %v), want (true, nil)", ok, err)
	}
	if got := ReadInference(sess); got != "session-only" {
		t.Fatalf("ReadInference(session) = %q, want session-only", got)
	}
	if got := ReadInference(word); got != "newer" {
		t.Fatalf("shared word changed to %q, want newer", got)
	}
}

func TestTicketSymlinkDotDotParentWritesInLockedDir(t *testing.T) {
	ctx := context.Background()
	// Regression for symlinked path override ("link/../state"): the flock and
	// atomic temp/rename must target the OS-resolved directory (actual/state),
	// not the lexically collapsed sibling (root/state).
	root := t.TempDir()
	actualChild := filepath.Join(root, "actual", "child")
	if err := os.MkdirAll(actualChild, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(actualChild, filepath.Join(root, "link")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	word := root + "/link/../state/profiles/.rc-bridge/inference"

	ticket, err := TakeTicket(ctx, word)
	if err != nil || ticket != 1 {
		t.Fatalf("TakeTicket = (%d, %v), want (1, nil)", ticket, err)
	}
	ok, err := LandWord(ctx, "codex", ticket, word)
	if err != nil || !ok {
		t.Fatalf("LandWord = (%v, %v), want (true, nil)", ok, err)
	}

	realBridge := filepath.Join(root, "actual", "state", "profiles", ".rc-bridge")
	for _, name := range []string{"inference", ".inference.seq", ".inference.lock"} {
		if _, err := os.Stat(filepath.Join(realBridge, name)); err != nil {
			t.Errorf("expected %s in OS-resolved dir %s: %v", name, realBridge, err)
		}
	}
	wrongDir := filepath.Join(root, "state")
	if _, err := os.Stat(wrongDir); !os.IsNotExist(err) {
		t.Errorf("lexically collapsed dir %s should not exist (err=%v)", wrongDir, err)
	}
	if got := ReadInference(word); got != "codex" {
		t.Fatalf("ReadInference = %q, want codex", got)
	}
}

func TestTicketConcurrentTakeAndLand(t *testing.T) {
	ctx := context.Background()
	word := agentproxy.InferencePath(filepath.Join(t.TempDir(), "bridge"))

	const n = 24
	tickets := make(chan int, n)
	errs := make(chan error, n*2)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tk, err := TakeTicket(ctx, word)
			if err != nil {
				errs <- err
				return
			}
			tickets <- tk
		}()
	}
	wg.Wait()
	close(tickets)

	seen := make(map[int]bool, n)
	for tk := range tickets {
		if seen[tk] {
			t.Fatalf("duplicate ticket %d", tk)
		}
		seen[tk] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d unique tickets, want %d", len(seen), n)
	}

	// Land tickets in reverse order: ticket n lands, all smaller tickets are overtaken.
	if ok, err := LandWord(ctx, "winner", n, word); err != nil || !ok {
		t.Fatalf("LandWord(%d) = (%v, %v), want (true, nil)", n, ok, err)
	}
	for tk := 1; tk < n; tk++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ok, err := LandWord(ctx, "loser", id, word)
			if err != nil {
				errs <- err
				return
			}
			if ok {
				errs <- os.ErrInvalid
			}
		}(tk)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ticket error: %v", err)
	}
	if got := ReadInference(word); got != "winner" {
		t.Fatalf("ReadInference = %q, want winner", got)
	}
}

func TestSwitchLockSerializes(t *testing.T) {
	ctx := context.Background()
	bridge := filepath.Join(t.TempDir(), "bridge")
	unlock1, err := SwitchLock(ctx, bridge)
	if err != nil {
		t.Fatalf("SwitchLock 1: %v", err)
	}
	if _, err := os.Stat(SwitchLockPath(bridge)); err != nil {
		t.Fatalf(".switch.lock missing: %v", err)
	}

	acquired := make(chan func() error, 1)
	errs := make(chan error, 1)
	go func() {
		u, err := SwitchLock(ctx, bridge)
		if err != nil {
			errs <- err
			return
		}
		acquired <- u
	}()

	// Contender must stay blocked until unlock1 releases the flock.
	select {
	case u := <-acquired:
		_ = u()
		t.Fatal("second SwitchLock acquired while first still held")
	case err := <-errs:
		t.Fatalf("second SwitchLock error: %v", err)
	default:
	}

	if err := unlock1(); err != nil {
		t.Fatalf("unlock 1: %v", err)
	}
	select {
	case u2 := <-acquired:
		if err := u2(); err != nil {
			t.Fatalf("unlock 2: %v", err)
		}
	case err := <-errs:
		t.Fatalf("second SwitchLock error after unlock: %v", err)
	}
}

func TestSwitchLockAndTicketCancelOnContext(t *testing.T) {
	bridge := filepath.Join(t.TempDir(), "bridge")

	t.Run("SwitchLock", func(t *testing.T) {
		unlock, err := SwitchLock(context.Background(), bridge)
		if err != nil {
			t.Fatalf("SwitchLock holder: %v", err)
		}
		defer unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			u, err := SwitchLock(ctx, bridge)
			if u != nil {
				_ = u()
			}
			done <- err
		}()

		time.Sleep(40 * time.Millisecond)
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("SwitchLock err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("SwitchLock ignored context cancellation while .switch.lock was held")
		}
	})

	t.Run("TakeTicket", func(t *testing.T) {
		word := agentproxy.InferencePath(bridge)
		lockPath, _, err := wordPaths(word)
		if err != nil {
			t.Fatalf("wordPaths: %v", err)
		}
		f, err := openFlock(context.Background(), lockPath)
		if err != nil {
			t.Fatalf("openFlock holder: %v", err)
		}
		defer releaseFlock(f)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := TakeTicket(ctx, word)
			done <- err
		}()

		time.Sleep(40 * time.Millisecond)
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("TakeTicket err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TakeTicket ignored context cancellation while .inference.lock was held")
		}
	})
}

func TestWordLockBoundsDeadlineFreeAcquire(t *testing.T) {
	word := agentproxy.InferencePath(t.TempDir())
	lockPath, _, err := wordPaths(word)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := openFlock(context.Background(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFlock(holder)

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		err := withWordLock(ctx, word, func(string) error {
			t.Fatal("entered word lock while holder was active")
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), lockPath) {
			t.Fatalf("withWordLock error = %v, want deadline error naming %s", err, lockPath)
		}
	})
}
