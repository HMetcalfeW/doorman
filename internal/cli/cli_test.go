package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

const (
	cliBaseOID  = "1111111111111111111111111111111111111111"
	cliHeadOID  = "2222222222222222222222222222222222222222"
	cliOtherOID = "3333333333333333333333333333333333333333"
	cliMergeOID = "4444444444444444444444444444444444444444"
)

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  []time.Duration
	onSleep func(d time.Duration)
}

func newFakeClock(start int64) *fakeClock {
	return &fakeClock{now: time.Unix(start, 0).UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	cb := c.onSleep
	c.mu.Unlock()
	if cb != nil {
		cb(d)
	}
	return ctx.Err()
}

func (c *fakeClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

type fakeFetcher struct {
	probeViewerFn func(ctx context.Context, host string) (github.ViewerProbeResult, error)
	resolveRepoFn func(ctx context.Context, host, owner, repo string) (github.RepoIdentity, error)
	tipBootFn     func(ctx context.Context, host, owner, repo string, pr int) (github.TipBootstrapResult, error)
	fetchPRFn     func(ctx context.Context, req github.FetchRequest) (github.FetchResult, error)
	fetchBatchFn  func(ctx context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error)
	doctorRepoFn  func(ctx context.Context, req github.DoctorProbeRequest) (github.DoctorProbeResult, error)

	mu         sync.Mutex
	fetchCalls int
}

func (f *fakeFetcher) ProbeViewer(ctx context.Context, host string) (github.ViewerProbeResult, error) {
	if f.probeViewerFn != nil {
		return f.probeViewerFn(ctx, host)
	}
	return github.ViewerProbeResult{Login: "octocat", RateLimitRemaining: 4999}, nil
}

func (f *fakeFetcher) ResolveRepoIdentity(ctx context.Context, host, owner, repo string) (github.RepoIdentity, error) {
	if f.resolveRepoFn != nil {
		return f.resolveRepoFn(ctx, host, owner, repo)
	}
	return github.RepoIdentity{RepoID: 100000001, NameWithOwner: owner + "/" + repo}, nil
}

func (f *fakeFetcher) TipBootstrap(ctx context.Context, host, owner, repo string, pr int) (github.TipBootstrapResult, error) {
	if f.tipBootFn != nil {
		return f.tipBootFn(ctx, host, owner, repo, pr)
	}
	return github.TipBootstrapResult{
		RepoID:        100000001,
		NameWithOwner: owner + "/" + repo,
		State:         "OPEN",
		BaseRefName:   "main",
		BaseRefOID:    cliBaseOID,
		HeadRefOID:    cliHeadOID,
	}, nil
}

func (f *fakeFetcher) FetchPRSnapshot(ctx context.Context, req github.FetchRequest) (github.FetchResult, error) {
	f.mu.Lock()
	f.fetchCalls++
	f.mu.Unlock()
	return f.fetchPRFn(ctx, req)
}

func (f *fakeFetcher) FetchBatchPRSnapshots(ctx context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
	if f.fetchBatchFn != nil {
		return f.fetchBatchFn(ctx, reqs)
	}
	out := make(map[string]github.BatchFetchResult, len(reqs))
	for _, item := range reqs {
		res, err := f.FetchPRSnapshot(ctx, item.Request)
		out[item.Key] = github.BatchFetchResult{Result: res, Err: err}
	}
	return out, nil
}

func (f *fakeFetcher) DoctorProbeRepo(ctx context.Context, req github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
	if f.doctorRepoFn != nil {
		return f.doctorRepoFn(ctx, req)
	}
	return github.DoctorProbeResult{
		Identity:                 github.RepoIdentity{RepoID: 100000001, NameWithOwner: req.Owner + "/" + req.Repo},
		PRProbed:                 req.PR > 0,
		Step2Ran:                 req.PR > 0,
		BranchProtectionReadable: true,
		RequiredInventorySource:  "github_rulesets_and_protection",
	}, nil
}

func (f *fakeFetcher) FetchCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchCalls
}

type fakeGHRunner struct {
	runFn func(args []string) (ghexec.Result, error)
}

func (r fakeGHRunner) Run(_ context.Context, args []string) (ghexec.Result, error) {
	return r.runFn(args)
}

func makeGreenFetchResult(t *testing.T, req github.FetchRequest, mut func(*eval.PRSnapshot)) github.FetchResult {
	t.Helper()
	sum := sha256.Sum256(nil)
	userSHA := req.UserConfigSHA256
	if userSHA == "" {
		userSHA = hex.EncodeToString(sum[:])
	}
	eff, err := config.MergeEffective(req.UserConfig, userSHA, config.DefaultHost, cliBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective: %v", err)
	}
	snap := eval.PRSnapshot{
		Complete:         true,
		Host:             config.DefaultHost,
		RepoID:           100000001,
		Repo:             req.Owner + "/" + req.Repo,
		ViewerPermission: "ADMIN",
		PRNumber:         req.PR,
		State:            "OPEN",
		BaseRefName:      "main",
		BaseRefOID:       cliBaseOID,
		HeadRefOID:       cliHeadOID,
		Mergeable:        "MERGEABLE",
		MergeStateStatus: "CLEAN",
		ReviewDecision:   "APPROVED",
		Author:           &eval.Actor{TypeName: "User", Login: "octocat", DatabaseID: 1001},
		HeadCommit: &eval.CommitChecks{
			OID:                      cliHeadOID,
			CommittedAtUnix:          1700000000,
			StatusCheckRollupPresent: true,
			StatusCheckRollupState:   "SUCCESS",
			CheckSuites: []eval.CheckSuite{{
				ID:            "CS_1",
				Status:        "COMPLETED",
				Conclusion:    "SUCCESS",
				AppSlug:       "github-actions",
				AppDatabaseID: config.GitHubActionsAppID,
				WorkflowRun: &eval.WorkflowRun{
					ID:                 "WFR_1",
					RunNumber:          1,
					RunAttempt:         1,
					Event:              "pull_request",
					WorkflowDatabaseID: 500,
					WorkflowName:       "CI",
				},
			}},
			CheckRuns: []eval.CheckRun{{
				ID:           "CR_1",
				Name:         "CI / test",
				Status:       "COMPLETED",
				Conclusion:   "SUCCESS",
				CheckSuiteID: "CS_1",
			}},
		},
		BaseRef: &eval.BaseRef{
			BranchProtectionRule: &eval.BranchProtection{
				RequiresStatusChecks: false,
				RequiredStatusChecks: []eval.BranchProtectionCheck{},
			},
			RulesComplete: true,
		},
	}
	if mut != nil {
		mut(&snap)
	}
	return github.FetchResult{Snapshot: snap, Policy: eff}
}

func makeTestDeps(t *testing.T, home string, clk Clock, fetcher github.SnapshotFetcher) Dependencies {
	t.Helper()
	return Dependencies{
		Version:     "0.1.0-test",
		HomeDir:     func() (string, error) { return home, nil },
		AmbientEnv:  func() map[string]string { return map[string]string{} },
		Clock:       clk,
		RandFloat64: func() float64 { return 0.5 }, // neutral 1.0x jitter factor
		FetcherFactory: func(opts FetcherOptions) (github.SnapshotFetcher, func(), error) {
			return fetcher, nil, nil
		},
		GHRunnerFactory: func(homeDir, supportDir string) (ghexec.Runner, string, func(), error) {
			return fakeGHRunner{
				runFn: func(args []string) (ghexec.Result, error) {
					if len(args) > 0 && args[0] == "--version" {
						return ghexec.Result{Stdout: []byte("gh version 2.106.1 (2026-12-03)\n")}, nil
					}
					if len(args) > 0 && args[0] == "auth" {
						return ghexec.Result{Stdout: []byte("Logged in to github.com account octocat\n")}, nil
					}
					return ghexec.Result{}, nil
				},
			}, "/opt/homebrew/bin/gh", nil, nil
		},
		OriginResolver: func(_ context.Context, workdir string) (string, string, string, error) {
			return config.DefaultHost, "owner", "repo", nil
		},
		SocketPinger: func(_ context.Context, _ string) error { return nil },
	}
}

func TestCLIValidationNeverExits2(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	outsideCfg := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outsideCfg, []byte(`{"schema":"doorman.config.v1"}`), 0o600); err != nil {
		t.Fatalf("write outside cfg: %v", err)
	}

	deps := makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{})

	cases := []struct {
		name string
		args []string
	}{
		{"no_args", nil},
		{"unknown_cmd", []string{"bogus"}},
		{"status_bad_flag", []string{"status", "--unknown-flag"}},
		{"status_positional", []string{"status", "--repo", "owner/repo", "--pr", "1", "extra"}},
		{"status_non_github_host", []string{"status", "--host", "ghe.example.com", "--repo", "owner/repo", "--pr", "1"}},
		{"status_bad_repo", []string{"status", "--repo", "-bad/repo", "--pr", "1"}},
		{"status_repo_and_workdir", []string{"status", "--repo", "owner/repo", "--workdir", "/tmp", "--pr", "1"}},
		{"status_bad_repo_id_zero", []string{"status", "--repo", "owner/repo", "--repo-id", "0", "--pr", "1"}},
		{"status_bad_repo_id_alpha", []string{"status", "--repo", "owner/repo", "--repo-id", "abc", "--pr", "1"}},
		{"status_missing_pr", []string{"status", "--repo", "owner/repo"}},
		{"status_pr_octal", []string{"status", "--repo", "owner/repo", "--pr", "010"}},
		{"status_pr_hex", []string{"status", "--repo", "owner/repo", "--pr", "0x2a"}},
		{"status_pr_plus", []string{"status", "--repo", "owner/repo", "--pr", "+42"}},
		{"status_pr_zero", []string{"status", "--repo", "owner/repo", "--pr", "0"}},
		{"status_pr_over_int32", []string{"status", "--repo", "owner/repo", "--pr", "2147483648"}},
		{"status_pr_huge", []string{"status", "--repo", "owner/repo", "--pr", "9999999999999"}},
		{"status_bad_head", []string{"status", "--repo", "owner/repo", "--pr", "1", "--head", "ABCDEF"}},
		{"status_bad_phase", []string{"status", "--repo", "owner/repo", "--pr", "1", "--phase", "ship"}},
		{"status_unauthorized_base", []string{"status", "--repo", "owner/repo", "--pr", "1", "--base", "develop"}},
		{"status_outside_config", []string{"status", "--repo", "owner/repo", "--pr", "1", "--config", outsideCfg}},
		{"wait_missing_head", []string{"wait", "--repo", "owner/repo", "--pr", "1", "--phase", "review"}},
		{"wait_pr_octal", []string{"wait", "--repo", "owner/repo", "--pr", "010", "--head", cliHeadOID, "--phase", "review"}},
		{"wait_pr_hex", []string{"wait", "--repo", "owner/repo", "--pr", "0x2a", "--head", cliHeadOID, "--phase", "review"}},
		{"wait_pr_over_int32", []string{"wait", "--repo", "owner/repo", "--pr", "2147483648", "--head", cliHeadOID, "--phase", "review"}},
		{"wait_missing_phase", []string{"wait", "--repo", "owner/repo", "--pr", "1", "--head", cliHeadOID}},
		{"wait_bad_timeout_zero", []string{"wait", "--repo", "owner/repo", "--pr", "1", "--head", cliHeadOID, "--phase", "review", "--timeout", "0s"}},
		{"wait_bad_timeout_str", []string{"wait", "--repo", "owner/repo", "--pr", "1", "--head", cliHeadOID, "--phase", "review", "--timeout", "nope"}},
		{"wait_bad_flag", []string{"wait", "--bogus"}},
		{"doctor_bad_host", []string{"doctor", "--host", "ghe.example.com"}},
		{"doctor_pr_without_repo", []string{"doctor", "--pr", "42"}},
		{"doctor_bad_repo", []string{"doctor", "--repo", "not-a-slug"}},
		{"doctor_negative_pr", []string{"doctor", "--repo", "owner/repo", "--pr", "-1"}},
		{"doctor_pr_octal", []string{"doctor", "--repo", "owner/repo", "--pr", "010"}},
		{"doctor_pr_hex", []string{"doctor", "--repo", "owner/repo", "--pr", "0x2a"}},
		{"doctor_pr_zero", []string{"doctor", "--repo", "owner/repo", "--pr", "0"}},
		{"doctor_pr_over_int32", []string{"doctor", "--repo", "owner/repo", "--pr", "2147483648"}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(tc.args, &stdout, &stderr, deps)
			if code != ExitPolicyError {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitPolicyError, stderr.String())
			}
			if code == 2 {
				t.Fatal("exit code must never be 2")
			}
			if stdout.Len() != 0 {
				t.Errorf("expected empty stdout on usage error, got %q", stdout.String())
			}
		})
	}
}

func TestStatusCommandFlows(t *testing.T) {
	t.Parallel()

	t.Run("tip_bootstrap when head omitted emits point_in_time Stage A JSON", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000100)
		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				if req.HeadSource != eval.HeadSourceTipBootstrap || !req.PointInTime {
					t.Errorf("unexpected req flags: headSource=%q pointInTime=%v", req.HeadSource, req.PointInTime)
				}
				return makeGreenFetchResult(t, req, nil), nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"status", "--workdir", "/tmp/work", "--pr", "42"}, &stdout, &stderr, makeTestDeps(t, home, clk, ff))
		if code != ExitOK {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		var v eval.Verdict
		if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
			t.Fatalf("unmarshal verdict %q: %v", stdout.String(), err)
		}
		if v.Schema != eval.VerdictSchemaVersion || !v.PointInTime || v.GraceSettled || v.HeadSource != eval.HeadSourceTipBootstrap || v.Outcome != eval.OutcomeReviewPassed {
			t.Fatalf("unexpected verdict: %+v", v)
		}
	})

	t.Run("status exits 0 on ci_failed and 19 on incomplete_snapshot", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000100)

		ffFail := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
				}), nil
			},
		}
		var out1, err1 bytes.Buffer
		if code := Run([]string{"status", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID}, &out1, &err1, makeTestDeps(t, home, clk, ffFail)); code != ExitOK {
			t.Fatalf("status ci_failed code = %d, want 0", code)
		}
		var v1 eval.Verdict
		if err := json.Unmarshal(out1.Bytes(), &v1); err != nil || v1.Outcome != eval.OutcomeCIFailed {
			t.Fatalf("verdict1 = (%+v, %v), want ci_failed", v1, err)
		}

		ffInc := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, github.ErrPolicyBlobOIDMismatch
			},
		}
		var out2, err2 bytes.Buffer
		if code := Run([]string{"status", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID}, &out2, &err2, makeTestDeps(t, home, clk, ffInc)); code != ExitIncompleteSnapshot {
			t.Fatalf("status blob mismatch code = %d, want 19", code)
		}
		var v2 eval.Verdict
		if err := json.Unmarshal(out2.Bytes(), &v2); err != nil || v2.Outcome != eval.OutcomeIncompleteSnapshot {
			t.Fatalf("verdict2 = (%+v, %v), want incomplete_snapshot", v2, err)
		}
	})

	t.Run("status honors read-only cooldown without calling fetcher", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		supportDir, err := ghexec.EnsureSupportDir(home)
		if err != nil {
			t.Fatalf("EnsureSupportDir: %v", err)
		}
		bs, err := budget.NewStore(supportDir, config.DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if _, err := bs.RecordCooldown(1700000500, "http_429", 1700000000); err != nil {
			t.Fatalf("RecordCooldown: %v", err)
		}

		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				t.Fatal("fetcher must not be called while rate-limit cooldown is active")
				return github.FetchResult{}, nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"status", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID}, &stdout, &stderr, makeTestDeps(t, home, newFakeClock(1700000100), ff))
		if code != ExitIncompleteSnapshot {
			t.Fatalf("code = %d, want 19", code)
		}
		if !strings.Contains(stdout.String(), "rate_limit_cooldown") {
			t.Fatalf("expected rate_limit_cooldown in verdict: %s", stdout.String())
		}
	})

	t.Run("status returns 20 on auth or policy error", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, github.ErrRepoIDMismatch
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"status", "--repo", "owner/repo", "--repo-id", "12345", "--pr", "42", "--head", cliHeadOID}, &stdout, &stderr, makeTestDeps(t, home, newFakeClock(1700000100), ff))
		if code != ExitPolicyError {
			t.Fatalf("code = %d, want 20", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout on exit 20, got %q", stdout.String())
		}
	})
}

func TestWaitStageBSettlementCadenceAndOutcomes(t *testing.T) {
	t.Parallel()

	t.Run("waits through grace and settle windows with zero premature stdout", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000000)
		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return makeGreenFetchResult(t, req, nil), nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "5m",
		}, &stdout, &stderr, makeTestDeps(t, home, clk, ff))
		if code != ExitOK {
			t.Fatalf("code = %d, want 0 (stderr=%q stdout=%q)", code, stderr.String(), stdout.String())
		}
		// Default grace=45s, settle=15s, min_interval=30s -> polls at t=0, t=30, t=60 -> settled on 3rd poll!
		if ff.FetchCalls() != 3 {
			t.Fatalf("fetchCalls = %d, want 3", ff.FetchCalls())
		}
		var v eval.Verdict
		if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
			t.Fatalf("unmarshal verdict: %v", err)
		}
		if !v.GraceSettled || v.PointInTime || v.Outcome != eval.OutcomeReviewPassed || v.WaitedSeconds != 60 {
			t.Fatalf("unexpected verdict: %+v", v)
		}
	})

	t.Run("all terminal and actionable exit codes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			phase     string
			extraArgs []string
			mut       func(*eval.PRSnapshot)
			wantCode  int
			wantOut   eval.Outcome
		}{
			{
				name:  "changes_requested_10",
				phase: "review",
				mut: func(s *eval.PRSnapshot) {
					s.ReviewThreads = []eval.ReviewThread{{
						ID:                "PRRT_1",
						IsResolved:        false,
						Path:              "a.go",
						Author:            &eval.Actor{TypeName: "Bot", Login: "bot", DatabaseID: 77},
						AuthorAssociation: "NONE",
					}}
				},
				wantCode: eval.ExitChangesRequested,
				wantOut:  eval.OutcomeChangesRequested,
			},
			{
				name:  "ci_failed_11",
				phase: "merge",
				mut: func(s *eval.PRSnapshot) {
					s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
				},
				wantCode: eval.ExitCIFailed,
				wantOut:  eval.OutcomeCIFailed,
			},
			{
				name:  "conflict_12",
				phase: "review",
				mut: func(s *eval.PRSnapshot) {
					s.Mergeable = "CONFLICTING"
				},
				wantCode: eval.ExitConflict,
				wantOut:  eval.OutcomeConflict,
			},
			{
				name:  "stale_head_13",
				phase: "review",
				mut: func(s *eval.PRSnapshot) {
					s.HeadRefOID = cliOtherOID
				},
				wantCode: eval.ExitStaleHead,
				wantOut:  eval.OutcomeStaleHead,
			},
			{
				name:  "merged_14",
				phase: "merge",
				mut: func(s *eval.PRSnapshot) {
					s.State = "MERGED"
					s.MergeCommitOID = cliMergeOID
				},
				wantCode: eval.ExitMerged,
				wantOut:  eval.OutcomeMerged,
			},
			{
				name:  "merged_different_head_15",
				phase: "merge",
				mut: func(s *eval.PRSnapshot) {
					s.State = "MERGED"
					s.HeadRefOID = cliOtherOID
					s.MergeCommitOID = cliMergeOID
				},
				wantCode: eval.ExitMergedDifferentHead,
				wantOut:  eval.OutcomeMergedDifferentHead,
			},
			{
				name:  "closed_16",
				phase: "merge",
				mut: func(s *eval.PRSnapshot) {
					s.State = "CLOSED"
				},
				wantCode: eval.ExitClosed,
				wantOut:  eval.OutcomeClosed,
			},
			{
				name:  "needs_update_17",
				phase: "merge",
				mut: func(s *eval.PRSnapshot) {
					s.MergeStateStatus = "BEHIND"
				},
				wantCode: eval.ExitNeedsUpdate,
				wantOut:  eval.OutcomeNeedsUpdate,
			},
			{
				name:      "awaiting_human_18_with_flag",
				phase:     "merge",
				extraArgs: []string{"--exit-on-human-gate"},
				mut: func(s *eval.PRSnapshot) {
					s.IsDraft = true
					s.MergeStateStatus = "DRAFT"
				},
				wantCode: eval.ExitAwaitingHuman,
				wantOut:  eval.OutcomeAwaitingHuman,
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				home := t.TempDir()
				ff := &fakeFetcher{
					fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
						return makeGreenFetchResult(t, req, tc.mut), nil
					},
				}
				args := append([]string{
					"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", tc.phase, "--timeout", "2m",
				}, tc.extraArgs...)
				var stdout, stderr bytes.Buffer
				code := Run(args, &stdout, &stderr, makeTestDeps(t, home, newFakeClock(1700000000), ff))
				if code != tc.wantCode {
					t.Fatalf("code = %d, want %d (stderr=%q stdout=%q)", code, tc.wantCode, stderr.String(), stdout.String())
				}
				var v eval.Verdict
				if err := json.Unmarshal(stdout.Bytes(), &v); err != nil || v.Outcome != tc.wantOut {
					t.Fatalf("verdict = (%+v, %v), want %q", v, err, tc.wantOut)
				}
			})
		}
	})

	t.Run("transient errors retry up to max_consecutive_errors while permanent exits immediately", func(t *testing.T) {
		t.Parallel()
		// Transient errors (default max_consecutive_errors = 6).
		home1 := t.TempDir()
		ffTrans := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, &github.IncompleteError{Permanent: false, Reason: "gh_timeout"}
			},
		}
		var out1, err1 bytes.Buffer
		code1 := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "10m",
		}, &out1, &err1, makeTestDeps(t, home1, newFakeClock(1700000000), ffTrans))
		if code1 != ExitIncompleteSnapshot {
			t.Fatalf("transient code = %d, want 19", code1)
		}
		if ffTrans.FetchCalls() != 6 {
			t.Fatalf("transient fetchCalls = %d, want 6", ffTrans.FetchCalls())
		}

		// Permanent incomplete exits on poll 1 without retry.
		home2 := t.TempDir()
		ffPerm := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, &github.IncompleteError{Permanent: true, Reason: "gh_response_oversize"}
			},
		}
		var out2, err2 bytes.Buffer
		code2 := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "10m",
		}, &out2, &err2, makeTestDeps(t, home2, newFakeClock(1700000000), ffPerm))
		if code2 != ExitIncompleteSnapshot {
			t.Fatalf("permanent code = %d, want 19", code2)
		}
		if ffPerm.FetchCalls() != 1 {
			t.Fatalf("permanent fetchCalls = %d, want 1", ffPerm.FetchCalls())
		}
	})

	t.Run("cooldown sleep then poll and timeout exit 124 with valid JSON", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		supportDir, _ := ghexec.EnsureSupportDir(home)
		bs, _ := budget.NewStore(supportDir, config.DefaultHost)
		_, _ = bs.RecordCooldown(1700000050, "http_429", 1700000000)

		clk := newFakeClock(1700000000)
		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				// Keep PR pending until timeout so we verify cooldown sleep + backoff + exit 124.
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
					s.HeadCommit.CheckRuns[0].Conclusion = ""
				}), nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "5m",
		}, &stdout, &stderr, makeTestDeps(t, home, clk, ff))
		if code != ExitTimeout {
			t.Fatalf("code = %d, want 124 (stderr=%q)", code, stderr.String())
		}
		sleeps := clk.Sleeps()
		if len(sleeps) < 2 || sleeps[0] != 50*time.Second {
			t.Fatalf("expected first sleep to be 50s cooldown, got %v", sleeps)
		}
		var v eval.Verdict
		if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
			t.Fatalf("unmarshal timeout verdict %q: %v", stdout.String(), err)
		}
		if v.Outcome != eval.OutcomePending || len(v.BlockedBy) == 0 || v.WaitedSeconds != 300 {
			t.Fatalf("unexpected timeout verdict: %+v", v)
		}
	})

	t.Run("SIGINT exits 130 and SIGTERM exits 143", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			sig      os.Signal
			wantCode int
		}{
			{"sigint_130", syscall.SIGINT, ExitSIGINT},
			{"sigterm_143", syscall.SIGTERM, ExitSIGTERM},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				home := t.TempDir()
				sigCh := make(chan os.Signal, 1)
				clk := newFakeClock(1700000000)
				clk.onSleep = func(_ time.Duration) {
					select {
					case sigCh <- tc.sig:
					default:
					}
					time.Sleep(10 * time.Millisecond)
				}
				ff := &fakeFetcher{
					fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
						return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
							s.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
							s.HeadCommit.CheckRuns[0].Conclusion = ""
						}), nil
					},
				}
				deps := makeTestDeps(t, home, clk, ff)
				deps.SignalCh = sigCh

				var stdout, stderr bytes.Buffer
				code := Run([]string{
					"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "5m",
				}, &stdout, &stderr, deps)
				if code != tc.wantCode {
					t.Fatalf("code = %d, want %d", code, tc.wantCode)
				}
			})
		}
	})

	t.Run("timeout deadline propagates into FetchPRSnapshot and post-deadline transient emits 124", func(t *testing.T) {
		t.Parallel()

		// Real-clock test: --timeout propagates a deadline on pollCtx and cancels a slow fetch -> exit 124.
		homeReal := t.TempDir()
		var sawDeadline bool
		ffBlock := &fakeFetcher{
			fetchPRFn: func(ctx context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				_, sawDeadline = ctx.Deadline()
				<-ctx.Done()
				return github.FetchResult{}, ctx.Err()
			},
		}
		var outReal, errReal bytes.Buffer
		depsReal := makeTestDeps(t, homeReal, realClock{}, ffBlock)
		codeReal := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "40ms",
		}, &outReal, &errReal, depsReal)
		if !sawDeadline {
			t.Fatal("expected pollCtx passed to FetchPRSnapshot to carry a deadline")
		}
		if codeReal != ExitTimeout {
			t.Fatalf("real-clock deadline exit code = %d, want 124 (stdout=%q stderr=%q)", codeReal, outReal.String(), errReal.String())
		}
		var vReal eval.Verdict
		if err := json.Unmarshal(outReal.Bytes(), &vReal); err != nil || vReal.Outcome != eval.OutcomePending {
			t.Fatalf("real-clock timeout verdict = (%+v, %v), want pending", vReal, err)
		}

		// Fake-clock test: even with max_consecutive_errors=1, a post-deadline transient transport error emits 124, not 19.
		homeTrans := t.TempDir()
		cfgDir1 := config.DefaultConfigDir(homeTrans)
		if err := os.MkdirAll(cfgDir1, 0o700); err != nil {
			t.Fatalf("mkdir cfgDir1: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir1, "config.json"), []byte(`{"schema":"doorman.config.v1","poll":{"max_consecutive_errors":1}}`), 0o600); err != nil {
			t.Fatalf("write config1: %v", err)
		}
		clk1 := newFakeClock(1700000000)
		ffPostTrans := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				// Simulate a slow call consuming the entire 30s timeout window.
				clk1.mu.Lock()
				clk1.now = clk1.now.Add(35 * time.Second)
				clk1.mu.Unlock()
				return github.FetchResult{}, &github.IncompleteError{Permanent: false, Reason: "gh_timeout"}
			},
		}
		var outTrans, errTrans bytes.Buffer
		codeTrans := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "30s",
		}, &outTrans, &errTrans, makeTestDeps(t, homeTrans, clk1, ffPostTrans))
		if codeTrans != ExitTimeout {
			t.Fatalf("post-deadline transient transport code = %d, want 124 (stdout=%q stderr=%q)", codeTrans, outTrans.String(), errTrans.String())
		}
		var vTrans eval.Verdict
		if err := json.Unmarshal(outTrans.Bytes(), &vTrans); err != nil || vTrans.Outcome != eval.OutcomePending {
			t.Fatalf("post-deadline transient verdict = (%+v, %v), want pending", vTrans, err)
		}

		// Fake-clock test: post-deadline transient Stage A incomplete_snapshot also emits 124, not 19.
		homeStageA := t.TempDir()
		cfgDir2 := config.DefaultConfigDir(homeStageA)
		if err := os.MkdirAll(cfgDir2, 0o700); err != nil {
			t.Fatalf("mkdir cfgDir2: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir2, "config.json"), []byte(`{"schema":"doorman.config.v1","poll":{"max_consecutive_errors":1}}`), 0o600); err != nil {
			t.Fatalf("write config2: %v", err)
		}
		clk2 := newFakeClock(1700000000)
		ffPostStageA := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				clk2.mu.Lock()
				clk2.now = clk2.now.Add(35 * time.Second)
				clk2.mu.Unlock()
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.Complete = false
					s.IncompletePermanent = false
					s.IncompleteReasons = []string{"transient_partial"}
				}), nil
			},
		}
		var outStageA, errStageA bytes.Buffer
		codeStageA := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "30s",
		}, &outStageA, &errStageA, makeTestDeps(t, homeStageA, clk2, ffPostStageA))
		if codeStageA != ExitTimeout {
			t.Fatalf("post-deadline Stage A transient code = %d, want 124 (stdout=%q stderr=%q)", codeStageA, outStageA.String(), errStageA.String())
		}
	})

	t.Run("wait rate-limit error sleeps until NextAllowedAtUnix and avoids hot loop on past timestamp", func(t *testing.T) {
		t.Parallel()

		// Case 1: future NextAllowedAtUnix sleeps exact delta then succeeds.
		home1 := t.TempDir()
		clk1 := newFakeClock(1700000000)
		calls1 := 0
		ff1 := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				calls1++
				if calls1 == 1 {
					return github.FetchResult{}, &github.RateLimitedError{
						NextAllowedAtUnix: 1700000040,
						Reason:            "secondary_rate_limit",
					}
				}
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.State = "MERGED"
					s.MergeCommitOID = cliMergeOID
				}), nil
			},
		}
		var out1, err1 bytes.Buffer
		code1 := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "merge", "--timeout", "5m",
		}, &out1, &err1, makeTestDeps(t, home1, clk1, ff1))
		if code1 != eval.ExitMerged {
			t.Fatalf("future rate-limit code = %d, want %d (stderr=%q)", code1, eval.ExitMerged, err1.String())
		}
		sleeps1 := clk1.Sleeps()
		if len(sleeps1) != 1 || sleeps1[0] != 40*time.Second {
			t.Fatalf("future rate-limit sleeps = %v, want [40s]", sleeps1)
		}

		// Case 2: past/zero NextAllowedAtUnix with inactive cooldown store falls back to poll interval (no hot loop).
		home2 := t.TempDir()
		clk2 := newFakeClock(1700000000)
		ff2 := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, &github.RateLimitedError{
					NextAllowedAtUnix: 1699999990,
					Reason:            "secondary_rate_limit",
				}
			},
		}
		var out2, err2 bytes.Buffer
		code2 := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "90s",
		}, &out2, &err2, makeTestDeps(t, home2, clk2, ff2))
		if code2 != ExitTimeout {
			t.Fatalf("past rate-limit code = %d, want 124 (stderr=%q)", code2, err2.String())
		}
		// 90s timeout with default 30s min_interval -> at most 3 calls (0s, 30s, 60s), never a hot loop!
		if ff2.FetchCalls() != 3 {
			t.Fatalf("past rate-limit fetchCalls = %d, want 3 (bounded by poll interval)", ff2.FetchCalls())
		}
		if sleeps2 := clk2.Sleeps(); len(sleeps2) != 3 || sleeps2[0] != 30*time.Second {
			t.Fatalf("past rate-limit sleeps = %v, want 3 x 30s", sleeps2)
		}

		// Case 3: huge NextAllowedAtUnix saturates cleanly against deadline without int64 overflow.
		home3 := t.TempDir()
		clk3 := newFakeClock(1700000000)
		ff3 := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, &github.RateLimitedError{
					NextAllowedAtUnix: 1<<62 - 1,
					Reason:            "http_429",
				}
			},
		}
		var out3, err3 bytes.Buffer
		code3 := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "2m",
		}, &out3, &err3, makeTestDeps(t, home3, clk3, ff3))
		if code3 != ExitTimeout {
			t.Fatalf("overflow rate-limit code = %d, want 124", code3)
		}
		if sleeps3 := clk3.Sleeps(); len(sleeps3) != 1 || sleeps3[0] != 2*time.Minute {
			t.Fatalf("overflow rate-limit sleeps = %v, want [2m]", sleeps3)
		}
	})

	t.Run("computePollInterval respects min backoff max and 20pct jitter", func(t *testing.T) {
		t.Parallel()
		poll := config.PollConfig{
			MinIntervalSeconds:     30,
			BackoffAfterUnchanged:  5,
			BackoffIntervalSeconds: 60,
			MaxIntervalSeconds:     90,
		}
		if d := computePollInterval(poll, 0, 0.0); d != 24*time.Second {
			t.Errorf("min low jitter = %v, want 24s", d)
		}
		if d := computePollInterval(poll, 0, 1.0); d != 36*time.Second {
			t.Errorf("min high jitter = %v, want 36s", d)
		}
		if d := computePollInterval(poll, 5, 0.5); d != 60*time.Second {
			t.Errorf("backoff neutral = %v, want 60s", d)
		}
		if d := computePollInterval(poll, 5, 1.0); d != 72*time.Second {
			t.Errorf("backoff high jitter = %v, want 72s", d)
		}
		poll.BackoffIntervalSeconds = 90
		if d := computePollInterval(poll, 5, 1.0); d != 90*time.Second {
			t.Errorf("capped max = %v, want 90s", d)
		}
	})
}

func TestDoctorCommandAndBellhopPing(t *testing.T) {
	t.Parallel()

	t.Run("healthy JSON and text doctor without leaking GH_TOKEN", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		supportDir, _ := ghexec.EnsureSupportDir(home)
		// Write heartbeat with stuck gh PIDs to verify warning reporting.
		hbPath := filepath.Join(supportDir, "heartbeat.json")
		if err := os.WriteFile(hbPath, []byte(`{"status":"degraded","stuck_gh_pids":[4242]}`), 0o600); err != nil {
			t.Fatalf("write heartbeat: %v", err)
		}

		ff := &fakeFetcher{
			doctorRepoFn: func(_ context.Context, req github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
				return github.DoctorProbeResult{
					Identity:                     github.RepoIdentity{RepoID: 100000001, NameWithOwner: "owner/repo"},
					PRProbed:                     true,
					Step2Ran:                     true,
					RepoConfigPresent:            true,
					CommentScoreProbed:           true,
					BranchProtectionReadable:     true,
					NeedsRulesetBaselineGuidance: false,
					RequiredInventorySource:      "github_rulesets_and_protection",
				}, nil
			},
		}
		deps := makeTestDeps(t, home, newFakeClock(1700000000), ff)
		deps.AmbientEnv = func() map[string]string {
			return map[string]string{"GH_TOKEN": "ghp_SUPER_SECRET_DO_NOT_ECHO"}
		}

		var outJSON, errJSON bytes.Buffer
		code := Run([]string{"doctor", "--repo", "owner/repo", "--pr", "42", "--json"}, &outJSON, &errJSON, deps)
		if code != ExitOK {
			t.Fatalf("doctor json code = %d, want 0 (out=%s err=%s)", code, outJSON.String(), errJSON.String())
		}
		if strings.Contains(outJSON.String(), "ghp_SUPER_SECRET_DO_NOT_ECHO") {
			t.Fatalf("doctor leaked GH_TOKEN in output!")
		}
		if !strings.Contains(outJSON.String(), "step2_ran=true") {
			t.Errorf("expected step2_ran=true in doctor output: %s", outJSON.String())
		}
		if !strings.Contains(outJSON.String(), "4242") {
			t.Errorf("expected stuck gh PID warning in doctor output: %s", outJSON.String())
		}

		var outText, errText bytes.Buffer
		if code := Run([]string{"doctor", "--repo", "owner/repo", "--pr", "42"}, &outText, &errText, deps); code != ExitOK {
			t.Fatalf("doctor text code = %d, want 0", code)
		}
		if !strings.Contains(outText.String(), "guidance:") {
			t.Errorf("expected human guidance line in text output: %s", outText.String())
		}
	})

	t.Run("doctor surfaces IncompleteReasons as fail exit 20 and warns when Step2Ran is false", func(t *testing.T) {
		t.Parallel()

		// IncompleteReasons with Ruleset guidance fails repo_probe (exit 20) and prints exact reasons + guidance.
		homeFail := t.TempDir()
		ffFail := &fakeFetcher{
			doctorRepoFn: func(_ context.Context, _ github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
				return github.DoctorProbeResult{
					Identity:                     github.RepoIdentity{RepoID: 100000001, NameWithOwner: "owner/repo"},
					PRProbed:                     true,
					Step2Ran:                     true,
					RepoConfigPresent:            true,
					CommentScoreProbed:           false,
					BranchProtectionReadable:     false,
					NeedsRulesetBaselineGuidance: true,
					RequiredInventorySource:      "incomplete",
					IncompleteReasons:            []string{"branch_protection_unreadable"},
				}, nil
			},
		}
		var outFail, errFail bytes.Buffer
		codeFail := Run([]string{"doctor", "--repo", "owner/repo", "--pr", "42", "--json"}, &outFail, &errFail, makeTestDeps(t, homeFail, newFakeClock(1700000000), ffFail))
		if codeFail != ExitPolicyError {
			t.Fatalf("incomplete repo_probe exit code = %d, want 20 (out=%s)", codeFail, outFail.String())
		}
		var repFail DoctorReport
		if err := json.Unmarshal(outFail.Bytes(), &repFail); err != nil {
			t.Fatalf("unmarshal doctor fail report: %v", err)
		}
		if repFail.OK {
			t.Fatal("expected report.OK == false on IncompleteReasons")
		}
		foundFail := false
		for _, c := range repFail.Checks {
			if c.Name == "repo_probe" {
				foundFail = true
				if c.Status != "fail" {
					t.Errorf("repo_probe status = %q, want fail", c.Status)
				}
				if !strings.Contains(c.Detail, "incomplete_reasons=[branch_protection_unreadable]") {
					t.Errorf("repo_probe detail missing exact IncompleteReasons: %q", c.Detail)
				}
				if !strings.Contains(c.Guidance, "trust_configured_required_baseline") {
					t.Errorf("repo_probe guidance missing trust_configured_required_baseline: %q", c.Guidance)
				}
			}
		}
		if !foundFail {
			t.Fatal("repo_probe check not found in report")
		}

		// Non-ruleset IncompleteReasons also fails exit 20 with generic guidance.
		homeFail2 := t.TempDir()
		ffFail2 := &fakeFetcher{
			doctorRepoFn: func(_ context.Context, _ github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
				return github.DoctorProbeResult{
					Identity:                github.RepoIdentity{RepoID: 100000001, NameWithOwner: "owner/repo"},
					PRProbed:                true,
					Step2Ran:                true,
					RequiredInventorySource: "github_rulesets_and_protection",
					IncompleteReasons:       []string{"pagination_cap_exceeded:reviews"},
				}, nil
			},
		}
		var outFail2, errFail2 bytes.Buffer
		if code := Run([]string{"doctor", "--repo", "owner/repo", "--pr", "42", "--json"}, &outFail2, &errFail2, makeTestDeps(t, homeFail2, newFakeClock(1700000000), ffFail2)); code != ExitPolicyError {
			t.Fatalf("generic incomplete repo_probe exit code = %d, want 20", code)
		}
		if !strings.Contains(outFail2.String(), "incomplete_reasons=[pagination_cap_exceeded:reviews]") {
			t.Errorf("expected exact incomplete reason in output: %s", outFail2.String())
		}

		// Non-open PR skips cold-cache policy blob and comment probes -> warns cleanly with step2_ran=false and exits 0.
		homeWarn := t.TempDir()
		ffWarn := &fakeFetcher{
			doctorRepoFn: func(_ context.Context, _ github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
				return github.DoctorProbeResult{
					Identity:                github.RepoIdentity{RepoID: 100000001, NameWithOwner: "owner/repo"},
					PRProbed:                true,
					Step2Ran:                false,
					RequiredInventorySource: "not_applicable",
				}, nil
			},
		}
		var outWarn, errWarn bytes.Buffer
		codeWarn := Run([]string{"doctor", "--repo", "owner/repo", "--pr", "42", "--json"}, &outWarn, &errWarn, makeTestDeps(t, homeWarn, newFakeClock(1700000000), ffWarn))
		if codeWarn != ExitOK {
			t.Fatalf("skipped-step2 doctor code = %d, want 0 (out=%s)", codeWarn, outWarn.String())
		}
		var repWarn DoctorReport
		if err := json.Unmarshal(outWarn.Bytes(), &repWarn); err != nil {
			t.Fatalf("unmarshal warn report: %v", err)
		}
		for _, c := range repWarn.Checks {
			if c.Name == "repo_probe" {
				if c.Status != "warn" || !strings.Contains(c.Detail, "step2_ran=false") {
					t.Errorf("expected warn + step2_ran=false, got %+v", c)
				}
			}
		}
	})

	t.Run("bellhop socket unreachable warns by default and fails with --require-bellhop", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		deps := makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{})
		deps.SocketPinger = func(_ context.Context, _ string) error { return errors.New("connection refused") }

		var out1, err1 bytes.Buffer
		if code := Run([]string{"doctor", "--json"}, &out1, &err1, deps); code != ExitOK {
			t.Fatalf("doctor without --require-bellhop got %d, want 0", code)
		}

		var out2, err2 bytes.Buffer
		if code := Run([]string{"doctor", "--require-bellhop", "--json"}, &out2, &err2, deps); code != ExitPolicyError {
			t.Fatalf("doctor with --require-bellhop got %d, want 20", code)
		}
	})

	t.Run("fails when gh version is below 2.106.0 or auth fails", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		deps := makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{})
		deps.GHRunnerFactory = func(homeDir, supportDir string) (ghexec.Runner, string, func(), error) {
			return fakeGHRunner{
				runFn: func(args []string) (ghexec.Result, error) {
					if args[0] == "--version" {
						return ghexec.Result{Stdout: []byte("gh version 2.105.9 (2026-01-01)\n")}, nil
					}
					return ghexec.Result{}, &ghexec.ExitError{ExitCode: 1, Stderr: []byte("not logged in")}
				},
			}, "/opt/homebrew/bin/gh", nil, nil
		}
		var stdout, stderr bytes.Buffer
		if code := Run([]string{"doctor", "--json"}, &stdout, &stderr, deps); code != ExitPolicyError {
			t.Fatalf("old gh + failed auth got %d, want 20", code)
		}

		// Unrecognized verbose multiline gh --version output is truncated to a single bounded snippet.
		home2 := t.TempDir()
		deps2 := makeTestDeps(t, home2, newFakeClock(1700000000), &fakeFetcher{})
		noisy := strings.Repeat("unexpected-banner-", 12) + "\nsecond line must not appear"
		deps2.GHRunnerFactory = func(homeDir, supportDir string) (ghexec.Runner, string, func(), error) {
			return fakeGHRunner{
				runFn: func(args []string) (ghexec.Result, error) {
					if args[0] == "--version" {
						return ghexec.Result{Stdout: []byte(noisy)}, nil
					}
					return ghexec.Result{Stdout: []byte("ok\n")}, nil
				},
			}, "/opt/homebrew/bin/gh", nil, nil
		}
		var out2, err2 bytes.Buffer
		if code := Run([]string{"doctor", "--json"}, &out2, &err2, deps2); code != ExitPolicyError {
			t.Fatalf("unrecognized gh --version got %d, want 20", code)
		}
		var rep DoctorReport
		if err := json.Unmarshal(out2.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal doctor report: %v", err)
		}
		for _, c := range rep.Checks {
			if c.Name == "gh_version" {
				if c.Status != "fail" || !strings.Contains(c.Detail, "...") || strings.Contains(c.Detail, "second line") {
					t.Errorf("expected bounded single-line truncation in gh_version detail, got %q", c.Detail)
				}
			}
		}
	})

	t.Run("real AF_UNIX PingBellhopExternalSocket positive and negative", func(t *testing.T) {
		t.Parallel()
		sockDir, err := os.MkdirTemp("/tmp", "dm-*")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "external.sock")

		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var mu sync.Mutex
		reply := "{\"ok\":true}\n"
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					raw, _ := bufio.NewReader(c).ReadBytes(0)
					frame, decErr := externalwire.DecodeFrame(raw, 1700000000)
					if decErr != nil || frame.Kind != externalwire.FrameKindPing || frame.Source != "doorman" {
						_, _ = c.Write([]byte("{\"ok\":false,\"error\":\"invalid_schema\"}\n"))
						return
					}
					mu.Lock()
					r := reply
					mu.Unlock()
					_, _ = c.Write([]byte(r))
				}(conn)
			}
		}()

		if err := PingBellhopExternalSocket(context.Background(), sockPath); err != nil {
			t.Fatalf("PingBellhopExternalSocket positive failed: %v", err)
		}

		mu.Lock()
		reply = "{\"ok\":false,\"error\":\"source_limit\"}\n"
		mu.Unlock()
		if err := PingBellhopExternalSocket(context.Background(), sockPath); err == nil || !strings.Contains(err.Error(), "source_limit") {
			t.Fatalf("expected source_limit rejection error, got %v", err)
		}

		// Unexpected snapshot ACK for ping produces clear error rather than empty rejection reason.
		mu.Lock()
		reply = "{\"ok\":true,\"accepted\":0}\n"
		mu.Unlock()
		if err := PingBellhopExternalSocket(context.Background(), sockPath); err == nil || !strings.Contains(err.Error(), "unexpected snapshot ack") {
			t.Fatalf("expected unexpected snapshot ack error, got %v", err)
		}

		// Malformed ACK line rejected.
		mu.Lock()
		reply = "not-json\n"
		mu.Unlock()
		if err := PingBellhopExternalSocket(context.Background(), sockPath); err == nil {
			t.Fatal("expected error on malformed ACK")
		}

		// Oversized ACK without newline is bounded at MaxAckBytes+1 and rejected.
		mu.Lock()
		reply = strings.Repeat("a", externalwire.MaxAckBytes+200)
		mu.Unlock()
		if err := PingBellhopExternalSocket(context.Background(), sockPath); err == nil {
			t.Fatal("expected error on oversized ACK exceeding MaxAckBytes")
		}

		// EOF without newline rejected.
		mu.Lock()
		reply = ""
		mu.Unlock()
		if err := PingBellhopExternalSocket(context.Background(), sockPath); err == nil {
			t.Fatal("expected error on EOF without ACK")
		}

		// Nonexistent socket fails cleanly.
		if err := PingBellhopExternalSocket(context.Background(), filepath.Join(sockDir, "missing.sock")); err == nil {
			t.Fatal("expected error dialing nonexistent socket")
		}

		// Context with tighter deadline still works cleanly.
		mu.Lock()
		reply = "{\"ok\":true}\n"
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := PingBellhopExternalSocket(ctx, sockPath); err != nil {
			t.Fatalf("PingBellhopExternalSocket with ctx deadline: %v", err)
		}
	})
}

func TestVersionHelpDefaultsAndStageBWithholding(t *testing.T) {
	t.Parallel()

	t.Run("version and help commands", func(t *testing.T) {
		t.Parallel()
		deps := makeTestDeps(t, t.TempDir(), newFakeClock(1700000000), &fakeFetcher{})
		for _, tc := range []struct {
			args     []string
			wantCode int
			wantOut  string
		}{
			{[]string{"version"}, ExitOK, "doorman 0.1.0-test"},
			{[]string{"--version"}, ExitOK, "doorman 0.1.0-test"},
			{[]string{"version", "extra"}, ExitPolicyError, ""},
			{[]string{"help"}, ExitOK, "Usage: doorman <command>"},
			{[]string{"--help"}, ExitOK, "Usage: doorman <command>"},
			{[]string{"help", "extra"}, ExitPolicyError, ""},
		} {
			var out, errBuf bytes.Buffer
			got := Run(tc.args, &out, &errBuf, deps)
			if got != tc.wantCode {
				t.Errorf("args %v: got %d, want %d", tc.args, got, tc.wantCode)
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("args %v: stdout %q missing %q", tc.args, out.String(), tc.wantOut)
			}
		}
	})

	t.Run("DefaultDependencies and realClock", func(t *testing.T) {
		t.Parallel()
		def := DefaultDependencies("1.0.0-test")
		if def.AmbientEnv() == nil {
			t.Error("AmbientEnv returned nil")
		}
		home := t.TempDir()
		supportDir, err := ghexec.EnsureSupportDir(home)
		if err != nil {
			t.Fatalf("EnsureSupportDir: %v", err)
		}
		bs, err := budget.NewStore(supportDir, config.DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		fetcher, closeFetcher, err := def.FetcherFactory(FetcherOptions{HomeDir: home, SupportDir: supportDir, Budget: bs})
		if err != nil || fetcher == nil {
			t.Fatalf("FetcherFactory: (%v, %v)", fetcher, err)
		}
		if closeFetcher != nil {
			closeFetcher()
		}
		if runner, bin, closeGH, err := def.GHRunnerFactory(home, supportDir); err == nil {
			if runner == nil || bin == "" {
				t.Error("GHRunnerFactory returned nil runner or empty bin")
			}
			if closeGH != nil {
				closeGH()
			}
		}
		// OriginResolver on non-git temp dir fails cleanly with ErrInvalidRepo.
		if _, _, _, err := def.OriginResolver(context.Background(), t.TempDir()); err == nil {
			t.Error("expected OriginResolver to fail on non-git dir")
		}

		rc := realClock{}
		if rc.Now().IsZero() {
			t.Error("realClock.Now returned zero")
		}
		if err := rc.Sleep(context.Background(), 0); err != nil {
			t.Errorf("realClock.Sleep(0): %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := rc.Sleep(ctx, time.Second); !errors.Is(err, context.Canceled) {
			t.Errorf("realClock.Sleep cancelled got %v", err)
		}
		if err := rc.Sleep(context.Background(), time.Millisecond); err != nil {
			t.Errorf("realClock.Sleep(1ms): %v", err)
		}
	})

	t.Run("wait Stage B fail_fast_review=false withholds then recovers on same-head rerun", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		// Write user config with grace=0, settle=0, fail_fast_review=false.
		cfgDir := config.DefaultConfigDir(home)
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		cfgJSON := `{"schema":"doorman.config.v1","grace_after_push_seconds":0,"settle_window_seconds":0,"hosts":{"github.com":{"checks":{"fail_fast_review":false}}}}`
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		poll := 0
		ff := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				poll++
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					if poll == 1 {
						// One failed check + one still running check -> Stage B withholds!
						s.HeadCommit.CheckRuns = []eval.CheckRun{
							{ID: "CR_1", Name: "CI / test", Status: "COMPLETED", Conclusion: "FAILURE", CheckSuiteID: "CS_1"},
							{ID: "CR_2", Name: "CI / lint", Status: "IN_PROGRESS", Conclusion: "", CheckSuiteID: "CS_1"},
						}
					} else {
						// Same-head rerun succeeds!
						s.HeadCommit.CheckRuns = []eval.CheckRun{
							{ID: "CR_1b", Name: "CI / test", Status: "COMPLETED", Conclusion: "SUCCESS", CheckSuiteID: "CS_1"},
							{ID: "CR_2", Name: "CI / lint", Status: "COMPLETED", Conclusion: "SUCCESS", CheckSuiteID: "CS_1"},
						}
					}
				}), nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{
			"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "3m",
		}, &stdout, &stderr, makeTestDeps(t, home, newFakeClock(1700000000), ff))
		if code != ExitOK {
			t.Fatalf("expected recovery exit 0, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if ff.FetchCalls() != 2 {
			t.Fatalf("expected 2 polls (withhold then recover), got %d", ff.FetchCalls())
		}
	})

	t.Run("wait handles rate limit error auth error and permanent Stage A incomplete", func(t *testing.T) {
		t.Parallel()
		// Auth error exits 20 immediately.
		home1 := t.TempDir()
		ffAuth := &fakeFetcher{
			fetchPRFn: func(_ context.Context, _ github.FetchRequest) (github.FetchResult, error) {
				return github.FetchResult{}, budget.ErrAuthOrNotFound
			},
		}
		var out1, err1 bytes.Buffer
		if code := Run([]string{"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review"}, &out1, &err1, makeTestDeps(t, home1, newFakeClock(1700000000), ffAuth)); code != ExitPolicyError {
			t.Fatalf("auth error got %d, want 20", code)
		}

		// Permanent Stage A incomplete_snapshot exits 19 on first poll.
		home2 := t.TempDir()
		ffInc := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.ViewerPermission = "WRITE"
					s.BaseRef.BranchProtectionRule = nil
				}), nil
			},
		}
		var out2, err2 bytes.Buffer
		if code := Run([]string{"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review"}, &out2, &err2, makeTestDeps(t, home2, newFakeClock(1700000000), ffInc)); code != ExitIncompleteSnapshot {
			t.Fatalf("permanent Stage A incomplete got %d, want 19", code)
		}
		if ffInc.FetchCalls() != 1 {
			t.Fatalf("expected 1 poll on permanent Stage A incomplete, got %d", ffInc.FetchCalls())
		}

		// Doctor failure paths: bad config, missing gh, graphql failure, repo probe failure.
		home3 := t.TempDir()
		cfgDir := config.DefaultConfigDir(home3)
		_ = os.MkdirAll(cfgDir, 0o700)
		_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"schema":"wrong"}`), 0o600)
		depsBad := makeTestDeps(t, home3, newFakeClock(1700000000), &fakeFetcher{
			probeViewerFn: func(_ context.Context, _ string) (github.ViewerProbeResult, error) {
				return github.ViewerProbeResult{}, budget.ErrAuthOrNotFound
			},
			doctorRepoFn: func(_ context.Context, _ github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
				return github.DoctorProbeResult{}, budget.ErrAuthOrNotFound
			},
		})
		depsBad.GHRunnerFactory = func(string, string) (ghexec.Runner, string, func(), error) {
			return nil, "", nil, ghexec.ErrGHNotFound
		}
		var out3, err3 bytes.Buffer
		if code := Run([]string{"doctor", "--repo", "owner/repo", "--json"}, &out3, &err3, depsBad); code != ExitPolicyError {
			t.Fatalf("doctor bad config + missing gh got %d, want 20", code)
		}
	})
}

func TestWaitRejectsBadInput(t *testing.T) {
	t.Parallel()

	good := []string{"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review"}
	cases := []struct {
		name  string
		extra []string
		deps  func(*Dependencies)
		want  string
	}{
		{name: "positional argument", extra: []string{"extra"}, want: "positional"},
		{name: "host", extra: []string{"--host", "example.com"}, want: "host"},
		{name: "repo id", extra: []string{"--repo-id", "abc"}, want: "repo-id"},
		{name: "pr", extra: []string{"--pr", "0"}, want: "--pr"},
		{name: "head", extra: []string{"--head", "abc"}, want: "--head"},
		{name: "phase", extra: []string{"--phase", "later"}, want: "phase"},
		{name: "timeout", extra: []string{"--timeout", "-1s"}, want: "--timeout"},
		{name: "base", extra: []string{"--base", "release"}, want: "release"},
		{name: "repo", extra: []string{"--repo", "nope"}, want: "OWNER/REPO"},
		{name: "config", extra: []string{"--config", "relative.json"}, want: "config"},
		{name: "home", want: "home directory", deps: func(d *Dependencies) {
			d.HomeDir = func() (string, error) { return "", errors.New("no home") }
		}},
		{name: "fetcher", want: "no fetcher", deps: func(d *Dependencies) {
			d.FetcherFactory = func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
				return nil, nil, errors.New("no fetcher")
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ff := &fakeFetcher{}
			deps := makeTestDeps(t, t.TempDir(), newFakeClock(1700000000), ff)
			if tc.deps != nil {
				tc.deps(&deps)
			}
			var stdout, stderr bytes.Buffer
			args := append(append([]string{}, good...), tc.extra...)
			if code := Run(args, &stdout, &stderr, deps); code != ExitPolicyError {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, ExitPolicyError, stderr.String())
			}
			if stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stdout = %q, stderr = %q, want %q on stderr", stdout.String(), stderr.String(), tc.want)
			}
			if ff.FetchCalls() != 0 {
				t.Errorf("fetches = %d, want 0", ff.FetchCalls())
			}
		})
	}
}

func TestWaitWaitsOutRefusedPolls(t *testing.T) {
	t.Parallel()

	const start = int64(1700000000)
	limited := func(after int64) error {
		return &github.RateLimitedError{NextAllowedAtUnix: start + after, Reason: "http_429"}
	}
	partial := func(s *eval.PRSnapshot) {
		s.Complete, s.IncompleteReasons = false, []string{"partial"}
	}
	closed := func(s *eval.PRSnapshot) { s.State = "CLOSED" }

	type poll struct {
		err error
		mut func(*eval.PRSnapshot)
	}
	cases := []struct {
		name     string
		cooldown int64
		polls    []poll
		args     []string
		code     int
		sleeps   []time.Duration
	}{
		{name: "cool-down then a poll", cooldown: 40, polls: []poll{{mut: closed}}, code: eval.ExitClosed, sleeps: []time.Duration{40 * time.Second}},
		{name: "cool-down past the time-out", cooldown: 600, code: ExitTimeout, sleeps: []time.Duration{2 * time.Minute}},
		{name: "rate limited then a poll", polls: []poll{{err: limited(50)}, {mut: closed}}, code: eval.ExitClosed, sleeps: []time.Duration{50 * time.Second}},
		{name: "rate limited past the time-out", polls: []poll{{err: limited(600)}}, code: ExitTimeout, sleeps: []time.Duration{2 * time.Minute}},
		{name: "rate limited with no target", polls: []poll{{err: limited(0)}}, args: []string{"--timeout", "20s"}, code: ExitTimeout, sleeps: []time.Duration{20 * time.Second}},
		{name: "incomplete too often", polls: []poll{{mut: partial}}, args: []string{"--timeout", "10m"}, code: ExitIncompleteSnapshot, sleeps: []time.Duration{30 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}},
		{name: "incomplete until the time-out", polls: []poll{{mut: partial}}, args: []string{"--timeout", "45s"}, code: ExitTimeout, sleeps: []time.Duration{30 * time.Second, 15 * time.Second}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			clk := newFakeClock(start)
			if tc.cooldown > 0 {
				if _, err := waitBudget(t, home).RecordCooldown(start+tc.cooldown, "http_429", start); err != nil {
					t.Fatalf("RecordCooldown: %v", err)
				}
			}
			calls := 0
			ff := &fakeFetcher{fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				next := tc.polls[min(calls, len(tc.polls)-1)]
				calls++
				if next.err != nil {
					return github.FetchResult{}, next.err
				}
				return makeGreenFetchResult(t, req, next.mut), nil
			}}
			args := append([]string{
				"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "2m",
			}, tc.args...)
			var stdout, stderr bytes.Buffer
			if code := Run(args, &stdout, &stderr, makeTestDeps(t, home, clk, ff)); code != tc.code {
				t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", code, tc.code, stdout.String(), stderr.String())
			}
			if !slices.Equal(clk.sleeps, tc.sleeps) {
				t.Errorf("sleeps = %v, want %v", clk.sleeps, tc.sleeps)
			}
		})
	}

	t.Run("a signal ends a cool-down sleep", func(t *testing.T) {
		t.Parallel()
		for _, cooldown := range []int64{40, 600} {
			home := t.TempDir()
			if _, err := waitBudget(t, home).RecordCooldown(start+cooldown, "http_429", start); err != nil {
				t.Fatalf("RecordCooldown: %v", err)
			}
			signals := make(chan os.Signal, 1)
			clk := &scriptClock{t: t, now: time.Unix(start, 0).UTC(), steps: []clockStep{{
				at: time.Second,
				run: func() bool {
					signals <- syscall.SIGINT
					return true
				},
			}}}
			deps := makeTestDeps(t, home, clk, &fakeFetcher{})
			deps.SignalCh = signals
			var stdout, stderr bytes.Buffer
			code := Run([]string{"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "2m"}, &stdout, &stderr, deps)
			if code != ExitSIGINT || stdout.Len() != 0 {
				t.Errorf("cool-down %ds: exit = %d, stdout = %q", cooldown, code, stdout.String())
			}
		}
	})

	t.Run("an unreadable cool-down file stops the wait", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if err := os.Symlink(filepath.Join(home, "elsewhere"), waitBudget(t, home).BudgetPath()); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		ff := &fakeFetcher{}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review"}, &stdout, &stderr, makeTestDeps(t, home, newFakeClock(start), ff))
		if code != ExitPolicyError || ff.FetchCalls() != 0 {
			t.Errorf("exit = %d, fetches = %d (stderr=%q)", code, ff.FetchCalls(), stderr.String())
		}
	})
}

func waitBudget(t *testing.T, home string) *budget.Store {
	t.Helper()
	supportDir, err := ghexec.EnsureSupportDir(home)
	if err != nil {
		t.Fatalf("EnsureSupportDir: %v", err)
	}
	store, err := budget.NewStore(supportDir, config.DefaultHost)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

func TestComputePollInterval(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		poll      config.PollConfig
		unchanged int64
		random    float64
		want      time.Duration
	}{
		{"default base", config.PollConfig{}, 0, 0.5, 30 * time.Second},
		{"backed off", config.PollConfig{MinIntervalSeconds: 30, BackoffAfterUnchanged: 5, BackoffIntervalSeconds: 60}, 5, 0.5, time.Minute},
		{"not yet backed off", config.PollConfig{MinIntervalSeconds: 30, BackoffAfterUnchanged: 5, BackoffIntervalSeconds: 60}, 4, 0.5, 30 * time.Second},
		{"base over the maximum", config.PollConfig{MinIntervalSeconds: 60, MaxIntervalSeconds: 40}, 0, 0.5, 40 * time.Second},
		{"jitter over the maximum", config.PollConfig{MinIntervalSeconds: 40, MaxIntervalSeconds: 40}, 0, 1, 40 * time.Second},
		{"random below range", config.PollConfig{MinIntervalSeconds: 10}, 0, -1, 8 * time.Second},
		{"random above range", config.PollConfig{MinIntervalSeconds: 10}, 0, 2, 12 * time.Second},
		{"at least a second", config.PollConfig{MinIntervalSeconds: 1}, 0, 0, time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := computePollInterval(tc.poll, tc.unchanged, tc.random); got != tc.want {
				t.Errorf("interval = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdateCommentHighWater(t *testing.T) {
	t.Parallel()

	policy := config.HostPolicy{Reviewers: []config.ReviewerRule{
		{Name: "other", Mode: "native_review"},
		{Name: "score", Mode: config.ReviewerModeCommentScore, ActorType: "Bot", DatabaseID: 7},
	}}
	scorer := &eval.Actor{TypeName: "Bot", DatabaseID: 7}
	comment := func(id uint64, created int64, author *eval.Actor) eval.IssueComment {
		return eval.IssueComment{FullDatabaseID: id, CreatedAtUnix: created, Author: author}
	}
	hw := map[string]eval.CommentHighWater{}

	updateCommentHighWater(hw, cliHeadOID, policy, eval.PRSnapshot{IssueComments: []eval.IssueComment{
		comment(9, 90, nil), comment(8, 80, &eval.Actor{TypeName: "User", DatabaseID: 7}),
	}})
	if len(hw) != 0 {
		t.Fatalf("others' comments were recorded: %+v", hw)
	}

	updateCommentHighWater(hw, cliHeadOID, policy, eval.PRSnapshot{IssueComments: []eval.IssueComment{
		comment(5, 50, scorer), comment(3, 30, scorer),
	}})
	want := eval.CommentHighWater{ExpectedHead: cliHeadOID, MaxSeenFullDatabaseID: 5, MaxSeenCommentCreatedAtUnix: 50}
	if len(hw) != 1 || hw["score"] != want {
		t.Fatalf("high water = %+v, want %+v", hw, want)
	}

	updateCommentHighWater(hw, cliOtherOID, policy, eval.PRSnapshot{IssueComments: []eval.IssueComment{comment(2, 20, scorer)}})
	want = eval.CommentHighWater{ExpectedHead: cliOtherOID, MaxSeenFullDatabaseID: 2, MaxSeenCommentCreatedAtUnix: 20}
	if hw["score"] != want {
		t.Errorf("high water after a new head = %+v, want %+v", hw["score"], want)
	}
}
