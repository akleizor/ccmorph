package util

import "github.com/akleizor/ccmorph/ordjson"

// Advise wraps msg as the SessionStart hook's systemMessage.
func Advise(msg string) string {
	o := ordjson.New()
	o.Set("systemMessage", msg)
	return jsonOut(o)
}
