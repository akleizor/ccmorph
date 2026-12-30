package shim

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// sseBody feeds a stream to the tap in the exact read sizes a socket would
// deliver and records whether the consumer closed it (Close, no EOF).
type sseBody struct {
	r      *strings.Reader
	closed bool
}

func (b *sseBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *sseBody) Close() error               { b.closed = true; return nil }

type tapResult struct {
	left    int64
	pending int
	closed  bool
	invalid bool
}

// tapStream runs one metered SSE attempt: hold 5 of a 10 micro-USD allowance,
// a message_start whose explicit usage cost is 4, then the case's own tail.
// Each chunk is fed as its own read; drain false stops after the chunks and
// closes the body without an EOF, the early-Close path.
func tapStream(t *testing.T, chunks []string, drain bool) tapResult {
	t.Helper()
	a := meter(10, 5)
	l, ok := a.Acquire()
	if !ok || a.left() != 5 {
		t.Fatalf("acquire: ok=%v left=%d", ok, a.left())
	}
	body := &sseBody{r: strings.NewReader(strings.Join(chunks, ""))}
	resp := &http.Response{
		StatusCode:    200,
		Header:        http.Header{"Content-Type": {"text/event-stream"}},
		ContentLength: -1,
		Body:          body,
	}
	pending := 0
	TapUsage(resp, l, func(string, int64, int64, int64, int64) { pending++ })
	u := resp.Body.(*usageTapReader)
	for _, c := range chunks {
		p := make([]byte, len(c))
		n, err := resp.Body.Read(p)
		if n != len(c) || err != nil && err != io.EOF {
			t.Fatalf("read %q: n=%d err=%v", c, n, err)
		}
	}
	if drain {
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return tapResult{left: a.left(), pending: pending, closed: body.closed, invalid: u.invalid}
}

func TestTapSSECloseAndFraming(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"model":"m","usage":{"cost":0.000004}}}`
	const stop = `data: {"type":"message_stop"}`
	const stopCost = `data: {"type":"message_stop","usage":{"cost":0.000004}}`
	big := strings.Repeat(" ", maxJSONCapture/2)
	for _, tc := range []struct {
		name   string
		chunks []string
		drain  bool
		want   tapResult
	}{
		// A body closed before the event's blank-line boundary is unfinished:
		// report(false) preserves the full hold, never settling to actual cost
		// (#2277), even when the buffered data line is a terminal event.
		{"closed-mid-line-hold", []string{start + "\n\n", stopCost}, false, tapResult{left: 5, pending: 1}},
		{"closed-mid-event-hold", []string{start + "\n\n", stopCost + "\n"}, false, tapResult{left: 5, pending: 1}},
		{"eof-truncated-mid-frame", []string{start + "\n\n", `data: {"type":"message_stop"`}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"complete-blank-line-settles", []string{start + "\n\n", stop + "\n\n"}, true, tapResult{left: 6, pending: 1}},
		// SSE ends lines at CRLF, LF or a bare CR, like shim/sse.go.
		{"bare-cr-frames", []string{start + "\r\r" + stop + "\r\r"}, true, tapResult{left: 6, pending: 1}},
		{"crlf-frames", []string{start + "\r\n\r\n" + stop + "\r\n\r\n"}, true, tapResult{left: 6, pending: 1}},
		{"split-crlf-across-reads", []string{start + "\r", "\n\r\n" + stop + "\r\n\r\n"}, true, tapResult{left: 6, pending: 1}},
		{"split-crlf-multiline-event", []string{`data: {"type":"message_start",` + "\r", "\ndata: \"message\":{\"model\":\"m\",\"usage\":{\"cost\":0.000004}}}\r\n\r\n" + stop + "\r\n\r\n"}, true, tapResult{left: 6, pending: 1}},
		{"split-bare-cr-across-reads", []string{start + "\r", "\r" + stop + "\r\r"}, true, tapResult{left: 6, pending: 1}},
		// Empty-data keepalives are not events and must not invalidate the
		// response and strand the hold.
		{"empty-data-keepalives", []string{start + "\n\ndata:\ndata: \n\n", stop + "\n\n"}, true, tapResult{left: 6, pending: 1}},
		{"multiline-event", []string{start + "\n\n", `data: {"type":"message_stop",`, "\ndata: \"usage\":{\"cost\":0.000004}}\n\n"}, true, tapResult{left: 6, pending: 1}},
		// Fail-closed: named error frames and malformed non-empty data never settle.
		{"named-error-empty-data", []string{start + "\n\n", "event: error\ndata:\n\n", stop + "\n\n"}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"named-error-no-data", []string{start + "\n\n", "event: error\n\n", stop + "\n\n"}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"named-error-bare-cr", []string{start + "\r\r", "event: error\rdata:\r\r", stop + "\r\r"}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"named-response-failed", []string{start + "\n\n", "event: response.failed\ndata:\n\n", stop + "\n\n"}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"malformed-json", []string{start + "\n\n", "data: not-json\n\n", stop + "\n\n"}, true, tapResult{left: 5, pending: 1, invalid: true}},
		{"oversized-multiline-event", []string{start + "\n\n", `data: {` + big + "\ndata: \"type\":\"message_stop\"" + big + "}\n\n"}, true, tapResult{left: 5, pending: 1, invalid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tapStream(t, tc.chunks, tc.drain)
			if !got.closed {
				t.Fatal("body Close was not forwarded")
			}
			got.closed = false
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestUsageTapScanSplitsBareCRAndSplitCRLF(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"bare cr", []string{"event: error\rdata:\r\r"}},
		{"crlf split across reads", []string{"event: error\r", "\ndata:\r\n\r\n"}},
		{"crlf split within line", []string{"event: err", "or\r\ndata:\r", "\n\r\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tapStream(t, tc.chunks, true)
			if !got.closed || got.left != 5 || got.pending != 0 || !got.invalid {
				t.Fatalf("got %+v, want named error over CR/CRLF fail-closed and hold preserved", got)
			}
		})
	}
}
