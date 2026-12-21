// Command ccmorph-driver-agy bridges the local Messages API to the Antigravity CLI.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/akleizor/ccmorph/agyadapter"
	"github.com/akleizor/ccmorph/util"
)

// make shim and make dist inject the release from cli/version.go without linking cli.
var version = util.DevelopmentVersion

func init() { util.SetCoreVersion(version) }

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			os.Exit(agyadapter.Serve(os.Args[2:]))
		case "version", "--version":
			fmt.Println(version)
			return
		case "verify-login":
			fs := flag.NewFlagSet("verify-login", flag.ExitOnError)
			bin := fs.String("agy", "agy", "agy executable")
			fs.Parse(os.Args[2:])
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			models, err := util.AgyModels(ctx, *bin)
			stop()
			if err != nil || len(models) == 0 {
				os.Exit(1)
			}
			return
		}
	}
	fmt.Fprintln(os.Stderr, "usage: ccmorph-driver-agy serve|verify-login|version")
	os.Exit(2)
}
