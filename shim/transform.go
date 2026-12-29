package shim

import (
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"sync/atomic"
)

// --- response side: tool_use ids, empty thinking, model identity -------------

// walker finds the edits one response body needs: every protocol tool_use id
// made unique, malformed empty thinking blocks removed, and the message's model
// renamed to the Anthropic id the client asked under. It never builds a tree.
// noDrop marks the inside of a tool_use input: that is the tool's own data, not
// protocol, so nothing in it is renamed or removed.
type walker struct {
	b         []byte
	s         *Server
	answerAs  string
	edits     []Edit
	tooDeep   bool
	keepIDs   bool
	dropEmpty bool
}

const (
	modeNone   = iota
	modeTop    // decide: this object, or its "message" when it is a message_start
	modeTarget // this object is the message to rename
)

func (w *walker) walk(i, depth int, noDrop bool, mode int, filter bool) int {
	if depth > maxDepth {
		w.tooDeep = true
		return scanValue(w.b, i)
	}
	switch w.b[i] {
	case '{':
		return w.object(i, depth, noDrop, mode, filter)
	case '[':
		return w.array(i, depth, noDrop, filter)
	}
	return scanValue(w.b, i)
}

func (w *walker) modelEditIndex(ms []Member, apply bool, typ string) int {
	if !apply || w.answerAs == "" || typ != "message" {
		return -1
	}
	k := lastIndex(ms, "model")
	if k < 0 {
		return -1
	}
	if m, ok := str(w.b, ms[k].Value); ok && m != w.answerAs {
		return k
	}
	return -1
}

func (w *walker) planObject(ms []Member, noDrop bool, mode int) (toolUse bool, idIdx, contentIdx, msgIdx, modelIdx int) {
	typ := ""
	if sp, ok := lastMember(ms, "type"); ok {
		typ, _ = str(w.b, sp)
	}
	toolUse = typ == "tool_use"
	idIdx, contentIdx, msgIdx = -1, -1, -1
	if toolUse && !w.keepIDs && !noDrop {
		if k := lastIndex(ms, "id"); k >= 0 && w.b[ms[k].Value.Start] == '"' {
			idIdx = k
		}
	}
	if !noDrop && w.dropEmpty {
		contentIdx = lastIndex(ms, "content")
	}
	apply := mode == modeTarget || (mode == modeTop && typ != "message_start")
	if mode == modeTop && typ == "message_start" {
		msgIdx = lastIndex(ms, "message")
	}
	modelIdx = w.modelEditIndex(ms, apply, typ)
	return toolUse, idIdx, contentIdx, msgIdx, modelIdx
}

func (w *walker) object(i, depth int, noDrop bool, mode int, _ bool) int {
	ms, end := Object(w.b, i)
	toolUse, idIdx, contentIdx, msgIdx, modelIdx := w.planObject(ms, noDrop, mode)
	for k, m := range ms {
		switch k {
		case idIdx:
			w.edits = append(w.edits, Edit{Start: m.Value.Start, End: m.Value.End, IsText: true, Text: []byte(w.s.uniqueID())})
		case modelIdx:
			w.edits = append(w.edits, Edit{Start: m.Value.Start, End: m.Value.End, IsText: true, Text: []byte(w.answerAs)})
		default:
			mode := modeNone
			if k == msgIdx {
				mode = modeTarget
			}
			w.walk(m.Value.Start, depth+1, noDrop || (toolUse && m.Key == "input"), mode, k == contentIdx)
		}
	}
	return end
}

func (w *walker) array(i, depth int, noDrop, filter bool) int {
	es, end := Array(w.b, i)
	dropTrailingFrom := len(es)
	if filter {
		trailStart := len(es)
		for trailStart > 0 && emptyThinking(w.b, es[trailStart-1]) {
			trailStart--
		}
		if trailStart < len(es) {
			for _, e := range es[:trailStart] {
				if isTextBlock(w.b, e) {
					dropTrailingFrom = trailStart
					break
				}
			}
		}
	}
	for idx, e := range es {
		if filter && (idx >= dropTrailingFrom || malformedThinking(w.b, e)) {
			w.edits = append(w.edits, Edit{Start: e.Start, End: e.End, Remove: true})
			continue
		}
		w.walk(e.Start, depth+1, noDrop, modeNone, false)
	}
	return end
}

// isTextBlock reports whether sp is a JSON object with "type": "text".
func isTextBlock(b []byte, sp Span) bool {
	if b[sp.Start] != '{' {
		return false
	}
	ms, _ := Object(b, sp.Start)
	t, ok := lastMember(ms, "type")
	if !ok {
		return false
	}
	typ, isStr := str(b, t)
	return isStr && typ == "text"
}

// emptyThinking reports whether sp is a thinking block with no thinking text
// (empty or absent), regardless of whether it carries a signature.
func emptyThinking(b []byte, sp Span) bool {
	if b[sp.Start] != '{' {
		return false
	}
	ms, _ := Object(b, sp.Start)
	t, ok := lastMember(ms, "type")
	if !ok {
		return false
	}
	if typ, isStr := str(b, t); !isStr || typ != "thinking" {
		return false
	}
	if th, ok := lastMember(ms, "thinking"); ok && !falsy(b, th) {
		return false
	}
	return true
}

// hasSignature reports whether sp is a JSON object carrying a non-empty string
// "signature" field.
func hasSignature(b []byte, sp Span) bool {
	if b[sp.Start] != '{' {
		return false
	}
	ms, _ := Object(b, sp.Start)
	if sg, ok := lastMember(ms, "signature"); ok {
		if s, isStr := str(b, sg); isStr && s != "" {
			return true
		}
	}
	return false
}

// malformedThinking is a thinking block with no text and no signature. A signed
// empty block is a valid omitted-display block the client replays unchanged
// unless it trails a text block with no following tool_use.
func malformedThinking(b []byte, sp Span) bool {
	return emptyThinking(b, sp) && !hasSignature(b, sp)
}

// falsy is Python truthiness for a JSON value.
func falsy(b []byte, sp Span) bool {
	v := b[sp.Start:sp.End]
	switch v[0] {
	case 'n', 'f':
		return true
	case 't':
		return false
	case '"':
		return len(v) == 2
	case '[', '{':
		return skipWS(v, 1) == len(v)-1
	}
	f, err := strconv.ParseFloat(string(v), 64)
	return err == nil && f == 0
}

// rewrite returns b with the response edits applied, or b itself, byte for byte,
// when there are none (or b is not JSON, or nests too deeply to be handled).
func (s *Server) rewrite(b []byte, answerAs string, spaced, preserveIDs bool) ([]byte, bool) {
	if len(b) == 0 || !validJSON(b) {
		return b, false
	}
	w := &walker{b: b, s: s, answerAs: answerAs, keepIDs: s.policy.PreserveIDs || preserveIDs, dropEmpty: true}
	w.walk(skipWS(b, 0), 0, false, modeTop, false)
	if w.tooDeep || len(w.edits) == 0 {
		return b, false
	}
	c := canon{ascii: true, spaced: spaced}
	out, ok := c.encode(b, w.edits)
	if !ok {
		return b, false
	}
	return out, true
}

var idCounter atomic.Uint64

// uniqueID mints toolu_shim_<per-process-random>_<n>. The random half is
// load-bearing: a transcript outlives the shim, so a bare counter would re-mint
// ids already in it and manufacture the duplicate-id corruption this shim exists
// to prevent.
func (s *Server) uniqueID() string {
	return idPrefix + strconv.FormatUint(idCounter.Add(1), 10)
}

// --- gateway error envelope ---------------------------------------------------

var sdkBytes = regexp.MustCompile(`SdkBytes\(bytes=0x([0-9a-fA-F]+)\)`)

// unwrapGatewayError is an Anthropic-shaped error for a hex-wrapped gateway
// error ({"detailMsg":"... SdkBytes(bytes=0x7b22...)"}), else nil.
func unwrapGatewayError(body []byte) []byte {
	d := parseDoc(body)
	if d == nil {
		return nil
	}
	detail, _ := d.str("detailMsg")
	m := sdkBytes.FindStringSubmatch(detail)
	if m == nil {
		return nil
	}
	raw, err := hex.DecodeString(m[1])
	if err != nil {
		return nil
	}
	inner := parseDoc(raw)
	if inner == nil {
		return nil
	}
	msg, ok := inner.str("message")
	if !ok {
		return nil
	}
	return errorJSON("invalid_request_error", msg)
}

// geminiMissingSignature is Gemini's own refusal of a tool turn whose
// functionCall came back without its thought_signature: the Gemini API and
// Vertex both begin the message with this sentence (Vertex relays it behind
// "Google Vertex bad request: "). Anchored at the start of the upstream's
// message, so a 400 that merely quotes the sentence — an invalid tool enum
// value carrying the phrase, say — is not mistaken for it.
var geminiMissingSignature = regexp.MustCompile(`^(?:Google Vertex bad request: )?Function call is missing a thought_signature in functionCall parts\.`)

// directErrorMessage extracts error.message (or error.error.message) from a
// JSON error object or a JSON array of error objects (Vertex's raw streaming
// error shape).
func directErrorMessage(body []byte) string {
	if len(body) == 0 || !validJSON(body) {
		return ""
	}
	i := skipWS(body, 0)
	if i >= len(body) {
		return ""
	}
	if body[i] == '[' {
		es, _ := Array(body, i)
		for _, e := range es {
			if body[e.Start] == '{' {
				if msg := objectErrorMessage(body, e.Start); msg != "" {
					return msg
				}
			}
		}
		return ""
	}
	if body[i] == '{' {
		return objectErrorMessage(body, i)
	}
	return ""
}

func objectErrorMessage(body []byte, start int) string {
	ms, _ := Object(body, start)
	d := &doc{b: body, ms: ms}
	sp, ok := d.last("error")
	if !ok || body[sp.Start] != '{' {
		return ""
	}
	e := docAt(body, sp)
	if msg, ok := e.str("message"); ok {
		return msg
	}
	if sp, ok := e.last("error"); ok && body[sp.Start] == '{' {
		msg, _ := docAt(body, sp).str("message")
		return msg
	}
	return ""
}

// upstreamMessage is the error message of a JSON error body:
// {"error":{"message":...}} (Vertex, the Gemini API),
// {"type":"error","error":{"message":...}} (Anthropic-shaped),
// [{"error":{"message":...}}] (Vertex's array form), or a gateway wrapper
// whose "detailMsg" string embeds one of those JSON bodies, else "".
func upstreamMessage(body []byte) string {
	if msg := directErrorMessage(body); msg != "" {
		return msg
	}
	d := parseDoc(body)
	if d == nil {
		return ""
	}
	detail, ok := d.str("detailMsg")
	if !ok || detail == "" {
		return ""
	}
	raw := []byte(detail)
	checked := 0
	for i := 0; i < len(raw) && checked < 64; i++ {
		if raw[i] != '{' && raw[i] != '[' {
			continue
		}
		checked++
		end := scanValue(raw, i)
		if msg := directErrorMessage(raw[i:end]); msg != "" {
			return msg
		}
	}
	return ""
}

// docAt is the doc of the object at span sp.
func docAt(b []byte, sp Span) *doc {
	ms, _ := Object(b, sp.Start)
	return &doc{b: b, ms: ms}
}

// thoughtSignatureRefusal is a one-line Anthropic error for a 400 whose message
// is Gemini's missing-signature refusal, else body unchanged. The raw Vertex
// text runs to a paragraph, names a tool position, and says nothing to do.
// Reading the upstream's words is deliberate here and only here: this is a
// diagnostic, not a repair, so the structural rule above is untouched. The line
// names the hop that can drop the signature: behind the translator, the
// upstream gateway (or the translator's forwarding of it); on a direct route,
// the gateway, since the shim relays the history unchanged. Either way it
// suggests /clear, which starts a turn without the stale signed history.
func thoughtSignatureRefusal(body []byte, translator bool) []byte {
	if !geminiMissingSignature.MatchString(upstreamMessage(body)) {
		return body
	}
	if translator {
		fmt.Fprintln(os.Stderr, "shim: upstream refused a tool call for a missing thought_signature; the translator or upstream gateway did not carry it")
		return errorJSON("invalid_request_error",
			"Gemini refused the tool call because its thought_signature was not sent back: if the upstream gateway dropped it, try /clear to start a fresh turn")
	}
	fmt.Fprintln(os.Stderr, "shim: upstream refused a tool call for a missing thought_signature; this route has no translator")
	return errorJSON("invalid_request_error",
		"Gemini refused the tool call because its thought_signature was not sent back: this route has no translator and "+
			"the shim relays the history unchanged, so the gateway did not carry it (try /clear to start a fresh turn)")
}

// errorJSON is json.dumps({"type":"error","error":{"type":t,"message":m}}) with
// Python's default separators.
func errorJSON(kind, message string) []byte {
	c := canon{ascii: true}
	out := []byte(`{"type": "error", "error": {"type": "` + kind + `", "message": `)
	c.str(&out, []byte(message))
	return append(out, '}', '}')
}

// --- request side --------------------------------------------------------------

// requestedModel is the doc's model id, spelled as sent ([1m] and all); a nil
// doc (the bytes are not a JSON object) has none.
func requestedModel(d *doc) (string, bool) {
	if d == nil {
		return "", false
	}
	return d.str("model")
}

// withModel is the body re-serialised with its model replaced.
func withModel(d *doc, model string) []byte {
	var edits []Edit
	for _, m := range d.ms {
		if m.Key == "model" {
			edits = append(edits, Edit{Start: m.Value.Start, End: m.Value.End, IsText: true, Text: []byte(model)})
		}
	}
	out, ok := (&canon{ascii: true}).encode(d.b, edits)
	if !ok {
		return d.b
	}
	return out
}

// userIDs locates metadata.user_id and the JSON object inside it.
func userIDs(d *doc) (inner []byte, user Span, ok bool) {
	meta, found := d.last("metadata")
	if !found || d.b[meta.Start] != '{' {
		return nil, Span{}, false
	}
	ms, _ := Object(d.b, meta.Start)
	user, found = lastMember(ms, "user_id")
	if !found || d.b[user.Start] != '"' {
		return nil, Span{}, false
	}
	inner = []byte(Unquote(d.b[user.Start:user.End]))
	// Not utf8.Valid: a lone surrogate arrives here as its WTF-8 form.
	if !jsontext.Value(inner).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) ||
		inner[skipWS(inner, 0)] != '{' {
		return nil, Span{}, false
	}
	return inner, user, true
}

// rememberSession captures the session id from metadata.user_id, keeping the
// first non-empty one. It also returns the object inside user_id, that
// object's members, and the user_id span — the pieces a caller that edits
// user_id needs — so swapDevice reads the same one pass instead of its own
// copy of the capture. ok is false when the body has no such object.
func rememberSession(d *doc, session *string) (inner []byte, ms []Member, user Span, ok bool) {
	inner, user, ok = userIDs(d)
	if !ok {
		return nil, nil, Span{}, false
	}
	ms, _ = Object(inner, skipWS(inner, 0))
	if sp, found := lastMember(ms, "session_id"); found {
		if sid, isStr := str(inner, sp); isStr && *session == "" {
			*session = sid
		}
	}
	return inner, ms, user, true
}

// swapDevice is the edit that replaces metadata.user_id.device_id (user_id is a
// JSON string) with this session's random one; also remembers the session id.
func (s *Server) swapDevice(d *doc, session *string) (Edit, bool) {
	inner, ms, user, ok := rememberSession(d, session)
	if !ok {
		return Edit{}, false
	}
	dev, ok := lastMember(ms, "device_id")
	if !ok || inner[dev.Start] != '"' {
		return Edit{}, false
	}
	edit := Edit{Start: dev.Start, End: dev.End, IsText: true, Text: []byte(s.deviceID(*session))}
	// The nested JSON keeps raw UTF-8; a lone surrogate keeps it escaped inside
	// the nested string, since escaping only the outer body would break it.
	text, ok := encodeBody(inner, []Edit{edit}, false)
	if !ok {
		return Edit{}, false
	}
	return Edit{Start: user.Start, End: user.End, IsText: true, Text: text}, true
}

func (s *Server) deviceID(session string) string {
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	if id, ok := s.devices[session]; ok {
		return id
	}
	buf := make([]byte, 32)
	randRead(buf)
	id := hex.EncodeToString(buf)
	s.devices[session] = id
	return id
}

// cleanRequest runs the profile's repair hook (if any) and the device-id swap
// (when swap) in one pass, over the doc the caller parsed. Not a JSON object,
// too deep, or nothing changed means the original bytes go upstream; changed
// bytes keep CJK as UTF-8 unless a lone surrogate forces the ascii form. The
// doc that comes back belongs to the bytes that come back.
func (s *Server) cleanRequest(body []byte, d *doc, swap bool, session *string) ([]byte, *doc) {
	if d == nil {
		return body, d
	}
	orig, origD := body, d
	changed := false
	if s.Hooks.RepairRequest != nil {
		if nb, ok := s.callRepair(body); ok {
			// The hook's answer is parsed here, once — unless it is the bytes it got.
			if nd := reparse(nb, d); nd != nil {
				body, d, changed = nb, nd, true
			}
		}
	}
	var edits []Edit
	if swap {
		if e, ok := s.swapDevice(d, session); ok {
			edits = append(edits, e)
		}
	} else if s.Hooks.OutboundHeaders != nil {
		rememberSession(d, session)
	}
	if !changed && len(edits) == 0 {
		return orig, origD
	}
	out, ok := encodeBody(body, edits, false)
	if !ok {
		return orig, origD
	}
	return out, reparse(out, d, origD)
}

// callRepair shields the request from a panicking hook: it leaves the bytes
// unchanged, as a raising Python hook did.
func (s *Server) callRepair(body []byte) (out []byte, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	return s.Hooks.RepairRequest(body)
}
