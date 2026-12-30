//go:build ccmorph_test_harness

package cli

import (
	"fmt"
	"strings"
)

func (d cliDispatcher) dispatchEnvKeys(first string, rest []string) (int, bool) {
	if first != "_env_keys" {
		return 0, false
	}
	l := d.env
	lists := map[string][]string{"tuning": l.env.tuning, "profile": l.env.profileEnv, "launch": l.env.launchEnv,
		"backend": l.env.backend, "mapping": l.env.mapping}
	v, ok := lists[strings.Join(rest, "")]
	if !ok {
		return 2, true
	}
	fmt.Println(strings.Join(v, "\n"))
	return 0, true
}
