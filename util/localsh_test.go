package util

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PARSER_AMBIENT", "ambient")
	t.Setenv("PARSER_EXISTING", "old")
	path := filepath.Join(t.TempDir(), "local.sh")
	for _, tc := range []struct {
		name, input string
		want        []LocalSet
		bad         int
	}{
		{"assignments", `
# a comment
PARSER_SEED='literal $PARSER_AMBIENT' # comment
export PARSER_URL="${PARSER_AMBIENT}/$PARSER_SEED"
export PARSER_EMPTY=
PARSER_EXISTING=~/local # comment
CCMORPH_PARSER_OPTIN=on
`, []LocalSet{
			{"PARSER_SEED", "literal $PARSER_AMBIENT", false},
			{"PARSER_URL", "ambient/literal $PARSER_AMBIENT", true},
			{"PARSER_EMPTY", "", true},
			{"PARSER_EXISTING", filepath.Join(home, "local"), true},
			{"CCMORPH_PARSER_OPTIN", "on", true},
		}, 0},
		{"whole file refused", `export VALID=yes
command
1BAD=value
CCMORPH_STATE_DIR=/wrong
CCMORPH_LIB_DIR=/wrong
A='unterminated
B="quoted" trailing
C="${missing"
D=${NAME:-fallback}
E=$1
F=two words
G="$(command)"
H='quoted' trailing
I="unterminated
J=back\slash
`, nil, 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			var diagnostics bytes.Buffer
			got, ok := ParseLocal(path, &diagnostics)
			if ok != (tc.bad == 0) || !reflect.DeepEqual(got, tc.want) || strings.Count(diagnostics.String(), "not a NAME=value line") != tc.bad {
				t.Fatalf("assignments = %#v, ok = %t, diagnostics = %s", got, ok, &diagnostics)
			}
		})
	}
	if sets, ok := ParseLocal(path+".missing", io.Discard); ok || sets != nil {
		t.Fatalf("missing file = %v, %t", sets, ok)
	}
}

func TestLocalProxyEnv(t *testing.T) {
	const edge = "http://edge.invalid:81"
	t.Setenv("HTTPS_PROXY", edge)
	dir := t.TempDir()
	path := filepath.Join(dir, "local.sh")
	for _, tc := range []struct {
		name, input string
		want        map[string]string
	}{
		{"only exported proxy settings", `
PARSER_PROXY=http://host.invalid:80
export HTTPS_PROXY=$PARSER_PROXY
export HTTPS_PROXY=http://host.invalid:82
export NO_PROXY=.internal.invalid
export UNRELATED=value
`, map[string]string{"HTTPS_PROXY": "http://host.invalid:82", "NO_PROXY": ".internal.invalid"}},
		{"invalid config contributes no proxy", "export HTTPS_PROXY=http://host.invalid:82\ncommand\n", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := LocalProxyEnv(dir); !reflect.DeepEqual(got, tc.want) || os.Getenv("HTTPS_PROXY") != edge {
				t.Fatalf("proxy settings = %v, ambient HTTPS_PROXY = %q", got, os.Getenv("HTTPS_PROXY"))
			}
		})
	}
}
