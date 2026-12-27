package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestInstallCommandRegistered(t *testing.T) {
	run, ok := commands["install"]
	if !ok || run == nil {
		t.Fatal("commands map does not register install")
	}
	usageLine := usage()
	found := false
	for _, word := range strings.Split(strings.TrimPrefix(usageLine, "usage: ccmorph-core "), "|") {
		if word == "install" {
			found = true
		}
	}
	if !found {
		t.Fatalf("usage() = %q, want install listed as a command", usageLine)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallCommandRegisteredDispatchHelper$")
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_INSTALL_DISPATCH=1")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("dispatch child err = %v, output = %q", err, out)
	}
	if exitErr.ExitCode() != 2 {
		t.Errorf("dispatch child exit = %d, want 2; output = %q", exitErr.ExitCode(), out)
	}
	const wantErr = "ccmorph install: unknown argument \"--bogus\"\n"
	if string(out) != wantErr {
		t.Errorf("dispatch child output = %q, want %q", out, wantErr)
	}
}

func TestInstallCommandRegisteredDispatchHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_INSTALL_DISPATCH") != "1" {
		return
	}
	commands["install"]([]string{"--bogus"})
}
