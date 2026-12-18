package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/launchd"
	"github.com/HMetcalfeW/doorman/internal/registry"
	"github.com/HMetcalfeW/doorman/internal/rotlog"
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

// SweepInstallReceipt is the structured JSON receipt of `doorman sweep install --json`.
type SweepInstallReceipt struct {
	Schema          string `json:"schema"`
	Label           string `json:"label"`
	BinaryPath      string `json:"binary_path"`
	PlistPath       string `json:"plist_path"`
	LogPath         string `json:"log_path"`
	StderrLogPath   string `json:"stderr_log_path"`
	IntervalSeconds int    `json:"interval_seconds"`
	Installed       bool   `json:"installed"`
}

// SweepUninstallReceipt is the structured JSON receipt of `doorman sweep uninstall --json`.
type SweepUninstallReceipt struct {
	Schema       string `json:"schema"`
	Label        string `json:"label"`
	PlistPath    string `json:"plist_path"`
	Unloaded     bool   `json:"unloaded"`
	RemovedPlist bool   `json:"removed_plist"`
	Uninstalled  bool   `json:"uninstalled"`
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
	case "install":
		return runSweepInstall(args[1:], stdout, stderr, deps)
	case "uninstall":
		return runSweepUninstall(args[1:], stdout, stderr, deps)
	default:
		fmt.Fprintf(stderr, "doorman sweep: unknown subcommand %q\n", args[0])
		printSweepUsage(stderr)
		return ExitPolicyError
	}
}

func printSweepUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: doorman sweep <run|status|install|uninstall> [flags]")
}

func runSweepRun(args []string, _, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("sweep run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	intervalFlag := fs.String("interval", sweep.DefaultInterval.String(), "Polling interval (e.g. 60s)")
	idleExitFlag := fs.Bool("idle-exit", false, "Exit 0 once zero active watches and all recent terminals are notified")
	onceFlag := fs.Bool("once", false, "Execute one sweep tick and exit")
	logFileFlag := fs.String("log-file", "", "Optional rotating log file path")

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
	if *logFileFlag != "" && !isSafeAbsPath(*logFileFlag) {
		fmt.Fprintf(stderr, "doorman sweep run: invalid --log-file %q (must be a control-free absolute path)\n", externalwire.Filter(*logFileFlag))
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: resolve home directory: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}
	// Validate the single canonical user config before acquiring the daemon lock.
	if _, _, err := config.LoadUserConfig(homeDir, ""); err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}

	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}

	sweepLock, err := regStore.TryAcquireSweepLock()
	if err != nil {
		if errors.Is(err, registry.ErrSweepLockHeld) {
			fmt.Fprintln(stderr, "doorman sweep run: another sweep daemon already holds sweep.lock")
			return ExitPolicyError
		}
		fmt.Fprintf(stderr, "doorman sweep run: acquire sweep.lock: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}
	defer sweepLock.Release()

	var logger *rotlog.Writer
	if *logFileFlag != "" {
		logger, err = rotlog.New(*logFileFlag, rotlog.DefaultMaxBytes, rotlog.DefaultMaxBackups)
		if err != nil {
			fmt.Fprintf(stderr, "doorman sweep run: open log file: %s\n", externalwire.Filter(err.Error()))
			return ExitPolicyError
		}
		defer logger.Close()
	}

	budgetStore, err := budget.NewStore(regStore.SupportDir(), config.DefaultHost)
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}

	fetcher, closeFetcher, err := deps.FetcherFactory(FetcherOptions{
		HomeDir:    homeDir,
		SupportDir: regStore.SupportDir(),
		Budget:     budgetStore,
		Now:        deps.Clock.Now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep run: %s\n", externalwire.Filter(err.Error()))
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

	runOpts := sweep.RunOptions{
		Interval: interval,
		Once:     *onceFlag,
		IdleExit: *idleExitFlag,
	}

	var runErr error
	if logger == nil {
		runErr = eng.Run(ctx, runOpts)
	} else {
		_ = logger.WriteLine(deps.Clock.Now(), "INFO",
			fmt.Sprintf("sweep started interval=%s once=%v idle_exit=%v", interval, *onceFlag, *idleExitFlag))
		runErr = runSweepLoopLogged(ctx, eng, deps.Clock, logger, runOpts)
	}

	if code := sigExitCode(); code != 0 {
		if logger != nil {
			_ = logger.WriteLine(deps.Clock.Now(), "INFO", fmt.Sprintf("sweep stopped on signal exit=%d", code))
		}
		return code
	}
	if runErr != nil {
		if logger != nil {
			_ = logger.WriteLine(deps.Clock.Now(), "ERROR", fmt.Sprintf("sweep exited with error: %v", runErr))
		}
		fmt.Fprintf(stderr, "doorman sweep run: %s\n", externalwire.Filter(runErr.Error()))
		return ExitPolicyError
	}
	if logger != nil {
		_ = logger.WriteLine(deps.Clock.Now(), "INFO", "sweep stopped cleanly")
	}
	return ExitOK
}

func runSweepLoopLogged(
	ctx context.Context,
	eng *sweep.Engine,
	clk Clock,
	logger *rotlog.Writer,
	opts sweep.RunOptions,
) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := eng.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return err
			}
			_ = logger.WriteLine(clk.Now(), "ERROR", fmt.Sprintf("tick error: %v", err))
			if opts.Once {
				return err
			}
		} else {
			_ = logger.WriteLine(clk.Now(), "INFO", fmt.Sprintf(
				"tick status=%s polled=%d active=%d pushed=%v rate_limited=%v overdue=%d idle=%v",
				res.Heartbeat.Status,
				res.PolledWatches,
				res.Heartbeat.ActiveWatches,
				res.SnapshotPushed,
				res.RateLimited,
				len(res.Heartbeat.OverdueWatches),
				res.Idle,
			))
			if res.BellhopError != "" {
				_ = logger.WriteLine(clk.Now(), "WARN", fmt.Sprintf("bellhop delivery error: %s", res.BellhopError))
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if opts.Once {
				return nil
			}
			if opts.IdleExit && res.Idle {
				return nil
			}
		}
		if err := clk.Sleep(ctx, opts.Interval); err != nil {
			return err
		}
	}
}

func runSweepInstall(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("sweep install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	intervalFlag := fs.String("interval", "60s", "LaunchAgent polling interval (30s..3600s)")
	binFlag := fs.String("bin", "", "Absolute path to doorman binary (defaults to current executable)")
	jsonFlag := fs.Bool("json", false, "Emit JSON receipt")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "doorman sweep install: %v\n", err)
		return ExitPolicyError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman sweep install: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	interval, err := time.ParseDuration(*intervalFlag)
	if err != nil || interval < launchd.MinInterval || interval > launchd.MaxInterval {
		fmt.Fprintf(stderr, "doorman sweep install: invalid --interval %q (expected duration between %s and %s)\n",
			externalwire.Filter(*intervalFlag), launchd.MinInterval, launchd.MaxInterval)
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep install: resolve home directory: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}
	// Validate the single canonical user config before installing the LaunchAgent.
	if _, _, err := config.LoadUserConfig(homeDir, ""); err != nil {
		fmt.Fprintf(stderr, "doorman sweep install: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}
	binPath := *binFlag
	if binPath == "" {
		binPath, err = deps.ExecPath()
		if err != nil {
			fmt.Fprintf(stderr, "doorman sweep install: resolve binary path: %v\n", err)
			return ExitPolicyError
		}
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()
	if code := sigExitCode(); code != 0 {
		return code
	}

	runner := deps.LaunchdRunner
	if er, ok := runner.(launchd.ExecRunner); ok && er.HomeDir == "" {
		er.HomeDir = homeDir
		runner = er
	}

	res, err := launchd.Install(ctx, launchd.InstallOptions{
		HomeDir:    homeDir,
		BinaryPath: binPath,
		Interval:   interval,
		UID:        deps.UID(),
		Runner:     runner,
	})
	if code := sigExitCode(); code != 0 {
		return code
	}
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep install: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}

	if *jsonFlag {
		receipt := SweepInstallReceipt{
			Schema:          "doorman.sweep.install.v1",
			Label:           res.Label,
			BinaryPath:      res.BinaryPath,
			PlistPath:       res.PlistPath,
			LogPath:         res.LogPath,
			StderrLogPath:   res.StderrLogPath,
			IntervalSeconds: res.IntervalSeconds,
			Installed:       res.Installed,
		}
		if err := writeJSONLine(stdout, receipt); err != nil {
			fmt.Fprintf(stderr, "doorman sweep install: write output: %v\n", err)
			return ExitPolicyError
		}
		return ExitOK
	}

	fmt.Fprintf(stdout, "sweep installed: label=%s interval=%ds plist=%s log=%s\n",
		externalwire.Filter(res.Label),
		res.IntervalSeconds,
		externalwire.Filter(res.PlistPath),
		externalwire.Filter(res.LogPath))
	return ExitOK
}

func runSweepUninstall(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("sweep uninstall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	jsonFlag := fs.Bool("json", false, "Emit JSON receipt")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "doorman sweep uninstall: %v\n", err)
		return ExitPolicyError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman sweep uninstall: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep uninstall: resolve home directory: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()
	if code := sigExitCode(); code != 0 {
		return code
	}

	runner := deps.LaunchdRunner
	if er, ok := runner.(launchd.ExecRunner); ok && er.HomeDir == "" {
		er.HomeDir = homeDir
		runner = er
	}

	res, err := launchd.Uninstall(ctx, launchd.UninstallOptions{
		HomeDir: homeDir,
		UID:     deps.UID(),
		Runner:  runner,
	})
	if code := sigExitCode(); code != 0 {
		return code
	}
	if err != nil {
		fmt.Fprintf(stderr, "doorman sweep uninstall: %s\n", externalwire.Filter(err.Error()))
		return ExitPolicyError
	}

	if *jsonFlag {
		receipt := SweepUninstallReceipt{
			Schema:       "doorman.sweep.uninstall.v1",
			Label:        res.Label,
			PlistPath:    res.PlistPath,
			Unloaded:     res.Unloaded,
			RemovedPlist: res.RemovedPlist,
			Uninstalled:  res.Uninstalled,
		}
		if err := writeJSONLine(stdout, receipt); err != nil {
			fmt.Fprintf(stderr, "doorman sweep uninstall: write output: %v\n", err)
			return ExitPolicyError
		}
		return ExitOK
	}

	fmt.Fprintf(stdout, "sweep uninstalled: label=%s unloaded=%v removed_plist=%v plist=%s\n",
		externalwire.Filter(res.Label),
		res.Unloaded,
		res.RemovedPlist,
		externalwire.Filter(res.PlistPath))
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

func isSafeAbsPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7F {
			return false
		}
	}
	return true
}
