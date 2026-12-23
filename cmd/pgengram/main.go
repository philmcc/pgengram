// Command pgengram is the single executable: owner administration, device
// binding, the stdio MCP server and a small memory CLI.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/philmcc/pgengram/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	exitCode := cli.Run(ctx, os.Args[1:], cli.Environment{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
	stop()
	os.Exit(exitCode)
}
