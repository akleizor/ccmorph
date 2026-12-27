package rc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/akleizor/ccmorph/util/modelid"
)

// Optional represents one JSON object field whose presence is independent of
// its value. The zero Optional is an absent field. Set and Null keep absent,
// explicit null, and present zero/empty values (`0`, `false`, `""`, `{}`, `[]`)
// distinct so re-encoding a record never rewrites one into another.
type Optional[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// IsZero implements the omitzero contract for encoding/json: only an absent
// field is omitted. An explicit null or a present empty value is encoded.
func (o Optional[T]) IsZero() bool { return !o.Set }

// IsNull reports a field explicitly present with JSON null.
func (o Optional[T]) IsNull() bool { return o.Set && o.Null }

// Get returns the present non-null value, or the zero value and false for an
// absent or null field.
func (o Optional[T]) Get() (T, bool) {
	if !o.Set || o.Null {
		var zero T
		return zero, false
	}
	return o.Value, true
}

// Some returns a present Optional holding v. For maps and slices pass a
// non-nil empty value when the wire form must be {} or [].
func Some[T any](v T) Optional[T] { return Optional[T]{Set: true, Value: v} }

// Null returns an Optional explicitly present as JSON null.
func Null[T any]() Optional[T] { return Optional[T]{Set: true, Null: true} }

// MarshalJSON encodes an explicit null as null and any other present value as
// that value. Absent fields are omitted by the struct's omitzero tag.
func (o Optional[T]) MarshalJSON() ([]byte, error) {
	if o.Null {
		return []byte("null"), nil
	}
	return json.Marshal(o.Value)
}

// UnmarshalJSON records the field's presence before decoding it, preserving a
// literal null separately from a present zero value.
func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.Null = true
		var zero T
		o.Value = zero
		return nil
	}
	o.Null = false
	return json.Unmarshal(data, &o.Value)
}

// StateRecord is the marker shared only by non-secret RC records. A
// credential-bearing record (HandoffRecord) deliberately does not implement
// it, so WriteStateRecord cannot serialize one into an ordinary state file.
type StateRecord interface {
	isStateRecord()
}

// RouteEnv is the model and behavior environment allowlist publish_edge
// writes into a non-secret edge record. The Python RC reads its credential
// from the full route environment (switch) but filters edge_record down to
// MODEL_ENV and ROUTE_ENV. Both encoding and decoding reject any other key so
// a credential or unrelated environment value cannot enter state JSON.
type RouteEnv map[string]string

func isAllowedRouteEnvKey(key string) bool {
	switch key {
	case "ANTHROPIC_SMALL_FAST_MODEL",
		"CLAUDE_CODE_SUBAGENT_MODEL",
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL",
		"CLAUDE_CODE_MODEL_CAPABILITIES",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT":
		return true
	}
	for _, tier := range modelid.TierWords {
		if key == modelid.TierEnvKey(tier) {
			return true
		}
	}
	return false
}

func validateRouteEnv(env map[string]string) error {
	for key := range env {
		if !isAllowedRouteEnvKey(key) {
			return fmt.Errorf("rc: route_env key %q is not in the Python RC model/behavior allowlist", key)
		}
	}
	return nil
}

func (m RouteEnv) MarshalJSON() ([]byte, error) {
	if err := validateRouteEnv(m); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string(m))
}

func (m *RouteEnv) UnmarshalJSON(data []byte) error {
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := validateRouteEnv(raw); err != nil {
		return err
	}
	*m = RouteEnv(raw)
	return nil
}

// TierMap is the alias->model map attached to edge and up records. Python RC
// emits only modelid tier aliases; validating keys keeps a credential-shaped
// field out of a non-secret record.
type TierMap map[string]string

func validateTierMap(tiers map[string]string) error {
	for key := range tiers {
		if !modelid.IsTier(key) {
			return fmt.Errorf("rc: tiers key %q is not a known model tier alias", key)
		}
	}
	return nil
}

func (m TierMap) MarshalJSON() ([]byte, error) {
	if err := validateTierMap(m); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string(m))
}

func (m *TierMap) UnmarshalJSON(data []byte) error {
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := validateTierMap(raw); err != nil {
		return err
	}
	*m = TierMap(raw)
	return nil
}

// OverrideMap is the hosted.json alias->model override map published by
// ccmorph-rc-hosts from ALIAS_ENV. Only modelid tier aliases are representable.
type OverrideMap map[string]string

func validateOverrideMap(overrides map[string]string) error {
	for key := range overrides {
		if !modelid.IsTier(key) {
			return fmt.Errorf("rc: hosted overrides key %q is not a known model alias", key)
		}
	}
	return nil
}

func (m OverrideMap) MarshalJSON() ([]byte, error) {
	if err := validateOverrideMap(m); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string(m))
}

func (m *OverrideMap) UnmarshalJSON(data []byte) error {
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := validateOverrideMap(raw); err != nil {
		return err
	}
	*m = OverrideMap(raw)
	return nil
}

// isCredentialFieldName detects credential-shaped map keys without assuming
// the exact environment names, so a future field cannot silently carry an API
// key or token through a state record.
func isCredentialFieldName(key string) bool {
	normalized := strings.ToUpper(strings.TrimSpace(key))
	if normalized == "" {
		return false
	}
	switch normalized {
	case "KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "CREDENTIALS", "AUTH", "AUTHORIZATION":
		return true
	}
	if strings.HasSuffix(normalized, "TOKEN") ||
		strings.HasSuffix(normalized, "SECRET") ||
		strings.HasSuffix(normalized, "PASSWORD") ||
		strings.HasSuffix(normalized, "PASSWD") {
		return true
	}
	for _, marker := range []string{
		"API_KEY",
		"APIKEY",
		"AUTH_TOKEN",
		"OAUTH",
		"ACCESS_TOKEN",
		"REFRESH_TOKEN",
		"BEARER",
		"PRIVATE_KEY",
		"SECRET",
		"PASSWORD",
		"PASSWD",
		"CREDENTIAL",
	} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func validateCredentialFreeKeys(field string, keys []string) error {
	for _, key := range keys {
		if isCredentialFieldName(key) {
			return fmt.Errorf("rc: %s key %q looks credential-bearing; state records must not carry secrets", field, key)
		}
	}
	return nil
}

// ModelMap is a model alias/id map in an edge or up record. Keys are checked
// against credential-shaped names so secrets cannot serialize into state JSON.
type ModelMap map[string]string

func validateModelMap(models map[string]string) error {
	keys := make([]string, 0, len(models))
	for key := range models {
		keys = append(keys, key)
	}
	return validateCredentialFreeKeys("model_map", keys)
}

func (m ModelMap) MarshalJSON() ([]byte, error) {
	if err := validateModelMap(m); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string(m))
}

func (m *ModelMap) UnmarshalJSON(data []byte) error {
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := validateModelMap(raw); err != nil {
		return err
	}
	*m = ModelMap(raw)
	return nil
}

// ProfileIDs maps a profile name to its optional holding switch record id.
// Profile names are checked against credential-shaped keys for the same reason
// as ModelMap.
type ProfileIDs map[string]Optional[string]

func validateProfileIDs(profiles map[string]Optional[string]) error {
	keys := make([]string, 0, len(profiles))
	for key := range profiles {
		keys = append(keys, key)
	}
	return validateCredentialFreeKeys("profiles", keys)
}

func (m ProfileIDs) MarshalJSON() ([]byte, error) {
	if err := validateProfileIDs(m); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]Optional[string](m))
}

func (m *ProfileIDs) UnmarshalJSON(data []byte) error {
	var raw map[string]Optional[string]
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := validateProfileIDs(raw); err != nil {
		return err
	}
	*m = ProfileIDs(raw)
	return nil
}

// EdgeRecord is an edges/<name>.json document published by publish_edge. Route
// is absent on legacy records. The maps and scalar fields use Optional so a
// Python-written or older Go-written edge record preserves field presence
// despite missing, null or empty fields.
type EdgeRecord struct {
	PID      Optional[int]      `json:"pid,omitzero"`
	Port     Optional[int]      `json:"port,omitzero"`
	CA       Optional[string]   `json:"ca,omitzero"`
	Upstream Optional[string]   `json:"upstream,omitzero"`
	Tiers    Optional[TierMap]  `json:"tiers,omitzero"`
	ModelMap Optional[ModelMap] `json:"model_map,omitzero"`
	RouteEnv Optional[RouteEnv] `json:"route_env,omitzero"`
	Route    Optional[string]   `json:"route,omitzero"`
}

func (EdgeRecord) isStateRecord() {}

// SidecarRecord is a sidecar-<edge>.json profile ledger entry. PID is null
// when the sidecar has not started; EdgeStarted can be absent in old ledgers.
type SidecarRecord struct {
	PID         Optional[int]    `json:"pid,omitzero"`
	Upstream    Optional[string] `json:"upstream,omitzero"`
	Edge        Optional[int]    `json:"edge,omitzero"`
	EdgeStarted Optional[string] `json:"edge_started,omitzero"`
}

func (SidecarRecord) isStateRecord() {}

// UpRecord is an up-<edge>.json route bring-up record. Tiers is null when the
// edge's tiers could not be read; Core is present only for a stamped core.
type UpRecord struct {
	Edge        Optional[int]      `json:"edge,omitzero"`
	EdgeStarted Optional[string]   `json:"edge_started,omitzero"`
	Upstream    Optional[string]   `json:"upstream,omitzero"`
	Tiers       Optional[TierMap]  `json:"tiers,omitzero"`
	ModelMap    Optional[ModelMap] `json:"model_map,omitzero"`
	Hand        Optional[string]   `json:"hand,omitzero"`
	Core        Optional[string]   `json:"core,omitzero"`
}

func (UpRecord) isStateRecord() {}

// HeldRecord is a held.<edge pid>.json record written by agentproxy, mapping
// each moved profile to the switch record id that holds it. EdgeStarted is
// null when the edge had no start token.
type HeldRecord struct {
	Edge        Optional[int]        `json:"edge,omitzero"`
	EdgeStarted Optional[string]     `json:"edge_started,omitzero"`
	Profiles    Optional[ProfileIDs] `json:"profiles,omitzero"`
}

func (HeldRecord) isStateRecord() {}

// SupervisorRecord is the supervisor block inside hosted.json. Started is the
// supervisor process start token, or null when proc_started could not read it.
type SupervisorRecord struct {
	PID     Optional[int]    `json:"pid,omitzero"`
	Started Optional[string] `json:"started,omitzero"`
}

// HostedRecord is the hosted.json document published by ccmorph-rc-hosts.
// Supervisor is absent in pre-supervisor records.
type HostedRecord struct {
	Routes     Optional[[]string]         `json:"routes,omitzero"`
	Overrides  Optional[OverrideMap]      `json:"overrides,omitzero"`
	Supervisor Optional[SupervisorRecord] `json:"supervisor,omitzero"`
}

func (HostedRecord) isStateRecord() {}

// HandoffRecord is the secret-bearing switch-<profile>.json payload written by
// the Python RC and consumed by agentproxy. Its Key is a credential, so this
// type intentionally does not implement StateRecord and its printable forms
// redact Key.
type HandoffRecord struct {
	Upstream    Optional[string]            `json:"upstream,omitzero"`
	Key         Optional[string]            `json:"key,omitzero"`
	Tiers       Optional[map[string]string] `json:"tiers,omitzero"`
	ModelMap    Optional[map[string]string] `json:"model_map,omitzero"`
	Edge        Optional[int]               `json:"edge,omitzero"`
	EdgeStarted Optional[string]            `json:"edge_started,omitzero"`
	ID          Optional[string]            `json:"id,omitzero"`
}

// String redacts the credential so logging or fmt formatting a handoff record
// cannot leak Key.
func (r HandoffRecord) String() string {
	upstream := "<unset>"
	if v, ok := r.Upstream.Get(); ok {
		upstream = v
	}
	id := "<unset>"
	if v, ok := r.ID.Get(); ok {
		id = v
	}
	return fmt.Sprintf("rc.HandoffRecord{Upstream:%q, ID:%q, Key:<redacted>}", upstream, id)
}

// GoString redacts Key for %#v as well.
func (r HandoffRecord) GoString() string { return r.String() }

// EncodeRecord encodes one protocol record as compact JSON.
func EncodeRecord[T any](rec T) ([]byte, error) {
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("rc: encode record: %w", err)
	}
	return data, nil
}

// DecodeRecord parses one JSON object into a protocol record, preserving the
// absent/null/empty distinctions its Optional fields carry.
func DecodeRecord[T any](data []byte) (T, error) {
	var rec T
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rec, errors.New("rc: record must be a JSON object")
	}
	if err := json.Unmarshal(trimmed, &rec); err != nil {
		return rec, fmt.Errorf("rc: decode record: %w", err)
	}
	return rec, nil
}

// EncodeEdgeRecord encodes an EdgeRecord.
func EncodeEdgeRecord(rec EdgeRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeEdgeRecord decodes an EdgeRecord.
func DecodeEdgeRecord(data []byte) (EdgeRecord, error) { return DecodeRecord[EdgeRecord](data) }

// EncodeSidecarRecord encodes a SidecarRecord.
func EncodeSidecarRecord(rec SidecarRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeSidecarRecord decodes a SidecarRecord.
func DecodeSidecarRecord(data []byte) (SidecarRecord, error) {
	return DecodeRecord[SidecarRecord](data)
}

// EncodeUpRecord encodes an UpRecord.
func EncodeUpRecord(rec UpRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeUpRecord decodes an UpRecord.
func DecodeUpRecord(data []byte) (UpRecord, error) { return DecodeRecord[UpRecord](data) }

// EncodeHeldRecord encodes a HeldRecord.
func EncodeHeldRecord(rec HeldRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeHeldRecord decodes a HeldRecord.
func DecodeHeldRecord(data []byte) (HeldRecord, error) { return DecodeRecord[HeldRecord](data) }

// EncodeHostedRecord encodes a HostedRecord.
func EncodeHostedRecord(rec HostedRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeHostedRecord decodes a HostedRecord.
func DecodeHostedRecord(data []byte) (HostedRecord, error) { return DecodeRecord[HostedRecord](data) }

// EncodeHandoffRecord encodes the secret-bearing switch payload.
func EncodeHandoffRecord(rec HandoffRecord) ([]byte, error) { return EncodeRecord(rec) }

// DecodeHandoffRecord decodes the secret-bearing switch payload.
func DecodeHandoffRecord(data []byte) (HandoffRecord, error) {
	return DecodeRecord[HandoffRecord](data)
}

// WriteStateRecord encodes a non-secret record and publishes it atomically.
// The caller's mode is subject to AtomicWrite's owner-only validation.
func WriteStateRecord[T StateRecord](path string, rec T, opts AtomicWriteOptions) error {
	data, err := EncodeRecord(rec)
	if err != nil {
		return err
	}
	return AtomicWrite(path, data, opts)
}

// ReadStateRecord reads a bounded nonblocking state record and decodes it.
func ReadStateRecord[T StateRecord](path string) (T, error) {
	var rec T
	data, err := ReadRecordBytes(path, MaxRecordBytes)
	if err != nil {
		return rec, err
	}
	return DecodeRecord[T](data)
}

// WriteHandoffRecord encodes and atomically publishes the secret-bearing
// switch record. Callers use this type only for switch-<profile>.json. Unlike
// state records, caller options cannot widen permissions: the secret always
// lands 0600 and a created parent directory is always 0700, matching the
// Python handoff publisher's mkstemp temp file.
func WriteHandoffRecord(path string, rec HandoffRecord, opts AtomicWriteOptions) error {
	data, err := EncodeHandoffRecord(rec)
	if err != nil {
		return err
	}
	opts.Mode = PrivateFileMode
	if opts.MkdirMode != 0 {
		opts.MkdirMode = PrivateDirMode
	}
	return AtomicWrite(path, data, opts)
}

// ReadHandoffRecord reads and decodes a bounded switch-<profile>.json record.
func ReadHandoffRecord(path string) (HandoffRecord, error) {
	data, err := ReadRecordBytes(path, MaxRecordBytes)
	if err != nil {
		return HandoffRecord{}, err
	}
	return DecodeHandoffRecord(data)
}
