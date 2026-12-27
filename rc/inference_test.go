package rc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestInferenceWordChainFixtures(t *testing.T) {
	live := func(profile string) bool { return profile == "llmgate" }
	cases := []struct {
		name    string
		profile string
		account string
		live    func(string) bool
		want    string
	}{
		{name: "duplicate-targets/canonical", profile: "agy,codex", account: "me", live: live, want: "agy,codex"},
		{name: "duplicate-targets/whitespace", profile: " agy , codex , agy ", account: "me", live: live, want: "agy,codex"},
		{name: "duplicate-targets/repeated-pair", profile: "agy,codex,agy,codex", account: "me", live: live, want: "agy,codex"},
		{name: "explicit-account-skipped-in-chain/between", profile: "agy,me,codex", account: "me", live: live, want: "agy,codex"},
		{name: "explicit-account-skipped-in-chain/end", profile: "agy,me", account: "me", live: live, want: "agy"},
		{name: "explicit-account-skipped-in-chain/start", profile: "me,agy", account: "me", live: live, want: "agy"},
		{name: "explicit-account-alone/plain", profile: "me", account: "me", live: live, want: "account"},
		{name: "explicit-account-alone/spaced", profile: " me ", account: "me", live: live, want: "account"},
		{name: "explicit-account-alone/not-routed", profile: "me", account: "me", live: func(string) bool { return true }, want: "account"},
		{name: "empty-segments/double-comma", profile: "agy,,codex", account: "me", live: live, want: "agy,codex"},
		{name: "empty-segments/leading-comma", profile: ",agy", account: "me", live: live, want: "agy"},
		{name: "empty-segments/trailing-comma", profile: "agy,", account: "me", live: live, want: "agy"},
		{name: "empty-segments/spaced-empty-segments", profile: " agy , , codex ", account: "me", live: live, want: "agy,codex"},
		{name: "empty-segments/only-empty", profile: " , , ", account: "me", live: live, want: "route"},
		{name: "route-termination/first", profile: "llmgate,codex", account: "me", live: live, want: "route"},
		{name: "route-termination/last", profile: "agy,llmgate", account: "me", live: live, want: "agy"},
		{name: "route-termination/middle", profile: "agy,llmgate,codex", account: "me", live: live, want: "agy"},
		{name: "route-termination/after-duplicates", profile: "agy,codex,llmgate,codex", account: "me", live: live, want: "agy,codex"},
		{name: "route-termination/standalone-route", profile: "llmgate", account: "me", live: live, want: "route"},
		{name: "standalone-profile", profile: " agy ", account: "me", live: live, want: "agy"},
		{name: "nil-live-edge/chain", profile: "agy,codex", account: "me", live: nil, want: "agy,codex"},
		{name: "nil-live-edge/standalone", profile: "llmgate", account: "me", live: nil, want: "llmgate"},
		{name: "nil-live-edge/account", profile: "me", account: "me", live: nil, want: "account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := InferenceWord(tc.profile, tc.account, tc.live); got != tc.want {
				t.Errorf("InferenceWord(%q, %q) = %q, want %q", tc.profile, tc.account, got, tc.want)
			}
		})
	}

	t.Run("explicit-account-skipped-in-chain/does-not-ask-live-edge", func(t *testing.T) {
		asked := []string{}
		liveEdge := func(profile string) bool {
			asked = append(asked, profile)
			return profile == "agy"
		}
		if got := InferenceWord("me,codex", "me", liveEdge); got != "codex" {
			t.Fatalf("InferenceWord = %q, want codex", got)
		}
		if !sameStrings(asked, []string{"codex"}) {
			t.Fatalf("live edge was asked about %v, want only codex", asked)
		}
	})
}

func TestChainTargetsFixtures(t *testing.T) {
	cases := []struct {
		name string
		word string
		want []string
	}{
		{name: "empty", word: "", want: []string{}},
		{name: "builtin-account", word: "account", want: []string{}},
		{name: "builtin-route", word: "route", want: []string{}},
		{name: "single-profile", word: "agy", want: []string{"agy"}},
		{name: "skips-builtins-and-dedupes", word: " agy , account , route , codex , agy ", want: []string{"agy", "codex"}},
		{name: "empty-segments", word: "agy,,codex,", want: []string{"agy", "codex"}},
		{name: "skips-route-without-stopping", word: "agy,route,codex", want: []string{"agy", "codex"}},
		{name: "builtin-only-chain", word: "account,route", want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ChainTargets(tc.word)
			if !sameStrings(got, tc.want) {
				t.Errorf("ChainTargets(%q) = %#v, want %#v", tc.word, got, tc.want)
			}
		})
	}
}

func TestInferenceReadWriteAtomicAndSessionDistinct(t *testing.T) {
	t.Run("newline-terminated-private-word-and-temp-naming", func(t *testing.T) {
		root := t.TempDir()
		bridge := filepath.Join(root, "bridge")
		path := InferencePath(bridge)
		if want := filepath.Join(bridge, "inference"); path != want {
			t.Fatalf("InferencePath = %q, want %q", path, want)
		}
		if err := WriteInference(path, "agy,codex"); err != nil {
			t.Fatalf("WriteInference: %v", err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read word file: %v", err)
		}
		if string(body) != "agy,codex\n" {
			t.Errorf("word bytes = %q, want %q", body, "agy,codex\n")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != PrivateFileMode {
			t.Errorf("word mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
		}
		dirInfo, err := os.Stat(bridge)
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != PrivateDirMode {
			t.Errorf("created directory mode = %04o, want %04o", dirInfo.Mode().Perm(), PrivateDirMode)
		}
		entries, err := os.ReadDir(bridge)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "inference" {
			t.Errorf("bridge entries = %v, want only inference (no temp or ledger)", entries)
		}
		word, ok := ReadInference(path)
		if !ok || word != "agy,codex" {
			t.Errorf("ReadInference = %q, %v; want agy,codex, true", word, ok)
		}

		if err := os.WriteFile(path, []byte("  route \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if word, ok := ReadInference(path); !ok || word != "route" {
			t.Errorf("ReadInference trimmed = %q, %v; want route, true", word, ok)
		}
		if err := os.WriteFile(path, []byte(" \n\t"), 0o600); err != nil {
			t.Fatal(err)
		}
		if word, ok := ReadInference(path); ok || word != "" {
			t.Errorf("ReadInference whitespace = %q, %v; want empty, false", word, ok)
		}
		if word, ok := ReadInference(filepath.Join(root, "missing")); ok || word != "" {
			t.Errorf("ReadInference missing = %q, %v; want empty, false", word, ok)
		}
		if word, ok := ReadInference(bridge); ok || word != "" {
			t.Errorf("ReadInference directory = %q, %v; want empty, false", word, ok)
		}
	})

	t.Run("failed-write-cleans-temp-and-keeps-previous-word", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes into a mode-0500 directory")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "inference")
		if err := WriteInference(path, "route"); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if err := WriteInference(path, "account"); err == nil {
			t.Fatal("WriteInference into a read-only directory succeeded, want error")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		word, ok := ReadInference(path)
		if !ok || word != "route" {
			t.Errorf("previous word after failed write = %q, %v; want route, true", word, ok)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "inference" {
			t.Errorf("entries after failed write = %v, want only inference", entries)
		}
	})

	t.Run("directory-target-fails-and-removes-temp", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "inference")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := WriteInference(path, "route"); err == nil {
			t.Fatal("WriteInference over a directory succeeded, want error")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "inference" || !entries[0].IsDir() {
			t.Errorf("entries after target-directory failure = %v, want only inference directory", entries)
		}
	})

	t.Run("session-path-validation", func(t *testing.T) {
		bridge := t.TempDir()
		path, err := SessionInferencePath(bridge, "cse_ok-123")
		if err != nil {
			t.Fatalf("SessionInferencePath(valid): %v", err)
		}
		if want := filepath.Join(bridge, "sessions", "cse_ok-123"); path != want {
			t.Errorf("SessionInferencePath = %q, want %q", path, want)
		}
		for _, bad := range []string{"", "../escape", "a/b", "..", ".hidden", "a b", strings.Repeat("x", 129)} {
			got, err := SessionInferencePath(bridge, bad)
			if err == nil {
				t.Errorf("SessionInferencePath(%q) = %q, nil; want refusal", bad, got)
			}
			if got != "" {
				t.Errorf("SessionInferencePath(%q) returned path %q with refusal", bad, got)
			}
		}
	})

	t.Run("shared-and-session-paths-stay-distinct", func(t *testing.T) {
		bridge := t.TempDir()
		shared := InferencePath(bridge)
		sessionPath, err := SessionInferencePath(bridge, "cse_alpha")
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := TakeTicket(shared)
		if err != nil {
			t.Fatal(err)
		}
		if ticket != 1 {
			t.Fatalf("first shared ticket = %d, want 1", ticket)
		}
		landed, err := Land("oli", &ticket, shared)
		if err != nil || !landed {
			t.Fatalf("Land shared = %v, %v; want true, nil", landed, err)
		}
		sharedBytes, err := os.ReadFile(shared)
		if err != nil {
			t.Fatal(err)
		}
		seqPath := wordSeqPath(shared)
		seqBytes, err := os.ReadFile(seqPath)
		if err != nil {
			t.Fatal(err)
		}

		landed, err = Land("kimi", nil, sessionPath)
		if err != nil || !landed {
			t.Fatalf("Land session = %v, %v; want true, nil", landed, err)
		}
		sessionBody, err := os.ReadFile(sessionPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(sessionBody) != "kimi\n" {
			t.Errorf("session word bytes = %q, want kimi newline", sessionBody)
		}
		if got, err := os.ReadFile(shared); err != nil || !bytes.Equal(got, sharedBytes) {
			t.Errorf("session write changed shared word: %q, %v; want %q", got, err, sharedBytes)
		}
		if got, err := os.ReadFile(seqPath); err != nil || !bytes.Equal(got, seqBytes) {
			t.Errorf("session write changed shared ledger: %q, %v; want %q", got, err, seqBytes)
		}
		sessionDir := filepath.Dir(sessionPath)
		entries, err := os.ReadDir(sessionDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "cse_alpha" {
			t.Errorf("sessions entries after session write = %v, want only cse_alpha", entries)
		}
		// A direct session override has no ticket line: it still lands even
		// after the shared ledger recorded a landed ticket.
		if landed, err = Land("late-session", nil, sessionPath); err != nil || !landed {
			t.Fatalf("second session Land = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(sessionPath); !ok || word != "late-session" {
			t.Errorf("session word = %q, %v; want late-session, true", word, ok)
		}
		if word, ok := ReadInference(shared); !ok || word != "oli" {
			t.Errorf("shared word after session writes = %q, %v; want oli, true", word, ok)
		}

		second, err := TakeTicket(shared)
		if err != nil {
			t.Fatal(err)
		}
		if second != 2 {
			t.Fatalf("second shared ticket = %d, want 2", second)
		}
		landed, err = LandWord("codex", second, shared)
		if err != nil || !landed {
			t.Fatalf("LandWord shared = %v, %v; want true, nil", landed, err)
		}
		if word, ok := ReadInference(shared); !ok || word != "codex" {
			t.Errorf("shared word after shared switch = %q, %v; want codex, true", word, ok)
		}
		if word, ok := ReadInference(sessionPath); !ok || word != "late-session" {
			t.Errorf("session word after shared switch = %q, %v; want late-session, true", word, ok)
		}
	})
}

func TestInferenceConcurrentWriters(t *testing.T) {
	t.Run("goroutines-write-whole-words", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "bridge", "inference")
		if err := WriteInference(path, "seedword"); err != nil {
			t.Fatal(err)
		}
		words := []string{
			"firstword",
			"secondword",
			"thirdword",
			"fourthword-with-enough-length-to-show-a-torn-tail-if-writes-interleave",
		}
		valid := func(word string) bool {
			if word == "seedword" {
				return true
			}
			for _, candidate := range words {
				if word == candidate {
					return true
				}
			}
			return false
		}
		const (
			writers         = 4
			writesPerWriter = 40
			readers         = 2
		)
		stop := make(chan struct{})
		errCh := make(chan error, writers+readers+2)
		var readersWG sync.WaitGroup
		for i := 0; i < readers; i++ {
			readersWG.Add(1)
			go func() {
				defer readersWG.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					word, ok := ReadInference(path)
					if !ok {
						errCh <- errors.New("read empty inference during concurrent writes")
						return
					}
					if !valid(word) {
						errCh <- fmt.Errorf("read torn inference word %q", word)
						return
					}
					runtime.Gosched()
				}
			}()
		}
		var writersWG sync.WaitGroup
		for w := 0; w < writers; w++ {
			writersWG.Add(1)
			go func(w int) {
				defer writersWG.Done()
				for i := 0; i < writesPerWriter; i++ {
					if err := WriteInference(path, words[(w+i)%len(words)]); err != nil {
						errCh <- err
						return
					}
					runtime.Gosched()
				}
			}(w)
		}
		writersWG.Wait()
		close(stop)
		readersWG.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}
		if t.Failed() {
			return
		}
		word, ok := ReadInference(path)
		if !ok || !valid(word) || word == "seedword" {
			t.Errorf("final word = %q, %v; want one of the writer words", word, ok)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "inference" {
			t.Errorf("entries after concurrent writes = %v, want only inference", entries)
		}
	})

	t.Run("processes-write-whole-words", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "bridge", "inference")
		if err := WriteInference(path, "seedword"); err != nil {
			t.Fatal(err)
		}
		const (
			processes = 3
			writes    = 30
		)
		words := make([]string, 0, processes)
		for i := 0; i < processes; i++ {
			words = append(words, fmt.Sprintf("process-%d-word", i))
		}
		valid := func(word string) bool {
			if word == "seedword" {
				return true
			}
			for _, candidate := range words {
				if word == candidate {
					return true
				}
			}
			return false
		}
		stop := make(chan struct{})
		readErrCh := make(chan error, 2)
		var readersWG sync.WaitGroup
		for i := 0; i < 2; i++ {
			readersWG.Add(1)
			go func() {
				defer readersWG.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					word, ok := ReadInference(path)
					if !ok {
						readErrCh <- errors.New("read empty inference during process writes")
						return
					}
					if !valid(word) {
						readErrCh <- fmt.Errorf("read torn inference word %q during process writes", word)
						return
					}
					runtime.Gosched()
				}
			}()
		}
		procs := make([]*helperProc, 0, processes)
		for _, word := range words {
			procs = append(procs, startHelperProc(t, "write-inference",
				"RC_INFERENCE_PATH="+path,
				"RC_WORD="+word,
				"RC_COUNT="+fmt.Sprint(writes)))
		}
		var procErrs []error
		for _, proc := range procs {
			if err := proc.finish(); err != nil {
				procErrs = append(procErrs, err)
			}
		}
		close(stop)
		readersWG.Wait()
		close(readErrCh)
		if len(procErrs) > 0 {
			t.Fatalf("writer helper: %v", procErrs[0])
		}
		for err := range readErrCh {
			t.Error(err)
		}
		if t.Failed() {
			return
		}
		word, ok := ReadInference(path)
		if !ok {
			t.Fatal("final inference word missing")
		}
		if !valid(word) || word == "seedword" {
			t.Errorf("final word = %q, want one of %v", word, words)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "inference" {
			t.Errorf("entries after process writes = %v, want only inference", entries)
		}
	})
}

func TestInferenceCrossLanguageCoexistence(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 needed to check legacy Python coexistence")
	}
	rcPath, err := filepath.Abs(filepath.Join("..", "addons", "remote-control", "ccmorph-rc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rcPath); err != nil {
		t.Fatalf("legacy Python RC missing: %v", err)
	}

	loadLegacy := `
import json, os, sys
from pathlib import Path
rc_path, work = sys.argv[1], sys.argv[2]
os.environ["CCMORPH_STATE_DIR"] = os.path.join(work, "state")
ns = {"__name__": "legacy_rc", "__file__": rc_path}
with open(rc_path, encoding="utf-8") as fh:
    exec(compile(fh.read(), rc_path, "exec"), ns)
p = Path(work) / "shared" / "inference"
`
	pyWriteScript := loadLegacy + `
initial = ns["read_inference"](p)
ns["write_inference"]("route", p)
t = ns["take_ticket"](p)
landed = ns["land_word"]("pyword", t, p)
print(json.dumps({
    "initial": initial,
    "word": ns["read_inference"](p),
    "ticket": t,
    "landed": landed,
    "overtaken_previous": ns["overtaken"](t - 1, p),
    "seq": ns["_word_seq"](p).read_text(),
}))
`
	pyVerifyScript := loadLegacy + `
old_ticket = int(sys.argv[3])
read_initial = ns["read_inference"](p)
overtaken_old = ns["overtaken"](old_ticket, p)
refused = ns["land_word"]("stale", old_ticket, p)
after_refusal = ns["read_inference"](p)
t = ns["take_ticket"](p)
print(json.dumps({
    "word": read_initial,
    "overtaken_old": overtaken_old,
    "refused": refused,
    "after_refusal": after_refusal,
    "ticket": t,
    "seq": ns["_word_seq"](p).read_text(),
}))
`

	t.Run("python-reads-go-and-go-reads-python", func(t *testing.T) {
		work := t.TempDir()
		bridge := filepath.Join(work, "shared")
		path := InferencePath(bridge)
		if err := WriteInference(path, "agy,codex"); err != nil {
			t.Fatal(err)
		}
		out := runPythonOneShot(t, python, pyWriteScript, rcPath, work)
		var wrote struct {
			Initial           string `json:"initial"`
			Word              string `json:"word"`
			Ticket            int    `json:"ticket"`
			Landed            bool   `json:"landed"`
			OvertakenPrevious bool   `json:"overtaken_previous"`
			Seq               string `json:"seq"`
		}
		if err := json.Unmarshal([]byte(out), &wrote); err != nil {
			t.Fatalf("python write output %q: %v", out, err)
		}
		if wrote.Initial != "agy,codex" {
			t.Errorf("Python read Go word = %q, want agy,codex", wrote.Initial)
		}
		if wrote.Word != "pyword" || wrote.Ticket != 1 || !wrote.Landed || !wrote.OvertakenPrevious {
			t.Errorf("Python switch result = %+v, want pyword ticket 1 landed true overtaken true", wrote)
		}
		if wrote.Seq != `{"next": 2, "landed": 1}` {
			t.Errorf("Python seq bytes = %q, want %q", wrote.Seq, `{"next": 2, "landed": 1}`)
		}

		if word, ok := ReadInference(path); !ok || word != "pyword" {
			t.Fatalf("Go read Python word = %q, %v; want pyword, true", word, ok)
		}
		if overtaken, err := Overtaken(0, path); err != nil || !overtaken {
			t.Errorf("Overtaken(0) = %v, %v; want true, nil", overtaken, err)
		}
		if overtaken, err := Overtaken(1, path); err != nil || overtaken {
			t.Errorf("Overtaken(1) = %v, %v; want false, nil", overtaken, err)
		}
		if landed, err := LandWord("stale", 0, path); err != nil || landed {
			t.Errorf("LandWord(stale, 0) = %v, %v; want false, nil", landed, err)
		}
		if word, _ := ReadInference(path); word != "pyword" {
			t.Errorf("word after refused stale land = %q, want pyword", word)
		}
		ticket, err := TakeTicket(path)
		if err != nil || ticket != 2 {
			t.Fatalf("Go TakeTicket = %d, %v; want 2, nil", ticket, err)
		}
		if consumed, err := os.ReadFile(wordSeqPath(path)); err != nil || string(consumed) != `{"next": 3, "landed": 1}` {
			t.Errorf("seq after Go TakeTicket = %q, %v; want Python-formatted next 3 landed 1", consumed, err)
		}
		if landed, err := LandWord("goword", ticket, path); err != nil || !landed {
			t.Fatalf("Go LandWord = %v, %v; want true, nil", landed, err)
		}
		if consumed, err := os.ReadFile(wordSeqPath(path)); err != nil || string(consumed) != `{"next": 3, "landed": 2}` {
			t.Errorf("seq after Go land = %q, %v; want next 3 landed 2", consumed, err)
		}

		out = runPythonOneShot(t, python, pyVerifyScript, rcPath, work, "1")
		var verified struct {
			Word         string `json:"word"`
			OvertakenOld bool   `json:"overtaken_old"`
			Refused      bool   `json:"refused"`
			AfterRefusal string `json:"after_refusal"`
			Ticket       int    `json:"ticket"`
			Seq          string `json:"seq"`
		}
		if err := json.Unmarshal([]byte(out), &verified); err != nil {
			t.Fatalf("python verify output %q: %v", out, err)
		}
		if verified.Word != "goword" || !verified.OvertakenOld || verified.Refused || verified.AfterRefusal != "goword" {
			t.Errorf("Python verify result = %+v, want goword overtaken true refused false after goword", verified)
		}
		if verified.Ticket != 3 || verified.Seq != `{"next": 4, "landed": 2}` {
			t.Errorf("Python ticket/seq = %d %q; want 3 and next 4 landed 2", verified.Ticket, verified.Seq)
		}
		if ticket, err := TakeTicket(path); err != nil || ticket != 4 {
			t.Fatalf("Go TakeTicket after Python = %d, %v; want 4, nil", ticket, err)
		}
		if consumed, err := os.ReadFile(wordSeqPath(path)); err != nil || string(consumed) != `{"next": 5, "landed": 2}` {
			t.Errorf("final seq = %q, %v; want next 5 landed 2", consumed, err)
		}
		entries, err := os.ReadDir(bridge)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		wantNames := []string{".inference.lock", ".inference.seq", "inference"}
		if !sameStrings(names, wantNames) {
			t.Errorf("bridge entries = %v, want %v", names, wantNames)
		}
	})

	t.Run("python-and-go-tickets-share-one-ledger-and-flock", func(t *testing.T) {
		work := t.TempDir()
		bridge := filepath.Join(work, "shared")
		path := InferencePath(bridge)
		pyHold := loadLegacy + `
import fcntl
with ns["_word_lock"](p) as lock:
    fcntl.flock(lock, fcntl.LOCK_EX)
    print("locked", flush=True)
    sys.stdin.readline()
`
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, python, "-I", "-c", pyHold, rcPath, work)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waited := false
		t.Cleanup(func() {
			_ = stdin.Close()
			if !waited {
				cancel()
				_ = cmd.Wait()
			}
		})
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			t.Fatalf("python lock holder did not report locked: %v (stderr %s)", err, stderr.String())
		}
		if strings.TrimSpace(line) != "locked" {
			t.Fatalf("python lock holder said %q, want locked", strings.TrimSpace(line))
		}
		lockPath := wordLockPath(path)
		if want := filepath.Join(bridge, ".inference.lock"); lockPath != want {
			t.Fatalf("Go word lock path = %q, want Python's %q", lockPath, want)
		}
		if err := probeExclusiveFlock(lockPath); !isWouldBlock(err) {
			t.Fatalf("Go probe while Python holds .inference.lock = %v, want EWOULDBLOCK", err)
		}
		if err := stdin.Close(); err != nil {
			t.Fatal(err)
		}
		waited = true
		if err := cmd.Wait(); err != nil {
			t.Fatalf("python lock holder: %v (stderr %s)", err, strings.TrimSpace(stderr.String()))
		}
		if err := probeExclusiveFlock(lockPath); err != nil {
			t.Fatalf("Go probe after Python released .inference.lock = %v, want nil", err)
		}

		goLock, err := wordLock(path)
		if err != nil {
			t.Fatalf("Go wordLock: %v", err)
		}
		pyProbe := loadLegacy + `
import fcntl
with ns["_word_lock"](p) as lock:
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        print("blocked", flush=True)
    else:
        print("acquired", flush=True)
`
		if got := strings.TrimSpace(runPythonOneShot(t, python, pyProbe, rcPath, work)); got != "blocked" {
			t.Errorf("Python probe while Go holds .inference.lock = %q, want blocked", got)
		}
		if err := goLock.Close(); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(runPythonOneShot(t, python, pyProbe, rcPath, work)); got != "acquired" {
			t.Errorf("Python probe after Go released .inference.lock = %q, want acquired", got)
		}
	})
}

func runPythonOneShot(t *testing.T, python, script string, args ...string) string {
	t.Helper()
	argv := append([]string{"-I", "-c", script}, args...)
	cmd := exec.Command(python, argv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python3 %s: %v (stderr %s)", scriptName(args), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out))
}

func scriptName(args []string) string {
	if len(args) > 0 {
		return filepath.Base(args[0])
	}
	return "script"
}
