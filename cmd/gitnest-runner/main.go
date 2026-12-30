// Command gitnest-runner executes one leased Actions job in isolation.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/runner"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	switch {
	case len(os.Args) == 2 && os.Args[1] == "--check":
		if err := actions.CheckIsolation(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case len(os.Args) == 1:
		workspace, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, "could not open Actions job workspace")
			os.Exit(1)
		}
		if err := runner.Serve(ctx, workspace, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "could not serve Actions runner assignment")
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: gitnest-runner [--check]")
		os.Exit(2)
	}
}
