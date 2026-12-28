package rc

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeAdapterTestCore(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "core")
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatalf("write fake core %s: %v", path, err)
	}
	return path
}

func fakeAdapterExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return exe
}

func TestAdapterSessionFromRuntime(t *testing.T) {
	var reported bytes.Buffer
	rt := &Runtime{
		Stderr:    &reported,
		StateRoot: func() string { return "state-root" },
	}
	sess := NewAdapterSession(rt)
	if sess.StateRoot != "state-root" {
		t.Fatalf("NewAdapterSession fields = %+v", sess)
	}
	sess.Report("ccmorph-rc: test report")
	if reported.String() != "ccmorph-rc: test report\n" {
		t.Fatalf("NewAdapterSession Report wrote %q", reported.String())
	}
	if empty := NewAdapterSession(nil); empty.StateRoot != "" || empty.Report != nil {
		t.Fatalf("NewAdapterSession(nil) = %+v, want zero session", empty)
	}
}

func TestProviderDirectEndpoint(t *testing.T) {
	stateRoot := t.TempDir()
	writeTestFile(t, filepath.Join(stateRoot, "prov.conf"), "type=provider\nprovider=plaindemo\nmodel=claude-plain\n")
	writeTestFile(t, filepath.Join(stateRoot, "sub.conf"), "type=sub\nemail=dev@example.com\n")
	const endpoint = "https://api.example.test/anthropic"
	var reported []string
	sess := &AdapterSession{
		StateRoot: stateRoot,
		Report: func(line string) {
			reported = append(reported, line)
		},
	}
	routeEnv := map[string]string{"ANTHROPIC_BASE_URL": endpoint}

	gotEndpoint, direct, err := sess.ProviderEndpoint("prov", routeEnv)
	if err != nil {
		t.Fatalf("ProviderEndpoint(prov): %v", err)
	}
	if gotEndpoint != endpoint || !direct {
		t.Fatalf("ProviderEndpoint(prov) = (%q, %v), want (%q, true)", gotEndpoint, direct, endpoint)
	}

	gotEndpoint, direct, err = sess.ProviderEndpoint("sub", routeEnv)
	if err != nil {
		t.Fatalf("ProviderEndpoint(sub): %v", err)
	}
	if gotEndpoint != "" || direct {
		t.Fatalf("ProviderEndpoint(sub) = (%q, %v), want empty non-direct", gotEndpoint, direct)
	}
	if len(reported) != 0 {
		t.Fatalf("valid profiles reported errors: %q", reported)
	}
}

func TestProviderMissingEndpoint(t *testing.T) {
	stateRoot := t.TempDir()
	writeTestFile(t, filepath.Join(stateRoot, "prov.conf"), "type=provider\nprovider=plaindemo\n")
	sess := &AdapterSession{StateRoot: stateRoot}
	for _, routeEnv := range []map[string]string{
		nil,
		{"ANTHROPIC_BASE_URL": ""},
	} {
		endpoint, direct, err := sess.ProviderEndpoint("prov", routeEnv)
		if err == nil || !strings.Contains(err.Error(), "profile 'prov' has no endpoint") {
			t.Fatalf("ProviderEndpoint(prov, %v) error = %v, want missing endpoint refusal", routeEnv, err)
		}
		if endpoint != "" || !direct {
			t.Fatalf("ProviderEndpoint(prov, %v) = (%q, %v), want empty direct", routeEnv, endpoint, direct)
		}
	}
}
