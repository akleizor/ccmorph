package bridge_test

import (
	"os"

	"github.com/akleizor/ccmorph/translator"
)

// The bridge re-execs this test binary. Dispatch outside package util to
// preserve the production dependency direction (translator imports shim/util).
func init() {
	if len(os.Args) > 3 && os.Args[1] == "--internal" && os.Args[2] == "translator" {
		os.Exit(translator.Main(os.Args[3:], func(int) error { return nil }))
	}
}
