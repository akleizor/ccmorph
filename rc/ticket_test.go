package rc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func probeExclusiveFlock(path string) error {
	return probeFlock(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func probeSharedFlock(path string) error {
	return probeFlock(path, syscall.LOCK_SH|syscall.LOCK_NB)
}

func probeFlock(path string, how int) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func isWouldBlock(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func seedWordSeq(t *testing.T, path, body string) {
	t.Helper()
	dir := filepath.Dir(wordSeqPath(path))
	if err := os.MkdirAll(dir, PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wordSeqPath(path), []byte(body), PrivateFileMode); err != nil {
		t.Fatal(err)
	}
}

func readSeqBytes(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(wordSeqPath(path))
	if err != nil {
		t.Fatalf("read seq %s: %v", wordSeqPath(path), err)
	}
	return string(body)
}

func TestTicketLedgerAndLanding(t *testing.T) {
	t.Run("seq-ledger-tracks-next-and-landed", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		first, err := TakeTicket(path)
		if err != nil || first != 1 {
			t.Fatalf("first TakeTicket = %d, %v; want 1, nil", first, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 2, "landed": 0}` {
			t.Errorf("seq after first ticket = %q, want next 2 landed 0", got)
		}
		second, err := TakeTicket(path)
		if err != nil || second != 2 {
			t.Fatalf("second TakeTicket = %d, %v; want 2, nil", second, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 0}` {
			t.Errorf("seq after second ticket = %q, want next 3 landed 0", got)
		}
		if overtaken, err := Overtaken(0, path); err != nil || overtaken {
			t.Errorf("Overtaken(0) before landing = %v, %v; want false, nil", overtaken, err)
		}
		if overtaken, err := Overtaken(1, path); err != nil || overtaken {
			t.Errorf("Overtaken(1) before landing = %v, %v; want false, nil", overtaken, err)
		}
		if landed, err := LandWord("word-1", first, path); err != nil || !landed {
			t.Fatalf("LandWord(word-1, 1) = %v, %v; want true, nil", landed, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 1}` {
			t.Errorf("seq after ticket 1 lands = %q, want next 3 landed 1", got)
		}
		if word, ok := ReadInference(path); !ok || word != "word-1" {
			t.Errorf("word after ticket 1 lands = %q, %v; want word-1, true", word, ok)
		}
		if overtaken, err := Overtaken(0, path); err != nil || !overtaken {
			t.Errorf("Overtaken(0) after landed 1 = %v, %v; want true, nil", overtaken, err)
		}
		if overtaken, err := Overtaken(1, path); err != nil || overtaken {
			t.Errorf("Overtaken(1) after landed 1 = %v, %v; want false, nil", overtaken, err)
		}

		third, err := TakeTicket(path)
		if err != nil || third != 3 {
			t.Fatalf("third TakeTicket = %d, %v; want 3, nil", third, err)
		}
		if landed, err := LandWord("word-3", third, path); err != nil || !landed {
			t.Fatalf("LandWord(word-3, 3) = %v, %v; want true, nil", landed, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 4, "landed": 3}` {
			t.Errorf("seq after ticket 3 lands = %q, want next 4 landed 3", got)
		}
		if landed, err := LandWord("stale-1", first, path); err != nil || landed {
			t.Errorf("LandWord(stale-1, 1) after landed 3 = %v, %v; want false, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "word-3" {
			t.Errorf("word after refused stale ticket = %q, %v; want word-3, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 4, "landed": 3}` {
			t.Errorf("seq after refused stale ticket = %q, want unchanged next 4 landed 3", got)
		}
		if landed, err := LandWord("word-3-again", third, path); err != nil || !landed {
			t.Errorf("LandWord with equal landed ticket = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "word-3-again" {
			t.Errorf("word after equal-ticket land = %q, %v; want word-3-again, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 4, "landed": 3}` {
			t.Errorf("seq after equal-ticket land = %q, want next 4 landed 3", got)
		}
		beforeDirect := readSeqBytes(t, path)
		if landed, err := Land("direct", nil, path); err != nil || !landed {
			t.Fatalf("direct Land = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "direct" {
			t.Errorf("word after direct Land = %q, %v; want direct, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != beforeDirect {
			t.Errorf("direct Land changed seq to %q, want %q", got, beforeDirect)
		}
	})

	t.Run("python-seq-bytes-and-format", func(t *testing.T) {
		bridge := t.TempDir()
		path := InferencePath(bridge)
		expectedSeq := filepath.Join(bridge, ".inference.seq")
		expectedLock := filepath.Join(bridge, ".inference.lock")
		if got := wordSeqPath(path); got != expectedSeq {
			t.Fatalf("wordSeqPath = %q, want %q", got, expectedSeq)
		}
		if got := wordLockPath(path); got != expectedLock {
			t.Fatalf("wordLockPath = %q, want %q", got, expectedLock)
		}
		ticket, err := TakeTicket(path)
		if err != nil || ticket != 1 {
			t.Fatalf("TakeTicket = %d, %v; want 1, nil", ticket, err)
		}
		info, err := os.Stat(expectedSeq)
		if err != nil {
			t.Fatalf("stat seq: %v", err)
		}
		if info.Mode().Perm() != PrivateFileMode {
			t.Errorf("seq mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
		}
		body, err := os.ReadFile(expectedSeq)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"next": 2, "landed": 0}` {
			t.Errorf("seq bytes = %q, want Python json.dumps spacing and no newline", body)
		}
		if bytes.HasSuffix(body, []byte("\n")) {
			t.Errorf("seq bytes %q unexpectedly end with newline", body)
		}
		if landed, err := LandWord("word", ticket, path); err != nil || !landed {
			t.Fatalf("LandWord = %v, %v; want true, nil", landed, err)
		}
		body, err = os.ReadFile(expectedSeq)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"next": 2, "landed": 1}` {
			t.Errorf("seq bytes after land = %q, want next 2 landed 1", body)
		}
		lockInfo, err := os.Stat(expectedLock)
		if err != nil {
			t.Fatalf("stat lock: %v", err)
		}
		if !lockInfo.Mode().IsRegular() {
			t.Errorf("lock mode = %v, want regular file", lockInfo.Mode())
		}
		if lockInfo.Mode().Perm()&0o077 != 0 {
			t.Errorf("lock mode = %04o leaks permissions beyond owner", lockInfo.Mode().Perm())
		}
	})

	t.Run("python-seq-fixture-read-and-updated", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		seedWordSeq(t, path, `{"next": 7, "landed": 5}`)
		if overtaken, err := Overtaken(4, path); err != nil || !overtaken {
			t.Errorf("Overtaken(4) on Python fixture = %v, %v; want true, nil", overtaken, err)
		}
		if overtaken, err := Overtaken(5, path); err != nil || overtaken {
			t.Errorf("Overtaken(5) on Python fixture = %v, %v; want false, nil", overtaken, err)
		}
		ticket, err := TakeTicket(path)
		if err != nil || ticket != 7 {
			t.Fatalf("TakeTicket on Python fixture = %d, %v; want 7, nil", ticket, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 8, "landed": 5}` {
			t.Errorf("updated Python fixture seq = %q, want next 8 landed 5", got)
		}
		if landed, err := LandWord("fixture-word", 7, path); err != nil || !landed {
			t.Fatalf("LandWord on Python fixture = %v, %v; want true, nil", landed, err)
		}
		if got := readSeqBytes(t, path); got != `{"next": 8, "landed": 7}` {
			t.Errorf("landed Python fixture seq = %q, want next 8 landed 7", got)
		}
		if word, ok := ReadInference(path); !ok || word != "fixture-word" {
			t.Errorf("fixture word = %q, %v; want fixture-word, true", word, ok)
		}

		reordered := InferencePath(t.TempDir())
		seedWordSeq(t, reordered, "{\n  \"landed\": 9,\n  \"next\": 4\n}\n")
		ticket, err = TakeTicket(reordered)
		if err != nil || ticket != 4 {
			t.Fatalf("TakeTicket on reordered fixture = %d, %v; want 4, nil", ticket, err)
		}
		if got := readSeqBytes(t, reordered); got != `{"next": 5, "landed": 9}` {
			t.Errorf("reordered fixture seq = %q, want next 5 landed 9", got)
		}

		ahead := InferencePath(t.TempDir())
		seedWordSeq(t, ahead, `{"next": 2, "landed": 0}`)
		if landed, err := LandWord("ahead-word", 5, ahead); err != nil || !landed {
			t.Fatalf("LandWord with ticket ahead of next = %v, %v; want true, nil", landed, err)
		}
		if got := readSeqBytes(t, ahead); got != `{"next": 6, "landed": 5}` {
			t.Errorf("seq with ahead ticket = %q, want next 6 landed 5", got)
		}
	})

	t.Run("python-coerced-seq-values", func(t *testing.T) {
		cases := []struct {
			name       string
			body       string
			next       int
			wantTicket int
			wantSeq    string
		}{
			{name: "bool-and-false", body: `{"next": true, "landed": false}`, next: 1, wantTicket: 1, wantSeq: `{"next": 2, "landed": 0}`},
			{name: "numeric-strings", body: `{"next": "6", "landed": "2"}`, next: 6, wantTicket: 6, wantSeq: `{"next": 7, "landed": 2}`},
			{name: "truncated-floats", body: `{"next": 3.9, "landed": -0.5}`, next: 3, wantTicket: 3, wantSeq: `{"next": 4, "landed": 0}`},
			{name: "exponent", body: `{"next": 1e2, "landed": 0}`, next: 100, wantTicket: 100, wantSeq: `{"next": 101, "landed": 0}`},
			{name: "underscores-in-string", body: `{"next": "1_0", "landed": 0}`, next: 10, wantTicket: 10, wantSeq: `{"next": 11, "landed": 0}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := InferencePath(t.TempDir())
				seedWordSeq(t, path, tc.body)
				gotNext, _ := readWordSeq(path)
				if gotNext != tc.next {
					t.Errorf("readWordSeq next = %d, want %d", gotNext, tc.next)
				}
				ticket, err := TakeTicket(path)
				if err != nil || ticket != tc.wantTicket {
					t.Fatalf("TakeTicket = %d, %v; want %d, nil", ticket, err, tc.wantTicket)
				}
				if got := readSeqBytes(t, path); got != tc.wantSeq {
					t.Errorf("seq after TakeTicket = %q, want %q", got, tc.wantSeq)
				}
			})
		}
	})

	t.Run("malformed-seq-defaults-like-python", func(t *testing.T) {
		cases := []struct {
			name    string
			missing bool
			body    string
		}{
			{name: "missing-file", missing: true},
			{name: "empty-file", body: ""},
			{name: "invalid-json", body: "{"},
			{name: "not-object", body: `[]`},
			{name: "null-object", body: `null`},
			{name: "missing-landed", body: `{"next": 5}`},
			{name: "missing-next", body: `{"landed": 5}`},
			{name: "non-int-landed", body: `{"next": 2, "landed": "three"}`},
			{name: "null-landed", body: `{"next": 2, "landed": null}`},
			{name: "array-next", body: `{"next": [], "landed": 0}`},
			{name: "fractional-string", body: `{"next": "2.5", "landed": 0}`},
			{name: "invalid-underscore-string", body: `{"next": "1__0", "landed": 0}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := InferencePath(t.TempDir())
				if !tc.missing {
					seedWordSeq(t, path, tc.body)
				}
				next, landed := readWordSeq(path)
				if next != 1 || landed != 0 {
					t.Fatalf("readWordSeq = %d, %d; want 1, 0", next, landed)
				}
				if overtaken, err := Overtaken(0, path); err != nil || overtaken {
					t.Errorf("Overtaken(0) = %v, %v; want false, nil", overtaken, err)
				}
				if overtaken, err := Overtaken(-1, path); err != nil || !overtaken {
					t.Errorf("Overtaken(-1) = %v, %v; want true, nil", overtaken, err)
				}
				ticket, err := TakeTicket(path)
				if err != nil || ticket != 1 {
					t.Fatalf("TakeTicket = %d, %v; want 1, nil", ticket, err)
				}
				if got := readSeqBytes(t, path); got != `{"next": 2, "landed": 0}` {
					t.Errorf("seq after recovery = %q, want next 2 landed 0", got)
				}
			})
		}
	})
}

func TestTicketOvertakenRejectsEarlierTicket(t *testing.T) {
	t.Run("later-ticket-wins-and-earlier-refuses", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		earlier, err := TakeTicket(path)
		if err != nil || earlier != 1 {
			t.Fatalf("earlier TakeTicket = %d, %v; want 1, nil", earlier, err)
		}
		later, err := TakeTicket(path)
		if err != nil || later != 2 {
			t.Fatalf("later TakeTicket = %d, %v; want 2, nil", later, err)
		}
		if landed, err := LandWord("later-word", later, path); err != nil || !landed {
			t.Fatalf("later LandWord = %v, %v; want true, nil", landed, err)
		}
		if overtaken, err := Overtaken(earlier, path); err != nil || !overtaken {
			t.Errorf("Overtaken(earlier) = %v, %v; want true, nil", overtaken, err)
		}
		if overtaken, err := Overtaken(later, path); err != nil || overtaken {
			t.Errorf("Overtaken(later) = %v, %v; want false, nil", overtaken, err)
		}
		seqBefore := readSeqBytes(t, path)
		if landed, err := LandWord("earlier-word", earlier, path); err != nil || landed {
			t.Errorf("earlier LandWord = %v, %v; want false, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "later-word" {
			t.Errorf("word after refused earlier land = %q, %v; want later-word, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != seqBefore {
			t.Errorf("refused earlier land changed seq to %q, want %q", got, seqBefore)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 2}` {
			t.Errorf("seq after later landed = %q, want next 3 landed 2", got)
		}
	})

	t.Run("earlier-ticket-may-land-before-later-lands", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		earlier, err := TakeTicket(path)
		if err != nil {
			t.Fatal(err)
		}
		later, err := TakeTicket(path)
		if err != nil {
			t.Fatal(err)
		}
		if landed, err := LandWord("earlier-word", earlier, path); err != nil || !landed {
			t.Fatalf("earlier LandWord = %v, %v; want true, nil", landed, err)
		}
		if overtaken, err := Overtaken(earlier, path); err != nil || overtaken {
			t.Errorf("Overtaken(earlier) after its landing = %v, %v; want false, nil", overtaken, err)
		}
		if landed, err := LandWord("later-word", later, path); err != nil || !landed {
			t.Fatalf("later LandWord = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "later-word" {
			t.Errorf("word after later lands = %q, %v; want later-word, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 2}` {
			t.Errorf("seq = %q, want next 3 landed 2", got)
		}
	})

	t.Run("same-ticket-landing-is-not-overtaken", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		ticket, err := TakeTicket(path)
		if err != nil {
			t.Fatal(err)
		}
		if landed, err := LandWord("first-try", ticket, path); err != nil || !landed {
			t.Fatalf("first LandWord = %v, %v; want true, nil", landed, err)
		}
		if landed, err := LandWord("second-try", ticket, path); err != nil || !landed {
			t.Fatalf("same-ticket LandWord = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(path); !ok || word != "second-try" {
			t.Errorf("word = %q, %v; want second-try, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 2, "landed": 1}` {
			t.Errorf("seq = %q, want next 2 landed 1", got)
		}
	})
}

func TestTicketConcurrentTicketsCrossProcess(t *testing.T) {
	t.Run("later-locked-ticket-wins", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		earlier := startHelperProc(t, "take-ticket-wait-land",
			"RC_PATH="+path,
			"RC_WORD=earlier-process-word")
		line := earlier.readLine(t)
		var earlierTicket int
		if n, err := fmt.Sscanf(line, "ticket=%d", &earlierTicket); n != 1 || err != nil {
			t.Fatalf("earlier helper line %q: %v", line, err)
		}
		if earlierTicket != 1 {
			t.Fatalf("earlier helper ticket = %d, want 1", earlierTicket)
		}

		later := startHelperProc(t, "take-and-land",
			"RC_PATH="+path,
			"RC_WORD=later-process-word")
		line = later.readLine(t)
		var laterTicket int
		var laterLanded bool
		if n, err := fmt.Sscanf(line, "ticket=%d landed=%t", &laterTicket, &laterLanded); n != 2 || err != nil {
			t.Fatalf("later helper line %q: %v", line, err)
		}
		if err := later.finish(); err != nil {
			t.Fatalf("later helper: %v", err)
		}
		if laterTicket != 2 || !laterLanded {
			t.Fatalf("later helper = ticket %d landed %v; want 2, true", laterTicket, laterLanded)
		}
		if word, ok := ReadInference(path); !ok || word != "later-process-word" {
			t.Fatalf("word after later helper = %q, %v; want later-process-word, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 2}` {
			t.Fatalf("seq after later helper = %q, want next 3 landed 2", got)
		}

		earlier.closeInput()
		line = earlier.readLine(t)
		var earlierLanded bool
		if n, err := fmt.Sscanf(line, "landed=%t", &earlierLanded); n != 1 || err != nil {
			t.Fatalf("earlier helper landed line %q: %v", line, err)
		}
		if err := earlier.finish(); err != nil {
			t.Fatalf("earlier helper: %v", err)
		}
		if earlierLanded {
			t.Fatal("earlier helper landed after later ticket, want refused")
		}
		if word, ok := ReadInference(path); !ok || word != "later-process-word" {
			t.Errorf("word after earlier helper finished = %q, %v; want later-process-word, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 3, "landed": 2}` {
			t.Errorf("seq after earlier helper finished = %q, want next 3 landed 2", got)
		}
	})

	t.Run("concurrent-take-and-land-unique-tickets", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		const workers = 6
		procs := make([]*helperProc, 0, workers)
		words := make([]string, 0, workers)
		for i := 0; i < workers; i++ {
			word := fmt.Sprintf("worker-%d-word", i)
			words = append(words, word)
			procs = append(procs, startHelperProc(t, "take-and-land",
				"RC_PATH="+path,
				"RC_WORD="+word))
		}
		tickets := make([]int, workers)
		wordByTicket := make([]string, workers+1)
		for i, proc := range procs {
			line := proc.readLine(t)
			var ticket int
			var landed bool
			if n, err := fmt.Sscanf(line, "ticket=%d landed=%t", &ticket, &landed); n != 2 || err != nil {
				t.Fatalf("worker %d line %q: %v", i, line, err)
			}
			if err := proc.finish(); err != nil {
				t.Fatalf("worker %d: %v", i, err)
			}
			tickets[i] = ticket
			if ticket < 1 || ticket > workers {
				t.Fatalf("worker %d ticket = %d, want in 1..%d", i, ticket, workers)
			}
			if wordByTicket[ticket] != "" {
				t.Fatalf("duplicate ticket %d from workers", ticket)
			}
			wordByTicket[ticket] = words[i]
		}
		for ticket := 1; ticket <= workers; ticket++ {
			if wordByTicket[ticket] == "" {
				t.Fatalf("missing ticket %d; tickets=%v", ticket, tickets)
			}
		}
		wantWord := wordByTicket[workers]
		if word, ok := ReadInference(path); !ok || word != wantWord {
			t.Errorf("final word = %q, %v; want max-ticket word %q", word, ok, wantWord)
		}
		wantSeq := fmt.Sprintf(`{"next": %d, "landed": %d}`, workers+1, workers)
		if got := readSeqBytes(t, path); got != wantSeq {
			t.Errorf("final seq = %q, want %q", got, wantSeq)
		}
	})
}

func TestTicketWordLockProtocol(t *testing.T) {
	t.Run("lock-file-path-and-exclusive-flock", func(t *testing.T) {
		bridge := t.TempDir()
		path := InferencePath(bridge)
		expectedLock := filepath.Join(bridge, ".inference.lock")
		if got := wordLockPath(path); got != expectedLock {
			t.Fatalf("wordLockPath = %q, want %q", got, expectedLock)
		}
		holder := startHelperProc(t, "hold-word-lock", "RC_PATH="+path)
		if line := holder.readLine(t); line != "locked" {
			t.Fatalf("holder line = %q, want locked", line)
		}
		info, err := os.Stat(expectedLock)
		if err != nil {
			t.Fatalf("stat lock after helper holds it: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Errorf("lock is not a regular file: %v", info.Mode())
		}
		if err := probeExclusiveFlock(expectedLock); !isWouldBlock(err) {
			t.Fatalf("probe while helper holds word lock = %v, want EWOULDBLOCK", err)
		}
		if err := probeSharedFlock(expectedLock); !isWouldBlock(err) {
			t.Fatalf("shared probe while helper holds word lock = %v, want EWOULDBLOCK", err)
		}
		holder.closeInput()
		if err := holder.finish(); err != nil {
			t.Fatalf("holder: %v", err)
		}
		if err := probeExclusiveFlock(expectedLock); err != nil {
			t.Fatalf("probe after helper releases word lock = %v, want nil", err)
		}
		lock, err := wordLock(path)
		if err != nil {
			t.Fatalf("wordLock: %v", err)
		}
		if err := probeExclusiveFlock(expectedLock); !isWouldBlock(err) {
			t.Errorf("probe while Go holds word lock = %v, want EWOULDBLOCK", err)
		}
		if err := probeSharedFlock(expectedLock); !isWouldBlock(err) {
			t.Errorf("shared probe while Go holds word lock = %v, want EWOULDBLOCK", err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if err := probeExclusiveFlock(expectedLock); err != nil {
			t.Errorf("probe after Go releases word lock = %v, want nil", err)
		}
	})

	t.Run("logical-parent-dotdot-is-preserved", func(t *testing.T) {
		path := "bridge/sessions/../inference"
		if got, want := wordLockPath(path), "bridge/sessions/../.inference.lock"; got != want {
			t.Errorf("wordLockPath(%q) = %q, want %q", path, got, want)
		}
		if got, want := wordSeqPath(path), "bridge/sessions/../.inference.seq"; got != want {
			t.Errorf("wordSeqPath(%q) = %q, want %q", path, got, want)
		}
		if got := siblingPath("inference", ".lock"); got != ".inference.lock" {
			t.Errorf("siblingPath on basename-only = %q, want .inference.lock", got)
		}
	})
}

func TestTicketSwitchLock(t *testing.T) {
	t.Run("switch-lock-file-path-and-exclusive-flock", func(t *testing.T) {
		bridge := filepath.Join(t.TempDir(), "state")
		expectedLock := filepath.Join(bridge, ".switch.lock")
		holder := startHelperProc(t, "hold-switch-lock", "RC_BRIDGE="+bridge)
		if line := holder.readLine(t); line != "locked" {
			t.Fatalf("holder line = %q, want locked", line)
		}
		info, err := os.Stat(expectedLock)
		if err != nil {
			t.Fatalf("stat switch lock after helper holds it: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Errorf("switch lock is not a regular file: %v", info.Mode())
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("switch lock mode = %04o leaks permissions beyond owner", info.Mode().Perm())
		}
		if err := probeExclusiveFlock(expectedLock); !isWouldBlock(err) {
			t.Fatalf("probe while helper holds switch lock = %v, want EWOULDBLOCK", err)
		}
		if err := probeSharedFlock(expectedLock); !isWouldBlock(err) {
			t.Fatalf("shared probe while helper holds switch lock = %v, want EWOULDBLOCK", err)
		}
		wordLockFile, err := wordLock(InferencePath(bridge))
		if err != nil {
			t.Fatalf("word lock while switch lock held: %v", err)
		}
		if err := wordLockFile.Close(); err != nil {
			t.Fatal(err)
		}
		holder.closeInput()
		if err := holder.finish(); err != nil {
			t.Fatalf("holder: %v", err)
		}
		if err := probeExclusiveFlock(expectedLock); err != nil {
			t.Fatalf("probe after helper releases switch lock = %v, want nil", err)
		}

		lock, err := SwitchLock(bridge)
		if err != nil {
			t.Fatalf("SwitchLock: %v", err)
		}
		if err := probeExclusiveFlock(expectedLock); !isWouldBlock(err) {
			t.Errorf("probe while Go holds switch lock = %v, want EWOULDBLOCK", err)
		}
		if err := probeSharedFlock(expectedLock); !isWouldBlock(err) {
			t.Errorf("shared probe while Go holds switch lock = %v, want EWOULDBLOCK", err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if err := probeExclusiveFlock(expectedLock); err != nil {
			t.Errorf("probe after Go releases switch lock = %v, want nil", err)
		}
	})
}

func TestTicketEINTRRetry(t *testing.T) {
	t.Run("take-ticket", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		calls := 0
		flock := func(fd, how int) error {
			calls++
			if calls <= 2 {
				return syscall.EINTR
			}
			return syscall.Flock(fd, how)
		}
		ticket, err := takeTicket(path, flock)
		if err != nil || ticket != 1 {
			t.Fatalf("takeTicket = %d, %v; want 1, nil", ticket, err)
		}
		if calls != 3 {
			t.Errorf("flock calls = %d, want 3 (two EINTR then real)", calls)
		}
		if got := readSeqBytes(t, path); got != `{"next": 2, "landed": 0}` {
			t.Errorf("seq = %q, want next 2 landed 0", got)
		}
	})

	t.Run("overtaken", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		seedWordSeq(t, path, `{"next": 5, "landed": 4}`)
		calls := 0
		flock := func(fd, how int) error {
			calls++
			if calls <= 1 {
				return syscall.EINTR
			}
			return syscall.Flock(fd, how)
		}
		overtaken, err := overtaken(3, path, flock)
		if err != nil || !overtaken {
			t.Fatalf("overtaken(3) = %v, %v; want true, nil", overtaken, err)
		}
		if calls != 2 {
			t.Errorf("flock calls = %d, want 2 (one EINTR then real)", calls)
		}
	})

	t.Run("land-word", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		calls := 0
		flock := func(fd, how int) error {
			calls++
			if calls <= 2 {
				return syscall.EINTR
			}
			return syscall.Flock(fd, how)
		}
		landed, err := landWord("word", 1, path, flock)
		if err != nil || !landed {
			t.Fatalf("landWord = %v, %v; want true, nil", landed, err)
		}
		if calls != 3 {
			t.Errorf("flock calls = %d, want 3 (two EINTR then real)", calls)
		}
		if word, ok := ReadInference(path); !ok || word != "word" {
			t.Errorf("word = %q, %v; want word, true", word, ok)
		}
		if got := readSeqBytes(t, path); got != `{"next": 2, "landed": 1}` {
			t.Errorf("seq = %q, want next 2 landed 1", got)
		}
	})

	t.Run("switch-lock", func(t *testing.T) {
		bridge := filepath.Join(t.TempDir(), "state")
		calls := 0
		flock := func(fd, how int) error {
			calls++
			if calls <= 1 {
				return syscall.EINTR
			}
			return syscall.Flock(fd, how)
		}
		lock, err := switchLock(bridge, flock)
		if err != nil {
			t.Fatalf("switchLock: %v", err)
		}
		if calls != 2 {
			t.Errorf("flock calls = %d, want 2 (one EINTR then real)", calls)
		}
		lockPath := filepath.Join(bridge, ".switch.lock")
		if err := probeExclusiveFlock(lockPath); !isWouldBlock(err) {
			t.Errorf("probe while switch lock held = %v, want EWOULDBLOCK", err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if err := probeExclusiveFlock(lockPath); err != nil {
			t.Errorf("probe after switch lock released = %v, want nil", err)
		}
	})

	t.Run("non-eintr-error-not-retried", func(t *testing.T) {
		path := InferencePath(t.TempDir())
		calls := 0
		flock := func(int, int) error {
			calls++
			return syscall.EBADF
		}
		if ticket, err := takeTicket(path, flock); !errors.Is(err, syscall.EBADF) {
			t.Errorf("takeTicket error = %d, %v; want EBADF", ticket, err)
		}
		if calls != 1 {
			t.Errorf("flock calls = %d, want 1 (no retry for EBADF)", calls)
		}
		if _, err := os.Stat(wordSeqPath(path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("seq stat after failed lock = %v, want ENOENT", err)
		}
	})
}

func TestTicketHelperProcess(t *testing.T) {
	mode := os.Getenv("RC_HELPER_MODE")
	if mode == "" {
		return
	}
	if err := runTicketHelper(mode); err != nil {
		fmt.Fprintf(os.Stderr, "helper (%s): %v\n", mode, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func runTicketHelper(mode string) error {
	path := os.Getenv("RC_PATH")
	switch mode {
	case "write-inference":
		count, err := strconv.Atoi(os.Getenv("RC_COUNT"))
		if err != nil {
			return fmt.Errorf("RC_COUNT: %w", err)
		}
		word := os.Getenv("RC_WORD")
		target := os.Getenv("RC_INFERENCE_PATH")
		for i := 0; i < count; i++ {
			if err := WriteInference(target, word); err != nil {
				return err
			}
		}
		return nil
	case "hold-word-lock":
		lock, err := wordLock(path)
		if err != nil {
			return err
		}
		defer lock.Close()
		fmt.Println("locked")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		return nil
	case "hold-switch-lock":
		lock, err := SwitchLock(os.Getenv("RC_BRIDGE"))
		if err != nil {
			return err
		}
		defer lock.Close()
		fmt.Println("locked")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		return nil
	case "take-ticket-wait-land":
		ticket, err := TakeTicket(path)
		if err != nil {
			return err
		}
		fmt.Printf("ticket=%d\n", ticket)
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		landed, err := LandWord(os.Getenv("RC_WORD"), ticket, path)
		if err != nil {
			return err
		}
		fmt.Printf("landed=%t\n", landed)
		return nil
	case "take-and-land":
		ticket, err := TakeTicket(path)
		if err != nil {
			return err
		}
		landed, err := LandWord(os.Getenv("RC_WORD"), ticket, path)
		if err != nil {
			return err
		}
		fmt.Printf("ticket=%d landed=%t\n", ticket, landed)
		return nil
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
}

type helperProc struct {
	cmd         *exec.Cmd
	out         *bufio.Reader
	in          io.WriteCloser
	stderr      *bytes.Buffer
	cancel      context.CancelFunc
	stdinClosed bool
	waited      bool
	waitErr     error
}

func startHelperProc(t *testing.T, mode string, env ...string) *helperProc {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTicketHelperProcess$")
	cmd.Env = append(os.Environ(), "RC_HELPER_MODE="+mode)
	cmd.Env = append(cmd.Env, env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatalf("helper stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		t.Fatalf("helper stdout: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start helper %s: %v", mode, err)
	}
	h := &helperProc{
		cmd:    cmd,
		out:    bufio.NewReader(stdout),
		in:     stdin,
		stderr: &stderr,
		cancel: cancel,
	}
	t.Cleanup(func() {
		h.closeInput()
		if !h.waited {
			h.cancel()
			h.waited = true
			_ = h.cmd.Wait()
		}
		h.cancel()
	})
	return h
}

func (h *helperProc) closeInput() {
	if !h.stdinClosed {
		h.stdinClosed = true
		_ = h.in.Close()
	}
}

func (h *helperProc) readLine(t *testing.T) string {
	t.Helper()
	line, err := h.out.ReadString('\n')
	if err != nil {
		h.closeInput()
		if !h.waited {
			h.cancel()
			h.waited = true
			_ = h.cmd.Wait()
		}
		t.Fatalf("helper output: %v (stderr: %s)", err, strings.TrimSpace(h.stderr.String()))
	}
	return strings.TrimSpace(line)
}

func (h *helperProc) finish() error {
	h.closeInput()
	if h.waited {
		return h.waitErr
	}
	h.waited = true
	err := h.cmd.Wait()
	h.cancel()
	if err != nil {
		h.waitErr = fmt.Errorf("%w: %s", err, strings.TrimSpace(h.stderr.String()))
	}
	return h.waitErr
}
