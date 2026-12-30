package cli

import (
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

// doctorOutput runs doctor for one profile and returns what it printed with its
// exit status; doctor's report is stdout, so the caller can read the rows the
// same way a person does.
func doctorOutput(t *testing.T, l *launcher, name string) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	rc := l.doctor().diagnose(name, false)
	w.Close()
	os.Stdout = old
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), rc
}

// TestDoctorProviderAsksTheLaunchRefusal is GH-787: a provider profile's launch
// refuses to start its bridge when cliproxyapi is missing or the profile has no
// usable auth directory (providerStartRefusal, the check run and hop share), yet
// doctor checked only the saved fields and ended `OK ready`. Doctor asks that
// same check, prints its words as a failing row and names them in the verdict;
// a non-provider profile does not depend on the bridge at all.
func TestDoctorProviderAsksTheLaunchRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, conf string
		bridge     bool
		auth       string // "", "dir", "symlink", "rootsymlink"
		row        string // a line the report must contain, in full
		lastStart  string // what the final verdict line must start with
		wantRC     int
	}{
		{
			name: "bridge missing", conf: "type=provider\nprovider=antigravity\n", auth: "dir",
			wantRC: 1,
		},
		{
			name: "bridge and auth missing", conf: "type=provider\nprovider=antigravity\n",
			wantRC: 1,
		},
		{
			name: "auth missing", conf: "type=provider\nprovider=antigravity\n", bridge: true,
			row:       "FAIL provider bridge: no auth directory for 'prov' — run: ccmorph login prov",
			lastStart: "FAIL not ready: no auth directory for 'prov' — run: ccmorph login prov",
			wantRC:    1,
		},
		{
			name: "auth symlink", conf: "type=provider\nprovider=antigravity\n", bridge: true,
			auth:      "symlink",
			lastStart: "FAIL not ready: auth directory for 'prov' is a symlink, refusing: ",
			wantRC:    1,
		},
		{
			name: "auth root symlink", conf: "type=provider\nprovider=antigravity\n", bridge: true,
			auth:      "rootsymlink",
			lastStart: "FAIL not ready: auth directory root is a symlink, refusing: ",
			wantRC:    1,
		},
		{
			name: "ready", conf: "type=provider\nprovider=antigravity\n", bridge: true, auth: "dir",
			row:       "OK provider bridge: cliproxyapi installed, auth directory present",
			lastStart: "OK ready: start it with ccmorph run prov",
		},
		{
			// No bridge on PATH, and the profile is not failed for it: its
			// verdict is the sign-in's own question, not the bridge's. No
			// stored sign-in here, so that question answers may-not-start,
			// which since #970 exits non-zero with its verdict's words — and
			// the verdict must stay the warning: a hard `FAIL not ready` (a
			// home blocker misread, a refused sign-in) is a different answer
			// and must not pass under the same exit code.
			name: "account profile", conf: "type=sub\nemail=a@example.test\n",
			lastStart: "WARN may not start",
			wantRC:    1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.WriteFile(filepath.Join(state, "prov.conf"), []byte(tc.conf), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			claude := "#!/bin/sh\nprintf '{\"loggedIn\": true}\\n'\n"
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(claude), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.bridge {
				if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.auth {
			case "dir":
				if err := os.MkdirAll(filepath.Join(state, "auth", "prov"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.MkdirAll(filepath.Join(state, "auth"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Join(state, "auth", "prov")); err != nil {
					t.Fatal(err)
				}
			case "rootsymlink":
				real := t.TempDir()
				if err := os.MkdirAll(filepath.Join(real, "prov"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(real, filepath.Join(state, "auth")); err != nil {
					t.Fatal(err)
				}
			}
			// The stubs' directory alone: no brew and no host cliproxyapi decides
			// the install step or the bridge verdict.
			t.Setenv("PATH", bin)
			t.Setenv("HOME", t.TempDir())
			step := adapter.ClipInstallStep()

			l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
			out, rc := doctorOutput(t, l, "prov")
			if rc != tc.wantRC {
				t.Fatalf("doctor exit status = %d, want %d:\n%s", rc, tc.wantRC, out)
			}
			last := strings.TrimSpace(out)
			if i := strings.LastIndex(last, "\n"); i >= 0 {
				last = last[i+1:]
			}
			switch tc.name {
			case "bridge missing", "bridge and auth missing":
				why := "cliproxyapi not found — install it: " + step
				tc.row = "FAIL provider bridge: " + why
				tc.lastStart = "FAIL not ready: " + why
			}
			if tc.row != "" && !strings.Contains(out, "\n"+tc.row+"\n") {
				t.Fatalf("doctor report missing row %q:\n%s", tc.row, out)
			}
			if tc.lastStart != "" && !strings.HasPrefix(last, tc.lastStart) {
				t.Fatalf("doctor verdict = %q, want it to start with %q:\n%s", last, tc.lastStart, out)
			}
			if tc.wantRC != 0 && strings.Contains(out, "OK ready") {
				t.Fatalf("doctor claimed the refused provider was ready:\n%s", out)
			}
			if tc.name == "account profile" && strings.Contains(out, "provider bridge") {
				t.Fatalf("a non-provider profile must not report a provider bridge:\n%s", out)
			}
			if tc.name == "auth missing" {
				if _, err := os.Lstat(filepath.Join(state, "auth")); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("doctor must not create %s/auth: %v", state, err)
				}
			}
		})
	}
}

// TestDoctorTranslatorVerdictUsesTheModelLaunchClassifies is GH-412: a gateway
// profile's saved model can be a spelling launch resolves or translates before
// classifying it. Doctor asked the adapter about the saved spelling, so the
// adapter row was decided for a model the launch never classifies: the listing
// declared only the mapped id as needing the translator, doctor found no
// verdict for the saved spelling, printed no adapter row, and called the
// profile ready — then the run died at adapter start. The row must be decided
// for the id launch classifies: a bare saved model, the `[1m]` spelling the map
// is keyed without, a mapped id carrying a bracket launch keeps (only the exact
// `[1m]` marker is ccmorph's own), and a tier word launch resolves through the
// profile's alias (#475). A tier word with no mapping anywhere is launch's own
// refusal, and must be a failing row, never an unresolved model's silence.
func TestDoctorTranslatorVerdictUsesTheModelLaunchClassifies(t *testing.T) {
	for _, tc := range []struct {
		name, saved, mapped, mapping, alias string
		tierMissing                         bool
		// emptyMapping writes the env mapping set but with no value, the edge
		// the three spellings of the resolution answered three ways (#517).
		emptyMapping bool
	}{
		{"saved spelling", "m-spelled", "m-mapped", `"m-spelled":"m-mapped"`, "", false, false},
		{"saved window marker", "m-spelled[1m]", "m-mapped", `"m-spelled":"m-mapped"`, "", false, false},
		{"mapped id keeps another bracket", "m-spelled", "m-mapped[fast]", `"m-spelled":"m-mapped[fast]"`, "", false, false},
		{"tier word resolved through the profile alias", "opus", "m-mapped", "", "m-mapped", false, false},
		{"tier word with no mapping", "opus", "m-other", "", "", true, false},
		{"tier word whose env mapping is set but empty", "opus", "m-other", "", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"data":[{"id":"`+tc.mapped+`","supported_endpoints":["/v1/chat/completions"]}]}`)
			}))
			t.Cleanup(srv.Close)
			state := t.TempDir()
			conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=test-key\n" +
				"model=" + tc.saved + "\n"
			if tc.mapping != "" {
				conf += "model_map={" + tc.mapping + "}\n"
			}
			if tc.alias != "" || tc.emptyMapping {
				conf += "env.ANTHROPIC_DEFAULT_OPUS_MODEL=" + tc.alias + "\n"
			}
			if err := os.WriteFile(filepath.Join(state, "gw412.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			// The gateway lists only the mapped id, and declares it as speaking
			// the chat dialect, which no native route serves: only the mapped id
			// can decide that a translator is needed.
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			t.Setenv("HOME", t.TempDir())

			l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
			out, rc := doctorOutput(t, l, "gw412")
			if tc.alias != "" {
				// The effective model is the id a launch resolves the tier word
				// to, so the reader is told what the profile really runs (#475).
				if want := "effective model: " + tc.alias + " (profile default)"; !strings.Contains(out, want) {
					t.Fatalf("doctor did not name the resolved model\nwant row: %s\ngot:\n%s", want, out)
				}
			}
			want := "OK adapter: this endpoint needs a translator; built-in translator available"
			verdict := "OK ready: start it with ccmorph run gw412"
			wantRC := 0
			if tc.tierMissing {
				want = "FAIL model: opus, saved in this profile, is a Claude model alias this gateway does not serve; pick a model this gateway serves: ccmorph set gw412 model -i"
				verdict = "FAIL not ready: pick a model this gateway serves: ccmorph set gw412 model -i"
				wantRC = 1
			}
			if !strings.Contains(out, want) {
				t.Fatalf("doctor did not report the verdict for the model launch runs\nwant row: %s\ngot:\n%s", want, out)
			}
			if !strings.HasSuffix(strings.TrimSpace(out), verdict) {
				t.Fatalf("doctor's verdict does not name the model launch runs\nwant ending: %s\ngot:\n%s", verdict, out)
			}
			if rc != wantRC {
				t.Fatalf("doctor exited %d, want %d:\n%s", rc, wantRC, out)
			}
		})
	}
}

// GH-449: the per-model effort a new session starts at is keyed by the model
// Claude Code sees, and a 1M claude model is sent under its [1m] send id.
// Doctor asked the store for the saved spelling, missed the override and
// reported the profile's default instead, where the launch — which asks by the
// send id — passes the override. A native route is sent without ccmorph's send
// id, so the launch keys that lookup by the saved spelling and the override
// must not apply there (#449).
func TestDoctorShowsTheEffortSavedForTheModelsSendID(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		native     bool
	}{
		{"gateway uses the send id", "effective effort: high (profile override for claude-sonnet-4-5[1m])", false},
		{"native route keeps the saved spelling", "effective effort: low (profile default)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := "https://api.anthropic.com"
			if !tc.native {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, `{"data":[]}`)
				}))
				t.Cleanup(srv.Close)
				base = srv.URL
			} else {
				proxy := newStubProxy(t, nil)
				t.Setenv("HTTPS_PROXY", proxy.URL)
				t.Setenv("https_proxy", "")
				t.Setenv("HTTP_PROXY", "")
				t.Setenv("http_proxy", "")
				t.Setenv("ALL_PROXY", "")
				t.Setenv("all_proxy", "")
				t.Setenv("NO_PROXY", "")
				t.Setenv("no_proxy", "")
			}
			state := t.TempDir()
			conf := "type=apikey\nbase_url=" + base + "\napi_key=test-key\n" +
				"model=claude-sonnet-4-5\n" +
				"context_window.claude-sonnet-4-5=1000000\n" +
				"effort=low\n" +
				"effort.claude-sonnet-4-5[1m]=high\n"
			if err := os.WriteFile(filepath.Join(state, "gw449.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			t.Setenv("HOME", t.TempDir())
			l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
			out, _ := doctorOutput(t, l, "gw449")
			if !strings.Contains(out, tc.want) {
				t.Fatalf("doctor did not report the effort a launch passes\nwant row: %s\ngot:\n%s", tc.want, out)
			}
		})
	}
}

// GH-556: doctor keys the effort override by the same send ID as launch.
func TestDoctorEffortRowUsesResolvedWindowIssue556(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[]}`)
	}))
	t.Cleanup(srv.Close)
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=test-key\n" +
		"model=claude-sonnet-4-5\n" +
		"context_window.claude-sonnet-4-5=1000000\n" +
		"effort=low\n" +
		"effort.claude-sonnet-4-5[1m]=high\n"
	if err := os.WriteFile(filepath.Join(state, "gw556.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	securityLog := filepath.Join(t.TempDir(), "security-calls")
	for _, exe := range []struct{ name, body string }{
		{"claude", "#!/bin/sh\nexit 0\n"},
		// A working Keychain double: if doctor ran the credential migration, it
		// would answer both calls and leave a trace here.
		{"security", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SECURITY_LOG\"\nexit 0\n"},
	} {
		if err := os.WriteFile(filepath.Join(bin, exe.name), []byte(exe.body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core := coreCopy(t)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SECURITY_LOG", securityLog)
	t.Setenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "")
	l := &launcher{dir: state, profileDirs: profiles, libexec: filepath.Dir(core)}
	out, _ := doctorOutput(t, l, "gw556")
	if want := "effective effort: high (profile override for claude-sonnet-4-5[1m])"; !strings.Contains(out, want) {
		t.Fatalf("doctor missed the resolved effort override\nwant row: %s\ngot:\n%s", want, out)
	}
	// Doctor must not move credentials or rewrite profile state.
	if confText, err := os.ReadFile(filepath.Join(state, "gw556.conf")); err != nil || !strings.Contains(string(confText), "api_key=test-key") {
		t.Fatalf("doctor rewrote the conf: %q, %v", confText, err)
	}
	if _, err := os.Stat(securityLog); !os.IsNotExist(err) {
		t.Fatalf("doctor ran the credential migration: %v", err)
	}
	if r := l.runner().modelWindow("gw556", "claude-sonnet-4-5"); r.SendID != "claude-sonnet-4-5[1m]" {
		t.Fatalf("doctor and launch disagree: %+v", r)
	}
}

// A doctor that names no profile and finds none selected still reports the
// environment a fresh install can check: an empty default is "no profile
// selected" to doctor, its own reading of the shared read — never the
// launch's refusal of an invalid active file.
// GH-1085: doctor's credential row names the storage choice. A plain value in
// the conf is INFO with its consequence — not an OK that reads as "plaintext is
// fine" — a keychain reference is the OK row, and a conf the raw read cannot
// answer for says so. The three states are pinned here so the branch cannot
// regress to a single blanket row.
func TestDoctorCredentialStorageRow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plain := "credentials: keeping the credential in the conf instead of the login keychain " +
		"leaves it unencrypted; a copy of the conf includes it (value hidden)"
	for _, tc := range []struct{ name, conf, field, kind, msg string }{
		{"plaintext in the conf", write("plain.conf", "type=apikey\napi_key={{SECRET_7qf2hknzpv4m}}\n"), "api_key", "INFO", plain},
		{"legacy keychain reference", write("ref.conf", "type=apikey\napi_key="+"keychain:"+"demo.api_key\n"), "api_key", "OK",
			"credentials: present in a keychain (value hidden)"},
		{"login keychain reference", write("login.conf", "type=apikey\napi_key="+"keychain:"+"login.fixture.demo.api_key\n"), "api_key", "OK",
			"credentials: present in the login keychain (value hidden)"},
		{"field absent", write("absent.conf", "type=apikey\n"), "api_key", "INFO",
			"credentials: cannot tell where the credential is stored (value hidden)"},
	} {
		kind, msg := credentialStorageRow(tc.conf, tc.field)
		if kind != tc.kind || msg != tc.msg {
			t.Errorf("%s: row = %s %q, want %s %q", tc.name, kind, msg, tc.kind, tc.msg)
		}
	}
	if kind, msg := credentialStorageRow(filepath.Join(dir, "missing.conf"), "api_key"); kind != "INFO" ||
		msg != "credentials: cannot tell where the credential is stored (value hidden)" {
		t.Errorf("missing conf: row = %s %q, want the cannot-tell INFO row", kind, msg)
	}
}

func TestDoctorRefusesBrokenSettingsFiles(t *testing.T) {
	for _, tc := range []struct {
		file, body, want string
		mode             os.FileMode
	}{
		{settingscompose.LayerFile, `{}`, "cannot read", 0},
		{settingscompose.BaseFile, `{`, "invalid JSON or not an object", 0o600},
		{settingscompose.GeneratedFile, `{}`, "cannot read", 0},
	} {
		t.Run(tc.file, func(t *testing.T) {
			if tc.mode == 0 && os.Geteuid() == 0 {
				t.Skip("root can read mode-000 files")
			}
			t.Setenv("HOME", t.TempDir())
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			l := testLauncher(t)
			if err := l.writeConf("demo", "type=apikey\napi_key=fixture\n"); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(l.profileDirs, "demo", tc.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.body), tc.mode); err != nil {
				t.Fatal(err)
			}
			got, rc := doctorOutput(t, l, "demo")
			if rc != 1 || !strings.Contains(got, "FAIL profile settings: "+tc.want) || !strings.Contains(got, path) || strings.Contains(got, "OK ready") {
				t.Fatalf("doctor must fail and name %s (%s), got rc=%d:\n%s", path, tc.want, rc, got)
			}
		})
	}
}

func TestDoctorRefusesUnsafeLaunchStateAudit56(t *testing.T) {
	for _, tc := range []struct{ path, kind string }{
		{"profiles/demo/settings.json", "fifo"},
		{"profiles/demo/settings.json", "garbage"},
		{"profiles/demo/config.json", "fifo"},
		{"profiles/demo/config.json", "garbage"},
		{"profiles/demo/.claude.json", "fifo"},
		{"profiles/demo/.claude.json", "garbage"},
		{".locks/demo.live", "fifo"},
		{".locks/demo.lock", "fifo"},
		{"profiles/demo/CLAUDE.md", "link"},
		{"profiles/demo/skills", "link"},
		{"sub.conf", "link"},
		{"demo.conf", "fifo"},
		{"profiles", "garbage"},
		{"run/daemon.start.lock", "fifo"},
		{"run/daemon.start.lock", "link"},
		{"run", "garbage"},
		{".locks", "link"},
		{"profiles/demo/history.jsonl", "directory"},
		{"profiles/demo/history.jsonl", "fifo"},
	} {
		t.Run(tc.path+"/"+tc.kind, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			bin := t.TempDir()
			extraWrite(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexit 0\n", 0o700)
			t.Setenv("PATH", bin)
			l := testLauncher(t)
			if tc.path != "demo.conf" {
				extraWrite(t, l.conf("demo"), "type=sub\nemail=fixture@example.invalid\n", 0o600)
			}
			path := filepath.Join(l.dir, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeDoctorBlocker(t, path, tc.kind)
			out, rc := doctorOutput(t, l, "demo")
			if rc != 1 || !strings.Contains(out, "FAIL") || !strings.Contains(out, path) || strings.Contains(out, "OK ready") {
				t.Fatalf("doctor should fail and name %s: rc=%d stdout=%q", path, rc, out)
			}
			if !paths.Lexists(path) || paths.Lexists(paths.LiveLockPath(l.profileDirs, "demo")) != (tc.path == ".locks/demo.live") {
				t.Fatal("doctor modified the profile state")
			}
			assertDoctorBlockerRemedy(t, tc.path, path, out)
			assertDoctorLaunchBlocker(t, l, tc.path, path, out)
		})
	}
}

func audit59DoctorLauncher(t *testing.T) *launcher {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	for _, command := range []string{"claude", "cliproxyapi"} {
		extraWrite(t, filepath.Join(bin, command), "#!/bin/sh\nexit 0\n", 0o700)
	}
	t.Setenv("PATH", bin)
	l := testLauncher(t)
	extraWrite(t, l.conf("demo"), "type=provider\nprovider=antigravity\n", 0o600)
	if err := os.MkdirAll(filepath.Join(l.dir, "auth", "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestDoctorRejectsInaccessibleRuntimeDirectoriesAudit59(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode permissions")
	}
	for _, relative := range []string{"run", ".locks"} {
		for _, mode := range []os.FileMode{0, 0o500} {
			t.Run(relative+"/"+mode.String(), func(t *testing.T) {
				l := audit59DoctorLauncher(t)
				dir := filepath.Join(l.dir, relative)
				if err := os.Mkdir(dir, mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				assertAudit59Doctor(t, l, 1, dir+" is not accessible", "restore read/write/execute permissions")
			})
		}
	}
}

func TestDoctorRejectsCanonicalSkillsBlockersAudit59(t *testing.T) {
	for _, kind := range []string{"garbage", "fifo", "link"} {
		t.Run(kind, func(t *testing.T) {
			l := audit59DoctorLauncher(t)
			path := filepath.Join(paths.ClaudeHome(), "skills")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeDoctorBlocker(t, path, kind)
			assertAudit59Doctor(t, l, 1, "FAIL shared store: shared 'skills' at '"+path+"'")
		})
	}
}

func TestDoctorWarnsAboutBrokenRouterAudit59(t *testing.T) {
	for _, kind := range []string{"garbage", "mode-000", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			l := audit59DoctorLauncher(t)
			path := filepath.Join(l.dir, "router.json")
			writeDoctorBlocker(t, path, kind)
			assertAudit59Doctor(t, l, 0, "WARN router: ", path, "routing is disabled until restored", "INFO profile home:")
			stderr := captureStderr(t, func() { _, _ = l.controller().resolveLaunch("demo", false, false, nil) })
			if !strings.Contains(stderr, "router disabled:") || !strings.Contains(stderr, path) {
				t.Fatalf("launch omitted the router config warning: %s", stderr)
			}
		})
	}
}

func TestDoctorWarnsAboutSettingsLockAudit59(t *testing.T) {
	for _, tc := range []struct{ place, kind, reason string }{
		{"cache", "garbage", "is not a writable directory"},
		{"lock", "directory", "cannot be opened"},
		{"lock", "fifo", "cannot be opened"},
		{"lock", "link", "cannot be opened"},
	} {
		t.Run(tc.place+"/"+tc.kind, func(t *testing.T) {
			l := audit59DoctorLauncher(t)
			path := settingscompose.LockPath(filepath.Join(l.profileDirs, "demo"))
			if tc.place == "cache" {
				path = filepath.Dir(path)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeDoctorBlocker(t, path, tc.kind)
			assertAudit59Doctor(t, l, 0, "WARN profile settings lock: "+path+" "+tc.reason, "launch cannot refresh settings.json")
		})
	}
}

func TestDoctorWriterLockWarningOnProvisionedProfileAudit59(t *testing.T) {
	l := audit59DoctorLauncher(t)
	t.Cleanup(func() { store.ReleaseLive(l.profileDirs, "demo") })
	if !store.SetupProfile(l.profileDirs, "demo", "provider", func(msg string) { t.Log(msg) }, func(msg string) { t.Error(msg) }) {
		t.Fatal("could not provision profile")
	}
	path := paths.WriterLockPath(l.dir, "demo")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeDoctorBlocker(t, path, "fifo")
	assertAudit59Doctor(t, l, 0, "WARN profile lock:", "affects set/rm/setup; remove what blocks "+path)
}

func assertAudit59Doctor(t *testing.T, l *launcher, wantRC int, want ...string) {
	t.Helper()
	out, rc := doctorOutput(t, l, "demo")
	if rc != wantRC || strings.Contains(out, "OK ready:") != (wantRC == 0) {
		t.Fatalf("doctor rc=%d (want %d):\n%s", rc, wantRC, out)
	}
	for _, row := range want {
		if !strings.Contains(out, row) {
			t.Errorf("doctor omitted %q:\n%s", row, out)
		}
	}
}

func writeDoctorBlocker(t *testing.T, path, kind string) {
	t.Helper()
	var err error
	switch kind {
	case "fifo":
		err = syscall.Mkfifo(path, 0o600)
	case "garbage":
		err = os.WriteFile(path, []byte("{"), 0o600)
	case "directory":
		err = os.Mkdir(path, 0o700)
	case "mode-000":
		if os.Geteuid() == 0 {
			t.Skip("root can read mode-000 files")
		}
		err = os.WriteFile(path, []byte(`{"enabled":true}`), 0)
	case "link", "symlink":
		err = os.Symlink(filepath.Join(t.TempDir(), "missing"), path)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func assertDoctorBlockerRemedy(t *testing.T, relative, path, out string) {
	t.Helper()
	switch relative {
	case "run", ".locks":
		if !strings.Contains(out, "remove it so ccmorph can create") {
			t.Fatalf("doctor omitted the directory remedy: %s", out)
		}
	case "profiles/demo/history.jsonl":
		want := "shared 'history.jsonl' collision at '" + path + "'; nothing moved — reconcile through its owning tool"
		if !strings.Contains(out, want) {
			t.Fatalf("doctor omitted the history collision: %s", out)
		}
	}
	if relative == "profiles" && !strings.Contains(out, "remove "+path+" so the first launch can create the profile home: ccmorph run demo") {
		t.Fatalf("doctor omitted the profile home remedy: %s", out)
	}
}

func assertDoctorLaunchBlocker(t *testing.T, l *launcher, relative, path, out string) {
	t.Helper()
	if relative == "demo.conf" {
		_, stderr, rc := capturePrepareOutput(t, func() int { return l.dispatch([]string{"run", "demo"}) })
		want := path + " is not a regular file"
		if rc != 1 || !strings.Contains(stderr, want) || !strings.Contains(out, want) {
			t.Fatalf("run and doctor must identify the invalid config: rc=%d stderr=%q doctor=%q", rc, stderr, out)
		}
	}
	if relative == "sub.conf" {
		verb := "run"
		_, stderr, rc := capturePrepareOutput(t, func() int { return l.dispatch([]string{verb, "demo"}) })
		if rc != 1 || !strings.Contains(stderr, path) || !strings.Contains(stderr, "replace it with a regular file") {
			t.Fatalf("%s should name the rejected symlink and remedy: rc=%d stderr=%q", verb, rc, stderr)
		}
	}
}

func TestListWarnsAboutBrokenProfileSettings(t *testing.T) {
	for _, tc := range []struct {
		name, body, warning string
		mode                os.FileMode
	}{
		{"absent", "", "", 0},
		{"healthy", `{}`, "", 0o600},
		{"malformed", `{`, "invalid JSON or not an object", 0o600},
		{"unreadable", `{}`, "cannot read", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root can read mode-000 files")
			}
			t.Setenv("HOME", t.TempDir())
			l := testLauncher(t)
			if err := l.writeConf("demo", "type=apikey\napi_key=fixture\n"); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(l.profileDirs, "demo", settingscompose.LayerFile)
			if tc.body != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.body), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			out, stderr, rc := capturePrepareOutput(t, func() int { return l.verbs().list(nil) })
			if rc != 0 || !strings.Contains(out, "demo") {
				t.Fatalf("list lost the profile: rc=%d, stdout=%q, stderr=%q", rc, out, stderr)
			}
			if tc.warning == "" && stderr != "" || tc.warning != "" &&
				(!strings.Contains(stderr, tc.warning) || !strings.Contains(stderr, path)) {
				t.Fatalf("want warning %q for %s, got %q", tc.warning, path, stderr)
			}
		})
	}
}

func TestDoctorReportsTheEnvironmentWhenTheDefaultIsEmpty(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "active"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("HOME", t.TempDir())
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles"), libDir: filepath.Join(t.TempDir(), "lib")}
	out, rc := doctorOutput(t, l, "")
	if rc != 0 {
		t.Fatalf("an empty default with no profiles must report the environment, rc=%d:\n%s", rc, out)
	}
	if !strings.Contains(out, "claude executable") {
		t.Fatalf("the environment report must still check claude:\n%s", out)
	}
	if strings.Contains(out, "invalid active profile") {
		t.Fatalf("an empty default is no profile selected, never a refusal:\n%s", out)
	}
}

// Doctor must leave the active file untouched.
func TestDoctorLeavesTheActiveFilesModeAlone(t *testing.T) {
	state := t.TempDir()
	active := filepath.Join(state, "active")
	if err := os.WriteFile(active, []byte("ghost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// WriteFile filters its mode through the process umask, so a 077 host
	// would create this 0600 and the assertion below could never pass. Chmod
	// pins the mode the fixture means to start from, whatever the host's umask.
	if err := os.Chmod(active, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
	out, rc := doctorOutput(t, l, "")
	if rc == 0 || !strings.Contains(out, "ghost") {
		t.Fatalf("a default naming no profile must keep its missing-profile diagnostic:\n%s", out)
	}
	fi, err := os.Lstat(active)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("doctor must leave the active file's mode alone, got %v", fi.Mode().Perm())
	}
}

// An invalid default is refused as written by doctor's own badName: the case
// twin rescue never reads the Kelvin sign (U+212A) as the profile k.
func TestDoctorRefusesAnInvalidDefaultBeforeAnyCaseRescue(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "k.conf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("\u212A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
	out, rc := doctorOutput(t, l, "")
	if rc != 1 || out != "" {
		t.Fatalf("an invalid default must be refused before any check row, rc=%d:\n%s", rc, out)
	}
}

// GH-2209: a supervised daemon that was never restarted after an upgrade kept
// serving sessions on old code unnoticed. Doctor compares the daemon's binary
// identity against this command's and the file on disk, and warns — the daemon
// still runs, so the row must not turn the verdict.
func TestDoctorWarnsWhenDaemonBinaryIsStale(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "prov.conf"), []byte("type=provider\nprovider=antigravity\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	l := &launcher{dir: state, profileDirs: profiles, version: Version}

	base, baseRC := doctorOutput(t, l, "prov")
	if strings.Contains(base, "daemon:") {
		t.Fatalf("doctor must not mention a daemon that is not running:\n%s", base)
	}

	// A daemon on the current identity passes clean.
	withProbeDaemon(t, daemonclient.DaemonHealth{
		PID: 4242, Version: Version, Binary: bridge.CurrentCoreIdentity(Version),
	}, nil)
	cur, curRC := doctorOutput(t, l, "prov")
	if strings.Contains(cur, "daemon:") {
		t.Fatalf("an up-to-date daemon must pass doctor clean:\n%s", cur)
	}
	if curRC != baseRC {
		t.Fatalf("an up-to-date daemon changed the verdict: rc=%d vs %d", curRC, baseRC)
	}

	// The daemon's own flag: its binary was replaced on disk.
	withProbeDaemon(t, daemonclient.DaemonHealth{
		PID: 4242, Version: Version, Binary: bridge.CurrentCoreIdentity(Version), Outdated: true,
	}, nil)
	stale, staleRC := doctorOutput(t, l, "prov")
	if !strings.Contains(stale, "WARN daemon:") {
		t.Fatalf("a stale daemon must warn:\n%s", stale)
	}
	if strings.Contains(stale, "FAIL daemon:") {
		t.Fatalf("a stale daemon is a warning, not an error:\n%s", stale)
	}
	if staleRC != baseRC {
		t.Fatalf("a stale-daemon warning must not change the exit status: rc=%d vs %d", staleRC, baseRC)
	}

	// A daemon whose identity is strictly older than this command warns too.
	withProbeDaemon(t, daemonclient.DaemonHealth{
		PID: 4242, Version: Version, Binary: staleIdentity(t, bridge.CurrentCoreIdentity(Version)),
	}, nil)
	stale, staleRC = doctorOutput(t, l, "prov")
	if !strings.Contains(stale, "WARN daemon:") {
		t.Fatalf("a daemon older than this command must warn:\n%s", stale)
	}
	if strings.Contains(stale, "FAIL daemon:") || staleRC != baseRC {
		t.Fatalf("staleness must stay a warning: rc=%d vs %d\n%s", staleRC, baseRC, stale)
	}
}

// GH-2209 refusal: `ccmorph serve` starts the single daemon without needing
// any profile, so the reports doctor gives when no profile resolves — the
// environment report of a fresh install and the no-default refusal — must
// carry the daemon row too. The staleness check may not live only in the
// profile-specific report.
func TestDoctorReportsDaemonStalenessWithoutAnyProfile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	env := &launcher{dir: t.TempDir(), profileDirs: t.TempDir(), version: Version}

	withProbeDaemon(t, daemonclient.DaemonHealth{}, errors.New("connect: no such file or directory"))
	base, baseRC := doctorOutput(t, env, "")
	if strings.Contains(base, "daemon:") {
		t.Fatalf("doctor must not mention a daemon that is not running:\n%s", base)
	}

	withProbeDaemon(t, daemonclient.DaemonHealth{
		PID: 4242, Version: Version, Binary: bridge.CurrentCoreIdentity(Version), Outdated: true,
	}, nil)
	warn, warnRC := doctorOutput(t, env, "")
	if !strings.Contains(warn, "WARN daemon:") {
		t.Fatalf("a stale daemon must warn from the environment report:\n%s", warn)
	}
	if strings.Contains(warn, "FAIL daemon:") {
		t.Fatalf("a stale daemon is a warning, not an error:\n%s", warn)
	}
	if warnRC != baseRC {
		t.Fatalf("the daemon row must not weigh on the environment verdict: rc=%d vs %d", warnRC, baseRC)
	}

	// Profiles configured but no default selected: the refusal still has the
	// daemon to answer for.
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "prov.conf"), []byte("type=provider\nprovider=antigravity\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: t.TempDir(), version: Version}
	out, rc := doctorOutput(t, l, "")
	if !strings.Contains(out, "FAIL profile: no profile selected") {
		t.Fatalf("with no default the report is the no-selection refusal:\n%s", out)
	}
	if !strings.Contains(out, "WARN daemon:") {
		t.Fatalf("the no-selection refusal must still warn about a stale daemon:\n%s", out)
	}
	if rc != 1 {
		t.Fatalf("the refusal's verdict must stay its own (1), got %d", rc)
	}
}

func TestDoctorAndRunRejectAnUnreadableDefaultAudit57(t *testing.T) {
	for _, tc := range []struct{ kind, reason string }{
		{"mode-000", "permission denied"},
		{"fifo", "not a regular file"},
		{"directory", "not a regular file"},
		{"symlink", "symlinked configuration"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			l := testLauncher(t)
			active := filepath.Join(l.dir, "active")
			writeDoctorBlocker(t, active, tc.kind)
			out, doctorRC := doctorOutput(t, l, "")
			_, stderr, runRC := capturePrepareOutput(t, func() int { return l.dispatch([]string{"run"}) })
			for _, msg := range []string{out, stderr} {
				if !strings.Contains(msg, active) || !strings.Contains(strings.ToLower(msg), tc.reason) {
					t.Fatalf("expected %q for %s, got %s", tc.reason, active, msg)
				}
			}
			if doctorRC != 1 || runRC != 1 {
				t.Fatalf("unusable default must fail: doctor=%d run=%d", doctorRC, runRC)
			}
			extraWrite(t, l.conf("other"), "type=sub\n", 0o600)
			listing, stderr, rc := capturePrepareOutput(t, func() int { return l.verbs().list(nil) })
			if rc != 0 || !strings.Contains(listing, "default is unreadable ("+active+")") || strings.Contains(listing, "no default set") {
				t.Fatalf("list must name the unreadable default: rc=%d stdout=%q stderr=%q", rc, listing, stderr)
			}
			if tc.kind == "symlink" {
				assertNamedLaunchBypassesActive(t, l, active)
			}
		})
	}
}

func assertNamedLaunchBypassesActive(t *testing.T, l *launcher, active string) {
	t.Helper()
	out, _ := doctorOutput(t, l, "demo")
	_, stderr, _ := capturePrepareOutput(t, func() int { return l.dispatch([]string{"run", "demo"}) })
	for _, msg := range []string{out, stderr} {
		if strings.Contains(msg, active) || !strings.Contains(msg, "no profile 'demo'") {
			t.Fatalf("an explicit name must bypass active and reach profile validation: %s", msg)
		}
	}
}

func TestDoctorDaemonSocketAudit57(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		blocked bool
	}{{"regular", true}, {"symlink", true}, {"socket", false}} {
		t.Run(tc.kind, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, l.conf("other"), "type=sub\n", 0o600)
			path := daemonclient.DaemonSocketPath(l.dir)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(path) })
			switch tc.kind {
			case "regular":
				extraWrite(t, path, "not a socket", 0o600)
			case "symlink":
				if err := os.Symlink(filepath.Join(l.dir, "missing"), path); err != nil {
					t.Fatal(err)
				}
			case "socket":
				ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				if err != nil {
					t.Fatal(err)
				}
				ln.SetUnlinkOnClose(false)
				if err := ln.Close(); err != nil {
					t.Fatal(err)
				}
			}
			out, rc := doctorOutput(t, l, "demo")
			if got := strings.Contains(out, "FAIL daemon socket: "+path); got != tc.blocked || rc != 1 || !paths.Lexists(path) {
				t.Fatalf("doctor socket check (rc=%d, blocked=%t): %s", rc, tc.blocked, out)
			}
		})
	}
}

func TestStoredClaudeOAuthExpiryDoesNotDiscardSignInAudit57(t *testing.T) {
	for _, tc := range []struct {
		expiry string
		want   int64
	}{{`"e"`, 0}, {`42`, 42}, {`"42"`, 42}, {`null`, 0}, {`{}`, 0}} {
		t.Run(tc.expiry, func(t *testing.T) {
			dir := t.TempDir()
			extraWrite(t, filepath.Join(dir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"fixture","expiresAt":`+tc.expiry+`}}`, 0o600)
			creds, err := util.ReadClaudeOAuth(dir, func(string, string) ([]byte, error) { return nil, os.ErrNotExist }, true)
			if err != nil || creds.AccessToken != "fixture" || creds.ExpiresAt != tc.want {
				t.Fatalf("expiry %s discarded or changed the sign-in: %+v, %v", tc.expiry, creds, err)
			}
		})
	}
}
