package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelsFilteredJSONRefusesANonListingIssue767(t *testing.T) {
	t.Parallel()
	conf := filepath.Join(t.TempDir(), "gw.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\napi_key={{SECRET_767filter1}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"error":"upstream down"}`, `{"data":{"id":"m"}}`, `{}`} {
		if out, ok := ModelsFilteredJSON(conf, body); ok || out != "" {
			t.Errorf("%s: got %q, ok; want the reply refused as unreadable", body, out)
		}
	}
	out, ok := ModelsFilteredJSON(conf, `{"data":[{"id":"m"}]}`)
	if !ok || !strings.Contains(out, `"m"`) {
		t.Fatalf("a data list: %q, ok=%v; want the row kept", out, ok)
	}
}
