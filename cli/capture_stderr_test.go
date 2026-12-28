package cli

import (
	"io"
	"os"
	"testing"
)

// captureStderr runs f with os.Stderr swapped for a pipe and returns what it
// printed, including anything f left unterminated.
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
