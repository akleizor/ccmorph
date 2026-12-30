package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func TestProviderLoginSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_PROVIDER_LOGIN_SIGNAL") != "1" {
		return
	}
	dir := os.Getenv("CCMORPH_DIR")
	if !(&addWizard{env: &runtimeEnv{dir: dir, profileDirs: filepath.Join(dir, "profiles")}}).providerLogin("p", "codex") {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestProviderLoginCleansUpTempDirAndChildOnSignals(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		pgrp bool
	}{
		{"direct-SIGTERM", syscall.SIGTERM, false}, {"direct-SIGINT", syscall.SIGINT, false},
		{"direct-SIGHUP", syscall.SIGHUP, false}, {"direct-SIGQUIT", syscall.SIGQUIT, false},
		{"group-SIGINT", syscall.SIGINT, true}, {"group-SIGTERM", syscall.SIGTERM, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binDir, stateDir, tmpRoot, ready := filepath.Join(root, "bin"), filepath.Join(root, "state"), filepath.Join(root, "tmp"), filepath.Join(root, "login.pid")
			mustMkdirs(t, stateDir, tmpRoot)
			mustWrite(t, filepath.Join(binDir, "cliproxyapi"), "#!/bin/sh\necho $$ > "+strconv.Quote(ready)+"\nexec sleep 300\n", 0o700)
			runSignalCase(t, sigRun{
				helper: "TestProviderLoginSignalHelper", phase: "providerLogin " + tc.name,
				env:      []string{"CCMORPH_TEST_PROVIDER_LOGIN_SIGNAL=1", "CCMORPH_DIR=" + stateDir, "TMPDIR=" + tmpRoot, "PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH")},
				pidFiles: []string{ready}, glob: filepath.Join(tmpRoot, "ccmorph-login-*"),
			}, tc.sig, tc.pgrp)
		})
	}
}
