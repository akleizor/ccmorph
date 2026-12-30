package ui

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestFitCutsWholeCharacters(t *testing.T) {
	t.Parallel()
	if got := Fit("Sign-in method — demo", 18); got != "Sign-in method — …" {
		t.Fatalf("Fit = %q", got)
	}
	if got := Fit("short", 18); got != "short" {
		t.Fatalf("Fit = %q", got)
	}
}

// Fit ends on a whole word when one fits before the width, so a cut row never
// ends in half a word (#369); the space before the ellipsis stays, and a single
// long word still hard-cuts, because a narrower lie would be worse.
func TestFitEndsOnAWholeWord(t *testing.T) {
	t.Parallel()
	if got := Fit("install cliproxyapi", 12); got != "install …" {
		t.Fatalf("Fit = %q", got)
	}
	// The More sign-ins row's detail — the real one, whose names #366 made
	// too long for any 80-column budget — at the native menu's 60-cell detail
	// budget and the numbered list's 57: each cut lands after a whole name,
	// never inside one.
	if got := Fit(browserLoginsFixture+" (cliproxyapi)", 60); got != "Antigravity, Codex, Devin, Kimi For Coding (global), Kimi …" {
		t.Fatalf("Fit = %q", got)
	}
	if got := Fit(browserLoginsFixture+" (cliproxyapi)", 57); got != "Antigravity, Codex, Devin, Kimi For Coding (global), …" {
		t.Fatalf("Fit = %q", got)
	}
	if got := Fit("cliproxyapi", 6); got != "clipr…" {
		t.Fatalf("Fit = %q", got)
	}
}

func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	f()
	os.Stderr = old
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTTYGoneClosedPTYAndDevNull(t *testing.T) {
	master, slave, err := openTestPTY()
	if err != nil {
		if os.IsPermission(err) {
			t.Skipf("pty not permitted here: %v", err)
		}
		t.Fatalf("open pty: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	if ttyGone(slave) {
		t.Fatalf("ttyGone(open pty slave) = true, want false")
	}
	if err := master.Close(); err != nil {
		t.Fatalf("close pty master: %v", err)
	}
	if !ttyGone(slave) {
		t.Fatalf("ttyGone(pty slave after its master closed) = false, want true")
	}

	// The hangup seen from the other end: a master whose slave closed still
	// answers its termios ioctl, so only poll can see it.
	otherMaster, otherSlave, err := openTestPTY()
	if err != nil {
		t.Fatalf("open second pty: %v", err)
	}
	defer otherMaster.Close()
	if err := otherSlave.Close(); err != nil {
		t.Fatalf("close second pty slave: %v", err)
	}
	if !ttyGone(otherMaster) {
		t.Fatalf("ttyGone(pty master after its slave closed) = false, want true")
	}

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	if ttyGone(devNull) {
		t.Fatalf("ttyGone(%s) = true, want false", os.DevNull)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	if ttyGone(r) {
		t.Fatalf("ttyGone(pipe with its writer open) = true, want false")
	}
	w.Close()
	if ttyGone(r) {
		t.Fatalf("ttyGone(pipe with its writer closed) = true, want false")
	}

	regular, err := os.OpenFile(filepath.Join(t.TempDir(), "input"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open regular file: %v", err)
	}
	defer regular.Close()
	if ttyGone(regular) {
		t.Fatalf("ttyGone(regular file) = true, want false")
	}

	// A character device that is no terminal answers the termios ioctl with
	// another error: only EIO is a terminal that hung up.
	urandom, err := os.Open("/dev/urandom")
	if err != nil {
		t.Fatalf("open /dev/urandom: %v", err)
	}
	defer urandom.Close()
	if ttyGone(urandom) {
		t.Fatalf("ttyGone(/dev/urandom) = true, want false")
	}

}

const browserLoginsFixture = "Antigravity, Codex, Devin, Kimi For Coding (global), Kimi For Coding (China)"
