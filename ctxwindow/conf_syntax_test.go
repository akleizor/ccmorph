package ctxwindow

import (
	"os"
	"path/filepath"
	"testing"
)

// The windows read a conf by the launch's own syntax (profile.ParseConf): a
// conf the launch refuses is refused here, never read in half, and a value is
// the bytes the launch reads, trailing space included.
func TestReadConfUsesTheLaunchSyntax(t *testing.T) {
	for _, c := range []struct {
		name, text string
		refused    bool
		model      string
	}{
		{"canonical", "type=proxy\nmodel=m\n", false, "m"},
		{"comment and blank", "# note\n\ntype=proxy\nmodel=m\n", false, "m"},
		{"trailing space is part of the value", "type=proxy\nmodel=m \n", false, "m "},
		{"a line without =", "type=proxy\nmodel\n", true, ""},
		{"a key twice", "model=a\nmodel=b\n", true, ""},
		{"a carriage return", "type=proxy\r\nmodel=m\r\n", true, ""},
		{"an indented key", "type=proxy\n model=m\n", true, ""},
	} {
		path := filepath.Join(t.TempDir(), "p.conf")
		if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, fields, err := ReadConf(path)
		if (err != nil) != c.refused {
			t.Errorf("%s: err=%v, refused=%v", c.name, err, c.refused)
			continue
		}
		if !c.refused && fields["model"] != c.model {
			t.Errorf("%s: model=%q, want %q", c.name, fields["model"], c.model)
		}
	}
}
