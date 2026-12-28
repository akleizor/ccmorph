package util

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDoctorEmptySubscriptionFromKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain storage is macOS only")
	}
	old := readSigninKeychain
	t.Cleanup(func() { readSigninKeychain = old })
	readSigninKeychain = func(string, string) ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":""}}`), nil
	}
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", nil, "", t.TempDir(), false)
	if !failed || len(rows) != 1 || rows[0].Kind != "FAIL" || rows[0].Msg != "credentials: signed out of Claude; sign in again: ccmorph login test" || rows[0].Fix != "sign in again: ccmorph login test" {
		t.Fatalf("unexpected doctor result: failed=%v rows=%+v", failed, rows)
	}
}

func TestDoctorRefreshOnlySubscriptionFromKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain storage is macOS only")
	}
	old := readSigninKeychain
	t.Cleanup(func() { readSigninKeychain = old })
	readSigninKeychain = func(string, string) ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"refresh"}}`), nil
	}
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", nil, "", t.TempDir(), false)
	if failed || len(rows) != 1 || rows[0].Kind != "WARN" || !strings.Contains(rows[0].Msg, "not checked") {
		t.Fatalf("unexpected doctor result: failed=%v rows=%+v", failed, rows)
	}
}

func TestDoctorReadsSubscriptionFromKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain storage is macOS only")
	}
	home := t.TempDir()
	t.Setenv("LOGNAME", "doctor-test")
	old := readSigninKeychain
	t.Cleanup(func() { readSigninKeychain = old })
	readSigninKeychain = func(service, account string) ([]byte, error) {
		if account != "doctor-test" || service != "Claude Code-credentials-"+fmt.Sprintf("%x", sha256.Sum256([]byte(home)))[:8] {
			return nil, errors.New("wrong keychain item")
		}
		return []byte(`{"claudeAiOauth":{"accessToken":"test-token"}}`), nil
	}
	noProxy(t)
	proxy := newStubProxy(t, func(r *http.Request) stubReply {
		if r.Header.Get("Authorization") == "Bearer test-token" && r.Header.Get("x-api-key") == "" {
			return stubReply{status: 200, body: `{"data":[]}`}
		}
		return stubReply{status: 401}
	})
	useProxyEnv(t, proxy.URL)
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", nil, "", home, false)
	if failed || len(rows) != 1 || rows[0].Kind != "OK" || !strings.Contains(rows[0].Msg, "accepted the stored sign-in") {
		t.Fatalf("unexpected doctor result: failed=%v rows=%+v", failed, rows)
	}
}

// emptyPATH hides host tools (DoctorRoute's runningAdapter shells out to ps on
// Linux) so the verdict comes from the inputs alone.
func emptyPATH(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// The adapter line's wording reflects the built-in translator: it says whether
// this endpoint needs a translator, and is absent when nothing decides the need.
// There is no external translator dependency or install step for apikey routes.
func TestDoctorRouteAdapterLine(t *testing.T) {
	cases := []struct {
		name string
		need TranslatorNeed
		kind string
		msg  string
	}{
		{"needed", TranslatorNeed{Known: true, Needed: true}, "OK",
			"adapter: this endpoint needs a translator; built-in translator available"},
		{"not needed", TranslatorNeed{Known: true}, "OK",
			"adapter: this endpoint needs no translator"},
		{"unknown", TranslatorNeed{}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			emptyPATH(t)
			rows, failed, _, _ := DoctorRoute("doctor-route-verdict", "apikey",
				"https://example.test", "", "", func(string) TranslatorNeed { return c.need }, "", "", false)
			var line *DoctorRow
			for i := range rows {
				if strings.HasPrefix(rows[i].Msg, "adapter:") {
					if line != nil {
						t.Fatalf("two adapter lines: %+v", rows)
					}
					line = &rows[i]
				}
			}
			if c.kind == "" {
				// Nothing is cached and no listing was read (the empty key sends
				// no request): nothing honest to say, so no line.
				if line != nil {
					t.Fatalf("unexpected adapter line: %+v", *line)
				}
				return
			}
			if line == nil {
				t.Fatalf("no adapter line; rows: %+v", rows)
			}
			if line.Kind != c.kind || line.Msg != c.msg {
				t.Fatalf("got %s %q, want %s %q", line.Kind, line.Msg, c.kind, c.msg)
			}
			if line.Fix != "" {
				t.Fatalf("fix %q, want empty", line.Fix)
			}
			if failed {
				t.Fatalf("failed=true, want false")
			}
		})
	}
}

// The adapter match for a live adapter whose exec path carries a space:
// the joined command line cannot say where the path ends and the arguments
// begin, the kernel's argv can. The session is reported with the adapter's own
// pid as the in-process shim (GH-49, PR #40), exactly as a live session reads.
func TestRunningAdapterMatchesArgvAcrossSpaces(t *testing.T) {
	t.Parallel()
	profile := "ra" + strconv.Itoa(os.Getpid())
	cmd := holdProc(t, os.Args[0], filepath.Join(t.TempDir(), ".p.bridge.users"),
		"/x/my adapter/ccmorph-core", "adapter", profile)
	want := fmt.Sprintf("%d\t%d:shim", cmd.Process.Pid, cmd.Process.Pid)
	// The table without runningAdapter's one-second bound: the match is under
	// test, not how fast a loaded machine reads its process list (#902).
	table := processTableWithin(context.Background())
	if got := adapterSession(table, profile); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := adapterSession(table, "no-such-profile"); got != "" {
		t.Fatalf("a profile nothing serves must report nothing, got %q", got)
	}
}

// ps truncates its command column to COLUMNS whenever the reader exports it —
// a terminal's width reaches ccmorph's child as an environment variable, and
// the pytest host exports 80. An adapter whose exec path is longer than that
// then names no profile in the table, and doctor reads a live session as none.
// The read must ask ps for unlimited width: COLUMNS=80 and a command line past
// it must still match.
func TestRunningAdapterReadsPastACallerWidthLimit(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	// On darwin the table is the kernel's sysctl, which no exported width can
	// truncate; the ps fallback is the reader the unlimited ask exists for, so
	// force it here, as the stalled-ps test does (GH-2179).
	orig := sysctlTable
	sysctlTable = func() (map[int]psRow, bool) { return nil, false }
	t.Cleanup(func() { sysctlTable = orig })
	profile := "rw" + strconv.Itoa(os.Getpid())
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 70), "ccmorph-core")
	cmd := holdProc(t, os.Args[0], filepath.Join(t.TempDir(), ".p.bridge.users"), long, "adapter", profile)
	want := fmt.Sprintf("%d\t%d:shim", cmd.Process.Pid, cmd.Process.Pid)
	// The table without runningAdapter's one-second bound: the unlimited width
	// is under test, not how fast a loaded machine reads its process list; the
	// bound answered __UNKNOWN__ past 1s on a loaded runner and this test
	// flakes red with it (GH-2179).
	table := processTableWithin(context.Background())
	if got := adapterSession(table, profile); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A ps that stalls past runningAdapter's one-second bound is work, not only an
// unanswered question (GH-515): the read runs in a goroutine nothing can join,
// so the ps that goroutine is in must end with the answer. The fake ps records
// its pid and sleeps the bound out; __UNKNOWN__ comes at the bound, and the pid
// must be gone shortly after.
func TestRunningAdapterEndsAPsStalledPastItsBound(t *testing.T) {
	// On darwin the table is the kernel's sysctl, which no PATH double reaches;
	// the ps fallback is the reader this bound exists for, so force it.
	orig := sysctlTable
	sysctlTable = func() (map[int]psRow, bool) { return nil, false }
	t.Cleanup(func() { sysctlTable = orig })

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "ps.pid")
	script := "#!/bin/sh\necho $$ > '" + pidFile + "'\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A run that fails before the ESRCH check below must not leave the sleep
	// behind: the cleanup reads the pid the script recorded and kills it
	// (GH-449). The script writes the file before it execs the sleep, so a run
	// that got as far as the read always has it; ESRCH means the check below
	// got there first.
	t.Cleanup(func() {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	start := time.Now()
	if got := runningAdapter("stall-" + strconv.Itoa(os.Getpid())); got != "__UNKNOWN__" {
		t.Fatalf("kind 16: a stalled ps must be answered __UNKNOWN__, got %q — a timeout around the channel does not stop the actual child, so the work outlives the caller's bound; fix: run every ps pass under the caller's context and cancel it on return", got)
	}
	// The ps cannot finish inside the bound, so only the bound can answer: an
	// answer sooner means the fake never stalled and the check below is empty.
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("kind 16: a ps stalled past the bound must be answered at it, took %v — a caller-side timeout that leaves the child running is not a deadline the work obeys; fix: pass the caller's context into every ps pass and cancel it on return", elapsed)
	}

	// The fake names the process the read started; it must not outlive the
	// answer. The kill and the read's Wait land a moment after the deadline.
	limit := time.Now().Add(2 * time.Second)
	var pid int
	for pid == 0 {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && n > 0 {
				pid = n
			}
		}
		if pid == 0 && time.Now().After(limit) {
			t.Fatalf("the fake ps never recorded its pid: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	limit = time.Now().Add(2 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(limit) {
			t.Fatalf("kind 16: the stalled ps (pid %d) still runs after runningAdapter returned — the caller's bound stopped waiting but the child kept working; fix: run every ps pass under the caller's context and cancel it on return", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// adapterLine's answer for every branch, exactly as the reader sees it.
func TestAdapterLine(t *testing.T) {
	const list = `{"data":[]}`
	translatorSession := "4321\t4322:translator,4321:shim"
	cases := []struct {
		name                    string
		model, listing, running string
		need                    TranslatorNeed
		kind, msg               string
	}{
		{"needed", "", "", "", TranslatorNeed{Known: true, Needed: true}, "OK",
			"adapter: this endpoint needs a translator; built-in translator available"},
		{"needed, in use", "", "", translatorSession, TranslatorNeed{Known: true, Needed: true}, "OK",
			"adapter: this endpoint needs a translator; built-in translator available; an open session on this profile is using one now"},
		{"not needed", "", "", "", TranslatorNeed{Known: true}, "OK",
			"adapter: this endpoint needs no translator"},
		{"session running a translator", "", "", translatorSession, TranslatorNeed{}, "OK",
			"adapter: this profile needs a translator now: an open session on it is running the built-in translator"},
		{"session with the hooks shim and a translator", "", "", "4321\t4322:translator,4323:hooks-shim", TranslatorNeed{}, "OK",
			"adapter: this profile needs a translator now: an open session on it is running the built-in translator"},
		{"session without a translator", "", "", "4321\t4321:shim", TranslatorNeed{}, "OK",
			"adapter: this profile needs no translator now: its open session runs without one"},
		{"no model", "", list, "", TranslatorNeed{}, "INFO",
			"adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); built-in translator available; choose one: ccmorph set demo model <model-id>"},
		{"no model, process listing unreadable", "", list, "__UNKNOWN__", TranslatorNeed{}, "INFO",
			"adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); built-in translator available; choose one: ccmorph set demo model <model-id>"},
		{"saved model nothing classified", "glm-4.6", list, "", TranslatorNeed{}, "", ""},
		{"no model, no listing", "", "", "", TranslatorNeed{}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			emptyPATH(t)
			kind, msg := adapterLine("demo", c.model, c.listing, c.running, c.need)
			if kind != c.kind || msg != c.msg {
				t.Fatalf("got %q %q, want %q %q", kind, msg, c.kind, c.msg)
			}
		})
	}
}

func TestAdapterChildrenReportsBuiltinTranslatorChild(t *testing.T) {
	readArgv := func(pid int) ([]string, bool) {
		switch pid {
		case 101:
			return []string{"/opt/bin/ccmorph-core", "translator", "-config", "/tmp/config.json"}, true
		case 102:
			return []string{"/opt/bin/ccmorph-core", "tether", "100", "101"}, true
		default:
			return nil, false
		}
	}
	table := map[int]psRow{
		100: {ppid: 1, args: "/opt/bin/ccmorph-core adapter demo"},
		101: {ppid: 100, args: "/opt/bin/ccmorph-core translator -config /tmp/config.json"},
		102: {ppid: 100, args: "/opt/bin/ccmorph-core tether 100 101"},
	}
	if got, want := adapterChildren(table, 100, readArgv), "100\t101:translator,100:shim"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAdapterChildrenReadsInterpreterHostTranslator(t *testing.T) {
	readArgv := func(pid int) ([]string, bool) {
		if pid == 101 {
			return []string{"/usr/bin/python3.13", "/opt/bin/ccmorph-core", "translator", "-config", "/tmp/config.json"}, true
		}
		return nil, false
	}
	table := map[int]psRow{
		100: {ppid: 1, args: "/usr/bin/python3.13 /opt/bin/ccmorph-core adapter demo"},
		101: {ppid: 100, args: "/usr/bin/python3.13 /opt/bin/ccmorph-core translator -config /tmp/config.json"},
	}
	if got, want := adapterChildren(table, 100, readArgv), "100\t101:translator,100:shim"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
