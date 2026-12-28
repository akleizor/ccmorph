package rc

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func accountWriteProfile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(body), 0o600); err != nil {
		t.Fatalf("write profile %s: %v", name, err)
	}
}

func accountWantDiagnostic(t *testing.T, err error, message string) *DiagnosticError {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want diagnostic %q", message)
	}
	de, ok := err.(*DiagnosticError)
	if !ok {
		t.Fatalf("got %T (%v), want *DiagnosticError", err, err)
	}
	if de.Program != ProgramLauncher {
		t.Fatalf("program = %q, want %q", de.Program, ProgramLauncher)
	}
	want := "ccmorph-rc: " + message
	if de.Message != message || de.Error() != want {
		t.Fatalf("diagnostic = {%q %q}, want message %q", de.Program, de.Message, message)
	}
	if de.ExitCode() != RefusalExitCode || de.ExitCode() != 1 {
		t.Fatalf("ExitCode() = %d, want 1", de.ExitCode())
	}
	var out bytes.Buffer
	if _, err := de.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if out.String() != want+"\n" {
		t.Fatalf("WriteTo = %q, want %q", out.String(), want+"\n")
	}
	return de
}

func TestAccountCandidates(t *testing.T) {
	t.Run("sorted, nonfatal and secret-free", func(t *testing.T) {
		stateDir := t.TempDir()
		const apiSecret = "sk-ACCOUNT-API-SECRET"
		const brokenSecret = "sk-BROKEN-ACCOUNT-SECRET"
		accountWriteProfile(t, stateDir, "zeta", "type=sub\nemail=z@example.com\n")
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "route", "type=provider\nprovider=demo\n")
		accountWriteProfile(t, stateDir, "api", "type=apikey\napi_key="+apiSecret+"\nbase_url=https://example.invalid\n")
		accountWriteProfile(t, stateDir, "broken", "type=sub\nemail=b@example.com\napi_key="+brokenSecret+"\n")
		accountWriteProfile(t, stateDir, "badline", "type=sub\nemail=c@example.com\nnot-a-key-value\n")
		writeTestFile(t, filepath.Join(stateDir, "notes.txt"), "ignored\n")
		writeTestFile(t, filepath.Join(stateDir, "suffix.conf.bak"), "ignored\n")

		var reports []string
		got := AccountCandidates(stateDir, func(line string) { reports = append(reports, line) })
		want := []string{"alpha", "zeta"}
		if !slices.Equal(got, want) {
			t.Fatalf("AccountCandidates = %q, want %q", got, want)
		}
		if len(reports) != 2 {
			t.Fatalf("reports = %q, want two one-line diagnostics", reports)
		}
		joined := strings.Join(reports, "\n")
		for _, report := range reports {
			if !strings.HasPrefix(report, "ccmorph-rc: ") {
				t.Errorf("report lacks ccmorph-rc prefix: %q", report)
			}
		}
		if !strings.Contains(joined, "broken") || !strings.Contains(joined, "badline") {
			t.Fatalf("reports do not name both damaged profiles: %q", reports)
		}
		if strings.Contains(joined, apiSecret) || strings.Contains(joined, brokenSecret) {
			t.Fatalf("reports leaked a secret: %q", reports)
		}

		if gotNil := AccountCandidates(stateDir, nil); !slices.Equal(gotNil, want) {
			t.Fatalf("AccountCandidates(nil report) = %q, want %q", gotNil, want)
		}
	})

	t.Run("missing and empty state directories", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "absent")
		var reports []string
		got := AccountCandidates(missing, func(line string) { reports = append(reports, line) })
		if got == nil || len(got) != 0 {
			t.Fatalf("AccountCandidates(missing) = %#v, want empty non-nil slice", got)
		}
		if len(reports) != 0 {
			t.Fatalf("missing dir reports = %q, want none", reports)
		}
		got = AccountCandidates(t.TempDir(), nil)
		if got == nil || len(got) != 0 {
			t.Fatalf("AccountCandidates(empty) = %#v, want empty non-nil slice", got)
		}
	})

	t.Run("non-confidence damaged only reports and yields none", func(t *testing.T) {
		stateDir := t.TempDir()
		accountWriteProfile(t, stateDir, "broken", "type=sub\nemail=b@example.com\nunknown=secret-value\n")
		accountWriteProfile(t, stateDir, "token", "type=token\ntoken=secret-token\n")
		var gotReports []string
		got := AccountCandidates(stateDir, func(line string) { gotReports = append(gotReports, line) })
		if len(got) != 0 {
			t.Fatalf("AccountCandidates = %q, want none", got)
		}
		if len(gotReports) != 1 || !strings.Contains(gotReports[0], "broken") || strings.Contains(gotReports[0], "secret-value") {
			t.Fatalf("reports = %q", gotReports)
		}
	})
}

func TestDefaultAccount(t *testing.T) {
	const noneMessage = "no Claude account profiles found — Remote Control signs the session in with one; " +
		"create it with 'ccmorph add <name>' and choose 'Claude account'"

	t.Run("missing or no accounts refuses with creation command", func(t *testing.T) {
		for _, stateDir := range []string{filepath.Join(t.TempDir(), "missing"), t.TempDir()} {
			var reports []string
			got, err := DefaultAccount(stateDir, func(line string) { reports = append(reports, line) })
			if got != "" {
				t.Fatalf("DefaultAccount = %q, want empty", got)
			}
			accountWantDiagnostic(t, err, noneMessage)
			if len(reports) != 0 {
				t.Fatalf("reports = %q, want none", reports)
			}
		}
	})

	t.Run("non-account profiles do not count", func(t *testing.T) {
		stateDir := t.TempDir()
		accountWriteProfile(t, stateDir, "route", "type=provider\nprovider=demo\n")
		accountWriteProfile(t, stateDir, "api", "type=apikey\napi_key=sk-only-api\nbase_url=https://example.invalid\n")
		got, err := DefaultAccount(stateDir, nil)
		if got != "" {
			t.Fatalf("DefaultAccount = %q, want empty", got)
		}
		accountWantDiagnostic(t, err, noneMessage)
	})

	t.Run("single account wins with damaged sibling reported", func(t *testing.T) {
		stateDir := t.TempDir()
		const secret = "sk-SECRET-IN-DAMAGED"
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "broken", "type=sub\nemail=x@example.com\napi_key="+secret+"\n")
		var reports []string
		got, err := DefaultAccount(stateDir, func(line string) { reports = append(reports, line) })
		if err != nil || got != "alpha" {
			t.Fatalf("DefaultAccount = %q, %v; want alpha, nil", got, err)
		}
		if len(reports) != 1 || !strings.Contains(reports[0], "broken") || strings.Contains(reports[0], secret) {
			t.Fatalf("reports = %q", reports)
		}
	})

	t.Run("several accounts refuse with sorted list", func(t *testing.T) {
		stateDir := t.TempDir()
		accountWriteProfile(t, stateDir, "zeta", "type=sub\nemail=z@example.com\n")
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "broken", "type=sub\nemail=x@example.com\napi_key=sk-hidden\n")
		var reports []string
		got, err := DefaultAccount(stateDir, func(line string) { reports = append(reports, line) })
		if got != "" {
			t.Fatalf("DefaultAccount = %q, want empty", got)
		}
		accountWantDiagnostic(t, err, "pass --as <profile>; Claude account profiles found: alpha, zeta")
		if len(reports) != 1 || !strings.Contains(reports[0], "broken") || strings.Contains(reports[0], "sk-hidden") {
			t.Fatalf("reports = %q", reports)
		}
	})
}
