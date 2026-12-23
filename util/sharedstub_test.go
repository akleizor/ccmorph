package util

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

var (
	stubOnce sync.Once
	stubDir  string
	stubErr  error
)

// testCurlStubDir returns the directory holding the one curl stub executable this
// test binary shares. A freshly written executable pays the OS first-exec check
// (~300 ms on macOS), so each stub is a small script that sources the snippet
// named by CCMORPH_TEST_CURL_BODY; tests rewrite that snippet instead of writing
// a new executable per call.
func testCurlStubDir(t *testing.T) string {
	t.Helper()
	stubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ccmorph-test-curl-")
		if err != nil {
			stubErr = err
			return
		}
		path := filepath.Join(dir, "curl")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n. \"$CCMORPH_TEST_CURL_BODY\"\n"), 0o755); err != nil {
			stubErr = err
			return
		}
		stubDir = dir
	})
	if stubErr != nil {
		t.Fatal(stubErr)
	}
	return stubDir
}

func cleanupCurlStub() {
	if stubDir != "" {
		os.RemoveAll(stubDir)
	}
}
