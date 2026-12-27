package rc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

func TestProfileProjectionAndSecretNonExposure(t *testing.T) {
	stateDir := t.TempDir()
	const apiSecret = "sk-API-SECRET-DO-NOT-LEAK"
	const tokenSecret = "tok-TOKEN-SECRET-DO-NOT-LEAK"

	writeProfile := func(name, body string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(stateDir, name+".conf")
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	writeProfile("sub", "type=sub\nemail=dev@example.com\nmodel=claude-sonnet\n", 0o600)
	writeProfile("api", "type=apikey\napi_key="+apiSecret+"\nbase_url=https://example.invalid\nmodel=claude-api\n", 0o600)
	writeProfile("tok", "type=token\ntoken="+tokenSecret+"\nmodel=claude-tok\n", 0o600)

	// The typed projection has no credential fields at all.
	var fieldNames []string
	profileType := reflect.TypeOf(Profile{})
	for i := 0; i < profileType.NumField(); i++ {
		fieldNames = append(fieldNames, profileType.Field(i).Name)
	}
	wantFields := []string{"Type", "Model", "Provider", "BridgeCoreStamped"}
	if !slices.Equal(fieldNames, wantFields) {
		t.Fatalf("Profile fields = %q, want %q", fieldNames, wantFields)
	}

	for _, tc := range []struct {
		name   string
		conf   string
		want   Profile
		secret string
	}{
		{"sub", "sub", Profile{Type: "sub", Model: "claude-sonnet"}, apiSecret},
		{"api", "api", Profile{Type: "apikey", Model: "claude-api"}, apiSecret},
		{"tok", "tok", Profile{Type: "token", Model: "claude-tok"}, tokenSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadProfile(stateDir, tc.conf)
			if err != nil {
				t.Fatalf("ReadProfile(%q): %v", tc.conf, err)
			}
			if got != tc.want {
				t.Fatalf("ReadProfile(%q) = %+v, want %+v", tc.conf, got, tc.want)
			}
			if rendered := fmt.Sprintf("%+v", got); strings.Contains(rendered, tc.secret) ||
				strings.Contains(rendered, apiSecret) || strings.Contains(rendered, tokenSecret) {
				t.Fatalf("projection leaked a credential: %s", rendered)
			}
			if refusal := ProviderStartRefusal(stateDir, tc.conf); refusal != "" {
				t.Fatalf("non-provider %q produced bridge refusal %q", tc.conf, refusal)
			}
		})
	}

	t.Run("damaged profile is nonfatal and untouched", func(t *testing.T) {
		const secret = "sk-DAMAGED-SECRET-DO-NOT-LEAK"
		path := writeProfile("damaged", "type=apikey\napi_key="+secret+"\napi_key=second\n", 0o640)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		beforeInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		got, err := ReadProfile(stateDir, "damaged")
		if err == nil {
			t.Fatal("ReadProfile(damaged) = nil error")
		}
		if got != (Profile{}) {
			t.Fatalf("damaged projection = %+v, want zero Profile", got)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("ReadProfile error leaked secret: %v", err)
		}
		if !strings.Contains(err.Error(), "damaged") {
			t.Fatalf("ReadProfile error does not name damaged profile: %v", err)
		}

		var reports []string
		if got := LookupProfile(stateDir, "damaged", func(line string) { reports = append(reports, line) }); got != (Profile{}) {
			t.Fatalf("LookupProfile damaged = %+v, want zero", got)
		}
		if len(reports) != 1 {
			t.Fatalf("reports = %q, want one line", reports)
		}
		if reports[0] != "ccmorph-rc: "+err.Error() {
			t.Fatalf("report = %q, want %q", reports[0], "ccmorph-rc: "+err.Error())
		}
		if strings.Contains(reports[0], secret) {
			t.Fatalf("report leaked secret: %q", reports[0])
		}
		if got := LookupProfile(stateDir, "damaged", nil); got != (Profile{}) {
			t.Fatalf("LookupProfile with nil report = %+v, want zero", got)
		}
		if refusal := ProviderStartRefusal(stateDir, "damaged"); refusal != "" {
			t.Fatalf("damaged provider refusal = %q, want empty", refusal)
		}

		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		afterInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) || afterInfo.Mode() != beforeInfo.Mode() {
			t.Fatalf("damaged conf changed: mode %v -> %v", beforeInfo.Mode(), afterInfo.Mode())
		}
	})

	t.Run("missing profile is empty and nonfatal", func(t *testing.T) {
		got, err := ReadProfile(stateDir, "missing")
		if err == nil {
			t.Fatal("ReadProfile(missing) = nil error")
		}
		if got != (Profile{}) {
			t.Fatalf("missing projection = %+v, want zero", got)
		}

		var reports []string
		if got := LookupProfile(stateDir, "missing", func(line string) { reports = append(reports, line) }); got != (Profile{}) {
			t.Fatalf("LookupProfile missing = %+v, want zero", got)
		}
		if len(reports) != 1 || reports[0] != "ccmorph-rc: "+err.Error() {
			t.Fatalf("missing reports = %q, want [%q]", reports, "ccmorph-rc: "+err.Error())
		}
		if got := LookupProfile(stateDir, "missing", nil); got != (Profile{}) {
			t.Fatalf("LookupProfile missing nil report = %+v, want zero", got)
		}
		if refusal := ProviderStartRefusal(stateDir, "missing"); refusal != "" {
			t.Fatalf("missing profile refusal = %q, want empty", refusal)
		}
	})

	t.Run("invalid secret-bearing conf does not leak in error", func(t *testing.T) {
		const secret = "sk-INVALID-SECRET-DO-NOT-LEAK"
		writeProfile("badkey", "type=sub\nemail=x@example.com\napi_key="+secret+"\n", 0o600)
		_, err := ReadProfile(stateDir, "badkey")
		if err == nil {
			t.Fatal("ReadProfile(badkey) = nil error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("invalid-key error leaked secret: %v", err)
		}
		var report string
		LookupProfile(stateDir, "badkey", func(line string) { report = line })
		if !strings.HasPrefix(report, "ccmorph-rc: ") || strings.Contains(report, secret) {
			t.Fatalf("invalid-key report = %q", report)
		}
	})

	t.Run("reader refusals that quote conf text never reach the caller", func(t *testing.T) {
		// Each conf makes profile.Read interpolate conf text into its refusal:
		// an api_key/token keychain reference that is not in the keychain, an
		// unknown key and an invalid effort value.
		const leak = "LEAKME-conf-text"
		cases := map[string]string{
			"kcapi":   "type=apikey\nbase_url=https://gw.example/v1\napi_key=keychain:ccmorph/" + leak + "\n",
			"kctoken": "type=token\ntoken=keychain:ccmorph/" + leak + "\n",
			"unkkey":  "type=apikey\nbase_url=https://gw.example/v1\napi_key=sk-x\n" + leak + "=1\n",
			"effort":  "type=apikey\nbase_url=https://gw.example/v1\napi_key=sk-x\neffort=" + leak + "\n",
		}
		for name, conf := range cases {
			writeProfile(name, conf, 0o600)
			_, err := ReadProfile(stateDir, name)
			var pe *ProfileError
			if !errors.As(err, &pe) || pe.Name != name {
				t.Fatalf("ReadProfile(%s) error = %#v, want *ProfileError naming it", name, err)
			}
			var report string
			LookupProfile(stateDir, name, func(line string) { report = line })
			for _, text := range []string{err.Error(), report, fmt.Sprintf("%v %+v %#v", err, err, err)} {
				if strings.Contains(text, leak) {
					t.Fatalf("%s: refusal carried conf text: %q", name, text)
				}
			}
			if !strings.HasPrefix(report, "ccmorph-rc: profile '"+name+"'") {
				t.Fatalf("%s: report = %q", name, report)
			}
		}
	})
}

func TestProfileBridgeStampAndProviderRefusal(t *testing.T) {
	stateDir := t.TempDir()
	drivers := filepath.Join(stateDir, "drivers")
	if err := os.MkdirAll(drivers, 0o755); err != nil {
		t.Fatal(err)
	}
	writeDriver := func(provider, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(drivers, provider+".json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write driver %s: %v", provider, err)
		}
	}
	writeProfile := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stateDir, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatalf("write profile %s: %v", name, err)
		}
	}

	writeDriver("stampdemo", `{"schema_version":1,"provider":"stampdemo","name":"Stamp Demo","binary":"missing-stamp-driver","version_stamped":true,"start_args":["serve","--tmp={{tmp}}"]}`)
	writeDriver("plaindemo", `{"schema_version":1,"provider":"plaindemo","name":"Plain Demo","binary":"missing-plain-driver","start_args":["serve","--tmp={{tmp}}"]}`)
	writeProfile("prov", "type=provider\nprovider=stampdemo\nmodel=claude-stamp\n")
	writeProfile("plain", "type=provider\nprovider=plaindemo\nmodel=claude-plain\n")
	writeProfile("acct", "type=sub\nemail=x@example.com\n")

	t.Setenv("PATH", t.TempDir())

	got, err := ReadProfile(stateDir, "prov")
	if err != nil {
		t.Fatalf("ReadProfile(prov): %v", err)
	}
	want := Profile{Type: "provider", Model: "claude-stamp", Provider: "stampdemo", BridgeCoreStamped: true}
	if got != want {
		t.Fatalf("ReadProfile(prov) = %+v, want %+v", got, want)
	}

	got, err = ReadProfile(stateDir, "plain")
	if err != nil {
		t.Fatalf("ReadProfile(plain): %v", err)
	}
	want = Profile{Type: "provider", Model: "claude-plain", Provider: "plaindemo"}
	if got != want {
		t.Fatalf("ReadProfile(plain) = %+v, want %+v", got, want)
	}

	got, err = ReadProfile(stateDir, "acct")
	if err != nil {
		t.Fatalf("ReadProfile(acct): %v", err)
	}
	want = Profile{Type: "sub"}
	if got != want {
		t.Fatalf("ReadProfile(acct) = %+v, want %+v", got, want)
	}

	// ProviderStartRefusal applies rc-bridge-refusal's qualification and
	// delegates the words to util.BridgeRefusal.
	for _, name := range []string{"prov", "plain"} {
		got := ProviderStartRefusal(stateDir, name)
		want := util.BridgeRefusal(stateDir, name)
		if got != want {
			t.Fatalf("ProviderStartRefusal(%q) = %q, util.BridgeRefusal = %q", name, got, want)
		}
		if got == "" {
			t.Fatalf("ProviderStartRefusal(%q) = empty, want missing-binary refusal", name)
		}
	}
	if got, want := ProviderStartRefusal(stateDir, "prov"), "missing-stamp-driver not found — install Stamp Demo"; got != want {
		t.Fatalf("ProviderStartRefusal(prov) = %q, want %q", got, want)
	}
	if got := ProviderStartRefusal(stateDir, "acct"); got != "" {
		t.Fatalf("ProviderStartRefusal(non-provider) = %q, want empty", got)
	}
	if got := ProviderStartRefusal(stateDir, "missing"); got != "" {
		t.Fatalf("ProviderStartRefusal(missing) = %q, want empty", got)
	}

	t.Run("auth directory refusal matches util.BridgeRefusal", func(t *testing.T) {
		writeDriver("authdemo", `{"schema_version":1,"provider":"authdemo","name":"Auth Demo","binary":"authdriver","uses_auth_dir":true,"version_stamped":true,"start_args":["serve","--tmp={{tmp}}"]}`)
		bin := t.TempDir()
		writeTestFile(t, filepath.Join(bin, "authdriver"), "#!/bin/sh\nexit 0\n")
		t.Setenv("PATH", bin)
		writeProfile("auth", "type=provider\nprovider=authdemo\n")

		got, err := ReadProfile(stateDir, "auth")
		if err != nil {
			t.Fatalf("ReadProfile(auth): %v", err)
		}
		want := Profile{Type: "provider", Provider: "authdemo", BridgeCoreStamped: true}
		if got != want {
			t.Fatalf("ReadProfile(auth) = %+v, want %+v", got, want)
		}
		wantRefusal := "no auth directory for 'auth' — run: ccmorph login auth"
		if got := ProviderStartRefusal(stateDir, "auth"); got != wantRefusal {
			t.Fatalf("refusal = %q, want %q", got, wantRefusal)
		}
		if got := util.BridgeRefusal(stateDir, "auth"); got != wantRefusal {
			t.Fatalf("util.BridgeRefusal = %q, want %q", got, wantRefusal)
		}
		if err := os.MkdirAll(filepath.Join(stateDir, "auth", "auth"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := ProviderStartRefusal(stateDir, "auth"); got != "" {
			t.Fatalf("after auth dir refusal = %q, want empty", got)
		}
	})
}
