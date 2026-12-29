package cli

import (
	"fmt"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/ui"
)

// uiVerb routes profile-aware test operations and delegates terminal operations.
func (flow *verbCLI) uiVerb(args []string) int {
	a := append(args, "", "", "", "")
	var answer string
	var ok bool
	switch a[0] {
	case "rows":
		answer, ok = (&configFlow{env: flow.env}).valueRows(a[1], a[2])
	case "pick":
		answer, ok = (&configFlow{env: flow.env}).pickValue(a[1], a[2])
	case "default":
		f, _ := flow.env.profiles.readRaw(a[2])
		answer, _, ok = (&configFlow{env: flow.env}).promptDefault(a[1], a[2], a[3], f["type"], f["base_url"], nil)
	default:
		return ui.Verb(args, ops.FzfInstallStep)
	}
	if !ok {
		return 1
	}
	fmt.Println(answer)
	return 0
}
