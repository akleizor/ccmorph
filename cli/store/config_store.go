package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/paths"
)

// content is one file read as bytes; nil means it does not exist.
func content(path string) ([]byte, error) {
	b, err := paths.ReadRegularFile(path)
	if os.IsNotExist(err) && !paths.Lexists(path) {
		return nil, nil
	}
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Path == path {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if b == nil {
		b = []byte{}
	}
	return b, nil
}

func sameBytes(a, b []byte) bool {
	return (a == nil) == (b == nil) && string(a) == string(b)
}

func fingerprint(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		if p == nil {
			io.WriteString(h, "none;")
			continue
		}
		fmt.Fprintf(h, "%d:", len(p))
		h.Write(p)
		io.WriteString(h, ";")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func decodeUTF8(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", errors.New("configuration is not valid UTF-8")
	}
	return string(b), nil
}

// dictMerge is the store's recursive dict merge: objects merge, anything else replaces.
func dictMerge(base, override *ordjson.Obj) *ordjson.Obj {
	result := ordjson.New()
	for _, k := range base.Keys() {
		v, _ := base.Get(k)
		result.Set(k, v)
	}
	for _, k := range override.Keys() {
		v, _ := override.Get(k)
		cur, _ := result.Get(k)
		co, cok := cur.(*ordjson.Obj)
		vo, vok := v.(*ordjson.Obj)
		if cok && vok {
			result.Set(k, dictMerge(co, vo))
		} else {
			result.Set(k, v)
		}
	}
	return result
}

func objField(o *ordjson.Obj, key string, msg string) (*ordjson.Obj, error) {
	v, has := o.Get(key)
	if !has {
		return ordjson.New(), nil
	}
	r, ok := v.(*ordjson.Obj)
	if !ok {
		return nil, errors.New(msg)
	}
	return r, nil
}

// hasSpace is Python's str.isspace, which also counts U+001C-U+001F; ctxwindow
// refuses those in a model id, and a store that accepted one would write a
// value the context reader then silently drops.
func hasSpace(s string) bool {
	for _, c := range s {
		if unicode.IsSpace(c) || (c >= 0x1c && c <= 0x1f) {
			return true
		}
	}
	return false
}

// ModelIDShape reports whether v can be a model id at all: the store's own rule
// for a saved model, so a flag or picker token keeps its dedicated refusal
// instead of being misdescribed as "not served".
func ModelIDShape(v string) bool {
	return v != "" && v != "?" && !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "@") && !hasSpace(v)
}

// replaceFile is the commit step of a save; a test seam for a failing replacement.
var replaceFile = os.Rename

// refusal is a value the store was asked to save and will not: the fault is in
// the request, not in the configuration files, so it prints as its own sentence,
// never as a failed save or read (#264).
type refusal struct{ msg string }

func (r *refusal) Error() string { return r.msg }

func refuse(format string, a ...any) error { return &refusal{fmt.Sprintf(format, a...)} }

// StoreChange is what a set or configure operation saves; a Snapshot, when set,
// must still match the profile's files. Type, Endpoint and Credential are read by
// configure only.
type StoreChange struct {
	Model, Effort, Snapshot, Type, Endpoint, Credential string
	KeepCredential                                      bool
	// MonthlyBudget, when non-nil, writes monthly_budget_usd=<value> to the
	// profile conf, or removes it when pointing to the empty string.
	MonthlyBudget *string
}

// StoreArgs is one operation of the profile's configuration store (get, snapshot,
// model-settings, seed-model-defaults, prepare-launch, set, configure) over its
// conf, settings layer and the shared canonical settings. A prepare-launch with a
// Materialize argv runs settings-compose over it afterwards.
type StoreArgs struct {
	Op, Conf, Settings, Key, Shared string
	Mapping                         []string
	Materialize                     []string
	Change                          StoreChange
	// Live is the descriptor this process holds for the profile's live lock,
	// nil when it holds none: a projection run inside a launch upgrades the
	// launch's own lock instead of waiting on it (#939).
	Live *os.File
	// LiveWait overrides paths.LockWait for the profile live lock when positive.
	LiveWait time.Duration
	// Wrote, when non-nil, is set to true if ConfigStore replaced any file on
	// disk (or failed/materialized so callers must treat on-disk state as changed)
	// and false when a save op succeeded without touching any file.
	Wrote *bool
}

// layerProfileDir is the profile dir a layer path names, "" when the path is
// not one of the three spellings a profile's layer has. A whole-file write of
// it derives the profile's live lock from this (#939).
func layerProfileDir(path string) string {
	switch filepath.Base(path) {
	case settingscompose.GeneratedFile, settingscompose.LayerFile:
		return filepath.Dir(path)
	case filepath.Base(settingscompose.BaseFile):
		if filepath.Base(filepath.Dir(path)) == filepath.Dir(settingscompose.BaseFile) {
			return filepath.Dir(filepath.Dir(path))
		}
	}
	return ""
}

var errConcurrentStoreWrite = errors.New("profile changed while configuring; nothing saved")
