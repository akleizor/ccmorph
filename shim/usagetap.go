package shim

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TapUsage shares one bounded wire observer between the monthly gate and the
// per-attempt lease. Neither needs a receipt, a response id or a Stop hook.
func TapUsage(r *http.Response, lease *Lease, pending func(string, int64, int64, int64, int64)) {
	TapUsageReceipt(r, lease, pending, nil)
}

// TapUsageReceipt attaches the bounded wire observer and, when receipt names a
// profile, writes a schema-1 usage receipt for responses that do not pass
// through a downstream gateway shim.
func TapUsageReceipt(r *http.Response, lease *Lease, pending func(string, int64, int64, int64, int64), receipt *TapReceipt) {
	hasReceipt := receipt != nil && receipt.Profile != ""
	if r.Body == nil || (lease == nil && pending == nil && !hasReceipt) {
		return
	}
	success := r.StatusCode >= 200 && r.StatusCode < 300
	sse := strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "text/event-stream")
	// Only a complete, pre-inference refusal with no usage can release a hold.
	refused := !sse && (r.StatusCode == 400 || r.StatusCode == 401 || r.StatusCode == 403 || r.StatusCode == 404 || r.StatusCode == 429)
	if !success && (!refused || lease == nil) {
		return
	}
	r.Body = &usageTapReader{ReadCloser: r.Body, lease: lease, pending: pending, receipt: receipt, sse: sse, refused: refused, gz: strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip"), fixedLen: r.ContentLength > 0, left: r.ContentLength}
}

const maxJSONCapture = 4 << 20

type wireObserved struct {
	responseID string
	startedAt  string
	model      string
	usage      wireUsage
}

type usageTapReader struct {
	io.ReadCloser
	lease                           *Lease
	pending                         func(string, int64, int64, int64, int64)
	receipt                         *TapReceipt
	sse, gz, refused, invalid, done bool
	cr                              bool // last read ended on a bare CR: drop a leading LF
	fixedLen                        bool // response promised a positive Content-Length
	unpacked                        bool // gzip body decoded once a complete read arrived
	left                            int64
	buf                             []byte
	eventName                       []byte
	dataBuf                         []byte
	hasData                         bool
	once                            sync.Once
	seen                            wireObserved
}

type wireUsage struct {
	Input    *int64 `json:"input_tokens"`
	Output   *int64 `json:"output_tokens"`
	Read     int64  `json:"cache_read_input_tokens"`
	Write    int64  `json:"cache_creation_input_tokens"`
	Creation struct {
		Five int64 `json:"ephemeral_5m_input_tokens"`
		Hour int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Prompt        *int64 `json:"prompt_tokens"`
	Completion    *int64 `json:"completion_tokens"`
	PromptDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	Cost json.RawMessage `json:"cost"`
}

type wireMessage struct {
	ID    string          `json:"id"`
	Model string          `json:"model"`
	Usage json.RawMessage `json:"usage"`
	Cost  json.RawMessage `json:"cost"`
}

func (u *usageTapReader) Read(p []byte) (int, error) {
	n, err := u.ReadCloser.Read(p)
	if u.done || u.invalid {
		return n, err
	}
	if err != nil && err != io.EOF {
		u.invalid = true
		return n, err
	}
	if u.left > 0 {
		u.left -= int64(n)
		if err == io.EOF && u.left > 0 {
			u.invalid = true
			return n, err
		}
	}
	if u.sse && !u.gz {
		u.scan(p[:n])
	} else if len(u.buf)+n <= maxJSONCapture {
		u.buf = append(u.buf, p[:n]...)
	} else {
		u.invalid = true
	}
	// The promised byte count completing is not the stream's end: a consumer
	// that stops reading after the last Content-Length byte and Closes has
	// still abandoned an unterminated SSE frame, and Close's report(false)
	// must preserve the hold for the retry that pays. A completed body still
	// has to be decoded (gzip) and its complete events and JSON handled now,
	// because the caller may Close without ever reading io.EOF.
	if err == io.EOF {
		u.finish()
	} else if u.fixedLen && u.left == 0 {
		u.completeBody()
	}
	return n, err
}

func (u *usageTapReader) Close() error {
	// Partial counters still count against a monthly cap, never as a refund.
	// Never flush a pending event here: a stream closed before its blank-line
	// boundary is unfinished, and report(false) preserves the hold for the
	// retry that pays.
	u.report(false)
	return u.ReadCloser.Close()
}

// sseEventField returns the event type carried by an SSE "event:" line.
func sseEventField(line []byte) ([]byte, bool) {
	line = bytes.TrimRight(line, "\r\n")
	if !bytes.HasPrefix(line, []byte("event:")) {
		return nil, bytes.Equal(line, []byte("event"))
	}
	return bytes.TrimSpace(line[len("event:"):]), true
}

func failClosedSSEEvent(name []byte) bool {
	return bytes.Equal(name, []byte("error")) || bytes.Equal(name, []byte("response.failed")) || bytes.Equal(name, []byte("response.incomplete"))
}

func (u *usageTapReader) scanLine(line []byte) {
	if len(bytes.TrimRight(line, "\r\n")) == 0 {
		u.flushEvent()
		return
	}
	if name, ok := sseEventField(line); ok {
		u.eventName = append(u.eventName[:0], name...)
		return
	}
	_, payload, _, ok := dataPayload(line)
	if !ok {
		return
	}
	if !u.hasData {
		u.dataBuf = append(u.dataBuf[:0], payload...)
		u.hasData = true
		return
	}
	if len(u.dataBuf)+1+len(payload) > maxJSONCapture {
		u.invalid = true
		return
	}
	u.dataBuf = append(u.dataBuf, '\n')
	u.dataBuf = append(u.dataBuf, payload...)
}

func (u *usageTapReader) flushEvent() {
	name, data, hasData := u.eventName, u.dataBuf, u.hasData
	u.eventName, u.dataBuf, u.hasData = u.eventName[:0], u.dataBuf[:0], false
	if failClosedSSEEvent(name) {
		u.invalid = true
		return
	}
	if hasData {
		u.event(bytes.TrimSpace(data))
	}
}

// scan frames SSE lines the way the relay's parser does: a line ends at
// CRLF, LF or a bare CR. A CR ending a read is a line end at once; a leading
// LF on the next read is the second half of that CRLF and is dropped, never
// read as a blank line ending the event early.
func (u *usageTapReader) scan(chunk []byte) {
	for len(chunk) > 0 && !u.done && !u.invalid {
		if u.cr {
			u.cr = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		i := bytes.IndexAny(chunk, "\r\n")
		if i < 0 {
			if len(u.buf)+len(chunk) > maxJSONCapture {
				u.invalid = true
				return
			}
			u.buf = append(u.buf, chunk...)
			return
		}
		line := chunk[:i]
		if len(u.buf)+len(line) > maxJSONCapture {
			u.invalid = true
			return
		}
		if len(u.buf) > 0 {
			line = append(u.buf, line...)
			u.buf = nil
		}
		if chunk[i] == '\r' {
			if i == len(chunk)-1 {
				u.scanLine(line)
				u.cr = true
				return
			}
			if chunk[i+1] == '\n' {
				chunk = chunk[i+2:]
			} else {
				chunk = chunk[i+1:]
			}
		} else {
			chunk = chunk[i+1:]
		}
		u.scanLine(line)
	}
}

func (u *usageTapReader) event(data []byte) {
	if len(data) == 0 {
		return // empty-data SSE keepalive, not a malformed event
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		u.report(true)
		return
	}
	var ev struct {
		wireMessage
		Type     string          `json:"type"`
		Message  wireMessage     `json:"message"`
		Response wireMessage     `json:"response"`
		Error    json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type == "error" || ev.Type == "response.failed" || ev.Type == "response.incomplete" || len(ev.Error) > 0 && string(ev.Error) != "null" {
		u.invalid = true
		return
	}
	switch ev.Type {
	case "message_start":
		u.observe(ev.Message)
	case "response.completed":
		u.observe(ev.Response)
	default:
		u.observe(ev.wireMessage)
	}
	if ev.Type == "message_stop" || ev.Type == "response.completed" {
		u.report(true)
	}
}

func (u *usageTapReader) observe(m wireMessage) {
	if m.ID != "" && u.seen.responseID == "" {
		u.seen.responseID = m.ID
		u.seen.startedAt = utcStamp(time.Now().UTC())
	}
	if m.Model != "" {
		u.seen.model = m.Model
	}
	// Decoding into the existing value merges cumulative stream updates.
	if len(m.Usage) > 0 && string(m.Usage) != "null" {
		if json.Unmarshal(m.Usage, &u.seen.usage) != nil {
			u.invalid = true
		}
	}
	if len(m.Cost) > 0 {
		u.seen.usage.Cost = m.Cost
	}
}

func (u *usageTapReader) finish() {
	if u.invalid || u.done {
		return
	}
	if u.gz && !u.unpackGzip() {
		return
	}
	if u.sse {
		// A final line need not end in a newline, but must be terminal.
		if len(u.buf) > 0 {
			u.scanLine(u.buf)
			u.buf = nil
		}
		if !u.invalid {
			u.flushEvent()
		}
		return
	}
	u.finishJSON()
}

// completeBody runs when a promised Content-Length is exhausted, which may
// happen without Read ever returning io.EOF. At that point the whole body has
// arrived: decode it and process complete events and JSON, but never flush a
// pending SSE event or line that has no blank-line terminator — that frame is
// unfinished until EOF or a terminator arrives, and Close must preserve the
// hold.
func (u *usageTapReader) completeBody() {
	if u.invalid || u.done {
		return
	}
	if u.gz && !u.unpackGzip() {
		return
	}
	if u.sse {
		return
	}
	u.finishJSON()
}

func (u *usageTapReader) finishJSON() {
	var m wireMessage
	if len(u.buf) > 0 && json.Unmarshal(u.buf, &m) != nil {
		return
	}
	if u.refused && len(m.Usage) == 0 && len(m.Cost) == 0 {
		u.lease.settle(0, true)
		return
	}
	if u.refused {
		return
	} // Any reported usage makes an error potentially billable.
	u.observe(m)
	u.report(true)
}

func (u *usageTapReader) unpackGzip() bool {
	if u.unpacked {
		return true
	}
	gr, err := gzip.NewReader(bytes.NewReader(u.buf))
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(gr, maxJSONCapture+1))
	gr.Close()
	if err != nil || len(raw) > maxJSONCapture {
		return false
	}
	u.unpacked = true
	u.buf = nil
	if u.sse {
		u.scan(raw)
	} else {
		u.buf = raw
	}
	return true
}

func (u *usageTapReader) settleUsage(w wireUsage, in, out int64, badCached bool) {
	if len(w.Cost) > 0 {
		u.lease.settle(explicitMicro(w.Cost))
		return
	}
	if w.Input == nil || w.Output == nil || u.seen.model == "" || badCached {
		return
	}
	// A background refresh can populate the cache between turns.
	p, ok := CachedOwnedPriceBook("").lookup(u.seen.model)
	if !ok {
		return
	}
	u.lease.settle(p.micro(in, w.Read, w.Write, w.Creation.Hour, out))
}

func normalizeWireUsage(w wireUsage) (wireUsage, int64, int64, bool) {
	if w.Prompt != nil {
		w.Input = w.Prompt
		w.Output = w.Completion
	}
	var in, out int64
	if w.Input != nil {
		in = *w.Input
	}
	if w.Output != nil {
		out = *w.Output
	}
	cached := max(w.InputDetails.Cached, w.PromptDetails.Cached)
	badCached := cached < 0 || cached > in || (cached > 0 && w.Read != 0)
	if !badCached && cached > 0 {
		in -= cached
		w.Read = cached
	}
	return w, in, out, badCached
}

func (u *usageTapReader) report(complete bool) {
	u.once.Do(func() {
		u.done = true
		w, in, out, badCached := normalizeWireUsage(u.seen.usage)
		if u.pending != nil && !u.refused && u.seen.model != "" {
			u.pending(u.seen.model, in, w.Read, w.Write, out)
		}
		if !u.refused && !u.invalid {
			writeWireReceipt(u.receipt, u.seen.responseID, u.seen.model, u.seen.startedAt, w, in, out, badCached, complete)
		}
		if u.lease != nil && complete && !u.invalid {
			u.settleUsage(w, in, out, badCached)
		}
	})
}

// Round only once, up to a whole micro-USD. Decimal rates per million tokens
// are already micro-USD per token. No binary floating-point balance or sum.
func ceilMicro(v *big.Rat) (int64, bool) {
	if v.Sign() < 0 {
		return 0, false
	}
	n, r := new(big.Int).QuoRem(v.Num(), v.Denom(), new(big.Int))
	if r.Sign() != 0 {
		n.Add(n, big.NewInt(1))
	}
	return n.Int64(), n.IsInt64()
}

func explicitMicro(raw []byte) (int64, bool) {
	if len(raw) > 64 || !json.Valid(raw) || len(raw) == 0 || raw[0] < '0' || raw[0] > '9' {
		return 0, false
	}
	if i := bytes.IndexAny(raw, "Ee"); i >= 0 {
		if _, err := strconv.ParseInt(string(raw[i+1:]), 10, 16); err != nil {
			return 0, false
		}
	}
	v, ok := new(big.Rat).SetString(string(raw))
	if !ok {
		return 0, false
	}
	return ceilMicro(v.Mul(v, big.NewRat(1000000, 1)))
}

func (p price) micro(in, read, write, hour, out int64) (int64, bool) {
	if write == 0 {
		write = hour
	}
	if hour < 0 || hour > write || (in == 0 && read == 0 && write == 0 && out == 0) {
		return 0, false
	}
	rate := func(v *float64) float64 {
		if v == nil {
			return p.Input
		}
		return *v
	}
	sum := new(big.Rat)
	for _, part := range []struct {
		count int64
		rate  float64
	}{{in, p.Input}, {out, p.Output}, {read, rate(p.CacheRead)}, {write - hour, rate(p.CacheWrite)}, {hour, p.write1hRate()}} {
		if part.count < 0 || part.rate < 0 {
			return 0, false
		}
		v, ok := new(big.Rat).SetString(strconv.FormatFloat(part.rate, 'g', -1, 64))
		if !ok {
			return 0, false
		}
		sum.Add(sum, v.Mul(v, big.NewRat(part.count, 1)))
	}
	return ceilMicro(sum)
}
