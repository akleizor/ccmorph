package ordjson

import (
	"encoding/json"
	"testing"
)

func TestRoundTripKeepsKeyOrderAndNumbers(t *testing.T) {
	in := `{"z":1.0,"a":{"y":[1e22,"é<>"],"b":null},"m":true}`
	v, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(Marshal(v, false)); got != in {
		t.Fatalf("got %s", got)
	}
	o := v.(*Obj)
	o.Set("z", "new")
	o.Set("n", 2)
	if !o.Delete("a") {
		t.Fatal("Delete reported an existing key as absent")
	}
	if got := string(Marshal(o, false)); got != `{"z":"new","m":true,"n":2}` {
		t.Fatalf("got %s", got)
	}
	if got := string(Marshal(Clone(New()), true)); got != "{}" {
		t.Fatalf("got %s", got)
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	for _, s := range []string{``, `{"a":1`, `{"a":1} x`, `[1,]`, `[1`, `[x]`, `{"a":`, `{"a":x}`, `{1:2}`, "{\"k\":\"l\xe9on\"}", "\xff"} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%q parsed", s)
		}
	}
}

// A lone surrogate is what Node's JSON.stringify writes for a broken pasted
// pair ("a b\ud83d c"). Python kept the escape as it was; decoding it to U+FFFD
// and writing that back silently mutated .claude.json (#48, again in #163).
func TestRoundTripKeepsALoneSurrogate(t *testing.T) {
	in := `{"h":["a b\ud83d c","\udc00"]}`
	v, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(Marshal(v, false)); got != in {
		t.Fatalf("compact:\n got %q\nwant %q", got, in)
	}
	pretty := "{\n  \"h\": [\n    \"a b\\ud83d c\",\n    \"\\udc00\"\n  ]\n}"
	if got := string(Marshal(v, true)); got != pretty {
		t.Fatalf("pretty:\n got %q\nwant %q", got, pretty)
	}
	key := `{"k\ud800":1}`
	kv, err := Parse([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(Marshal(kv, false)); got != key {
		t.Fatalf("key:\n got %q\nwant %q", got, key)
	}
	// A valid pair is one code point, not two escapes.
	pair, err := Parse([]byte(`"\ud83d\ude00"`))
	if err != nil {
		t.Fatal(err)
	}
	if string(Marshal(pair, false)) != `"😀"` {
		t.Fatalf("pair: %q", Marshal(pair, false))
	}
}

// Two integer literals above 2^53 are different numbers; the Float64 fallback
// compared them equal, so an edit between them was skipped on rewrite.
func TestEqualKeepsDistinctNumbersDistinct(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"9007199254740993", "9007199254740992", false},
		{"9007199254740992", "9007199254740993", false},
		{"12345678901234567890", "12345678901234567891", false},
		{"1", "1.0", true},
		{"-0", "0", true},
		{"1e2", "100", true},
		{"1.0000000000000000000001", "1", false},
	} {
		if got := Equal(json.Number(c.a), json.Number(c.b)); got != c.want {
			t.Errorf("%s vs %s = %v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", false},
		{"0", true},
		{"1234567890", true},
		{"-1", false},
		{"12a", false},
		{"1.2", false},
		{" 1", false},
	} {
		if got := IsDigits(tc.in); got != tc.want {
			t.Errorf("IsDigits(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"0", true},
		{"-12.5", true},
		{"1e10", true},
		{"", false},
		{"abc", false},
		{"12x", false},
	} {
		if got := IsNumber(tc.in); got != tc.want {
			t.Errorf("IsNumber(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	if got := string(StripBOM([]byte("\xef\xbb\xbf{\"a\":1}"))); got != `{"a":1}` {
		t.Errorf("StripBOM with BOM = %q", got)
	}
	if got := string(StripBOM([]byte(`{"a":1}`))); got != `{"a":1}` {
		t.Errorf("StripBOM without BOM = %q", got)
	}

	nonEmptyObj := New()
	nonEmptyObj.Set("k", "v")
	for _, tc := range []struct {
		name string
		v    any
		want bool
	}{
		{"nil", nil, false},
		{"false", false, false},
		{"true", true, true},
		{"empty string", "", false},
		{"non-empty string", "x", true},
		{"zero number", json.Number("0"), false},
		{"zero float", json.Number("0.0"), false},
		{"non-zero number", json.Number("-0.5"), true},
		{"empty slice", []any{}, false},
		{"non-empty slice", []any{1}, true},
		{"empty obj", New(), false},
		{"non-empty obj", nonEmptyObj, true},
		{"other type", struct{}{}, true},
	} {
		if got := Truthy(tc.v); got != tc.want {
			t.Errorf("Truthy(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"abc", 3, "abc"},
		{"hi", 5, "hi"},
		{"你好世界", 2, "你好"},
		{"abc", 0, ""},
	} {
		if got := TruncRunes(tc.s, tc.n); got != tc.want {
			t.Errorf("TruncRunes(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}

func TestObjAccessorsAndMarshalEdges(t *testing.T) {
	t.Parallel()

	o := New()
	o.Set("b", 2)
	o.Set("a", 1)
	o.Set("b", 20)
	if o.Delete("missing") {
		t.Fatal("Delete reported removing an absent key")
	}

	if o.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", o.Len())
	}
	if !o.Has("a") || o.Has("missing") {
		t.Fatalf("Has mismatch: a=%v missing=%v", o.Has("a"), o.Has("missing"))
	}
	if v, ok := o.Get("b"); !ok || v != 20 {
		t.Fatalf("Get(b) = (%v, %v), want (20, true)", v, ok)
	}
	keys := o.Keys()
	if len(keys) != 2 || keys[0] != "b" || keys[1] != "a" {
		t.Fatalf("Keys() = %v, want [b a]", keys)
	}
	keys[0] = "mutated"
	if o.Keys()[0] != "b" {
		t.Fatal("Keys() returned slice aliasing internal key list")
	}

	var nilObj *Obj
	var nilSlice []any
	if got := string(Marshal(nilObj, false)); got != "null" {
		t.Errorf("Marshal((*Obj)(nil)) = %q, want null", got)
	}
	if got := string(Marshal(nilSlice, false)); got != "null" {
		t.Errorf("Marshal(([]any)(nil)) = %q, want null", got)
	}

	bad := make(chan int)
	if got := string(Marshal(bad, false)); got != "null" {
		t.Errorf("Marshal(chan) = %q, want null", got)
	}
	badObj := New()
	badObj.Set("bad", bad)
	if _, err := badObj.MarshalJSON(); err == nil {
		t.Error("Obj.MarshalJSON with chan value succeeded, want error")
	}
	if _, err := encode([]any{bad}); err == nil {
		t.Error("encode([]any{chan}) succeeded, want error")
	}
}

func TestUnescapeAndUnquote(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"plain", "hello", "hello"},
		{"standard escapes", `\"\\\/\b\f\n\r\t`, "\"\\/\b\f\n\r\t"},
		{"unicode bmp", `\u0041\u00e9`, "Aé"},
		{"unknown escape", `\x`, "x"},
		{"trailing backslash", `abc\`, "abc"},
		{"short hex", `\u12`, "\x00"},
		{"invalid hex", `\uzzzz`, "\x00"},
		{"high surrogate then bmp", `\ud83d\u0041`, "\xed\xa0\xbdA"},
	} {
		if got := Unescape([]byte(tc.in)); got != tc.want {
			t.Errorf("Unescape(%s: %q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}

	if got := unquote([]byte("x")); got != "x" {
		t.Errorf("unquote(short) = %q, want %q", got, "x")
	}
}

func TestCloneAndEqual(t *testing.T) {
	t.Parallel()

	orig, err := Parse([]byte(`{"a":1,"nested":{"x":[1,true,"hi"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	cloned := Clone(orig).(*Obj)
	if !Equal(orig, cloned) {
		t.Fatal("Clone is not Equal to original")
	}

	// Mutating the clone must not mutate the original.
	nested := cloned.m["nested"].(*Obj)
	nested.Set("x", []any{json.Number("99")})
	if Equal(orig, cloned) {
		t.Fatal("mutating clone changed Equal against original")
	}

	reordered, err := Parse([]byte(`{"nested":{"x":[1.0,true,"hi"]},"a":1.0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !Equal(orig, reordered) {
		t.Fatal("Equal should ignore object key order and match 1 == 1.0")
	}

	otherKey, _ := Parse([]byte(`{"a":1,"other":2}`))
	shorter, _ := Parse([]byte(`{"a":1}`))
	for _, tc := range []struct {
		name string
		a, b any
		want bool
	}{
		{"obj vs slice", orig, []any{}, false},
		{"obj diff len", orig, shorter, false},
		{"obj diff key", orig, otherKey, false},
		{"slice vs obj", []any{1}, orig, false},
		{"slice diff len", []any{1}, []any{1, 2}, false},
		{"slice diff elem", []any{1}, []any{2}, false},
		{"same number string", json.Number("42"), json.Number("42"), true},
		{"number vs string", json.Number("42"), "42", false},
		{"invalid number", json.Number("bad"), json.Number("1"), false},
		{"sci diff", json.Number("1e2"), json.Number("1e3"), false},
		{"primitives equal", "abc", "abc", true},
		{"primitives unequal", "abc", "xyz", false},
	} {
		if got := Equal(tc.a, tc.b); got != tc.want {
			t.Errorf("Equal(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
