package agentproxy

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEdgeNameMakesEveryRouteAUniqueFileNamePart(t *testing.T) {
	routes := []string{
		"", "gw", "gw_eu", "GW", strings.Repeat("a", 200),
		"gw/eu", "gw.eu", "gw eu", ".", "..", "///", "é",
		"\x00", "a\x00b", "a\x01b\x1f", "\xed\xb2\x80",
		strings.Repeat("a", 300) + "/",
	}
	seen := map[string]string{}
	for _, route := range routes {
		name := EdgeName(route)
		if name == "" {
			t.Errorf("EdgeName(%q) is empty", route)
			continue
		}
		for _, r := range name {
			if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				t.Errorf("EdgeName(%q) = %q: not a file-name part", route, name)
				break
			}
		}
		if other, dup := seen[name]; dup {
			t.Errorf("routes %q and %q share EdgeName %q", other, route, name)
		}
		seen[name] = route
	}
}

func TestSafePartCleansEveryTokenToOneFileNamePart(t *testing.T) {
	for _, tc := range []struct{ token, want string }{
		{"", ""},
		{"/Users/x/a b//c", "Users-x-a-b-c"},
		{"gw", "gw"},
		{"GW", "GW"},
		{"-a-b-", "a-b"},
		{"///", ""},
		{"\x00", ""},
		{"a\x00b", "a-b"},
		{"a\x01b", "a-b"},
		{"é", ""},
		{strings.Repeat("a b", 100), strings.Repeat("a-b", 100)},
		{"\xed\xb2\x80", ""},
	} {
		if got := SafePart(tc.token); got != tc.want {
			t.Errorf("SafePart(%q) = %q, want %q", tc.token, got, tc.want)
		}
	}
}

func TestIsBridgePathMatchesWholeSegments(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/etc/ssl/corp.rc-bridge-old.pem", false},
		{"/x/profiles/.rc-bridge/edge-ca/ca.pem", true},
		{"/.rc-bridge/edge-ca/ca.pem", true},
		{".rc-bridge/ca.pem", true},
	} {
		if got := IsBridgePath(tc.path); got != tc.want {
			t.Errorf("IsBridgePath(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}
}

func TestParsePIDArtifact(t *testing.T) {
	const tag = "0123456789abcdef"
	for _, tc := range []struct {
		name string
		pid  int
		tag  string
	}{
		{HeldPath("", 42), 42, ""},
		{ServedPath("", 42), 42, ""},
		{takenName(42, tag, "gw"), 42, tag},
		{"route-key.42." + tag + ".123", 42, tag},
		{"proxy-ready.42." + tag + ".123", 42, tag},
		{"taken.42.unknown.gw.json", 42, ""},
		{"taken.42.zzzzzzzzzzzzzzzz.gw.json", 42, ""},
		{"taken.42." + tag + ".gw.tmp", 42, ""},
		{"held.42." + tag + ".tmp", 42, ""},
		{"taken.0." + tag + ".gw.json", 0, ""},
		{"held.42", 0, ""},
		{"unrelated.42.json", 0, ""},
	} {
		if pid, tag := ParsePIDArtifact(tc.name); pid != tc.pid || tag != tc.tag {
			t.Errorf("ParsePIDArtifact(%q) = (%d, %q), want (%d, %q)", tc.name, pid, tag, tc.pid, tc.tag)
		}
	}
}

func TestStartTagNamesAnUnreadableStartUnknown(t *testing.T) {
	if got := StartTag(""); got != "unknown" {
		t.Fatalf("StartTag(\"\") = %q, want unknown", got)
	}
	seen := map[string]string{}
	for _, started := range []string{"x", "darwin:1764100000.000002", "bootid:12345", "a\tb\x01", "é", strings.Repeat("f", 100)} {
		tag := StartTag(started)
		if len(tag) != 16 || strings.Trim(tag, "0123456789abcdef") != "" {
			t.Errorf("StartTag(%q) = %q, want 16 hex digits", started, tag)
		}
		if tag != StartTag(started) {
			t.Errorf("StartTag(%q) is not deterministic", started)
		}
		if other, dup := seen[tag]; dup {
			t.Errorf("StartTag(%q) and StartTag(%q) share %q", other, started, tag)
		}
		seen[tag] = started
	}
}

func TestRouteEdgeAnswersOnlyForTheRouteThatWroteIt(t *testing.T) {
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
		edges, route string
		serves       bool
	}{
		{edges, "gw", true},
		{edges, "legacy", true},
		{edges, "GW", false},
		{edges, "missing", false},
		{edges, "dead", false},
		{edges, "a/b c", true},
		{edges, "\x00", true},
		{edges, "a\x01b", true},
		{edges, "", false},
		{filepath.Join(edges, "missing"), "gw", false},
	} {
		got := RouteEdge(c.edges, c.route)
		if c.serves {
			if got == nil {
				t.Errorf("RouteEdge(%q, %q) = nil, want serving record", c.edges, c.route)
			} else if c.route != "legacy" && got["route"] != c.route {
				t.Errorf("RouteEdge(%q, %q) route = %v, want %q", c.edges, c.route, got["route"], c.route)
			}
		} else if got != nil {
			t.Errorf("RouteEdge(%q, %q) = %v, want nil", c.edges, c.route, got)
		}
	}

	other := t.TempDir()
	writeRecord(t, filepath.Join(other, "gw.json"), merge(servingRecord(t, other), "route", "other"))
	if got := RouteEdge(other, "gw"); got != nil {
		t.Errorf("RouteEdge(%q, %q) = %v, want nil for a record naming another route", other, "gw", got)
	}
}

func TestSwitchEdgeCountsOnlyEdgesThatServe(t *testing.T) {
	empty := t.TempDir()
	if n, edge := SwitchEdge(empty); n != 0 || edge != nil {
		t.Fatalf("empty dir: SwitchEdge = %d %v, want 0 nil", n, edge)
	}

	one := t.TempDir()
	writeRecord(t, filepath.Join(one, "gw.json"), merge(servingRecord(t, one), "route", "gw"))
	wantStart, _ := ProcStarted(os.Getpid())
	if n, edge := SwitchEdge(one); n != 1 || edge == nil || edge["route"] != "gw" || edge["started"] != wantStart {
		t.Fatalf("one live edge: SwitchEdge = %d %v, want 1 naming gw with start %q", n, edge, wantStart)
	}

	legacy := t.TempDir()
	writeRecord(t, filepath.Join(legacy, "gw.json"), servingRecord(t, legacy))
	if n, edge := SwitchEdge(legacy); n != 1 || edge == nil || edge["started"] != wantStart {
		t.Fatalf("one live legacy edge: SwitchEdge = %d %v, want 1 with start %q", n, edge, wantStart)
	}

	twin := t.TempDir()
	writeRecord(t, filepath.Join(twin, "GW.json"), merge(servingRecord(t, twin), "route", "gw"))
	if n, edge := SwitchEdge(twin); n != 0 || edge != nil {
		t.Fatalf("case twin record: SwitchEdge = %d %v, want 0 nil", n, edge)
	}

	mixed := t.TempDir()
	mixedBody := servingRecord(t, mixed)
	writeRecord(t, filepath.Join(mixed, "gw.json"), merge(mixedBody, "route", "gw"))
	writeRecord(t, filepath.Join(mixed, "dead.json"), merge(mixedBody, "route", "dead", "pid", 0))
	if n, edge := SwitchEdge(mixed); n != 1 || edge == nil || edge["route"] != "gw" || edge["started"] != wantStart {
		t.Fatalf("one live with one dead: SwitchEdge = %d %v, want 1 naming gw", n, edge)
	}

	two := t.TempDir()
	twoBody := servingRecord(t, two)
	writeRecord(t, filepath.Join(two, "gw.json"), merge(twoBody, "route", "gw"))
	writeRecord(t, filepath.Join(two, "other.json"), merge(twoBody, "route", "other"))
	if n, edge := SwitchEdge(two); n != 2 || edge != nil {
		t.Fatalf("two live edges: SwitchEdge = %d %v, want 2 nil", n, edge)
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
