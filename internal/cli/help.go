package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type commandHelp struct {
	args    string
	summary string
}

const noReviewersNote = `With no reviewers configured (in config.json or the base branch's
.doorman.json), a pass checks no reviewer or score.`

// commandHelps is keyed by the argument path that selects each command, which
// is also the name of that command's FlagSet.
var commandHelps = map[string]commandHelp{
	"status": {"[flags]", "Evaluate a pull request once and print a body-free verdict JSON.\n" + noReviewersNote},
	"wait":   {"[flags]", "Wait for a pinned pull request head to settle or reach a terminal state.\n" + noReviewersNote},
	"doctor": {"[flags]", "Verify the gh binary, config, auth provenance, GraphQL and Bellhop socket."},
	"track": {"<add|remove|list> [flags]", `Manage persistent tracked pull requests.

Subcommands:
  add     Register or update a watch on a pinned pull request head
  remove  Remove a watch
  list    Show watches, recent terminals and the sweep heartbeat

Run "doorman track <subcommand> --help" for its flags.`},
	"track add": {"[flags]", "Register or update a watch on a pinned pull request head.\n" +
		"Always uses ~/.config/doorman/config.json."},
	"track remove": {"[flags]", "Remove a watch. Give --watch-uid, or --pr with exactly one of --repo or --repo-id."},
	"track list":   {"[flags]", "Show watches, recent terminals and the sweep heartbeat."},
	"sweep": {"<run|status|install|uninstall> [flags]", `Run, inspect or manage the background pull request sweep.

Subcommands:
  run        Run the sweep in the foreground
  status     Report whether the sweep is running and healthy
  install    Install and load the macOS LaunchAgent
  uninstall  Unload and remove the macOS LaunchAgent

Run "doorman sweep <subcommand> --help" for its flags.`},
	"sweep run": {"[flags]", "Poll tracked pull requests and send their state to Bellhop.\n" +
		"Always uses ~/.config/doorman/config.json."},
	"sweep status": {"[flags]", "Report whether the sweep is running and healthy."},
	"sweep install": {"[flags]", "Install and load the macOS LaunchAgent that runs the sweep.\n" +
		"Validates ~/.config/doorman/config.json first."},
	"sweep uninstall": {"[flags]", "Unload and remove the macOS LaunchAgent."},
	"version":         {"", "Print the doorman version."},
	"help": {"[<command> [<subcommand>]]",
		"Show usage. With a command, show its flags and their defaults."},
}

func isHelpArg(arg string) bool {
	switch arg {
	case "-h", "-help", "--help":
		return true
	}
	return false
}

// runHelp serves "doorman help" and its --help and -h aliases.
func runHelp(invoked string, args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) == 0 {
		printUsage(stdout)
		fmt.Fprintln(stdout, "\nRun \"doorman help <command> [<subcommand>]\" for a command's flags.")
		return ExitOK
	}
	if isHelpArg(args[0]) {
		printCommandHelp(stdout, "help", nil)
		return ExitOK
	}
	if _, known := commandHelps[strings.Join(args, " ")]; known && invoked == "help" {
		return Run(append(append([]string(nil), args...), "--help"), stdout, stderr, deps)
	}
	fmt.Fprintf(stderr, "doorman: unexpected arguments after %s\n", invoked)
	printUsage(stderr)
	return ExitPolicyError
}

// parseFlags parses a command's flags. When done is true the caller must return
// code without doing any further work.
func parseFlags(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) (code int, done bool) {
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		printCommandHelp(stdout, fs.Name(), fs)
		return ExitOK, true
	case err != nil:
		fmt.Fprintf(stderr, "doorman %s: %v\n", fs.Name(), err)
		return ExitPolicyError, true
	}
	return ExitOK, false
}

// printCommandHelp writes the usage of the named command. fs is nil for a
// command that has no flags to list.
func printCommandHelp(w io.Writer, name string, fs *flag.FlagSet) {
	h := commandHelps[name]
	synopsis := strings.TrimSpace("doorman " + name + " " + h.args)
	fmt.Fprintf(w, "Usage: %s\n\n%s\n", synopsis, h.summary)
	if fs == nil {
		return
	}
	fmt.Fprintln(w, "\nFlags:")
	fs.VisitAll(func(f *flag.Flag) {
		typeName, usage := flag.UnquoteUsage(f)
		def := f.DefValue
		if typeName != "" {
			def = strconv.Quote(def)
		}
		fmt.Fprintf(w, "  %s\n        %s (default %s)\n",
			strings.TrimSpace("--"+f.Name+" "+typeName), usage, def)
	})
}
