package ordjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"syscall"
	"unicode/utf8"
)

// IsDigits reports whether s is one or more ASCII digits.
func IsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// IsNumber reports whether s parses as a floating-point number.
func IsNumber(s string) bool { _, err := strconv.ParseFloat(s, 64); return err == nil }

// StripBOM drops the byte-order mark an editor may have put on a JSON file.
func StripBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) }

// Truthy is Python's bool() over a value this package decoded: nil, false, "",
// zero, an empty array and an empty object are false, everything else true.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	case []any:
		return len(t) > 0
	case *Obj:
		return t.Len() > 0
	}
	return true
}

// TruncRunes cuts s to at most n runes, leaving it untouched when it fits.
func TruncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// CompactString returns the compact ordered JSON encoding of v as a string.
func CompactString(v any) string { return string(Marshal(v, false)) }

// PyStr uses Python's spelling for JSON scalars and compact JSON for containers.
func PyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return string(t)
	default:
		return CompactString(v)
	}
}

// AsObj returns v as an object, or nil if v is not an object.
func AsObj(v any) *Obj { o, _ := v.(*Obj); return o }

// GetKey returns an object's value, or nil if the object or key is absent.
func GetKey(o *Obj, k string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(k)
	return v
}

// ReadFile reads and parses one ordered JSON document from a regular file
// without blocking on a FIFO or device.
func ReadFile(path string) (any, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("not a regular file")}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}
