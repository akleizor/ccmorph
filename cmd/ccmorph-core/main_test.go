package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

func TestMain(m *testing.M) {
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Exit(m.Run())
}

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

func TestRetiredRCVerbsAreRejected(t *testing.T) {
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	for _, tc := range []struct {
		verb string
		args []string
		in   string
	}{
		{verb: "rc-conf", args: []string{"demo", "type"}},
		{verb: "rc-probe", args: []string{strconv.Itoa(os.Getpid())}},
		{verb: "rc-bridge-refusal", args: []string{"demo"}},
		{verb: "rc-edge-name", in: "gw"},
		{verb: "rc-safe-part", in: "gw"},
		{verb: "rc-start-tag", args: []string{"x"}},
		{verb: "rc-route-edge", args: []string{t.TempDir()}, in: "gw"},
		{verb: "rc-switch-edge", args: []string{t.TempDir()}},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			argv := append([]string{tc.verb}, tc.args...)
			if got := util.Main(argv, strings.NewReader(tc.in), io.Discard, io.Discard); got != 2 {
				t.Errorf("util.Main(%q) = %d, want 2 (retired verb)", argv, got)
			}
		})
	}
}
