package util

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", "", t.TempDir())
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
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", "", t.TempDir())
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
	dir := t.TempDir()
	curl := "#!/bin/sh\ncase \"$(/bin/cat)\" in *test-token*) printf '__CCMORPH_STATUS__200';; *) exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	rows, failed, _, _ := DoctorRoute("test", "sub", "", "", "", "", home)
	if failed || len(rows) != 1 || rows[0].Kind != "OK" || !strings.Contains(rows[0].Msg, "accepted the stored sign-in") {
		t.Fatalf("unexpected doctor result: failed=%v rows=%+v", failed, rows)
	}
}

// stepPATH points PATH at a directory holding a brew stub, or one holding
// nothing: the install step the adapter wording names comes from the machine's
// PATH (#369), so each case chooses the machine it runs on.
func stepPATH(t *testing.T, brew bool) {
	t.Helper()
	dir := t.TempDir()
	if brew {
		if err := os.WriteFile(filepath.Join(dir, "brew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// The adapter line's wording is the contract GH-272 fixed: it says whether this
// endpoint needs a translator and whether cliproxyapi is installed, and is
// absent when nothing decides the need. The
// not-installed verdict cannot be produced end to end on a machine that has
// cliproxyapi installed (discovery finds it at a fixed path), so the wording is pinned here, where the verdict is an input. The empty key
// sends no request, so the test needs no curl; the profile name matches no
// real process, so no running session is reported either. The install step the
// FAIL wording names is the machine's own (#369): brew's command where brew is
// on PATH; where it is not, that command beside the project page the installer
// gives too (GH-1041), so a brew-first reader still has the command.
func TestDoctorRouteAdapterLine(t *testing.T) {
	cases := []struct {
		name string
		need TranslatorNeed
		brew bool
		kind string
		msg  string
	}{
		{"needed and installed", TranslatorNeed{Known: true, Needed: true, Installed: true}, true, "OK",
			"adapter: this endpoint needs a translator; cliproxyapi is installed"},
		{"needed and not installed, brew on PATH", TranslatorNeed{Known: true, Needed: true}, true, "FAIL",
			"adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: brew install cliproxyapi"},
		{"needed and not installed, no brew", TranslatorNeed{Known: true, Needed: true}, false, "FAIL",
			"adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"},
		{"not needed", TranslatorNeed{Known: true}, true, "OK",
			"adapter: this endpoint needs no translator"},
		{"unknown, translator installed", TranslatorNeed{Installed: true}, true, "", ""},
		{"unknown, translator not installed", TranslatorNeed{}, false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stepPATH(t, c.brew)
			var rows []DoctorRow
			DoctorAdapter("doctor-route-verdict", "", "",
				func(string) TranslatorNeed { return c.need }, false, nil,
				func(r DoctorRow) { rows = append(rows, r) })
			failed := false
			for _, r := range rows {
				if r.Kind == "FAIL" {
					failed = true
				}
			}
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
			wantFix := ""
			if c.kind == "FAIL" {
				step := "brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"
				if c.brew {
					step = "brew install cliproxyapi"
				}
				wantFix = "install the translator: " + step
			}
			if line.Fix != wantFix {
				t.Fatalf("fix %q, want %q", line.Fix, wantFix)
			}
			if failed != (c.kind == "FAIL") {
				t.Fatalf("failed=%v, want %v", failed, c.kind == "FAIL")
			}
		})
	}
}

// The adapter match for a live adapter whose exec path carries a space:
// the joined command line cannot say where the path ends and the arguments
// begin, the kernel's argv can. The session is reported with the adapter's own
// pid as the in-process shim (GH-49, PR #40), exactly as a live session reads.
func TestRunningAdapterMatchesArgvAcrossSpaces(t *testing.T) {
	profile := "ra" + strconv.Itoa(os.Getpid())
	cmd := holdProc(t, os.Args[0], BridgeFiles(t.TempDir(), "p")[2],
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
	profile := "rw" + strconv.Itoa(os.Getpid())
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 70), "ccmorph-core")
	cmd := holdProc(t, os.Args[0], BridgeFiles(t.TempDir(), "p")[2], long, "adapter", profile)
	want := fmt.Sprintf("%d\t%d:shim", cmd.Process.Pid, cmd.Process.Pid)
	if got := runningAdapter(profile); got != want {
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
	translatorSession := "4321\t4322:cliproxyapi,4321:shim"
	cases := []struct {
		name                    string
		model, listing, running string
		need                    TranslatorNeed
		brew                    bool
		kind, msg               string
	}{
		{"needed, installed", "", "", "", TranslatorNeed{Known: true, Needed: true, Installed: true}, true, "OK",
			"adapter: this endpoint needs a translator; cliproxyapi is installed"},
		{"needed, not installed, brew on PATH", "", "", "", TranslatorNeed{Known: true, Needed: true}, true, "FAIL",
			"adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: brew install cliproxyapi"},
		{"needed, not installed, no brew", "", "", "", TranslatorNeed{Known: true, Needed: true}, false, "FAIL",
			"adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"},
		{"needed, installed, in use", "", "", translatorSession, TranslatorNeed{Known: true, Needed: true, Installed: true}, true, "OK",
			"adapter: this endpoint needs a translator; cliproxyapi is installed; an open session on this profile is using one now"},
		{"not needed", "", "", "", TranslatorNeed{Known: true}, true, "OK",
			"adapter: this endpoint needs no translator"},
		{"session running a translator", "", "", translatorSession, TranslatorNeed{}, true, "OK",
			"adapter: this profile needs a translator now: an open session on it is running cliproxyapi"},
		{"session with the hooks shim and a translator", "", "", "4321\t4322:cliproxyapi,4323:hooks-shim", TranslatorNeed{}, true, "OK",
			"adapter: this profile needs a translator now: an open session on it is running cliproxyapi"},
		{"session without a translator", "", "", "4321\t4321:shim", TranslatorNeed{}, true, "OK",
			"adapter: this profile needs no translator now: its open session runs without one"},
		{"no model, installed", "", list, "", TranslatorNeed{Installed: true}, true, "INFO",
			"adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); cliproxyapi is installed; choose one: ccmorph set demo model <model-id>"},
		{"no model, not installed", "", list, "", TranslatorNeed{}, false, "INFO",
			"adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); cliproxyapi is not installed; choose one: ccmorph set demo model <model-id>"},
		{"no model, process listing unreadable", "", list, "__UNKNOWN__", TranslatorNeed{}, false, "INFO",
			"adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); cliproxyapi is not installed; choose one: ccmorph set demo model <model-id>"},
		{"saved model nothing classified", "glm-4.6", list, "", TranslatorNeed{Installed: true}, true, "", ""},
		{"no model, no listing", "", "", "", TranslatorNeed{}, false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stepPATH(t, c.brew)
			kind, msg := adapterLine("demo", c.model, c.listing, c.running, c.need)
			if kind != c.kind || msg != c.msg {
				t.Fatalf("got %q %q, want %q %q", kind, msg, c.kind, c.msg)
			}
		})
	}
}

func TestDoctorAnnouncesProcessTableBeforeReadingInBothModes(t *testing.T) {
	orig := sysctlTable
	t.Cleanup(func() { sysctlTable = orig })
	for _, verbose := range []bool{false, true} {
		notices := make(chan string, 1)
		atRead := make(chan string, 1)
		sysctlTable = func() (map[int]psRow, bool) {
			select {
			case msg := <-notices:
				atRead <- msg
			default:
				atRead <- ""
			}
			return map[int]psRow{}, true
		}
		DoctorAdapter("demo", "", "", func(string) TranslatorNeed { return TranslatorNeed{} }, verbose,
			func(msg string) { notices <- msg }, func(DoctorRow) {})
		select {
		case msg := <-atRead:
			if !strings.Contains(msg, "looking for a running translator (this check takes up to about 1 second)") {
				t.Errorf("verbose=%v: process-table reader started without its bounded notice: %q", verbose, msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("verbose=%v: process-table read did not start", verbose)
		}
	}
}

// Listener rows arrive as their own reads answer: a second holder whose
// listener read stalls must not hold the adapter verdict or the first
// holder's row. listen answers the first holder at once and the second only
// once released, and the test walks events as they come — gates, not a clock.
func TestDoctorAdapterListenerRowsArriveAsTheirChecksAnswer(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	listen := func(pid string) string {
		if pid == "2" {
			<-release
		}
		return "127.0.0.1:8080"
	}
	type event struct{ kind, msg string }
	events := make(chan event, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		adapterListenerRows("1", "1:shim,2:cliproxyapi", listen,
			func(what string) { events <- event{"say", what} },
			func(r DoctorRow) { events <- event{"row", r.Msg} })
	}()
	for _, want := range []struct{ kind, substr string }{
		{"say", "listening on"},
		{"row", "in-process shim"},
		{"say", "listening on"},
	} {
		select {
		case e := <-events:
			if e.kind != want.kind || !strings.Contains(e.msg, want.substr) {
				open()
				<-done
				t.Fatalf("got %s %q, want %s containing %q", e.kind, e.msg, want.kind, want.substr)
			}
		case <-time.After(10 * time.Second):
			open()
			<-done
			t.Fatalf("never saw %s %q while the second listener read held", want.kind, want.substr)
		}
	}
	// The stalled holder's row waits for its own read: nothing follows the
	// second notice until the read is released.
	select {
	case e := <-events:
		open()
		<-done
		t.Fatalf("the stalled holder's row arrived before its read answered: %+v", e)
	case <-time.After(100 * time.Millisecond):
	}
	open()
	select {
	case e := <-events:
		if e.kind != "row" || !strings.Contains(e.msg, "cliproxyapi child listener 127.0.0.1:8080 (pid 2") {
			<-done
			t.Fatalf("released row wrong: %+v", e)
		}
	case <-time.After(10 * time.Second):
		<-done
		t.Fatal("the released holder's row never arrived")
	}
	<-done
}
