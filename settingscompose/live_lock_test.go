package settingscompose

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// #939: with a live session of the profile holding the live lock shared, the
// projection still writes the generated settings its policy requires — a launch
// must start with them — and leaves the layer, its guarded whole-file write,
// exactly as it was.
func TestMaterializeUnderTheLiveLockKeepsThePolicyAndTheLayer(t *testing.T) {
	f := newFixture(t)
	f.linkPolicy(t, sandbox)
	layer := filepath.Join(f.profile, LayerFile)
	write(t, filepath.Join(f.profile, "settings.json"), `{"theme":"dark"}`)
	write(t, filepath.Join(f.profile, BaseFile), `{}`)
	write(t, layer, `{"effortLevel":"high"}`)
	lock := liveLockFor(f.profile)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := MainWithLiveWait([]string{"materialize", f.profile, "--canonical", f.canonical, "--saved", "{}"}, &stderr, nil, 0)
	if code != 0 {
		t.Fatalf("materialize under a live session: %d %s", code, stderr.String())
	}
	if got := string(settingsBytes(t, f)); !strings.Contains(got, "denyRead") {
		t.Fatalf("the generated settings lost the policy under a live session: %s", got)
	}
	if got, err := os.ReadFile(layer); err != nil || string(got) != `{"effortLevel":"high"}` {
		t.Fatalf("the layer changed under a live holder: %s (%v)", got, err)
	}
}

func TestTakeLiveLockSkipsASecondSharedHolder(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "profiles", "p")
	lock := liveLockFor(profile)
	held := openSharedLive(t, lock)
	other := openSharedLive(t, lock)

	start := time.Now()
	release, err := takeLiveLock(profile, held, time.Second)
	elapsed := time.Since(start)
	if release != nil {
		release()
	}
	if !errors.Is(err, errLiveBusy) {
		t.Fatalf("upgrade = %v, want errLiveBusy", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Errorf("upgrade took %v with LockWait %v; want under 200ms", elapsed, time.Second)
	}
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	probe, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("exclusive probe after failed upgrade = %v, want EWOULDBLOCK", err)
	}
}

func TestTakeLiveLockWithoutAHolderWaits(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "profiles", "p")
	other := openSharedLive(t, liveLockFor(profile))
	fd := int(other.Fd())
	unlocked := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { unlocked <- syscall.Flock(fd, syscall.LOCK_UN) })
	release, err := takeLiveLock(profile, nil, time.Second)
	if release != nil {
		defer release()
	}
	if unlockErr := <-unlocked; unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if err != nil {
		t.Fatalf("standalone lock did not wait for the shared holder: %v", err)
	}
}

func openSharedLive(t *testing.T, lock string) *os.File {
	t.Helper()
	f, err := paths.TakeLiveWithin(lock, syscall.LOCK_SH, paths.LockWait, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
