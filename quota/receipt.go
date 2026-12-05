package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// receipt.go is the one answer to whether a byte string is a receipt, and to
// what it says. quota's month read and share/usage-export each used to spell
// their own: quota counted a row whose schema member was absent and dropped a
// whole turn over a price of the wrong type, while the export refused a whole
// store on a schema it did not recognise and silently dropped a row it could
// not parse. One damaged row therefore either stopped every cost report of the
// month or swallowed a day of spend, and the two readers disagreed about the
// same file.
//
// The rule both readers share:
//
//   - Structural damage is no receipt at all: not one JSON object, no numeric
//     schema 1, no boolean complete, no dated stamp with a zone, a profile or a
//     model identity that is neither a string nor absent, a usage that is not
//     an object, or a token bucket that is not a plain count below tokenLimit.
//     Neither reader counts such a row; the export names the file and goes on.
//   - A row that says it is not complete — schema 1 with complete:false — is an
//     ordinary skip before any other member is looked at: the writer leaves a
//     partial row beside a stream that died, and every reader has always moved
//     past it.
//   - A damaged price is not structural. The turn happened; its cost did not
//     survive. It counts unpriced in quota and is reported unpriced by the
//     export — never billed, never fatal, and a usable estimate beside a
//     damaged billed cost is still the price both readers take.
//   - A row with no usable model identity is still a turn, so the export calls
//     its model unknown rather than lose the turn or invent a list price.
//
// A reason is a fixed phrase naming which member failed, never the value that
// failed: a receipt can carry anything a hand wrote into it, and a warning that
// echoes it can echo a credential beside it.
const (
	reasonNoJSON      = "not one JSON object"
	reasonStrayNumber = "a value no JSON writer stores"
	reasonNoSchema    = "schema is missing"
	reasonSchemaVer   = "schema is not 1"
	reasonNoComplete  = "complete is missing or not a flag"
	reasonNoStamp     = "timestamp is missing or unreadable"
	reasonProfile     = "profile is not a name"
	reasonModel       = "a model identity is not a name"
	reasonUsage       = "usage is not an object"
	reasonTokens      = "a token count is not a count"
)

var (
	// errReceiptNotParseable is a byte string that is not one JSON object.
	errReceiptNotParseable = errors.New(reasonNoJSON)
	// errReceiptStrayNumber is a row carrying a bare NaN or Infinity token
	// somewhere a price is not: a count, a flag, a nested value. It is not
	// JSON, so nothing about the row around it can be trusted either.
	errReceiptStrayNumber = errors.New(reasonStrayNumber)
)

// nonFiniteMarker stands in for a bare NaN/Infinity token while the row is
// decoded. Such a token is what a damaged price is written as and is illegal in
// JSON, so a reader that prices the turn as unpriced rather than refusing the
// run has to put something parseable where the token sat. This spelling is one
// no writer stores — a real number reaches the reader as a json.Number — and it
// is only ever allowed to stand in one of the two price members, so a hand-built
// row cannot disguise damage as something else.
const nonFiniteMarker = "ccmorph:not-json-number"

// parsedReceipt is one row as both readers need it: the members they count, in
// the shape each counts them in, and nothing else. Reason is "" for a row that
// is a receipt, Incomplete for a schema-1 row that says it never finished, and
// otherwise the fixed phrase naming the first member that failed. Stamp is set
// whenever the stamp parsed, even past a later failure, because a run's range is
// a property of the receipt's instant: a row outside the range asked for is not
// that run's to count, warn about, or export.
type parsedReceipt struct {
	Stamp    time.Time
	HasStamp bool
	StampRaw string

	Profile any // a string, or nil: a non-string profile is structural damage

	// The identity the readers key the turn by: the response id and turn the row
	// carries, or the row's own accounting when it carries no usable id.
	ResponseID any
	TurnID     any

	// The recorded model identities verbatim, and the one the export groups the
	// turn by: the served id of a mapped row, else the answered id, else the
	// requested one, else unknown — a turn the store holds no name for.
	Requested, Served, Answered any
	Model                       string

	// Task and Attempt are the export's metadata, copied verbatim.
	Task, Attempt any

	// Tokens is the use quota sums; Buckets the same counts in the number
	// spelling the export writes, with an absent bucket as "0".
	Tokens  int64
	Buckets [4]string

	// Cost and Estimate are the price candidates, nil when the member is
	// absent, null, or a number no reader could price with. PriceReason names
	// the first damaged price; "" means neither is damaged.
	Cost, Estimate *float64
	PriceReason    string

	Incomplete bool
	Reason     string

	// priceRaw keeps each price member as the row wrote it, so a row with no
	// usable id is named by the prices it reports, damaged ones included.
	priceRaw [2]any
}

// receiptNumber reads one decoded member as a float. ok is false for anything
// that is not a finite number: a bool, a string, the marker standing where a
// bare token sat, or a number too large for a float.
func receiptNumber(v any) (float64, bool) {
	n, isNum := v.(json.Number)
	if !isNum {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

func receiptString(v any) (string, bool) { s, ok := v.(string); return s, ok }

// strPtr is the export's metadata spelling: a recorded identity copied verbatim,
// and a missing one as JSON null.
func strPtr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

// parseReceipt decodes one receipt's bytes once for both readers. It wants the
// row to be a real row, but it refuses nothing over one: it answers the reason,
// and the reader decides what a row that is not one costs.
func parseReceipt(raw []byte) parsedReceipt {
	row, err := decodeReceiptObject(raw)
	if err != nil {
		return parsedReceipt{Reason: err.Error()}
	}
	p := parsedReceipt{ResponseID: row["response_id"], TurnID: row["turn_id"],
		Requested: row["requested_model"], Served: row["served_model"],
		Answered: row["response_model"], Task: row["task"], Attempt: row["attempt"]}

	// The stamp is read before anything that can still fail: the range a run
	// was asked for is a property of the receipt's instant, so even a row whose
	// schema or flag is broken keeps the date it names — and a reader that
	// warns about what its range holds warns only about what its range holds.
	if stamp, isStr := receiptString(row["timestamp"]); isStr {
		if ts, terr := time.Parse(time.RFC3339Nano, stamp); terr == nil {
			p.Stamp, p.HasStamp, p.StampRaw = ts, true, stamp
		}
	}

	// The schema first: a row that does not say which shape it is cannot be read
	// as any shape, and one from a future writer must not be counted by the
	// members this build happens to recognise.
	schema, ok := receiptNumber(row["schema"])
	switch {
	case !ok:
		if row["schema"] == nil {
			p.Reason = reasonNoSchema
		} else {
			p.Reason = reasonSchemaVer
		}
		return p
	case schema != 1:
		p.Reason = reasonSchemaVer
		return p
	}

	// A row the writer never finished is an ordinary skip, and stays one
	// whatever its partial members hold; anything but the two flags is damage,
	// because a row that cannot say whether it finished says nothing.
	complete, isFlag := row["complete"].(bool)
	if !isFlag {
		p.Reason = reasonNoComplete
		return p
	}
	if !complete {
		p.Incomplete = true
		return p
	}

	// The stamp parsed above is the range and the day; a row that never carried
	// one names no day, and stays a malformed row. The schema and the flag were
	// read before it, so an unfinished row that never got a stamp is still the
	// ordinary incomplete skip, not one whose stamp is unreadable.
	if !p.HasStamp {
		p.Reason = reasonNoStamp
		return p
	}

	if profile := row["profile"]; profile != nil {
		if _, isStr := receiptString(profile); !isStr {
			p.Reason = reasonProfile
			return p
		}
		p.Profile = profile
	}
	if p.Reason = p.readModels(); p.Reason != "" {
		return p
	}
	usage := map[string]any{}
	if u := row["usage"]; u != nil {
		members, isMap := u.(map[string]any)
		if !isMap {
			p.Reason = reasonUsage
			return p
		}
		usage = members
	}
	if p.Reason = p.readUsage(usage); p.Reason != "" {
		return p
	}
	p.readPrices(usage)
	return p
}

// readModels keeps the identity choice the export has always made. A mapped
// profile answers with the picker's alias while the recorded served id is what
// actually ran: only when those differ past one trailing window marker on each
// side does the served model carry the cost and the grouping. Every other row
// keeps the response or requested identity it has always exported with, and a
// row with none is a real turn with no name.
func (p *parsedReceipt) readModels() string {
	bare := func(v any) (string, bool) {
		s, ok := v.(string)
		return modelid.TrimWindowMarker(s), ok
	}
	for _, v := range []any{p.Requested, p.Served, p.Answered} {
		if v == nil {
			continue
		}
		if _, isStr := receiptString(v); !isStr {
			return reasonModel
		}
	}
	servedBare, served := bare(p.Served)
	requestedBare, requested := bare(p.Requested)
	switch {
	case served && requested && servedBare != "" && requestedBare != "" && servedBare != requestedBare:
		p.Model = servedBare
	case ordjson.Truthy(p.Answered):
		p.Model, _ = receiptString(p.Answered)
	default:
		p.Model, _ = receiptString(p.Requested)
	}
	if p.Model == "" {
		p.Model = "unknown"
	}
	return ""
}

// readUsage takes the four buckets a receipt may carry. A bucket that is not
// there is no use; one that is there has to be a plain count below tokenLimit:
// a reader cannot un-break a count that is not one, and a row whose use is
// unreadable is not a row whose spend is knowable.
func (p *parsedReceipt) readUsage(usage map[string]any) string {
	for i, name := range exportBuckets {
		v := usage[name]
		if v == nil {
			p.Buckets[i] = "0"
			continue
		}
		f, ok := receiptNumber(v)
		if !ok || f < 0 || f >= tokenLimit {
			return reasonTokens
		}
		n, _ := v.(json.Number)
		p.Buckets[i] = n.String()
		p.Tokens += int64(f)
	}
	return ""
}

// readPrices takes the two price members and, when one cannot be priced with,
// the fixed phrase saying why. A price that is not there is a turn no price
// covered; one that is there and wrong is a turn whose cost was damaged after
// the fact. Neither is a reason to drop the turn.
func (p *parsedReceipt) readPrices(usage map[string]any) {
	for i, name := range [2]string{"cost", "estimated_cost"} {
		v := usage[name]
		if v == nil {
			continue
		}
		p.priceRaw[i] = v
		number, isNumber := v.(json.Number)
		if !isNumber {
			p.markPrice(name, " is not a number")
			continue
		}
		f, err := strconv.ParseFloat(string(number), 64)
		switch {
		case err != nil || math.IsInf(f, 0):
			p.markPrice(name, " is past the range a writer stores")
		case f < 0:
			p.markPrice(name, " is negative")
		case !billable(&f):
			p.markPrice(name, " is past the range a writer stores")
		default:
			parsed := f
			if i == 0 {
				p.Cost = &parsed
			} else {
				p.Estimate = &parsed
			}
		}
	}
}

func (p *parsedReceipt) markPrice(field, why string) {
	if p.PriceReason == "" {
		p.PriceReason = field + why
	}
}

// PriceDamaged is whether a price member is present and unusable: the turn
// counts, its cost does not, and the export says so beside the file's name.
func (p *parsedReceipt) PriceDamaged() bool { return p.PriceReason != "" }

// key is the response's identity as a string each reader hashes to its own
// width: the spelling the writer and every reader share when the row carries a
// usable response id, and for a row that carries none the row's own accounting,
// so the two names one move left behind are still one turn (#536).
func (p *parsedReceipt) key() string {
	if id, ok := receiptString(p.ResponseID); ok && id != "" {
		turn, _ := receiptString(p.TurnID)
		return util.ResponseKey(id, p.StampRaw, turn)
	}
	return p.contentKey()
}

// contentKey names a row the store carries no usable response id for by the
// accounting it reports. Only the members a reader counts go in: the move's two
// names are hardlinks to one file, so they agree wherever the truth is, while
// two rows that differ in stamp, profile, turn, id, token split or price stay
// apart. Marshaling a fixed struct gives one canonical spelling of them, and the
// prefix keeps the name out of the id keys' namespace.
func (p *parsedReceipt) contentKey() string {
	b, _ := json.Marshal(struct {
		Stamp    string    `json:"s"`
		Profile  any       `json:"p"`
		TurnID   any       `json:"t"`
		Response any       `json:"r"`
		Buckets  [4]string `json:"u"`
		Cost     any       `json:"c"`
		Estimate any       `json:"e"`
	}{p.StampRaw, p.Profile, p.TurnID, p.ResponseID, p.Buckets, p.priceRaw[0], p.priceRaw[1]})
	sum := sha256.Sum256(b)
	return "row\x00" + hex.EncodeToString(sum[:])
}

// decodeReceiptObject is the one decode: exactly one JSON object, numbers kept
// as written, and a bare NaN/Infinity token standing in as nonFiniteMarker so a
// damaged price reads as damage instead of refusing the parse.
func decodeReceiptObject(raw []byte) (map[string]any, error) {
	normalized := raw
	replaced := false
	if !json.Valid(raw) {
		normalized = paths.NonFiniteTo(raw, `"`+nonFiniteMarker+`"`)
		if !json.Valid(normalized) {
			return nil, errReceiptNotParseable
		}
		replaced = len(normalized) != len(raw)
	}
	dec := json.NewDecoder(bytes.NewReader(normalized))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, errReceiptNotParseable // truncated, zero-byte or otherwise unparseable
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errReceiptNotParseable // trailing data is not one row
	}
	row, ok := v.(map[string]any) // a bare scalar is not a receipt
	if !ok {
		return nil, errReceiptNotParseable
	}
	if replaced && strayMarkers(row) != allowedMarkers(row) {
		// The row carried a bare token where no price sits. The writer only
		// prices in `usage`, so a token in a count, a flag or a nested value is
		// damage the whole row shares, not one member's.
		return nil, errReceiptStrayNumber
	}
	return row, nil
}

// strayMarkers counts every marker the row carries, in its members and in its
// member names, so a token that stood where a key or a count sat is seen.
func strayMarkers(v any) int {
	switch t := v.(type) {
	case map[string]any:
		var n int
		for name, member := range t {
			if name == nonFiniteMarker {
				n++
			}
			n += strayMarkers(member)
		}
		return n
	case []any:
		var n int
		for _, member := range t {
			n += strayMarkers(member)
		}
		return n
	case string:
		if t == nonFiniteMarker {
			return 1
		}
	}
	return 0
}

// allowedMarkers is the markers the two price members of the row's own usage are
// allowed to carry: those two are a damaged price, which the reader reports.
func allowedMarkers(row map[string]any) int {
	usage, isMap := row["usage"].(map[string]any)
	if !isMap {
		return 0
	}
	var n int
	for _, name := range [2]string{"cost", "estimated_cost"} {
		if s, isStr := usage[name].(string); isStr && s == nonFiniteMarker {
			n++
		}
	}
	return n
}
