package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/events"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/gitcache"
	"github.com/HMetcalfeW/doorman/internal/github"
	"github.com/HMetcalfeW/doorman/internal/launchd"
	"github.com/HMetcalfeW/doorman/internal/sweep"
)

const (
	// ExitOK indicates clean completion.
	ExitOK = eval.ExitOK
	// ExitIncompleteSnapshot indicates incomplete or unconfirmable snapshot evidence.
	ExitIncompleteSnapshot = eval.ExitIncompleteSnapshot
	// ExitPolicyError indicates usage, config, auth, or policy failure. Exit 2 is unused.
	ExitPolicyError = eval.ExitPolicyError
	// ExitTimeout indicates wait deadline expiration while pending.
	ExitTimeout = eval.ExitTimeout
	// ExitSIGINT indicates clean termination on SIGINT.
	ExitSIGINT = 130
	// ExitSIGTERM indicates clean termination on SIGTERM.
	ExitSIGTERM = 143
)

// Clock abstracts time and interruptible sleep for deterministic CLI tests.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FetcherOptions passes resolved home, support directory, budget store, and
// clock into FetcherFactory.
type FetcherOptions struct {
	HomeDir    string
	SupportDir string
	Budget     *budget.Store
	Now        func() time.Time
}

// Dependencies injects environment, subprocess, clock, signal, and transport seams.
type Dependencies struct {
	Version         string
	HomeDir         func() (string, error)
	AmbientEnv      func() map[string]string
	Clock           Clock
	RandFloat64     func() float64
	SignalCh        <-chan os.Signal
	FetcherFactory  func(opts FetcherOptions) (github.SnapshotFetcher, func(), error)
	GHRunnerFactory func(homeDir, supportDir string) (ghexec.Runner, string, func(), error)
	OriginResolver  func(ctx context.Context, workdir string) (host, owner, repo string, err error)
	SocketPinger    func(ctx context.Context, socketPath string) error
	ExternalSender  sweep.ExternalSender
	GHStats         func() ghexec.Stats
	LaunchdRunner   launchd.Runner
	ExecPath        func() (string, error)
	UID             func() int
	// EventSource and EventFetcherFactory turn event wake-ups on. Only
	// DefaultDependencies sets them, so no other caller starts a listener.
	EventSource         events.Source
	EventFetcherFactory func(opts FetcherOptions) (github.SnapshotFetcher, func(), error)
}

// DefaultDependencies returns production dependencies backed by os.UserHomeDir,
// real clocks, ghexec.Supervisor, hardened git remote resolution, and Unix sockets.
func DefaultDependencies(version string) Dependencies {
	return Dependencies{
		Version:     version,
		HomeDir:     os.UserHomeDir,
		AmbientEnv:  func() map[string]string { return ghexec.AmbientEnvMap(os.Environ()) },
		Clock:       realClock{},
		RandFloat64: rand.Float64,
		FetcherFactory: func(opts FetcherOptions) (github.SnapshotFetcher, func(), error) {
			return newGHFetcher(opts, ghexec.DefaultMaxActiveGH)
		},
		// One slot each, apart from the polls', so that a hung event child
		// cannot keep a poll from running.
		EventSource: ghexec.NewSupervisor(ghexec.Options{MaxActiveGH: 1}),
		EventFetcherFactory: func(opts FetcherOptions) (github.SnapshotFetcher, func(), error) {
			return newGHFetcher(opts, 1)
		},
		GHRunnerFactory: func(homeDir, supportDir string) (ghexec.Runner, string, func(), error) {
			ghBin, err := ghexec.ResolveGHBinary(os.Getenv("PATH"), os.Stat)
			if err != nil {
				return nil, "", nil, err
			}
			sup := ghexec.NewSupervisor(ghexec.Options{
				GHBinary:   ghBin,
				HomeDir:    homeDir,
				SupportDir: supportDir,
			})
			return sup, ghBin, sup.ShutdownForExit, nil
		},
		OriginResolver: func(ctx context.Context, workdir string) (string, string, string, error) {
			return github.ResolveOriginRepo(ctx, workdir, os.Stat, nil)
		},
		SocketPinger:   PingBellhopExternalSocket,
		ExternalSender: sweep.NewSocketSender(),
		LaunchdRunner:  launchd.ExecRunner{},
		ExecPath:       os.Executable,
		UID:            os.Getuid,
	}
}

// newGHFetcher returns a fetcher with its own supervisor and git cache.
func newGHFetcher(opts FetcherOptions, maxActiveGH int) (github.SnapshotFetcher, func(), error) {
	sup := ghexec.NewSupervisor(ghexec.Options{
		HomeDir:     opts.HomeDir,
		SupportDir:  opts.SupportDir,
		MaxActiveGH: maxActiveGH,
	})
	client := github.NewClient(github.ClientOptions{
		Runner: sup,
		Budget: opts.Budget,
		Cache:  gitcache.New(),
		Now:    opts.Now,
	})
	return client, sup.ShutdownForExit, nil
}

func (d Dependencies) withDefaults() Dependencies {
	def := DefaultDependencies(d.Version)
	if d.Version == "" {
		d.Version = "0.1.0-dev"
	}
	if d.HomeDir == nil {
		d.HomeDir = def.HomeDir
	}
	if d.AmbientEnv == nil {
		d.AmbientEnv = def.AmbientEnv
	}
	if d.Clock == nil {
		d.Clock = def.Clock
	}
	if d.RandFloat64 == nil {
		d.RandFloat64 = def.RandFloat64
	}
	if d.FetcherFactory == nil {
		d.FetcherFactory = def.FetcherFactory
	}
	if d.GHRunnerFactory == nil {
		d.GHRunnerFactory = def.GHRunnerFactory
	}
	if d.OriginResolver == nil {
		d.OriginResolver = def.OriginResolver
	}
	if d.SocketPinger == nil {
		d.SocketPinger = def.SocketPinger
	}
	if d.ExternalSender == nil {
		d.ExternalSender = def.ExternalSender
	}
	if d.LaunchdRunner == nil {
		d.LaunchdRunner = def.LaunchdRunner
	}
	if d.ExecPath == nil {
		d.ExecPath = def.ExecPath
	}
	if d.UID == nil {
		d.UID = def.UID
	}
	return d
}

// Run dispatches one doorman CLI invocation and returns the exact process exit code.
func Run(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	deps = deps.withDefaults()

	if len(args) == 0 {
		printUsage(stderr)
		return ExitPolicyError
	}

	switch args[0] {
	case "version", "--version", "-version":
		if len(args) > 1 && isHelpArg(args[1]) {
			printCommandHelp(stdout, "version", nil)
			return ExitOK
		}
		if len(args) > 1 {
			fmt.Fprintf(stderr, "doorman: unexpected arguments after %s\n", args[0])
			printUsage(stderr)
			return ExitPolicyError
		}
		fmt.Fprintf(stdout, "doorman %s\n", deps.Version)
		return ExitOK

	case "help", "--help", "-h":
		return runHelp(args[0], args[1:], stdout, stderr, deps)

	case "status":
		return runStatus(args[1:], stdout, stderr, deps)

	case "wait":
		return runWait(args[1:], stdout, stderr, deps)

	case "doctor":
		return runDoctor(args[1:], stdout, stderr, deps)

	case "track":
		return runTrack(args[1:], stdout, stderr, deps)

	case "sweep":
		return runSweep(args[1:], stdout, stderr, deps)

	default:
		fmt.Fprintf(stderr, "doorman: unknown command %q\n", args[0])
		printUsage(stderr)
		return ExitPolicyError
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: doorman <command> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  status    Evaluate a pull request once and emit a body-free verdict JSON")
	fmt.Fprintln(w, "  wait      Wait quietly for a pinned PR head to settle or hit a terminal state")
	fmt.Fprintln(w, "  track     Manage persistent tracked pull requests (add, remove, list)")
	fmt.Fprintln(w, "  sweep     Run, inspect, or manage the background PR sweep daemon (run, status, install, uninstall)")
	fmt.Fprintln(w, "  doctor    Verify gh binary, config, auth provenance, GraphQL, and Bellhop socket")
	fmt.Fprintln(w, "  version   Print the doorman version")
	fmt.Fprintln(w, "  help      Show this usage message")
}

func setupSignalContext(deps Dependencies) (context.Context, func(), func() int) {
	ctx, cancel := context.WithCancel(context.Background())
	var sigCh <-chan os.Signal
	var stopNotify func()

	if deps.SignalCh != nil {
		sigCh = deps.SignalCh
		stopNotify = func() {}
	} else {
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		sigCh = ch
		stopNotify = func() { signal.Stop(ch) }
	}

	codeCh := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		select {
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			code := ExitSIGINT
			if sig == syscall.SIGTERM {
				code = ExitSIGTERM
			}
			select {
			case codeCh <- code:
			default:
			}
			cancel()
		case <-done:
		}
	}()

	cleanup := func() {
		close(done)
		stopNotify()
		cancel()
	}
	sigExitCode := func() int {
		select {
		case code := <-codeCh:
			return code
		default:
			return 0
		}
	}
	return ctx, cleanup, sigExitCode
}

func validateHostFlag(host string) error {
	if host != config.DefaultHost {
		return fmt.Errorf("unsupported host %q (only %q is supported)", host, config.DefaultHost)
	}
	return nil
}

func validateBaseFlag(base string, allowed []string) error {
	if len(base) < 1 || len(base) > config.MaxBranchNameLength {
		return fmt.Errorf("invalid --base %q", base)
	}
	for i := 0; i < len(base); i++ {
		b := base[i]
		alnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !alnum && b != '.' && b != '_' && b != '/' && b != '-' {
			return fmt.Errorf("invalid --base %q", base)
		}
	}
	for _, a := range allowed {
		if a == base {
			return nil
		}
	}
	return fmt.Errorf("policy:unauthorized_base_branch: %q not in allowed_base_branches", base)
}

func parsePRFlag(raw string, required bool) (int, error) {
	if raw == "" {
		if required {
			return 0, fmt.Errorf("--pr is required and must be a positive base-10 integer")
		}
		return 0, nil
	}
	if raw[0] < '1' || raw[0] > '9' {
		return 0, fmt.Errorf("invalid --pr %q: must be a positive base-10 integer without leading zeros", raw)
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("invalid --pr %q: must be a positive base-10 integer", raw)
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > math.MaxInt32 {
		return 0, fmt.Errorf("invalid --pr %q: out of range", raw)
	}
	return v, nil
}

type timeoutClock interface {
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

func withClockTimeout(ctx context.Context, clk Clock, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithDeadline(ctx, time.Now().Add(-time.Second))
	}
	if _, isReal := clk.(realClock); isReal {
		return context.WithTimeout(ctx, d)
	}
	if tc, ok := clk.(timeoutClock); ok {
		return tc.WithTimeout(ctx, d)
	}
	return context.WithCancel(ctx)
}

func parseRepoIDFlag(raw string) (uint64, error) {
	if raw == "" {
		return 0, nil
	}
	if raw[0] < '1' || raw[0] > '9' {
		return 0, fmt.Errorf("invalid --repo-id %q: must be a positive decimal uint64", raw)
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("invalid --repo-id %q: must be a positive decimal uint64", raw)
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return 0, fmt.Errorf("invalid --repo-id %q: out of uint64 range", raw)
	}
	return v, nil
}

func isValidHeadSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

func parsePhaseFlag(raw string, required bool) (eval.Phase, error) {
	if raw == "" {
		if required {
			return "", fmt.Errorf("missing required --phase (review|merge)")
		}
		return eval.PhaseReview, nil
	}
	switch eval.Phase(raw) {
	case eval.PhaseReview:
		return eval.PhaseReview, nil
	case eval.PhaseMerge:
		return eval.PhaseMerge, nil
	default:
		return "", fmt.Errorf("invalid --phase %q (expected review or merge)", raw)
	}
}

func resolveRepoTarget(ctx context.Context, repoFlag, workdirFlag string, deps Dependencies) (owner, repo string, err error) {
	if repoFlag != "" && workdirFlag != "" {
		return "", "", fmt.Errorf("--repo and --workdir are mutually exclusive")
	}
	if repoFlag != "" {
		return github.ValidateRepoSlug(repoFlag)
	}
	host, owner, repo, err := deps.OriginResolver(ctx, workdirFlag)
	if err != nil {
		return "", "", err
	}
	if host != config.DefaultHost {
		return "", "", fmt.Errorf("unsupported origin host %q", host)
	}
	return owner, repo, nil
}

func isPolicyOrAuthError(err error) bool {
	return errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, github.ErrInvalidRepo) ||
		errors.Is(err, github.ErrGitNotFound) ||
		errors.Is(err, github.ErrRepoIDMismatch) ||
		errors.Is(err, github.ErrUnauthorizedBaseBranch) ||
		errors.Is(err, github.ErrHeadModifiedConfig) ||
		errors.Is(err, github.ErrUnsupportedPolicyMode) ||
		errors.Is(err, github.ErrInvalidRepoConfig) ||
		errors.Is(err, budget.ErrAuthOrNotFound) ||
		errors.Is(err, ghexec.ErrInvalidEnv) ||
		errors.Is(err, ghexec.ErrGHNotFound) ||
		errors.Is(err, ghexec.ErrInsecureSupportDir)
}

func isPermanentIncompleteError(err error) (string, bool) {
	if errors.Is(err, github.ErrPolicyBlobOIDMismatch) {
		return "policy_blob_oid_mismatch", true
	}
	var inc *github.IncompleteError
	if errors.As(err, &inc) && inc.Permanent {
		return inc.Reason, true
	}
	if errors.Is(err, github.ErrPermanentIncomplete) {
		return "incomplete_snapshot", true
	}
	return "", false
}

func transientReason(err error) string {
	var rl *github.RateLimitedError
	if errors.As(err, &rl) {
		return "rate_limit_cooldown"
	}
	var inc *github.IncompleteError
	if errors.As(err, &inc) && inc.Reason != "" {
		return inc.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "gh_timeout"
	}
	return "transport_error"
}

func buildIncompleteVerdict(
	phase eval.Phase,
	headSource eval.HeadSource,
	pointInTime bool,
	host string,
	repoID uint64,
	repoSlug string,
	pr int,
	expectedBase string,
	expectedHead string,
	policy config.EffectivePolicy,
	reason string,
	observedAtUnix int64,
	waitedSeconds int64,
) eval.Verdict {
	snap := eval.PRSnapshot{
		Complete:            false,
		IncompletePermanent: true,
		IncompleteReasons:   []string{reason},
		Host:                host,
		RepoID:              repoID,
		Repo:                repoSlug,
		PRNumber:            pr,
		BaseRefName:         expectedBase,
		HeadRefOID:          expectedHead,
	}
	in := eval.EvalInput{
		Phase:        phase,
		ExpectedBase: expectedBase,
		ExpectedHead: expectedHead,
		HeadSource:   headSource,
		PointInTime:  pointInTime,
		Policy:       policy,
		Snapshot:     snap,
	}
	stageA := eval.StageAResult{
		Phase:                   phase,
		ExpectedBase:            expectedBase,
		ExpectedHead:            expectedHead,
		PolicyDigest:            policy.PolicyDigest,
		Outcome:                 eval.OutcomeIncompleteSnapshot,
		SemanticState:           eval.SemanticIncompleteSnapshot,
		CanonicalReasonKey:      string(eval.SemanticIncompleteSnapshot),
		BlockedBy:               []string{"incomplete_snapshot:" + reason},
		IncompletePermanent:     true,
		IncompleteReasons:       []string{reason},
		RequiredInventorySource: "incomplete",
		Checks: eval.CheckSummary{
			Complete:        false,
			MissingRequired: []string{},
			Failures:        []eval.CheckFailure{},
		},
		Reviewers: []eval.ReviewerResult{},
		UnresolvedThreads: eval.ThreadSummary{
			Items: []eval.ThreadItem{},
		},
	}
	sb := eval.StageBResult{
		Outcome:            stageA.Outcome,
		SemanticState:      stageA.SemanticState,
		CanonicalReasonKey: stageA.CanonicalReasonKey,
		BlockedBy:          stageA.BlockedBy,
		GraceSettled:       false,
		StageA:             stageA,
	}
	return eval.BuildVerdict(in, sb, observedAtUnix, waitedSeconds)
}

func writeVerdictJSON(w io.Writer, v eval.Verdict) error {
	raw, err := eval.MarshalVerdict(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

func fallbackEffectivePolicy(userCfg config.UserConfig, userSHA, host string) config.EffectivePolicy {
	eff, err := config.MergeEffective(userCfg, userSHA, host, strings.Repeat("0", 40), nil)
	if err != nil {
		return config.EffectivePolicy{
			Host:             host,
			UserConfigSHA256: userSHA,
			ActiveOverrides:  []string{},
		}
	}
	return eff
}

func updateCommentHighWater(
	hw map[string]eval.CommentHighWater,
	expectedHead string,
	policy config.HostPolicy,
	snap eval.PRSnapshot,
) {
	for _, r := range policy.Reviewers {
		if r.Mode != config.ReviewerModeCommentScore {
			continue
		}
		cur := hw[r.Name]
		if cur.ExpectedHead != expectedHead {
			cur = eval.CommentHighWater{ExpectedHead: expectedHead}
		}
		for _, c := range snap.IssueComments {
			if c.Author == nil || c.Author.TypeName != string(r.ActorType) || c.Author.DatabaseID != r.DatabaseID {
				continue
			}
			if c.FullDatabaseID > cur.MaxSeenFullDatabaseID {
				cur.MaxSeenFullDatabaseID = c.FullDatabaseID
			}
			if c.CreatedAtUnix > cur.MaxSeenCommentCreatedAtUnix {
				cur.MaxSeenCommentCreatedAtUnix = c.CreatedAtUnix
			}
		}
		if cur.MaxSeenFullDatabaseID > 0 {
			hw[r.Name] = cur
		}
	}
}
