package cli

import (
	"bytes"
	"io"
	"regexp"
	"strings"
)

// providerLoginOutput filters only the bridge's sign-in transcript. Ordinary
// text streams as soon as it cannot be a log prefix: the Codex callback prompt
// has no newline, and the child waits for the answer before printing more.
type providerLoginOutput struct {
	out     io.Writer
	mode    loginOutputMode
	pending []byte
}

type loginOutputMode uint8

const (
	loginPrefix loginOutputMode = iota
	loginOrdinary
	loginDiscard
	loginWarning
	loginLongWarning
)

const loginBanner = "CLIProxyAPI Version:"
const loginTimestamp = "[0000-00-00 00:00:00] ["

var loginLogFields = regexp.MustCompile(`^\[(?:[0-9a-fA-F]{8}|--------)\] \[(trace|debug|info|warn|error|fatal|panic) *\] \[[\w./-]+\.go:[0-9]+\] $`)
var loginLogURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"']+`)

func loginOutputPrefix(p []byte) loginOutputMode {
	if bytes.HasPrefix([]byte(loginBanner), p) {
		if len(p) == len(loginBanner) {
			return loginDiscard
		}
		return loginPrefix
	}
	if len(p) <= len(loginTimestamp) {
		for i, c := range p {
			want := loginTimestamp[i]
			if (want == '0' && (c < '0' || c > '9')) || (want != '0' && c != want) {
				return loginOrdinary
			}
		}
		return loginPrefix
	}

	// A log has three bracketed metadata fields after the timestamp. Bail
	// as soon as their syntax diverges, rather than buffering instructions
	// that merely happen to start with a date or a bracket.
	rest := p[len(loginTimestamp)-1:]
	fields := 0
	for i, c := range rest {
		if i == 0 {
			continue
		}
		switch prev := rest[i-1]; prev {
		case ']':
			if c != ' ' {
				return loginOrdinary
			}
			if fields == 3 {
				m := loginLogFields.FindSubmatch(rest)
				if m == nil {
					return loginOrdinary
				}
				switch string(m[1]) {
				case "trace", "debug", "info":
					return loginDiscard
				default:
					return loginWarning
				}
			}
		default:
			if i >= 2 && rest[i-2] == ']' {
				if c != '[' {
					return loginOrdinary
				}
			} else if c == ']' {
				fields++
			} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || strings.ContainsRune(" ./_:-", rune(c))) {
				return loginOrdinary
			}
		}
	}
	if len(p) >= 256 {
		return loginOrdinary
	}
	return loginPrefix
}

func (f *providerLoginOutput) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if f.mode == loginPrefix {
			c := p[0]
			p = p[1:]
			written++
			f.pending = append(f.pending, c)
			f.mode = loginOutputPrefix(f.pending)
			if f.mode == loginOrdinary {
				if _, err := f.out.Write(f.pending); err != nil {
					return written, err
				}
			}
			if f.mode != loginPrefix {
				f.pending = f.pending[:0]
			}
			if c == '\n' {
				f.mode = loginPrefix
			}
			continue
		}
		n := len(p)
		if end := bytes.IndexByte(p, '\n'); end >= 0 {
			n = end + 1
		}
		switch f.mode {
		case loginOrdinary:
			if size, err := f.out.Write(p[:n]); err != nil {
				return written + size, err
			}
		case loginWarning:
			const maxWarning = 8192
			if len(f.pending)+n <= maxWarning {
				f.pending = append(f.pending, p[:n]...)
			} else {
				// Never print the truncated prefix of an unredacted URL.
				f.pending = append(f.pending[:0], "Bridge warning/error detail omitted (line too long)\n"...)
				f.mode = loginLongWarning
			}
		}
		if p[n-1] == '\n' {
			if err := f.flush(); err != nil {
				return written + n, err
			}
			f.mode = loginPrefix
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (f *providerLoginOutput) flush() error {
	p := f.pending
	f.pending = f.pending[:0]
	if len(p) == 0 {
		return nil
	}
	if f.mode == loginWarning {
		// Log URLs can contain callback credentials, including in the path.
		// The manual authorization link is separate, ordinary output.
		p = loginLogURL.ReplaceAll(p, []byte("<URL redacted>"))
	}
	_, err := f.out.Write(p)
	return err
}
