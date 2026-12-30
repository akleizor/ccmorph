//go:build darwin

package util

import (
	"encoding/binary"
	"slices"
	"testing"
)

func kernProcArgs2(argc uint32, body string) []byte {
	b := make([]byte, 4+len(body))
	binary.NativeEndian.PutUint32(b, argc)
	copy(b[4:], body)
	return b
}

func TestParseProcArgs2TrailingEmptyArgumentAndEmptyExecutablePath(t *testing.T) {
	t.Parallel()
	valid := kernProcArgs2(3, "/usr/local/bin/node\x00\x00node\x00/a b/cli.js\x00\x00HOME=/x\x00")
	if exe, argv, ok := parseProcArgs2(valid); !ok || exe != "/usr/local/bin/node" || !slices.Equal(argv, []string{"node", "/a b/cli.js", ""}) {
		t.Fatalf("a trailing empty argument must parse, got exe %q argv %q ok=%v", exe, argv, ok)
	}
	// Without the NUL after cli.js, x is an unterminated third argument rather
	// than an empty third argument followed by trailing data.
	unterminated := kernProcArgs2(3, "/usr/local/bin/node\x00\x00node\x00/a b/cli.js\x00x")
	if exe, argv, ok := parseProcArgs2(unterminated); ok || exe != "" || argv != nil {
		t.Fatalf("an unterminated third argument must not parse, got exe %q argv %q ok=%v", exe, argv, ok)
	}
	if exe, argv, ok := parseProcArgs2(kernProcArgs2(1, "\x00\x00sh\x00")); ok || exe != "" || argv != nil {
		t.Fatalf("an empty executable path must not parse, got exe %q argv %q ok=%v", exe, argv, ok)
	}
}

func TestParseProcArgs2ReadsSyntheticDarwinBuffers(t *testing.T) {
	t.Parallel()
	env := "HOME=/Users/me\x00PATH=/usr/bin\x00"
	for _, tc := range []struct {
		name    string
		buf     []byte
		wantExe string
		wantArg []string
		wantOK  bool
	}{
		{
			name:    "path padding args and environment",
			buf:     kernProcArgs2(3, "/usr/local/bin/node\x00\x00\x00\x00node\x00/a b/cli.js\x00  two  spaces \x00"+env),
			wantExe: "/usr/local/bin/node",
			wantArg: []string{"node", "/a b/cli.js", "  two  spaces "},
			wantOK:  true,
		},
		{
			name:    "arguments without environment",
			buf:     kernProcArgs2(2, "/bin/sh\x00\x00sh\x00-c\x00"),
			wantExe: "/bin/sh",
			wantArg: []string{"sh", "-c"},
			wantOK:  true,
		},
		{
			name:    "empty argument between non-empty arguments",
			buf:     kernProcArgs2(3, "/bin/sh\x00\x00sh\x00\x00-x\x00"+env),
			wantExe: "/bin/sh",
			wantArg: []string{"sh", "", "-x"},
			wantOK:  true,
		},
		{
			name:    "trailing empty argument",
			buf:     kernProcArgs2(3, "/bin/sh\x00\x00sh\x00-c\x00\x00"+env),
			wantExe: "/bin/sh",
			wantArg: []string{"sh", "-c", ""},
			wantOK:  true,
		},
		{
			name:    "environment never read as arguments",
			buf:     kernProcArgs2(2, "/bin/sh\x00\x00sh\x00-c\x00EXTRA=1\x00ANOTHER\x00"),
			wantExe: "/bin/sh",
			wantArg: []string{"sh", "-c"},
			wantOK:  true,
		},
		{
			name:   "truncated final argument",
			buf:    kernProcArgs2(2, "/bin/sh\x00\x00sh\x00-c"),
			wantOK: false,
		},
		{
			name:   "fewer whole arguments than argc",
			buf:    kernProcArgs2(5, "/bin/sh\x00\x00sh\x00-c\x00"),
			wantOK: false,
		},
		{
			name:   "argc zero",
			buf:    kernProcArgs2(0, "/bin/sh\x00\x00sh\x00-c\x00"),
			wantOK: false,
		},
		{
			name:   "impossible large argc",
			buf:    kernProcArgs2(0xFFFFFFFF, "/bin/sh\x00\x00sh\x00-c\x00"),
			wantOK: false,
		},
		{
			name:   "argc larger than buffer",
			buf:    kernProcArgs2(16, "/bin/sh\x00\x00sh\x00-c\x00"),
			wantOK: false,
		},
		{
			name:   "missing path terminator",
			buf:    kernProcArgs2(1, "/usr/local/bin/node"),
			wantOK: false,
		},
		{
			name:   "empty executable path",
			buf:    kernProcArgs2(1, "\x00\x00sh\x00"),
			wantOK: false,
		},
		{
			name:   "buffer shorter than argc header",
			buf:    []byte{1, 0, 0},
			wantOK: false,
		},
		{
			name:   "empty buffer",
			buf:    nil,
			wantOK: false,
		},
		{
			name:   "path only with no argument",
			buf:    kernProcArgs2(1, "/bin/sh\x00\x00"),
			wantOK: false,
		},
		{
			name:   "leading empty argument indistinguishable from padding",
			buf:    kernProcArgs2(2, "/bin/sh\x00\x00\x00a\x00"),
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exe, argv, ok := parseProcArgs2(tc.buf)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (exe %q argv %q)", ok, tc.wantOK, exe, argv)
			}
			if !ok {
				if exe != "" || argv != nil {
					t.Fatalf("a rejected record must return no exe or argv, got %q %q", exe, argv)
				}
				return
			}
			if exe != tc.wantExe || !slices.Equal(argv, tc.wantArg) {
				t.Fatalf("got exe %q argv %q, want exe %q argv %q", exe, argv, tc.wantExe, tc.wantArg)
			}
		})
	}
}
