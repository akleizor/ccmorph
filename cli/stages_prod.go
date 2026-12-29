//go:build !ccmorph_test_harness

package cli

import "github.com/akleizor/ccmorph/util/budget"

func dispatchLaunchStage(*launchController, []string, *budget.TicketBudget) (int, bool) {
	return 0, false
}
