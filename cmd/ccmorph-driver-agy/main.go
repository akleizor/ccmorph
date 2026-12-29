// Command ccmorph-driver-agy bridges the local Messages API to the Antigravity CLI.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/akleizor/ccmorph/agyadapter"
	"github.com/akleizor/ccmorph/util/agymodel"
	"github.com/akleizor/ccmorph/util/bridge"
)

// make shim and make dist inject the release from cli/version.go without linking cli.
var version = bridge.DevelopmentVersion

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			return agyadapter.Serve(args[1:], version)
		case "version", "--version":
			fmt.Fprintln(stdout, version)
			return 0
		case "verify-login":
			fs := flag.NewFlagSet("verify-login", flag.ContinueOnError)
			fs.SetOutput(stderr)
			bin := fs.String("agy", "agy", "agy executable")
			if err := fs.Parse(args[1:]); err != nil {
				return 2
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
			models, err := agymodel.AgyModels(ctx, *bin)
			stop()
			if err != nil || len(models) == 0 {
				return 1
			}
			return 0
		}
	}
	fmt.Fprintln(stderr, "usage: ccmorph-driver-agy serve|verify-login|version")
	return 2
}
