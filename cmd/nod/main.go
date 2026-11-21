package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/azinke/nodra/internal/cli"
	"github.com/azinke/nodra/pkg/backend/oci"
)

func main() {
	if handled, code := oci.HandleServiceProbe(os.Args[1:]); handled {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx, os.Args[1:], cli.Options{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
	stop()
	os.Exit(code)
}
