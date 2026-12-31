package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

func writeClaudeJSON(t *testing.T, home, body string) string {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestApproveKeyRecordsTheTailAndClearsARefusal(t *testing.T) {
	t.Parallel()
	const key = "sk-issue-236-test-key"
	const tail = "k-issue-236-test-key" // 20 characters, as Claude Code stores it
	if len(key) != 21 || keyTail(key) != tail {
		t.Fatalf("fixture key is not 21 characters: %q", key)
	}
	cases := []struct {
		name      string
		body      string
		want      []string // substrings the rewritten file must carry
		untouched bool
	}{
		{
			name: "no file yet",
			want: []string{`"approved":["` + tail + `"]`, `"rejected":[]`},
		},
		{
			name: "an earlier refusal is cleared and other keys stay",
			body: `{"numStartups":3,"customApiKeyResponses":{"approved":[],"rejected":["` + tail + `"]},"theme":"dark"}`,
			want: []string{`"numStartups":3`, `"approved":["` + tail + `"]`, `"rejected":[]`, `"theme":"dark"`},
		},
		{
			name:      "an already approved key leaves the file alone",
			body:      `{"customApiKeyResponses":{"approved":["` + tail + `"],"rejected":[]},"theme":"dark"}`,
			untouched: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profiles := filepath.Join(t.TempDir(), "profiles")
			home := filepath.Join(profiles, "p")
			path := filepath.Join(home, ".claude.json")
			if tc.body != "" {
				path = writeClaudeJSON(t, home, tc.body)
			} else if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			if err := ApproveKey(profiles, "p", key); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.untouched {
				if string(after) != string(before) {
					t.Fatalf("the file was rewritten: %s", after)
				}
				return
			}
			for _, want := range tc.want {
				if !strings.Contains(string(after), want) {
					t.Fatalf("missing %s in %s", want, after)
				}
			}
			if strings.Contains(string(after), `"rejected":["`+tail) {
				t.Fatalf("the refusal survived: %s", after)
			}
			if KeyResponse(home, key) != KeyApproved {
				t.Fatalf("the key does not read back as approved: %s", after)
			}
		})
	}
}

func TestApproveKeyRefusesWhatItCannotSafelyRewrite(t *testing.T) {
	t.Parallel()
	profiles := filepath.Join(t.TempDir(), "profiles")
	home := filepath.Join(profiles, "p")
	path := writeClaudeJSON(t, home, `{"customApiKeyResponses":"oops"}`)
	if err := ApproveKey(profiles, "p", "sk-issue-236-test-key"); err == nil {
		t.Fatal("a non-object customApiKeyResponses must be refused")
	}
	if data, _ := os.ReadFile(path); string(data) != `{"customApiKeyResponses":"oops"}` {
		t.Fatalf("the file was changed: %s", data)
	}
	link := filepath.Join(profiles, "x")
	if err := os.MkdirAll(link, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(link, ".claude.json")); err != nil {
		t.Skip("no symlink support")
	}
	if err := ApproveKey(profiles, "x", "sk-issue-236-test-key"); err == nil {
		t.Fatal("a symlinked .claude.json must be refused")
	}
	// A name that is not a profile name names no profile to approve for.
	if err := ApproveKey(profiles, "active", "sk-issue-236-test-key"); err == nil {
		t.Fatal("an invalid profile name must be refused")
	}
}

// #299: a sibling writer of the same .claude.json — SeedPersonAnswers, a live
// session — rewrites it only holding the profile's live lock. A key approval
// that reads and renames without that lock loses a write made between them.
func TestApproveKeyKeepsAWriteMadeBetweenItsReadAndItsRename(t *testing.T) {
	const key = "sk-issue-236-test-key"
	const tail = "k-issue-236-test-key"
	profiles := filepath.Join(t.TempDir(), "profiles")
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "p")), 0o700); err != nil {
		t.Fatal(err)
	}
	path := writeClaudeJSON(t, filepath.Join(profiles, "p"), `{"numStartups":3}`)

	// otherWriter behaves like every sibling writer: it rewrites the file only
	// while it holds the live lock exclusively, and reports whether it did.
	otherWriter := func() bool {
		f, err := os.OpenFile(paths.LiveLockPath(profiles, "p"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return false
		}
		defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		doc, err := loadObj(path, ordjson.New())
		if err != nil {
			t.Fatal(err)
		}
		doc.Set("otherWriter", true)
		if err := atomicJSON(path, doc); err != nil {
			t.Fatal(err)
		}
		return true
	}

	// Deterministic seam check: RewriteProfileJSON must re-read under the
	// exclusive live lock and refuse a sibling writer while inside it.
	reads := 0
	var sawOtherWriter bool
	var blockedDuringLock bool
	if err := RewriteProfileJSONWithin(profiles, "p", path, paths.LockWait, func(doc *ordjson.Obj) (bool, error) {
		reads++
		switch reads {
		case 1:
			if !otherWriter() {
				return false, errors.New("otherWriter unexpectedly blocked before lock acquisition")
			}
		case 2:
			sawOtherWriter = doc.Has("otherWriter")
			blockedDuringLock = !otherWriter()
		}
		return updateKeyApproval(doc, path, tail)
	}, atomicJSON); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("expected locked re-read (2 edit calls), got %d", reads)
	}
	if !sawOtherWriter {
		t.Fatalf("RewriteProfileJSON did not re-read the write made before it took the lock")
	}
	if !blockedDuringLock {
		t.Fatalf("otherWriter acquired the live lock during RewriteProfileJSON's locked window")
	}
	if !otherWriter() {
		t.Fatal("the live lock outlived RewriteProfileJSON")
	}
	got := mustRead(t, path)
	for _, want := range []string{`"numStartups":3`, `"otherWriter":true`, `"` + tail + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s — the write made between read and rename was lost", want, got)
		}
	}

	// Real contender check on ApproveKey itself: hold the live lock, start
	// ApproveKey, write otherWriter under the lock, release, and confirm both
	// writes stand and the lock does not outlive ApproveKey.
	path = writeClaudeJSON(t, filepath.Join(profiles, "p"), `{"numStartups":3}`)
	f, err := os.OpenFile(paths.LiveLockPath(profiles, "p"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- ApproveKey(profiles, "p", key) }()
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-done:
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		t.Fatalf("ApproveKey finished while otherWriter held the live lock: %v", err)
	default:
	}
	if err := os.WriteFile(path, []byte(`{"numStartups":3,"otherWriter":true}`), 0o600); err != nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !otherWriter() {
		t.Fatal("the live lock outlived ApproveKey")
	}
	got = mustRead(t, path)
	for _, want := range []string{`"numStartups":3`, `"otherWriter":true`, `"` + tail + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s — ApproveKey lost the concurrent write", want, got)
		}
	}
}

// #299: the rewrite must be the only writer while it runs. Inside the locked
// window a fresh descriptor can take the live lock neither shared nor
// exclusively, and the lock does not outlive the call.
func TestApproveKeyHoldsTheLiveLockAloneBetweenItsReadAndItsRename(t *testing.T) {
	profiles := filepath.Join(t.TempDir(), "profiles")
	path := writeClaudeJSON(t, filepath.Join(profiles, "p"), `{"numStartups":3}`)
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "p")), 0o700); err != nil {
		t.Fatal(err)
	}
	take := func(how int) bool {
		f, err := os.OpenFile(paths.LiveLockPath(profiles, "p"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB) == nil
	}
	reads := 0
	if err := RewriteProfileJSONWithin(profiles, "p", path, paths.LockWait, func(doc *ordjson.Obj) (bool, error) {
		reads++
		if reads == 2 {
			if take(syscall.LOCK_SH) {
				t.Error("the live lock could be taken shared under the rewrite: a session could start under it")
			}
			if take(syscall.LOCK_EX) {
				t.Error("the live lock could be taken exclusively under the rewrite: another writer could swap the file under it")
			}
		}
		return updateKeyApproval(doc, path, keyTail("sk-issue-236-test-key"))
	}, atomicJSON); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("expected locked re-read (2 edit calls), got %d", reads)
	}
	if !take(syscall.LOCK_EX) {
		t.Fatal("the live lock outlived RewriteProfileJSON")
	}
	if err := ApproveKey(profiles, "p", "sk-issue-236-second-key"); err != nil {
		t.Fatal(err)
	}
	if !take(syscall.LOCK_EX) {
		t.Fatal("the live lock outlived ApproveKey")
	}
}

// #299: a live session holds the live lock shared and writes its own
// .claude.json. The approval must not rewrite the file under it; it lands once
// the session ends, and the session's own save survives.
func TestApproveKeyUnderALiveSessionKeepsTheSessionsSaveAndLandsWhenItEnds(t *testing.T) {
	t.Parallel()
	const key = "sk-issue-236-test-key"
	const tail = "k-issue-236-test-key"
	profiles := filepath.Join(t.TempDir(), "profiles")
	body := `{"numStartups":3}`
	path := writeClaudeJSON(t, filepath.Join(profiles, "p"), body)
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "p")), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(paths.LiveLockPath(profiles, "p"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}

	if err := approveKeyWithin(profiles, "p", key, 20*time.Millisecond); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("an open session must hold off the rewrite: %v", err)
	}
	if after := mustRead(t, path); after != body {
		t.Fatalf("the file was rewritten under the session: %s", after)
	}
	// The session saves its own state, then ends.
	if err := os.WriteFile(path, []byte(`{"numStartups":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A standalone approval still waits for a brief holder to release SH.
	fd := int(f.Fd())
	unlocked := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { unlocked <- syscall.Flock(fd, syscall.LOCK_UN) })
	approvalErr := ApproveKey(profiles, "p", key)
	if err := <-unlocked; err != nil {
		t.Fatal(err)
	}
	if approvalErr != nil {
		t.Fatal(approvalErr)
	}
	got := mustRead(t, path)
	for _, want := range []string{`"numStartups":4`, `"` + tail + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
}

// TestHelperApproveKeyProcess is re-executed by
// TestTwoApprovalsAtOnceBothLand as a second process, so two ApproveKey calls
// race for the same file the way two real approvals do. Without its env var it
// is this process's own pass and does nothing.
func TestHelperApproveKeyProcess(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_APPROVE_CHILD") != "1" {
		return
	}
	wait := paths.LockWait
	if raw := os.Getenv("CCMORPH_TEST_APPROVE_WAIT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			wait = d
		}
	}
	err := approveKeyWithin(os.Getenv("CCMORPH_TEST_PROFILES"), "p", os.Getenv("CCMORPH_TEST_KEY"), wait)
	switch {
	case err == nil:
		fmt.Println("CHILD:recorded")
	case errors.Is(err, ErrProfileInUse):
		fmt.Println("CHILD:in-use")
	default:
		fmt.Println("CHILD:error " + err.Error())
	}
}

// approveKeyChild runs one ApproveKey in a second process and reports its
// word. The key travels in the environment, never on a command line (promise 5).
func approveKeyChild(t *testing.T, profiles, key string) string {
	t.Helper()
	return approveKeyChildWithin(t, profiles, key, 0)
}

func approveKeyChildWithin(t *testing.T, profiles, key string, wait time.Duration) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperApproveKeyProcess$", "-test.count=1")
	env := append(os.Environ(),
		"CCMORPH_TEST_APPROVE_CHILD=1",
		"CCMORPH_TEST_PROFILES="+profiles,
		"CCMORPH_TEST_KEY="+key)
	if wait > 0 {
		env = append(env, "CCMORPH_TEST_APPROVE_WAIT="+wait.String())
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child approval did not run: %v\n%s", err, out)
	}
	for _, w := range strings.Fields(string(out)) {
		if strings.HasPrefix(w, "CHILD:") {
			return strings.TrimPrefix(w, "CHILD:")
		}
	}
	t.Fatalf("the child approval said nothing:\n%s", out)
	return ""
}

// #299: two approvals at once are two whole-file rewrites. A second approval
// finds the profile in use during the first's locked window, and racing two
// real processes against the same profile preserves both answers.
func TestTwoApprovalsAtOnceBothLand(t *testing.T) {
	const key = "sk-issue-299-test-key-0001"
	const other = "sk-issue-299-second-key-0002"
	profiles := filepath.Join(t.TempDir(), "profiles")
	path := writeClaudeJSON(t, filepath.Join(profiles, "p"), `{"numStartups":3}`)
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "p")), 0o700); err != nil {
		t.Fatal(err)
	}

	// Deterministic window check: while RewriteProfileJSON holds the exclusive
	// lock across its read-to-rename window, a real child ApproveKey finds the
	// profile in use and writes nothing.
	var during string
	reads := 0
	if err := RewriteProfileJSONWithin(profiles, "p", path, paths.LockWait, func(doc *ordjson.Obj) (bool, error) {
		reads++
		if reads == 2 {
			during = approveKeyChildWithin(t, profiles, other, 20*time.Millisecond)
		}
		return updateKeyApproval(doc, path, keyTail(key))
	}, atomicJSON); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("expected locked re-read (2 edit calls), got %d", reads)
	}
	if during != "in-use" {
		t.Fatalf("a second approval during the locked window did not find the profile in use: %q", during)
	}
	if after := approveKeyChild(t, profiles, other); after != "recorded" {
		t.Fatalf("the second approval did not land once the first finished: %q", after)
	}
	got := mustRead(t, path)
	for _, want := range []string{`"numStartups":3`, `"` + keyTail(key) + `"`, `"` + keyTail(other) + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s — one of two approvals was lost", want, got)
		}
	}

	// Real two-process contender check: reset the file and run parent ApproveKey
	// concurrently with child ApproveKey.
	path = writeClaudeJSON(t, filepath.Join(profiles, "p"), `{"numStartups":3}`)
	parentDone := make(chan error, 1)
	go func() { parentDone <- ApproveKey(profiles, "p", key) }()
	childRes := approveKeyChild(t, profiles, other)
	parentErr := <-parentDone
	if errors.Is(parentErr, ErrProfileInUse) {
		parentErr = ApproveKey(profiles, "p", key)
	}
	if childRes == "in-use" {
		childRes = approveKeyChild(t, profiles, other)
	}
	if parentErr != nil {
		t.Fatalf("parent approval failed: %v", parentErr)
	}
	if childRes != "recorded" {
		t.Fatalf("child approval failed: %q", childRes)
	}
	got = mustRead(t, path)
	for _, want := range []string{`"numStartups":3`, `"` + keyTail(key) + `"`, `"` + keyTail(other) + `"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s — one of two simultaneous approvals was lost", want, got)
		}
	}
}

// The repo's whole-file writers take the live lock exclusively; the approval
// waits for one within paths.LockWait and writes nothing if it outlasts the wait.
func TestApproveKeyWaitsOutAnExclusiveHolder(t *testing.T) {
	t.Parallel()
	profiles := filepath.Join(t.TempDir(), "profiles")
	body := `{"numStartups":3}`
	path := writeClaudeJSON(t, filepath.Join(profiles, "p"), body)
	if err := os.MkdirAll(filepath.Dir(paths.LiveLockPath(profiles, "p")), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(paths.LiveLockPath(profiles, "p"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	err = approveKeyWithin(profiles, "p", "sk-issue-236-test-key", 20*time.Millisecond)

	if err == nil {
		t.Fatal("an approval must not write while a whole-file writer holds the lock")
	}
	if !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("the refusal does not name the profile as in use: %v", err)
	}
	if !strings.Contains(err.Error(), "another launch is rewriting the profile's config") {
		t.Fatalf("the refusal does not name the holder: %v", err)
	}
	if after := mustRead(t, path); after != body {
		t.Fatalf("the file was rewritten: %s", after)
	}
}

// #299: an approval an open session holds off is kept as a marker beside the
// profile's locks — empty, owner-only, and named by a digest, so it holds no
// key material — until the next launch records it.
func TestSavedApprovalIsOwnerOnlyAndNamesNoKey(t *testing.T) {
	t.Parallel()
	const key = "sk-issue-299-test-key-0001"
	profiles := filepath.Join(t.TempDir(), "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "p"), 0o700); err != nil {
		t.Fatal(err)
	}
	locks := filepath.Dir(paths.LiveLockPath(profiles, "p"))
	saved := func() bool { return ApprovalSaved(profiles, "p", key) }
	if saved() {
		t.Fatal("nothing is saved yet")
	}
	if err := SaveApproval(profiles, "p", key); err != nil {
		t.Fatal(err)
	}
	if !saved() {
		t.Fatal("the approval was not saved")
	}
	if ApprovalSaved(profiles, "p", "sk-another-key-entirely-0003") {
		t.Fatal("a different key read as saved")
	}
	ents, err := os.ReadDir(locks)
	if err != nil {
		t.Fatal(err)
	}
	var markers []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "p.approve-") {
			markers = append(markers, e.Name())
		}
	}
	if len(markers) != 1 {
		t.Fatalf("wanted exactly one saved-approval marker, got %v", markers)
	}
	if strings.Contains(markers[0], key) || strings.Contains(markers[0], key[len(key)-20:]) {
		t.Fatalf("the marker's name holds key material: %s", markers[0])
	}
	fi, err := os.Lstat(filepath.Join(locks, markers[0]))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Fatalf("the marker is not an empty regular file: %v", fi)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("the marker is not owner-only: %v", fi.Mode().Perm())
	}
	if err := SaveApproval(profiles, "active", key); err == nil {
		t.Fatal("an invalid profile name must be refused")
	}
	DropApproval(profiles, "p", key)
	if saved() {
		t.Fatal("the approval stayed saved after DropApproval")
	}
	if err := SaveApproval(profiles, "p", key); err != nil {
		t.Fatal(err)
	}
	DropApprovals(profiles, "p")
	if saved() {
		t.Fatal("the approval stayed saved after DropApprovals")
	}
}

func TestKeyResponseReadsClaudeCodesAnswer(t *testing.T) {
	t.Parallel()
	const key = "sk-issue-236-test-key"
	const tail = "k-issue-236-test-key"
	cases := []struct {
		name string
		body string
		want KeyState
	}{
		{"no file", "", KeyUnanswered},
		{"no responses object", `{"theme":"dark"}`, KeyUnanswered},
		{"approved", `{"customApiKeyResponses":{"approved":["` + tail + `"],"rejected":[]}}`, KeyApproved},
		{"refused", `{"customApiKeyResponses":{"approved":[],"rejected":["` + tail + `"]}}`, KeyRefused},
		{"refused wins over approved", `{"customApiKeyResponses":{"approved":["` + tail + `"],"rejected":["` + tail + `"]}}`, KeyRefused},
		{"malformed JSON", `{"customApiKeyResponses":`, KeyUnanswered},
		{"responses not an object", `{"customApiKeyResponses":[]}`, KeyUnanswered},
		{"a short key is stored whole", `{"customApiKeyResponses":{"approved":["abc"],"rejected":[]}}`, KeyApproved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.body != "" {
				writeClaudeJSON(t, home, tc.body)
			}
			k := key
			if tc.name == "a short key is stored whole" {
				k = "abc"
			}
			if got := KeyResponse(home, k); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
