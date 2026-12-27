package rc

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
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

func TestAccountResolver(t *testing.T) {
	ambiguousMessage := "no unique Claude account profile (alpha, beta); " +
		"account login checks, the login refresh and inference= need exactly one"

	t.Run("one zero and ambiguity episode", func(t *testing.T) {
		stateDir := t.TempDir()
		var logs, reports []string
		r := &AccountResolver{
			StateDir: stateDir,
			Report:   func(line string) { reports = append(reports, line) },
			Log:      func(line string) { logs = append(logs, line) },
		}
		if got := r.Name(); got != "" {
			t.Fatalf("empty Name() = %q, want empty", got)
		}
		if len(logs) != 0 || len(reports) != 0 {
			t.Fatalf("empty resolver emitted logs=%q reports=%q", logs, reports)
		}

		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		if got := r.Name(); got != "alpha" {
			t.Fatalf("single Name() = %q, want alpha", got)
		}
		if len(logs) != 0 {
			t.Fatalf("single account logged %q", logs)
		}

		accountWriteProfile(t, stateDir, "beta", "type=sub\nemail=b@example.com\n")
		if got := r.Name(); got != "" {
			t.Fatalf("ambiguous Name() = %q, want empty", got)
		}
		if len(logs) != 1 || logs[0] != ambiguousMessage {
			t.Fatalf("ambiguous logs = %q, want [%q]", logs, ambiguousMessage)
		}
		if got := r.Name(); got != "" {
			t.Fatalf("second ambiguous Name() = %q, want empty", got)
		}
		if len(logs) != 1 {
			t.Fatalf("same episode logged twice: %q", logs)
		}

		accountWriteProfile(t, stateDir, "gamma", "type=sub\nemail=g@example.com\n")
		if got := r.Name(); got != "" {
			t.Fatalf("changed set Name() = %q, want empty", got)
		}
		if len(logs) != 2 || !strings.Contains(logs[1], "(alpha, beta, gamma)") {
			t.Fatalf("changed set logs = %q", logs)
		}
		if got := r.Name(); got != "" || len(logs) != 2 {
			t.Fatalf("changed set re-logged: %q", logs)
		}

		// Returning to one clears the episode; returning to ambiguity logs again.
		if err := os.Remove(filepath.Join(stateDir, "beta.conf")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(stateDir, "gamma.conf")); err != nil {
			t.Fatal(err)
		}
		if got := r.Name(); got != "alpha" {
			t.Fatalf("back to one Name() = %q, want alpha", got)
		}
		accountWriteProfile(t, stateDir, "beta", "type=sub\nemail=b@example.com\n")
		if got := r.Name(); got != "" {
			t.Fatalf("ambiguity again Name() = %q, want empty", got)
		}
		if len(logs) != 3 || logs[2] != ambiguousMessage {
			t.Fatalf("renewed episode logs = %q", logs)
		}

		if err := os.Remove(filepath.Join(stateDir, "alpha.conf")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(stateDir, "beta.conf")); err != nil {
			t.Fatal(err)
		}
		if got := r.Name(); got != "" {
			t.Fatalf("back to zero Name() = %q, want empty", got)
		}
		if len(logs) != 3 {
			t.Fatalf("zero account logged: %q", logs)
		}
	})

	t.Run("quiet login defers ambiguity notice without consuming it", func(t *testing.T) {
		stateDir := t.TempDir()
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "beta", "type=sub\nemail=b@example.com\n")
		var logs []string
		r := &AccountResolver{
			StateDir:   stateDir,
			QuietLogin: true,
			Log:        func(line string) { logs = append(logs, line) },
		}
		if got := r.Name(); got != "" {
			t.Fatalf("quiet Name() = %q, want empty", got)
		}
		if len(logs) != 0 {
			t.Fatalf("quiet login logged %q", logs)
		}
		r.QuietLogin = false
		if got := r.Name(); got != "" {
			t.Fatalf("unquiet Name() = %q, want empty", got)
		}
		if len(logs) != 1 || logs[0] != ambiguousMessage {
			t.Fatalf("after quiet logs = %q, want [%q]", logs, ambiguousMessage)
		}
		r.QuietLogin = true
		if got := r.Name(); got != "" || len(logs) != 1 {
			t.Fatalf("later quiet Name() = %q logs=%q", got, logs)
		}
		r.QuietLogin = false
		if got := r.Name(); got != "" || len(logs) != 1 {
			t.Fatalf("later unquiet Name() = %q logs=%q", got, logs)
		}
	})

	t.Run("state is per resolver not global and nil callbacks are safe", func(t *testing.T) {
		stateDir := t.TempDir()
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "beta", "type=sub\nemail=b@example.com\n")
		nilResolver := &AccountResolver{StateDir: stateDir}
		if got := nilResolver.Name(); got != "" {
			t.Fatalf("nil callback Name() = %q, want empty", got)
		}
		var logs1, logs2 []string
		r1 := &AccountResolver{StateDir: stateDir, Log: func(line string) { logs1 = append(logs1, line) }}
		r2 := &AccountResolver{StateDir: stateDir, Log: func(line string) { logs2 = append(logs2, line) }}
		if got := r1.Name(); got != "" || len(logs1) != 1 {
			t.Fatalf("r1 Name() = %q logs=%q", got, logs1)
		}
		if got := r2.Name(); got != "" || len(logs2) != 1 || !reflect.DeepEqual(logs1, logs2) {
			t.Fatalf("r2 Name() = %q logs=%q, want independent episode matching %q", got, logs2, logs1)
		}
	})

	t.Run("damaged sibling reported without ambiguity or secret leak", func(t *testing.T) {
		stateDir := t.TempDir()
		const secret = "sk-RESOLVER-SECRET"
		accountWriteProfile(t, stateDir, "alpha", "type=sub\nemail=a@example.com\n")
		accountWriteProfile(t, stateDir, "broken", "type=sub\nemail=b@example.com\napi_key="+secret+"\n")
		var logs, reports []string
		r := &AccountResolver{
			StateDir: stateDir,
			Report:   func(line string) { reports = append(reports, line) },
			Log:      func(line string) { logs = append(logs, line) },
		}
		if got := r.Name(); got != "alpha" {
			t.Fatalf("Name() = %q, want alpha", got)
		}
		if len(logs) != 0 {
			t.Fatalf("single readable account logged %q", logs)
		}
		if len(reports) != 1 || !strings.Contains(reports[0], "broken") || strings.Contains(reports[0], secret) {
			t.Fatalf("reports = %q", reports)
		}
	})
}
