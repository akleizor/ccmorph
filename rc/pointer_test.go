package rc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPointerCanonicalNamingAndSymlinkResolution(t *testing.T) {
	acct := t.TempDir()
	realDir := filepath.Join(acct, "work", "my_repo.v2")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(acct, "repo-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	gotReal, err := HostPointer(acct, realDir)
	if err != nil {
		t.Fatalf("HostPointer(real): %v", err)
	}
	gotLink, err := HostPointer(acct, linkDir)
	if err != nil {
		t.Fatalf("HostPointer(link): %v", err)
	}
	if gotReal != gotLink {
		t.Fatalf("symlink mismatch: real=%q link=%q", gotReal, gotLink)
	}

	// Verify exact sanitization: every non-[A-Za-z0-9] rune becomes '-'.
	if !strings.HasSuffix(gotReal, "/bridge-pointer.json") {
		t.Fatalf("unexpected suffix: %q", gotReal)
	}
	slug := filepath.Base(filepath.Dir(gotReal))
	if strings.ContainsAny(slug, "/._ ") {
		t.Fatalf("slug %q still contains unsanitized characters", slug)
	}
	if !strings.HasSuffix(slug, "-work-my-repo-v2") {
		t.Fatalf("slug = %q, want suffix -work-my-repo-v2", slug)
	}
	if _, err := os.Stat(gotReal); !os.IsNotExist(err) {
		t.Fatalf("HostPointer must be pure and touch nothing, got err=%v", err)
	}

	// Symlink followed before ".." matches Python Path(folder).resolve().
	gotDotDot, err := HostPointer(acct, linkDir+"/../my_repo.v2")
	if err != nil {
		t.Fatalf("HostPointer(link/..): %v", err)
	}
	if gotDotDot != gotReal {
		t.Fatalf("link/.. mismatch: got=%q want=%q", gotDotDot, gotReal)
	}
}

func assertNoPIDFields(t *testing.T, doc map[string]any, label string) {
	t.Helper()
	if _, hasPID := doc["pid"]; hasPID {
		t.Fatalf("pid leaked into %s: %#v", label, doc)
	}
	if _, hasPS := doc["procStart"]; hasPS {
		t.Fatalf("procStart leaked into %s: %#v", label, doc)
	}
}

func TestKeepHostFreshBackupRestoreStaleAndPIDExclusion(t *testing.T) {
	acct := t.TempDir()
	folder := filepath.Join(acct, "repo")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	baseNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return baseNow }

	pointer, err := HostPointer(acct, folder)
	if err != nil {
		t.Fatal(err)
	}
	kept := SavedHostPath(folder)

	// 1. Missing both files: silent no-op, creates nothing.
	if err := KeepHost(acct, folder, nil, clock); err != nil {
		t.Fatalf("KeepHost(empty): %v", err)
	}
	if _, err := os.Stat(pointer); !os.IsNotExist(err) {
		t.Fatalf("pointer unexpectedly created: %v", err)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("kept unexpectedly created: %v", err)
	}

	// 2. Fresh pointer (< 3h) copied into .claude/rc-host.json without pid/procStart.
	if err := os.MkdirAll(filepath.Dir(pointer), 0o700); err != nil {
		t.Fatal(err)
	}
	freshRec := `{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone","pid":99,"procStart":123456}`
	if err := os.WriteFile(pointer, []byte(freshRec), 0o600); err != nil {
		t.Fatal(err)
	}
	freshTime := baseNow.Add(-PointerTTL + time.Minute)
	if err := os.Chtimes(pointer, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}
	if err := KeepHost(acct, folder, nil, clock); err != nil {
		t.Fatalf("KeepHost(fresh): %v", err)
	}
	keptDoc := readJSONObject(t, kept)
	if keptDoc["sessionId"] != "session_01A" || keptDoc["environmentId"] != "env_01K" || keptDoc["source"] != "standalone" {
		t.Fatalf("kept doc mismatch: %#v", keptDoc)
	}
	assertNoPIDFields(t, keptDoc, "kept registration")

	// 3. Dropped pointer restored from saved registration, still stripping pid/procStart
	// even if someone manually placed them in rc-host.json.
	if err := os.Remove(pointer); err != nil {
		t.Fatal(err)
	}
	withPID := `{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone","pid":777,"procStart":999}`
	if err := os.WriteFile(kept, []byte(withPID), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := KeepHost(acct, folder, nil, clock); err != nil {
		t.Fatalf("KeepHost(restore missing): %v", err)
	}
	restoredDoc := readJSONObject(t, pointer)
	if restoredDoc["environmentId"] != "env_01K" || restoredDoc["sessionId"] != "session_01A" {
		t.Fatalf("restored pointer mismatch: %#v", restoredDoc)
	}
	assertNoPIDFields(t, restoredDoc, "restored pointer")

	// 4. Stale pointer (>= 3h boundary) overwritten from saved registration.
	if err := os.WriteFile(pointer, []byte(`{"environmentId":"env_STALE"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTime := baseNow.Add(-PointerTTL)
	if err := os.Chtimes(pointer, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	if err := KeepHost(acct, folder, nil, clock); err != nil {
		t.Fatalf("KeepHost(stale): %v", err)
	}
	refreshedDoc := readJSONObject(t, pointer)
	if refreshedDoc["environmentId"] != "env_01K" {
		t.Fatalf("stale pointer not refreshed from saved row: %#v", refreshedDoc)
	}
}

func TestKeepHostMalformedRecordsLeaveDestinationUntouched(t *testing.T) {
	baseNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return baseNow }

	for _, bad := range []string{"{broken", "[]", "null", `"str"`} {
		t.Run("bad_saved_"+bad, func(t *testing.T) {
			acct := t.TempDir()
			folder := filepath.Join(acct, "repo")
			if err := os.MkdirAll(filepath.Join(folder, ".claude"), 0o700); err != nil {
				t.Fatal(err)
			}
			pointer, err := HostPointer(acct, folder)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(pointer), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pointer, []byte(`{"environmentId":"env_ORIG"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			stale := baseNow.Add(-PointerTTL - time.Minute)
			if err := os.Chtimes(pointer, stale, stale); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(SavedHostPath(folder), []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := KeepHost(acct, folder, nil, clock); err != nil {
				t.Fatalf("KeepHost(bad saved %q): %v", bad, err)
			}
			if doc := readJSONObject(t, pointer); doc["environmentId"] != "env_ORIG" {
				t.Fatalf("pointer overwritten by bad saved record: %#v", doc)
			}
		})
	}
}

func TestKeepHostDirectSessionPinSkipsRegistrationUpdate(t *testing.T) {
	baseNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return baseNow }

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"separate arg", []string{"--session-id", "session_01PIN"}},
		{"equals form", []string{"--spawn=worktree", "--session-id=session_01PIN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := t.TempDir()
			folder := filepath.Join(acct, "repo")
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			pointer, err := HostPointer(acct, folder)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(pointer), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pointer, []byte(`{"environmentId":"env_LIVE"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(pointer, baseNow, baseNow); err != nil {
				t.Fatal(err)
			}

			if err := KeepHost(acct, folder, tc.args, clock); err != nil {
				t.Fatalf("KeepHost(%v): %v", tc.args, err)
			}
			if _, err := os.Stat(SavedHostPath(folder)); !os.IsNotExist(err) {
				t.Fatalf("direct session pin must not touch .claude/rc-host.json, stat err=%v", err)
			}
		})
	}
}

func TestPointerEnvAndSavedEnv(t *testing.T) {
	baseNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	folder := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(folder, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	if got := SavedEnv(folder); got != "" {
		t.Fatalf("missing SavedEnv = %q, want empty", got)
	}
	if err := os.WriteFile(SavedHostPath(folder), []byte(`{"environmentId":"env_SAVED"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SavedEnv(folder); got != "env_SAVED" {
		t.Fatalf("SavedEnv = %q, want env_SAVED", got)
	}
	if err := os.WriteFile(SavedHostPath(folder), []byte(`{"environmentId":123}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SavedEnv(folder); got != "" {
		t.Fatalf("non-string SavedEnv = %q, want empty", got)
	}

	ptr := filepath.Join(dir, "bridge-pointer.json")
	if got := PointerEnv(ptr, PointerTTL, baseNow); got != "" {
		t.Fatalf("missing PointerEnv = %q, want empty", got)
	}
	rec, _ := json.Marshal(map[string]any{"environmentId": "env_PTR"})
	if err := os.WriteFile(ptr, rec, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := baseNow.Add(-PointerTTL + time.Second)
	if err := os.Chtimes(ptr, fresh, fresh); err != nil {
		t.Fatal(err)
	}
	if got := PointerEnv(ptr, PointerTTL, baseNow); got != "env_PTR" {
		t.Fatalf("fresh PointerEnv = %q, want env_PTR", got)
	}

	// Exact TTL boundary (>= ttl) is expired.
	atTTL := baseNow.Add(-PointerTTL)
	if err := os.Chtimes(ptr, atTTL, atTTL); err != nil {
		t.Fatal(err)
	}
	if got := PointerEnv(ptr, PointerTTL, baseNow); got != "" {
		t.Fatalf("expired PointerEnv = %q, want empty", got)
	}

	// Empty string or malformed JSON returns empty even when fresh.
	for _, body := range []string{`{"environmentId":""}`, `[]`, `{bad`} {
		if err := os.WriteFile(ptr, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(ptr, baseNow, baseNow); err != nil {
			t.Fatal(err)
		}
		if got := PointerEnv(ptr, PointerTTL, baseNow); got != "" {
			t.Fatalf("PointerEnv(%s) = %q, want empty", body, got)
		}
	}

	// FIFO refused without blocking.
	fifo := filepath.Join(dir, "fifo-pointer.json")
	if err := syscall.Mkfifo(fifo, 0o600); err == nil {
		if got := PointerEnv(fifo, PointerTTL, baseNow); got != "" {
			t.Fatalf("FIFO PointerEnv = %q, want empty", got)
		}
	}
}
