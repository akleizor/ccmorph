package paths

import (
	"bytes"
	"encoding/json"
)

// ArchiveCopySuffix names the internal key a reader gives the archived copy
// of a row when a live row of the same file name carries a different
// identity: the two are not one turn, so the folder copy keeps the file name
// and the archive copy rides alongside under this suffix. The byte cannot
// appear in a file name, so the key cannot collide with one (#654).
const ArchiveCopySuffix = "\x00archive"

// SameNamedRows is the store's one merge rule, shared by all three readers —
// quota's tallies, libexec/ccmorph-core's report, and share/usage-export.
// Two rows that share a file name are one turn, and the newer one wins, only
// when their identity agrees: a non-empty response_id both hold, a turn_id
// that must match whenever it is there, and an empty turn only when both
// rows carry equal string timestamps. A non-string identity member is not
// a match. Duplicate members use json.Unmarshal's last-wins semantics.
func SameNamedRows(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var ra, rb rowIdentity
	if json.Unmarshal(a, &ra) != nil || json.Unmarshal(b, &rb) != nil {
		return false
	}
	if ra.ID == "" || ra.ID != rb.ID {
		return false
	}
	ta, taOK := rawString(ra.Turn)
	tb, tbOK := rawString(rb.Turn)
	if (len(ra.Turn) > 0 && !taOK) || (len(rb.Turn) > 0 && !tbOK) || ta != tb {
		return false
	}
	if ta == "" {
		sa, saOK := rawString(ra.Stamp)
		sb, sbOK := rawString(rb.Stamp)
		return saOK && sbOK && sa == sb
	}
	return true
}

type rowIdentity struct {
	ID    string          `json:"response_id"`
	Turn  json.RawMessage `json:"turn_id"`
	Stamp json.RawMessage `json:"timestamp"`
}

// rawString reads a top-level member as a string: absent, null, or any other
// JSON kind is not one.
func rawString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}
