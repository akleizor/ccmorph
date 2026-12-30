package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/akleizor/ccmorph/ctxwindow"
)

func TestListingHasUnsizedSkipsKnownExcludedAndNonChat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	conf := filepath.Join(dir, "gw.conf")
	os.WriteFile(conf, []byte("type=apikey\napi_key=k\nbase_url=https://g.invalid\nexcluded_models=hidden-model\ncontext_window.pinned=100000\n"), 0o600)
	_, fields, _ := ctxwindow.ReadConf(conf)
	os.MkdirAll(filepath.Dir(ctxwindow.DiscoveredPath(conf)), 0o700)
	os.WriteFile(ctxwindow.DiscoveredPath(conf), []byte(`{"route":"`+ctxwindow.RouteFingerprint(fields)+`","models":{"known-model":300000,"gpt-5.6-sol":372000}}`), 0o600)
	known := `{"data":[{"id":"known-model"},{"id":"claude-fable-5-dd-los-6.5-tpg"},{"id":"hidden-model"},{"id":"pinned"},{"id":"bge-m3","capabilities":{"chat_completion":false}}]}`
	if ListingHasUnsized(conf, known) {
		t.Fatal("an all-known listing must skip the sizer")
	}
	if !ListingHasUnsized(conf, `{"data":[{"id":"known-model"},{"id":"brand-new"}]}`) {
		t.Fatal("a new model must reach the sizer")
	}
	if !ListingHasUnsized(conf, `{"error":{"type":"upstream_error"}}`) {
		t.Fatal("a not-a-listing reply must reach the sizer")
	}
}
