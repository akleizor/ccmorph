package quota

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer lets a handler running inside a worker read what Main has
// already written to stderr: the notice test asks what the stream said at the
// moment the first request arrived, and the stream Main writes must not be
// raced by that read.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *lockedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *lockedBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func (w *lockedBuffer) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.b.Bytes()...)
}

// Text mode says, on stderr, how many gateways it is about to ask before it
// sends a single request: the notice must already be on the stream when the
// first request arrives. The count is of gateways that can be asked; a run
// with work but no gateway to ask still names the work, and an empty selection
// and a JSON run stay silent.
func TestQuotaTextNamesTheGatewaysBeforeTheFirstRequest(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, c := range []struct {
		name string
		in   string
		want string
	}{
		{"two askable gateways", "a\tgateway\thttps://a.example\t\tk\nb\tgateway\thttps://b.example\t\tk\n",
			"ccmorph: checking 2 gateways…"},
		{"only the askable one counts", "a\tgateway\thttps://a.example\t\tk\nb\tgateway\thttps://b.example\t\t\n",
			"ccmorph: checking 1 gateway…"},
		{"nothing to ask still names the work", "c\ttoken\t\ttok\n", "ccmorph: checking quota…"},
	} {
		t.Run(c.name, func(t *testing.T) {
			errw := &lockedBuffer{}
			var mu sync.Mutex
			var snap string
			var seen int
			old := transport
			transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				seen++
				if snap == "" {
					snap = errw.String()
				}
				mu.Unlock()
				return reply(200, `{"data":[]}`), nil
			})
			var out bytes.Buffer
			code := Main(nil, strings.NewReader(c.in), &out, errw)
			transport = old
			mu.Lock()
			first, n := snap, seen
			mu.Unlock()
			if code != 0 {
				t.Fatalf("exit %d", code)
			}
			if n == 0 {
				t.Fatalf("no request left for the notice to precede: %s", c.in)
			}
			if !strings.HasPrefix(first, c.want+"\n") {
				t.Fatalf("at the first request stderr was %q, want the notice %q first", first, c.want)
			}
			if !strings.HasPrefix(errw.String(), c.want+"\n") {
				t.Fatalf("stderr %q, want the notice %q as its first line", errw.String(), c.want)
			}
		})
	}
	t.Run("empty input says nothing", func(t *testing.T) {
		out, errOut, code := run(t, nil, "")
		if code != 0 || out != "No profiles.\n" || strings.Contains(errOut, "checking") {
			t.Fatalf("out %q stderr %q exit %d", out, errOut, code)
		}
	})
	t.Run("json gains no progress", func(t *testing.T) {
		outw, errw := &lockedBuffer{}, &lockedBuffer{}
		var mu sync.Mutex
		var snap string
		old := transport
		transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			if snap == "" {
				snap = errw.String()
			}
			mu.Unlock()
			return reply(200, `{"data":[]}`), nil
		})
		code := Main([]string{"--json"},
			strings.NewReader("a\tgateway\thttps://a.example\t\tk\nb\tgateway\thttps://b.example\t\tk\n"),
			outw, errw)
		transport = old
		mu.Lock()
		first := snap
		mu.Unlock()
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		if first != "" || errw.String() != "" {
			t.Fatalf("a JSON run wrote progress on stderr: at request time %q, in total %q", first, errw.String())
		}
		var doc struct {
			Profiles []map[string]json.RawMessage `json:"profiles"`
		}
		if err := json.Unmarshal(outw.Bytes(), &doc); err != nil {
			t.Fatalf("stdout is not one JSON document: %v: %q", err, outw.String())
		}
		if len(doc.Profiles) != 2 {
			t.Fatalf("rows %d: %s", len(doc.Profiles), outw.String())
		}
	})
}

// The notice is older than the receipts scan itself: asked from inside the
// scan's own first read of the flat store, it is already on stderr — with a
// gateway to ask, and with only the local read to do.
func TestQuotaNoticePrecedesTheColdReceiptsRead(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	old := transport
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return reply(200, `{"data":[]}`), nil
	})
	t.Cleanup(func() { transport = old })
	for _, c := range []struct {
		in   string
		want string
	}{
		{"gw\tgateway\thttps://gw.example\t\tk\n", "ccmorph: checking 1 gateway…"},
		{"gw\tgateway\t\t\t\n", "ccmorph: checking quota…"},
	} {
		t.Run(c.want, func(t *testing.T) {
			// Each case gets its own cold store: a shared state root would
			// leave the previous case's month memo on disk, and a memo whose
			// marks match answers the scan with no flat read to catch.
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			usage := filepath.Join(state, "ccmorph", "usage")
			if err := os.MkdirAll(usage, 0o700); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{
				"complete": true, "profile": "gw", "timestamp": "2026-10-20T09:00:00Z",
				"usage": map[string]any{"cost": 1.5},
			})
			if err := os.WriteFile(filepath.Join(usage, "1.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			errw := &lockedBuffer{}
			scanStarted := make(chan string, 1)
			oldFlat := beforeFlat
			beforeFlat = func() {
				select {
				case scanStarted <- errw.String():
				default:
				}
			}
			t.Cleanup(func() { beforeFlat = oldFlat; tallyMemo.key = "" })
			tallyMemo.key = ""
			var out bytes.Buffer
			code := Main(nil, strings.NewReader(c.in), &out, errw)
			if code != 0 {
				t.Fatalf("exit %d", code)
			}
			var snap string
			select {
			case snap = <-scanStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("the receipts scan never read the flat store")
			}
			if !strings.Contains(snap, c.want) {
				t.Fatalf("at the cold receipts read stderr was %q, want the notice %q already written", snap, c.want)
			}
		})
	}
}

// A gateway's reachability wait and that profile's cold receipts read run at
// the same time: each side waits on its own channel until the other has
// demonstrably arrived, so the row costs the longer of the two waits, never
// their sum. The probe is the run's one request, and the joined answer still
// decides the row exactly as before: spend counted, reachability reported.
func TestQuotaProbeOverlapsTheColdReceiptsRead(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"complete": true, "profile": "gw", "timestamp": "2026-10-20T09:00:00Z",
		"usage": map[string]any{"cost": 1.5},
	})
	if err := os.WriteFile(filepath.Join(usage, "1.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Both channels hold one arrival each: either wait can arrive before the
	// test's loop asks for it, and an unbuffered non-blocking send would
	// lose that arrival and report the side as never started.
	scanIn := make(chan struct{}, 1)
	probeIn := make(chan struct{}, 1)
	var once sync.Once
	hold := make(chan struct{})
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)

	var mu sync.Mutex
	var requests []string
	old := transport
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, r.URL.Host)
		mu.Unlock()
		select {
		case probeIn <- struct{}{}:
		default:
		}
		<-hold
		return reply(200, `{"data":[]}`), nil
	})
	oldFlat := beforeFlat
	beforeFlat = func() {
		select {
		case scanIn <- struct{}{}:
		default:
		}
		<-hold
	}
	tallyMemo.key = ""
	t.Cleanup(func() { transport = old; beforeFlat = oldFlat; tallyMemo.key = "" })

	done := make(chan int, 1)
	var out bytes.Buffer
	go func() {
		done <- Main([]string{"--json"}, strings.NewReader("gw\tgateway\thttps://gw.example\t\tk\n"),
			&out, &bytes.Buffer{})
	}()
	// Both waits are in flight together: neither side is released until the
	// other has arrived, and the test fails rather than hangs if one side
	// never starts.
	for _, side := range []struct {
		what string
		ch   chan struct{}
	}{{"the receipts scan", scanIn}, {"the probe", probeIn}} {
		select {
		case <-side.ch:
		case <-time.After(10 * time.Second):
			release()
			<-done
			t.Fatalf("%s never started while the other wait held", side.what)
		}
	}
	release()
	var code int
	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("quota never returned after both waits were released")
	}
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	mu.Lock()
	n := len(requests)
	hosts := strings.Join(requests, ",")
	mu.Unlock()
	if n != 1 || hosts != "gw.example" {
		t.Fatalf("the run sent %d requests (%s), want exactly the one probe to gw.example", n, hosts)
	}
	var doc struct {
		Profiles []struct {
			Profile string `json:"profile"`
			Checked *bool  `json:"checked"`
			Error   string `json:"error"`
			Spend   *struct {
				MonthUSD float64 `json:"month_usd"`
			} `json:"spend"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if len(doc.Profiles) != 1 {
		t.Fatalf("rows: %s", out.String())
	}
	p := doc.Profiles[0]
	if p.Checked == nil || !*p.Checked {
		t.Fatalf("the joined probe answer is missing: %s", out.String())
	}
	if p.Spend == nil || p.Spend.MonthUSD != 1.5 {
		t.Fatalf("the cold scan lost the receipt: %s", out.String())
	}
	if strings.Contains(out.String(), "not reachable") || p.Error != "" {
		t.Fatalf("an overlapping read must not darken the row: %s", out.String())
	}
}

// The notice's count only ever names URLs this report can actually send:
// probeRequest builds an http GET, so a line whose base names another
// scheme — or no scheme at all — is not a gateway under check and asks for
// nothing. A parsed host is not enough to count.
func TestQuotaCountsOnlySendableEndpoints(t *testing.T) {
	for _, c := range []struct {
		base, key string
		want      bool
	}{
		{"https://a.example", "k", true},
		{"http://a.example", "k", true},
		{"ftp://a.example", "k", false},
		{"a.example/v1", "k", false},
		{"", "k", false},
		{"https://a.example", "", false},
		{"https://api.anthropic.com", "k", false},
	} {
		if got := ProbeEligible(c.base, c.key); got != c.want {
			t.Errorf("ProbeEligible(%q, %q) = %v, want %v", c.base, c.key, got, c.want)
		}
	}
}

// The same rule holds when the line reaches Main: an ftp endpoint starts no
// request, and the notice does not promise one — the run says it is reading
// quota, not checking a gateway it will never call.
func TestQuotaSendsNoProbeForAnUnsendableBase(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"complete": true, "profile": "gw", "timestamp": "2026-10-20T09:00:00Z",
		"usage": map[string]any{"cost": 2.0},
	})
	if err := os.WriteFile(filepath.Join(usage, "1.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests int
	old := transport
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		requests++
		mu.Unlock()
		return reply(200, `{"data":[]}`), nil
	})
	t.Cleanup(func() { transport = old; tallyMemo.key = "" })
	tallyMemo.key = ""
	_, errOut, code := run(t, nil, "gw\tgateway\tftp://gw.example\t\tk\n")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mu.Lock()
	n := requests
	mu.Unlock()
	if n != 0 {
		t.Fatalf("an ftp base sent %d requests: the count promised a gateway this transport cannot reach", n)
	}
	if !strings.HasPrefix(errOut, "ccmorph: checking quota…\n") {
		t.Fatalf("stderr %q: an unsendable base is not a gateway under check", errOut)
	}
}

// The quota launcher says the notice itself, before it resolves a single
// credential, and passes --announced so this process does not say it twice:
// announced, stderr carries no notice at all (the JSON promise is unchanged).
func TestQuotaAnnouncedCoreStaysSilent(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	old := transport
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return reply(200, `{"data":[]}`), nil
	})
	t.Cleanup(func() { transport = old })
	_, errOut, code := run(t, []string{"--announced"}, "gw\tgateway\thttps://gw.example\t\tk\n")
	if code != 0 {
		t.Fatalf("--announced is not a flag the core takes: exit %d: %s", code, errOut)
	}
	if strings.Contains(errOut, "checking") {
		t.Fatalf("the launcher already said the notice; the core repeated it: %q", errOut)
	}
}

// While the receipts scan holds, a gateway row with no endpoint and no key
// starts no request at all: the overlap goroutine exists only for a request
// there is to send.
func TestQuotaSendsNoProbeForAnAskinglessLine(t *testing.T) {
	useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	usage := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"complete": true, "profile": "gw", "timestamp": "2026-10-20T09:00:00Z",
		"usage": map[string]any{"cost": 2.0},
	})
	if err := os.WriteFile(filepath.Join(usage, "1.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests int
	old := transport
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		requests++
		mu.Unlock()
		return reply(200, `{"data":[]}`), nil
	})
	t.Cleanup(func() { transport = old; tallyMemo.key = "" })
	tallyMemo.key = ""
	out, errOut, code := run(t, []string{"--json"}, "gw\tgateway\t\t\t\n")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mu.Lock()
	n := requests
	mu.Unlock()
	if n != 0 {
		t.Fatalf("an endpoint-less, key-less line sent %d requests", n)
	}
	if !strings.Contains(out, `"month_usd":2`) {
		t.Fatalf("the spend row is wrong: %s", out)
	}
}
