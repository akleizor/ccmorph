package util_test

import (
	"os"

	"github.com/akleizor/ccmorph/translator"
)

// The bridge re-execs this test binary. Dispatch outside package util to
// preserve the production dependency direction (translator imports shim/util).
func init() {
	if len(os.Args) > 2 && os.Args[1] == "translator" {
		translator.Main(os.Args[2:], func(int) error { return nil })
		os.Exit(0)
	}
}
