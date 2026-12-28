package agentproxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

// stagePick stages p as a marker-keyed pick and returns the prompt carrying
// its marker, the shape the router's hook leaves. It keeps p.Strict as given so
// tests can stage both strict pins and non-strict auto picks.
func stagePick(t *testing.T, dir, session, prompt string, p Pick) string {
	t.Helper()
	id := NewPinMarker()
	folder, ok := pendingDir(dir, session)
	if !ok {
		t.Fatal("no session id for the pick")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(pickRecord{Pick: p})
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.AtomicWrite(paths.WriteIn{
		Path:      filepath.Join(folder, "pin-"+id+".json"),
		Temp:      ".pick.*.tmp",
		Data:      b,
		NoChmod:   true,
		Exclusive: true,
	}); err != nil {
		t.Fatal(err)
	}
	return AppendPinMarker(prompt, id)
}

// jsonEscapedContent returns s escaped for embedding inside a JSON string.
func jsonEscapedContent(s string) string {
	q := quote(s)
	return q[1 : len(q)-1]
}
