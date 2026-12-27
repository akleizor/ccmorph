package util

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestUnservedMappingsNamesOnlyMappingsTheListingDoesNotServe: a profile's
// tier/helper env mapping is a promise that a Claude alias resolves to a model
// the route carries. When the route's own listing names another catalogue — an
// Antigravity login that now serves only -high/-xhigh levels, say — the mapping
// is stale and every subagent or /model that uses that tier answers 400. The
// reader must name exactly those mappings, and prove nothing when the listing
// cannot be read (or serves nothing) so a transient answer can never be
// reported as a defect.
func TestUnservedMappingsNamesOnlyMappingsTheListingDoesNotServe(t *testing.T) {
	t.Parallel()
	listing := `{"data":[
		{"id":"claude-opus-5-5-high","object":"model"},
		{"id":"claude-sonnet-5-5-high","object":"model"},
		{"id":"gemini-4-carbon-high","object":"model"},
		{"id":"gemini-4-hydrogen-xhigh","object":"model"}]}`
	for _, tc := range []struct {
		name, conf, listing string
		want                []UnservedMapping
	}{
		{
			name: "a stale tier is named, a served one is not",
			conf: "env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n" +
				"env.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5-high\n",
			listing: listing,
			want:    []UnservedMapping{{Key: "ANTHROPIC_DEFAULT_OPUS_MODEL", Model: "claude-opus-4-6-thinking"}},
		},
		{
			name:    "the helper, subagent and main models are judged too",
			conf:    "env.ANTHROPIC_SMALL_FAST_MODEL=gemini-4-hydrogen-medium\nenv.CLAUDE_CODE_SUBAGENT_MODEL=gemini-4-carbon\nenv.ANTHROPIC_MODEL=gemini-4-carbon\n",
			listing: listing,
			want: []UnservedMapping{
				{Key: "ANTHROPIC_SMALL_FAST_MODEL", Model: "gemini-4-hydrogen-medium"},
				{Key: "CLAUDE_CODE_SUBAGENT_MODEL", Model: "gemini-4-carbon"},
				{Key: "ANTHROPIC_MODEL", Model: "gemini-4-carbon"},
			},
		},
		{
			name:    "a model_map that lands on a served id is served",
			conf:    "model_map={\"claude-opus-4-6-thinking\":\"claude-opus-5-5-high\"}\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n",
			listing: listing,
			want:    nil,
		},
		{
			name:    "a paged listing proves nothing",
			conf:    "env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n",
			listing: `{"data":[{"id":"claude-sonnet-5-5-high"}],"has_more":true}`,
			want:    nil,
		},
		{
			name:    "an empty mapping and a tier word are no mapping",
			conf:    "env.ANTHROPIC_DEFAULT_OPUS_MODEL=\nenv.ANTHROPIC_DEFAULT_HAIKU_MODEL=haiku\n",
			listing: listing,
			want:    nil,
		},
		{
			name:    "the window marker is not part of the served id",
			conf:    "env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5-5-high[1m]\n",
			listing: listing,
			want:    nil,
		},
		{
			name:    "an unreadable listing proves nothing",
			conf:    "env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n",
			listing: "not a listing",
			want:    nil,
		},
		{
			name:    "a listing that serves nothing proves nothing",
			conf:    "env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n",
			listing: `{"data":[]}`,
			want:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := filepath.Join(t.TempDir(), "prov.conf")
			if err := os.WriteFile(conf, []byte(tc.conf), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := UnservedMappings(conf, tc.listing); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UnservedMappings = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUnservedMappingNoteNamesTheKeyAndTheRepair: the launch prints this line
// before a session starts, and its words are the only place a person learns
// which alias will fail and where to fix it.
func TestUnservedMappingNoteNamesTheKeyAndTheRepair(t *testing.T) {
	t.Parallel()
	m := UnservedMapping{Key: "ANTHROPIC_DEFAULT_OPUS_MODEL", Model: "claude-opus-4-6-thinking"}
	got := UnservedMappingNote("gultra", "/home/u/.config/ccmorph/gultra.conf", m)
	for _, want := range []string{
		"ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking",
		"is not served",
		"/home/u/.config/ccmorph/gultra.conf",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("note %q does not name %q", got, want)
		}
	}
}
