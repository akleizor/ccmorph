package ops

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
	"testing"

	"github.com/akleizor/ccmorph/cli/store"
)

func signinFromKeychain(read func(string, string) ([]byte, error)) func(string) (string, string, bool) {
	return func(home string) (string, string, bool) {
		return store.StoredSigninWith(home, read)
	}
}

func TestDoctorEmptySubscriptionFromKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain storage is macOS only")
	}
	readKeychain := func(string, string) ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":""}}`), nil
	}
	rows, failed, _, _ := doctorRoute("test", "sub", "", "", "", nil, "", t.TempDir(), false, signinFromKeychain(readKeychain))
	if !failed || len(rows) != 1 || rows[0].Kind != "FAIL" || rows[0].Msg != "credentials: signed out of Claude; sign in again: ccmorph login test" || rows[0].Fix != "sign in again: ccmorph login test" {
		t.Fatalf("unexpected doctor result: failed=%v rows=%+v", failed, rows)
	}
}

func TestDoctorRefreshOnlySubscriptionFromKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain storage is macOS only")
	}
	readKeychain := func(string, string) ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"refresh"}}`), nil
	}
	rows, failed, _, _ := doctorRoute("test", "sub", "", "", "", nil, "", t.TempDir(), false, signinFromKeychain(readKeychain))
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
	readKeychain := func(service, account string) ([]byte, error) {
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
	rows, failed, _, _ := doctorRoute("test", "sub", "", "", "", nil, "", home, false, signinFromKeychain(readKeychain))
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
		"/x/my adapter/ccmorph", "--internal", "adapter", profile)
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
			return []string{"/opt/bin/ccmorph", "--internal", "translator", "-config", "/tmp/config.json"}, true
		case 102:
			return []string{"/opt/bin/ccmorph", "--internal", "tether", "100", "101"}, true
		default:
			return nil, false
		}
	}
	table := map[int]psRow{
		100: {ppid: 1, args: "/opt/bin/ccmorph --internal adapter demo"},
		101: {ppid: 100, args: "/opt/bin/ccmorph --internal translator -config /tmp/config.json"},
		102: {ppid: 100, args: "/opt/bin/ccmorph --internal tether 100 101"},
	}
	if got, want := adapterChildren(table, 100, readArgv), "100\t101:translator,100:shim"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAdapterChildrenReadsInterpreterHostTranslator(t *testing.T) {
	readArgv := func(pid int) ([]string, bool) {
		if pid == 101 {
			return []string{"/usr/bin/python3.13", "/opt/bin/ccmorph", "--internal", "translator", "-config", "/tmp/config.json"}, true
		}
		return nil, false
	}
	table := map[int]psRow{
		100: {ppid: 1, args: "/usr/bin/python3.13 /opt/bin/ccmorph --internal adapter demo"},
		101: {ppid: 100, args: "/usr/bin/python3.13 /opt/bin/ccmorph --internal translator -config /tmp/config.json"},
	}
	if got, want := adapterChildren(table, 100, readArgv), "100\t101:translator,100:shim"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
