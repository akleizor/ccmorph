package agentproxy

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

// run is one `ccmorph-core util <verb>` call: its exit status and what it wrote
// to stdout, with `in` on its standard input.
func runVerb(t *testing.T, verb, in string, args ...string) (int, string) {
	t.Helper()
	v, ok := RCVerbs[verb]
	if !ok {
		t.Fatalf("no verb %q", verb)
	}
	var out, errw strings.Builder
	rc := v(args, strings.NewReader(in), &out, &errw)
	return rc, out.String()
}

// TestRCNamingVerbsAnswerTheSameNamesTheRuleDoes pins the two naming verbs to
// edgeName and safePart, and to the shape the Python add-on reads back: one
// line, the name, and nothing else.
func TestRCNamingVerbsAnswerTheSameNamesTheRuleDoes(t *testing.T) {
	for _, route := range []string{"gw", "gw_eu", "GW", strings.Repeat("a", 200),
		"gw/eu", "gw.eu", "gw eu", "", ".", "..", "///", "é"} {
		rc, out := runVerb(t, "rc-edge-name", route)
		if rc != 0 {
			t.Fatalf("rc-edge-name %q: exit %d", route, rc)
		}
		if got := strings.TrimSuffix(out, "\n"); got != edgeName(route) {
			t.Errorf("rc-edge-name %q = %q, want %q", route, got, edgeName(route))
		}
		if strings.Count(out, "\n") != 1 {
			t.Errorf("rc-edge-name %q printed %q; one line only", route, out)
		}
	}
	rc, out := runVerb(t, "rc-safe-part", "/Users/x/a b//c")
	if rc != 0 || strings.TrimSuffix(out, "\n") != safePart("/Users/x/a b//c") {
		t.Errorf("rc-safe-part = %d %q", rc, out)
	}
}

// TestRCEdgeNameTakesARouteArgvCannotCarry is why the operand is on stdin: a
// route is any word a person may write into rc-hosts, and the Python copy of
// the rule named a NUL or a lone surrogate rather than raising. A verb that
// took it on argv could not be called at all for those routes (#846: a route
// nothing can name escaped the supervisor's tick).
func TestRCEdgeNameTakesARouteArgvCannotCarry(t *testing.T) {
	for _, route := range []string{"\x00", "a\x00b", "\xed\xb2\x80"} {
		rc, out := runVerb(t, "rc-edge-name", route)
		name := strings.TrimSuffix(out, "\n")
		if rc != 0 || name != edgeName(route) {
			t.Fatalf("rc-edge-name %q = %d %q, want 0 %q", route, rc, name, edgeName(route))
		}
		for _, r := range name {
			if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				t.Fatalf("rc-edge-name %q = %q: not a file-name part", route, name)
			}
		}
	}
	// Two routes argv cannot carry still get two names: the digest is of the
	// route's own bytes, which stdin passes through whole.
	_, a := runVerb(t, "rc-edge-name", "\x00")
	_, b := runVerb(t, "rc-edge-name", "a\x00b")
	if a == b {
		t.Errorf("two routes share one name: %q", a)
	}
}

// TestRCProcStartedSaysWhetherItKnows: the add-on reads an exit of 1 as "no
// start I can name", which is the one answer its Python copy gave as None.
func TestRCProcStartedSaysWhetherItKnows(t *testing.T) {
	rc, out := runVerb(t, "rc-proc-started", "", strconv.Itoa(os.Getpid()))
	if rc != 0 || strings.TrimSuffix(out, "\n") == "" {
		t.Fatalf("own pid: exit %d, out %q", rc, out)
	}
	want, _ := procStarted(os.Getpid())
	if got := strings.TrimSuffix(out, "\n"); got != want {
		t.Errorf("own pid = %q, want %q", got, want)
	}
	if rc, out := runVerb(t, "rc-proc-started", "", "0"); rc != 1 || out != "" {
		t.Errorf("pid 0: exit %d, out %q; want 1 and nothing", rc, out)
	}
	if rc, _ := runVerb(t, "rc-proc-started", "", "not-a-number"); rc != 2 {
		t.Errorf("a pid that is no number must be a usage error, got %d", rc)
	}
	if rc, _ := runVerb(t, "rc-proc-started", ""); rc != 2 {
		t.Errorf("no pid must be a usage error, got %d", rc)
	}
}

// TestRCProcCensusSeesAChildUnderItsRealParent checks kernel parentage and
// that the start token matches rc-proc-started for the same PID.
func TestRCProcCensusSeesAChildUnderItsRealParent(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Skipf("cannot start a child here: %v", err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })

	rc, out := runVerb(t, "rc-proc-census", "")
	if rc != 0 {
		t.Fatalf("the census must answer here, exit %d", rc)
	}
	var rows []util.CensusRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("not one JSON array: %q (%v)", out, err)
	}
	var wire []struct {
		PID     int   `json:"pid"`
		Stopped *bool `json:"stopped"`
	}
	if err := json.Unmarshal([]byte(out), &wire); err != nil {
		t.Fatal(err)
	}
	for _, r := range wire {
		if r.PID == child.Process.Pid && (r.Stopped == nil || *r.Stopped) {
			t.Fatal("live child must carry stopped=false on the wire")
		}
	}
	by := map[int]util.CensusRow{}
	for _, r := range rows {
		by[r.PID] = r
	}
	for _, pid := range []int{os.Getpid(), child.Process.Pid} {
		r, ok := by[pid]
		if !ok {
			t.Fatalf("the census does not list pid %d", pid)
		}
		want, ok := procStarted(pid)
		if !ok || r.Start != want {
			t.Errorf("pid %d: census start %q, rc-proc-started %q", pid, r.Start, want)
		}
	}
	if by[os.Getpid()].PPID != os.Getppid() {
		t.Errorf("this process sits under %d in the census, %d in truth",
			by[os.Getpid()].PPID, os.Getppid())
	}
	if c := by[child.Process.Pid]; c.PPID != os.Getpid() || c.Zombie {
		t.Errorf("the fixture child must be listed under this process, alive, got %+v", c)
	}
}

// TestRCProcCensusNeverAnswersAFailedReadAsEmpty: exit 1 says "this tick knows
// nothing", which every rc-hosts reader treats as unknown. An exit 0 with no
// rows would read as "the census saw no such processes" — and the tree walker
// settles a tracked process as gone only on a probe's answer, but a caller with
// this verb alone must never be handed silence dressed as an answer.
func TestRCProcCensusNeverAnswersAFailedReadAsEmpty(t *testing.T) {
	old := procCensus
	t.Cleanup(func() { procCensus = old })
	type read struct {
		r []util.CensusRow
		k bool
	}
	for _, rows := range []read{{r: nil, k: false}, {r: []util.CensusRow{}, k: true}} {
		procCensus = func() ([]util.CensusRow, bool) { return rows.r, rows.k }
		if rc, out := runVerb(t, "rc-proc-census", ""); rc != 1 || out != "" {
			t.Errorf("census (%v, %v) = %d %q; want 1 and nothing", rows.r, rows.k, rc, out)
		}
	}
	// A census that can answer is not re-summarised on the way out: every row
	// reaches the caller.
	procCensus = func() ([]util.CensusRow, bool) {
		return []util.CensusRow{{PID: 4, PPID: 1, Start: "x", Zombie: true}}, true
	}
	rc, out := runVerb(t, "rc-proc-census", "")
	if rc != 0 {
		t.Fatalf("a census that answers must exit 0, got %d", rc)
	}
	var rows []util.CensusRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 ||
		rows[0].PID != 4 || !rows[0].Zombie {
		t.Fatalf("row lost on the way out: %q (%v)", out, err)
	}
}

func TestRCStartTagNamesAnUnreadableStartUnknown(t *testing.T) {
	rc, out := runVerb(t, "rc-start-tag", "")
	if rc != 0 || strings.TrimSuffix(out, "\n") != "unknown" {
		t.Errorf("no operand = %d %q, want 0 \"unknown\"", rc, out)
	}
	rc, out = runVerb(t, "rc-start-tag", "", "darwin:1764100000.000002")
	if rc != 0 || strings.TrimSuffix(out, "\n") != startTag("darwin:1764100000.000002") {
		t.Errorf("a start = %d %q", rc, out)
	}
}

// servingRecord is a record that really serves: this process's pid, a real
// loopback listener's port, and a CA file on disk.
func servingRecord(t *testing.T, dir string) map[string]any {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, []byte("pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]any{"pid": os.Getpid(), "port": ln.Addr().(*net.TCPAddr).Port, "ca": ca}
}

func writeRecord(t *testing.T, path string, body map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestRCRouteEdgeAnswersOnlyForTheRouteThatWroteIt: the verb carries edgeServes'
// ownership rule whole (#846), and says "cannot serve" by its exit status, never
// by an empty line the caller would have to tell from a failure.
func TestRCRouteEdgeAnswersOnlyForTheRouteThatWroteIt(t *testing.T) {
	edges := t.TempDir()
	body := servingRecord(t, edges)
	writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "gw"))

	rc, out := runVerb(t, "rc-route-edge", "gw", edges)
	if rc != 0 {
		t.Fatalf("a serving edge: exit %d", rc)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not one JSON line: %q (%v)", out, err)
	}
	if got["route"] != "gw" {
		t.Errorf("record = %v", got)
	}

	writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "other"))
	if rc, out := runVerb(t, "rc-route-edge", "gw", edges); rc != 1 || out != "" {
		t.Errorf("another route's record = %d %q; want 1 and nothing", rc, out)
	}
	if rc, _ := runVerb(t, "rc-route-edge", "gw", filepath.Join(edges, "missing")); rc != 1 {
		t.Errorf("no edges dir must be exit 1, got %d", rc)
	}
	// A dead pid cannot serve, whatever the record says.
	writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "gw", "pid", 0))
	if rc, _ := runVerb(t, "rc-route-edge", "gw", edges); rc != 1 {
		t.Errorf("a record whose pid no process holds must be exit 1, got %d", rc)
	}
}

// TestRCSwitchEdgePrintsTheCountEvenWithNoRecord: --switch refuses on the count,
// so the count is the first line whether or not a record follows it.
func TestRCSwitchEdgePrintsTheCountEvenWithNoRecord(t *testing.T) {
	edges := t.TempDir()
	if rc, out := runVerb(t, "rc-switch-edge", "", edges); rc != 0 || out != "0\n" {
		t.Errorf("an empty dir = %d %q; want 0 and \"0\\n\"", rc, out)
	}

	body := servingRecord(t, edges)
	writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "gw"))
	rc, out := runVerb(t, "rc-switch-edge", "", edges)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if rc != 0 || len(lines) != 2 || lines[0] != "1" {
		t.Fatalf("one live edge = %d %q", rc, out)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &got); err != nil {
		t.Fatalf("second line is not a record: %q", lines[1])
	}
	if got["started"] == nil || got["started"] == "" {
		t.Errorf("the record must carry the edge's start: %v", got)
	}

	writeRecord(t, filepath.Join(edges, "gw2.json"), merge(body, "route", "gw2"))
	if rc, out := runVerb(t, "rc-switch-edge", "", edges); rc != 0 || out != "2\n" {
		t.Errorf("two live edges = %d %q; want 0 and \"2\\n\"", rc, out)
	}
}

func TestRCVerbsRefuseAWrongCallWithoutAnswering(t *testing.T) {
	for verb, args := range map[string][]string{
		"rc-edge-name": {"on-argv"}, "rc-safe-part": {"on-argv"},
		"rc-route-edge": {}, "rc-switch-edge": {}, "rc-start-tag": {"a", "b"},
		"rc-proc-census": {"extra"},
	} {
		if rc, out := runVerb(t, verb, "", args...); rc != 2 || out != "" {
			t.Errorf("%s %v = %d %q; a wrong call is exit 2 and no answer", verb, args, rc, out)
		}
	}
}

func merge(base map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}
