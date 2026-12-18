package main

import (
	"io"
	"os"

	"github.com/HMetcalfeW/doorman/internal/cli"
)

const (
	// ExitOK indicates clean completion.
	ExitOK = cli.ExitOK
	// ExitUsage indicates invalid CLI invocation or arguments. Exit 2 is avoided
	// so Go runtime panic exits cannot be confused with usage errors.
	ExitUsage = cli.ExitPolicyError
)

var version = "0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return cli.Run(args, stdout, stderr, cli.DefaultDependencies(version))
}
