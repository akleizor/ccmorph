package shim

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
)

// Events after which the upstream sends NOTHING but keeps the socket open for
// reuse. The shim must end the client response at these, or the client waits
// forever for bytes that never come.
func terminalEvent(kind string) bool { return kind == "message_stop" || kind == "error" }

// The id-rewriting hot-path filter (PARSE) and the widening a capturing shim
// needs: the two events that carry the response id and its usage.
var (
	parseNeedles   = [][]byte{[]byte(`"tool_use"`), []byte(`"message_stop"`), []byte(`"error"`)}
	captureNeedles = append(append([][]byte{}, parseNeedles...), []byte(`"message_start"`), []byte(`"message_delta"`))
)

const asciiSpace = " \t\n\r\x0b\x0c"

// dataPayload splits an SSE line into its "data:" prefix (kept so the upstream's
// own spacing is reused), payload and terminator. ok is false for anything but
// a data line.
func dataPayload(line []byte) (prefix, payload, eol []byte, ok bool) {
	stripped := bytes.TrimRight(line, "\r\n")
	eol = line[len(stripped):]
	if len(eol) == 0 {
		eol = []byte("\n") // preserve the original terminator; default LF
	}
	if !bytes.HasPrefix(stripped, []byte("data:")) {
		return nil, nil, eol, false
	}
	payload = bytes.TrimLeft(stripped[5:], asciiSpace)
	return stripped[:len(stripped)-len(payload)], payload, eol, true
}

// thinkingStream is an SSE response minus malformed or trailing empty thinking:
// the streamed form of the JSON-path removal. Empty thinking blocks are held in
// a single queue: unsigned empty blocks drop at content_block_stop anywhere in
// the stream, shifting later block indexes down so the client sees 0..n-1;
// signed empty blocks release immediately before text, or wait after text until
// either a following block (such as tool_use) needs the signature or message end
// drops them as trailing noise. event:/id:/comment lines wait for their data
// line, and payloadless events wait for their blank line so dropped events leave
// no orphan headers.
type thinkingStream struct {
	r            *bufio.Reader
	buf          []byte          // the start of a line whose end has not arrived yet
	cr           bool            // the last read ended on a bare CR whose line already went on
	out          [][]byte        // lines ready for the relay loop
	pending      [][]byte        // lines awaiting the event's data line or decision
	seenText     bool            // a text block has started in the current message
	held         []*heldThinking // empty thinking block(s) awaiting proof they carry text, a signature before tool_use, or end of message
	heldTail     *heldThinking   // heldThinking awaiting the blank line of its last absorbed event
	dropped      []int           // upstream indexes of dropped blocks
	swallowBlank bool            // the blank line closing a dropped stop
	hadData      bool            // this event already relayed a data line with a payload
	emptyData    bool            // this event names a type or has an empty data field, and no payload yet: undecided
	err          error
}

type heldLine struct {
	line []byte
	obj  *doc
}

type heldThinking struct {
	index  int
	signed bool
	closed bool
	lines  []heldLine
}

// fill takes one read: whatever the upstream has sent so far, never waiting
// past it, and feeds every whole line in it. SSE ends a line at CRLF, LF or
// a bare CR. A line whose CR is the last byte the upstream has sent goes on
// at once, so a bare-CR terminal event ends the reply without waiting for
// the next byte. An LF opening the next read is then the second half of that
// CRLF: SSE reads the CR alone as the same line end, so the LF is dropped,
// never fed as a blank line that would end the event early; every event the
// client reads is unchanged. The start of a line whose end has not arrived
// waits in buf. A read error is kept and ends the stream after the bytes
// read with it.
func (t *thinkingStream) fill() {
	start := len(t.buf)
	buf := make([]byte, start+max(4096, start))
	copy(buf, t.buf)
	n, err := t.r.Read(buf[start:])
	if err != nil {
		t.err = err
	}
	buf = buf[:start+n]
	// A CR that ends the read may be the first half of a CRLF whose LF the
	// reader already holds: take the next byte while it costs no read.
	for n > 0 && buf[len(buf)-1] == '\r' && t.r.Buffered() > 0 {
		c, _ := t.r.ReadByte()
		buf = append(buf, c)
	}
	if t.cr && n > 0 {
		// cr is set only when its line ended the read, so buf held nothing
		// before this read: buf[0] is the read's first byte.
		t.cr = false
		if buf[0] == '\n' {
			buf = buf[1:]
		}
	}
	for {
		i := bytes.IndexAny(buf, "\r\n")
		if i < 0 {
			break
		}
		end := i + 1
		if buf[i] == '\r' {
			if end == len(buf) {
				t.cr = true
			} else if buf[end] == '\n' {
				end++
			}
		}
		// Capped at its own length, so appending to a line never writes
		// over the next.
		t.feed(buf[:end:end])
		buf = buf[end:]
	}
	t.buf = buf
}

// Partial lines in either read buffer cannot guarantee a nonblocking readline.
func (t *thinkingStream) hasBuffered() bool { return len(t.out) > 0 }

// readline returns the next line; at the end of the stream or a read error it
// returns what is left first, then the error (io.EOF for a clean end).
func (t *thinkingStream) readline() ([]byte, error) {
	for len(t.out) == 0 {
		if t.err != nil {
			if len(t.buf) > 0 {
				// The stream's last line, ended by the stream itself.
				t.feed(t.buf)
				t.buf = nil
			}
			t.finishHeld()
			if !t.emptyData {
				// A stream cut mid empty-event dies with it: relaying its
				// header and empty data line without the deciding blank
				// would hand the client the unparsable event anyway.
				t.out = append(t.out, t.pending...)
			}
			t.pending = nil
			if len(t.out) == 0 {
				return nil, t.err
			}
			break
		}
		t.fill()
	}
	line := t.out[0]
	t.out = t.out[1:]
	return line, nil
}

// inHand takes every whole line already read that readline has not returned,
// in stream order: the decided lines, then those still waiting on their
// event's data line or blank line. cut is the start of a line whose
// terminator has not arrived. It is handed over apart and never relayed as
// read: SSE ignores an unterminated line, and ending it would make a cut-off
// field ("event: message_st") a complete, wrong one. It never reads the
// upstream.
func (t *thinkingStream) inHand() (lines [][]byte, cut []byte) {
	lines, cut = append(t.out, t.pending...), t.buf
	t.out, t.pending, t.buf = nil, nil, nil
	return lines, cut
}

// terminalName is the event line that closes a terminal event of kind when
// the reply ends at its data line while the upstream has sent only the start
// of a later line (cut, no terminator yet). If cut is the start of the event's
// own name ("eve", "event: message_st", "event:message_stop"), that name is
// written whole, in the upstream's spelling, so the client reads the event
// under the name the upstream was sending; the name comes from the data's
// type, never from the cut bytes. Any other cut line gives nil: it is dropped,
// as SSE drops an unterminated line.
func terminalName(cut []byte, kind string, eol []byte) []byte {
	if len(cut) == 0 {
		return nil
	}
	for _, name := range []string{"event: " + kind, "event:" + kind} {
		if bytes.HasPrefix([]byte(name), cut) {
			return append([]byte(name), eol...)
		}
	}
	return nil
}

// bareDataField reports an SSE line that is the data field name alone, with
// no colon: SSE reads a line with no colon as a field name with an empty
// value, so this is a data field with an empty value (#689). The name is the
// "data:" prefix every data line starts with (dataPayload), minus its colon:
// raw line bytes of a streamed reply, never a decoded JSON key, so the
// listing-shape guard (#767) needs no exemption for it.
func bareDataField(stripped []byte) bool {
	field := []byte("data:")
	return bytes.Equal(stripped, field[:len(field)-1])
}

func intField(d *doc, key string) (int, bool) {
	sp, ok := d.last(key)
	if !ok {
		return 0, false
	}
	raw := d.b[sp.Start:sp.End]
	if bytes.ContainsAny(raw, ".eE") {
		return 0, false
	}
	n, err := strconv.Atoi(string(raw))
	return n, err == nil
}

func (t *thinkingStream) feed(line []byte) {
	stripped := bytes.TrimRight(line, "\r\n")
	if len(stripped) == 0 {
		t.feedBlank(line)
		return
	}
	if t.swallowBlank {
		// Every line up to the blank belongs to the dropped stop event: an
		// empty data: continuation relayed here would land, orphaned, at the
		// head of the next event.
		return
	}
	bareData := bareDataField(stripped) // SSE: a field with no colon has an empty value
	if !bareData && !bytes.HasPrefix(stripped, []byte("data:")) {
		if !t.hadData && (bytes.HasPrefix(stripped, []byte("event:")) || bytes.Equal(stripped, []byte("event"))) {
			// A named event is empty until a payload line arrives: Claude
			// Code's SDK dispatches "event: X" with no data line as data ""
			// and fails the same JSON parse.
			t.emptyData = true
		}
		t.pending = append(t.pending, line)
		return
	}
	t.feedData(line, bareData)
}

// feedBlank closes the current event at its blank line.
func (t *thinkingStream) feedBlank(line []byte) {
	switch {
	case t.emptyData:
		// The event ended with no data payload (only empty data lines, or
		// none at all). No client
		// can parse "" as JSON (issue #689: llmgate heartbeats arrived as
		// "event: content_block_delta" + "data:" and Claude Code died on
		// the unparsable chunk), so the event carries nothing and the
		// relay drops it whole: pending holds its header lines and its
		// empty data line, and this blank line goes with them, so the
		// bytes read exactly as a stream that never emitted it. The
		// filter authors no empty data line itself — its one self-written
		// event carries JSON — so it is the upstream gateway's, and the
		// verbatim relay is what delivered it. Empty events are never
		// terminal (a terminal event's data is JSON), and a held thinking
		// start keeps waiting for its next real data event.
		t.pending = nil
	case t.swallowBlank:
		t.swallowBlank = false
		t.pending = nil
	case t.heldTail != nil:
		t.absorbHeld(t.heldTail, line, nil)
		t.heldTail = nil
	default:
		t.out = append(append(t.out, t.pending...), line)
		t.pending = nil
	}
	t.hadData, t.emptyData = false, false
}

// needsParse reports whether a data payload must be parsed to decide this
// line: held blocks or a pending drop read every event, and only block-start
// and message-start events carry the fields the filter reads.
func (t *thinkingStream) needsParse(payload []byte) bool {
	return len(t.held) > 0 || (len(t.dropped) > 0 && bytes.Contains(payload, []byte(`"index"`))) ||
		bytes.Contains(payload, []byte(`"content_block_start"`)) || bytes.Contains(payload, []byte(`"message_start"`))
}

// startBlock handles a content_block_start payload: a text block marks the
// message as having text, an empty thinking block is held when it is unsigned
// or text has been seen. It returns true when the line was absorbed into a
// held block, false when it relays normally.
func (t *thinkingStream) startBlock(line []byte, obj *doc) bool {
	idx, ok := intField(obj, "index")
	if !ok {
		return false
	}
	cb, ok := obj.last("content_block")
	if !ok {
		return false
	}
	switch {
	case isTextBlock(obj.b, cb):
		t.seenText = true
	case emptyThinking(obj.b, cb):
		signed := hasSignature(obj.b, cb)
		if !signed || t.seenText {
			hb := &heldThinking{index: idx, signed: signed}
			t.held = append(t.held, hb)
			t.absorbHeld(hb, line, obj)
			return true
		}
	}
	return false
}

// feedData handles a data (or bare "data") line of the current event.
func (t *thinkingStream) feedData(line []byte, bareData bool) {
	var payload []byte
	if !bareData {
		_, payload, _, _ = dataPayload(line)
	}
	if len(payload) == 0 && t.bufferEmptyData(line) {
		return
	}
	// A payload line makes the event real; an empty line after one is just a
	// continuation of it (valid trailing whitespace) and relays as any data
	// line below — swallowing either would merge the event into the next.
	t.hadData, t.emptyData = true, false
	obj, kind := t.parseEventType(payload)
	if len(t.held) > 0 {
		t.heldTail = nil
		if t.handleHeld(kind, line, obj) {
			return
		}
	}
	if obj != nil && kind == "message_start" {
		t.seenText = false
	}
	if obj != nil && kind == "content_block_start" && t.startBlock(line, obj) {
		return
	}
	t.out = append(t.out, t.pending...)
	t.pending = nil
	t.out = append(t.out, t.reindex(line, obj))
}

func (t *thinkingStream) bufferEmptyData(line []byte) bool {
	if !t.hadData {
		// Possibly an empty event: the blank line decides, so buffer this line
		// with the header lines instead of relaying it. If a data line with a
		// payload follows before the blank, the event is not empty — SSE joins
		// data lines with newlines, so this line only adds JSON whitespace
		// around the payload — and everything releases in order.
		t.pending = append(t.pending, line)
		t.emptyData = true
		return true
	}
	if t.heldTail != nil {
		t.heldTail.lines = append(t.heldTail.lines, heldLine{line: line})
		return true
	}
	return false
}

func (t *thinkingStream) parseEventType(payload []byte) (*doc, string) {
	if !t.needsParse(payload) {
		return nil, ""
	}
	obj := parseDoc(payload)
	if obj == nil {
		return nil, ""
	}
	kind, _ := obj.str("type")
	return obj, kind
}

// handleHeld decides the fate of held empty thinking block(s): unsigned empty
// blocks drop at content_block_stop anywhere in the stream; signed empty blocks
// release immediately before seenText, or wait after seenText until either a
// following block (such as tool_use) needs the signature or message end drops
// them as trailing noise. Returns true when line was absorbed or relayed.
func (t *thinkingStream) handleHeld(kind string, line []byte, obj *doc) bool {
	if obj == nil {
		t.releaseHeld()
		return false
	}
	last := t.held[len(t.held)-1]
	switch kind {
	case "ping":
		if !t.seenText {
			t.releaseHeld()
			return false
		}
		t.out = append(t.out, t.pending...)
		t.pending = nil
		t.out = append(t.out, line)
		return true
	case "content_block_delta":
		if t.heldDelta(last, line, obj) {
			return true
		}
	case "content_block_stop":
		if t.heldStop(last, line, obj) {
			return true
		}
	case "message_delta", "message_stop", "error":
		t.finishHeld()
		return false
	case "content_block_start":
		if t.heldStart(last, line, obj) {
			return true
		}
	}
	t.releaseHeld()
	return false
}

// heldDelta decides a content_block_delta aimed at the last held block: a
// signature or empty-thinking delta joins the hold, a real delta ends it.
// It returns true when the line was absorbed; false means the caller
// releases the held blocks and relays the line.
func (t *thinkingStream) heldDelta(last *heldThinking, line []byte, obj *doc) bool {
	if last.closed {
		return false
	}
	idx, ok := intField(obj, "index")
	if !ok || idx != last.index {
		return false
	}
	dsp, ok := obj.last("delta")
	if !ok || obj.b[dsp.Start] != '{' {
		return false
	}
	d := docAt(obj.b, dsp)
	dt, _ := d.str("type")
	switch dt {
	case "signature_delta":
		if sig, ok := d.str("signature"); ok && sig != "" {
			last.signed = true
			if !t.seenText {
				return false
			}
		}
		t.absorbHeld(last, line, obj)
		return true
	case "thinking_delta":
		if th, ok := d.str("thinking"); !ok || th == "" {
			if !t.seenText {
				return false
			}
			t.absorbHeld(last, line, obj)
			return true
		}
	}
	return false
}

// heldStop decides a content_block_stop aimed at the last held block: an
// unsigned block drops, a signed one holds while text is pending and closes
// after it. It returns true when the line was absorbed or the block dropped;
// false means the caller releases the held blocks and relays the line.
func (t *thinkingStream) heldStop(last *heldThinking, line []byte, obj *doc) bool {
	if last.closed {
		return false
	}
	idx, ok := intField(obj, "index")
	if !ok || idx != last.index {
		return false
	}
	if !last.signed {
		t.dropped = append(t.dropped, last.index)
		t.held = t.held[:len(t.held)-1]
		t.pending = nil
		t.swallowBlank = true
		return true
	}
	if !t.seenText {
		return false
	}
	last.closed = true
	t.absorbHeld(last, line, obj)
	return true
}

// heldStart handles a content_block_start after a closed held block: another
// empty thinking block starts its own hold. It returns true when the line was
// absorbed; false means the caller releases the held blocks and relays the line.
func (t *thinkingStream) heldStart(last *heldThinking, line []byte, obj *doc) bool {
	if !last.closed || !t.seenText {
		return false
	}
	idx, ok := intField(obj, "index")
	if !ok {
		return false
	}
	cb, ok := obj.last("content_block")
	if !ok || !emptyThinking(obj.b, cb) {
		return false
	}
	hb := &heldThinking{index: idx, signed: hasSignature(obj.b, cb)}
	t.held = append(t.held, hb)
	t.absorbHeld(hb, line, obj)
	return true
}

func (t *thinkingStream) absorbHeld(hb *heldThinking, line []byte, obj *doc) {
	for _, pl := range t.pending {
		hb.lines = append(hb.lines, heldLine{line: pl})
	}
	t.pending = nil
	hb.lines = append(hb.lines, heldLine{line: line, obj: obj})
	t.heldTail = hb
}

func (t *thinkingStream) releaseHeld() {
	if len(t.held) == 0 {
		return
	}
	for _, hb := range t.held {
		for _, hl := range hb.lines {
			if hl.obj != nil {
				t.out = append(t.out, t.reindex(hl.line, hl.obj))
			} else {
				t.out = append(t.out, hl.line)
			}
		}
	}
	t.held = nil
	t.heldTail = nil
}

func (t *thinkingStream) finishHeld() {
	if len(t.held) == 0 {
		return
	}
	if t.seenText {
		t.dropHeld()
	} else {
		t.releaseHeld()
	}
}

func (t *thinkingStream) dropHeld() {
	for _, hb := range t.held {
		t.dropped = append(t.dropped, hb.index)
	}
	t.held = nil
	t.heldTail = nil
}

func (t *thinkingStream) reindex(line []byte, obj *doc) []byte {
	if len(t.dropped) == 0 || obj == nil {
		return line
	}
	idx, ok := intField(obj, "index")
	if !ok {
		return line
	}
	shift := 0
	for _, d := range t.dropped {
		if d < idx {
			shift++
		}
	}
	if shift == 0 {
		return line
	}
	sp, _ := obj.last("index")
	payload, _ := (&canon{ascii: true}).encode(obj.b, []Edit{{Start: sp.Start, End: sp.End, Raw: []byte(strconv.Itoa(idx - shift))}})
	prefix, _, eol, _ := dataPayload(line)
	return append(append(append([]byte{}, prefix...), payload...), eol...)
}

// relayStream batches flushes across ready lines, never leaving writes pending
// across a potentially blocking read. It returns on EOF, a terminal event,
// or a read or write error.
func (s *Server) relayStream(rq *request, t lineSource, sidecar *UsageSidecar, requested *string, answerAs string) (readErr, writeErr error) {
	sr := &streamRelay{s: s, rq: rq, t: t, sidecar: sidecar, requested: requested, answerAs: answerAs, needles: parseNeedles}
	if sidecar != nil || answerAs != "" {
		sr.needles = captureNeedles
	}
	return sr.run()
}

// streamRelay is one relayStream run: the line source, the flush-batching
// write state, and the capture the widening needles enable.
type streamRelay struct {
	s         *Server
	t         lineSource
	rq        *request
	sidecar   *UsageSidecar
	requested *string
	answerAs  string
	needles   [][]byte
	rec       *record
	dirty     bool
}

func (sr *streamRelay) flush() error {
	if !sr.dirty {
		return nil
	}
	sr.dirty = false
	return sr.rq.flush()
}

func (sr *streamRelay) write(b []byte) error {
	if _, err := sr.rq.w.Write(b); err != nil {
		return err
	}
	sr.dirty = true
	return nil
}

// run is the relay loop: read one line, relay it — rewriting and parsing only
// the events the needles flag — and stop on EOF or a terminal event.
func (sr *streamRelay) run() (readErr, writeErr error) {
	for {
		if sr.dirty && !sr.t.hasBuffered() {
			if err := sr.flush(); err != nil {
				return nil, err
			}
		}
		line, err := sr.t.readline()
		if err != nil {
			// Upstream EOF, including a truncated stream with no message_stop.
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return err, sr.flush()
		}
		prefix, payload, eol, isData := dataPayload(line)
		if !isData || bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte("data: [DONE]")) {
			if err := sr.write(line); err != nil {
				return nil, err
			}
			continue
		}
		// Hot-path pre-filter: text deltas dominate streaming traffic and carry
		// neither tool_use ids nor message_stop. A substring scan skips the
		// parse for ~95%+ of events; any event holding a needle is parsed, even
		// if the match is in text content (a wasted parse, harmless).
		if !containsAny(payload, sr.needles) {
			if err := sr.write(line); err != nil {
				return nil, err
			}
			continue
		}
		terminal, err := sr.relayPayload(line, prefix, payload, eol)
		if err != nil {
			return nil, err
		}
		if terminal {
			return nil, nil
		}
	}
}

// relayPayload relays one data line that passed the pre-filter: it rewrites
// ids in place, writes the line, finishes a terminal event, and observes
// usage for the sidecar. terminal reports whether the event ends the reply.
func (sr *streamRelay) relayPayload(line, prefix, payload, eol []byte) (terminal bool, err error) {
	if out, changed := sr.s.rewrite(payload, sr.answerAs, false, sr.rq.preserveIDs); changed {
		// Rewrite the data line in place: same "data:" prefix, same
		// terminator. The blank line that closes the SSE event is a
		// separate line and still arrives on the next read.
		payload = out
		line = append(append(append(make([]byte, 0, len(prefix)+len(out)+len(eol)), prefix...), out...), eol...)
	}
	if err := sr.write(line); err != nil {
		return false, err
	}
	d := parseDoc(payload)
	kind := ""
	if d != nil {
		kind, _ = d.str("type")
	}
	terminal = terminalEvent(kind)
	// Terminal events end without another read. Relay any remaining fields
	// in the event, adding its closing blank line if it has not arrived.
	if terminal {
		if err := relayTail(sr.t, kind, eol, sr.write); err != nil {
			return false, err
		}
	}
	// Flush ahead of capture, which can write to disk, and before ending
	// the reply on a terminal event.
	if terminal || sr.sidecar != nil {
		if err := sr.flush(); err != nil {
			return false, err
		}
	}
	if sr.sidecar != nil {
		sr.rec = sr.sidecar.observe(d, sr.rec, sr.requested)
	}
	return terminal, nil
}

// relayTail writes what the terminal event still owes the client: every field
// line already in hand until the event's blank line, else the terminator (and
// the event name, when cut is the start of it; see terminalName).
func relayTail(t lineSource, kind string, eol []byte, write func([]byte) error) error {
	lines, cut := t.inHand()
	for _, rest := range lines {
		if err := write(rest); err != nil {
			return err
		}
		if len(bytes.TrimRight(rest, "\r\n")) == 0 {
			eol = nil
			break
		}
	}
	if len(eol) == 0 {
		return nil
	}
	if name := terminalName(cut, kind, eol); name != nil {
		if err := write(name); err != nil {
			return err
		}
	}
	return write(eol)
}

func containsAny(b []byte, needles [][]byte) bool {
	for _, n := range needles {
		if bytes.Contains(b, n) {
			return true
		}
	}
	return false
}
