package store

import (
	"encoding/json"
	"fmt"
	"strings"
)

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// ModelIDShape reports whether v can be a model id at all: the store's own rule
// for a saved model, so a flag or picker token keeps its dedicated refusal
// instead of being misdescribed as "not served".
func ModelIDShape(v string) bool {
	return v != "" && v != "?" && !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "@") && !hasSpace(v)
}
