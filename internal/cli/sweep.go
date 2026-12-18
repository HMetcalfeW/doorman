package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/registry"
	"github.com/HMetcalfeW/doorman/internal/sweep"
)

const (
	minSweepInterval = 1 * time.Second
	maxSweepInterval = 24 * time.Hour
)

// SweepStatusReport is the structured JSON output of `doorman sweep status --json`.
type SweepStatusReport struct {
	Schema           string   `json:"schema"`
	Running          bool     `json:"running"`
	HeartbeatPresent bool     `json:"heartbeat_present"`
	Status           string   `json:"status"`
	PID              int      `json:"pid,omitempty"`
	UpdatedAtUnix    int64    `json:"updated_at_unix,omitempty"`
	ActiveWatches    int      `json:"active_watches"`
	StuckGHPIDs      []int    `json:"stuck_gh_pids"`
	OverdueWatches   []string `json:"overdue_watches"`
	LastBellhopError string   `json:"last_bellhop_error,omitempty"`
}

func runSweep(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) == 0 {
		printSweepUsage(stderr)
		return ExitPolicyError
	}
	switch args[0] {
	case "run":
		return runSweepRun(args[1:], stdout, stderr, deps)
	case "status":
		return runSweepStatus(args[1:], stdout, stderr, deps)
	default:
		fmt.Fprintf(stderr, "doorman sweep: unknown subcommand %q\n", args[0])
		printSweepUsage(stderr)
		return ExitPolicyError
	}
}

func printSweepUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: doorman sweep <run|status> [flags]")
}

func runSweepRun(args []string, _, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("sweep run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	intervalFlag := fs.String("interval", sweep.DefaultInterval.String(), "Polling interval (e.g. 60s)")
	idleExitFlag := fs.Bool("idle-exit", false, "Exit 0 once zero active watches and all recent terminals are notified")
	onceFlag := fs.Bool("once", false, "Execute one sweep tick and exit")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", err)
		return ExitPolicyError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman sweep run: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	interval, err := time.ParseDuration(*intervalFlag)
	if err != nil || interval < minSweepInterval || interval > maxSweepInterval {
		fmt.Fprintf(stderr, "doorman sweep run: invalid --interval %q (expected duration between %s and %s)\n",
			*intervalFlag, minSweepInterval, maxSweepInterval)
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	// Validate the single canonical user config before acquiring the daemon lock.
	if _, _, err := config.LoadUserConfig(homeDir, ""); err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", err)
		return ExitPolicyError
	}

	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", err)
		return ExitPolicyError
	}

	sweepLock, err := regStore.TryAcquireSweepLock()
	if err != nil {
		if errors.Is(err, registry.ErrSweepLockHeld) {
			fmt.Fprintln(stderr, "doorman sweep run: another sweep daemon already holds sweep.lock")
			return ExitPolicyError
		}
		fmt.Fprintf(stderr, "doorman sweep run: acquire sweep.lock: %v\n", err)
		return ExitPolicyError
	}
	defer sweepLock.Release()

	budgetStore, err := budget.NewStore(regStore.SupportDir(), config.DefaultHost)
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", err)
		return ExitPolicyError
	}

	fetcher, closeFetcher, err := deps.FetcherFactory(FetcherOptions{
		HomeDir:    homeDir,
		SupportDir: regStore.SupportDir(),
		Budget:     budgetStore,
		Now:        deps.Clock.Now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", err)
		return ExitPolicyError
	}
	if closeFetcher != nil {
		defer closeFetcher()
	}

	ghStatsFn := deps.GHStats
	if ghStatsFn == nil {
		if sp, ok := fetcher.(interface{ RunnerStats() ghexec.Stats }); ok {
			ghStatsFn = sp.RunnerStats
		}
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	eng := sweep.NewEngine(sweep.EngineOptions{
		HomeDir:  homeDir,
		Store:    regStore,
		Budget:   budgetStore,
		Fetcher:  fetcher,
		Sender:   deps.ExternalSender,
		Clock:    deps.Clock,
		Interval: interval,
		GHStats:  ghStatsFn,
	})

	runErr := eng.Run(ctx, sweep.RunOptions{
		Interval: interval,
		Once:     *onceFlag,
		IdleExit: *idleExitFlag,
	})
	if code := sigExitCode(); code != 0 {
		return code
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %v\n", runErr)
		return ExitPolicyError
	}
	return ExitOK
}

func runSweepStatus(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("sweep status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	jsonFlag := fs.Bool("json", false, "Emit JSON report")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: %v\n", err)
		return ExitPolicyError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman sweep status: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: %v\n", err)
		return ExitPolicyError
	}

	running, err := regStore.IsSweepLockHeld()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: probe sweep.lock: %v\n", err)
		return ExitPolicyError
	}
	reg, err := regStore.Load()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: %v\n", err)
		return ExitPolicyError
	}
	hb, hbExists, err := regStore.ReadHeartbeat()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep status: %v\n", err)
		return ExitPolicyError
	}

	report := SweepStatusReport{
		Schema:           "doorman.sweep.status.v1",
		Running:          running,
		HeartbeatPresent: hbExists,
		Status:           "stopped",
		ActiveWatches:    len(reg.Watches),
		StuckGHPIDs:      []int{},
		OverdueWatches:   []string{},
	}
	if running {
		report.Status = "running"
	}
	if hbExists && hb != nil {
		if running {
			report.Status = hb.Status
		}
		report.PID = hb.PID
		report.UpdatedAtUnix = hb.UpdatedAtUnix
		report.StuckGHPIDs = append([]int{}, hb.StuckGHPIDs...)
		report.OverdueWatches = append([]string{}, hb.OverdueWatches...)
		report.LastBellhopError = hb.LastBellhopError
	}

	if *jsonFlag {
		if err := writeJSONLine(stdout, report); err != nil {
			fmt.Fprintf(stderr, "doorman sweep status: write output: %v\n", err)
			return ExitPolicyError
		}
		return ExitOK
	}

	fmt.Fprintf(stdout, "sweep: running=%v status=%s active_watches=%d stuck_gh_pids=%s overdue_watches=%d",
		report.Running, externalwire.Filter(report.Status), report.ActiveWatches, formatIntList(report.StuckGHPIDs), len(report.OverdueWatches))
	if report.LastBellhopError != "" {
		fmt.Fprintf(stdout, " last_bellhop_error=%q", externalwire.Filter(report.LastBellhopError))
	}
	if len(report.OverdueWatches) > 0 {
		cleanOverdue := make([]string, len(report.OverdueWatches))
		for i, wid := range report.OverdueWatches {
			cleanOverdue[i] = externalwire.Filter(wid)
		}
		fmt.Fprintf(stdout, " overdue=[%s]", strings.Join(cleanOverdue, ","))
	}
	fmt.Fprintln(stdout)
	return ExitOK
}
