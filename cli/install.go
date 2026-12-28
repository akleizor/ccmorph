package cli

import (
	"io"

	"github.com/akleizor/ccmorph/cli/install"
)

func InstallMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return install.Main(args, Version, stdin, stdout, stderr)
}
