package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

// receipt_test.go pins the one parse quota's month read and share/usage-export
// share (#1214): which rows are no receipt at all, which damage leaves a turn
// standing with its cost unpriced, and the identity both readers key on.

const goodRow = `{"schema":1,"response_id":"resp_1","turn_id":"turn_1","profile":"gw",` +
	`"requested_model":"opus","timestamp":"2026-10-20T09:00:00Z",` +
	`"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5},"complete":true}`

// A row that is no receipt is one fixed phrase naming which member failed, and
// never the value that failed: a receipt can carry anything a hand wrote into
// it, and a warning that echoes the value can echo a credential beside it.
func TestParseReceiptNamesTheMemberThatIsNoReceipt(t *testing.T) {
	if p := parseReceipt([]byte(goodRow)); p.Reason != "" || p.Incomplete ||
		p.Model != "opus" || p.Tokens != 15 || p.Cost == nil || *p.Cost != 1.5 || p.PriceDamaged() {
		t.Fatalf("a complete receipt reads as %+v", p)
	}
	for _, c := range []struct{ name, raw, want string }{
		{"its schema is gone", strings.Replace(goodRow, `"schema":1,`, ``, 1), reasonNoSchema},
		{"its schema is another version", strings.Replace(goodRow, `"schema":1`, `"schema":2`, 1), reasonSchemaVer},
		{"its schema is a word", strings.Replace(goodRow, `"schema":1`, `"schema":"one"`, 1), reasonSchemaVer},
		{"it never says it is complete", strings.Replace(goodRow, `,"complete":true`, ``, 1), reasonNoComplete},
		{"complete is no flag", strings.Replace(goodRow, `"complete":true`, `"complete":"yes"`, 1), reasonNoComplete},
		{"it has no timestamp", strings.Replace(goodRow, `"timestamp":"2026-10-20T09:00:00Z",`, ``, 1), reasonNoStamp},
		{"its stamp has no zone", strings.Replace(goodRow, `09:00:00Z`, `09:00:00`, 1), reasonNoStamp},
		{"its stamp is no date", strings.Replace(goodRow, `2026-10-20T09:00:00Z`, `yesterday`, 1), reasonNoStamp},
		{"its profile is no name", strings.Replace(goodRow, `"profile":"gw"`, `"profile":5`, 1), reasonProfile},
		{"its model is no name", strings.Replace(goodRow, `"requested_model":"opus",`, `"requested_model":5,`, 1), reasonModel},
		{"its usage is no object", strings.Replace(goodRow, `"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5}`, `"usage":"none"`, 1), reasonUsage},
		{"a count is no count", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":"many"`, 1), reasonTokens},
		{"a count is a flag", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":true`, 1), reasonTokens},
		{"a count is past what a writer stores", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":9007199254740992`, 1), reasonTokens},
		{"a count is below zero", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":-1`, 1), reasonTokens},
		{"it is half a row", `{"schema":1,"complete":`, reasonNoJSON},
		{"it is nothing at all", ``, reasonNoJSON},
		{"it is a bare scalar", `true`, reasonNoJSON},
		{"one file holds two rows", goodRow + goodRow, reasonNoJSON},
		{"a bare token sits where a count sits", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":NaN`, 1), reasonStrayNumber},
		{"a bare token sits in a price no reader can reach", strings.Replace(goodRow, `"usage":{"cost":1.5`, `"usage":{"price":NaN,"cost":1.5`, 1), reasonStrayNumber},
		{"a count carries a marker no writer stores", strings.Replace(goodRow, `"input_tokens":10`, `"input_tokens":"`+nonFiniteMarker+`"`, 1), reasonTokens},
	} {
		if got := parseReceipt([]byte(c.raw)); got.Reason != c.want {
			t.Errorf("%s: read as %q, want %q", c.name, got.Reason, c.want)
		}
	}
}

func TestParseReceiptRejectsOverwrittenNonFiniteTokens(t *testing.T) {
	for _, tc := range []struct{ name, prefix string }{
		{"top-level", `"bad":NaN,"bad":1,`},
		{"usage object", `"usage":{"input_tokens":Infinity},`},
		{"escaped usage object key", `"usage":{"input_tokens":-Infinity},`},
		{"nested", `"bad":[{"v":-Infinity,"v":0}],`},
		{"marker spoof", `"bad":NaN,"bad":1,`},
		{"price key", ``},
		{"two non-finite values at one price key", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "{" + tc.prefix + goodRow[1:]
			switch tc.name {
			case "marker spoof":
				raw = strings.Replace(raw, `"cost":1.5`, `"cost":"ccmorph:not-json-number"`, 1)
			case "price key":
				raw = strings.Replace(raw, `"cost":1.5`, `"cost":NaN,"cost":1.5`, 1)
			case "two non-finite values at one price key":
				raw = strings.Replace(raw, `"cost":1.5`, `"cost":NaN,"cost":Infinity`, 1)
			}
			if p := parseReceipt([]byte(raw)); p.Reason != reasonStrayNumber || !p.HasStamp {
				t.Fatalf("read as %+v, want stray-number damage with its timestamp", p)
			}
		})
	}

	// Both surviving price fields may be damaged, while quoted text is untouched.
	idless := strings.Replace(goodRow, `"response_id":"resp_1","turn_id":"turn_1",`, `"task":"NaN Infinity ccmorph:not-json-number",`, 1)
	raw := strings.Replace(idless, `"cost":1.5`, `"cost":NaN,"estimated_cost":-Infinity`, 1)
	p, spaced := parseReceipt([]byte(raw)), parseReceipt([]byte(raw+"\n"))
	if p.Reason != "" || spaced.Reason != "" || !p.PriceDamaged() || p.Cost != nil || p.Estimate != nil || p.key() != spaced.key() {
		t.Fatalf("damaged prices changed the row or its identity: %+v / %+v", p, spaced)
	}
}

// Even a damaged row keeps the instant it names so an out-of-range row does
// not count toward the export's damage or warnings.
func TestParseReceiptDatesEvenAMalformedRow(t *testing.T) {
	noSchema := strings.Replace(goodRow, `"schema":1,`, ``, 1)
	if p := parseReceipt([]byte(noSchema)); p.Reason != reasonNoSchema ||
		!p.HasStamp || p.StampRaw != "2026-10-20T09:00:00Z" {
		t.Errorf("a schema-less row lost the date it names: %+v", p)
	}
	undatable := strings.Replace(noSchema, `"timestamp":"2026-10-20T09:00:00Z",`, ``, 1)
	if p := parseReceipt([]byte(undatable)); p.HasStamp {
		t.Errorf("a row with no stamp dated itself: %+v", p)
	}
}

// The model identities are all optional. A mapped row groups by the served id,
// a row the picker never mapped keeps the answered or requested one, and a row
// holding no usable identity is still the turn it spent: it is called unknown,
// never dropped and never priced off an invented name.
func TestParseReceiptNamesTheModelTheRowHolds(t *testing.T) {
	for _, c := range []struct{ name, raw, want string }{
		{"a requested id", goodRow, "opus"},
		{"an answered id", strings.Replace(goodRow, `"requested_model":"opus",`, `"response_model":"sonnet",`, 1), "sonnet"},
		{"a mapped row's served id", strings.Replace(goodRow, `"requested_model":"opus",`,
			`"requested_model":"opus","served_model":"claude-opus-5-5",`, 1), "claude-opus-5-5"},
		{"no identity at all", strings.Replace(goodRow, `"requested_model":"opus",`, ``, 1), "unknown"},
		{"an id that is no name", strings.Replace(goodRow, `"requested_model":"opus"`, `"requested_model":5`, 1), ""},
	} {
		p := parseReceipt([]byte(c.raw))
		if c.want == "" {
			if p.Reason != reasonModel {
				t.Errorf("%s: read as model %q reason %q, want damage", c.name, p.Model, p.Reason)
			}
			continue
		}
		if p.Reason != "" || p.Model != c.want {
			t.Errorf("%s: model %q reason %q, want %q", c.name, p.Model, p.Reason, c.want)
		}
	}
}

// A row the writer never finished is not damage: it is the partial row a stream
// that died leaves beside its receipt, and every reader has always moved past
// it without a word. It stays a skip whatever its members hold — the flag is
// read before the stamp, so an unfinished row that never got a stamp is not
// reported as one whose stamp is unreadable either.
func TestParseReceiptSkipsARowThatNeverFinished(t *testing.T) {
	for _, raw := range []string{
		strings.Replace(goodRow, `"complete":true`, `"complete":false`, 1),
		`{"schema":1,"response_id":"resp_1","profile":"gw","complete":false}`,
	} {
		if p := parseReceipt([]byte(raw)); !p.Incomplete || p.Reason != "" {
			t.Errorf("an incomplete row reads as %+v, want an ordinary skip", p)
		}
	}
}

// A damaged price is damage to the cost, not to the turn: the row still counts,
// unpriced, and the reason says which member and how. A usable estimate beside a
// damaged billed cost is still the price both readers take.
func TestParseReceiptKeepsATurnWhosePriceIsDamaged(t *testing.T) {
	for _, c := range []struct{ name, usage, want string }{
		{"a bare NaN", `{"cost":NaN,"input_tokens":10}`, "cost is not a number"},
		{"a bare Infinity", `{"cost":Infinity,"input_tokens":10}`, "cost is not a number"},
		{"a price no writer stores", `{"cost":"1.50","input_tokens":10}`, "cost is not a number"},
		{"a negative price", `{"cost":-1,"input_tokens":10}`, "cost is negative"},
		{"a price past what a writer stores", `{"cost":90071992547409.92,"input_tokens":10}`, "cost is past the range a writer stores"},
		{"a price no float holds", `{"cost":1e400,"input_tokens":10}`, "cost is past the range a writer stores"},
		{"a damaged estimate", `{"estimated_cost":NaN,"input_tokens":10}`, "estimated_cost is not a number"},
	} {
		raw := strings.Replace(goodRow, `"usage":{"cost":1.5,"input_tokens":10,"output_tokens":5}`, `"usage":`+c.usage, 1)
		p := parseReceipt([]byte(raw))
		if p.Reason != "" || p.Incomplete {
			t.Errorf("%s: the turn was refused: %q", c.name, p.Reason)
			continue
		}
		if !p.PriceDamaged() || p.PriceReason != c.want {
			t.Errorf("%s: priced with %q, want damaged as %q", c.name, p.PriceReason, c.want)
		}
		if p.Cost != nil || p.Estimate != nil {
			t.Errorf("%s: a damaged price was kept as a price: %v / %v", c.name, p.Cost, p.Estimate)
		}
		if p.Tokens != 10 {
			t.Errorf("%s: the turn's use was lost with its price: %d tokens", c.name, p.Tokens)
		}
	}
	// A damaged billed cost and a usable estimate: the estimate is the price, and
	// the damaged member is still named, because the export says which one broke.
	p := parseReceipt([]byte(strings.Replace(goodRow, `"cost":1.5`, `"cost":NaN,"estimated_cost":0.5`, 1)))
	if p.Reason != "" || p.Estimate == nil || *p.Estimate != 0.5 || !p.PriceDamaged() {
		t.Fatalf("a usable estimate beside a damaged cost reads as %+v", p)
	}
	// No price at all is a turn ccusage prices at its own list: unpriced here,
	// published there, and no damage to report either side.
	if p := parseReceipt([]byte(strings.Replace(goodRow, `"cost":1.5,`, ``, 1))); p.PriceDamaged() || p.Reason != "" {
		t.Fatalf("a priceless turn reads as damaged: %+v", p)
	}
}

// One response is one turn under both readers, at the width each hashes: quota
// takes the first sixteen bytes of the export's identity, so a response the
// store holds under two names counts once in the month and once in the export
// (#298, #539). A row with no usable id is named by the accounting it reports,
// so the move's two hardlinked names agree while two rows that differ in any
// counted member stay apart (#536).
func TestParseReceiptKeysOneResponseTheWidthEachReaderHashes(t *testing.T) {
	p := parseReceipt([]byte(goodRow))
	want := util.ResponseKey("resp_1", "2026-10-20T09:00:00Z", "turn_1")
	if p.key() != want {
		t.Fatalf("the id key is %q, want util.ResponseKey's %q", p.key(), want)
	}
	full := sha256.Sum256([]byte(p.key()))
	if got, want := hashKey(p.key()), hex.EncodeToString(full[:16]); got != want {
		t.Fatalf("quota's key %q is not the export's %q truncated to the same bytes", got, want)
	}
	// The same row as the store holds it under two names: hardlinked, byte for
	// byte the same, and one turn.
	idless := strings.Replace(goodRow, `"response_id":"resp_1","turn_id":"turn_1",`, ``, 1)
	bare := parseReceipt([]byte(idless))
	if key := bare.key(); !strings.HasPrefix(key, "row\x00") {
		t.Fatalf("an id-less row is named %q, not by its own accounting", key)
	}
	if again := parseReceipt([]byte(idless)); bare.key() != again.key() {
		t.Fatal("the same row read twice is two turns")
	}
	// And the row the store holds under no id at all is one turn under both
	// readers too: the same string, hashed to the width each one names by.
	bareFull := sha256.Sum256([]byte(bare.key()))
	if got, want := hashKey(bare.key()), hex.EncodeToString(bareFull[:16]); got != want {
		t.Fatalf("quota names an id-less row %q, the export %q truncated to %q", got, hex.EncodeToString(bareFull[:]), want)
	}
	for _, c := range []struct{ name, from, to string }{
		{"another stamp", `"2026-10-20T09:00:00Z"`, `"2026-10-20T09:00:01Z"`},
		{"another turn", `"requested_model":"opus"`, `"requested_model":"opus","turn_id":"turn_2"`},
		{"another token split", `"input_tokens":10`, `"input_tokens":11`},
		{"another price", `"cost":1.5`, `"cost":2.5`},
		{"another profile", `"profile":"gw"`, `"profile":"other"`},
		{"no profile at all", `"profile":"gw",`, ``},
		{"a damaged price beside the good one", `"cost":1.5`, `"cost":1.5,"estimated_cost":NaN`},
	} {
		if other := parseReceipt([]byte(strings.Replace(idless, c.from, c.to, 1))); other.key() == bare.key() {
			t.Errorf("%s: a row with no id is named by a key that ignores it", c.name)
		}
	}
	// A member no reader counts cannot split one row in two: the session a
	// receipt was written under is not part of what its turn cost.
	if other := parseReceipt([]byte(strings.Replace(idless, `"profile":"gw"`, `"profile":"gw","task":"later"`, 1))); other.key() != bare.key() {
		t.Error("an id-less row is named by a member no reader counts")
	}
}
