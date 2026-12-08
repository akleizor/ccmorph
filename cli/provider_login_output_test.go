package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestProviderLoginOutput(t *testing.T) {
	// CLIProxyAPI v8.0.76-akleizor.7: main's banner and sdk/auth/codex.go's
	// manual fallback. A prompt without a newline must be readable now.
	var stdout, stderr bytes.Buffer
	a, b := providerLoginOutput{out: &stdout}, providerLoginOutput{out: &stderr}
	write := func(f *providerLoginOutput, text string) {
		t.Helper()
		for i := range len(text) {
			if _, err := f.Write([]byte(text[i : i+1])); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(&a, "CLIProxyAPI Ver")
	write(&b, "[2026-12-09 09:01:02] [abcdef12] [error] [auth/codex.go:19] retry https://fixture.invalid/callback/CANARY\n")
	write(&b, "Device code: TEST-123\n")
	write(&a, "sion: fixture build\n")
	write(&a, "[2026-12-09 09:01:02] [--------] [debug] [main.go:661] internal\n")
	write(&a, "Visit the following URL:\nhttps://fixture.invalid/authorize?state=fixture\n")
	write(&a, "Paste the Codex callback URL:")
	if got, want := stdout.String(), "Visit the following URL:\nhttps://fixture.invalid/authorize?state=fixture\nPaste the Codex callback URL:"; got != want {
		t.Fatalf("stdout at prompt = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "retry <URL redacted>\nDevice code: TEST-123\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}

	odd := "\n[Not bridge metadata]\n[2026-12-09 09:01:02] [" + strings.Repeat("a", 300) + "\n"
	write(&a, odd)
	if !strings.HasSuffix(stdout.String(), odd) {
		t.Fatal("unrecognized or overlong prefix was swallowed")
	}
	write(&a, "CLIProxyAPI Ver")
	if err := a.flush(); err != nil || !strings.HasSuffix(stdout.String(), "CLIProxyAPI Ver") {
		t.Fatalf("EOF lost partial ordinary output: %q (%v)", stdout.String(), err)
	}
}
