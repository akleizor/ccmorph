package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/ordjson"
)

func jsonOut(v any) string { return string(ordjson.Marshal(v, false)) }

func asObj(v any) *ordjson.Obj { o, _ := v.(*ordjson.Obj); return o }

func getKey(o *ordjson.Obj, k string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(k)
	return v
}

func loadJSON(path string) (any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ordjson.Parse(b)
}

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

// flockSyscall is syscall.Flock; tests swap it to inject an interrupted call.
var flockSyscall = syscall.Flock

// flockFile takes how on fd, retrying when the kernel interrupts the call.
func flockFile(fd, how int) error {
	for {
		err := flockSyscall(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
