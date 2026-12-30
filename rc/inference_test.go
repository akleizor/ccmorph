package rc

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
)

func TestInferencePathPreservesSymlinkDotDot(t *testing.T) {
	root := canonicalPath(t, t.TempDir())
	child := filepath.Join(root, "actual", "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	bridge := root + "/link/../state/profiles/.rc-bridge"
	resolved := filepath.Join(root, "actual", "state", "profiles", ".rc-bridge")
	if got, want := agentproxy.InferencePath(bridge), resolved+"/inference"; got != want {
		t.Fatalf("InferencePath = %q, want %q", got, want)
	}
	sess, err := SessionInferencePath(bridge, "cse_01ABC-xyz")
	if err != nil {
		t.Fatalf("SessionInferencePath valid: %v", err)
	}
	if want := resolved + "/sessions/cse_01ABC-xyz"; sess != want {
		t.Fatalf("SessionInferencePath = %q, want %q", sess, want)
	}
	if _, err := SessionInferencePath(bridge, "../escape"); err == nil {
		t.Fatal("SessionInferencePath accepted traversal session id")
	}
	if got, want := SwitchLockPath(bridge), resolved+"/.switch.lock"; got != want {
		t.Fatalf("SwitchLockPath = %q, want %q", got, want)
	}
}

func TestChainTargets(t *testing.T) {
	cases := []struct {
		word string
		want []string
	}{
		{"", nil},
		{"account", nil},
		{"route", nil},
		{"codex", []string{"codex"}},
		{"agy,codex,agy", []string{"agy", "codex"}},
		{" agy , , account , codex , route , ds ", []string{"agy", "codex", "ds"}},
		{"account,route", nil},
	}
	for _, c := range cases {
		got := ChainTargets(c.word)
		if !slices.Equal(got, c.want) {
			t.Errorf("ChainTargets(%q) = %v, want %v", c.word, got, c.want)
		}
	}
}

func TestInferenceWordChains(t *testing.T) {
	live := map[string]bool{"gw": true}
	hasLive := func(p string) bool { return live[p] }

	cases := []struct {
		name    string
		profile string
		account string
		want    string
	}{
		{"standalone account", "acct", "acct", "account"},
		{"standalone account trimmed", " acct ", "acct", "account"},
		{"standalone live edge", "gw", "acct", "route"},
		{"standalone other profile", "codex", "acct", "codex"},
		{"multi chain omits account and dedupes", "codex, acct, ds, codex", "acct", "codex,ds"},
		{"multi chain terminates on live edge route", "codex, gw, ds", "acct", "codex"},
		{"multi chain starting with live edge becomes route", "gw, codex", "acct", "route"},
		{"multi chain only account and empty segments becomes route", " , acct , ", "acct", "route"},
		{"multi chain empty segments ignored", " , codex , , ds , ", "acct", "codex,ds"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveInferenceWord(c.profile, c.account, hasLive); got != c.want {
				t.Errorf("resolveInferenceWord(%q, %q) = %q, want %q", c.profile, c.account, got, c.want)
			}
		})
	}
}

func TestInferenceWordUsesAgentproxyRouteEdge(t *testing.T) {
	edges := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	caFile := filepath.Join(edges, "ca.pem")
	if err := os.WriteFile(caFile, []byte("cert"), 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}
	edgeFile := filepath.Join(edges, agentproxy.EdgeName("gw")+".json")
	rawRec, err := EncodeRecord(EdgeRecord{
		Route: Some("gw"),
		PID:   Some(os.Getpid()),
		Port:  Some(port),
		CA:    Some(caFile),
	})
	if err != nil {
		t.Fatalf("encode edge record: %v", err)
	}
	if err := AtomicWrite(edgeFile, rawRec, AtomicWriteOptions{}); err != nil {
		t.Fatalf("write edge record: %v", err)
	}

	if got := InferenceWord(edges, "gw", "acct"); got != "route" {
		t.Fatalf("InferenceWord(live gw) = %q, want route", got)
	}
	if got := InferenceWord(edges, "codex,gw,ds", "acct"); got != "codex" {
		t.Fatalf("InferenceWord(codex,gw,ds) = %q, want codex", got)
	}
	if got := InferenceWord(edges, "codex", "acct"); got != "codex" {
		t.Fatalf("InferenceWord(codex) = %q, want codex", got)
	}
}

func TestInferenceWriteReadAndConcurrency(t *testing.T) {
	root := t.TempDir()
	path := agentproxy.InferencePath(filepath.Join(root, "bridge"))

	if got := ReadInference(path); got != "" {
		t.Fatalf("ReadInference(missing) = %q, want empty", got)
	}
	if err := WriteInference("codex,ds", path); err != nil {
		t.Fatalf("WriteInference: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(raw) != "codex,ds\n" {
		t.Fatalf("on-disk bytes = %q, want %q", string(raw), "codex,ds\n")
	}
	if got := ReadInference(path); got != "codex,ds" {
		t.Fatalf("ReadInference = %q, want codex,ds", got)
	}

	// Concurrent writers must always leave a whole valid word with no temp files left behind.
	words := make(map[string]bool)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		w := "profile-" + strconv.Itoa(i) + ",fallback-" + strconv.Itoa(i)
		words[w] = true
		wg.Add(1)
		go func(word string) {
			defer wg.Done()
			if err := WriteInference(word, path); err != nil {
				errs <- err
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent WriteInference error: %v", err)
	}
	final := ReadInference(path)
	if !words[final] {
		t.Fatalf("final word %q is torn or unexpected", final)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}
