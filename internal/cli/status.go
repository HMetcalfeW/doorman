package cli

import (
	"flag"
	"fmt"
	"io"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

func runStatus(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	hostFlag := fs.String("host", config.DefaultHost, "GitHub host; only github.com is supported")
	repoFlag := fs.String("repo", "", "Repository as OWNER/REPO; mutually exclusive with --workdir")
	workdirFlag := fs.String("workdir", "", "Git checkout whose origin names the repository when --repo is omitted; empty means the current directory")
	repoIDFlag := fs.String("repo-id", "", "Expected 64-bit repository fullDatabaseId; a mismatch is an error")
	prFlag := fs.String("pr", "", "Pull request number (required)")
	headFlag := fs.String("head", "", "Expected head commit SHA, 40 lowercase hex; empty evaluates the current head")
	baseFlag := fs.String("base", "main", "Expected base branch; must be listed in allowed_base_branches")
	phaseFlag := fs.String("phase", string(eval.PhaseReview), "Evaluation phase (review|merge)")
	configFlag := fs.String("config", "", "Absolute path to a config file inside ~/.config/doorman/; empty loads config.json there")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman status: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	if err := validateHostFlag(*hostFlag); err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	expectedRepoID, err := parseRepoIDFlag(*repoIDFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	prNum, err := parsePRFlag(*prFlag, true)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	phase, err := parsePhaseFlag(*phaseFlag, false)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}

	headSource := eval.HeadSourcePinnedFlag
	if *headFlag != "" {
		if !isValidHeadSHA(*headFlag) {
			fmt.Fprintf(stderr, "doorman status: invalid --head %q (expected 40 lowercase hex chars)\n", *headFlag)
			return ExitPolicyError
		}
	} else {
		headSource = eval.HeadSourceTipBootstrap
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	userCfg, userSHA, err := config.LoadUserConfig(homeDir, *configFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	hostPolicy, ok := userCfg.Hosts[*hostFlag]
	if !ok {
		fmt.Fprintf(stderr, "doorman status: missing host policy for %q\n", *hostFlag)
		return ExitPolicyError
	}
	if err := validateBaseFlag(*baseFlag, hostPolicy.AllowedBaseBranches); err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	owner, repo, err := resolveRepoTarget(ctx, *repoFlag, *workdirFlag, deps)
	if err != nil {
		if code := sigExitCode(); code != 0 {
			return code
		}
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	repoSlug := owner + "/" + repo

	supportDir, err := ghexec.EnsureSupportDir(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	budgetStore, err := budget.NewStore(supportDir, *hostFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}

	nowUnix := deps.Clock.Now().UTC().Unix()
	// Read-only cooldown pre-check before touching GitHub.
	if _, active, err := budgetStore.CheckCooldown(nowUnix); err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	} else if active {
		v := buildIncompleteVerdict(
			phase, headSource, true, *hostFlag, expectedRepoID, repoSlug, prNum,
			*baseFlag, *headFlag, fallbackEffectivePolicy(userCfg, userSHA, *hostFlag),
			"rate_limit_cooldown", nowUnix, 0,
		)
		_ = writeVerdictJSON(stdout, v)
		return ExitIncompleteSnapshot
	}

	fetcher, closeFetcher, err := deps.FetcherFactory(FetcherOptions{
		HomeDir:    homeDir,
		SupportDir: supportDir,
		Budget:     budgetStore,
		Now:        deps.Clock.Now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	if closeFetcher != nil {
		defer closeFetcher()
	}

	expectedHead := *headFlag
	if expectedHead == "" {
		boot, bootErr := fetcher.TipBootstrap(ctx, *hostFlag, owner, repo, prNum)
		if code := sigExitCode(); code != 0 {
			return code
		}
		if bootErr != nil {
			return handleStatusFetchError(bootErr, stdout, stderr, phase, headSource, *hostFlag, expectedRepoID, repoSlug, prNum, *baseFlag, "", userCfg, userSHA, deps.Clock.Now().UTC().Unix())
		}
		if expectedRepoID > 0 && boot.RepoID != expectedRepoID {
			fmt.Fprintf(stderr, "doorman status: %v: expected %d, got %d\n", github.ErrRepoIDMismatch, expectedRepoID, boot.RepoID)
			return ExitPolicyError
		}
		if !isValidHeadSHA(boot.HeadRefOID) {
			v := buildIncompleteVerdict(
				phase, headSource, true, *hostFlag, boot.RepoID, repoSlug, prNum,
				*baseFlag, "", fallbackEffectivePolicy(userCfg, userSHA, *hostFlag),
				"invalid_tip_bootstrap_head", deps.Clock.Now().UTC().Unix(), 0,
			)
			_ = writeVerdictJSON(stdout, v)
			return ExitIncompleteSnapshot
		}
		expectedHead = boot.HeadRefOID
	}

	fetchRes, err := fetcher.FetchPRSnapshot(ctx, github.FetchRequest{
		Host:                *hostFlag,
		Owner:               owner,
		Repo:                repo,
		PR:                  prNum,
		ExpectedRepoID:      expectedRepoID,
		ExpectedBase:        *baseFlag,
		ExpectedHead:        expectedHead,
		Phase:               phase,
		HeadSource:          headSource,
		PointInTime:         true,
		HeadFirstSeenAtUnix: nowUnix,
		UserConfig:          userCfg,
		UserConfigSHA256:    userSHA,
	})
	if code := sigExitCode(); code != 0 {
		return code
	}
	if err != nil {
		return handleStatusFetchError(err, stdout, stderr, phase, headSource, *hostFlag, expectedRepoID, repoSlug, prNum, *baseFlag, expectedHead, userCfg, userSHA, deps.Clock.Now().UTC().Unix())
	}

	evalIn := eval.EvalInput{
		Phase:               phase,
		ExpectedBase:        *baseFlag,
		ExpectedHead:        expectedHead,
		HeadSource:          headSource,
		PointInTime:         true,
		HeadFirstSeenAtUnix: nowUnix,
		Policy:              fetchRes.Policy,
		Snapshot:            fetchRes.Snapshot,
	}
	stageA := eval.EvaluateStageA(evalIn)
	verdict := eval.BuildStageAVerdict(evalIn, stageA, deps.Clock.Now().UTC().Unix(), 0)
	if err := writeVerdictJSON(stdout, verdict); err != nil {
		fmt.Fprintf(stderr, "doorman status: write verdict: %v\n", err)
		return ExitPolicyError
	}
	if stageA.Outcome == eval.OutcomeIncompleteSnapshot {
		return ExitIncompleteSnapshot
	}
	return ExitOK
}

func handleStatusFetchError(
	err error,
	stdout, stderr io.Writer,
	phase eval.Phase,
	headSource eval.HeadSource,
	host string,
	repoID uint64,
	repoSlug string,
	pr int,
	expectedBase, expectedHead string,
	userCfg config.UserConfig,
	userSHA string,
	nowUnix int64,
) int {
	if isPolicyOrAuthError(err) {
		fmt.Fprintf(stderr, "doorman status: %v\n", err)
		return ExitPolicyError
	}
	reason, perm := isPermanentIncompleteError(err)
	if !perm {
		reason = transientReason(err)
	}
	v := buildIncompleteVerdict(
		phase, headSource, true, host, repoID, repoSlug, pr,
		expectedBase, expectedHead, fallbackEffectivePolicy(userCfg, userSHA, host),
		reason, nowUnix, 0,
	)
	_ = writeVerdictJSON(stdout, v)
	return ExitIncompleteSnapshot
}
