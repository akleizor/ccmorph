// Package util holds the small shared runtime helpers behind `ccmorph-core util <verb>`,
// process tables, daemon locks, transcript tail reads, and native HTTP probes.
package util

import (
	"fmt"
	"io"

	"github.com/akleizor/ccmorph/ordjson"
)

// Verb is one `ccmorph-core util <verb>` handler.
type Verb = func(args []string, in io.Reader, out, errw io.Writer) int

var verbs = map[string]Verb{
	"route-hold": routeHold,
}

// Main runs `util <verb> args...` over the built-in util verbs.
func Main(args []string, in io.Reader, out, errw io.Writer) int {
	return MainWithVerbs(args, in, out, errw, nil)
}

// MainWithVerbs runs `util <verb> args...` over the built-in util verbs plus
// caller-supplied extra verbs (such as bridge-start, claude-session, and
// agentproxy RC verbs). Higher layers pass their verbs explicitly instead of
// mutating package state.
func MainWithVerbs(args []string, in io.Reader, out, errw io.Writer, extra map[string]Verb) int {
	if len(args) == 0 {
		fmt.Fprintln(errw, "usage: ccmorph-core util <verb> ...")
		return 2
	}
	v := verbs[args[0]]
	if extra != nil {
		if ev, ok := extra[args[0]]; ok {
			if v != nil {
				panic("util: verb " + args[0] + " is registered twice")
			}
			v = ev
		}
	}
	if v == nil {
		fmt.Fprintln(errw, "usage: ccmorph-core util <verb> ...")
		return 2
	}
	return v(args[1:], in, out, errw)
}

func asObj(v any) *ordjson.Obj { o, _ := v.(*ordjson.Obj); return o }

func getKey(o *ordjson.Obj, k string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(k)
	return v
}
