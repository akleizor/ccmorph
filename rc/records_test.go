package rc

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func assertSameJSON(t *testing.T, got, want []byte, label string) {
	t.Helper()
	var gotVal, wantVal any
	if err := json.Unmarshal(got, &gotVal); err != nil {
		t.Fatalf("%s: got invalid JSON %q: %v", label, got, err)
	}
	if err := json.Unmarshal(want, &wantVal); err != nil {
		t.Fatalf("%s: want invalid JSON %q: %v", label, want, err)
	}
	if !reflect.DeepEqual(gotVal, wantVal) {
		t.Errorf("%s JSON shape changed:\n got  %s\n want %s", label, got, want)
	}
}

func checkFixtureRoundTrip[T any](t *testing.T, name string, decode func([]byte) (T, error), encode func(T) ([]byte, error)) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	rec, err := decode(raw)
	if err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	out, err := encode(rec)
	if err != nil {
		t.Fatalf("encode fixture %s: %v", name, err)
	}
	assertSameJSON(t, out, raw, name)
	again, err := decode(out)
	if err != nil {
		t.Fatalf("re-decode fixture %s: %v", name, err)
	}
	if !reflect.DeepEqual(again, rec) {
		t.Errorf("fixture %s changed after Go encode:\n got  %#v\n want %#v", name, again, rec)
	}
	out2, err := encode(again)
	if err != nil {
		t.Fatalf("re-encode fixture %s: %v", name, err)
	}
	assertSameJSON(t, out2, out, name+" second")
}

func TestRecordPythonFixturesRoundTrip(t *testing.T) {
	for _, name := range []string{"edge_python.json", "edge_absent_route.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeEdgeRecord, EncodeEdgeRecord)
		})
	}
	for _, name := range []string{"sidecar_python.json", "sidecar_null_pid.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeSidecarRecord, EncodeSidecarRecord)
		})
	}
	for _, name := range []string{"up_python.json", "up_null_tiers.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeUpRecord, EncodeUpRecord)
		})
	}
	for _, name := range []string{"held_python.json", "held_null_start.json", "held_absent_profiles.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeHeldRecord, EncodeHeldRecord)
		})
	}
	for _, name := range []string{"hosted_python.json", "hosted_legacy_absent_supervisor.json", "hosted_null_start.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeHostedRecord, EncodeHostedRecord)
		})
	}
	for _, name := range []string{"switch_python.json", "switch_empty_fields.json"} {
		name := name
		t.Run(name, func(t *testing.T) {
			checkFixtureRoundTrip(t, name, DecodeHandoffRecord, EncodeHandoffRecord)
		})
	}
}

func checkRecordJSON[T any](t *testing.T, raw string, decode func([]byte) (T, error), encode func(T) ([]byte, error)) T {
	t.Helper()
	rec, err := decode([]byte(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	out, err := encode(rec)
	if err != nil {
		t.Fatalf("encode after decode of %s: %v", raw, err)
	}
	assertSameJSON(t, out, []byte(raw), raw)
	again, err := decode(out)
	if err != nil {
		t.Fatalf("decode encoded %s: %v", out, err)
	}
	if !reflect.DeepEqual(again, rec) {
		t.Errorf("decode of encoded %s changed record:\n got  %#v\n want %#v", out, again, rec)
	}
	return rec
}

func TestRecordAbsentNullEmptySemantics(t *testing.T) {
	t.Run("optional helpers preserve presence", func(t *testing.T) {
		absent := Optional[string]{}
		if !absent.IsZero() || absent.IsNull() {
			t.Errorf("absent optional IsZero=%v IsNull=%v, want true false", absent.IsZero(), absent.IsNull())
		}
		if _, ok := absent.Get(); ok {
			t.Error("absent optional Get returned ok")
		}
		present := Some("")
		if present.IsZero() || present.IsNull() {
			t.Errorf("empty present optional IsZero=%v IsNull=%v, want false false", present.IsZero(), present.IsNull())
		}
		if v, ok := present.Get(); !ok || v != "" {
			t.Errorf("empty present optional Get = %q, %v; want empty, true", v, ok)
		}
		if b, err := present.MarshalJSON(); err != nil || string(b) != `""` {
			t.Errorf("empty present MarshalJSON = %q, %v; want %q", b, err, `""`)
		}
		null := Null[string]()
		if null.IsZero() || !null.IsNull() {
			t.Errorf("null optional IsZero=%v IsNull=%v, want false true", null.IsZero(), null.IsNull())
		}
		if _, ok := null.Get(); ok {
			t.Error("null optional Get returned ok")
		}
		var back Optional[int]
		if err := back.UnmarshalJSON([]byte(" null ")); err != nil {
			t.Fatalf("UnmarshalJSON null: %v", err)
		}
		if !back.Set || !back.Null {
			t.Errorf("UnmarshalJSON null = %+v, want set and null", back)
		}
		if err := back.UnmarshalJSON([]byte("0")); err != nil {
			t.Fatalf("UnmarshalJSON zero: %v", err)
		}
		if v, ok := back.Get(); !ok || v != 0 {
			t.Errorf("UnmarshalJSON zero Get = %d, %v; want 0, true", v, ok)
		}
	})

	t.Run("edge route", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeEdgeRecord, EncodeEdgeRecord)
		if r.Route.Set || r.Route.IsNull() || !r.Route.IsZero() {
			t.Errorf("absent route = %+v", r.Route)
		}
		r = checkRecordJSON(t, `{"route":null}`, DecodeEdgeRecord, EncodeEdgeRecord)
		if !r.Route.Set || !r.Route.IsNull() || r.Route.IsZero() {
			t.Errorf("null route = %+v", r.Route)
		}
		if _, ok := r.Route.Get(); ok {
			t.Error("null route Get returned ok")
		}
		r = checkRecordJSON(t, `{"route":""}`, DecodeEdgeRecord, EncodeEdgeRecord)
		if !r.Route.Set || r.Route.IsNull() || r.Route.IsZero() {
			t.Errorf("empty route = %+v", r.Route)
		}
		if v, ok := r.Route.Get(); !ok || v != "" {
			t.Errorf("empty route Get = %q, %v; want empty, true", v, ok)
		}
	})

	t.Run("sidecar pid", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeSidecarRecord, EncodeSidecarRecord)
		if r.PID.Set {
			t.Errorf("absent pid = %+v", r.PID)
		}
		r = checkRecordJSON(t, `{"pid":null}`, DecodeSidecarRecord, EncodeSidecarRecord)
		if !r.PID.IsNull() {
			t.Errorf("null pid = %+v", r.PID)
		}
		r = checkRecordJSON(t, `{"pid":0}`, DecodeSidecarRecord, EncodeSidecarRecord)
		if v, ok := r.PID.Get(); !ok || v != 0 {
			t.Errorf("zero pid Get = %d, %v; want 0, true", v, ok)
		}
	})

	t.Run("up tiers", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeUpRecord, EncodeUpRecord)
		if r.Tiers.Set {
			t.Errorf("absent tiers = %+v", r.Tiers)
		}
		r = checkRecordJSON(t, `{"tiers":null}`, DecodeUpRecord, EncodeUpRecord)
		if !r.Tiers.IsNull() {
			t.Errorf("null tiers = %+v", r.Tiers)
		}
		r = checkRecordJSON(t, `{"tiers":{}}`, DecodeUpRecord, EncodeUpRecord)
		got, ok := r.Tiers.Get()
		if !ok || got == nil || len(got) != 0 {
			t.Errorf("empty tiers Get = %#v, %v; want non-nil empty map, true", got, ok)
		}
		r = checkRecordJSON(t, `{"core":null}`, DecodeUpRecord, EncodeUpRecord)
		if !r.Core.IsNull() {
			t.Errorf("null core = %+v", r.Core)
		}
		r = checkRecordJSON(t, `{"core":""}`, DecodeUpRecord, EncodeUpRecord)
		if v, ok := r.Core.Get(); !ok || v != "" {
			t.Errorf("empty core Get = %q, %v; want empty, true", v, ok)
		}
	})

	t.Run("hosted routes and supervisor", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeHostedRecord, EncodeHostedRecord)
		if r.Routes.Set || r.Supervisor.Set {
			t.Errorf("absent hosted fields = %+v", r)
		}
		r = checkRecordJSON(t, `{"routes":null,"supervisor":null}`, DecodeHostedRecord, EncodeHostedRecord)
		if !r.Routes.IsNull() || !r.Supervisor.IsNull() {
			t.Errorf("null hosted fields = %+v", r)
		}
		r = checkRecordJSON(t, `{"routes":[],"overrides":{}}`, DecodeHostedRecord, EncodeHostedRecord)
		routes, ok := r.Routes.Get()
		if !ok || routes == nil || len(routes) != 0 {
			t.Errorf("empty routes Get = %#v, %v; want non-nil empty slice, true", routes, ok)
		}
		overrides, ok := r.Overrides.Get()
		if !ok || overrides == nil || len(overrides) != 0 {
			t.Errorf("empty overrides Get = %#v, %v; want non-nil empty map, true", overrides, ok)
		}
		r = checkRecordJSON(t, `{"supervisor":{}}`, DecodeHostedRecord, EncodeHostedRecord)
		sup, ok := r.Supervisor.Get()
		if !ok || sup.PID.Set || sup.Started.Set {
			t.Errorf("empty supervisor = %+v, %v", sup, ok)
		}
		r = checkRecordJSON(t, `{"supervisor":{"pid":0,"started":null}}`, DecodeHostedRecord, EncodeHostedRecord)
		sup, ok = r.Supervisor.Get()
		if !ok || !sup.Started.IsNull() {
			t.Errorf("null supervisor started = %+v, %v", sup, ok)
		}
		if pid, ok := sup.PID.Get(); !ok || pid != 0 {
			t.Errorf("zero supervisor pid = %d, %v", pid, ok)
		}
		r = checkRecordJSON(t, `{"supervisor":{"started":""}}`, DecodeHostedRecord, EncodeHostedRecord)
		sup, ok = r.Supervisor.Get()
		if !ok {
			t.Fatal("empty started supervisor missing")
		}
		if started, ok := sup.Started.Get(); !ok || started != "" {
			t.Errorf("empty supervisor started = %q, %v; want empty, true", started, ok)
		}
	})

	t.Run("held profiles", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeHeldRecord, EncodeHeldRecord)
		if r.Profiles.Set {
			t.Errorf("absent profiles = %+v", r.Profiles)
		}
		r = checkRecordJSON(t, `{"profiles":null}`, DecodeHeldRecord, EncodeHeldRecord)
		if !r.Profiles.IsNull() {
			t.Errorf("null profiles = %+v", r.Profiles)
		}
		r = checkRecordJSON(t, `{"profiles":{}}`, DecodeHeldRecord, EncodeHeldRecord)
		profiles, ok := r.Profiles.Get()
		if !ok || profiles == nil || len(profiles) != 0 {
			t.Errorf("empty profiles Get = %#v, %v; want non-nil empty map, true", profiles, ok)
		}
		r = checkRecordJSON(t, `{"edge_started":null,"profiles":{"gw":"","oli":null,"x":"id"}}`, DecodeHeldRecord, EncodeHeldRecord)
		if !r.EdgeStarted.IsNull() {
			t.Errorf("held null edge_started = %+v", r.EdgeStarted)
		}
		profiles, ok = r.Profiles.Get()
		if !ok {
			t.Fatal("held profiles missing")
		}
		if v, ok := profiles["gw"].Get(); !ok || v != "" {
			t.Errorf("empty held id = %q, %v; want empty, true", v, ok)
		}
		if _, ok := profiles["oli"].Get(); ok || !profiles["oli"].IsNull() {
			t.Errorf("null held id = %+v", profiles["oli"])
		}
		if v, ok := profiles["x"].Get(); !ok || v != "id" {
			t.Errorf("held id = %q, %v; want id, true", v, ok)
		}
	})

	t.Run("handoff key", func(t *testing.T) {
		r := checkRecordJSON(t, `{}`, DecodeHandoffRecord, EncodeHandoffRecord)
		if r.Key.Set {
			t.Errorf("absent handoff key = %+v", r.Key)
		}
		r = checkRecordJSON(t, `{"key":null}`, DecodeHandoffRecord, EncodeHandoffRecord)
		if !r.Key.IsNull() {
			t.Errorf("null handoff key = %+v", r.Key)
		}
		r = checkRecordJSON(t, `{"key":""}`, DecodeHandoffRecord, EncodeHandoffRecord)
		if v, ok := r.Key.Get(); !ok || v != "" {
			t.Errorf("empty handoff key Get = %q, %v; want empty, true", v, ok)
		}
		r = checkRecordJSON(t, `{"key":"synthetic-secret"}`, DecodeHandoffRecord, EncodeHandoffRecord)
		if v, ok := r.Key.Get(); !ok || v != "synthetic-secret" {
			t.Errorf("handoff key Get = %q, %v; want synthetic-secret, true", v, ok)
		}
	})
}

func TestRecordRejectsCredentialFieldsInStateRecords(t *testing.T) {
	secret := "synthetic-credential-value-must-not-serialize"

	badRouteEnvKeys := []string{
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_REFRESH_TOKEN",
		"ANTHROPIC_MODEL",
		"ANTHROPIC_BASE_URL",
		"PATH",
	}
	for _, key := range badRouteEnvKeys {
		t.Run("route_env "+key, func(t *testing.T) {
			rec := EdgeRecord{
				PID: Some(4242),
				RouteEnv: Some(RouteEnv{
					"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-6",
					key:                            secret,
				}),
			}
			data, err := EncodeEdgeRecord(rec)
			if err == nil {
				t.Errorf("EncodeEdgeRecord accepted disallowed route_env key %q", key)
			}
			if strings.Contains(string(data), secret) {
				t.Errorf("encoded edge record leaked synthetic secret %q", secret)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("encode error leaked synthetic secret %q: %v", secret, err)
			}
			raw, rawErr := json.Marshal(rec)
			if rawErr == nil {
				t.Errorf("json.Marshal accepted disallowed route_env key %q", key)
			}
			if strings.Contains(string(raw), secret) {
				t.Errorf("json.Marshal leaked synthetic secret %q", secret)
			}

			wire := `{"route_env":{"` + key + `":"` + secret + `"}}`
			decoded, err := DecodeEdgeRecord([]byte(wire))
			if err == nil {
				t.Errorf("DecodeEdgeRecord accepted disallowed route_env key %q: %+v", key, decoded)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("decode error leaked synthetic secret %q: %v", secret, err)
			}

			dir := t.TempDir()
			target := filepath.Join(dir, "edges", "gw.json")
			err = WriteStateRecord(target, rec, AtomicWriteOptions{MkdirMode: PrivateDirMode})
			if err == nil {
				t.Errorf("WriteStateRecord accepted disallowed route_env key %q", key)
			}
			if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("refused state write created target: %v", statErr)
			}
		})
	}

	t.Run("allowed route_env allowlist round-trips", func(t *testing.T) {
		allowed := RouteEnv{
			"ANTHROPIC_DEFAULT_FABLE_MODEL":    "claude-fable-4",
			"ANTHROPIC_DEFAULT_OPUS_MODEL":     "claude-opus-4-6",
			"ANTHROPIC_DEFAULT_SONNET_MODEL":   "claude-sonnet-4-5",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL":    "claude-haiku-4-5",
			"ANTHROPIC_SMALL_FAST_MODEL":       "claude-haiku-4-5",
			"CLAUDE_CODE_SUBAGENT_MODEL":       "claude-sonnet-4-5",
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
			"CLAUDE_CODE_MODEL_CAPABILITIES":   "-mid_conv_effort",
			"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "1",
		}
		rec := EdgeRecord{PID: Some(4242), RouteEnv: Some(allowed)}
		data, err := EncodeEdgeRecord(rec)
		if err != nil {
			t.Fatalf("EncodeEdgeRecord rejected allowlisted route_env: %v", err)
		}
		decoded, err := DecodeEdgeRecord(data)
		if err != nil {
			t.Fatalf("DecodeEdgeRecord rejected allowlisted route_env: %v", err)
		}
		if !reflect.DeepEqual(decoded, rec) {
			t.Errorf("allowlisted route_env round-trip mismatch:\n got %#v\nwant %#v", decoded, rec)
		}
	})

	t.Run("other state maps reject credential-shaped keys", func(t *testing.T) {
		cases := []struct {
			name    string
			field   string
			encode  func() ([]byte, error)
			marshal func() ([]byte, error)
			decode  func([]byte) error
		}{
			{
				name:  "edge tiers",
				field: "tiers",
				encode: func() ([]byte, error) {
					return EncodeEdgeRecord(EdgeRecord{Tiers: Some(TierMap{"ANTHROPIC_API_KEY": secret})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(EdgeRecord{Tiers: Some(TierMap{"ANTHROPIC_API_KEY": secret})})
				},
				decode: func(data []byte) error {
					_, err := DecodeEdgeRecord(data)
					return err
				},
			},
			{
				name:  "edge model_map",
				field: "model_map",
				encode: func() ([]byte, error) {
					return EncodeEdgeRecord(EdgeRecord{ModelMap: Some(ModelMap{"CLAUDE_CODE_OAUTH_TOKEN": secret})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(EdgeRecord{ModelMap: Some(ModelMap{"CLAUDE_CODE_OAUTH_TOKEN": secret})})
				},
				decode: func(data []byte) error {
					_, err := DecodeEdgeRecord(data)
					return err
				},
			},
			{
				name:  "up tiers",
				field: "tiers",
				encode: func() ([]byte, error) {
					return EncodeUpRecord(UpRecord{Tiers: Some(TierMap{"ANTHROPIC_AUTH_TOKEN": secret})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(UpRecord{Tiers: Some(TierMap{"ANTHROPIC_AUTH_TOKEN": secret})})
				},
				decode: func(data []byte) error {
					_, err := DecodeUpRecord(data)
					return err
				},
			},
			{
				name:  "up model_map",
				field: "model_map",
				encode: func() ([]byte, error) {
					return EncodeUpRecord(UpRecord{ModelMap: Some(ModelMap{"AWS_BEARER_TOKEN_BEDROCK": secret})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(UpRecord{ModelMap: Some(ModelMap{"AWS_BEARER_TOKEN_BEDROCK": secret})})
				},
				decode: func(data []byte) error {
					_, err := DecodeUpRecord(data)
					return err
				},
			},
			{
				name:  "held profiles",
				field: "profiles",
				encode: func() ([]byte, error) {
					return EncodeHeldRecord(HeldRecord{Profiles: Some(ProfileIDs{
						"ANTHROPIC_API_KEY": Some(secret),
					})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(HeldRecord{Profiles: Some(ProfileIDs{
						"ANTHROPIC_API_KEY": Some(secret),
					})})
				},
				decode: func(data []byte) error {
					_, err := DecodeHeldRecord(data)
					return err
				},
			},
			{
				name:  "hosted overrides",
				field: "overrides",
				encode: func() ([]byte, error) {
					return EncodeHostedRecord(HostedRecord{Overrides: Some(OverrideMap{"ANTHROPIC_API_KEY": secret})})
				},
				marshal: func() ([]byte, error) {
					return json.Marshal(HostedRecord{Overrides: Some(OverrideMap{"ANTHROPIC_API_KEY": secret})})
				},
				decode: func(data []byte) error {
					_, err := DecodeHostedRecord(data)
					return err
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				data, err := tc.encode()
				if err == nil {
					t.Errorf("%s accepted credential-shaped key", tc.name)
				}
				if strings.Contains(string(data), secret) {
					t.Errorf("%s encoded synthetic secret %q", tc.name, secret)
				}
				if err != nil && strings.Contains(err.Error(), secret) {
					t.Errorf("%s error leaked synthetic secret %q: %v", tc.name, secret, err)
				}
				raw, rawErr := tc.marshal()
				if rawErr == nil {
					t.Errorf("json.Marshal accepted credential-shaped key for %s", tc.name)
				}
				if strings.Contains(string(raw), secret) {
					t.Errorf("json.Marshal for %s encoded synthetic secret %q", tc.name, secret)
				}
				wire := `{"` + tc.field + `":{"ANTHROPIC_API_KEY":"` + secret + `"}}`
				decodeErr := tc.decode([]byte(wire))
				if decodeErr == nil {
					t.Errorf("%s decode accepted credential-shaped key", tc.name)
				}
				if decodeErr != nil && strings.Contains(decodeErr.Error(), secret) {
					t.Errorf("%s decode error leaked synthetic secret %q: %v", tc.name, secret, decodeErr)
				}
			})
		}
	})
}

func TestProtocolSecretTypesDistinct(t *testing.T) {
	nonSecret := []struct {
		name string
		typ  reflect.Type
	}{
		{"EdgeRecord", reflect.TypeOf(EdgeRecord{})},
		{"SidecarRecord", reflect.TypeOf(SidecarRecord{})},
		{"UpRecord", reflect.TypeOf(UpRecord{})},
		{"HeldRecord", reflect.TypeOf(HeldRecord{})},
		{"HostedRecord", reflect.TypeOf(HostedRecord{})},
	}
	for _, item := range nonSecret {
		for i := 0; i < item.typ.NumField(); i++ {
			tag := strings.Split(item.typ.Field(i).Tag.Get("json"), ",")[0]
			if tag == "key" {
				t.Errorf("%s has a secret-bearing key JSON field", item.name)
			}
		}
	}
	handoffType := reflect.TypeOf(HandoffRecord{})
	foundKey := false
	for i := 0; i < handoffType.NumField(); i++ {
		tag := strings.Split(handoffType.Field(i).Tag.Get("json"), ",")[0]
		if tag == "key" {
			foundKey = true
		}
	}
	if !foundKey {
		t.Error("HandoffRecord does not carry its key JSON field")
	}
	if _, ok := any(HandoffRecord{}).(StateRecord); ok {
		t.Error("HandoffRecord implements StateRecord; credentials could enter a public state writer")
	}
	for _, rec := range []StateRecord{EdgeRecord{}, SidecarRecord{}, UpRecord{}, HeldRecord{}, HostedRecord{}} {
		rec.isStateRecord()
	}

	secret := "synthetic-handoff-credential-must-stay-private"
	rec := HandoffRecord{
		Upstream:    Some("http://127.0.0.1:43111"),
		Key:         Some(secret),
		Tiers:       Some(map[string]string{"opus": "claude-opus-4-6"}),
		ModelMap:    Some(map[string]string{"claude-opus-4-6": "claude-opus-4-6"}),
		Edge:        Some(4242),
		EdgeStarted: Some("darwin:1700000000.123456"),
		ID:          Some("a1b2c3d4e5f60718"),
	}
	if got := rec.String(); strings.Contains(got, secret) || !strings.Contains(got, "<redacted>") {
		t.Errorf("HandoffRecord.String = %q; secret must be redacted", got)
	}
	if got := rec.GoString(); strings.Contains(got, secret) || !strings.Contains(got, "<redacted>") {
		t.Errorf("HandoffRecord.GoString = %q; secret must be redacted", got)
	}
	for _, format := range []string{"%s", "%v", "%+v", "%#v"} {
		if got := fmt.Sprintf(format, rec); strings.Contains(got, secret) {
			t.Errorf("fmt.Sprintf(%q, rec) leaked secret: %q", format, got)
		}
	}
	wire, err := EncodeHandoffRecord(rec)
	if err != nil {
		t.Fatalf("EncodeHandoffRecord: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(wire, &obj); err != nil {
		t.Fatalf("handoff wire JSON: %v", err)
	}
	if obj["key"] != secret {
		t.Errorf("handoff wire key = %#v, want synthetic secret preserved for the proxy", obj["key"])
	}
}

func roundTripState[T StateRecord](t *testing.T, path string, rec T, opts AtomicWriteOptions) {
	t.Helper()
	if err := WriteStateRecord(path, rec, opts); err != nil {
		t.Fatalf("WriteStateRecord %s: %v", path, err)
	}
	got, err := ReadStateRecord[T](path)
	if err != nil {
		t.Fatalf("ReadStateRecord %s: %v", path, err)
	}
	if !reflect.DeepEqual(got, rec) {
		t.Errorf("state record %s changed:\n got  %#v\n want %#v", path, got, rec)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if info.Mode().Perm() != PrivateFileMode {
		t.Errorf("%s mode = %04o, want %04o", path, info.Mode().Perm(), PrivateFileMode)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read dir %s: %v", filepath.Dir(path), err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temp left beside %s: %s", path, entry.Name())
		}
	}
}

func TestRecordWriteReadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	roundTripState(t, filepath.Join(dir, "edges", "gw.json"), EdgeRecord{
		PID:      Some(4242),
		Port:     Some(43111),
		CA:       Some("/tmp/ccmorph-synthetic/rc-ca.pem"),
		Upstream: Some("http://127.0.0.1:43111"),
		Tiers:    Some(TierMap{"opus": "claude-opus-4-6"}),
		ModelMap: Some(ModelMap{"claude-opus-4-6": "claude-opus-4-6"}),
		RouteEnv: Some(RouteEnv{"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-6"}),
		Route:    Some("gw"),
	}, AtomicWriteOptions{TempPrefix: ".gw.json.", MkdirMode: PrivateDirMode})

	roundTripState(t, filepath.Join(dir, "sidecar-gw.json"), SidecarRecord{
		PID:         Null[int](),
		Upstream:    Some("http://127.0.0.1:43111"),
		Edge:        Some(4242),
		EdgeStarted: Some(""),
	}, AtomicWriteOptions{})

	roundTripState(t, filepath.Join(dir, "up-4242.json"), UpRecord{
		Edge:        Some(4242),
		EdgeStarted: Some("darwin:1700000000.123456"),
		Upstream:    Some("http://127.0.0.1:43111"),
		Tiers:       Null[TierMap](),
		ModelMap:    Some(ModelMap{}),
		Hand:        Some("a1b2c3d4e5f60718"),
	}, AtomicWriteOptions{})

	roundTripState(t, filepath.Join(dir, "held.4242.json"), HeldRecord{
		Edge:        Some(4242),
		EdgeStarted: Null[string](),
		Profiles: Some(ProfileIDs{
			"gw":    Some("a1b2c3d4e5f60718"),
			"empty": Some(""),
			"null":  Null[string](),
		}),
	}, AtomicWriteOptions{})

	roundTripState(t, filepath.Join(dir, "hosted.json"), HostedRecord{
		Routes:    Some([]string{}),
		Overrides: Some(OverrideMap{"opus": "claude-opus-4-6"}),
		Supervisor: Some(SupervisorRecord{
			PID:     Some(7777),
			Started: Null[string](),
		}),
	}, AtomicWriteOptions{})

	handoffPath := filepath.Join(dir, "switch-gw.json")
	handoff := HandoffRecord{
		Upstream:    Some("http://127.0.0.1:43111"),
		Key:         Some("synthetic-handoff-credential"),
		Tiers:       Some(map[string]string{"opus": "claude-opus-4-6"}),
		ModelMap:    Some(map[string]string{"claude-opus-4-6": "claude-opus-4-6"}),
		Edge:        Some(4242),
		EdgeStarted: Some("darwin:1700000000.123456"),
		ID:          Some("a1b2c3d4e5f60718"),
	}
	if err := WriteHandoffRecord(handoffPath, handoff, AtomicWriteOptions{}); err != nil {
		t.Fatalf("WriteHandoffRecord: %v", err)
	}
	gotHandoff, err := ReadHandoffRecord(handoffPath)
	if err != nil {
		t.Fatalf("ReadHandoffRecord: %v", err)
	}
	if !reflect.DeepEqual(gotHandoff, handoff) {
		t.Errorf("handoff record changed:\n got  %#v\n want %#v", gotHandoff, handoff)
	}
	info, err := os.Lstat(handoffPath)
	if err != nil {
		t.Fatalf("lstat handoff: %v", err)
	}
	if info.Mode().Perm() != PrivateFileMode {
		t.Errorf("handoff mode = %04o, want %04o", info.Mode().Perm(), PrivateFileMode)
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Errorf("temp left after handoff write: %s", entry.Name())
			}
		}
	}

	t.Run("malformed records fail to decode", func(t *testing.T) {
		for _, raw := range []string{"", "null", "[]", `"str"`, "{", `{"routes":}`} {
			if _, err := DecodeHostedRecord([]byte(raw)); err == nil {
				t.Errorf("DecodeHostedRecord accepted malformed input %q", raw)
			}
		}
	})

	t.Run("state record reads are bounded", func(t *testing.T) {
		big := filepath.Join(dir, "oversized.json")
		if err := os.WriteFile(big, []byte(strings.Repeat(" ", int(MaxRecordBytes)+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ReadStateRecord[EdgeRecord](big)
		var tooLarge *RecordTooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("ReadStateRecord oversized error = %v, want *RecordTooLargeError", err)
		}
		if tooLarge.Limit != MaxRecordBytes {
			t.Errorf("oversized limit = %d, want %d", tooLarge.Limit, MaxRecordBytes)
		}
	})
}

func TestProtocolRCImportBoundary(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".go-arch-lint.yml"))
	if err != nil {
		t.Fatalf("read .go-arch-lint.yml: %v", err)
	}
	components, deps := parseArchLint(t, string(raw))
	var allowed []string
	for _, component := range deps["rc"] {
		fields := strings.Fields(components[component])
		if len(fields) == 0 {
			t.Fatalf("rc dependency component %q has no packages in .go-arch-lint.yml", component)
		}
		for _, pkg := range fields {
			pkg = strings.Trim(pkg, "[]")
			if pkg != "" {
				allowed = append(allowed, pkg)
			}
		}
	}
	isAllowed := func(rel string) bool {
		for _, prefix := range allowed {
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				return true
			}
		}
		return false
	}
	const modulePrefix = "github.com/akleizor/ccmorph/"
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(path, modulePrefix) {
				continue
			}
			rel := strings.TrimPrefix(path, modulePrefix)
			if !isAllowed(rel) {
				t.Errorf("%s imports %q, outside rc component dependencies leaf/domain/util/agentproxy", name, path)
			}
		}
	}
	if files < 4 {
		t.Fatalf("found %d production Go files in rc, want at least paths.go, runtime.go, atomic.go and records.go", files)
	}
}

func TestProtocolNoProductionDispatchChange(t *testing.T) {
	root := ".."
	rcRoot := filepath.Clean(filepath.Join(root, "rc"))
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if filepath.Clean(path) == rcRoot {
				return filepath.SkipDir
			}
			switch d.Name() {
			case ".git", ".claude", ".hive", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		for _, imp := range file.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if p == "github.com/akleizor/ccmorph/rc" || strings.HasSuffix(p, "/rc") {
				offenders = append(offenders, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk production Go files: %v", err)
	}
	if len(offenders) > 0 {
		t.Errorf("production files outside rc import rc: %v", offenders)
	}
	for _, name := range []string{"ccmorph-rc", "ccmorph-rc-hosts"} {
		path := filepath.Join(root, "addons", "remote-control", name)
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat %s: %v", path, err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("%s is not a regular file; Python RC must remain the production default", name)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.HasPrefix(string(body), "#!/usr/bin/env python3\n") {
			t.Errorf("%s no longer has a Python shebang", name)
		}
	}
}
