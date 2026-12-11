package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// Issue #1210: every provider-login row says which method it uses before the
// choice — a browser sign-in or a device code, both through cliproxyapi — and
// which product or plan it lands in. The two Kimi logins (kimi.ai and kimi.com)
// never share their text, and a discovered provider this build does not know
// is never assumed to be a paste flow: it names both possible methods.
func TestProviderDetailDisclosesModeAndProduct(t *testing.T) {
	want := map[string]string{
		"antigravity": "Browser via cliproxyapi: Google Antigravity",
		"codex":       "Browser via cliproxyapi: ChatGPT (Codex)",
		"devin":       "Browser via cliproxyapi: Devin account",
		"kimi-ai":     "May open a browser: device code via cliproxyapi: kimi.ai account",
		"kimi":        "May open a browser: device code via cliproxyapi: kimi.com account",
		"meta":        "May open a browser: device code via cliproxyapi: Meta AI",
		"xai":         "May open a browser: device code via cliproxyapi: xAI (Grok)",
	}
	seen := map[string]string{}
	for provider, detail := range want {
		if got := providerDetail(provider); got != detail {
			t.Errorf("providerDetail(%q) = %q, want %q", provider, got, detail)
		}
		if other, dup := seen[detail]; dup {
			t.Errorf("%q and %q share the row text %q", other, provider, detail)
		}
		seen[detail] = provider
	}
	if got := providerDetail("future-provider"); got != "Browser/device, may open a browser, cliproxyapi: Future-provider" {
		t.Errorf("an unknown provider must not claim to be an offline paste, got %q", got)
	}
	// The shared table is what the login notice reads: a device login warns
	// the browser side effect before the bridge starts it, and an unknown one
	// names both methods.
	for provider, want := range map[string]string{
		"codex":           "Opening your browser to sign in to ChatGPT (Codex)",
		"kimi":            "Starting device sign-in to kimi.com account (may open a browser)",
		"future-provider": "Starting sign-in to Future-provider (may open a browser)",
	} {
		if got := providerSignInNotice(provider); got != want {
			t.Errorf("providerSignInNotice(%q) = %q, want %q", provider, got, want)
		}
	}
}

// Issue #1210 review: the native add menu gives the widest label — Kimi's 24
// cells — priority and fits the detail into the rest, which is 50 cells at 80
// columns. The browser side effect and the bridge prerequisite must be ahead of
// anything the fitter can cut, or a device row loses the warning before choice.
func TestProviderDetailSurvivesTheEightyColumnRow(t *testing.T) {
	const detailAt80 = 80 - len(uiMargin) - 24 - uiGap // widest label: Kimi
	for _, provider := range []string{"kimi-ai", "kimi", "meta", "xai", "future-provider"} {
		got := fit(providerDetail(provider), detailAt80)
		for _, want := range []string{"may open a browser", "cliproxyapi"} {
			if !strings.Contains(strings.ToLower(got), want) {
				t.Errorf("providerDetail(%q) fitted at 80 columns = %q, loses %q", provider, got, want)
			}
		}
	}
	for _, provider := range []string{"antigravity", "codex", "devin"} {
		if got := fit(providerDetail(provider), detailAt80); !strings.Contains(got, "Browser via cliproxyapi") {
			t.Errorf("providerDetail(%q) fitted at 80 columns = %q, loses the browser method", provider, got)
		}
	}
}

// Issue #1210 review: a row too wide for its detail column wraps under that
// column instead of cutting the disclosure away. The half-row case leaves 37
// detail cells, where the fitter used to hide the bridge and the account.
func TestProviderRowLinesKeepTheWholeDisclosure(t *testing.T) {
	row := "Kimi For Coding (global)\tMay open a browser: device code via cliproxyapi: kimi.ai account"
	const labelCells = 24
	for _, detailCells := range []int{50, 37} {
		lines := (uiTheme{}).rowLines(row, labelCells, false, detailCells+labelCells+uiGap)
		joined := strings.Join(lines, " ")
		for _, want := range []string{"May open a browser", "device code", "cliproxyapi", "kimi.ai account"} {
			if !strings.Contains(joined, want) {
				t.Errorf("detail fitted to %d cells = %q, loses %q", detailCells, joined, want)
			}
		}
	}
}

// Issue #1210: help add groups the discovered logins by the method the row
// names, so a reader learns which ones open a browser before choosing. Every
// group names the bridge prerequisite; the device group warns of the browser.
func TestProviderSignInHelpGroupsSplitByMethodAndNameTheBridge(t *testing.T) {
	providers := []string{"antigravity", "codex", "devin", "kimi-ai", "kimi", "meta", "xai", "future-provider"}
	want := []string{
		"Browser sign-in through cliproxyapi: Antigravity, Codex, Devin.",
		"Device-code sign-in through cliproxyapi (may open a browser): Kimi For Coding (global), Kimi For Coding (China), Meta, xAI.",
		"Browser or device sign-in through cliproxyapi: Future-provider.",
	}
	if got := providerSignInHelpGroups(providers); !slices.Equal(got, want) {
		t.Fatalf("providerSignInHelpGroups = %q, want %q", got, want)
	}
	for _, group := range providerSignInHelpGroups(providers) {
		if !strings.Contains(group, "cliproxyapi") {
			t.Errorf("a provider group must name the bridge prerequisite: %q", group)
		}
	}
}

// Issue #1210: the Custom endpoint is judged at its own question, before a key
// is asked for or sent. A scheme with no host, a port with no host, a missing
// or wrong scheme, and embedded whitespace are all refused; a blank answer is
// the default, and a real URL keeps its spelling.
func TestEndpointUsableRequiresAnHTTPHost(t *testing.T) {
	for _, c := range []struct {
		name     string
		endpoint string
		ok       bool
	}{
		{"blank is the default", "", true},
		{"http host", "http://gw.invalid", true},
		{"https host with port", "https://GW.Example.invalid:8443/team%2Fone", true},
		{"loopback with port", "http://127.0.0.1:8080/v1", true},
		{"IPv6 host", "https://[::1]:8443/v1", true},
		{"escaped path", "https://gw.invalid/caf%C3%A9", true},
		{"bare http scheme", "http://", false},
		{"bare https scheme", "https://", false},
		{"scheme and port only", "http://:8080", false},
		{"port with no host", "https://:443/v1", false},
		{"no scheme", "gw.invalid", false},
		{"wrong scheme", "ftp://gw.invalid", false},
		{"embedded space", "http://gw.invalid/a b", false},
		{"highest port", "https://gw.invalid:65535", true},
		{"lowest port", "http://gw.invalid:1", true},
		{"port zero", "http://gw.invalid:0", false},
		{"port above the range", "http://gw.invalid:65536", false},
		{"port far above the range", "https://gw.invalid:99999", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := endpointUsable(c.endpoint); got != c.ok {
				t.Errorf("endpointUsable(%q) = %v, want %v", c.endpoint, got, c.ok)
			}
		})
	}
}

// GH-456: the bridge's own flags can look like a provider login. A row like
// "-login-proxy string" carries the -login marker, but the leading dash the
// parse strips is that same marker's dash, so the position came back -1 and
// the slice panicked — on every `ccmorph add` with the bridge installed. It is
// a bridge flag, not a sign-in: the row is skipped, and the login rows around
// it still parse.
func TestProviderListSkipsABridgeFlagThatOnlyLooksLikeALogin(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '  -login-proxy string' '  -kimi-login' '  -codex-login'\n"
	if err := os.WriteFile(filepath.Join(dir, "cliproxyapi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	got, ok := providerList()
	if !ok {
		t.Fatal("a bridge on PATH was reported missing")
	}
	if want := []string{"kimi", "codex"}; !slices.Equal(got, want) {
		t.Errorf("providerList() = %q, want %q", got, want)
	}
}

// #449: the preset's three tier columns are opus, sonnet and haiku by name.
// The wizard zips them onto the words after fable, so reordering modelid.TierWords
// would silently write a column under another tier's key; this pins the keys
// the columns land on. Fable has no column: it is left to `ccmorph config set`.
func TestAddWizardTierColumnsArePinnedByName(t *testing.T) {
	got := tierColumns([]string{"m-opus", "m-sonnet", "m-haiku"})
	want := []string{
		"env.ANTHROPIC_DEFAULT_OPUS_MODEL=m-opus",
		"env.ANTHROPIC_DEFAULT_SONNET_MODEL=m-sonnet",
		"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=m-haiku",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tier columns = %q, want %q", got, want)
	}
	for _, line := range got {
		if strings.Contains(line, "FABLE") {
			t.Fatalf("a preset column wrote fable's key: %q", line)
		}
	}
}

// handoffForwardDeadline bounds the wait for the handoff's async forward
// (GH-851). Measured with the whole suite loaded, a forward lands within
// milliseconds of the signal; the one observed loss (2026-11-24) was a
// scheduling stall of ~13 s. The deadline is the wait's bound, never its
// pacing: the pass path reads the moment the child dies, and 60 s still
// sits under the 120 s hang bound the zsh suite shares.
const handoffForwardDeadline = 60 * time.Second

// GH-649, GH-837: closing the terminal sends SIGHUP/SIGTERM to the whole
// foreground process group, and Ctrl-C sends SIGINT. The sign-in child must be
// the one that dies — the parent has to survive long enough to run the caller's
// rollback. Before the handoff the default disposition killed this process
// outright, which here took the whole test binary down with it: reaching the
// assertions is half the assertion.
//
// GH-851: the handoff is deliberately async, so the test must not let the
// child's own life end the wait. The old child left on its own in ~5 s and a
// machine that stalled the parent's scheduling past that read as a broken
// handoff. The child here outlives the deadline by minutes: only the
// forwarded signal can end this wait, and the deadline — the test's own
// bound, in the zsh suite's hang-bound spirit — names the lost forward.
// selfTestBinary returns the path to this test binary so signal tests can
// spawn controlled children without a PATH lookup or a platform-specific path
// like /bin/true vs /usr/bin/true (REVIEW.md rule 3).
func selfTestBinary() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return os.Args[0]
}

// TestSignInSignalGuardChild is the controlled child the signal tests spawn:
// this test binary re-run by its own path (the TestRouteHoldChild precedent),
// so no planted tool on PATH and no missing platform binary can decide an
// outcome. Run on its own without its env var it does nothing.
func TestSignInSignalGuardChild(t *testing.T) {
	switch os.Getenv("CCMORPH_TEST_SIGNAL_GUARD_CHILD") {
	case "exit":
		os.Exit(0)
	case "block":
		time.Sleep(24 * time.Hour)
	}
}

// signInSignalGuardChild builds an exec.Cmd for a controlled child in the
// given mode ("exit" or "block") without resolving any tool through PATH.
func signInSignalGuardChild(mode string) *exec.Cmd {
	cmd := exec.Command(selfTestBinary(), "-test.run=^TestSignInSignalGuardChild$")
	cmd.Env = append(envDrop(os.Environ(), "CCMORPH_TEST_SIGNAL_GUARD_CHILD"),
		"CCMORPH_TEST_SIGNAL_GUARD_CHILD="+mode)
	return cmd
}

func TestHandSignInSignalsReachTheChildNotTheParent(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			cmd := signInSignalGuardChild("block")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Exactly one Wait for this child; its outcome waits on the
			// channel, so every path below can take it without hanging.
			gone := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				gone <- cmd.Wait()
			}()
			// Whatever the outcome below, the child is ours to clear — and
			// ours until the Wait returns, so a path that leaves early (the
			// deadline, a failed Kill) kills it and joins that one waiter:
			// the binary never exits ahead of the reap. On the green path
			// the child died of the forward, the kill finds no process and
			// the join has already happened.
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-reaped
			})
			release := handSignInSignals(cmd.Process)
			defer release()
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			var err error
			select {
			case err = <-gone:
			case <-time.After(handoffForwardDeadline):
				// The child cannot outlive its sleep within the deadline, so
				// a timeout here is the lost forward itself.
				t.Fatalf("the child outlived the forwarded %v: no signal reached it within %v",
					sig, handoffForwardDeadline)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("the child outlived the forwarded %v: %v", sig, err)
			}
			ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != sig {
				t.Fatalf("the child did not die of the forwarded %v: %v", sig, err)
			}
		})
	}
}

func TestShownEndpointNeverPrintsACredential(t *testing.T) {
	const login = "user:" + "canary835"
	const host = "gateway.invalid"
	for _, c := range []struct{ name, url, want string }{
		{"blank is the default host", "", "api.anthropic.com"},
		{"bare host", host, host},
		{"bare host with a port", host + ":8080", host + ":8080"},
		{"scheme URL", "http://" + host, "http://" + host},
		{"scheme URL is shown as stored", "https://GW.Example.invalid/Y", "https://GW.Example.invalid/Y"},
		{"literal route is shown as stored", "https://" + host + "/café", "https://" + host + "/café"},
		{"escaped route is shown as stored", "https://" + host + "/team%2Fone", "https://" + host + "/team%2Fone"},
		{"already-escaped route is shown as stored", "https://" + host + "/caf%C3%A9", "https://" + host + "/caf%C3%A9"},
		{"scheme URL with a login on a literal route", "https://" + login + "@" + host + "/café", "https://" + host + "/café"},
		{"scheme URL with a fragment", "https://" + host + "/v1#canary835", "https://" + host + "/v1"},
		{"scheme URL with a login", "http://" + login + "@" + host, "http://" + host},
		{"scheme URL with a login and a port", "http://" + login + "@" + host + ":8080", "http://" + host + ":8080"},
		{"scheme URL with a key in its query", "http://" + host + "/v1?key=canary835", "http://" + host + "/v1"},
		{"login without a scheme", login + "@" + host, "<redacted>"},
		{"login without a scheme, with a port and a path", login + "@" + host + ":8080/v1", "<redacted>"},
		{"query without a scheme", host + "/v1?key=canary835", "<redacted>"},
		{"fragment without a scheme", host + "#canary835", "<redacted>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := shownEndpoint(c.url)
			if got != c.want {
				t.Errorf("shownEndpoint = %q, want %q", got, c.want)
			}
			if strings.Contains(got, "canary835") {
				t.Errorf("shownEndpoint printed the credential: %q", got)
			}
		})
	}
}

// #852: the credential scan globs the per-provider auth dir under the
// profile root, which is user-settable and must stay literal. A root with
// an unclosed `[` made the joined pattern invalid, the ignored error answered
// nothing, and a completed sign-in was reported as "no credential appeared".
func TestProviderLoginFindsTheCredentialUnderABracketedRoot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state[6")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The fake stands in for cliproxyapi's browser login: it takes its auth
	// dir from the -config file and writes the sign-in there, exactly as the
	// real login leaves it on disk.
	script := "#!/bin/sh\n" +
		"dir=$(sed -n 's/^auth-dir: \"\\(.*\\)\"$/\\1/p' \"$3\")\n" +
		"printf '{\"access_token\":\"x\"}' > \"$dir/cred.json\"\n"
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The fake itself shells out to sed, so PATH is the fake first and the
	// tools after, not the fake alone.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	l := &launcher{dir: dir}
	if !l.providerLogin("demo", "codex") {
		t.Fatal("a finished sign-in under a root holding `[` was reported as no credential")
	}
	if _, err := os.Stat(filepath.Join(dir, "auth", "demo", "cred.json")); err != nil {
		t.Fatalf("the written credential was not found by the scan: %v", err)
	}
}

// GH-1085: add's receipt and doctor both answer where a credential rests from
// the raw conf, not from the resolved value and not from the OS: a plain value
// is a stored credential in the conf, a keychain reference names its account,
// and an absent or empty field answers nothing. The plaintext value itself is
// never the answer.
func TestCredentialLocationReadsTheRawConf(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const canary = "sk-ant-api03-location-canary"
	plain := write("plain.conf", "type=apikey\napi_key="+canary+"\n")
	if account, known := credentialLocation(plain, "api_key"); account != "" || !known {
		t.Fatalf("plaintext: account %q known %v; want no account and known", account, known)
	}
	ref := write("ref.conf", "type=apikey\napi_key="+"keychain:"+"demo.api_key\n")
	if account, known := credentialLocation(ref, "api_key"); account != "demo.api_key" || !known {
		t.Fatalf("keychain reference: account %q known %v; want demo.api_key and known", account, known)
	}
	if account, known := credentialLocation(filepath.Join(dir, "absent.conf"), "api_key"); account != "" || known {
		t.Fatalf("absent conf: account %q known %v; want no answer", account, known)
	}
	missing := write("missing.conf", "type=apikey\n")
	if account, known := credentialLocation(missing, "api_key"); account != "" || known {
		t.Fatalf("absent field: account %q known %v; want no answer", account, known)
	}
	empty := write("empty.conf", "type=apikey\napi_key=keychain:\n")
	if account, known := credentialLocation(empty, "api_key"); account != "" || known {
		t.Fatalf("empty reference: account %q known %v; want no answer", account, known)
	}
	account, _ := credentialLocation(plain, "api_key")
	if strings.Contains(account, canary) {
		t.Fatalf("the location answer carried the plaintext value: %q", account)
	}
}

// GH-1085: the receipt's storage clause answers from the raw conf and names
// each of the three outcomes, never the key and never a guess.
func TestAPIKeyStorageSuffix(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plain := write("plain.conf", "type=apikey\napi_key=sk-ant-api03-1085-add-canary\n")
	if got, want := apiKeyStorageSuffix(plain, "api_key"), " — API key stored in "+plain+" (plaintext)"; got != want {
		t.Errorf("plaintext suffix = %q, want %q", got, want)
	}
	ref := write("ref.conf", "type=apikey\napi_key="+"keychain:"+"demo.api_key\n")
	want := " — API key stored in a keychain (service ccmorph, account demo.api_key)"
	if got := apiKeyStorageSuffix(ref, "api_key"); got != want {
		t.Errorf("keychain suffix = %q, want %q", got, want)
	}
	if got, want := apiKeyStorageSuffix(filepath.Join(dir, "missing.conf"), "api_key"),
		" — could not confirm where the API key is stored"; got != want {
		t.Errorf("unreadable conf suffix = %q, want %q", got, want)
	}
}

// addReceiptFixture is one isolated add: a redirected state root carrying a
// space and brackets, its own profiles dir, an empty libexec (so no sizing
// probe follows the save), and a PATH whose first entry holds this test's curl
// and security doubles — a scratch HOME alone does not isolate a macOS login
// keychain.
type addReceiptFixture struct {
	l                *launcher
	state, profiles  string
	bin, calls, item string
}

func newAddReceiptFixture(t *testing.T, securityBody string) *addReceiptFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	f := &addReceiptFixture{
		state:    filepath.Join(root, "state [redirected]"),
		profiles: filepath.Join(root, "profiles"),
		bin:      filepath.Join(root, "bin"),
		calls:    filepath.Join(root, "security.calls"),
		item:     filepath.Join(root, "security.stdin"),
	}
	for _, d := range []string{f.state, f.profiles, f.bin, filepath.Join(root, "libexec"), filepath.Join(root, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	t.Setenv("SECURITY_CALLS", f.calls)
	t.Setenv("SECURITY_STDIN", f.item)
	curl := "#!/bin/sh\nprintf '%s\\n' '{\"data\":[]}' '__CCMORPH_STATUS__200'\n"
	if err := os.WriteFile(filepath.Join(f.bin, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	if securityBody != "" {
		if err := os.WriteFile(filepath.Join(f.bin, "security"), []byte(securityBody), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.l = &launcher{dir: f.state, profileDirs: f.profiles, libexec: filepath.Join(root, "libexec")}
	return f
}

const addTestLoginKeychain = "/fixture/login with spaces.keychain-db"
const addTestKeychainPaths = `case "$1" in
login-keychain) printf '    "%s"\n' '` + addTestLoginKeychain + `'; exit 0 ;;
default-keychain) printf '    "/fixture/not-the-login.keychain-db"\n'; exit 0 ;;
esac
`

// securityLogsItsCalls records argv separately from the fake’s answer.
const securityLogsItsCalls = "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SECURITY_CALLS\"\n"

// pipeAddAnswers feeds the piped add wizard answers and makes every prompt
// non-interactive; restored after the test.
func pipeAddAnswers(t *testing.T, answers ...string) {
	t.Helper()
	in, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(strings.Join(answers, "\n") + "\n"); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	oldIn, oldTTY := os.Stdin, isTTY
	os.Stdin, isTTY = in, func(int) bool { return false }
	t.Cleanup(func() { os.Stdin, isTTY = oldIn, oldTTY; in.Close() })
}

// GH-1085: the Added line names where the key actually rests. A keychain that
// takes the key leaves a reference in the conf and names the item; one that
// refuses, or no keychain at all, leaves the mode-0600 conf and names that
// path. The add-time store is scoped to the new profile, and no command error
// (which can carry the key) reaches the screen.
func TestAddAPIKeyReportsTheSavedCredentialLocation(t *testing.T) {
	// Nonparallel: it pins the package's goos seam and os.Stdin.
	const name = "demo"
	const key = "sk-ant-api03-1085-add-canary"
	const endpointSecret = "1085-endpoint-canary"
	const url = "https://user:" + endpointSecret + "@gw.example.invalid/v1?key=" + endpointSecret
	const shown = "https://gw.example.invalid/v1"
	// A sibling conf the add must never touch: its key is plain, and it would be
	// migrated by a walk this add may not run.
	sibling := "type=apikey\napi_key=sk-sibling-plain-1085\n"
	answers := []string{"custom", url, key}
	for _, tc := range []struct {
		name          string
		security      string
		linux         bool
		writeFails    bool
		wantPlaintext bool
		wantCalls     string
		wantStdin     bool
		wantRC        int
	}{
		{
			name: "keychain takes the key",
			security: securityLogsItsCalls +
				addTestKeychainPaths +
				"if [ \"$1\" = -i ]; then IFS= read -r line; printf '%s\\n' \"$line\" >> \"$SECURITY_STDIN\"; exit 0; fi\nexit 1\n",
			wantCalls: "login-keychain\n-i\n",
			wantStdin: true,
			wantRC:    0,
		},
		{
			name: "keychain refuses the key",
			security: securityLogsItsCalls +
				addTestKeychainPaths +
				"if [ \"$1\" = -i ]; then IFS= read -r line; printf '%s\\n' \"$line\" >> \"$SECURITY_STDIN\"; printf 'refused %s\\n' \"$line\" >&2; exit 1; fi\nexit 1\n",
			wantPlaintext: true,
			wantCalls:     "login-keychain\n-i\n",
			wantStdin:     true,
			wantRC:        0,
		},
		{
			name:          "no login keychain even when a default exists",
			security:      securityLogsItsCalls + "[ \"$1\" = default-keychain ] && printf '    \"/fixture/default.keychain-db\"\\n' && exit 0\nexit 1\n",
			wantPlaintext: true,
			wantCalls:     "login-keychain\n",
			wantRC:        0,
		},
		{
			// The keychain attempt is add's darwin step: off darwin it must not
			// run, even when a security on PATH would happily take the key.
			name: "another OS never reaches a keychain",
			security: securityLogsItsCalls +
				addTestKeychainPaths +
				"if [ \"$1\" = -i ]; then IFS= read -r line; printf '%s\\n' \"$line\" >> \"$SECURITY_STDIN\"; exit 0; fi\nexit 1\n",
			linux:         true,
			wantPlaintext: true,
			wantRC:        0,
		},
		{
			name:       "conf write fails",
			security:   securityLogsItsCalls + "exit 0\n",
			writeFails: true,
			wantRC:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldGOOS := goos
			goos = "darwin"
			if tc.linux {
				goos = "linux"
			}
			t.Cleanup(func() { goos = oldGOOS })
			f := newAddReceiptFixture(t, tc.security)
			t.Cleanup(func() { util.ReleaseLive(f.l.profileDirs, name) })
			if err := os.WriteFile(f.l.conf("sibling"), []byte(sibling), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.writeFails {
				// A file where the state root should be: the conf write is the
				// first step that fails, and no keychain attempt follows it.
				blocked := filepath.Join(t.TempDir(), "state-is-a-file")
				if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.l.dir = blocked
			}
			pipeAddAnswers(t, answers...)
			out, rc := readerOutput(t, func() int { return f.l.addAPIKey(name) })
			if rc != tc.wantRC {
				t.Fatalf("add rc %d, want %d; output:\n%s", rc, tc.wantRC, out)
			}
			if strings.Contains(out, key) || strings.Contains(out, endpointSecret) {
				t.Fatalf("the add printed a credential or the endpoint's login/query: %q", out)
			}
			calls, _ := os.ReadFile(f.calls)
			if got := string(calls); got != tc.wantCalls {
				t.Fatalf("security was run %q, want %q", got, tc.wantCalls)
			}
			if tc.writeFails {
				if strings.Contains(out, "Added") {
					t.Fatalf("a failed conf write printed a success line: %q", out)
				}
				if _, err := os.Stat(f.item); !os.IsNotExist(err) {
					t.Fatalf("a failed conf write reached the keychain: %v", err)
				}
				return
			}
			conf, err := os.ReadFile(f.l.conf(name))
			if err != nil {
				t.Fatal(err)
			}
			account, known := credentialLocation(f.l.conf(name), "api_key")
			if !known || (account == "") != tc.wantPlaintext || (!tc.wantPlaintext && !strings.HasSuffix(account, "."+name+".api_key")) {
				t.Fatal("the conf does not identify the expected storage")
			}
			wantPrefix := "type=apikey\napi_key=keychain:" + account + "\n"
			if tc.wantPlaintext {
				wantPrefix = "type=apikey\napi_key=" + key + "\n"
			}
			if got := string(conf); !strings.HasPrefix(got, wantPrefix) || !strings.Contains(got, "base_url="+url+"\n") {
				t.Fatalf("conf = %q, want it to start %q and carry the endpoint", got, wantPrefix)
			}
			receipt := "Added " + name + " (API key → " + shown + ")"
			if tc.wantPlaintext {
				receipt += " — API key stored in " + f.l.conf(name) + " (plaintext)"
			} else {
				receipt += " — API key stored in the login keychain (service ccmorph, account " + account + ")"
			}
			if !strings.Contains(out, receipt) {
				t.Fatalf("the Added line does not name where the key rests; want %q in:\n%s", receipt, out)
			}
			if got := strings.Count(out, "Added "); got != 1 {
				t.Fatalf("the add printed %d Added lines, want one: %q", got, out)
			}
			if tc.wantStdin {
				item, err := os.ReadFile(f.item)
				if err != nil {
					t.Fatalf("the keychain received no item: %v", err)
				}
				// A refusal leaves no reference; still require the submitted item
				// to have the account shape and the exact credential and destination.
				if tc.wantPlaintext {
					_, tail, _ := strings.Cut(string(item), ` -a "`)
					account, _, _ = strings.Cut(tail, `"`)
				}
				want := `add-generic-password -s ccmorph -a "` + account + `" -w "` + key + `" "` + addTestLoginKeychain + "\"\n"
				if string(item) != want || !strings.HasPrefix(account, "login.") || !strings.HasSuffix(account, "."+name+".api_key") {
					t.Fatal("add did not target the login keychain explicitly with a create-only write")
				}
			} else if _, err := os.Stat(f.item); !os.IsNotExist(err) {
				t.Fatalf("a keychain write ran without a usable keychain: %v", err)
			}
			// The add-time store touches exactly the one conf it wrote.
			if got, err := os.ReadFile(f.l.conf("sibling")); err != nil || string(got) != sibling {
				t.Fatalf("the sibling conf was rewritten by the add: %q (%v)", got, err)
			}
		})
	}
}

// ---------- Issue #1361: the sign-in signal window ----------

func init() {
	if os.Getenv("CCMORPH_TEST_FAKE_CLAUDE") != "1" || filepath.Base(os.Args[0]) != "claude" {
		return
	}
	runFakeSignInClaude(os.Args[1:])
}

// runFakeSignInClaude acts as the stub `claude` binary for the sign-in signal
// tests when this test binary is invoked through the fixture's <bin>/claude
// symlink. Running the stub directly in this binary avoids any PATH lookup,
// platform-specific host binary, or shell execve signal race.
func runFakeSignInClaude(args []string) {
	if len(args) < 2 || args[0] != "auth" {
		os.Exit(0)
	}
	var action string
	switch args[1] {
	case "logout":
		os.Exit(0)
	case "login":
		action = os.Getenv("CCMORPH_TEST_FAKE_CLAUDE_LOGIN")
	case "status":
		action = os.Getenv("CCMORPH_TEST_FAKE_CLAUDE_STATUS")
	default:
		os.Exit(0)
	}
	for _, step := range strings.Split(action, ",") {
		switch step {
		case "", "exit0":
			os.Exit(0)
		case "exit1":
			os.Exit(1)
		case "sigint":
			_ = syscall.Kill(os.Getppid(), syscall.SIGINT)
		case "sigterm":
			_ = syscall.Kill(os.Getppid(), syscall.SIGTERM)
		case "status_ok":
			_, _ = os.Stdout.WriteString(`{"loggedIn": true, "email": "a@example.com"}` + "\n")
		case "block":
			time.Sleep(24 * time.Hour)
		}
	}
	os.Exit(0)
}

// TestAddSubSignInSignalChild is the re-exec child of the sign-in signal tests
// below: this test binary re-run straight into addSub's browser sign-in, whose
// state root CCMORPH_TEST_ADD_SUB_SIGNAL_STATE names (TestRouteEnvChild's
// shape). Run on its own it does nothing.
func TestAddSubSignInSignalChild(t *testing.T) {
	state := os.Getenv("CCMORPH_TEST_ADD_SUB_SIGNAL_STATE")
	if state == "" {
		return
	}
	if os.Getenv("CCMORPH_TEST_ADD_SUB_SIGNAL_LOAD") != "" {
		// The window sits between login.Start's spawn and the guard's
		// registration, so the child loads its own scheduler: with one P behind
		// three spinner bursts, every syscall handback on the main goroutine —
		// LookPath's stats, the fork, the spawn pipe — waits a scheduling turn
		// before the next line runs, and a core that registered only after
		// Start returned reaches signal.Notify too late to dodge a signal aimed
		// at that window. A core that registered before Start — where the
		// runtime itself queues the signal in its handler, wanted and non-fatal
		// — can be delayed to the cancel path by the same load but never handed
		// the default disposition: the load makes an unguarded window
		// unavoidable, never a guarded path flaky.
		origProcs := runtime.GOMAXPROCS(1)
		deadline := time.Now().Add(500 * time.Millisecond)
		var spinWG sync.WaitGroup
		for i := 0; i < 3; i++ {
			spinWG.Add(1)
			go func() {
				defer spinWG.Done()
				x := 0
				for time.Now().Before(deadline) {
					for end := x + 4_000_000; x < end; x++ {
					}
					runtime.Gosched()
				}
			}()
		}
		go func() {
			spinWG.Wait()
			runtime.GOMAXPROCS(origProcs)
		}()
	}
	l := &launcher{dir: state, profileDirs: filepath.Join(state, "profiles")}
	os.Exit(l.addSub("demo"))
}

// addSubSignInFixture is one iteration's world: a state root, an isolated
// HOME and TMPDIR, and a bin whose fake claude is a symlink to this test binary
// and the only directory on the child's PATH. Every host pointer the launcher
// or claude could read — HOME, TMPDIR, CCMORPH_STATE_DIR, CLAUDE_CONFIG_DIR,
// XDG_CONFIG_HOME — is dropped and rebuilt per child, so no real ~/.config is
// ever the test home and no host tool is ever resolved on PATH.
type addSubSignInFixture struct {
	state, home, tmp, bin string
	loginAction           string
	statusAction          string
}

func newAddSubSignInFixture(dir, loginAction, statusAction string) (*addSubSignInFixture, error) {
	f := &addSubSignInFixture{
		state:        filepath.Join(dir, "state"),
		home:         filepath.Join(dir, "home"),
		tmp:          filepath.Join(dir, "tmp"),
		bin:          filepath.Join(dir, "bin"),
		loginAction:  loginAction,
		statusAction: statusAction,
	}
	for _, d := range []string{f.state, filepath.Join(f.state, "profiles"), f.home, f.tmp, f.bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.Symlink(selfTestBinary(), filepath.Join(f.bin, "claude")); err != nil {
		return nil, err
	}
	return f, nil
}

// childCmd re-runs this test binary as the sign-in core for the fixture, in a
// process group of its own: the expiry and every failure path kill the whole
// group, so no child outlives the iteration, and WaitDelay closes the
// captured pipes even if a straggler would hold one.
func (f *addSubSignInFixture) childCmd(ctx context.Context, withLoad bool) *exec.Cmd {
	cmd := exec.CommandContext(ctx, selfTestBinary(), "-test.run=^TestAddSubSignInSignalChild$")
	env := os.Environ()
	for _, k := range []string{
		"HOME", "TMPDIR", "PATH",
		"CCMORPH_STATE_DIR", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME",
		"CCMORPH_TEST_ADD_SUB_SIGNAL_STATE", "CCMORPH_TEST_ADD_SUB_SIGNAL_LOAD",
		"CCMORPH_TEST_FAKE_CLAUDE", "CCMORPH_TEST_FAKE_CLAUDE_LOGIN", "CCMORPH_TEST_FAKE_CLAUDE_STATUS",
		"CCMORPH_TEST_SIGNAL_GUARD_CHILD",
	} {
		env = envDrop(env, k)
	}
	env = append(env,
		"HOME="+f.home,
		"TMPDIR="+f.tmp,
		"PATH="+f.bin,
		"CCMORPH_TEST_ADD_SUB_SIGNAL_STATE="+f.state,
		"CCMORPH_TEST_FAKE_CLAUDE=1",
		"CCMORPH_TEST_FAKE_CLAUDE_LOGIN="+f.loginAction,
		"CCMORPH_TEST_FAKE_CLAUDE_STATUS="+f.statusAction,
	)
	if withLoad {
		env = append(env, "CCMORPH_TEST_ADD_SUB_SIGNAL_LOAD=1")
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// assertSignInCancelled is addSub's promise on every cancel path (#837,
// #1361): exit 1 with `login failed`, and the name handed back whole — no
// conf, no profile home, no live lock. A core killed on the default
// disposition exits signaled with neither the line nor the rollback: the
// #1361 outcome, and the CI red of test_add_sub_interrupt_mid_login_frees_the_name
// at 0cc1760f, whose add.out ends at the banner line with the leftover-state
// assertion right behind it.
func assertSignInCancelled(t *testing.T, waitErr error, stderr, state string) {
	t.Helper()
	var ee *exec.ExitError
	if !errors.As(waitErr, &ee) {
		if waitErr == nil {
			t.Errorf("a sign-in cancelled mid-login exited 0; want exit 1 with 'login failed'; stderr=%q", stderr)
		} else {
			t.Errorf("the sign-in child could not be run to a verdict: %v", waitErr)
		}
	} else if ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus); !ok {
		t.Errorf("the sign-in child reported no wait status: %v", waitErr)
	} else if ws.Signaled() {
		t.Errorf("the sign-in died of %v instead of taking the cancel path — the signal landed in the window before the guard was installed (#1361); stderr=%q", ws.Signal(), stderr)
	} else if ws.ExitStatus() != 1 {
		t.Errorf("the cancelled sign-in exited %d, want 1; stderr=%q", ws.ExitStatus(), stderr)
	}
	if !strings.Contains(stderr, "login failed") {
		t.Errorf("the cancelled sign-in never printed 'login failed'; stderr=%q", stderr)
	}
	for _, p := range []string{
		filepath.Join(state, "demo.conf"),
		filepath.Join(state, "profiles", "demo"),
		paths.LiveLockPath(filepath.Join(state, "profiles"), "demo"),
	} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("the cancelled sign-in left %s behind, so the name stays blocked (stat: %v)", p, err)
		}
	}
}

// runAddSubSignInCancel runs one cancel iteration in its own throwaway world,
// with the fake claude's two live legs configured via loginAction and
// statusAction. signalAtBanner == 0: the fake claude itself signals its parent
// from the login or status leg and then blocks or exits. signalAtBanner != 0:
// the login blocks and this test sends that signal the instant the cancel
// banner reads. Safe to call from a worker goroutine: every failure reports
// and returns without calling Fatal off the test goroutine.
func runAddSubSignInCancel(t *testing.T, loginAction, statusAction string, signalAtBanner syscall.Signal, withLoad bool) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ccmorph-signin-window.")
	if err != nil {
		t.Errorf("iteration home: %v", err)
		return
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f, err := newAddSubSignInFixture(dir, loginAction, statusAction)
	if err != nil {
		t.Errorf("fixture: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), handoffForwardDeadline)
	defer cancel()
	cmd := f.childCmd(ctx, withLoad)
	var out, stderr bytes.Buffer
	cmd.Stderr = &stderr
	if signalAtBanner != 0 {
		// The banner itself invites Ctrl-C, so aim the signal at the moment
		// it reads. Using an explicit pipe lets cmd.Wait return as soon as
		// the core exits even if an unfixed core died on the default
		// disposition leaving a grandchild holding stdout open.
		pr, pw, perr := os.Pipe()
		if perr != nil {
			t.Errorf("stdout pipe: %v", perr)
			return
		}
		cmd.Stdout = pw
		banner := make(chan struct{})
		drainDone := make(chan struct{})
		var seen sync.Once
		go func() {
			defer close(drainDone)
			scanner := bufio.NewScanner(pr)
			for scanner.Scan() {
				if strings.Contains(scanner.Text(), "Opening your browser to sign in") {
					seen.Do(func() { close(banner) })
				}
			}
			_, _ = io.Copy(io.Discard, pr)
		}()
		if err := cmd.Start(); err != nil {
			_ = pw.Close()
			_ = pr.Close()
			<-drainDone
			t.Errorf("start: %v", err)
			return
		}
		_ = pw.Close()
		select {
		case <-banner:
			_ = cmd.Process.Signal(signalAtBanner)
		case <-drainDone:
			waitErr := cmd.Wait()
			_ = pr.Close()
			t.Errorf("the sign-in ended before ever printing the cancel banner: err=%v stderr=%q", waitErr, stderr.String())
			return
		case <-time.After(handoffForwardDeadline):
			cancel()
			_ = cmd.Wait()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-drainDone
			_ = pr.Close()
			t.Errorf("the sign-in never printed the cancel banner within %v", handoffForwardDeadline)
			return
		}
		waitErr := cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-drainDone
		_ = pr.Close()
		assertSignInCancelled(t, waitErr, stderr.String(), f.state)
		return
	}
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Errorf("start: %v", err)
		return
	}
	assertSignInCancelled(t, cmd.Wait(), stderr.String(), f.state)
}

// runAddSubSignInCancelBatch runs `runs` independent cancel iterations across
// up to maxWorkers goroutines.
func runAddSubSignInCancelBatch(t *testing.T, runs, maxWorkers int, loginAction, statusAction string, signalAtBanner syscall.Signal, withLoad bool) {
	t.Helper()
	workers := runtime.GOMAXPROCS(0)
	if workers > maxWorkers {
		workers = maxWorkers
	}
	if workers > runs {
		workers = runs
	}
	if workers < 1 {
		workers = 1
	}
	slots := make(chan int, runs)
	for i := 0; i < runs; i++ {
		slots <- i
	}
	close(slots)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range slots {
				runAddSubSignInCancel(t, loginAction, statusAction, signalAtBanner, withLoad)
			}
		}()
	}
	wg.Wait()
}

// A sign-in child that cancels the core the instant `auth login` starts must
// end every run as `login failed` with the name freed, never as a core killed
// on the default disposition with the half-made profile home and its live lock
// behind. The child's scheduler is loaded so the signal cannot dodge an
// unguarded spawn-to-signal.Notify gap, and the loop runs 40 iterations across
// parallel workers.
func TestAddSubSignInSelfSignallingChildAlwaysCancelsCleanly(t *testing.T) {
	runAddSubSignInCancelBatch(t, 40, 8, "sigint,block", "status_ok", 0, true)
}

// Ctrl-C / TERM / HUP at the banner: the fake claude's login blocks and the
// test signals the core the instant the banner that invites Ctrl-C reads. Every
// iteration must end as `login failed` + rollback for each of INT, TERM and
// HUP.
func TestAddSubSignInInterruptAtBannerAlwaysCancelsCleanly(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			runAddSubSignInCancelBatch(t, 10, 4, "block", "status_ok", sig, true)
		})
	}
}

// The readback leg of the sign-in guard: the guard stays active through
// `claude auth status` after `login.Wait`, so a signal arriving during readback
// still cancels cleanly (`login failed` + rollback) instead of taking the
// default disposition or saving a profile. Three subtests pin the class:
//   - blocking status: login exits 0 and status sends SIGTERM to the core then
//     blocks, so the iteration only ends once the guard forwards the signal to
//     the status child.
//   - immediate exit status: status sends SIGTERM to the core, prints valid
//     status JSON, and exits 0 immediately, proving release()+interrupted()
//     still cancels instead of saving the profile.
//   - signal as login exits: login sends SIGTERM to the core and exits 0,
//     proving a signal landing at login.Wait still cancels instead of
//     completing readback or reporting a status error.
func TestAddSubSignInInterruptDuringStatusReadbackAlwaysCancelsCleanly(t *testing.T) {
	t.Run("blocking status", func(t *testing.T) {
		runAddSubSignInCancelBatch(t, 10, 4, "exit0", "sigterm,block", 0, false)
	})
	t.Run("immediate exit status", func(t *testing.T) {
		runAddSubSignInCancelBatch(t, 10, 4, "exit0", "sigterm,status_ok,exit0", 0, false)
	})
	t.Run("signal as login exits", func(t *testing.T) {
		runAddSubSignInCancelBatch(t, 10, 4, "sigterm,exit0", "status_ok", 0, false)
	})
}

// The non-signal readback paths: with no signal arriving, subBrowserLogin's
// status readback saves a healthy profile and reports `could not read
// authentication status` (with rollback) when status exits non-zero.
func TestAddSubSignInReadbackOutcomes(t *testing.T) {
	t.Run("healthy sign-in saves profile", func(t *testing.T) {
		dir := t.TempDir()
		f, err := newAddSubSignInFixture(dir, "exit0", "status_ok")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), handoffForwardDeadline)
		defer cancel()
		cmd := f.childCmd(ctx, false)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("healthy sign-in failed: %v stdout=%q stderr=%q", err, out.String(), stderr.String())
		}
		if !strings.Contains(out.String(), "Added demo (Claude account: a@example.com)") {
			t.Errorf("healthy sign-in stdout = %q, want Added demo line", out.String())
		}
		conf, err := os.ReadFile(filepath.Join(f.state, "demo.conf"))
		if err != nil {
			t.Fatalf("healthy sign-in did not write demo.conf: %v", err)
		}
		if got, want := string(conf), "type=sub\nemail=a@example.com\n"; got != want {
			t.Errorf("demo.conf = %q, want %q", got, want)
		}
		if _, err := os.Stat(filepath.Join(f.state, "profiles", "demo")); err != nil {
			t.Errorf("healthy sign-in did not keep profile home: %v", err)
		}
		if stderr.Len() != 0 {
			t.Errorf("healthy sign-in wrote to stderr: %q", stderr.String())
		}
	})
	t.Run("status error without signal rolls back", func(t *testing.T) {
		dir := t.TempDir()
		f, err := newAddSubSignInFixture(dir, "exit0", "exit1")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), handoffForwardDeadline)
		defer cancel()
		cmd := f.childCmd(ctx, false)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err = cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("status error exited %v, want exit 1; stderr=%q", err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "could not read authentication status") {
			t.Errorf("status error stderr = %q, want status readback message", stderr.String())
		}
		if strings.Contains(stderr.String(), "login failed") {
			t.Errorf("status error without signal must not print 'login failed': stderr=%q", stderr.String())
		}
		for _, p := range []string{
			filepath.Join(f.state, "demo.conf"),
			filepath.Join(f.state, "profiles", "demo"),
			paths.LiveLockPath(filepath.Join(f.state, "profiles"), "demo"),
		} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("status error left %s behind (stat: %v)", p, err)
			}
		}
	})
}
