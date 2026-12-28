package cli

import (
	"fmt"
	"os"

	"github.com/akleizor/ccmorph/profile"
)

// profileVerb is `ccmorph profile`: name the profile this session runs on
// (#275).
func (flow *verbFlow) profileVerb(args []string) int {
	if len(args) > 0 {
		flow.l.err("usage: ccmorph profile")
		return 2
	}
	name := flow.sessionProfile()
	if name == "" {
		flow.l.err("not inside a ccmorph session")
		return 1
	}
	fmt.Println(name)
	return 0
}

// sessionProfile names the profile this session runs on, "" when it cannot be
// told. A session this ccmorph launched carries CCMORPH_PROFILE; one an older
// ccmorph launched still points CLAUDE_CONFIG_DIR at its profile dir, so both
// spell the name. The CLI and the /ccmorph:profile hook answer from here, so
// neither can guess a name the other would refuse (#1118).
func (flow *verbFlow) sessionProfile() string {
	name := os.Getenv("CCMORPH_PROFILE")
	if name == "" {
		name = flow.l.runner().configDirProfile()
	}
	if !profile.ValidName(name) {
		return ""
	}
	return name
}
