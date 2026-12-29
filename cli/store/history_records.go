package store

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// readHistory reads a prompt-history file as its lines, newline included; a
// missing file is no history, an unreadable one is a failure.
func readHistory(p string) ([]string, bool) {
	b, err := paths.ReadRegularFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true
		}
		return nil, false
	}
	lines := strings.SplitAfter(string(b), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	} else if n > 0 {
		lines[n-1] += "\n" // an unterminated last record still compares as a record
	}
	return lines, true
}

// historyTime is a prompt record's timestamp — the field Claude Code orders
// history by — false when the line is not a record a reader can order.
func historyTime(line string) (int64, bool) {
	v, err := ordjson.Parse([]byte(line))
	if err != nil {
		return 0, false
	}
	n, ok := ordjson.GetKey(ordjson.AsObj(v), "timestamp").(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return i, true
}
