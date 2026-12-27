package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

const defaultWaitTimeout = 8 * time.Minute

func runWait(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	hostFlag := fs.String("host", config.DefaultHost, "GitHub host; only github.com is supported")
	repoFlag := fs.String("repo", "", "Repository as OWNER/REPO; mutually exclusive with --workdir")
	workdirFlag := fs.String("workdir", "", "Git checkout whose origin names the repository when --repo is omitted; empty means the current directory")
	repoIDFlag := fs.String("repo-id", "", "Expected 64-bit repository fullDatabaseId; a mismatch is an error")
	prFlag := fs.String("pr", "", "Pull request number (required)")
	headFlag := fs.String("head", "", "Pinned head commit SHA, 40 lowercase hex (required)")
	baseFlag := fs.String("base", "main", "Expected base branch; must be listed in allowed_base_branches")
	phaseFlag := fs.String("phase", "", "Evaluation phase, review or merge (required)")
	timeoutFlag := fs.String("timeout", defaultWaitTimeout.String(), "Maximum time to wait, as a positive duration such as 8m or 90s")
	configFlag := fs.String("config", "", "Absolute path to a config file inside ~/.config/doorman/; empty loads config.json there")
	exitHumanGateFlag := fs.Bool("exit-on-human-gate", false, "Exit 18 when a merge-phase human gate blocks, instead of waiting")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman wait: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	if err := validateHostFlag(*hostFlag); err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	expectedRepoID, err := parseRepoIDFlag(*repoIDFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	prNum, err := parsePRFlag(*prFlag, true)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	if !isValidHeadSHA(*headFlag) {
		fmt.Fprintf(stderr, "doorman wait: --head is required and must be 40 lowercase hex chars\n")
		return ExitPolicyError
	}
	phase, err := parsePhaseFlag(*phaseFlag, true)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	timeoutDur, err := time.ParseDuration(*timeoutFlag)
	if err != nil || timeoutDur <= 0 {
		fmt.Fprintf(stderr, "doorman wait: invalid --timeout %q (must be a positive duration)\n", *timeoutFlag)
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	userCfg, userSHA, err := config.LoadUserConfig(homeDir, *configFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	hostPolicy, ok := userCfg.Hosts[*hostFlag]
	if !ok {
		fmt.Fprintf(stderr, "doorman wait: missing host policy for %q\n", *hostFlag)
		return ExitPolicyError
	}
	if err := validateBaseFlag(*baseFlag, hostPolicy.AllowedBaseBranches); err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	owner, repo, err := resolveRepoTarget(ctx, *repoFlag, *workdirFlag, deps)
	if err != nil {
		if code := sigExitCode(); code != 0 {
			return code
		}
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	repoSlug := owner + "/" + repo

	supportDir, err := ghexec.EnsureSupportDir(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	budgetStore, err := budget.NewStore(supportDir, *hostFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}

	fetcherOpts := FetcherOptions{
		HomeDir:    homeDir,
		SupportDir: supportDir,
		Budget:     budgetStore,
		Now:        deps.Clock.Now,
	}
	fetcher, closeFetcher, err := deps.FetcherFactory(fetcherOpts)
	if err != nil {
		fmt.Fprintf(stderr, "doorman wait: %v\n", err)
		return ExitPolicyError
	}
	if closeFetcher != nil {
		defer closeFetcher()
	}

	startTime := deps.Clock.Now().UTC()
	deadline := startTime.Add(timeoutDur)
	fallbackPolicy := fallbackEffectivePolicy(userCfg, userSHA, *hostFlag)

	var stageBState eval.StageBState
	commentHW := make(map[string]eval.CommentHighWater)
	consecutiveErrors := int64(0)
	unchangedPolls := int64(0)
	lastFingerprint := ""

	var hasLastPending bool
	var lastEvalIn eval.EvalInput
	var lastStageB eval.StageBResult
	lastPendingReason := "timeout"

	request := github.FetchRequest{
		Host:                *hostFlag,
		Owner:               owner,
		Repo:                repo,
		PR:                  prNum,
		ExpectedRepoID:      expectedRepoID,
		ExpectedBase:        *baseFlag,
		ExpectedHead:        *headFlag,
		Phase:               phase,
		HeadSource:          eval.HeadSourcePinnedFlag,
		PointInTime:         false,
		ExitOnHumanGate:     *exitHumanGateFlag,
		HeadFirstSeenAtUnix: startTime.Unix(),
		UserConfig:          userCfg,
		UserConfigSHA256:    userSHA,
		CommentHighWater:    commentHW,
	}
	wake := newWaitEvents(deps, fetcherOpts, request, startTime, stdout, stderr)
	defer wake.stop()

	emitTimeout := func(reasonOverride string) int {
		now := deps.Clock.Now().UTC()
		waited := int64(now.Sub(startTime) / time.Second)
		if waited < 0 {
			waited = 0
		}
		if hasLastPending {
			sb := lastStageB
			sb.Outcome = eval.OutcomePending
			if reasonOverride != "" && len(sb.BlockedBy) == 0 {
				sb.BlockedBy = []string{reasonOverride}
			}
			v := eval.BuildVerdict(lastEvalIn, sb, now.Unix(), waited)
			_ = writeVerdictJSON(stdout, v)
			return ExitTimeout
		}
		reason := reasonOverride
		if reason == "" {
			reason = lastPendingReason
		}
		v := buildTimeoutPendingVerdict(
			phase, *hostFlag, expectedRepoID, repoSlug, prNum,
			*baseFlag, *headFlag, fallbackPolicy, reason, now.Unix(), waited,
		)
		_ = writeVerdictJSON(stdout, v)
		return ExitTimeout
	}

	for {
		if code := sigExitCode(); code != 0 {
			return code
		}
		now := deps.Clock.Now().UTC()
		if !now.Before(deadline) {
			return emitTimeout("")
		}

		// Read-only cooldown pre-check before touching GitHub.
		nextAllowed, active, err := budgetStore.CheckCooldown(now.Unix())
		if err != nil {
			fmt.Fprintf(stderr, "doorman wait: %v\n", err)
			return ExitPolicyError
		}
		if active {
			stageBState.Reset()
			lastPendingReason = "rate_limit_cooldown"
			remaining := deadline.Sub(now)
			waitDur, hitsDeadline := boundedDurationUntil(now, nextAllowed, remaining)
			if !hitsDeadline && waitDur <= 0 {
				waitDur = time.Second
				if waitDur >= remaining {
					waitDur = remaining
					hitsDeadline = true
				}
			}
			if hitsDeadline {
				if sleepErr := deps.Clock.Sleep(ctx, remaining); sleepErr != nil {
					if code := sigExitCode(); code != 0 {
						return code
					}
				}
				return emitTimeout("rate_limit_cooldown")
			}
			if sleepErr := deps.Clock.Sleep(ctx, waitDur); sleepErr != nil {
				if code := sigExitCode(); code != 0 {
					return code
				}
			}
			continue
		}

		wake.beforePoll()
		pollCtx, cancelPoll := withClockTimeout(ctx, deps.Clock, deadline.Sub(now))
		fetchRes, fetchErr := fetcher.FetchPRSnapshot(pollCtx, request)
		pollTimedOut := errors.Is(pollCtx.Err(), context.DeadlineExceeded)
		cancelPoll()
		if code := sigExitCode(); code != 0 {
			return code
		}

		now = deps.Clock.Now().UTC()
		waited := int64(now.Sub(startTime) / time.Second)
		if waited < 0 {
			waited = 0
		}

		if fetchErr != nil {
			if isPolicyOrAuthError(fetchErr) {
				fmt.Fprintf(stderr, "doorman wait: %v\n", fetchErr)
				return ExitPolicyError
			}
			if errors.Is(fetchErr, budget.ErrRateLimited) {
				stageBState.Reset()
				lastPendingReason = "rate_limit_cooldown"
				if pollTimedOut || !now.Before(deadline) {
					return emitTimeout("rate_limit_cooldown")
				}
				targetUnix := int64(0)
				var rl *github.RateLimitedError
				if errors.As(fetchErr, &rl) && rl.NextAllowedAtUnix > targetUnix {
					targetUnix = rl.NextAllowedAtUnix
				}
				if storeNext, storeActive, bErr := budgetStore.CheckCooldown(now.Unix()); bErr == nil && storeActive && storeNext > targetUnix {
					targetUnix = storeNext
				}
				if targetUnix > now.Unix() {
					remaining := deadline.Sub(now)
					waitDur, hitsDeadline := boundedDurationUntil(now, targetUnix, remaining)
					if hitsDeadline {
						if sleepErr := deps.Clock.Sleep(ctx, remaining); sleepErr != nil {
							if code := sigExitCode(); code != 0 {
								return code
							}
						}
						return emitTimeout("rate_limit_cooldown")
					}
					if sleepErr := deps.Clock.Sleep(ctx, waitDur); sleepErr != nil {
						if code := sigExitCode(); code != 0 {
							return code
						}
					}
					continue
				}
				if sleepCode := sleepPollInterval(ctx, deps, userCfg.Poll, unchangedPolls, deadline, sigExitCode, wake); sleepCode != 0 {
					if sleepCode == ExitTimeout {
						return emitTimeout("rate_limit_cooldown")
					}
					return sleepCode
				}
				continue
			}
			if reason, perm := isPermanentIncompleteError(fetchErr); perm {
				v := buildIncompleteVerdict(
					phase, eval.HeadSourcePinnedFlag, false, *hostFlag, expectedRepoID, repoSlug, prNum,
					*baseFlag, *headFlag, fallbackPolicy, reason, now.Unix(), waited,
				)
				_ = writeVerdictJSON(stdout, v)
				return ExitIncompleteSnapshot
			}

			// Transient transport error: honor elapsed --timeout (124) before counting exit 19.
			stageBState.Reset()
			reason := transientReason(fetchErr)
			lastPendingReason = "incomplete_snapshot:" + reason
			if pollTimedOut || !now.Before(deadline) {
				return emitTimeout(lastPendingReason)
			}
			consecutiveErrors++
			if consecutiveErrors >= userCfg.Poll.MaxConsecutiveErrors {
				v := buildIncompleteVerdict(
					phase, eval.HeadSourcePinnedFlag, false, *hostFlag, expectedRepoID, repoSlug, prNum,
					*baseFlag, *headFlag, fallbackPolicy, reason, now.Unix(), waited,
				)
				_ = writeVerdictJSON(stdout, v)
				return ExitIncompleteSnapshot
			}
			if sleepCode := sleepPollInterval(ctx, deps, userCfg.Poll, unchangedPolls, deadline, sigExitCode, wake); sleepCode != 0 {
				if sleepCode == ExitTimeout {
					return emitTimeout(lastPendingReason)
				}
				return sleepCode
			}
			continue
		}

		updateCommentHighWater(commentHW, *headFlag, fetchRes.Policy.HostPolicy, fetchRes.Snapshot)

		evalIn := evalInputFor(request, fetchRes)
		stageA := eval.EvaluateStageA(evalIn)

		if stageA.Outcome == eval.OutcomeIncompleteSnapshot {
			stageBState.Reset()
			sb := eval.StageBResult{
				Outcome:            stageA.Outcome,
				SemanticState:      stageA.SemanticState,
				CanonicalReasonKey: stageA.CanonicalReasonKey,
				BlockedBy:          stageA.BlockedBy,
				GraceSettled:       false,
				StageA:             stageA,
			}
			if stageA.IncompletePermanent {
				v := eval.BuildVerdict(evalIn, sb, now.Unix(), waited)
				_ = writeVerdictJSON(stdout, v)
				return ExitIncompleteSnapshot
			}
			hasLastPending = true
			lastEvalIn = evalIn
			lastStageB = sb
			if pollTimedOut || !now.Before(deadline) {
				return emitTimeout("")
			}
			consecutiveErrors++
			if consecutiveErrors >= fetchRes.Policy.Poll.MaxConsecutiveErrors {
				v := eval.BuildVerdict(evalIn, sb, now.Unix(), waited)
				_ = writeVerdictJSON(stdout, v)
				return ExitIncompleteSnapshot
			}
			if sleepCode := sleepPollInterval(ctx, deps, fetchRes.Policy.Poll, unchangedPolls, deadline, sigExitCode, wake); sleepCode != 0 {
				if sleepCode == ExitTimeout {
					return emitTimeout("")
				}
				return sleepCode
			}
			continue
		}

		consecutiveErrors = 0
		stageB := stageBState.Observe(stageA, now.Unix(), startTime.Unix(), eval.StageBOptionsForPhase(fetchRes.Policy, phase))
		hasLastPending = true
		lastEvalIn = evalIn
		lastStageB = stageB

		if stageB.Outcome != eval.OutcomePending {
			v := eval.BuildVerdict(evalIn, stageB, now.Unix(), waited)
			if err := writeVerdictJSON(stdout, v); err != nil {
				fmt.Fprintf(stderr, "doorman wait: write verdict: %v\n", err)
				return ExitPolicyError
			}
			return stageB.Outcome.ExitCode()
		}

		if stageA.SnapshotFingerprint == lastFingerprint && lastFingerprint != "" {
			unchangedPolls++
		} else {
			unchangedPolls = 0
			lastFingerprint = stageA.SnapshotFingerprint
		}

		wake.notePending(fetchRes.Policy, stageB)
		if sleepCode := sleepPollInterval(ctx, deps, fetchRes.Policy.Poll, unchangedPolls, deadline, sigExitCode, wake); sleepCode != 0 {
			if sleepCode == ExitTimeout {
				return emitTimeout("")
			}
			return sleepCode
		}
	}
}

// evalInputFor is the evaluation of one fetched snapshot under its request.
func evalInputFor(request github.FetchRequest, res github.FetchResult) eval.EvalInput {
	return eval.EvalInput{
		Phase:               request.Phase,
		ExpectedBase:        request.ExpectedBase,
		ExpectedHead:        request.ExpectedHead,
		HeadSource:          request.HeadSource,
		PointInTime:         request.PointInTime,
		ExitOnHumanGate:     request.ExitOnHumanGate,
		HeadFirstSeenAtUnix: request.HeadFirstSeenAtUnix,
		Policy:              res.Policy,
		Snapshot:            res.Snapshot,
		CommentHighWater:    request.CommentHighWater,
	}
}

func boundedDurationUntil(now time.Time, targetUnix int64, remaining time.Duration) (time.Duration, bool) {
	if remaining <= 0 {
		return 0, true
	}
	nowUnix := now.Unix()
	if targetUnix <= nowUnix {
		return 0, false
	}
	deltaSec := targetUnix - nowUnix
	remSec := int64(remaining / time.Second)
	if deltaSec > remSec {
		return remaining, true
	}
	dur := time.Duration(deltaSec) * time.Second
	if dur >= remaining {
		return remaining, true
	}
	return dur, false
}

func computePollInterval(poll config.PollConfig, unchangedPolls int64, randFloat float64) time.Duration {
	baseSec := poll.MinIntervalSeconds
	if baseSec <= 0 {
		baseSec = 30
	}
	if unchangedPolls >= poll.BackoffAfterUnchanged && poll.BackoffIntervalSeconds > baseSec {
		baseSec = poll.BackoffIntervalSeconds
	}
	if poll.MaxIntervalSeconds > 0 && baseSec > poll.MaxIntervalSeconds {
		baseSec = poll.MaxIntervalSeconds
	}
	if randFloat < 0 {
		randFloat = 0
	} else if randFloat > 1 {
		randFloat = 1
	}
	// Apply +/-20% jitter while honoring [1s, max_interval_seconds].
	factor := 0.8 + 0.4*randFloat
	dur := time.Duration(float64(baseSec) * factor * float64(time.Second))
	if dur < time.Second {
		dur = time.Second
	}
	maxDur := time.Duration(poll.MaxIntervalSeconds) * time.Second
	if maxDur > 0 && dur > maxDur {
		dur = maxDur
	}
	return dur
}

func sleepPollInterval(
	ctx context.Context,
	deps Dependencies,
	poll config.PollConfig,
	unchangedPolls int64,
	deadline time.Time,
	sigExitCode func() int,
	wake *waitEvents,
) int {
	now := deps.Clock.Now().UTC()
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return ExitTimeout
	}
	dur := computePollInterval(poll, unchangedPolls, deps.RandFloat64())
	hitDeadline := false
	if dur >= remaining {
		dur = remaining
		hitDeadline = true
	}
	if wake == nil {
		if err := deps.Clock.Sleep(ctx, dur); err != nil {
			if code := sigExitCode(); code != 0 {
				return code
			}
		}
	} else if code := wake.pause(ctx, now.Add(dur), deadline); code != 0 {
		return code
	}
	if code := sigExitCode(); code != 0 {
		return code
	}
	if hitDeadline || !deps.Clock.Now().UTC().Before(deadline) {
		return ExitTimeout
	}
	return 0
}

func buildTimeoutPendingVerdict(
	phase eval.Phase,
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
		Host:        host,
		RepoID:      repoID,
		Repo:        repoSlug,
		PRNumber:    pr,
		BaseRefName: expectedBase,
		HeadRefOID:  expectedHead,
	}
	in := eval.EvalInput{
		Phase:        phase,
		ExpectedBase: expectedBase,
		ExpectedHead: expectedHead,
		HeadSource:   eval.HeadSourcePinnedFlag,
		PointInTime:  false,
		Policy:       policy,
		Snapshot:     snap,
	}
	stageA := eval.StageAResult{
		Phase:                   phase,
		ExpectedBase:            expectedBase,
		ExpectedHead:            expectedHead,
		PolicyDigest:            policy.PolicyDigest,
		Outcome:                 eval.OutcomePending,
		SemanticState:           eval.SemanticPending,
		CanonicalReasonKey:      string(eval.SemanticPending),
		BlockedBy:               []string{reason},
		RequiredInventorySource: "not_applicable",
		Checks: eval.CheckSummary{
			MissingRequired: []string{},
			Failures:        []eval.CheckFailure{},
		},
		Reviewers: []eval.ReviewerResult{},
		UnresolvedThreads: eval.ThreadSummary{
			Items: []eval.ThreadItem{},
		},
	}
	sb := eval.StageBResult{
		Outcome:            eval.OutcomePending,
		SemanticState:      eval.SemanticPending,
		CanonicalReasonKey: string(eval.SemanticPending),
		BlockedBy:          []string{reason},
		GraceSettled:       false,
		StageA:             stageA,
	}
	return eval.BuildVerdict(in, sb, observedAtUnix, waitedSeconds)
}
