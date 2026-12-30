package paths

import "testing"

func TestShellQuote(t *testing.T) {
	for _, tc := range []struct {
		name, in                              string
		posix, single, path, word, zsh, shlex string
	}{
		{"safe path", "./Ab_9-bin", "./Ab_9-bin", "'./Ab_9-bin'", "./Ab_9-bin", "./Ab_9-bin", "./Ab_9-bin", "./Ab_9-bin"},
		{"empty", "", "''", "''", "''", "''", "''", "''"},
		{"spaces", "two words", "'two words'", "'two words'", "'two words'", "'two words'", "'two words'", "'two words'"},
		{"apostrophes", "a'b'c", `'a'\''b'\''c'`, `'a'\''b'\''c'`, `'a'\''b'\''c'`, `'a'\''b'\''c'`, `'a'\''b'\''c'`, `'a'"'"'b'"'"'c'`},
		{"expansion", "~/$HOME/$(cmd)*", "'~/$HOME/$(cmd)*'", "'~/$HOME/$(cmd)*'", "'~/$HOME/$(cmd)*'", "'~/$HOME/$(cmd)*'", "'~/$HOME/$(cmd)*'", "'~/$HOME/$(cmd)*'"},
		{"newline and unicode", "字\nnext", "'字\nnext'", "'字\nnext'", "'字\nnext'", "'字\nnext'", "'字\nnext'", "'字\nnext'"},
		{"path punctuation", "a:b@c%d+e=f", "'a:b@c%d+e=f'", "'a:b@c%d+e=f'", "a:b@c%d+e=f", "a:b@c%d+e=f", "a:b@c%d+e=f", "a:b@c%d+e=f"},
		{"leading equals", "=ls", "'=ls'", "'=ls'", "=ls", "=ls", "'=ls'", "=ls"},
		{"comma", "a,b", "'a,b'", "'a,b'", "'a,b'", "a,b", "a,b", "a,b"},
		{"shell syntax", `$HOME;a"b\c`, `'$HOME;a"b\c'`, `'$HOME;a"b\c'`, `'$HOME;a"b\c'`, `'$HOME;a"b\c'`, `'$HOME;a"b\c'`, `'$HOME;a"b\c'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, policy := range []struct {
				name  string
				quote func(string) string
				want  string
			}{
				{"ShellQuote", ShellQuote, tc.posix},
				{"ShellSingleQuote", ShellSingleQuote, tc.single},
				{"ShellQuotePath", ShellQuotePath, tc.path},
				{"ShellQuoteWord", ShellQuoteWord, tc.word},
				{"ShellQuoteZshWord", ShellQuoteZshWord, tc.zsh},
				{"ShlexQuote", ShlexQuote, tc.shlex},
			} {
				if got := policy.quote(tc.in); got != policy.want {
					t.Errorf("%s(%q) = %q, want %q", policy.name, tc.in, got, policy.want)
				}
			}
		})
	}
}
