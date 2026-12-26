package agentproxy

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
// EdgeName and SafePart, and to the shape the Python add-on reads back: one
// line, the name, and nothing else.
func TestRCNamingVerbsAnswerTheSameNamesTheRuleDoes(t *testing.T) {
	for _, route := range []string{"gw", "gw_eu", "GW", strings.Repeat("a", 200),
		"gw/eu", "gw.eu", "gw eu", "", ".", "..", "///", "é"} {
		rc, out := runVerb(t, "rc-edge-name", route)
		if rc != 0 {
			t.Fatalf("rc-edge-name %q: exit %d", route, rc)
		}
		if got := strings.TrimSuffix(out, "\n"); got != EdgeName(route) {
			t.Errorf("rc-edge-name %q = %q, want %q", route, got, EdgeName(route))
		}
		if strings.Count(out, "\n") != 1 {
			t.Errorf("rc-edge-name %q printed %q; one line only", route, out)
		}
	}
	rc, out := runVerb(t, "rc-safe-part", "/Users/x/a b//c")
	if rc != 0 || strings.TrimSuffix(out, "\n") != SafePart("/Users/x/a b//c") {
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
		if rc != 0 || name != EdgeName(route) {
			t.Fatalf("rc-edge-name %q = %d %q, want 0 %q", route, rc, name, EdgeName(route))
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
	want, _ := ProcStarted(os.Getpid())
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

func TestRCStartTagNamesAnUnreadableStartUnknown(t *testing.T) {
	rc, out := runVerb(t, "rc-start-tag", "")
	if rc != 0 || strings.TrimSuffix(out, "\n") != "unknown" {
		t.Errorf("no operand = %d %q, want 0 \"unknown\"", rc, out)
	}
	rc, out = runVerb(t, "rc-start-tag", "", "darwin:1764100000.000002")
	if rc != 0 || strings.TrimSuffix(out, "\n") != StartTag("darwin:1764100000.000002") {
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
	} {
		if rc, out := runVerb(t, verb, "", args...); rc != 2 || out != "" {
			t.Errorf("%s %v = %d %q; a wrong call is exit 2 and no answer", verb, args, rc, out)
		}
	}
}

// TestRCExportedRulesAndVerbsAgree pins the six exported edge rules to the
// legacy rc-* verbs on the same fixtures: Go callers call the rules in-process,
// while Python keeps asking ccmorph-core util rc-*, and both must answer
// identically for every input class, including bytes argv cannot carry.
func TestRCExportedRulesAndVerbsAgree(t *testing.T) {
	t.Run("EdgeName", func(t *testing.T) {
		routes := []string{
			"", "gw", "gw_eu", "GW", strings.Repeat("a", 200),
			"gw/eu", "gw.eu", "gw eu", ".", "..", "///", "é",
			"\x00", "a\x00b", "a\x01b\x1f", "\xed\xb2\x80",
			strings.Repeat("a", 300) + "/",
		}
		seen := map[string]string{}
		for _, route := range routes {
			want := EdgeName(route)
			rc, out := runVerb(t, "rc-edge-name", route)
			if rc != 0 || out != want+"\n" {
				t.Errorf("rc-edge-name %q = %d %q, want 0 %q", route, rc, out, want+"\n")
			}
			if other, dup := seen[want]; dup {
				t.Errorf("routes %q and %q share EdgeName %q", other, route, want)
			}
			seen[want] = route
		}
	})

	t.Run("SafePart", func(t *testing.T) {
		tokens := []string{
			"", "/Users/x/a b//c", "gw", "GW", "-a-b-", "///",
			"\x00", "a\x00b", "a\x01b", "é", strings.Repeat("a b", 100), "\xed\xb2\x80",
		}
		for _, token := range tokens {
			want := SafePart(token)
			rc, out := runVerb(t, "rc-safe-part", token)
			if rc != 0 || out != want+"\n" {
				t.Errorf("rc-safe-part %q = %d %q, want 0 %q", token, rc, out, want+"\n")
			}
		}
	})

	t.Run("ProcStarted", func(t *testing.T) {
		if _, ok := ProcStarted(os.Getpid()); !ok {
			t.Fatalf("ProcStarted(%d) could not read this process start", os.Getpid())
		}
		for _, pid := range []int{os.Getpid(), 0, -5, 1, 2147483647} {
			want, ok := ProcStarted(pid)
			rc, out := runVerb(t, "rc-proc-started", "", strconv.Itoa(pid))
			if ok {
				if rc != 0 || out != want+"\n" {
					t.Errorf("rc-proc-started %d = %d %q, want 0 %q", pid, rc, out, want+"\n")
				}
			} else if rc != 1 || out != "" {
				t.Errorf("rc-proc-started %d = %d %q, want 1 and no output", pid, rc, out)
			}
		}
	})

	t.Run("StartTag", func(t *testing.T) {
		for _, started := range []string{"", "x", "darwin:1764100000.000002", "bootid:12345", "a\tb\x01", "é", strings.Repeat("f", 100)} {
			want := StartTag(started)
			args := []string{}
			if started != "" {
				args = []string{started}
			}
			rc, out := runVerb(t, "rc-start-tag", "", args...)
			if rc != 0 || out != want+"\n" {
				t.Errorf("rc-start-tag %q = %d %q, want 0 %q", started, rc, out, want+"\n")
			}
		}
		// The explicit empty operand must answer as the absent one does.
		rc, out := runVerb(t, "rc-start-tag", "", "")
		if rc != 0 || out != StartTag("")+"\n" {
			t.Errorf("rc-start-tag \"\" = %d %q, want 0 %q", rc, out, StartTag("")+"\n")
		}
	})

	t.Run("RouteEdge", func(t *testing.T) {
		edges := t.TempDir()
		body := servingRecord(t, edges)
		writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "gw"))
		writeRecord(t, filepath.Join(edges, "legacy.json"), body)
		writeRecord(t, filepath.Join(edges, "GW.json"), merge(body, "route", "gw"))
		writeRecord(t, filepath.Join(edges, "dead.json"), merge(body, "route", "dead", "pid", 0))
		writeRecord(t, filepath.Join(edges, EdgeName("a/b c")+".json"), merge(body, "route", "a/b c"))
		writeRecord(t, filepath.Join(edges, EdgeName("\x00")+".json"), merge(body, "route", "\x00"))
		writeRecord(t, filepath.Join(edges, EdgeName("a\x01b")+".json"), merge(body, "route", "a\x01b"))

		for _, c := range []struct {
			edges string
			route string
		}{
			{edges, "gw"},
			{edges, "legacy"},
			{edges, "GW"},
			{edges, "missing"},
			{edges, "dead"},
			{edges, "a/b c"},
			{edges, "\x00"},
			{edges, "a\x01b"},
			{edges, ""},
			{filepath.Join(edges, "missing"), "gw"},
		} {
			checkRouteEdgeAgrees(t, c.edges, c.route)
		}
	})

	t.Run("SwitchEdge", func(t *testing.T) {
		checkSwitchEdgeAgrees(t, t.TempDir())

		edges := t.TempDir()
		body := servingRecord(t, edges)
		writeRecord(t, filepath.Join(edges, "gw.json"), merge(body, "route", "gw"))
		checkSwitchEdgeAgrees(t, edges)
		if n, edge := SwitchEdge(edges); n != 1 || edge == nil || edge["started"] == nil {
			t.Fatalf("one live route record: SwitchEdge = %d %v, want 1 and started", n, edge)
		}

		// A legacy record (no route field) counts under its own spelling.
		legacy := t.TempDir()
		legacyBody := servingRecord(t, legacy)
		writeRecord(t, filepath.Join(legacy, "gw.json"), legacyBody)
		checkSwitchEdgeAgrees(t, legacy)
		if n, edge := SwitchEdge(legacy); n != 1 || edge == nil {
			t.Fatalf("one live legacy record: SwitchEdge = %d %v, want 1", n, edge)
		}

		// A case twin's record (file GW.json naming route gw) counts for nobody.
		twin := t.TempDir()
		twinBody := servingRecord(t, twin)
		writeRecord(t, filepath.Join(twin, "GW.json"), merge(twinBody, "route", "gw"))
		checkSwitchEdgeAgrees(t, twin)
		if n, edge := SwitchEdge(twin); n != 0 || edge != nil {
			t.Fatalf("case twin record: SwitchEdge = %d %v, want 0 nil", n, edge)
		}

		// One live edge beside one dead record still selects the live edge.
		mixed := t.TempDir()
		mixedBody := servingRecord(t, mixed)
		writeRecord(t, filepath.Join(mixed, "gw.json"), merge(mixedBody, "route", "gw"))
		writeRecord(t, filepath.Join(mixed, "dead.json"), merge(mixedBody, "route", "dead", "pid", 0))
		checkSwitchEdgeAgrees(t, mixed)
		if n, edge := SwitchEdge(mixed); n != 1 || edge == nil || edge["route"] != "gw" {
			t.Fatalf("one live with one dead: SwitchEdge = %d %v, want 1 naming gw", n, edge)
		}

		// Two live edges leave nothing for --switch to hand to.
		two := t.TempDir()
		twoBody := servingRecord(t, two)
		writeRecord(t, filepath.Join(two, "gw.json"), merge(twoBody, "route", "gw"))
		writeRecord(t, filepath.Join(two, "other.json"), merge(twoBody, "route", "other"))
		checkSwitchEdgeAgrees(t, two)
		if n, edge := SwitchEdge(two); n != 2 || edge != nil {
			t.Fatalf("two live edges: SwitchEdge = %d %v, want 2 nil", n, edge)
		}
	})
}

func checkRouteEdgeAgrees(t *testing.T, edges, route string) {
	t.Helper()
	edge := RouteEdge(edges, route)
	rc, out := runVerb(t, "rc-route-edge", route, edges)
	if edge == nil {
		if rc != 1 || out != "" {
			t.Errorf("rc-route-edge %q under %s = %d %q; RouteEdge nil, want exit 1 and no output", route, edges, rc, out)
		}
		return
	}
	b, err := json.Marshal(edge)
	if err != nil {
		t.Fatal(err)
	}
	if rc != 0 || out != string(b)+"\n" {
		t.Errorf("rc-route-edge %q under %s = %d %q, want 0 %q", route, edges, rc, out, string(b)+"\n")
	}
}

func checkSwitchEdgeAgrees(t *testing.T, edges string) {
	t.Helper()
	n, edge := SwitchEdge(edges)
	rc, out := runVerb(t, "rc-switch-edge", "", edges)
	if rc != 0 {
		t.Errorf("rc-switch-edge %s = exit %d, want 0", edges, rc)
		return
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) < 1 || lines[0] != strconv.Itoa(n) {
		t.Errorf("rc-switch-edge %s first line = %q, want %q (SwitchEdge n=%d)", edges, out, strconv.Itoa(n), n)
		return
	}
	if edge == nil {
		if len(lines) != 1 {
			t.Errorf("rc-switch-edge %s = %q, want one line for nil edge", edges, out)
		}
		return
	}
	if len(lines) != 2 {
		t.Errorf("rc-switch-edge %s = %q, want count plus one record line", edges, out)
		return
	}
	b, err := json.Marshal(edge)
	if err != nil {
		t.Fatal(err)
	}
	if lines[1] != string(b) {
		t.Errorf("rc-switch-edge %s record = %q, want %q", edges, lines[1], string(b))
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
