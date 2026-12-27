package util

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
)

// HasConversation reports whether a transcript holds a conversation Claude Code
// can resume. Claude Code refuses an id whose transcript carries no record with
// the identity it resumes by -- which is every session that has yet to see its
// first message, the file still empty or not written (#288).
//
// Streams line-by-line under the same #410 owner/regular/no-FIFO guards as
// transcript() so large transcripts return on the first matching record instead
// of reading and parsing the entire file on every resume launch.
func HasConversation(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	f, _, ok := openOwnedRegular(real, os.Geteuid(), false)
	if !ok {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte{'\n'})
			if !utf8.Valid(line) {
				return false
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if trimmed[0] != '{' {
					if _, perr := ordjson.Parse(line); perr == nil {
						return false
					}
				} else if bytes.Contains(trimmed, []byte(`\u`)) ||
					(bytes.Contains(trimmed, []byte(`"sessionId"`)) &&
						bytes.Contains(trimmed, []byte(`"uuid"`)) &&
						bytes.Contains(trimmed, []byte(`"timestamp"`))) {
					if v, perr := ordjson.Parse(line); perr == nil {
						o := asObj(v)
						if o == nil {
							return false
						}
						if s, ok := getKey(o, "sessionId").(string); ok && s != "" {
							if u, ok := getKey(o, "uuid").(string); ok && u != "" {
								if ts, ok := getKey(o, "timestamp").(string); ok && ts != "" {
									return true
								}
							}
						}
					}
				}
			}
		}
		if rerr != nil {
			return false
		}
	}
}
