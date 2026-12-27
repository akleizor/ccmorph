package util

import (
	"slices"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// UnwireStatusline drops the statusLine of the settings file at path when its
// command is one ccmorph itself once wired (one of owned).
func UnwireStatusline(path string, owned ...string) error {
	v, err := loadJSON(path)
	if err != nil {
		return nil
	}
	doc := asObj(v)
	if doc == nil {
		return nil
	}
	cmd, _ := getKey(asObj(getKey(doc, "statusLine")), "command").(string)
	if cmd == "" || !slices.Contains(owned, cmd) {
		return nil
	}
	doc.Delete("statusLine")
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".sl.*", Data: []byte(string(ordjson.Marshal(doc, true)) + "\n"), Mode: 0o600})
}
