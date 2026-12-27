package rc

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

func pointerWriteFile(t *testing.T, path, body string, mode os.FileMode, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
}

func pointerKeptPath(folder string) string {
	return filepath.Join(folder, ".claude", "rc-host.json")
}

func pointerReadBytes(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

func TestPointerHostCanonicalProjectNaming(t *testing.T) {
	base := t.TempDir()
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("resolve temp root: %v", err)
	}
	account := filepath.Join(base, "account")
	slug := regexp.MustCompile(`[^A-Za-z0-9]`)
	hostPointer := func(folder, resolvedFolder string) string {
		return filepath.Join(account, "projects", slug.ReplaceAllString(resolvedFolder, "-"), "bridge-pointer.json")
	}

	t.Run("plain and unicode folder is named from the resolved path and pure", func(t *testing.T) {
		folder := filepath.Join(base, "Répo 2_Ω")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		resolvedFolder, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := HostPointer(account, folder), hostPointer(folder, resolvedFolder); got != want {
			t.Errorf("HostPointer(%q, %q) = %q, want %q", account, folder, got, want)
		}
		if _, err := os.Stat(filepath.Join(account, "projects")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("HostPointer touched the account directory: %v", err)
		}
	})

	t.Run("symlinked ancestor is followed before dotdot", func(t *testing.T) {
		realSub := filepath.Join(base, "real", "sub")
		if err := os.MkdirAll(realSub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real/sub", filepath.Join(base, "alias")); err != nil {
			t.Fatal(err)
		}
		folder := base + "/alias/../repo"
		wantResolved := filepath.Join(resolvedBase, "real", "repo")
		if got, want := HostPointer(account, folder), hostPointer(folder, wantResolved); got != want {
			t.Errorf("HostPointer(%q, %q) = %q, want %q", account, folder, got, want)
		}
	})

	t.Run("nested missing tail around a symlink keeps physical dotdot", func(t *testing.T) {
		realSub := filepath.Join(base, "real2", "sub")
		if err := os.MkdirAll(realSub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real2/sub", filepath.Join(base, "alias2")); err != nil {
			t.Fatal(err)
		}
		folder := base + "/alias2/missing/../../x"
		wantResolved := filepath.Join(resolvedBase, "real2", "x")
		if got, want := HostPointer(account, folder), hostPointer(folder, wantResolved); got != want {
			t.Errorf("HostPointer(%q, %q) = %q, want %q", account, folder, got, want)
		}
	})

	t.Run("missing dotdot components collapse only after physical prefixes", func(t *testing.T) {
		folder := base + "/missing/../repo"
		wantResolved := filepath.Join(resolvedBase, "repo")
		if got, want := HostPointer(account, folder), hostPointer(folder, wantResolved); got != want {
			t.Errorf("HostPointer(%q, %q) = %q, want %q", account, folder, got, want)
		}
	})
}

func TestPointerEnvFreshStaleMissingMalformedAndSavedFallback(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	fixture := func(t *testing.T) (account, folder, pointer, kept string) {
		t.Helper()
		base := t.TempDir()
		account = filepath.Join(base, "account")
		folder = filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		return account, folder, HostPointer(account, folder), pointerKeptPath(folder)
	}

	t.Run("fresh live pointer wins over saved registration", func(t *testing.T) {
		_, folder, pointer, kept := fixture(t)
		pointerWriteFile(t, kept, `{"environmentId":"env_saved"}`, 0o600, now.Add(-time.Hour))
		pointerWriteFile(t, pointer, `{"environmentId":"env_live","sessionId":"s","pid":9}`, 0o600, now.Add(-time.Hour))
		if env, ok := PointerEnv(pointer, PointerTTL, now); !ok || env != "env_live" {
			t.Fatalf("PointerEnv fresh = (%q, %v), want (env_live, true)", env, ok)
		}
		justUnder := now.Add(-(PointerTTL - time.Nanosecond))
		if err := os.Chtimes(pointer, justUnder, justUnder); err != nil {
			t.Fatal(err)
		}
		if env, ok := PointerEnv(pointer, PointerTTL, now); !ok || env != "env_live" {
			t.Fatalf("PointerEnv just under TTL = (%q, %v), want (env_live, true)", env, ok)
		}
		if saved, ok := SavedEnv(folder); !ok || saved != "env_saved" {
			t.Fatalf("SavedEnv = (%q, %v), want (env_saved, true)", saved, ok)
		}
	})

	t.Run("stale pointer at the TTL boundary falls back to saved registration", func(t *testing.T) {
		_, folder, pointer, kept := fixture(t)
		pointerWriteFile(t, kept, `{"environmentId":"env_saved"}`, 0o600, now.Add(-time.Hour))
		pointerWriteFile(t, pointer, `{"environmentId":"env_live"}`, 0o600, now.Add(-PointerTTL))
		env, ok := PointerEnv(pointer, PointerTTL, now)
		if ok || env != "" {
			t.Fatalf("PointerEnv stale = (%q, %v), want (\"\", false)", env, ok)
		}
		env, ok = SavedEnv(folder)
		if !ok || env != "env_saved" {
			t.Fatalf("saved fallback = (%q, %v), want (env_saved, true)", env, ok)
		}
	})

	t.Run("missing pointer falls back to saved registration", func(t *testing.T) {
		_, folder, pointer, kept := fixture(t)
		pointerWriteFile(t, kept, `{"environmentId":"env_saved"}`, 0o600, now.Add(-time.Hour))
		if env, ok := PointerEnv(pointer, PointerTTL, now); ok || env != "" {
			t.Fatalf("PointerEnv missing = (%q, %v), want (\"\", false)", env, ok)
		}
		env, ok := SavedEnv(folder)
		if !ok || env != "env_saved" {
			t.Fatalf("saved fallback = (%q, %v), want (env_saved, true)", env, ok)
		}
	})

	t.Run("malformed fresh pointers fall back to saved registration", func(t *testing.T) {
		cases := map[string]string{
			"invalid json":           `{not json`,
			"array":                  `["env_live"]`,
			"null":                   `null`,
			"number":                 `7`,
			"missing id":             `{"sessionId":"s"}`,
			"blank id":               `{"environmentId":""}`,
			"null id":                `{"environmentId":null}`,
			"non-string id":          `{"environmentId":42}`,
			"invalid utf8":           string([]byte{0xff, 0xfe}),
			"invalid utf8 in string": "{\"environmentId\":\"\xff\"}",
			"empty file":             ``,
			"trailing garbage":       `{"environmentId":"env_live"} extra`,
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				_, folder, pointer, kept := fixture(t)
				pointerWriteFile(t, kept, `{"environmentId":"env_saved"}`, 0o600, now.Add(-time.Hour))
				pointerWriteFile(t, pointer, body, 0o600, now.Add(-time.Hour))
				if env, ok := PointerEnv(pointer, PointerTTL, now); ok || env != "" {
					t.Fatalf("PointerEnv malformed = (%q, %v), want (\"\", false)", env, ok)
				}
				env, ok := SavedEnv(folder)
				if !ok || env != "env_saved" {
					t.Fatalf("saved fallback = (%q, %v), want (env_saved, true)", env, ok)
				}
			})
		}
	})

	t.Run("unreadable fresh pointer falls back to saved registration", func(t *testing.T) {
		_, folder, pointer, kept := fixture(t)
		pointerWriteFile(t, kept, `{"environmentId":"env_saved"}`, 0o600, now.Add(-time.Hour))
		if err := os.MkdirAll(filepath.Dir(pointer), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(pointer, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(pointer, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if env, ok := PointerEnv(pointer, PointerTTL, now); ok || env != "" {
			t.Fatalf("PointerEnv unreadable = (%q, %v), want (\"\", false)", env, ok)
		}
		env, ok := SavedEnv(folder)
		if !ok || env != "env_saved" {
			t.Fatalf("saved fallback = (%q, %v), want (env_saved, true)", env, ok)
		}
	})

	t.Run("saved registration fallback handles malformed records safely", func(t *testing.T) {
		_, folder, _, kept := fixture(t)
		for name, body := range map[string]string{
			"invalid json":           `{not json`,
			"array":                  `["env_saved"]`,
			"null":                   `null`,
			"number":                 `7`,
			"missing id":             `{"sessionId":"s"}`,
			"null id":                `{"environmentId":null}`,
			"non-string id":          `{"environmentId":[]}`,
			"invalid utf8":           string([]byte{0xff}),
			"invalid utf8 in string": "{\"environmentId\":\"\xff\"}",
		} {
			t.Run(name, func(t *testing.T) {
				pointerWriteFile(t, kept, body, 0o600, now.Add(-time.Hour))
				if env, ok := SavedEnv(folder); ok || env != "" {
					t.Fatalf("SavedEnv(%q) = (%q, %v), want (\"\", false)", body, env, ok)
				}
			})
		}
	})

	t.Run("saved registration unreadable is safe", func(t *testing.T) {
		_, folder, _, kept := fixture(t)
		if err := os.MkdirAll(kept, 0o700); err != nil {
			t.Fatal(err)
		}
		if env, ok := SavedEnv(folder); ok || env != "" {
			t.Fatalf("SavedEnv unreadable = (%q, %v), want (\"\", false)", env, ok)
		}
	})
}

func TestKeepHostFreshPointerCopiesAndExcludesPIDFields(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	base := t.TempDir()
	account := filepath.Join(base, "account")
	folder := filepath.Join(base, "repo")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	pointer := HostPointer(account, folder)
	body := `{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone",` +
		`"pid":99,"procStart":"12345","extra":{"pid":7,"keep":[1,true,null]}}`
	pointerWriteFile(t, pointer, body, 0o600, now.Add(-time.Hour))

	if err := keepHostAt(account, folder, now); err != nil {
		t.Fatalf("keepHostAt: %v", err)
	}
	kept := pointerKeptPath(folder)
	got := pointerReadBytes(t, kept)
	assertSameJSON(t, []byte(got), []byte(
		`{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone",`+
			`"extra":{"pid":7,"keep":[1,true,null]}}`), "kept registration")
	if after := pointerReadBytes(t, pointer); after != body {
		t.Errorf("fresh pointer was modified:\n got  %s\n want %s", after, body)
	}
	info, err := os.Stat(kept)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != PrivateFileMode {
		t.Errorf("kept mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
	}
	dirInfo, err := os.Stat(filepath.Dir(kept))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != PrivateDirMode {
		t.Errorf("kept parent mode = %04o, want %04o", dirInfo.Mode().Perm(), PrivateDirMode)
	}
	entries, err := os.ReadDir(filepath.Dir(kept))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "rc-host.json" {
		t.Errorf("kept directory entries = %v, want only rc-host.json and no temp", entries)
	}
}

func TestKeepHostStaleOrMissingPointerRestoresFromSavedRegistration(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	fixture := func(t *testing.T) (base, account, folder, pointer, kept string) {
		t.Helper()
		base = t.TempDir()
		account = filepath.Join(base, "account")
		folder = filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		return base, account, folder, HostPointer(account, folder), pointerKeptPath(folder)
	}

	t.Run("boundary at PointerTTL restores pointer from saved registration", func(t *testing.T) {
		_, account, folder, pointer, kept := fixture(t)
		keptBody := `{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone"}`
		pointerWriteFile(t, kept, keptBody, 0o600, now.Add(-2*time.Hour))
		pointerWriteFile(t, pointer, `{"sessionId":"old","environmentId":"env_old"}`, 0o600, now.Add(-PointerTTL))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt: %v", err)
		}
		assertSameJSON(t, []byte(pointerReadBytes(t, pointer)), []byte(keptBody), "restored pointer at TTL boundary")
		if got := pointerReadBytes(t, kept); got != keptBody {
			t.Errorf("saved registration was modified: %s", got)
		}
	})

	t.Run("stale pointer is restored from saved registration without pid or procStart", func(t *testing.T) {
		_, account, folder, pointer, kept := fixture(t)
		keptBody := `{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone",` +
			`"pid":42,"procStart":"777","extra":{"pid":8,"keep":"yes"}}`
		pointerWriteFile(t, kept, keptBody, 0o600, now.Add(-2*time.Hour))
		pointerWriteFile(t, pointer, `{"sessionId":"old","environmentId":"env_old","pid":1}`, 0o600, time.Unix(0, 0))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt: %v", err)
		}
		got := pointerReadBytes(t, pointer)
		assertSameJSON(t, []byte(got), []byte(
			`{"sessionId":"session_01A","environmentId":"env_01K","source":"standalone",`+
				`"extra":{"pid":8,"keep":"yes"}}`), "restored pointer")
		if after := pointerReadBytes(t, kept); after != keptBody {
			t.Errorf("saved registration was modified by stale restore: %s", after)
		}
		info, err := os.Stat(pointer)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != PrivateFileMode {
			t.Errorf("restored pointer mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
		}
		if !info.ModTime().After(time.Unix(0, 0)) {
			t.Errorf("restored pointer mtime = %v, want refreshed", info.ModTime())
		}
		entries, err := os.ReadDir(filepath.Dir(pointer))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "bridge-pointer.json" {
			t.Errorf("pointer directory entries = %v, want only bridge-pointer.json and no temp", entries)
		}
	})

	t.Run("missing pointer is created from saved registration without pid or procStart", func(t *testing.T) {
		_, account, folder, pointer, kept := fixture(t)
		keptBody := `{"sessionId":"session_01A","environmentId":"env_01K","pid":12,"procStart":"99","extra":true}`
		pointerWriteFile(t, kept, keptBody, 0o600, now.Add(-2*time.Hour))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt: %v", err)
		}
		assertSameJSON(t, []byte(pointerReadBytes(t, pointer)), []byte(
			`{"sessionId":"session_01A","environmentId":"env_01K","extra":true}`), "created pointer")
		if after := pointerReadBytes(t, kept); after != keptBody {
			t.Errorf("saved registration was modified by missing-pointer restore: %s", after)
		}
		parent, err := os.Stat(filepath.Dir(pointer))
		if err != nil {
			t.Fatal(err)
		}
		if parent.Mode().Perm() != PrivateDirMode {
			t.Errorf("pointer parent mode = %04o, want %04o", parent.Mode().Perm(), PrivateDirMode)
		}
		entries, err := os.ReadDir(filepath.Dir(pointer))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "bridge-pointer.json" {
			t.Errorf("pointer directory entries = %v, want only bridge-pointer.json and no temp", entries)
		}
	})

	t.Run("missing pointer and saved registration is a no-op", func(t *testing.T) {
		base, account, folder, pointer, kept := fixture(t)
		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt first start: %v", err)
		}
		if _, err := os.Lstat(pointer); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("first start created a pointer: %v", err)
		}
		if _, err := os.Lstat(kept); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("first start created a saved registration: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(account, "projects")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("first start created the account projects directory: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(base, "account")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("first start created the account directory: %v", err)
		}
	})

	t.Run("fresh pointer just under TTL wins over saved registration", func(t *testing.T) {
		_, account, folder, pointer, kept := fixture(t)
		pointerBody := `{"sessionId":"session_live","environmentId":"env_live","pid":9}`
		pointerWriteFile(t, kept, `{"sessionId":"session_saved","environmentId":"env_saved"}`, 0o600, now.Add(-2*time.Hour))
		pointerWriteFile(t, pointer, pointerBody, 0o600, now.Add(-(PointerTTL - time.Nanosecond)))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt: %v", err)
		}
		assertSameJSON(t, []byte(pointerReadBytes(t, kept)), []byte(
			`{"sessionId":"session_live","environmentId":"env_live"}`), "fresh pointer copy")
		if got := pointerReadBytes(t, pointer); got != pointerBody {
			t.Errorf("fresh pointer was modified: %s", got)
		}
	})
}

func TestKeepHostMalformedSourceIsLeftAlone(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	badSources := map[string]string{
		"invalid json":           `{not json`,
		"array":                  `[]`,
		"null":                   `null`,
		"string":                 `"value"`,
		"number":                 `5`,
		"invalid utf8":           string([]byte{0xff, 0xfe}),
		"invalid utf8 in string": "{\"sessionId\":\"\xff\"}",
		"empty":                  ``,
	}

	t.Run("malformed fresh pointer leaves both records alone", func(t *testing.T) {
		for name, body := range badSources {
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				account := filepath.Join(base, "account")
				folder := filepath.Join(base, "repo")
				if err := os.Mkdir(folder, 0o700); err != nil {
					t.Fatal(err)
				}
				pointer, kept := HostPointer(account, folder), pointerKeptPath(folder)
				pointerBody := body
				keptBody := `{"sessionId":"saved","environmentId":"env_saved"}`
				pointerWriteFile(t, pointer, pointerBody, 0o600, now.Add(-time.Hour))
				pointerWriteFile(t, kept, keptBody, 0o600, now.Add(-2*time.Hour))
				keptInfo, err := os.Stat(kept)
				if err != nil {
					t.Fatal(err)
				}

				if err := keepHostAt(account, folder, now); err != nil {
					t.Fatalf("keepHostAt malformed fresh pointer: %v", err)
				}
				if got := pointerReadBytes(t, pointer); got != pointerBody {
					t.Errorf("malformed fresh pointer was rewritten: %q", got)
				}
				if got := pointerReadBytes(t, kept); got != keptBody {
					t.Errorf("saved registration changed on malformed fresh pointer: %q", got)
				}
				after, err := os.Stat(kept)
				if err != nil {
					t.Fatal(err)
				}
				if !after.ModTime().Equal(keptInfo.ModTime()) {
					t.Errorf("saved registration mtime changed: %v -> %v", keptInfo.ModTime(), after.ModTime())
				}
			})
		}
	})

	t.Run("malformed saved registration leaves stale pointer alone", func(t *testing.T) {
		for name, body := range badSources {
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				account := filepath.Join(base, "account")
				folder := filepath.Join(base, "repo")
				if err := os.Mkdir(folder, 0o700); err != nil {
					t.Fatal(err)
				}
				pointer, kept := HostPointer(account, folder), pointerKeptPath(folder)
				pointerBody := `{"sessionId":"session_01A","environmentId":"env_01K"}`
				stale := now.Add(-4 * time.Hour)
				pointerWriteFile(t, pointer, pointerBody, 0o600, stale)
				pointerWriteFile(t, kept, body, 0o600, stale)
				pointerInfo, err := os.Stat(pointer)
				if err != nil {
					t.Fatal(err)
				}

				if err := keepHostAt(account, folder, now); err != nil {
					t.Fatalf("keepHostAt malformed saved registration: %v", err)
				}
				if got := pointerReadBytes(t, pointer); got != pointerBody {
					t.Errorf("stale pointer changed on malformed saved registration: %q", got)
				}
				if got := pointerReadBytes(t, kept); got != body {
					t.Errorf("malformed saved registration was rewritten: %q", got)
				}
				after, err := os.Stat(pointer)
				if err != nil {
					t.Fatal(err)
				}
				if !after.ModTime().Equal(pointerInfo.ModTime()) {
					t.Errorf("stale pointer mtime changed: %v -> %v", pointerInfo.ModTime(), after.ModTime())
				}
			})
		}
	})

	t.Run("malformed fresh pointer with absent saved registration creates nothing", func(t *testing.T) {
		base := t.TempDir()
		account := filepath.Join(base, "account")
		folder := filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		pointer, kept := HostPointer(account, folder), pointerKeptPath(folder)
		pointerBody := `{not json`
		pointerWriteFile(t, pointer, pointerBody, 0o600, now.Add(-time.Hour))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt malformed fresh pointer: %v", err)
		}
		if got := pointerReadBytes(t, pointer); got != pointerBody {
			t.Errorf("malformed fresh pointer was rewritten: %q", got)
		}
		if _, err := os.Lstat(kept); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("malformed fresh pointer created a saved registration: %v", err)
		}
		if _, err := os.Lstat(filepath.Dir(kept)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("malformed fresh pointer created .claude: %v", err)
		}
	})

	t.Run("missing pointer with unreadable saved registration is a no-op", func(t *testing.T) {
		base := t.TempDir()
		account := filepath.Join(base, "account")
		folder := filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		pointer, kept := HostPointer(account, folder), pointerKeptPath(folder)
		if err := os.MkdirAll(kept, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt unreadable saved registration: %v", err)
		}
		if _, err := os.Lstat(pointer); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unreadable saved registration created a pointer: %v", err)
		}
	})

	t.Run("unreadable fresh pointer leaves saved registration alone", func(t *testing.T) {
		base := t.TempDir()
		account := filepath.Join(base, "account")
		folder := filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		pointer, kept := HostPointer(account, folder), pointerKeptPath(folder)
		if err := os.MkdirAll(pointer, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(pointer, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		keptBody := `{"sessionId":"saved","environmentId":"env_saved"}`
		pointerWriteFile(t, kept, keptBody, 0o600, now.Add(-2*time.Hour))

		if err := keepHostAt(account, folder, now); err != nil {
			t.Fatalf("keepHostAt unreadable fresh pointer: %v", err)
		}
		if got := pointerReadBytes(t, kept); got != keptBody {
			t.Errorf("unreadable fresh pointer changed saved registration: %q", got)
		}
	})
}

func TestKeepHostForLaunchDirectSessionPinSkipsRegistrationUpdate(t *testing.T) {
	newFixture := func(t *testing.T) (account, folder, pointer, kept string) {
		t.Helper()
		base := t.TempDir()
		account = filepath.Join(base, "account")
		folder = filepath.Join(base, "repo")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		pointer, kept = HostPointer(account, folder), pointerKeptPath(folder)
		pointerWriteFile(t, pointer, `{"sessionId":"session_01A","environmentId":"env_01K","pid":99}`,
			0o600, time.Now().Add(time.Hour))
		return account, folder, pointer, kept
	}

	t.Run("direct session pin skips the folder registration update", func(t *testing.T) {
		account, folder, pointer, kept := newFixture(t)
		passthrough := []string{"--session-id", "session_01PIN", "--spawn=worktree"}
		if !DirectSessionPin(passthrough) {
			t.Fatal("DirectSessionPin did not recognize a bare --session-id passthrough")
		}
		if err := KeepHostForLaunch(account, folder, passthrough); err != nil {
			t.Fatalf("KeepHostForLaunch: %v", err)
		}
		if _, err := os.Lstat(kept); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("direct session pin wrote the saved registration: %v", err)
		}
		if _, err := os.Lstat(filepath.Dir(kept)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("direct session pin created .claude: %v", err)
		}
		if got := pointerReadBytes(t, pointer); got !=
			`{"sessionId":"session_01A","environmentId":"env_01K","pid":99}` {
			t.Errorf("direct session pin changed the pointer: %q", got)
		}
	})

	t.Run("without a direct session pin the folder registration is kept", func(t *testing.T) {
		account, folder, _, kept := newFixture(t)
		passthrough := []string{"--spawn=worktree"}
		if DirectSessionPin(passthrough) {
			t.Fatal("DirectSessionPin rejected a passthrough without --session-id")
		}
		if err := KeepHostForLaunch(account, folder, passthrough); err != nil {
			t.Fatalf("KeepHostForLaunch: %v", err)
		}
		assertSameJSON(t, []byte(pointerReadBytes(t, kept)), []byte(
			`{"sessionId":"session_01A","environmentId":"env_01K"}`), "kept registration without pin")
	})

	t.Run("launcher passthrough parser feeds the pin skip", func(t *testing.T) {
		account, folder, _, kept := newFixture(t)
		args, err := ParseLauncherArgs([]string{"route-a", "--", "--session-id", "session_01PIN"})
		if err != nil {
			t.Fatalf("ParseLauncherArgs: %v", err)
		}
		if !DirectSessionPin(args.Passthrough) {
			t.Fatalf("DirectSessionPin(%q) = false, want true", args.Passthrough)
		}
		if err := KeepHostForLaunch(account, folder, args.Passthrough); err != nil {
			t.Fatalf("KeepHostForLaunch: %v", err)
		}
		if _, err := os.Lstat(kept); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("parsed direct session pin wrote the saved registration: %v", err)
		}
	})

	t.Run("pin detection matches the exact passthrough token only", func(t *testing.T) {
		for _, args := range [][]string{
			nil,
			{},
			{"--continue"},
			{"--session", "x"},
			{"--session-id=session_01PIN"},
			{"--spawn=worktree", "route"},
		} {
			if DirectSessionPin(args) {
				t.Errorf("DirectSessionPin(%q) = true, want false", args)
			}
		}
		if !DirectSessionPin([]string{"--continue", "--session-id", "session_01PIN"}) {
			t.Error("DirectSessionPin did not find --session-id after another flag")
		}
	})
}
