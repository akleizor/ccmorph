package ctxwindow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

// The windows read a conf by the launch's own line syntax (profile.ParseConf):
// a conf that syntax refuses is refused here, never read in half, and a value is
// the bytes the launch reads, trailing space included.
func TestReadConfUsesTheLaunchSyntax(t *testing.T) {
	for _, c := range []struct {
		name, text string
		refused    bool
		model      string
	}{
		{"canonical", "type=apikey\nmodel=m\n", false, "m"},
		{"comment and blank", "# note\n\ntype=apikey\nmodel=m\n", false, "m"},
		{"trailing space is part of the value", "type=apikey\nmodel=m \n", false, "m "},
		{"a line without =", "type=apikey\nmodel\n", true, ""},
		{"a key twice", "model=a\nmodel=b\n", true, ""},
		{"an unknown key twice", "type=apikey\nmodel=m\ntransport=x\ntransport=y\n", true, ""},
		{"a carriage return", "type=apikey\r\nmodel=m\r\n", true, ""},
		{"an indented key", "type=apikey\n model=m\n", true, ""},
		{"an empty key", "type=apikey\n=m\n", true, ""},
		{"a value holding =", "type=apikey\nmodel=a=b\n", false, "a=b"},
		{"no final newline", "type=apikey\nmodel=m", false, "m"},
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

func TestReplaceFieldsUsesProfileParseConfLine(t *testing.T) {
	text := "type=gateway\n# keep comment\nmodel=old=x\ncontext_window.z=200000\ncontext_window.a=100000\n"
	path := filepath.Join(t.TempDir(), "p.conf")
	write(t, path, text)

	fields := []Field{{Key: "model", Value: str("new=x")}, {Key: "context_window.z"}}
	if ok, err := replaceFields(path, text, fields, nil); !ok || err != nil {
		t.Fatalf("replaceFields: ok=%v, err=%v", ok, err)
	}

	want := "type=gateway\n\nmodel=new=x\n\n# keep comment\ncontext_window.a=100000\n"
	if got := read(t, path); got != want {
		t.Fatalf("conf = %q, want %q", got, want)
	}
}

// The snapshot every discovery write starts from refuses the same conf: the
// identity stays pinned, the fields stay empty, and nothing is written.
func TestSnapshotRefusesWhatTheLaunchRefuses(t *testing.T) {
	e := setup(t)
	text := read(t, e.a) + "type=apikey\n"
	write(t, e.a, text)
	snap, err := profileSnapshot("a")
	var refused *profile.Error
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "duplicate key 'type' in 'a'") {
		t.Fatalf("snapshot err = %v, want the launch's duplicate-key refusal", err)
	}
	if snap == nil || snap.ID == nil || len(snap.Fields) != 0 {
		t.Fatalf("snapshot = %+v, want a pinned identity and no fields", snap)
	}
	if _, err := SaveDiscoveredCtx(context.Background(), "a", one("m", 300000), profileIdentityForTest("a"), false, nil, nil); err == nil {
		t.Fatal("a discovery write went ahead on a refused conf")
	}
	if read(t, e.a) != text {
		t.Fatal("a refused conf was rewritten")
	}
}
