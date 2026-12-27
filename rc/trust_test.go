package rc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
)

// seedTrustFixture reads back one published account config and returns its
// parsed document plus the projects entry for folderKey, or reports which
// piece is missing through t.
func seedTrustFixture(t *testing.T, cfgPath string) *ordjson.Obj {
	t.Helper()
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", cfgPath, err)
	}
	parsed, err := ordjson.Parse(data)
	if err != nil {
		t.Fatalf("parse %s: %v", cfgPath, err)
	}
	doc, ok := parsed.(*ordjson.Obj)
	if !ok {
		t.Fatalf("%s: document is %T, want a JSON object", cfgPath, parsed)
	}
	return doc
}

func trustedMarker(t *testing.T, doc *ordjson.Obj, folderKey string) any {
	t.Helper()
	v, ok := doc.Get("projects")
	if !ok {
		t.Fatalf("config has no projects key (keys: %v)", doc.Keys())
	}
	projects, ok := v.(*ordjson.Obj)
	if !ok {
		t.Fatalf("projects is %T, want an object", v)
	}
	entry, ok := projects.Get(folderKey)
	if !ok {
		t.Fatalf("projects has no entry %q (keys: %v)", folderKey, projects.Keys())
	}
	entryObj, ok := entry.(*ordjson.Obj)
	if !ok {
		t.Fatalf("projects entry %q is %T, want an object", folderKey, entry)
	}
	marker, ok := entryObj.Get("hasTrustDialogAccepted")
	if !ok {
		t.Fatalf("entry %q has no hasTrustDialogAccepted (keys: %v)", folderKey, entryObj.Keys())
	}
	return marker
}

func TestTrustSeedsFolderMarker(t *testing.T) {
	t.Run("missing config is created with the marker", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		if err := SeedTrust(accountDir, folder); err != nil {
			t.Fatalf("SeedTrust: %v", err)
		}
		cfg := filepath.Join(accountDir, ".claude.json")
		doc := seedTrustFixture(t, cfg)
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		if marker := trustedMarker(t, doc, key); marker != true {
			t.Errorf("marker = %#v, want true", marker)
		}
	})

	t.Run("unrelated fields survive in their order", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		cfg := filepath.Join(accountDir, ".claude.json")
		original := `{"oauthAccount":{"email":"someone@example.invalid"},` +
			`"numStartups":4,"projects":{"/old/project":{"x":1}},"lastProjectPath":"/old/project"}`
		if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SeedTrust(accountDir, folder); err != nil {
			t.Fatalf("SeedTrust: %v", err)
		}
		doc := seedTrustFixture(t, cfg)
		if keys := doc.Keys(); len(keys) != 4 || keys[0] != "oauthAccount" ||
			keys[1] != "numStartups" || keys[2] != "projects" || keys[3] != "lastProjectPath" {
			t.Errorf("top-level keys = %v, want the original four in order", keys)
		}
		if v, _ := doc.Get("numStartups"); v != json.Number("4") {
			t.Errorf("numStartups = %#v, want the number literal 4", v)
		}
		if v, _ := doc.Get("lastProjectPath"); v != "/old/project" {
			t.Errorf("lastProjectPath = %#v", v)
		}
		projects, _ := doc.Get("projects")
		proj := projects.(*ordjson.Obj)
		if keys := proj.Keys(); len(keys) != 2 || keys[0] != "/old/project" {
			t.Errorf("projects keys = %v, want the old entry first", keys)
		}
		old, _ := proj.Get("/old/project")
		oldObj := old.(*ordjson.Obj)
		if v, _ := oldObj.Get("x"); v != json.Number("1") {
			t.Errorf("old project x = %#v, want the number literal 1", v)
		}
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		if marker := trustedMarker(t, doc, key); marker != true {
			t.Errorf("marker = %#v, want true", marker)
		}
	})

	t.Run("already trusted entry is not rewritten", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{`true`, `"yes"`, `"1"`} {
			cfg := filepath.Join(accountDir, ".claude.json")
			body := fmt.Sprintf(`{"projects":{%q:{"hasTrustDialogAccepted":%s}},"tail":1}`, key, marker)
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := SeedTrust(accountDir, folder); err != nil {
				t.Fatalf("SeedTrust (marker %s): %v", marker, err)
			}
			got, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != body {
				t.Errorf("truthy marker %s rewrote the config: got %q, want %q", marker, got, body)
			}
		}
	})

	t.Run("falsy marker is re-seeded", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(accountDir, ".claude.json")
		if err := os.WriteFile(cfg, []byte(fmt.Sprintf(
			`{"projects":{%q:{"hasTrustDialogAccepted":false}}}`, key)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SeedTrust(accountDir, folder); err != nil {
			t.Fatalf("SeedTrust: %v", err)
		}
		if marker := trustedMarker(t, seedTrustFixture(t, cfg), key); marker != true {
			t.Errorf("marker = %#v, want true after re-seeding a falsy marker", marker)
		}
	})

	t.Run("non-dict and corrupt configs are silent no-ops", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		cfg := filepath.Join(accountDir, ".claude.json")
		for _, body := range []string{"[]", `"text"`, `5`, `null`, ``, `{oops`, "\xff\xfe not utf8"} {
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := SeedTrust(accountDir, folder); err != nil {
				t.Errorf("SeedTrust over %q returned %v, want a silent nil", body, err)
			}
			got, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != body {
				t.Errorf("config %q was rewritten to %q", body, got)
			}
		}
	})

	t.Run("damaged projects shapes are reported, not a silent success", func(t *testing.T) {
		accountDir := t.TempDir()
		folder := t.TempDir()
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(accountDir, ".claude.json")
		for _, body := range []string{
			`{"projects":5}`,
			`{"projects":[]}`,
			fmt.Sprintf(`{"projects":{%q:7}}`, key),
		} {
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			err := SeedTrust(accountDir, folder)
			if err == nil {
				t.Errorf("SeedTrust over %s reported success without setting the marker", body)
			}
			got, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != body {
				t.Errorf("damaged config %q was rewritten to %q", body, got)
			}
		}
	})

	t.Run("fifo config is refused without blocking", func(t *testing.T) {
		accountDir := t.TempDir()
		fifo := filepath.Join(accountDir, ".claude.json")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- SeedTrust(accountDir, t.TempDir())
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("SeedTrust over a FIFO returned %v, want the Python silent return", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SeedTrust blocked on a FIFO where Python read_text would hang")
		}
	})
}

func TestTrustFolderResolution(t *testing.T) {
	t.Run("alias then dotdot resolves through the link", func(t *testing.T) {
		base := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(base, "alias")); err != nil {
			t.Fatal(err)
		}
		accountDir := t.TempDir()
		// Python str(Path("base/alias/..").resolve()) names the parent of
		// the folder alias points at; lexical ..-cleaning would name base.
		// The spelling must survive path building untouched: filepath.Join
		// would clean "alias/.." away and hand SeedTrust the wrong folder.
		folder := base + "/alias/.."
		if err := SeedTrust(accountDir, folder); err != nil {
			t.Fatalf("SeedTrust: %v", err)
		}
		doc := seedTrustFixture(t, filepath.Join(accountDir, ".claude.json"))
		physicalOutside, err := filepath.EvalSymlinks(outside)
		if err != nil {
			t.Fatal(err)
		}
		physicalBase, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatal(err)
		}
		physicalParent := filepath.Dir(physicalOutside)
		if marker := trustedMarker(t, doc, physicalParent); marker != true {
			t.Errorf("marker at physical parent %q = %#v, want true", physicalParent, marker)
		}
		projects, _ := doc.Get("projects")
		if _, leaked := projects.(*ordjson.Obj).Get(physicalBase); leaked {
			t.Errorf("projects holds the lexical parent %q; the .. was cleaned before the link was followed", base)
		}
	})

	t.Run("relative folder resolves against the working directory", func(t *testing.T) {
		folder := t.TempDir()
		accountDir := t.TempDir()
		t.Chdir(folder)
		if err := SeedTrust(accountDir, "."); err != nil {
			t.Fatalf("SeedTrust: %v", err)
		}
		doc := seedTrustFixture(t, filepath.Join(accountDir, ".claude.json"))
		key, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		if marker := trustedMarker(t, doc, key); marker != true {
			t.Errorf("marker at %q = %#v, want true", key, marker)
		}
	})
}

func TestTrustLargeConfigSeedsMarker(t *testing.T) {
	// The refused GH-2025 shape read the account config through
	// ReadRecordBytes' default record limit; a config past MaxRecordBytes
	// then returned nil without setting the marker, leaving the unattended
	// launch subject to the trust prompt. Python reads the whole config.
	accountDir := t.TempDir()
	folder := t.TempDir()
	cfg := filepath.Join(accountDir, ".claude.json")

	var sb strings.Builder
	sb.WriteString(`{"oauthAccount":{"email":"someone@example.invalid"},"history":[`)
	pad := strings.Repeat("p", 64)
	const entries = 30000
	for i := 0; i < entries; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%q", pad)
	}
	sb.WriteString(`],"projects":{"/old/project":{"a":1}}}`)
	body := sb.String()
	if int64(len(body)) <= MaxRecordBytes {
		t.Fatalf("fixture is %d bytes, want more than MaxRecordBytes (%d)", len(body), MaxRecordBytes)
	}
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	var tooLarge *RecordTooLargeError
	if _, err := ReadRecordBytes(cfg, 0); !errors.As(err, &tooLarge) {
		t.Fatalf("ReadRecordBytes(default) error = %v, want *RecordTooLargeError — the bounded record read this config must survive", err)
	}

	if err := SeedTrust(accountDir, folder); err != nil {
		t.Fatalf("SeedTrust over a config past the record limit: %v", err)
	}
	doc := seedTrustFixture(t, cfg)
	key, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	if marker := trustedMarker(t, doc, key); marker != true {
		t.Fatalf("marker = %#v, want true: a config past the default record limit must still seed trust", marker)
	}
	if v, _ := doc.Get("oauthAccount"); v == nil {
		t.Error("oauthAccount did not survive the publish of a large config")
	}
	projects, _ := doc.Get("projects")
	proj, ok := projects.(*ordjson.Obj)
	if !ok {
		t.Fatalf("projects is %T", projects)
	}
	if _, ok := proj.Get("/old/project"); !ok {
		t.Error("the unrelated /old/project entry did not survive the publish")
	}
	history, _ := doc.Get("history")
	list, ok := history.([]any)
	if !ok || len(list) != entries {
		t.Errorf("history survived as %T of len %d, want %d entries intact", history, len(list), entries)
	}
}

func TestTrustModesUnderUmask(t *testing.T) {
	for _, umask := range []int{0o022, 0o077} {
		umask := umask
		t.Run(fmt.Sprintf("umask_%04o", umask), func(t *testing.T) {
			old := syscall.Umask(umask)
			t.Cleanup(func() { syscall.Umask(old) })

			t.Run("fresh config is born 0600", func(t *testing.T) {
				accountDir := t.TempDir()
				if err := SeedTrust(accountDir, t.TempDir()); err != nil {
					t.Fatalf("SeedTrust: %v", err)
				}
				info, err := os.Stat(filepath.Join(accountDir, ".claude.json"))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("fresh config mode = %04o under umask %04o, want 0600", info.Mode().Perm(), umask)
				}
			})

			t.Run("existing owner-only mode is preserved", func(t *testing.T) {
				// Python keeps S_IMODE(st_mode) & 0o600: 0400 stays 0400,
				// while group bits (0644) are dropped to 0600. The file was
				// readable (it was parsed), so the owner-read bit — a member
				// of 0600 — was set; the or-0600 fallback only answers a
				// stat no read could reach, and AtomicWrite's default covers
				// it the same way.
				accountDir := t.TempDir()
				folder := t.TempDir()
				cfg := filepath.Join(accountDir, ".claude.json")
				for _, tc := range []struct{ in, want os.FileMode }{
					{0o400, 0o400},
					{0o500, 0o400},
					{0o644, 0o600},
					{0o600, 0o600},
				} {
					// Remove first: the previous case's 0400 file would
					// refuse the next WriteFile, and a mode must reach the
					// disk by chmod so the host umask cannot filter it.
					if err := os.Remove(cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
					if err := os.WriteFile(cfg, []byte(`{"untouched":1}`), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(cfg, tc.in); err != nil {
						t.Fatal(err)
					}
					if err := SeedTrust(accountDir, folder); err != nil {
						t.Fatalf("SeedTrust over mode %04o: %v", tc.in, err)
					}
					info, err := os.Stat(cfg)
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().Perm() != tc.want {
						t.Errorf("config born %04o ended %04o under umask %04o, want %04o",
							tc.in, info.Mode().Perm(), umask, tc.want)
					}
					doc := seedTrustFixture(t, cfg)
					if v, _ := doc.Get("untouched"); v == nil {
						t.Errorf("mode %04o case dropped the untouched field", tc.in)
					}
				}
			})
		})
	}
}

func TestTrustConcurrentWritesStayWhole(t *testing.T) {
	accountDir := t.TempDir()
	cfg := filepath.Join(accountDir, ".claude.json")
	if err := os.WriteFile(cfg, []byte(`{"sentinel":"keep-me","projects":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	const writers = 8
	folders := make([]string, writers)
	for i := range folders {
		folders[i] = filepath.Join(base, fmt.Sprintf("w%d", i))
	}

	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	readerErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				data, err := os.ReadFile(cfg)
				if err != nil {
					readerErrs <- fmt.Errorf("concurrent read: %w", err)
					return
				}
				parsed, err := ordjson.Parse(data)
				if err != nil {
					readerErrs <- fmt.Errorf("concurrent read saw torn JSON: %w", err)
					return
				}
				doc, ok := parsed.(*ordjson.Obj)
				if !ok {
					readerErrs <- fmt.Errorf("concurrent read saw %T, want an object", parsed)
					return
				}
				if v, _ := doc.Get("sentinel"); v != "keep-me" {
					readerErrs <- fmt.Errorf("concurrent read lost the sentinel: %v", doc.Keys())
					return
				}
				if v, ok := doc.Get("projects"); ok {
					projects, ok := v.(*ordjson.Obj)
					if !ok {
						readerErrs <- fmt.Errorf("projects became %T mid-flight", v)
						return
					}
					for _, key := range projects.Keys() {
						entry, _ := projects.Get(key)
						entryObj, ok := entry.(*ordjson.Obj)
						if !ok {
							readerErrs <- fmt.Errorf("entry %q became %T mid-flight", key, entry)
							return
						}
						if marker, ok := entryObj.Get("hasTrustDialogAccepted"); !ok || marker != true {
							readerErrs <- fmt.Errorf("entry %q is half-written: %v", key, entryObj.Keys())
							return
						}
					}
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	writerErrs := make(chan error, writers)
	for _, folder := range folders {
		writerWG.Add(1)
		go func(folder string) {
			defer writerWG.Done()
			if err := SeedTrust(accountDir, folder); err != nil {
				writerErrs <- err
			}
		}(folder)
	}
	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(readerErrs)
	close(writerErrs)
	for err := range writerErrs {
		t.Errorf("concurrent SeedTrust: %v", err)
	}
	for err := range readerErrs {
		t.Error(err)
	}

	doc := seedTrustFixture(t, cfg)
	if v, _ := doc.Get("sentinel"); v != "keep-me" {
		t.Error("the final config lost the sentinel")
	}
	projects, _ := doc.Get("projects")
	proj, ok := projects.(*ordjson.Obj)
	if !ok {
		t.Fatalf("final projects is %T", projects)
	}
	seeded := 0
	for _, key := range proj.Keys() {
		marker := trustedMarker(t, doc, key)
		if marker != true {
			t.Errorf("final entry %q marker = %#v, want true", key, marker)
		}
		seeded++
	}
	if seeded == 0 {
		t.Error("no concurrent writer left its marker")
	}
	entries, err := os.ReadDir(accountDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".claude.json" {
		t.Errorf("account dir after concurrent seeds = %v, want only .claude.json", entries)
	}
}
