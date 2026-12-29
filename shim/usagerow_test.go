package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/akleizor/ccmorph/util/paths"
)

func seedOwnedPrices(t *testing.T, usageDir, provider string, models map[string]price) {
	t.Helper()
	root := filepath.Dir(usageDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := jsonv2.Marshal(priceCache{Host: "owned:" + provider, Fetched: time.Now().Unix(), Models: models})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "prices-owned-"+provider+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedSpillDay builds a day folder holding resp_1's primary row and one of its
// spills, and names the folder and the two files.
func seedSpillDay(t *testing.T) (day, primaryName, spillName string) {
	t.Helper()
	day = filepath.Join(t.TempDir(), "2026-11-05")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	primaryName = rowFileName("resp_1")
	spillName = spillFileName("resp_1", "resp_1.turn_x")
	if err := os.WriteFile(filepath.Join(day, primaryName), []byte(`{"response_id":"resp_1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(day, spillName), []byte(`{"response_id":"resp_1","turn_id":"turn_x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return day, primaryName, spillName
}

func transcriptLine(uuid, id, model, ts string, usage string) string {
	return `{"type":"assistant","uuid":"` + uuid + `","timestamp":"` + ts + `",` +
		`"message":{"id":"` + id + `","model":"` + model + `","usage":` + usage + `}}` + "\n"
}

// blockLine is one content block of a response, the way Claude Code splits an
// assistant message into one transcript line per block: every block line of a
// response carries its own uuid, the same requestId, and the same message. An
// optional last argument is the line's timestamp (2026-11-05T10:00:00Z).
func blockLine(uuid, id, req, block, usage string, ts ...string) string {
	stamp := "2026-11-05T10:00:00Z"
	if len(ts) > 0 {
		stamp = ts[0]
	}
	return `{"type":"assistant","uuid":"` + uuid + `","requestId":"` + req + `","timestamp":"` + stamp + `",` +
		`"message":{"id":"` + id + `","model":"claude-opus-5-5","content":[{"type":"` + block + `"}],` +
		`"usage":` + usage + `}}` + "\n"
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeRow(t *testing.T, raw string) map[string]any {
	t.Helper()
	var row map[string]any
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return row
}

func TestRecordTranscriptWritesOneRowPerAssistantMessage(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		`{"type":"user","uuid":"u0","message":{"role":"user","content":"hi"}}`+"\n",
		transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00.500Z",
			`{"input_tokens":10,"output_tokens":25,"cache_read_input_tokens":0}`),
		"not json at all\n",
		transcriptLine("u2", "msg_2", "claude-opus-5-5", "2026-11-05T10:00:02Z",
			`{"input_tokens":1000,"output_tokens":5,"cache_read_input_tokens":2000,"cache_creation_input_tokens":7}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 2 {
		t.Fatalf("rows written %d", n)
	}
	all := rows(t, dir)
	if len(all) != 2 {
		t.Fatalf("%v", all)
	}
	byID := map[string]map[string]any{}
	for _, raw := range all {
		row := decodeRow(t, raw)
		byID[row["response_id"].(string)] = row
		if row["profile"] != "sub" || row["served_model"] != "claude-opus-5-5" || row["complete"] != true {
			t.Fatalf("%v", row)
		}
		usage := row["usage"].(map[string]any)
		if _, billed := usage["cost"]; billed {
			t.Fatalf("a subscription bills nothing per token: %v", usage)
		}
		if usage["estimated_cost"] == nil {
			t.Fatalf("every class the provider prices must be estimated: %v", usage)
		}
	}
	first := byID["msg_1"]
	if first == nil || first["timestamp"] != "2026-11-05T10:00:00.500000+00:00" {
		t.Fatalf("%v", first)
	}
	firstUsage := first["usage"].(map[string]any)
	// (10*4 + 25*20) / 1e6
	if firstUsage["estimated_cost"] != 0.00054 || firstUsage["input_tokens"] != float64(10) {
		t.Fatalf("%v", firstUsage)
	}
	second := byID["msg_2"]
	if second == nil || second["usage"].(map[string]any)["cache_read_input_tokens"] != float64(2000) {
		t.Fatalf("%v", second)
	}
	// Each row lives in the day folder of its UTC stamp (#227): a windowed
	// read then opens that day's folder alone, never every row ever written.
	for _, id := range []string{"msg_1", "msg_2"} {
		if _, err := os.Stat(filepath.Join(dir, "2026-11-05", rowFileName(id))); err != nil {
			t.Fatalf("the row for %s is not in its day folder: %v", id, err)
		}
	}
}

// A response whose later lines land on the next UTC day: the next pass folds
// the row's earlier lines and replaces it where the new stamp says, leaving no
// copy in the old day folder — one response, one row, in the day folder of the
// stamp it was last read with (#227).
func TestARowWhoseStampCrossesMidnightMovesFolders(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_1", "thinking", `{"input_tokens":10,"output_tokens":25}`, "2026-11-05T23:59:30Z"),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("first pass %d", n)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(blockLine("u2", "msg_1", "req_1", "tool_use", `{"input_tokens":10,"output_tokens":5}`, "2026-11-06T00:00:20Z"))
	f.Close()
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("the second pass wrote %d rows; it must rewrite its own", n)
	}
	files := rowFilesOf(dir)
	if len(files) != 1 || filepath.Base(filepath.Dir(files[0])) != "2026-11-06" {
		t.Fatalf("the row did not move to the day folder of its new stamp: %v", files)
	}
	usage := decodeRow(t, rows(t, dir)[0])["usage"].(map[string]any)
	if usage["output_tokens"] != float64(25) || usage["input_tokens"] != float64(10) {
		t.Fatalf("a later pass must never shrink the row: %v", usage)
	}
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("a third pass wrote %d rows; the cursor passed the response", n)
	}
	if got := len(rowFilesOf(dir)); got != 1 {
		t.Fatalf("rows = %d, want 1", got)
	}
}

func TestRecordTranscriptIsIdempotentAndResumesFromTheCursor(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t, transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("first pass %d", n)
	}
	// A second Stop with nothing new writes nothing.
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("second pass %d", n)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// A half-written line waits for its newline.
	f.WriteString(`{"type":"assistant","uuid":"u2","message":{"id":"msg_2"`)
	f.Close()
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("a partial line wrote a row")
	}
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`,"model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n")
	f.Close()
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("after the newline %d", n)
	}
	if all := rows(t, dir); len(all) != 2 {
		t.Fatalf("%v", all)
	}
	// A transcript replaced under the same path is read from the start again,
	// and the row it already has is replaced, not duplicated.
	if err := os.WriteFile(path, []byte(transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	recordTranscript(context.Background(), "sub", "anthropic", path)
	all := rows(t, dir)
	if len(all) != 2 {
		t.Fatalf("a rewritten transcript must not spill duplicates: %v", all)
	}
	files := rowFilesOf(dir)
	if len(files) != 2 {
		t.Fatalf("spill files: %v", files)
	}
}

func TestRecordTranscriptLeavesNoCredentialAndNoBody(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	line := `{"type":"assistant","uuid":"u1","timestamp":"2026-11-05T10:00:00Z","message":{"id":"msg_1",` +
		`"model":"claude-opus-5-5","content":[{"type":"text","text":"password=canary-secret"}],` +
		`"usage":{"input_tokens":10,"output_tokens":25,"service_tier":"standard"}}}` + "\n"
	path := writeTranscript(t, line)
	recordTranscript(context.Background(), "sub", "anthropic", path)
	raw := rows(t, dir)[0]
	for _, secret := range []string{"canary-secret", "password", "service_tier"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("row carries %q: %s", secret, raw)
		}
	}
}

func TestRecordTranscriptWithoutACachedPriceStillWritesTheRow(t *testing.T) {
	dir := stateHome(t) // no seeded price slice, and the hook never fetches one
	path := writeTranscript(t, transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("%d", n)
	}
	usage := decodeRow(t, rows(t, dir)[0])["usage"].(map[string]any)
	if _, priced := usage["estimated_cost"]; priced {
		t.Fatalf("no cached price means no estimate, never a fetch: %v", usage)
	}
	if usage["input_tokens"] != float64(10) {
		t.Fatalf("%v", usage)
	}
}

func TestARowAnotherWriterRecordedIsNotDuplicated(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	// A Remote Control session (or a launch nested in one) relays the traffic
	// through ccmorph's adapter, which writes the row for this response.
	other := newSidecar("sub", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("msg_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	// The relay stamps its row when the turn begins; the reply lands later.
	rec.timestamp = "2026-11-05T09:59:59+00:00"
	rec.complete = true
	if err := other.write(rec); err != nil {
		t.Fatal(err)
	}
	before := rows(t, dir)
	if len(before) != 1 {
		t.Fatalf("%v", before)
	}
	path := writeTranscript(t, transcriptLine("u1", "msg_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("the hook rewrote a row another writer owns: %d", n)
	}
	after := rows(t, dir)
	if len(after) != 1 || after[0] != before[0] {
		t.Fatalf("the adapter's row changed: %v -> %v", before, after)
	}
}

// Inside a Remote Control edge the adapter records each response under the route
// that served it, but with usage it translated, so the id check above cannot see
// the twin: the hook must write nothing there.
func TestTheHookWritesNothingInsideARemoteControlEdge(t *testing.T) {
	dir := stateHome(t)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	path := writeTranscript(t, transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	stop := `{"session_id":"s1","hook_event_name":"Stop","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(stop)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if all := rows(t, dir); len(all) != 0 {
		t.Fatalf("an edge session's call was charged to its profile as well: %v", all)
	}
}

// A row that could not be written sits before the cursor forever unless the
// cursor holds: a full or unwritable state dir must not lose that response.
func TestRecordTranscriptRetriesARowItCouldNotWrite(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	// A regular file where the usage dir belongs makes every row write fail.
	if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("cause: a store the hook cannot write accepted a row count anyway, or the pass mistook a failed write for success. fix: treat every failed row write as not written and hold the cursor at that response. observed rows written %d; want 0", n)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("cause: a failed row write advanced the cursor past the response, so the response was lost for good. fix: hold the cursor at the first line of a response whose row is not on disk, and advance only past a saved or verified duplicate receipt. observed: the next pass wrote %d rows; want 1", n)
	}
	if all := rows(t, dir); len(all) != 1 {
		t.Fatalf("%v", all)
	}
}

// A gateway that mints the same response id for two responses puts the later
// one in a spill; a later hook pass must fold its line into that spill, not into
// the primary, or the row shrinks to the last block's numbers.
func TestARecycledIdsSpillRowNeverShrinks(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_a", "text", `{"input_tokens":10,"output_tokens":25}`),
		blockLine("u2", "msg_1", "req_b", "text", `{"input_tokens":3,"output_tokens":40}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 2 {
		t.Fatalf("first pass %d", n)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(blockLine("u3", "msg_1", "req_b", "tool_use", `{"input_tokens":3,"output_tokens":5}`))
	f.Close()
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("the second pass wrote %d rows; it must rewrite its own", n)
	}
	files := rowFilesOf(dir)
	if len(files) != 2 {
		t.Fatalf("spill files: %v", files)
	}
	var spilled map[string]any
	for _, raw := range rows(t, dir) {
		row := decodeRow(t, raw)
		if row["usage"].(map[string]any)["input_tokens"] == float64(3) {
			spilled = row
		}
	}
	if spilled == nil {
		t.Fatalf("cause: the second response's row was neither kept under its spill name nor found there, so a later pass replaced it. fix: read the writer's primary, current and legacy spill names and fold by request identity with a per-bucket maximum, never by profile or a time window. observed rows: %v", rows(t, dir))
	}
	if got := spilled["usage"].(map[string]any)["output_tokens"]; got != float64(40) {
		t.Fatalf("cause: a later pass wrote into the primary row or a fresh name instead of folding the spill the writer created, so the response's row shrank to the last block's numbers. fix: read the writer's primary, current and legacy spill names, and fold by request identity with a per-bucket maximum, never by profile or a time window. observed output_tokens = %v; want 40", got)
	}
}

// A gateway that recycles a response id across routes: another profile's
// adapter holds the primary name for an id this session's transcript also
// carries, and the hook must still record its own response — in a spill.
func TestARecycledIdAnotherRouteHoldsIsStillRecorded(t *testing.T) {
	dir := stateHome(t)
	model := "claude-opus-5-5"
	other := newSidecar("gw", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	rec.timestamp = "2026-11-01T09:00:00+00:00"
	rec.complete = true
	if err := other.write(rec); err != nil {
		t.Fatal(err)
	}
	before := rows(t, dir)
	if len(before) != 1 {
		t.Fatalf("%v", before)
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 1 {
		t.Fatalf("a recycled id another route holds lost this response: %d", n)
	}
	after := rows(t, dir)
	if len(after) != 2 {
		t.Fatalf("rows = %d, want 2: %v", len(after), after)
	}
	kept := false
	for _, raw := range after {
		if raw == before[0] {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("the other route's row changed: %v -> %v", before, after)
	}
}

// A response reaches the store from two writers: the adapter that relays the
// session's traffic and the hook that reads its transcript. They are one
// response when they name one request — the id and the input-side counts —
// however long the turn ran, whichever profile wrote first, and whichever name
// holds the row. A recycled id is another request under the same id, and both
// rows stay.
func TestAnotherRoutesRowForTheSameId(t *testing.T) {
	model := "claude-opus-5-5"
	cases := []struct {
		name                                      string
		otherProfile, otherTime, otherInput, hook string
		wantWritten, wantRows                     int
	}{
		{
			name:         "a reply landing long after its turn began is one row",
			otherProfile: "gw", otherTime: "2026-11-05T09:30:00+00:00", otherInput: "10",
			hook: "sub", wantWritten: 0, wantRows: 1,
		},
		{
			name:         "a recycled id inside the old window is a different response",
			otherProfile: "gw", otherTime: "2026-11-05T09:55:00+00:00", otherInput: "7",
			hook: "codex", wantWritten: 1, wantRows: 2,
		},
		{
			name:         "a recycled id of the same profile is a different response",
			otherProfile: "sub", otherTime: "2026-11-01T09:00:00+00:00", otherInput: "7",
			hook: "sub", wantWritten: 1, wantRows: 2,
		},
		{
			name:         "a row stamped after the reply landed is a later response",
			otherProfile: "gw", otherTime: "2026-11-05T10:05:00+00:00", otherInput: "10",
			hook: "sub", wantWritten: 1, wantRows: 2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := stateHome(t)
			seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
			other := newSidecar(c.otherProfile, "adapter")
			other.prices = CachedOwnedPriceBook("anthropic")
			rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte(c.otherInput)}})
			rec.timestamp = c.otherTime
			rec.complete = true
			if err := other.write(rec); err != nil {
				t.Fatal(err)
			}
			path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
				`{"input_tokens":10,"output_tokens":25}`))
			if n := recordTranscript(context.Background(), c.hook, "anthropic", path); n != c.wantWritten {
				t.Fatalf("cause: the hook or adapter named the response by profile, store placement or a time window, so a reply in another turn's spill was written again or a distinct recycled-id response was folded away. fix: read the writer's primary, current and legacy spill names (archived rows included) and merge by request identity and per-bucket maximum, never by profile or a time window. observed rows written %d; want %d", n, c.wantWritten)
			}
			if got := len(rows(t, dir)); got != c.wantRows {
				t.Fatalf("cause: the store holds the wrong number of rows for a recycled id: a reply in a spill was written again or a distinct response was folded into another. fix: read the writer's primary, current and legacy spill names (archived rows included) and merge by request identity and per-bucket maximum, never by profile or a time window. observed rows on disk %d; want %d", got, c.wantRows)
			}
		})
	}
}

// The recycled id's old row is the same profile's, so the old same-profile
// shortcut read it as this response and the cursor passed a response with no
// row of its own. The new response is written beside the old one, and the
// cursor only moves past a response whose row is on disk.
func TestARecycledIdOfTheSameProfileDoesNotSwallowTheRow(t *testing.T) {
	dir := stateHome(t)
	model := "claude-opus-5-5"
	other := newSidecar("sub", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	rec.timestamp = "2026-11-01T09:00:00+00:00"
	rec.complete = true
	if err := other.write(rec); err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("a recycled id of the same profile lost this response: %d", n)
	}
	all := rows(t, dir)
	if len(all) != 2 {
		t.Fatalf("rows = %d, want 2: %v", len(all), all)
	}
	if !strings.Contains(strings.Join(all, "\n"), `"input_tokens":10`) {
		t.Fatalf("the new response's row is not on disk: %v", all)
	}
	// The cursor passed the response only because its row landed: a second pass
	// writes nothing and adds nothing.
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 0 {
		t.Fatalf("second pass wrote %d rows", n)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}
}

// reportOutput is what the report prints for the window, captured from stdout.
func reportOutput(t *testing.T, days float64) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		io.Copy(&b, r)
		done <- b.String()
	}()
	report(days)
	os.Stdout = old
	w.Close()
	out := <-done
	r.Close()
	return out
}

// A windowed report reads the day folders its window touches and the rows a
// pre-shard store still holds flat, never a folder outside the window: the day
// folder is the index that keeps a time-window read from opening every row ever
// written (#227).
func TestAWindowedReportReadsTheDayFoldersItTouches(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	row := func(name, folder, task string, stamped time.Time, cost string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, folder), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := `{"response_id":"` + name + `"`
		if task != "" {
			raw += `,"task":"` + task + `"`
		}
		raw += `,"served_model":"sonnet-x","timestamp":"` +
			stamped.Format(time.RFC3339Nano) + `","usage":{"input_tokens":5,"cost":` + cost +
			`},"complete":true}`
		if err := os.WriteFile(filepath.Join(dir, folder, name+".json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	today, old := now.Format("2006-01-02"), now.AddDate(0, 0, -3).Format("2006-01-02")
	row("sharded", today, "", now.Add(-30*time.Minute), "2") // in the window, in its day folder
	row("flat", "", "", now.Add(-20*time.Minute), "3")       // in the window, still flat
	row("before", old, "", now.Add(-72*time.Hour), "5")
	if out := reportOutput(t, 1); !strings.Contains(out, "total spend $5.00") {
		t.Fatalf("the report did not read its window's day folders beside the flat rows: %s", out)
	}
	// A task named by a verdict in the window keeps its whole-task cost: its
	// row before the window lives in an older folder, and the task read still
	// reaches it while a run with no verdict opens only its window.
	row("task-old", old, "t", now.Add(-72*time.Hour), "5")
	row("task-new", today, "t", now.Add(-20*time.Minute), "1")
	outcomes := `{"task":"t","outcome":"accepted","timestamp":"` + now.Format(time.RFC3339) + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(paths.StateDir(), "outcomes.jsonl"), []byte(outcomes), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := reportOutput(t, 1); !strings.Contains(out, "  accepted 1  $6.00/task") {
		t.Fatalf("a task report lost the task's pre-window usage: %s", out)
	}
}

// A response the store holds under two names (the flat copy and the day
// folder's, left by a move that stopped halfway) is one response: the report
// counts it once, while a recycled id's other turn at the same stamp is still
// its own response (#298).
func TestAResponseInBothStoresIsCountedOnce(t *testing.T) {
	dir := stateHome(t)
	now := time.Now().UTC()
	today := filepath.Join(dir, now.Format("2006-01-02"))
	if err := os.MkdirAll(today, 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-30 * time.Minute).Format(time.RFC3339Nano)
	body := func(turn, cost string) []byte {
		return []byte(`{"schema":1,"response_id":"resp_1","turn_id":"` + turn + `","served_model":"sonnet-x","timestamp":"` +
			stamp + `","usage":{"input_tokens":5,"cost":` + cost + `},"complete":true}`)
	}
	for _, path := range []string{filepath.Join(dir, "resp_1.json"), filepath.Join(today, "resp_1.json")} {
		if err := os.WriteFile(path, body("turn_a", "2"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(today, "resp_1.turn_b.json"), body("turn_b", "3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := reportOutput(t, 1); !strings.Contains(out, "total spend $5.00") {
		t.Fatalf("a response in both stores was not counted exactly once: %s", out)
	}
}

// A row a concurrent move relocates between the report's listing and its opens
// — the link into the day folder, then the flat name's remove, as the
// background move every adapter start runs does — still reaches the totals:
// the flat rows are read before the day folders are listed, so one of the two
// reads holds the row (#537).
func TestAReportCountsARowAMoveRelocatesAfterItsListing(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	stamp := now.Add(-30 * time.Minute).Format(time.RFC3339Nano)
	flat := filepath.Join(dir, "resp_1.json")
	body := `{"response_id":"resp_1","served_model":"sonnet-x","timestamp":"` + stamp +
		`","usage":{"input_tokens":5,"cost":7},"complete":true}`
	if err := os.WriteFile(flat, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// The move's relocation lands between the listing and the opens: the
	// day-folder name is linked, then the flat name removed.
	day := filepath.Join(dir, now.Format("2006-01-02"), "resp_1.json")
	old := rowsListed
	rowsListed = func() {
		if err := os.MkdirAll(filepath.Dir(day), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(flat, day); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(flat); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { rowsListed = old })
	if out := reportOutput(t, 1); !strings.Contains(out, "total spend $7.00") {
		t.Fatalf("kind 58: a row a concurrent move relocated between the listing and the opens was lost (observed %q, want total spend $7.00): the report listed both stores' names in one snapshot and opened those paths afterwards, so a flat row whose day link landed after the listing and whose flat name the move then removed was read from neither name; repair: read the flat rows before listing the day folders, so whichever moment between the two reads the move lands in, one of the reads holds the row", out)
	}
}

// A row a concurrent move relocates after the report has read it — the link
// into the day folder, then the flat name's remove, landing between the flat
// reads and the day folders' listing, as the background move every adapter
// start runs does — is one response, not two: the flat read counted it and the
// day listing holds it again, and a row with no response id is named by the
// file it was read from, the move's two names being hardlinks to one file, so
// the two reads count it once (#537).
func TestAReportCountsOnceARowAMoveRelocatesAfterItsRead(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	stamp := now.Add(-30 * time.Minute).Format(time.RFC3339Nano)
	flat := filepath.Join(dir, "resp_1.json")
	body := `{"served_model":"sonnet-x","timestamp":"` + stamp +
		`","usage":{"input_tokens":5,"cost":7},"complete":true}`
	if err := os.WriteFile(flat, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// The move's relocation lands after the flat reads: the row was counted
	// from its flat name, the day-folder name is linked, the flat name removed.
	day := filepath.Join(dir, now.Format("2006-01-02"), "resp_1.json")
	old := flatRowsRead
	flatRowsRead = func() {
		if err := os.MkdirAll(filepath.Dir(day), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(flat, day); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(flat); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { flatRowsRead = old })
	if out := reportOutput(t, 1); !strings.Contains(out, "total spend $7.00") {
		t.Fatalf("kind 58: a row a concurrent move relocated after its read was not counted exactly once (observed %q, want total spend $7.00): the flat read counted it and the move's day link then exposed the same id-less row under a second name, so a reader keyed by name counts it twice; repair: name an id-less row by the file it was read from — the move's two names are hardlinks to one file — so the two reads count it once", out)
	}
}

// Two row files with no response id and byte-identical contents are two rows,
// not one: the report names an id-less row by the file it read, and only the
// move's two names for one row — hardlinks — share a file (#537).
func TestAReportCountsIdlessTwinRowFilesApart(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339Nano)
	body := `{"served_model":"sonnet-x","timestamp":"` + stamp +
		`","usage":{"input_tokens":5,"cost":7},"complete":true}`
	for _, name := range []string{"a.json", "b.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out := reportOutput(t, 1); !strings.Contains(out, "total spend $14.00") {
		t.Fatalf("two id-less row files with the same bytes were not counted apart: %s", out)
	}
}

// The report's by-model column strips the window marker with the one strip
// every surface gives a model id: a row served under the marker's other case
// — which an exact TrimSuffix kept — is the bare id's line, so the same saved
// model is one model wherever it is named (#539).
func TestTheReportsModelColumnStripsTheMarkersOtherCase(t *testing.T) {
	dir := stateHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339Nano)
	raw := `{"response_id":"m1","served_model":"claude-opus-5-5[1M]","timestamp":"` +
		stamp + `","usage":{"input_tokens":5,"cost":2},"complete":true}`
	if err := os.WriteFile(filepath.Join(dir, "m1.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out := reportOutput(t, 1)
	if !strings.Contains(out, "  claude-opus-5-5  $2.00") || strings.Contains(out, "[1M]") {
		t.Fatalf("the by-model column did not strip the marker's other case: %s", out)
	}
}

// looseDayRows is the test oracle for the store's loose day rows, read
// through the report's live reader rather than a copy of its rules: every
// folder paths.DayNames — the store's one day walk, which the report and
// quota reads take too — lists for the window [since, now] (a zero since
// reads every day folder) is read by readUsageDay, and each row whose bytes
// came from a folder file, not the day's hash-bound archive, is named. The
// walk's window and calendar rule decide the folders; readUsageDay decides
// which loose files are rows and which — like the atomic writer's in-flight
// tmp — it never reads. Nothing here filters a second time.
func looseDayRows(t *testing.T, base string, since, now time.Time) []string {
	t.Helper()
	first, last := since.UTC().Format(paths.DayLayout), now.UTC().Format(paths.DayLayout)
	var out []string
	for _, name := range paths.DayNames(base, first, last) {
		rows, err := readUsageDay(filepath.Join(base, name))
		if err != nil {
			t.Fatalf("readUsageDay(%s): %v", name, err)
		}
		for _, row := range rows {
			if row.file.archive == "" {
				out = append(out, filepath.Join(base, name, row.Name))
			}
		}
	}
	return out
}

// The store's row files a windowed read takes: the flat rows plus the day
// folders whose day falls inside it, and nothing else — an older day folder, a
// newer one, a folder that is no day shard, the atomic writer's in-flight tmp.
func TestAWindowedReadTakesTheFlatRowsAndTheDayFoldersItTouches(t *testing.T) {
	base := t.TempDir()
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inWindow := write(filepath.Join("2026-11-08", "a.json"))
	write(filepath.Join("2026-11-08", "tmp492.tmp")) // the atomic writer's in-flight name
	write(filepath.Join("2026-11-05", "b.json"))     // a day before the window
	write(filepath.Join("2026-11-20", "c.json"))     // a day after it
	write(filepath.Join("not-a-day", "d.json"))      // a folder that is no day shard
	flat := write("e.json")
	since := time.Date(2026, 11, 7, 18, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC)
	if got := flatRowFiles(base); len(got) != 1 || got[0] != flat {
		t.Fatalf("flatRowFiles = %v, want [%s]", got, flat)
	}
	if got := looseDayRows(t, base, since, now); len(got) != 1 || got[0] != inWindow {
		t.Fatalf("looseDayRows = %v, want [%s]", got, inWindow)
	}
}

// A folder named the way a day folder is named, but for no calendar date —
// 2026 has no February 30th — is not the store's day. The window's real days
// sit either side of such a name, and the report's walk rules it out the way
// quota's does: one day-name rule answers both (#546).
func TestAWindowedReadRulesOutAFolderThatIsNoCalendarDate(t *testing.T) {
	base := t.TempDir()
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	first := write(filepath.Join("2026-02-28", "a.json"))
	write(filepath.Join("2026-02-30", "c.json")) // a day's shape, but no day of any year
	last := write(filepath.Join("2026-03-01", "b.json"))
	since := time.Date(2026, 2, 28, 18, 0, 0, 0, time.UTC)
	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	got := looseDayRows(t, base, since, now)
	if len(got) != 2 || got[0] != first || got[1] != last {
		t.Fatalf("looseDayRows = %v, want [%s %s]", got, first, last)
	}
}

// When another turn holds the primary name, the relaying adapter's row for this
// response lands in a spill — a name the hook cannot derive from the id. The
// hook must still find it, or the response is counted twice and the report sums
// both rows.
func TestAReplyTheAdapterSpilledIsNotWrittenAgain(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	// An old session of the same route still holds the primary for the id.
	old := newSidecar("gw", "adapter")
	old.prices = CachedOwnedPriceBook("anthropic")
	rec := old.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	rec.timestamp = "2026-11-01T09:00:00+00:00"
	rec.complete = true
	if err := old.write(rec); err != nil {
		t.Fatal(err)
	}
	// The adapter relaying this session's traffic writes the same response to a
	// spill, stamped when the turn began.
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec = relay.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	if err := relay.write(rec); err != nil {
		t.Fatal(err)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("setup rows = %d, want 2: %v", got, rows(t, dir))
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 0 {
		t.Fatalf("cause: the hook scanned only the primary name while the adapter's reply sat in a spill, so it wrote the same response a second time. fix: read the writer's primary, current and legacy spill names and match the request by identity and its counts, never by profile or a time window. observed rows written %d; want 0", n)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("cause: the store holds one row per writer instead of one per response, because the hook did not find the adapter's spill. fix: read the writer's primary, current and legacy spill names and dedupe by request identity, never by profile or a time window. observed rows: %v; want 2", rows(t, dir))
	}
	if out := reportOutput(t, 3650); !strings.Contains(out, "over 2 rows") {
		t.Fatalf("cause: the same response is stored twice, so the report sums both rows. fix: make the hook find the writer's spill by request identity and merge by bucket, so one row holds the response. report output: %s", out)
	}
}

// A build before #633 named a spill by the hash of the joined <response
// id>.<turn id> key, a name no reader of the new shape can derive. A re-read of
// that response must still find the row the old build spilled, or the hook
// writes its own and every report and quota sums the response twice (2026-11-17).
func TestAReplySpilledBeforeTheRenameIsStillFound(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	// Another turn holds the primary name in the day folder the reply falls in.
	held := newSidecar("gw", "adapter")
	held.prices = CachedOwnedPriceBook("anthropic")
	primary := held.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	primary.timestamp = "2026-11-05T08:00:00+00:00"
	primary.complete = true
	if err := held.write(primary); err != nil {
		t.Fatal(err)
	}
	// The relaying adapter spilled this session's reply, as the old build did.
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec := relay.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	old := filepath.Join(dir, "2026-11-05", rowFileName("resp_1."+rec.turnID))
	if err := os.WriteFile(old, relay.row(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 0 {
		t.Fatalf("cause: the hook read only the #633 spill names and missed the row a build before #633 spilled under the joined-key hash, so it wrote the response again. fix: read the writer's primary, current and legacy spill names with request identity, archived rows included, instead of deriving only the current name. observed rows written %d; want 0", n)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("cause: a reply spilled under the pre-#633 name was not found, so the hook wrote a second row beside it. fix: read the writer's primary, current and legacy spill names and merge by request identity, archived rows included. observed rows: %v; want 2", rows(t, dir))
	}
	if out := reportOutput(t, 3650); !strings.Contains(out, "over 2 rows") {
		t.Fatalf("cause: the same response is stored under an old and a new spill name, so the report sums both rows. fix: have the reader find the pre-#633 spill by request identity and merge by bucket. report output: %s", out)
	}
}

// The sidecar writer JSON-escapes a non-ASCII response id, so the row on disk
// carries `resp_\u00e9`, not the decoded id. Replay must still find the old
// spill by its decoded identity, write no row, and report the two original
// rows once.
func TestAReplySpilledBeforeTheRenameWithEscapedIDIsStillFound(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	const responseID = "resp_é"
	held := newSidecar("gw", "adapter")
	held.prices = CachedOwnedPriceBook("anthropic")
	primary := held.start(responseID, nil, &model, usageRow{{"input_tokens", []byte("7")}})
	primary.timestamp = "2026-11-05T08:00:00+00:00"
	primary.complete = true
	if err := held.write(primary); err != nil {
		t.Fatal(err)
	}
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec := relay.start(responseID, nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	old := filepath.Join(dir, "2026-11-05", rowFileName(responseID+"."+rec.turnID))
	if err := os.WriteFile(old, relay.row(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", responseID, model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 0 {
		t.Fatalf("cause: the hook compared raw row bytes against the decoded response id and missed the writer-escaped pre-#633 spill, so it wrote the response again. fix: recognize the historical receipt by its decoded top-level response_id and let sameResponse decide the turn. observed rows written %d; want 0", n)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("cause: a writer-escaped historical spill was not found, so the hook wrote a second row beside it. observed rows: %v; want 2", rows(t, dir))
	}
	if out := reportOutput(t, 3650); !strings.Contains(out, "over 2 rows") {
		t.Fatalf("the report summed the escaped historical spill twice: %s", out)
	}
}

// The lowest-layer collision check recognizes a historical receipt by the
// response identity its content carries, not only by the name the current
// writer generates, while a current-shaped receipt is still found by its name
// and a genuinely different turn is never coalesced into this response.
func TestCollisionIdentityFindsHistoricalReceiptByContent(t *testing.T) {
	hook := newSidecar("codex", "anthropic")
	relayRoute := newSidecar("gw", "adapter").routeID
	const timestamp = "2026-11-05T10:00:00+00:00"
	historicalName := strings.Repeat("a", 64) + ".json"
	currentName := spillFileName("resp_1", "resp_1.turn_relay")
	cases := []struct {
		name, spillName, spillInput string
		want                        bool
	}{
		{"a historical receipt is found by its response identity", historicalName, "10", true},
		{"a current-shape receipt is still found by its name", currentName, "10", true},
		{"a current-shape receipt of a different turn is not coalesced", currentName, "11", false},
		{"a historical receipt of a different turn is not coalesced", historicalName, "11", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			day := filepath.Join(t.TempDir(), "2026-11-05")
			if err := os.MkdirAll(day, 0o700); err != nil {
				t.Fatal(err)
			}
			row := func(id, turn, route, ts, input string) []byte {
				return []byte(fmt.Sprintf(`{"schema":1,"response_id":%q,"turn_id":%q,"route_id":%q,"timestamp":%q,"usage":{"input_tokens":%s},"complete":true}`,
					id, turn, route, ts, input))
			}
			// Another turn holds the primary name.
			if err := os.WriteFile(filepath.Join(day, rowFileName("resp_1")),
				row("resp_1", "turn_held", relayRoute, "2026-11-05T08:00:00+00:00", "7"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(day, c.spillName),
				row("resp_1", "turn_relay", relayRoute, "2026-11-05T09:50:00+00:00", c.spillInput), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := spillHolds(day, "resp_1", hook.routeID, "turn_hook", timestamp,
				usageRow{{"input_tokens", []byte("10")}})
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("cause: the collision scan trusted only the currently generated spill name or coalesced a distinct turn by response id alone. fix: on a held-primary miss, find a historical receipt by its content/response identity and let sameResponse decide the turn. observed spillHolds = %v; want %v", got, c.want)
			}
		})
	}
}

// The receipt writer JSON-escapes non-ASCII response ids (`\u00e9`), so the
// decoded id does not appear in the row's bytes. The collision scan reads the
// top-level response_id as JSON text, in a live folder and an archived day, and
// still lets sameResponse reject another turn's receipt.
func TestCollisionIdentityDecodesEscapedResponseID(t *testing.T) {
	const responseID = "resp_é"
	hook := newSidecar("codex", "anthropic")
	relayRoute := newSidecar("gw", "adapter").routeID
	const timestamp = "2026-11-05T10:00:00+00:00"
	historicalName := strings.Repeat("a", 64) + ".json"
	row := func(turn, ts, input string) []byte {
		return []byte(fmt.Sprintf(`{"schema":1,"response_id":"resp_\u00e9","turn_id":%q,"route_id":%q,"timestamp":%q,"usage":{"input_tokens":%s},"complete":true}`,
			turn, relayRoute, ts, input))
	}
	cases := []struct {
		name, mode, input string
		want              bool
	}{
		{"a live historical receipt is decoded by its response identity", "live", "10", true},
		{"a live historical receipt of another turn is not coalesced", "live", "11", false},
		{"an archived historical receipt is decoded by its response identity", "archive", "10", true},
		{"an archived historical receipt of another turn is not coalesced", "archive", "11", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			day := filepath.Join(base, "2026-11-05")
			archived := []paths.UsageArchiveRow{
				{Name: rowFileName(responseID), MTimeNS: 1,
					Data: row("turn_held", "2026-11-05T08:00:00+00:00", "7")},
				{Name: historicalName, MTimeNS: 2,
					Data: row("turn_relay", "2026-11-05T09:50:00+00:00", c.input)},
			}
			sort.Slice(archived, func(i, j int) bool { return archived[i].Name < archived[j].Name })
			if c.mode == "live" {
				if err := os.MkdirAll(day, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, r := range archived {
					if err := os.WriteFile(filepath.Join(day, r.Name), r.Data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			} else if err := writeUsageArchiveWithPrevious(day+".jsonl", archived, nil); err != nil {
				t.Fatal(err)
			}
			got, err := spillHolds(day, responseID, hook.routeID, "turn_hook", timestamp,
				usageRow{{"input_tokens", []byte("10")}})
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("cause: the collision scan compared the raw row bytes against the decoded response id, missing a writer-escaped id, or coalesced a distinct turn. fix: read the top-level response_id as JSON text and let sameResponse decide the turn. observed spillHolds = %v; want %v", got, c.want)
			}
		})
	}
}

// namesResponse is the shared cheap filter in the archive scan, the live
// historical spill scan and the archived-day redirect scan. It must recognize
// a receipt by its decoded top-level response_id, including writer-escaped ids,
// without matching a substring in another field or a nested object.
func TestNamesResponseReadsDecodedIdentity(t *testing.T) {
	cases := []struct {
		name, row, id string
		want          bool
	}{
		{"writer-escaped non-ASCII id", `{"response_id":"resp_\u00e9"}`, "resp_é", true},
		{"writer-escaped surrogate pair id", `{"response_id":"resp_\ud83d\ude00"}`, "resp_😀", true},
		{"raw non-ASCII id", `{"response_id":"resp_é"}`, "resp_é", true},
		{"escaped key and value decode", `{"\u0072esponse_id":"resp\u005f1"}`, "resp_1", true},
		{"a substring in another member is not an identity match", `{"response_id":"other","profile":"resp_1"}`, "resp_1", false},
		{"a nested response_id is not the top-level identity", `{"turn":{"response_id":"resp_1"}}`, "resp_1", false},
		{"the last duplicate response_id decides a match", `{"response_id":"resp_1","response_id":"resp_\u00e9"}`, "resp_é", true},
		{"an earlier duplicate is superseded", `{"response_id":"resp_\u00e9","response_id":"resp_1"}`, "resp_é", false},
		{"a non-string response_id is not an id", `{"response_id":1}`, "1", false},
		{"a malformed object is not a match", `{"response_id":"resp_1"`, "resp_1", false},
		{"a trailing comma is not a valid object", `{"response_id":"resp_1",}`, "resp_1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := namesResponse([]byte(c.row), c.id); got != c.want {
				t.Fatalf("cause: namesResponse did not read the decoded top-level response_id, or matched outside that member. fix: scan top-level members and decode the last response_id value. observed namesResponse = %v; want %v", got, c.want)
			}
		})
	}
}

// A clock rewind or re-stamped write redirects into the archived day carrying
// the response's row. That redirect scan must recognize a writer-escaped
// response id by its decoded identity like the collision and archive scans.
func TestWriteUsageRowRedirectsEscapedResponseID(t *testing.T) {
	base := stateHome(t)
	now := time.Now().UTC()
	today := now.Format(paths.DayLayout)
	old := now.AddDate(0, 0, -3)
	oldStamp := old.Format(paths.DayLayout) + "T10:00:00+00:00"
	const responseID = "resp_é"
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	archived := []paths.UsageArchiveRow{{
		Name: rowFileName(responseID), MTimeNS: 10,
		Data: []byte(`{"schema":1,"response_id":"resp_\u00e9","turn_id":"same-turn","route_id":"r","timestamp":"` + oldStamp + `","usage":{"cost":1}}`),
	}}
	if err := writeUsageArchiveWithPrevious(filepath.Join(base, today+".jsonl"), archived, nil); err != nil {
		t.Fatal(err)
	}
	written, err := writeUsageRow("sub", "", responseID, "m", today+"T00:00:01+00:00", "", "same-turn",
		usageRow{{"input_tokens", []byte("2")}})
	if err != nil || !written {
		t.Fatalf("writeUsageRow = %v, %v; want true, nil", written, err)
	}
	if got := rowFilesOf(filepath.Join(base, old.Format(paths.DayLayout))); len(got) != 1 {
		t.Fatalf("cause: the archived-day redirect scan missed the writer-escaped response id, so the row stayed on today instead of the archived day. fix: match the decoded response_id member. old-day rows = %v; want one", got)
	}
	if got := rowFilesOf(filepath.Join(base, today)); len(got) != 0 {
		t.Fatalf("redirected write left rows on today: %v", got)
	}
}

// #642's compaction copies a row's name into the day's archive, and a spill a
// build before #633 wrote is still spelled under the joined key's hash there,
// and the relay's turn is not the reader's to name. The held+miss scan must
// still find it by the response id the row carries, or a re-read writes a
// second row and every report sums the response twice (2026-11-17).
func TestAnOldSpillInAnArchivedDayIsStillFound(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	day := time.Now().UTC().AddDate(0, 0, -3).Format(paths.DayLayout)
	stamp := day + "T08:00:00+00:00"
	// Another turn holds the primary when the day is compacted.
	held := newSidecar("gw", "adapter")
	held.prices = CachedOwnedPriceBook("anthropic")
	primary := held.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	primary.timestamp = stamp
	primary.complete = true
	if err := held.write(primary); err != nil {
		t.Fatal(err)
	}
	// The relaying adapter spilled this session's reply, as the old build did.
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec := relay.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = stamp
	rec.complete = true
	old := filepath.Join(dir, day, rowFileName("resp_1."+rec.turnID))
	if err := os.WriteFile(old, relay.row(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := CompactUsage(dir, time.Now(), 1); err != nil || n != 1 {
		t.Fatalf("compaction = %d, %v", n, err)
	}
	archive := filepath.Join(dir, day+".jsonl")
	before, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, day+"T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 0 {
		t.Fatalf("cause: the hook read only the primary and current spill names, missing the old-name spill the archive still holds, so it wrote the response again. fix: read the writer's primary, current and legacy spill names, archived rows included, and match the request by identity. observed rows written %d; want 0", n)
	}
	if got := len(rowFilesOf(dir)); got != 0 {
		t.Fatalf("cause: the hook wrote row files beside an archive that already holds the response, because it did not find the archived spill. fix: read primary, current and legacy spill names in every day folder and the archive, matching request identity and merging by bucket. observed %d row files; want 0", got)
	}
	if after, err := os.ReadFile(archive); err != nil || string(before) != string(after) {
		t.Fatalf("cause: the hook re-wrote or re-filed an archived row it should only read. fix: leave the hash-verified archive untouched; find the response there by request identity instead of writing a new row. archive read: %v", err)
	}
	if out := reportOutput(t, 3650); !strings.Contains(out, "over 2 rows") {
		t.Fatalf("cause: the same response is held in the archive and a second row, so the report sums both. fix: find the archived spill by request identity and merge by bucket. report output: %s", out)
	}
}

// A spill exists only while its primary is held: the sidecar claims the primary
// first, and nothing removes a primary. With no primary there is no row to
// match, so the hook must read that one name and move on — an orphan spill
// beside a new response's id must not suppress it, and a new response must not
// send the hook reading every row ever written.
func TestANewResponseReadsOnlyItsPrimary(t *testing.T) {
	dir := stateHome(t)
	model := "claude-opus-5-5"
	other := newSidecar("gw", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The name the sidecar gives a spill, with no primary beside it.
	spill := filepath.Join(dir, spillFileName("resp_1", "resp_1."+rec.turnID))
	if err := os.WriteFile(spill, other.row(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeTranscript(t, transcriptLine("u1", "resp_1", model, "2026-11-05T10:00:00Z",
		`{"input_tokens":10,"output_tokens":25}`))
	if n := recordTranscript(context.Background(), "codex", "anthropic", path); n != 1 {
		t.Fatalf("a spill with no primary suppressed the response: %d", n)
	}
	if got := len(rows(t, dir)); got != 2 {
		t.Fatalf("rows = %d, want 2: %v", got, rows(t, dir))
	}
}

// #635: the spill scan cached each folder's names for the life of the process,
// so a spill the relay adds while a pass runs cannot be found, and the miss is
// permanent: the pass that misses a spill writes its own row and moves the
// cursor past the response, and no later pass re-reads it.
func TestASpillAddedBetweenTwoScansIsFound(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	hook := newSidecar("codex", "transcript")
	usage := usageRow{{"input_tokens", []byte("10")}}
	timestamp := "2026-11-05T10:00:00+00:00"
	// Another route holds this id's primary, so the scan for our row runs.
	other := newSidecar("gw", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	rec.timestamp = "2026-11-05T09:00:00+00:00"
	rec.complete = true
	if err := other.write(rec); err != nil {
		t.Fatal(err)
	}
	// The first scan: the relay has not spilled this response yet.
	if held, err := recordedElsewhere("resp_1", hook.routeID, "turn_hook", timestamp, usage); held || err != nil {
		t.Fatalf("first scan = %v, %v: want false, the spill has not landed", held, err)
	}
	// The relay spills this response mid-pass: its primary is held, so the
	// write claims a spill name beside it.
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec = relay.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	if err := relay.write(rec); err != nil {
		t.Fatal(err)
	}
	// The second scan lists the same folder again. The first scan's listing
	// predates the spill; if the pass answers from it, the hook writes a
	// second row for this response and the cursor moves on.
	if held, err := recordedElsewhere("resp_1", hook.routeID, "turn_hook", timestamp, usage); !held || err != nil {
		t.Fatalf("kind 58: the spill the relay added between two scans was missed (observed held=%v err=%v, want true, nil): the first scan's cached listing predates the spill and the second scan answered no from it, so the hook writes its own row and advances the cursor past the response — a permanent duplicate; repair: a cached listing may answer yes but never no — re-list before returning a cached miss", held, err)
	}
}

// #635 (the merge gate's reproduction): the first scan's cached listing already
// holds a spill — the relay's row for a different request under this id, whose
// input counts differ, so it never matches. The glob is not empty, so a scan
// that re-lists only an empty glob reads just that stale row again: when the
// relay lands our own spill in between, the second scan still answers no
// spill, and the hook writes a duplicate whose cursor never comes back. A
// cached listing may answer yes; a no must come from a listing taken now.
func TestACachedSpillThatIsNotOursIsCheckedAgainstAFreshListing(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	model := "claude-opus-5-5"
	hook := newSidecar("codex", "transcript")
	usage := usageRow{{"input_tokens", []byte("10")}}
	timestamp := "2026-11-05T10:00:00+00:00"
	// Another route holds this id's primary, so the scan for our row runs.
	other := newSidecar("gw", "adapter")
	other.prices = CachedOwnedPriceBook("anthropic")
	rec := other.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("7")}})
	rec.timestamp = "2026-11-05T09:00:00+00:00"
	rec.complete = true
	if err := other.write(rec); err != nil {
		t.Fatal(err)
	}
	// The relay has already spilled another request under this id: same
	// response id, different input counts, so it is a candidate that will not
	// match and the first scan's cached glob is not empty.
	older := newSidecar("gw", "adapter")
	older.prices = CachedOwnedPriceBook("anthropic")
	rec = older.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("8")}})
	rec.timestamp = "2026-11-05T09:00:00+00:00"
	rec.complete = true
	if err := older.write(rec); err != nil {
		t.Fatal(err)
	}
	// The first scan: the other request's spill is there, ours is not.
	if held, err := recordedElsewhere("resp_1", hook.routeID, "turn_hook", timestamp, usage); held || err != nil {
		t.Fatalf("first scan = %v, %v: want false, only the other row is there", held, err)
	}
	// The relay spills this response mid-pass, beside the stale spill.
	relay := newSidecar("gw", "adapter")
	relay.prices = CachedOwnedPriceBook("anthropic")
	rec = relay.start("resp_1", nil, &model, usageRow{{"input_tokens", []byte("10")}})
	rec.timestamp = "2026-11-05T09:50:00+00:00"
	rec.complete = true
	if err := relay.write(rec); err != nil {
		t.Fatal(err)
	}
	// The second scan's cached listing predates this spill and holds only the
	// non-matching one; answering from it leaves the hook writing a second row.
	if held, err := recordedElsewhere("resp_1", hook.routeID, "turn_hook", timestamp, usage); !held || err != nil {
		t.Fatalf("kind 58: the spill the relay added beside a cached nonmatching spill was missed (observed held=%v err=%v, want true, nil): the cached listing was not empty, so a scan that re-lists only an empty glob trusted it and answered no, and the hook writes a second row for the response and advances the cursor past it — a permanent duplicate; repair: a cached listing can prove a matching spill exists but cannot prove absence — re-list before returning a cached miss", held, err)
	}
}

// #635: the spill prefix is the primary's stem plus a dot, which the primary's
// own name also starts with. The scan the glob replaced skipped the primary by
// name, and its caller reads the primary itself: a scan that returns it too
// re-reads the primary once per scanned response.
func TestTheSpillScanNeverReReadsThePrimary(t *testing.T) {
	day, primaryName, spillName := seedSpillDay(t)
	rows, err := usageRowsFor(day, "resp_1", "turn_hook", true)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	seen := 0
	for _, row := range rows {
		names = append(names, row.Name)
		if row.Name == primaryName {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("kind 58: the spill scan read the primary %d times, want once (names %v): the spill prefix is the primary's stem plus a dot, so the primary's own name matches it and the scan returned it to a caller that already reads it; repair: exclude the exact primary name from the spill scan", seen, names)
	}
	if len(names) != 2 {
		t.Fatalf("kind 58: the scan = %v, want exactly the primary and %s: the prefix matches the primary's own name, so a scan that drops names by prefix rather than by the exact primary name misnames the folder's rows; repair: exclude only the exact primary name from the spill scan", names, spillName)
	}
}

// #635: one transient listing failure used to be stored as the folder's
// contents for the life of the process — the failed ReadDir's empty answer was
// cached — so every spill in that folder was invisible for the rest of the
// pass: the caller must not remember the miss (#538).
func TestAFailedListingIsNotRemembered(t *testing.T) {
	day, primaryName, spillName := seedSpillDay(t)
	failing := true
	orig := listDir
	t.Cleanup(func() { listDir = orig })
	listDir = func(name string) ([]os.DirEntry, error) {
		if failing {
			failing = false
			return nil, errors.New("emfile: too many open files")
		}
		return os.ReadDir(name)
	}
	prefix := strings.TrimSuffix(primaryName, ".json") + "."
	if got := spillsIn(day, prefix, primaryName); len(got) != 0 {
		t.Fatalf("kind 58: a failed listing returned spills %v, want none: the first ReadDir failed, and names from a listing that failed cannot answer for the folder now; repair: surface the failure and drop the cached names", got)
	}
	for _, path := range spillsIn(day, prefix, primaryName) {
		if filepath.Base(path) == spillName {
			return
		}
	}
	t.Fatalf("kind 58: a transient listing failure was remembered as the folder's contents, so the spill %s stayed hidden: one failed ReadDir must not hide every spill for the life of the process — the caller must not remember the miss; repair: drop the failed listing so the next call lists the folder again", spillName)
}

func TestMaxUsageKeepsTheLargerNumberPerKey(t *testing.T) {
	a := usageRow{
		{"input_tokens", []byte("10")},
		{"output_tokens", []byte("5")},
		{"cache_creation", []byte(`{"ephemeral_5m_input_tokens":7}`)},
	}
	b := usageRow{
		{"output_tokens", []byte("25")},
		{"cache_read_input_tokens", []byte("3")},
		{"cache_creation", []byte(`{"ephemeral_5m_input_tokens":9}`)},
	}
	got := maxUsage(a, b)
	want := `{"input_tokens":10,"output_tokens":25,"cache_creation":{"ephemeral_5m_input_tokens":9},"cache_read_input_tokens":3}`
	if string(got.json()) != want {
		t.Fatalf("maxUsage = %s, want %s", got.json(), want)
	}
	// Neither input is modified.
	if string(a[1].raw) != "5" || string(a[2].raw) != `{"ephemeral_5m_input_tokens":7}` || len(b) != 3 {
		t.Fatalf("maxUsage mutated its inputs: %v %v", a, b)
	}
}

// Claude Code writes one transcript line per content block of a response, all
// with the same message.id and requestId: one response, one row.
func TestOneResponseSplitAcrossLinesIsOneRow(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_1", "thinking", `{"input_tokens":10,"output_tokens":25,"cache_read_input_tokens":0}`),
		blockLine("u2", "msg_1", "req_1", "text", `{"input_tokens":10,"output_tokens":25,"cache_read_input_tokens":0}`),
		blockLine("u3", "msg_1", "req_1", "tool_use", `{"input_tokens":10,"output_tokens":25,"cache_read_input_tokens":0}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("a three-block response wrote %d rows", n)
	}
	files := rowFilesOf(dir)
	if len(files) != 1 {
		t.Fatalf("spill files: %v", files)
	}
	usage := decodeRow(t, rows(t, dir)[0])["usage"].(map[string]any)
	// (10*4 + 25*20) / 1e6, once — not three times.
	if usage["input_tokens"] != float64(10) || usage["output_tokens"] != float64(25) || usage["estimated_cost"] != 0.00054 {
		t.Fatalf("%v", usage)
	}
}

func TestSplitResponseKeepsTheLargestUsage(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_1", "thinking", `{"input_tokens":10,"output_tokens":1}`),
		blockLine("u2", "msg_1", "req_1", "text", `{"input_tokens":10,"output_tokens":25}`),
		blockLine("u3", "msg_1", "req_1", "tool_use", `{"input_tokens":10,"output_tokens":7}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("%d", n)
	}
	usage := decodeRow(t, rows(t, dir)[0])["usage"].(map[string]any)
	if usage["output_tokens"] != float64(25) || usage["input_tokens"] != float64(10) {
		t.Fatalf("the row must carry the response's final counts: %v", usage)
	}
}

func TestTwoResponsesAreTwoRows(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_1", "text", `{"input_tokens":10,"output_tokens":25}`),
		blockLine("u2", "msg_1", "req_1", "tool_use", `{"input_tokens":10,"output_tokens":25}`),
		blockLine("u3", "msg_2", "req_2", "text", `{"input_tokens":3,"output_tokens":4}`),
		blockLine("u4", "msg_2", "req_2", "tool_use", `{"input_tokens":3,"output_tokens":4}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 2 {
		t.Fatalf("%d", n)
	}
	files := rowFilesOf(dir)
	if len(files) != 2 {
		t.Fatalf("spill files: %v", files)
	}
}

// A Stop may read the transcript before a response's last block landed: the
// next pass folds its line into the row the first one wrote.
func TestSplitResponseAcrossTwoPassesStaysOneRow(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "anthropic", map[string]price{"claude-opus-5-5": {Input: 4, Output: 20}})
	path := writeTranscript(t,
		blockLine("u1", "msg_1", "req_1", "thinking", `{"input_tokens":10,"output_tokens":25}`),
		blockLine("u2", "msg_1", "req_1", "text", `{"input_tokens":10,"output_tokens":25}`),
	)
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("first pass %d", n)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(blockLine("u3", "msg_1", "req_1", "tool_use", `{"input_tokens":10,"output_tokens":5}`))
	f.Close()
	if n := recordTranscript(context.Background(), "sub", "anthropic", path); n != 1 {
		t.Fatalf("the second pass wrote %d rows; it must rewrite its own", n)
	}
	files := rowFilesOf(dir)
	if len(files) != 1 {
		t.Fatalf("spill files: %v", files)
	}
	usage := decodeRow(t, rows(t, dir)[0])["usage"].(map[string]any)
	if usage["output_tokens"] != float64(25) || usage["input_tokens"] != float64(10) {
		t.Fatalf("a later pass must never shrink the row: %v", usage)
	}
}

// A transcript a launch resumes may be one no ccmorph hook ever read: created
// before this release, by native claude, or under a route that writes no rows.
// Its history was another profile's spend; only the turns this launch serves
// are its own, so SessionStart marks the file's end as the read position.
func TestAResumedTranscriptChargesOnlyTheNewTurns(t *testing.T) {
	dir := stateHome(t)
	now := time.Now().UTC()
	model := "claude-opus-5-5"
	path := writeTranscript(t, transcriptLine("u1", "msg_old", model, now.Add(-time.Hour).Format(time.RFC3339Nano),
		`{"input_tokens":1000,"output_tokens":500}`))
	start := `{"session_id":"s1","source":"resume","hook_event_name":"SessionStart","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(start)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if all := rows(t, dir); len(all) != 0 {
		t.Fatalf("SessionStart wrote rows: %v", all)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(transcriptLine("u2", "msg_new", model, now.Add(time.Minute).Format(time.RFC3339Nano),
		`{"input_tokens":10,"output_tokens":25}`))
	f.Close()
	stop := `{"session_id":"s1","hook_event_name":"Stop","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(stop)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	all := rows(t, dir)
	if len(all) != 1 || decodeRow(t, all[0])["response_id"] != "msg_new" {
		t.Fatalf("cause: a transcript with no cursor was read from offset 0, so its pre-launch history was charged to the resuming profile. fix: SessionStart records the transcript's end as the offset and its start stamp as Since; RecordTranscript reads only after that offset and skips lines stamped before Since. observed rows: %v", all)
	}
}

// A fork copies the history into a file this launch created, so the cursor's
// offset alone cannot tell old lines from new: the cursor's start time does.
func TestAForkedTranscriptsCopiedHistoryIsNotCharged(t *testing.T) {
	dir := stateHome(t)
	now := time.Now().UTC()
	model := "claude-opus-5-5"
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	start := `{"session_id":"s1","source":"resume","hook_event_name":"SessionStart","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(start)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if err := os.WriteFile(path, []byte(
		transcriptLine("u1", "msg_old", model, now.Add(-time.Hour).Format(time.RFC3339Nano), `{"input_tokens":1000,"output_tokens":500}`)+
			transcriptLine("u2", "msg_new", model, now.Add(time.Minute).Format(time.RFC3339Nano), `{"input_tokens":10,"output_tokens":25}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := `{"session_id":"s1","hook_event_name":"Stop","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(stop)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	all := rows(t, dir)
	if len(all) != 1 || decodeRow(t, all[0])["response_id"] != "msg_new" {
		t.Fatalf("cause: a fork copies history into a file created after SessionStart, so the offset alone cannot separate old lines from new and the copied history was charged. fix: record the start stamp with the offset and skip lines stamped before it, even in a file created after the mark. observed rows: %v", all)
	}
}

// A compact starts a new session file the launch was already reading, or
// resumes one it started after: an existing cursor is the read position, and
// SessionStart must not move it.
func TestSessionStartKeepsAnExistingCursor(t *testing.T) {
	dir := stateHome(t)
	now := time.Now().UTC()
	model := "claude-opus-5-5"
	path := writeTranscript(t, transcriptLine("u1", "msg_1", model, now.Add(-time.Minute).Format(time.RFC3339Nano),
		`{"input_tokens":10,"output_tokens":25}`))
	stop := `{"session_id":"s1","hook_event_name":"Stop","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(stop)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(transcriptLine("u2", "msg_2", model, now.Add(time.Minute).Format(time.RFC3339Nano),
		`{"input_tokens":3,"output_tokens":4}`))
	f.Close()
	start := `{"session_id":"s1","source":"compact","hook_event_name":"SessionStart","transcript_path":` + quote(path) + `}`
	if rc := UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(start)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	UsageRowMain([]string{"--profile", "sub", "--pricing", "anthropic"}, strings.NewReader(stop))
	if all := rows(t, dir); len(all) != 2 {
		t.Fatalf("cause: SessionStart moved a cursor an earlier pass had saved, losing the read position it had not consumed. fix: SessionStart leaves an existing cursor alone; only a transcript with no cursor gets the end offset and start stamp. observed rows: %v", all)
	}
}

func TestUsageRowMainReadsTheHookInput(t *testing.T) {
	dir := stateHome(t)
	seedOwnedPrices(t, dir, "any", map[string]price{"gpt-5.6-sol": {Input: 2, Output: 10}})
	path := writeTranscript(t, transcriptLine("u1", "resp_1", "gpt-5.6-sol", "2026-11-05T10:00:00Z",
		`{"input_tokens":1000,"output_tokens":500}`))
	in := `{"session_id":"s1","transcript_path":` + quote(path) + `,"hook_event_name":"Stop"}`
	if rc := UsageRowMain([]string{"--profile", "codex", "--pricing", "any"}, strings.NewReader(in)); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	row := decodeRow(t, rows(t, dir)[0])
	if row["profile"] != "codex" || row["served_model"] != "gpt-5.6-sol" {
		t.Fatalf("%v", row)
	}
	if row["usage"].(map[string]any)["estimated_cost"] != 0.007 {
		t.Fatalf("%v", row["usage"])
	}
	// Nothing to read is a quiet success: a hook must never fail a turn.
	if rc := UsageRowMain([]string{"--profile", "codex"}, strings.NewReader("{not json")); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if rc := UsageRowMain([]string{"--profile", "codex"}, strings.NewReader("")); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if rc := UsageRowMain([]string{"--profile=", "--pricing=any"}, strings.NewReader(in)); rc != 2 {
		t.Fatalf("an unnamed profile is a usage error, rc %d", rc)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A provider launch's hook passes --pricing any: every provider, not one named "any".
func TestOwnedPriceBookAnyMeansEveryProvider(t *testing.T) {
	api := []byte(`{"openai":{"npm":"@ai-sdk/openai","models":{"gpt-x":{"cost":{"input":2,"output":10}}}}}`)
	if got := newOwnedPriceBook("any").parse(api); got["gpt-x"].Input != 2 {
		t.Fatalf("any priced nothing: %v", got)
	}
	if got := newOwnedPriceBook("anthropic").parse(api); len(got) != 0 {
		t.Fatalf("a named provider priced another's model: %v", got)
	}
}

func TestRecordTranscriptCarriesAValidSessionIDOnly(t *testing.T) {
	dir := stateHome(t)
	line := func(id, sess string) string {
		return strings.Replace(transcriptLine("u-"+id, id, "m", "2026-11-05T10:00:00Z", `{"input_tokens":1}`),
			`{"type":"assistant",`, `{"type":"assistant","sessionId":"`+sess+`",`, 1)
	}
	path := writeTranscript(t, line("msg_ok", "sess-1"), line("msg_bad", "a b/c"))
	if n := recordTranscript(context.Background(), "sub", "", path); n != 2 {
		t.Fatalf("rows written %d", n)
	}
	for _, raw := range rows(t, dir) {
		row := decodeRow(t, raw)
		sess, has := row["session"]
		if (row["response_id"] == "msg_ok") != has || (has && sess != "sess-1") {
			t.Fatalf("%v", row)
		}
	}
}

// A pass the Stop hook's timeout stops mid-backlog keeps the rows it wrote: the
// checkpoint onStop writes sits before the row in flight, so the next pass
// starts there instead of rereading the whole transcript.
func TestRecordTranscriptCheckpointSkipsWrittenRows(t *testing.T) {
	stateHome(t)
	path := writeTranscript(t,
		transcriptLine("u1", "msg_1", "claude-opus-5-5", "2026-11-05T10:00:00Z", `{"input_tokens":1,"output_tokens":2}`),
		transcriptLine("u2", "msg_2", "claude-opus-5-5", "2026-11-05T10:00:01Z", `{"input_tokens":1,"output_tokens":2}`),
	)
	first, _ := os.ReadFile(path)
	firstLen := int64(strings.IndexByte(string(first), '\n') + 1)
	calls := 0
	writeRow = func(p, pr, id, m, ts, s, turn string, u usageRow) (bool, error) {
		if calls++; calls == 2 { // the hook is stopped while the second row is written
			cp := progress.Load()
			writeCursor(cp.path, cp.c)
			panic("stopped")
		}
		return writeUsageRow(p, pr, id, m, ts, s, turn, u)
	}
	t.Cleanup(func() { writeRow = writeUsageRow; progress.Store(nil) })
	func() {
		defer func() { _ = recover() }()
		recordTranscript(context.Background(), "sub", "anthropic", path)
	}()
	if c := readCursor(cursorFile(path)); c.Offset != firstLen {
		t.Fatalf("checkpoint %d, want %d (just past the written row)", c.Offset, firstLen)
	}
}

// A clock rewind can leave an archive on a day that is open again: when the
// hook re-stamps its write into the older day that archive's row carries, the
// target is compaction-eligible and the write must wait for the store's
// exclusive lock. Taken only for the original stamp, which the rewind made
// look open, the row is written and its earlier copies retired while a
// compaction may be unlinking that very name — fresh usage destroyed, stale
// archive left (#654).
func TestAClockRewindRedirectWaitsForTheTargetDaysLock(t *testing.T) {
	base := stateHome(t)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	today := now.Format(paths.DayLayout)
	old := now.AddDate(0, 0, -3)
	oldStamp := old.Format(paths.DayLayout) + "T10:00:00+00:00"
	responseID, turnID := "recycled", "same-turn"
	if err := writeUsageArchiveWithPrevious(filepath.Join(base, today+".jsonl"), []paths.UsageArchiveRow{{
		Name: rowFileName(responseID), MTimeNS: 10,
		Data: []byte(`{"response_id":"` + responseID + `","turn_id":"` + turnID + `","timestamp":"` + oldStamp + `","usage":{"cost":1}}`),
	}}, nil); err != nil {
		t.Fatal(err)
	}
	held, err := paths.UsageStoreLockWithin(base, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		writeUsageRow("sub", "", responseID, "m", today+"T00:00:01+00:00", "", turnID,
			usageRow{{"input_tokens", []byte("2")}})
	}()
	select {
	case <-done:
		t.Fatal("the re-stamped write ran into a closed day beside the lock's holder")
	case <-time.After(200 * time.Millisecond):
	}
	held.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the re-stamped write did not resume once the lock was free")
	}
}

// A Stop pass writing rows stamped on an archived day reads the names those
// rows can own, never the whole day. Each of a row's lookups used to merge
// every archived row and read every leftover live file of the day, several
// lookups a row, so a long transcript held the store's exclusive lock for
// minutes on a busy store (#654). The rows still land, and the leftover
// receipts no written row can own are never opened.
func TestTranscriptRecordIntoAnArchivedDayReadsOnlyItsOwnNames(t *testing.T) {
	base := stateHome(t)
	day := time.Now().UTC().AddDate(0, 0, -5).Format(paths.DayLayout)
	archived := []paths.UsageArchiveRow{{Name: rowFileName("msg_archived"), MTimeNS: 1,
		Data: []byte(`{"schema":1,"response_id":"msg_archived","turn_id":"t"}`)}}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeUsageArchiveWithPrevious(filepath.Join(base, day+".jsonl"), archived, nil); err != nil {
		t.Fatal(err)
	}
	leftover := map[string]bool{}
	for i := 0; i < 200; i++ {
		name := rowFileName(fmt.Sprintf("msg_leftover_%d", i))
		seedCompactRow(t, base, day, name, `{"schema":1,"response_id":"other"}`, 10)
		leftover[filepath.Join(base, day, name)] = true
	}
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, transcriptLine(fmt.Sprintf("u%d", i), fmt.Sprintf("msg_new_%d", i), "claude-opus-5-5",
			day+"T10:00:00Z", `{"input_tokens":10,"output_tokens":25}`))
	}
	path := writeTranscript(t, lines...)
	opened := 0
	rowFileRead = func(p string) {
		if leftover[p] {
			opened++
		}
	}
	t.Cleanup(func() { rowFileRead = nil })
	if got := recordTranscript(context.Background(), "sub", "anthropic", path); got != 20 {
		t.Fatalf("wrote %d rows into the archived day, want 20", got)
	}
	if opened != 0 {
		t.Fatalf("writing 20 rows opened %d leftover receipts no written row can own", opened)
	}
	if got := len(rowFilesOf(filepath.Join(base, day))); got != 220 {
		t.Fatalf("the archived day's folder holds %d rows, want 220", got)
	}
}

// A Stop pass that meets a store another process holds answers with its
// cursor still on the unwritten row: the hook's write is a wait with a bound,
// never the unbounded queue behind a compaction (INTENT 8, #654). The next
// Stop writes the row once the store is free instead of skipping it.
func TestTranscriptRecordHoldsTheCursorWhileTheStoreIsBusy(t *testing.T) {
	base := stateHome(t)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := paths.UsageStoreLockWithin(base, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	path := writeTranscript(t, transcriptLine("u1", "msg_busy", "claude-opus-5-5", when, `{"input_tokens":1,"output_tokens":2}`))
	if got := recordTranscript(context.Background(), "sub", "anthropic", path); got != 0 {
		t.Fatalf("wrote %d rows into a store another process held", got)
	}
	if c := readCursor(cursorFile(path)); c.Offset != 0 {
		t.Fatalf("cursor %d moved past the unwritten row", c.Offset)
	}
	held.Close()
	if got := recordTranscript(context.Background(), "sub", "anthropic", path); got != 1 {
		t.Fatalf("wrote %d rows after the store was free, want 1", got)
	}
	if got := len(rows(t, base)); got != 1 {
		t.Fatalf("the held-back row did not land: %d rows", got)
	}
}

func TestTranscriptRecordCarriesTaskAndAttemptTagsFromEnv(t *testing.T) {
	base := stateHome(t)
	t.Setenv("CCMORPH_TASK", "")
	t.Setenv("CCMORPH_ATTEMPT", "")
	t.Setenv("_CCMORPH_USAGE_TASK", "stark-1849")
	t.Setenv("_CCMORPH_USAGE_ATTEMPT", "3")
	t.Setenv("_CCMORPH_USAGE_PARENT", "parent-sess-1")
	when := time.Now().UTC().Format(time.RFC3339)
	path := writeTranscript(t, blockLine("u1", "msg_task_tag", "req_1", "thinking", `{"input_tokens":10,"output_tokens":5}`, when))
	if got := recordTranscript(context.Background(), "agy", "anthropic", path); got != 1 {
		t.Fatalf("wrote %d rows, want 1", got)
	}
	// A later hook pass on the same response without task env (e.g. resumed session) must preserve established attribution.
	t.Setenv("_CCMORPH_USAGE_TASK", "")
	t.Setenv("_CCMORPH_USAGE_ATTEMPT", "")
	t.Setenv("_CCMORPH_USAGE_PARENT", "")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(blockLine("u2", "msg_task_tag", "req_1", "text", `{"input_tokens":10,"output_tokens":20}`, when)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got := recordTranscript(context.Background(), "agy", "anthropic", path); got != 1 {
		t.Fatalf("second pass wrote %d rows, want 1", got)
	}
	got := rows(t, base)
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1", len(got))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(got[0]), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["task"] != "stark-1849" {
		t.Fatalf("row task = %v, want stark-1849", doc["task"])
	}
	if doc["parent"] != "parent-sess-1" {
		t.Fatalf("row parent = %v, want parent-sess-1", doc["parent"])
	}
	if doc["attempt"] != float64(3) {
		t.Fatalf("row attempt = %v, want 3", doc["attempt"])
	}
}
