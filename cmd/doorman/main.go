package main

import (
	"fmt"
	"io"
	"os"
)

const (
	// ExitOK indicates clean completion.
	ExitOK = 0
	// ExitUsage indicates invalid CLI invocation or arguments. Exit 2 is avoided
	// so Go runtime panic exits cannot be confused with usage errors.
	ExitUsage = 20
)

var version = "0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return ExitUsage
	}

	switch args[0] {
	case "version", "--version", "-version":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "doorman: unexpected arguments after %s\n", args[0])
			printUsage(stderr)
			return ExitUsage
		}
		fmt.Fprintf(stdout, "doorman %s\n", version)
		return ExitOK
	case "help", "--help", "-h":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "doorman: unexpected arguments after %s\n", args[0])
			printUsage(stderr)
			return ExitUsage
		}
		printUsage(stdout)
		return ExitOK
	default:
		fmt.Fprintf(stderr, "doorman: unknown command %q\n", args[0])
		printUsage(stderr)
		return ExitUsage
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: doorman <command>")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  version   Print the doorman version")
	fmt.Fprintln(w, "  help      Show this usage message")
}
