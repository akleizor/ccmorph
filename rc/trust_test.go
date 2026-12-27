package rc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func readJSONObject(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v\nbody: %s", path, err, string(raw))
	}
	return out
}

func assertTrusted(t *testing.T, doc map[string]any, resolvedFolder string) {
	t.Helper()
	projects, ok := doc["projects"].(map[string]any)
	if !ok {
		t.Fatalf("projects missing or not object: %#v", doc["projects"])
	}
	entry, ok := projects[resolvedFolder].(map[string]any)
	if !ok {
		t.Fatalf("project %q missing in %#v", resolvedFolder, projects)
	}
	if trusted, _ := entry["hasTrustDialogAccepted"].(bool); !trusted {
		t.Fatalf("hasTrustDialogAccepted = %#v, want true", entry["hasTrustDialogAccepted"])
	}
}

func TestTrustPrivateCreationAndExistingModesUnderUmasks(t *testing.T) {
	for _, umask := range []int{0o022, 0o077} {
		t.Run(fmt.Sprintf("umask_%04o", umask), func(t *testing.T) {
			old := syscall.Umask(umask)
			defer syscall.Umask(old)

			cases := []struct {
				name      string
				seedFile  bool
				startMode os.FileMode
				wantMode  os.FileMode
			}{
				{"missing creates 0600", false, 0, 0o600},
				{"existing 0600 stays 0600", true, 0o600, 0o600},
				{"existing 0644 tightens to 0600", true, 0o644, 0o600},
				{"existing 0400 preserves 0400", true, 0o400, 0o400},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					acct := t.TempDir()
					folder := filepath.Join(acct, "workspace")
					if err := os.MkdirAll(folder, 0o700); err != nil {
						t.Fatal(err)
					}
					cfg := filepath.Join(acct, ".claude.json")
					if tc.seedFile {
						if err := os.WriteFile(cfg, []byte(`{"oauthAccount":{"emailAddress":"a@example.com"}}`), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Chmod(cfg, tc.startMode); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.Chmod(cfg, 0o600) })
					}

					if err := SeedTrust(acct, folder); err != nil {
						t.Fatalf("SeedTrust: %v", err)
					}
					st, err := os.Stat(cfg)
					if err != nil {
						t.Fatalf("stat %s: %v", cfg, err)
					}
					if got := st.Mode().Perm(); got != tc.wantMode {
						t.Fatalf("mode = %#o, want %#o (umask %#o)", got, tc.wantMode, umask)
					}
					resolved, err := filepath.EvalSymlinks(folder)
					if err != nil {
						t.Fatal(err)
					}
					doc := readJSONObject(t, cfg)
					assertTrusted(t, doc, resolved)
					if tc.seedFile {
						oa, _ := doc["oauthAccount"].(map[string]any)
						if oa["emailAddress"] != "a@example.com" {
							t.Fatalf("unrelated oauthAccount lost: %#v", doc["oauthAccount"])
						}
					}
				})
			}
		})
	}
}

func TestTrustPreservesUnrelatedFieldsAndSkipsAlreadyTrusted(t *testing.T) {
	acct := t.TempDir()
	realFolder := filepath.Join(acct, "real", "proj")
	if err := os.MkdirAll(realFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	linkFolder := filepath.Join(acct, "proj-link")
	if err := os.Symlink(realFolder, linkFolder); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(realFolder)
	if err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(acct, ".claude.json")
	initial := fmt.Sprintf(`{
  "numStartups": 42,
  "bigInt": 9007199254740993,
  "url": "https://example.com/?a=1&b=2",
  "projects": {
    "/other/project": {"allowedTools": ["Read"]},
    %q: {"allowedTools": ["Bash"], "hasTrustDialogAccepted": false}
  }
}`, resolved)
	if err := os.WriteFile(cfg, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := SeedTrust(acct, linkFolder); err != nil {
		t.Fatalf("SeedTrust via symlink: %v", err)
	}
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("64-bit integer precision lost in %s", string(raw))
	}
	if !strings.Contains(string(raw), "https://example.com/?a=1&b=2") {
		t.Fatalf("URL ampersand unexpectedly escaped in %s", string(raw))
	}
	if i1, i2, i3 := strings.Index(string(raw), `"numStartups"`), strings.Index(string(raw), `"bigInt"`), strings.Index(string(raw), `"url"`); !(i1 >= 0 && i1 < i2 && i2 < i3) {
		t.Fatalf("top-level key order reshuffled in %s", string(raw))
	}

	doc := readJSONObject(t, cfg)
	assertTrusted(t, doc, resolved)
	projects := doc["projects"].(map[string]any)
	other := projects["/other/project"].(map[string]any)
	if tools, _ := other["allowedTools"].([]any); len(tools) != 1 || tools[0] != "Read" {
		t.Fatalf("other project mutated: %#v", other)
	}
	entry := projects[resolved].(map[string]any)
	if tools, _ := entry["allowedTools"].([]any); len(tools) != 1 || tools[0] != "Bash" {
		t.Fatalf("target project sibling field mutated: %#v", entry)
	}

	before, err := os.Stat(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := SeedTrust(acct, linkFolder); err != nil {
		t.Fatalf("second SeedTrust: %v", err)
	}
	after, err := os.Stat(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("SeedTrust rewrote .claude.json even though folder was already trusted")
	}

	// Symlink followed before ".." and non-existent tail under symlink.
	missingUnderLink := linkFolder + "/../future-proj"
	if err := SeedTrust(acct, missingUnderLink); err != nil {
		t.Fatalf("SeedTrust on link/../future-proj: %v", err)
	}
	wantFuture := filepath.Join(filepath.Dir(resolved), "future-proj")
	assertTrusted(t, readJSONObject(t, cfg), wantFuture)
}

// Regression for #2031: real .claude.json files routinely exceed MaxRecordBytes
// (1 MiB). SeedTrust must still read the whole config, set the trust marker,
// and preserve every unrelated field.
func TestTrustLargeConfigExceedingMaxRecordBytes(t *testing.T) {
	acct := t.TempDir()
	folder := filepath.Join(acct, "large-proj")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}

	padding := strings.Repeat("x", int(MaxRecordBytes)+256*1024)
	payload, err := json.Marshal(map[string]any{
		"oauthAccount": map[string]any{"emailAddress": "large@example.com"},
		"largeBlob":    padding,
		"projects": map[string]any{
			"/existing": map[string]any{"hasTrustDialogAccepted": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(payload)) <= MaxRecordBytes {
		t.Fatalf("fixture size %d must exceed MaxRecordBytes %d", len(payload), MaxRecordBytes)
	}

	cfg := filepath.Join(acct, ".claude.json")
	if err := os.WriteFile(cfg, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := SeedTrust(acct, folder); err != nil {
		t.Fatalf("SeedTrust on large config: %v", err)
	}

	doc := readJSONObject(t, cfg)
	assertTrusted(t, doc, resolved)
	if got, _ := doc["largeBlob"].(string); len(got) != len(padding) {
		t.Fatalf("largeBlob length = %d, want %d", len(got), len(padding))
	}
	oa, _ := doc["oauthAccount"].(map[string]any)
	if oa["emailAddress"] != "large@example.com" {
		t.Fatalf("oauthAccount lost: %#v", oa)
	}
	st, err := os.Stat(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %#o, want 0600", st.Mode().Perm())
	}
}

func TestTrustSkipsCorruptNonObjectAndFIFOWithoutClobbering(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"invalid json", "{broken"},
		{"json array", `[1,2,3]`},
		{"json null", `null`},
		{"non-object projects", `{"projects":[]}`},
		{"non-object project entry", `{"projects":{"/placeholder":123}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := t.TempDir()
			folder := filepath.Join(acct, "proj")
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			resolved, err := filepath.EvalSymlinks(folder)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.ReplaceAll(tc.body, "/placeholder", resolved)
			cfg := filepath.Join(acct, ".claude.json")
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := SeedTrust(acct, folder); err != nil {
				t.Fatalf("SeedTrust(%s): %v", tc.name, err)
			}
			got, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != body {
				t.Fatalf("file modified: got %q, want %q", string(got), body)
			}
		})
	}

	t.Run("fifo does not block", func(t *testing.T) {
		acct := t.TempDir()
		folder := filepath.Join(acct, "proj")
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(acct, ".claude.json")
		if err := syscall.Mkfifo(cfg, 0o600); err != nil {
			t.Skip("no FIFOs here:", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- SeedTrust(acct, folder)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SeedTrust on FIFO returned %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SeedTrust hung on FIFO .claude.json")
		}
	})
}

func TestTrustConcurrentWritesProduceWholeValidJSON(t *testing.T) {
	acct := t.TempDir()
	cfg := filepath.Join(acct, ".claude.json")
	if err := os.WriteFile(cfg, []byte(`{"seed":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const writers = 8
	const rounds = 6
	folders := make([]string, writers*rounds)
	for i := range folders {
		p := filepath.Join(acct, fmt.Sprintf("proj-%02d", i))
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		folders[i] = p
	}

	stopReaders := make(chan struct{})
	readErrs := make(chan error, 1)
	var readWG sync.WaitGroup
	for r := 0; r < 2; r++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					raw, err := os.ReadFile(cfg)
					if err != nil {
						select {
						case readErrs <- fmt.Errorf("read failed: %w", err):
						default:
						}
						return
					}
					var doc map[string]any
					if err := json.Unmarshal(raw, &doc); err != nil || doc["seed"] != "ok" {
						select {
						case readErrs <- fmt.Errorf("corrupt/partial json: err=%v body=%q", err, string(raw)):
						default:
						}
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}

	var writeWG sync.WaitGroup
	writeErrs := make(chan error, writers*rounds)
	for w := 0; w < writers; w++ {
		writeWG.Add(1)
		go func(id int) {
			defer writeWG.Done()
			for k := 0; k < rounds; k++ {
				if err := SeedTrust(acct, folders[id*rounds+k]); err != nil {
					writeErrs <- err
				}
			}
		}(w)
	}
	writeWG.Wait()
	close(stopReaders)
	readWG.Wait()
	close(writeErrs)

	for err := range writeErrs {
		t.Fatalf("concurrent SeedTrust error: %v", err)
	}
	select {
	case err := <-readErrs:
		t.Fatal(err)
	default:
	}

	doc := readJSONObject(t, cfg)
	if doc["seed"] != "ok" {
		t.Fatalf("seed field lost: %#v", doc)
	}
	entries, err := os.ReadDir(acct)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}
