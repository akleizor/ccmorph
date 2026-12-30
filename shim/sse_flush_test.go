package shim

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const flushPing = "event: ping\ndata: {\"type\":\"ping\"}\n\n"

type sseFlushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
	flushed int
}

func (w *sseFlushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.flushes++
	w.flushed = w.Body.Len()
}

type sseReadBoundary struct {
	*strings.Reader
	next func() (int, error)
}

func (r sseReadBoundary) Read(p []byte) (int, error) {
	if r.Len() == 0 {
		return r.next()
	}
	return r.Reader.Read(p)
}

func TestSSEFlushBoundaries(t *testing.T) {
	burst := strings.Repeat(flushPing, 10)
	stop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	fail := "event: error\ndata: {\"type\":\"error\"}\n\n"
	// fill consumes 4096 bytes, leaving only the cut line in bufio.Reader.
	fullRead := ": " + strings.Repeat("x", 4096-len(flushPing)-4) + "\n\n" + flushPing
	halfDelta := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{{TOKEN_\"}}\n\n"
	for _, tc := range []struct {
		name, in, want, beforeRead string
		nextErr                    error // nil means the relay must not read again
		masked                     bool
		flushes                    int
	}{
		{"burst_eof", burst, burst, burst, io.EOF, false, 1},
		{"single_then_stall", flushPing, flushPing, flushPing, errStall, false, 1},
		{"partial_buffer_then_stall", fullRead + ": cut", fullRead + ": cut", fullRead, errStall, false, 2},
		{"masked_burst", burst, burst, burst, io.EOF, true, 10},
		{"masked_held_delta_then_stall", flushPing + halfDelta, flushPing + halfDelta, flushPing, errStall, true, 2},
		{"message_stop", burst + stop + flushPing, burst + stop, "", nil, false, 1},
		{"error_missing_blank", burst + strings.TrimSuffix(fail, "\n"), burst + fail, "", nil, false, 1},
		{"masked_message_stop", flushPing + stop, flushPing + stop, "", nil, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &sseFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
			in := sseReadBoundary{strings.NewReader(tc.in), func() (int, error) {
				if tc.nextErr == nil {
					t.Fatal("terminal event read more upstream bytes")
				}
				if got := w.Body.String()[:w.flushed]; got != tc.beforeRead {
					t.Fatalf("flushed %q before upstream read, want %q", got, tc.beforeRead)
				}
				return 0, tc.nextErr
			}}
			var src lineSource = &thinkingStream{r: bufio.NewReaderSize(in, 64<<10)}
			if tc.masked {
				src = &unmaskStream{src: src, m: testMasker(t, "")}
			}
			rq := &request{w: w, rc: http.NewResponseController(w)}
			readErr, writeErr := (&relayFlow{s: NewServer(""), rq: rq}).relayStream(src, nil)
			var wantErr error
			if tc.nextErr != io.EOF {
				wantErr = tc.nextErr
			}
			if !errors.Is(readErr, wantErr) || writeErr != nil {
				t.Fatalf("read/write errors = %v / %v, want %v / nil", readErr, writeErr, wantErr)
			}
			if got := w.Body.String()[:w.flushed]; got != tc.want || w.flushed != w.Body.Len() {
				t.Fatalf("flushed %q of %q, want %q", got, w.Body.String(), tc.want)
			}
			if w.flushes != tc.flushes {
				t.Fatalf("%d flushes for %d lines, want %d flushes", w.flushes, strings.Count(tc.want, "\n"), tc.flushes)
			}
		})
	}
}

func BenchmarkSSEBatchFlush(b *testing.B) {
	burst := strings.Repeat(flushPing, 10)
	s := NewServer("")
	b.SetBytes(int64(len(burst)))
	b.ReportAllocs()
	totalFlushes := 0
	for b.Loop() {
		w := &sseFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
		rq := &request{w: w, rc: http.NewResponseController(w)}
		src := &thinkingStream{r: bufio.NewReader(strings.NewReader(burst))}
		if readErr, writeErr := (&relayFlow{s: s, rq: rq}).relayStream(src, nil); readErr != nil || writeErr != nil {
			b.Fatal(readErr, writeErr)
		}
		totalFlushes += w.flushes
	}
	b.ReportMetric(float64(totalFlushes)/float64(b.N), "flushes/op")
}
