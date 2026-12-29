package paths

import "testing"

func TestShellQuote(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"safe path", "./Ab_9-bin", "./Ab_9-bin"},
		{"empty", "", "''"},
		{"spaces", "two words", "'two words'"},
		{"apostrophes", "a'b'c", `'a'\''b'\''c'`},
		{"expansion", "~/$HOME/$(cmd)*", "'~/$HOME/$(cmd)*'"},
		{"newline and unicode", "字\nnext", "'字\nnext'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShellQuote(tc.in); got != tc.want {
				t.Fatalf("ShellQuote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
