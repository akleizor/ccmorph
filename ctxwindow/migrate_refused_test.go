package ctxwindow

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// One conf the launch syntax refuses must not stop the migration of every
// other profile: before, its parse error aborted Migrate, and through it every
// gated verb. The refused profile keeps its legacy data for the next run.
func TestMigrationSkipsARefusedConfAndMigratesTheRest(t *testing.T) {
	e := setup(t)
	legacy := filepath.Join(e.state, "model-registry")
	write(t, legacy, "a:m=300000\nb:m=400000\n")
	bCache := filepath.Join(e.root, ".claude-profiles/b/cache/context-window")
	write(t, bCache, "n\t200000\n")
	write(t, e.b, read(t, e.b)+"type=apikey\n") // a duplicate key: the launch refuses it

	var notes bytes.Buffer
	code, err := MigrateCtx(context.Background(), &notes)
	if err != nil || code != 0 {
		t.Fatalf("migrate = %d, %v; want 0, nil", code, err)
	}
	if !strings.Contains(notes.String(), "duplicate key 'type' in 'b'") {
		t.Fatalf("the refused conf is not named: %q", notes.String())
	}
	if got := window("a", "m").Window; got != 300000 {
		t.Fatalf("a valid profile was not migrated: %d", got)
	}
	for _, kept := range []string{legacy, bCache} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("the refused profile's legacy data must stay live: %v", err)
		}
	}
}

func TestMigrateCtxHonoursDeadlineOnHeldLock(t *testing.T) {
	e := setup(t)
	lockFile, err := os.OpenFile(filepath.Join(e.state, ".context-migration.lock"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var notes bytes.Buffer
	_, err = MigrateCtx(ctx, &notes)
	if err == nil || !strings.Contains(err.Error(), "context migration exceeded 30 seconds") {
		t.Fatalf("MigrateCtx err = %v, want timeout error", err)
	}
}
