package adapter

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestClipBackendKnowledgeStaysInAdapter: the cliproxyapi banner parser and
// install step belong to the gateway tier that owns the backend. util is
// imported by every engine package and must stay generic (.go-arch-lint.yml,
// docs/ARCHITECTURE.md "Import boundaries"), so a definition of one of them
// returning to util/ fails here first.
func TestClipBackendKnowledgeStaysInAdapter(t *testing.T) {
	defined := regexp.MustCompile(`(?m)^func\s+(ClipBanner|BannerBelow|ClipInstallStep)\b|^var\s+bannerVersion\b|^const\s+clipProjectPage\b`)
	entries, err := os.ReadDir("../util")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		seen++
		src, err := os.ReadFile(filepath.Join("../util", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if loc := defined.Find(src); loc != nil {
			t.Errorf("util/%s defines %q; cliproxyapi backend knowledge belongs in adapter", e.Name(), loc)
		}
	}
	if seen == 0 {
		t.Fatal("read no util sources; ownership check did not run")
	}
}
