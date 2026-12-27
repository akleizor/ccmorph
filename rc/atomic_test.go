package rc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestAtomicWritePrivateModeAndCleanup(t *testing.T) {
	t.Run("default mode unique same-dir temp and atomic replace", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "up-4242.json")
		first := []byte(`{"edge":4242,"upstream":"http://127.0.0.1:43111"}`)
		var temps []string
		err := AtomicWrite(target, first, AtomicWriteOptions{
			Guard: func() error {
				entries, err := os.ReadDir(dir)
				if err != nil {
					return err
				}
				if len(entries) != 1 {
					return fmt.Errorf("want exactly one same-dir temp before rename, got %d", len(entries))
				}
				name := entries[0].Name()
				if !strings.HasPrefix(name, "up-4242.json.") || !strings.HasSuffix(name, ".tmp") {
					return fmt.Errorf("temp name %q does not follow Python write_json naming", name)
				}
				info, err := entries[0].Info()
				if err != nil {
					return err
				}
				if info.Mode().Perm() != PrivateFileMode {
					return fmt.Errorf("temp mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
				}
				body, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					return err
				}
				if string(body) != string(first) {
					return fmt.Errorf("temp body = %q, want %q", body, first)
				}
				if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("target exists before rename: %v", err)
				}
				temps = append(temps, name)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("AtomicWrite: %v", err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("target mode = %04o, want 0600", info.Mode().Perm())
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != string(first) {
			t.Errorf("target = %q, %v; want %q", got, err, first)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
			t.Errorf("after write dir = %v, %v; want only %s", entries, err, filepath.Base(target))
		}

		second := []byte(`{"edge":4242,"upstream":"http://127.0.0.1:43112"}`)
		err = AtomicWrite(target, second, AtomicWriteOptions{
			Guard: func() error {
				entries, err := os.ReadDir(dir)
				if err != nil {
					return err
				}
				for _, entry := range entries {
					if entry.Name() != filepath.Base(target) {
						temps = append(temps, entry.Name())
					}
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("second AtomicWrite: %v", err)
		}
		if len(temps) != 2 {
			t.Fatalf("observed temp files = %v, want one per write", temps)
		}
		if temps[0] == temps[1] {
			t.Errorf("two writes reused the same temp name %q", temps[0])
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != string(second) {
			t.Errorf("target after second write = %q, %v; want %q", got, err, second)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
			t.Errorf("after second write dir = %v, %v; want only %s", entries, err, filepath.Base(target))
		}
	})

	t.Run("caller-specified mode and edge temp prefix", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "gw.json")
		mode := os.FileMode(0o400)
		var seenTemp string
		err := AtomicWrite(target, []byte(`{"route":"gw"}`), AtomicWriteOptions{
			Mode:       mode,
			TempPrefix: ".gw.json.",
			Guard: func() error {
				entries, err := os.ReadDir(dir)
				if err != nil {
					return err
				}
				if len(entries) != 1 {
					return fmt.Errorf("want one temp, got %d", len(entries))
				}
				seenTemp = entries[0].Name()
				if !strings.HasPrefix(seenTemp, ".gw.json.") || !strings.HasSuffix(seenTemp, ".tmp") {
					return fmt.Errorf("edge temp name %q does not match publish_edge prefix", seenTemp)
				}
				info, err := entries[0].Info()
				if err != nil {
					return err
				}
				if info.Mode().Perm() != mode {
					return fmt.Errorf("edge temp mode = %04o, want %04o", info.Mode().Perm(), mode)
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("AtomicWrite with caller mode: %v", err)
		}
		if seenTemp == "" {
			t.Fatal("guard did not observe the edge temp")
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("target mode = %04o, want %04o", info.Mode().Perm(), mode)
		}
	})

	t.Run("mkdir mode creates parent directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", "edges")
		target := filepath.Join(dir, "gw.json")
		if err := AtomicWrite(target, []byte(`{}`), AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
			t.Fatalf("AtomicWrite with MkdirMode: %v", err)
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Fatalf("parent directory was not created: %v, %v", fi, err)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != `{}` {
			t.Errorf("target = %q, %v; want {}", got, err)
		}
	})

	t.Run("guard failure leaves target and removes temp", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "held.4242.json")
		if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		refused := errors.New("synthetic refusal")
		err := AtomicWrite(target, []byte("new"), AtomicWriteOptions{Guard: func() error { return refused }})
		if !errors.Is(err, refused) {
			t.Fatalf("AtomicWrite error = %v, want %v", err, refused)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
			t.Errorf("target changed after refused write: %q, %v", got, err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
			t.Errorf("dir after refused write = %v, %v; want only %s", entries, err, filepath.Base(target))
		}

		missing := filepath.Join(dir, "up-9999.json")
		err = AtomicWrite(missing, []byte("new"), AtomicWriteOptions{Guard: func() error { return refused }})
		if !errors.Is(err, refused) {
			t.Fatalf("AtomicWrite error = %v, want %v", err, refused)
		}
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("refused first write created target: %v", err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
			t.Errorf("dir after refused first write = %v, %v; want only the old target", entries, err)
		}
	})

	t.Run("rename failure to directory removes temp", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "hosted.json")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		err := AtomicWrite(target, []byte(`{"routes":[]}`), AtomicWriteOptions{})
		if err == nil {
			t.Fatal("AtomicWrite over a directory succeeded")
		}
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
			t.Errorf("dir after failed rename = %v; want only %s and no temp", entries, filepath.Base(target))
		}
	})

	t.Run("invalid path and prefix fail without creating files", func(t *testing.T) {
		if err := AtomicWrite("", []byte("x"), AtomicWriteOptions{}); err == nil {
			t.Error("AtomicWrite accepted an empty path")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "up.json")
		if err := AtomicWrite(target, []byte("x"), AtomicWriteOptions{TempPrefix: "../escape."}); err == nil {
			t.Error("AtomicWrite accepted a temp prefix with a path separator")
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("invalid prefix left files: %v, %v", entries, err)
		}
	})
}

func TestAtomicPrivatePublicationRejectsUnsafeModes(t *testing.T) {
	t.Run("permissive file modes are refused without creating target or temp", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o666, 0o700, 0o600 | os.ModeSetuid} {
			dir := t.TempDir()
			target := filepath.Join(dir, "up-4242.json")
			err := AtomicWrite(target, []byte(`{"edge":4242}`), AtomicWriteOptions{Mode: mode})
			if err == nil {
				t.Errorf("AtomicWrite accepted non-private mode %04o", mode)
			}
			if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("mode %04o created target: %v", mode, statErr)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Errorf("mode %04o left files %v; want none", mode, entries)
			}
		}
	})

	t.Run("permissive mkdir mode is refused before creating the directory", func(t *testing.T) {
		base := t.TempDir()
		parent := filepath.Join(base, "edges")
		target := filepath.Join(parent, "gw.json")
		err := AtomicWrite(target, []byte(`{}`), AtomicWriteOptions{MkdirMode: 0o755})
		if err == nil {
			t.Error("AtomicWrite accepted non-private MkdirMode 0755")
		}
		if _, statErr := os.Lstat(parent); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("non-private MkdirMode created parent %s: %v", parent, statErr)
		}
	})

	t.Run("state record write refuses permissive caller mode", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "hosted.json")
		err := WriteStateRecord(target, HostedRecord{Routes: Some([]string{"gw"})}, AtomicWriteOptions{Mode: 0o644})
		if err == nil {
			t.Error("WriteStateRecord accepted permissive Mode 0644")
		}
		if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("refused state write created target: %v", statErr)
		}
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 0 {
			t.Errorf("refused state write left files %v; want none", entries)
		}
	})

	t.Run("handoff write stays 0600 with owner-only directory regardless of caller modes", func(t *testing.T) {
		base := t.TempDir()
		parent := filepath.Join(base, "bridge")
		target := filepath.Join(parent, "switch-gw.json")
		secret := "synthetic-handoff-credential"
		rec := HandoffRecord{
			Upstream: Some("http://127.0.0.1:43111"),
			Key:      Some(secret),
		}
		sawTemp := false
		err := WriteHandoffRecord(target, rec, AtomicWriteOptions{
			Mode:       0o644,
			MkdirMode:  0o755,
			TempPrefix: "switch-gw.json.",
			Guard: func() error {
				entries, readErr := os.ReadDir(parent)
				if readErr != nil {
					return readErr
				}
				for _, entry := range entries {
					if strings.HasSuffix(entry.Name(), ".tmp") {
						sawTemp = true
						info, infoErr := entry.Info()
						if infoErr != nil {
							return infoErr
						}
						if info.Mode().Perm() != PrivateFileMode {
							return fmt.Errorf("handoff temp mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
						}
					}
				}
				if !sawTemp {
					return errors.New("handoff guard did not observe the in-flight temp file")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("WriteHandoffRecord: %v", err)
		}
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("lstat handoff: %v", err)
		}
		if info.Mode().Perm() != PrivateFileMode {
			t.Errorf("handoff mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
		}
		parentInfo, err := os.Stat(parent)
		if err != nil {
			t.Fatalf("stat handoff parent: %v", err)
		}
		if parentInfo.Mode().Perm() != PrivateDirMode {
			t.Errorf("handoff parent mode = %04o, want %04o", parentInfo.Mode().Perm(), PrivateDirMode)
		}
		body, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read handoff: %v", err)
		}
		if !strings.Contains(string(body), secret) {
			t.Errorf("handoff body %q missing synthetic key for the proxy", body)
		}
		entries, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Errorf("handoff write left temp %s", entry.Name())
			}
		}
	})
}

func TestAtomicReadBoundedNonblocking(t *testing.T) {
	t.Run("reads within the bound and at the exact boundary", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "record.json")
		body := strings.Repeat("a", 32)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadRecordBytes(path, 32)
		if err != nil || string(got) != body {
			t.Errorf("ReadRecordBytes at limit = %q, %v; want %q", got, err, body)
		}
		got, err = ReadRecordBytes(path, 0)
		if err != nil || string(got) != body {
			t.Errorf("ReadRecordBytes default limit = %q, %v; want %q", got, err, body)
		}
	})

	t.Run("oversized files are refused with limit and size", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "big.json")
		if err := os.WriteFile(path, []byte(strings.Repeat("x", 33)), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ReadRecordBytes(path, 32)
		var tooLarge *RecordTooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("ReadRecordBytes oversized error = %v, want *RecordTooLargeError", err)
		}
		if tooLarge.Limit != 32 || tooLarge.Size != 33 || tooLarge.Path != path {
			t.Errorf("RecordTooLargeError = %+v, want path %s limit 32 size 33", tooLarge, path)
		}
		if msg := tooLarge.Error(); !strings.Contains(msg, "limit is 32") || !strings.Contains(msg, "33 bytes") {
			t.Errorf("RecordTooLargeError message = %q", msg)
		}
	})

	t.Run("fifo is refused without blocking", func(t *testing.T) {
		fifo := filepath.Join(t.TempDir(), "record.json")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := ReadRecordBytes(fifo, 128)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, paths.ErrNotRegular) {
				t.Fatalf("ReadRecordBytes FIFO error = %v, want ErrNotRegular", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReadRecordBytes blocked on a FIFO")
		}
	})

	t.Run("directory and missing files return regular-file errors", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := ReadRecordBytes(dir, 16); !errors.Is(err, paths.ErrNotRegular) {
			t.Errorf("ReadRecordBytes(directory) error = %v, want ErrNotRegular", err)
		}
		missing := filepath.Join(dir, "missing.json")
		if _, err := ReadRecordBytes(missing, 16); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ReadRecordBytes(missing) error = %v, want os.ErrNotExist", err)
		}
	})
}

func TestAtomicReadAccountConfigWhole(t *testing.T) {
	t.Run("reads past MaxRecordBytes whole", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".claude.json")
		body := strings.Repeat("h", int(MaxRecordBytes)+4096)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadAccountConfigBytes(path)
		if err != nil || len(got) != len(body) {
			t.Errorf("ReadAccountConfigBytes over a %d-byte config = %d bytes, %v; want the whole file",
				len(body), len(got), err)
		}
	})

	t.Run("fifo and directory are refused without blocking", func(t *testing.T) {
		dir := t.TempDir()
		fifo := filepath.Join(dir, ".claude.json")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := ReadAccountConfigBytes(fifo)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, paths.ErrNotRegular) {
				t.Errorf("ReadAccountConfigBytes FIFO error = %v, want ErrNotRegular", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReadAccountConfigBytes blocked on a FIFO")
		}
		if _, err := ReadAccountConfigBytes(dir); !errors.Is(err, paths.ErrNotRegular) {
			t.Errorf("ReadAccountConfigBytes(directory) error = %v, want ErrNotRegular", err)
		}
		if _, err := ReadAccountConfigBytes(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ReadAccountConfigBytes(missing) error = %v, want os.ErrNotExist", err)
		}
	})
}

func TestAtomicConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "hosted.json")
	const (
		writers         = 8
		writesPerWriter = 10
		readers         = 4
	)
	pad := strings.Repeat("x", 1024)
	recordFor := func(writer, seq int) HostedRecord {
		marker := fmt.Sprintf("writer-%d-seq-%d-%s", writer, seq, pad)
		return HostedRecord{
			Routes: Some([]string{"gw", marker}),
			Overrides: Some(OverrideMap{
				"opus":   "claude-opus-4-6",
				"sonnet": marker,
			}),
			Supervisor: Some(SupervisorRecord{
				PID:     Some(1000 + writer),
				Started: Some(fmt.Sprintf("darwin:%d", seq)),
			}),
		}
	}
	validate := func(rec HostedRecord) error {
		routes, ok := rec.Routes.Get()
		if !ok || len(routes) != 2 || routes[0] != "gw" {
			return fmt.Errorf("routes = %#v", routes)
		}
		marker := routes[1]
		if !strings.HasPrefix(marker, "writer-") || !strings.HasSuffix(marker, "-"+pad) {
			return fmt.Errorf("torn marker %q", marker)
		}
		parts := strings.Split(strings.TrimSuffix(marker, "-"+pad), "-")
		if len(parts) != 4 || parts[0] != "writer" || parts[2] != "seq" {
			return fmt.Errorf("marker shape = %#v", parts)
		}
		writer, err := strconv.Atoi(parts[1])
		if err != nil {
			return fmt.Errorf("marker writer: %w", err)
		}
		seq, err := strconv.Atoi(parts[3])
		if err != nil {
			return fmt.Errorf("marker seq: %w", err)
		}
		overrides, ok := rec.Overrides.Get()
		if !ok || overrides["sonnet"] != marker {
			return fmt.Errorf("overrides marker mismatch: %#v", overrides)
		}
		sup, ok := rec.Supervisor.Get()
		if !ok {
			return errors.New("missing supervisor")
		}
		pid, ok := sup.PID.Get()
		if !ok || pid != 1000+writer {
			return fmt.Errorf("supervisor pid = %d, %v; marker writer %d", pid, ok, writer)
		}
		started, ok := sup.Started.Get()
		if !ok || started != fmt.Sprintf("darwin:%d", seq) {
			return fmt.Errorf("supervisor started = %q, %v; marker seq %d", started, ok, seq)
		}
		return nil
	}

	if err := WriteStateRecord(target, recordFor(0, 0), AtomicWriteOptions{}); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	refused := errors.New("synthetic concurrent refusal")
	type writerResult struct {
		wantErr error
		gotErr  error
	}
	results := make(chan writerResult, writers*writesPerWriter)
	stopReaders := make(chan struct{})
	readerErrs := make(chan error, readers)
	var readersWG sync.WaitGroup
	var reads atomic.Int64
	for i := 0; i < readers; i++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				rec, err := ReadStateRecord[HostedRecord](target)
				if err != nil {
					readerErrs <- fmt.Errorf("concurrent read: %w", err)
					return
				}
				if err := validate(rec); err != nil {
					readerErrs <- err
					return
				}
				reads.Add(1)
				runtime.Gosched()
			}
		}()
	}

	var writersWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func(w int) {
			defer writersWG.Done()
			for seq := 0; seq < writesPerWriter; seq++ {
				opts := AtomicWriteOptions{}
				var wantErr error
				if (w+seq)%3 == 0 {
					wantErr = refused
					opts.Guard = func() error { return refused }
				}
				gotErr := WriteStateRecord(target, recordFor(w, seq), opts)
				results <- writerResult{wantErr: wantErr, gotErr: gotErr}
			}
		}(w)
	}
	writersWG.Wait()
	close(stopReaders)
	readersWG.Wait()
	close(readerErrs)
	for err := range readerErrs {
		t.Error(err)
	}
	close(results)
	successes, failures := 0, 0
	for res := range results {
		if res.wantErr != nil {
			failures++
			if !errors.Is(res.gotErr, res.wantErr) {
				t.Errorf("guarded concurrent write error = %v, want %v", res.gotErr, res.wantErr)
			}
		} else {
			successes++
			if res.gotErr != nil {
				t.Errorf("concurrent write failed: %v", res.gotErr)
			}
		}
	}
	if successes == 0 || failures == 0 {
		t.Fatalf("concurrent run successes=%d failures=%d, want both non-zero", successes, failures)
	}
	if reads.Load() == 0 {
		t.Error("no reader observed the record while writers ran")
	}
	final, err := ReadStateRecord[HostedRecord](target)
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	if err := validate(final); err != nil {
		t.Errorf("final record is not whole: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
		t.Errorf("dir after concurrent writes = %v; want only %s and zero temp leftovers", entries, filepath.Base(target))
	}
}
