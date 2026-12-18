package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
)

func batchSlotJSON(repoID uint64, repoName string, state, baseRef, baseOID, headOID string, hasNextReviews bool) string {
	mergeCommit := "null"
	if state == "MERGED" {
		mergeCommit = fmt.Sprintf(`{"oid":"%s"}`, testMergeOID)
	}
	endCursor := "null"
	if hasNextReviews {
		endCursor = `"CUR_REV_1"`
	}
	return fmt.Sprintf(`{
		"fullDatabaseId":"%d",
		"nameWithOwner":"%s",
		"isArchived":false,
		"viewerPermission":"ADMIN",
		"headObj":{
			"__typename":"Commit",
			"oid":"%s",
			"committedDate":"2026-12-17T05:00:00Z",
			"checkSuites":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]},
			"statusCheckRollup":{"state":"SUCCESS","contexts":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]}}
		},
		"pullRequest":{
			"state":"%s",
			"isDraft":false,
			"updatedAt":"2026-12-17T05:00:00Z",
			"baseRefName":"%s",
			"baseRefOid":"%s",
			"headRefOid":"%s",
			"mergeable":"MERGEABLE",
			"mergeStateStatus":"CLEAN",
			"reviewDecision":"APPROVED",
			"mergeCommit":%s,
			"isInMergeQueue":false,
			"mergeQueueEntry":null,
			"autoMergeRequest":null,
			"author":{"__typename":"User","login":"alice","databaseId":101},
			"potentialMergeCommit":null,
			"baseRef":{
				"branchProtectionRule":{"requiresStatusChecks":false,"requiredStatusChecks":[],"requiredStatusCheckContexts":[]},
				"rules":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]}
			},
			"reviews":{"pageInfo":{"hasNextPage":%v,"endCursor":%s},"nodes":[]},
			"latestOpinionatedReviews":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]},
			"reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]},
			"labels":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]},
			"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]}
		}
	}`, repoID, repoName, headOID, state, baseRef, baseOID, headOID, mergeCommit, hasNextReviews, endCursor)
}

func makeBatchReq(t *testing.T, pr int, repoID uint64) BatchFetchRequest {
	t.Helper()
	req := defaultReq(t)
	req.PR = pr
	req.ExpectedRepoID = repoID
	return BatchFetchRequest{
		Key:     fmt.Sprintf("gh:repo:%d:pr:%d", repoID, pr),
		Request: req,
	}
}

func emptyTreeResponse() []byte {
	return httpInclude(200, nil, `{"data":{"repository":{"object":{"__typename":"Commit","tree":{"entries":[]}}}}}`)
}

func TestFetchBatchPRSnapshotsTenWatchesSingleCall(t *testing.T) {
	var batchCalls int
	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			_, op, fStr, fInt, _ := parseArgs(args)
			switch op {
			case "BatchPR":
				batchCalls++
				if fInt["pageSize"] != "100" {
					t.Errorf("pageSize = %q, want 100", fInt["pageSize"])
				}
				var parts []string
				parts = append(parts, `"rateLimit":{"cost":1,"remaining":4999,"resetAt":"2026-12-17T06:00:00Z"}`)
				for i := 0; i < 10; i++ {
					pr, _ := strconv.Atoi(fInt[fmt.Sprintf("pr%d", i)])
					slot := batchSlotJSON(1000+uint64(pr), "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
					parts = append(parts, fmt.Sprintf(`"p%d":%s`, i, slot))
				}
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{`+strings.Join(parts, ",")+`}}`)}, nil
			case "CommitPolicyEntry":
				_ = fStr
				return ghexec.Result{Stdout: emptyTreeResponse()}, nil
			default:
				return ghexec.Result{}, fmt.Errorf("unexpected op %q", op)
			}
		},
	}

	client := NewClient(ClientOptions{
		Runner: runner,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})

	reqs := make([]BatchFetchRequest, 10)
	for i := 0; i < 10; i++ {
		reqs[i] = makeBatchReq(t, i+1, 1000+uint64(i+1))
	}

	results, err := client.FetchBatchPRSnapshots(context.Background(), reqs)
	if err != nil {
		t.Fatalf("FetchBatchPRSnapshots: %v", err)
	}
	if batchCalls != 1 {
		t.Fatalf("BatchPR calls = %d, want 1", batchCalls)
	}
	if len(results) != 10 {
		t.Fatalf("len(results) = %d, want 10", len(results))
	}
	for _, r := range reqs {
		got := results[r.Key]
		if got.Err != nil {
			t.Errorf("slot %s err = %v", r.Key, got.Err)
		}
		if got.Result.Snapshot.PRNumber != r.Request.PR || !got.Result.Step2Ran {
			t.Errorf("slot %s mismatch: pr=%d step2=%v", r.Key, got.Result.Snapshot.PRNumber, got.Result.Step2Ran)
		}
	}
}

func TestFetchBatchPRSnapshotsOversizeHalvingAndPageSizeStepping(t *testing.T) {
	var mu sync.Mutex
	var seenBatchSizes []int
	var seenSinglePageSizes []int

	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			_, op, _, fInt, _ := parseArgs(args)
			switch op {
			case "BatchPR":
				count := 0
				for k := range fInt {
					if strings.HasPrefix(k, "pr") {
						count++
					}
				}
				pageSize, _ := strconv.Atoi(fInt["pageSize"])
				mu.Lock()
				seenBatchSizes = append(seenBatchSizes, count)
				if count == 1 {
					seenSinglePageSizes = append(seenSinglePageSizes, pageSize)
				}
				mu.Unlock()

				// Force halving 10 -> 5 -> 2 -> 1, and for PR #1 force pageSize 100 -> 25 -> 10.
				if count > 1 {
					return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
				}
				pr, _ := strconv.Atoi(fInt["pr0"])
				if pr == 1 && pageSize > 10 {
					return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
				}
				// For PR #10, stay oversize even at pageSize 10 to verify permanent incomplete.
				if pr == 10 {
					return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
				}
				slot := batchSlotJSON(2000+uint64(pr), "owner/repo", "MERGED", "main", testBaseOID, testHeadOID, false)
				return ghexec.Result{Stdout: httpInclude(200, nil, fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4900,"resetAt":"2026-12-17T06:00:00Z"},"p0":%s}}`, slot))}, nil
			default:
				return ghexec.Result{}, fmt.Errorf("unexpected op %q", op)
			}
		},
	}

	client := NewClient(ClientOptions{
		Runner: runner,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})

	reqs := make([]BatchFetchRequest, 10)
	for i := 0; i < 10; i++ {
		reqs[i] = makeBatchReq(t, i+1, 2000+uint64(i+1))
	}

	results, err := client.FetchBatchPRSnapshots(context.Background(), reqs)
	if err != nil {
		t.Fatalf("FetchBatchPRSnapshots: %v", err)
	}

	// Verify 10 -> 5 -> 2 -> 1 halving occurred in order.
	wantPrefix := []int{10, 5, 2, 1}
	if len(seenBatchSizes) < len(wantPrefix) {
		t.Fatalf("seenBatchSizes = %v, too short", seenBatchSizes)
	}
	for i, w := range wantPrefix {
		if seenBatchSizes[i] != w {
			t.Fatalf("seenBatchSizes[:4] = %v, want %v", seenBatchSizes[:4], wantPrefix)
		}
	}
	// Verify PR #1 stepped 100 -> 25 -> 10.
	if len(seenSinglePageSizes) < 3 || seenSinglePageSizes[0] != 100 || seenSinglePageSizes[1] != 25 || seenSinglePageSizes[2] != 10 {
		t.Fatalf("seenSinglePageSizes prefix = %v, want [100 25 10 ...]", seenSinglePageSizes)
	}
	// PR #1..9 succeeded; PR #10 failed permanently with gh_response_oversize.
	for i := 0; i < 9; i++ {
		if results[reqs[i].Key].Err != nil {
			t.Errorf("PR #%d unexpected err: %v", i+1, results[reqs[i].Key].Err)
		}
	}
	var inc *IncompleteError
	if !errors.As(results[reqs[9].Key].Err, &inc) || !inc.Permanent || inc.Reason != "gh_response_oversize" {
		t.Fatalf("PR #10 err = %v, want permanent gh_response_oversize", results[reqs[9].Key].Err)
	}
}

func TestFetchBatchPRSnapshotsAliasErrorsAndFallbacks(t *testing.T) {
	var singlePRCalls int
	var issueCommentCalls int

	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			_, op, fStr, fInt, _ := parseArgs(args)
			switch op {
			case "BatchPR":
				p0 := batchSlotJSON(1001, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
				p2 := batchSlotJSON(1003, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, true)
				p3 := batchSlotJSON(9999, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false) // repo_id mismatch
				p4 := batchSlotJSON(1005, "owner/repo", "OPEN", "evil-base", testBaseOID, testHeadOID, false)
				body := fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4500,"resetAt":"2026-12-17T06:00:00Z"},"p0":%s,"p1":null,"p2":%s,"p3":%s,"p4":%s},"errors":[{"type":"NOT_FOUND","path":["p1"],"message":"Could not resolve to a Repository"}]}`,
					p0, p2, p3, p4)
				return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
			case "SinglePR":
				singlePRCalls++
				pr, _ := strconv.Atoi(fInt["pr"])
				slot := batchSlotJSON(1000+uint64(pr), "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
				return ghexec.Result{Stdout: httpInclude(200, nil, fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4499,"resetAt":"2026-12-17T06:00:00Z"},"repository":%s}}`, slot))}, nil
			case "CommitPolicyEntry":
				_ = fStr
				return ghexec.Result{Stdout: emptyTreeResponse()}, nil
			case "IssueComments":
				issueCommentCalls++
				body := fmt.Sprintf(`{"data":{"repository":{"fullDatabaseId":"1001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"%s","headRefOid":"%s","comments":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[]}}}}}`, testBaseOID, testHeadOID)
				return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
			default:
				return ghexec.Result{}, fmt.Errorf("unexpected op %q", op)
			}
		},
	}

	client := NewClient(ClientOptions{
		Runner: runner,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})

	// p0 has comment_score reviewer -> falls back to FetchPRSnapshot for IssueComments + 2-pass confirmation.
	r0 := makeBatchReq(t, 1, 1001)
	hp := r0.Request.UserConfig.Hosts[config.DefaultHost]
	hp.Reviewers = []config.ReviewerRule{{
		Name:            "score-bot",
		Mode:            config.ReviewerModeCommentScore,
		ActorType:       config.ActorTypeBot,
		DatabaseID:      777,
		ScoreBlockRegex: `sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)`,
		MinScore:        80,
	}}
	r0.Request.UserConfig.Hosts[config.DefaultHost] = hp
	r0.Request.Phase = eval.PhaseReview

	r1 := makeBatchReq(t, 2, 1002) // NOT_FOUND alias error
	r2 := makeBatchReq(t, 3, 1003) // hasNextPage -> SinglePR fallback
	r3 := makeBatchReq(t, 4, 1004) // repo_id mismatch (got 9999)
	r4 := makeBatchReq(t, 5, 1005) // unauthorized base branch

	results, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r0, r1, r2, r3, r4})
	if err != nil {
		t.Fatalf("FetchBatchPRSnapshots: %v", err)
	}
	if results[r0.Key].Err != nil || !results[r0.Key].Result.IssueCommentsFetched {
		t.Fatalf("r0 expected IssueCommentsFetched via fallback, got res=%+v err=%v", results[r0.Key].Result, results[r0.Key].Err)
	}
	if !errors.Is(results[r1.Key].Err, budget.ErrAuthOrNotFound) {
		t.Fatalf("r1 err = %v, want ErrAuthOrNotFound", results[r1.Key].Err)
	}
	if results[r2.Key].Err != nil || singlePRCalls < 2 || issueCommentCalls < 1 {
		t.Fatalf("r2 fallback mismatch: err=%v singlePRCalls=%d issueCommentCalls=%d", results[r2.Key].Err, singlePRCalls, issueCommentCalls)
	}
	if !errors.Is(results[r3.Key].Err, ErrRepoIDMismatch) {
		t.Fatalf("r3 err = %v, want ErrRepoIDMismatch", results[r3.Key].Err)
	}
	if !errors.Is(results[r4.Key].Err, ErrUnauthorizedBaseBranch) {
		t.Fatalf("r4 err = %v, want ErrUnauthorizedBaseBranch", results[r4.Key].Err)
	}
}

func TestFetchBatchPRSnapshotsValidationAndRateLimit(t *testing.T) {
	supportDir := t.TempDir()
	bStore, err := budget.NewStore(supportDir, config.DefaultHost)
	if err != nil {
		t.Fatalf("budget.NewStore: %v", err)
	}

	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			return ghexec.Result{
				Stdout: httpInclude(200, nil, `{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`),
			}, nil
		},
	}

	client := NewClient(ClientOptions{
		Runner: runner,
		Budget: bStore,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})

	// Empty batch returns empty map without hitting runner.
	if empty, err := client.FetchBatchPRSnapshots(context.Background(), nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty batch = (%v, %v)", empty, err)
	}
	// Duplicate or empty keys rejected.
	r1 := makeBatchReq(t, 1, 1001)
	if _, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{{Key: "", Request: r1.Request}}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("empty key err = %v, want ErrInvalidConfig", err)
	}
	if _, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r1, r1}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("dup key err = %v, want ErrInvalidConfig", err)
	}

	// Rate limited batch returns RateLimitedError and persists cooldown.
	_, err = client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r1})
	if !errors.Is(err, budget.ErrRateLimited) {
		t.Fatalf("rate-limited batch err = %v, want ErrRateLimited", err)
	}
	_, active, cErr := bStore.CheckCooldown(1700000000)
	if cErr != nil || !active {
		t.Fatalf("expected active cooldown after rate-limited batch, active=%v err=%v", active, cErr)
	}

	// RunnerStats safely returns empty Stats for non-supervisor runner.
	if stats := client.RunnerStats(); len(stats.ActivePIDs) != 0 {
		t.Fatalf("unexpected RunnerStats: %+v", stats)
	}

	// RunnerStats delegates when the runner exposes Stats().
	statsRunner := &fakeStatsRunner{stats: ghexec.Stats{ActiveGHSlots: 1, ActivePIDs: []int{4321}}}
	statsClient := NewClient(ClientOptions{Runner: statsRunner})
	if got := statsClient.RunnerStats(); got.ActiveGHSlots != 1 || len(got.ActivePIDs) != 1 || got.ActivePIDs[0] != 4321 {
		t.Fatalf("RunnerStats mismatch: %+v", got)
	}

	// Invalid individual target records per-item error without aborting other valid slots.
	badReq := makeBatchReq(t, 2, 1002)
	badReq.Request.Host = "evil.example"
	badPR := makeBatchReq(t, 0, 1003)
	badHead := makeBatchReq(t, 4, 1004)
	badHead.Request.ExpectedHead = "not-hex"
	out, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{badReq, badPR, badHead})
	if err != nil {
		t.Fatalf("invalid targets only should not return batch err: %v", err)
	}
	for _, k := range []string{badReq.Key, badPR.Key, badHead.Key} {
		if !errors.Is(out[k].Err, config.ErrInvalidConfig) {
			t.Errorf("slot %s err = %v, want ErrInvalidConfig", k, out[k].Err)
		}
	}

	// Rate limit during Step-2 policy resolution aborts the batch immediately.
	step2RLRunner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			_, op, _, _, _ := parseArgs(args)
			if op == "BatchPR" {
				slot := batchSlotJSON(5001, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
				return ghexec.Result{Stdout: httpInclude(200, nil, fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4000,"resetAt":"2026-12-17T06:00:00Z"},"p0":%s}}`, slot))}, nil
			}
			return ghexec.Result{Stdout: httpInclude(429, map[string]string{"Retry-After": "60"}, `{"message":"secondary rate limit"}`)}, nil
		},
	}
	step2Client := NewClient(ClientOptions{
		Runner: step2RLRunner,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	if _, err := step2Client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{makeBatchReq(t, 1, 5001)}); !errors.Is(err, budget.ErrRateLimited) {
		t.Fatalf("Step-2 rate limit err = %v, want ErrRateLimited", err)
	}

	// Ensure JSON validity of test helper.
	if !json.Valid([]byte(batchSlotJSON(1, "a/b", "OPEN", "main", testBaseOID, testHeadOID, false))) {
		t.Fatal("batchSlotJSON produced invalid JSON")
	}
}

type fakeStatsRunner struct {
	stats ghexec.Stats
}

func (r *fakeStatsRunner) Run(_ context.Context, _ []string) (ghexec.Result, error) {
	return ghexec.Result{}, nil
}

func (r *fakeStatsRunner) Stats() ghexec.Stats {
	return r.stats
}

func TestFetchBatchPRSnapshotsMixedAuthAndUntypedRateLimitPersistsCooldown(t *testing.T) {
	supportDir := t.TempDir()
	bStore, err := budget.NewStore(supportDir, config.DefaultHost)
	if err != nil {
		t.Fatalf("budget.NewStore: %v", err)
	}

	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			body := `{"data":{"p0":null,"p1":null},"errors":[` +
				`{"type":"NOT_FOUND","path":["p0"],"message":"Could not resolve to a Repository"},` +
				`{"type":"","path":["p1"],"message":"You have exceeded a secondary rate limit"}` +
				`]}`
			return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
		},
	}

	nowUnix := int64(1700000000)
	client := NewClient(ClientOptions{
		Runner: runner,
		Budget: bStore,
		Now:    func() time.Time { return time.Unix(nowUnix, 0).UTC() },
	})

	reqs := []BatchFetchRequest{makeBatchReq(t, 1, 1001), makeBatchReq(t, 2, 1002)}
	_, err = client.FetchBatchPRSnapshots(context.Background(), reqs)
	if !errors.Is(err, budget.ErrRateLimited) {
		t.Fatalf("mixed NOT_FOUND + secondary rate limit err = %v, want ErrRateLimited", err)
	}
	nextAllowed, active, cErr := bStore.CheckCooldown(nowUnix)
	if cErr != nil || !active || nextAllowed <= nowUnix {
		t.Fatalf("expected persisted cooldown after mixed batch rate limit, got next=%d active=%v err=%v", nextAllowed, active, cErr)
	}
}

func TestFetchBatchPRSnapshotsNullDataAndMissingSlotsAreTransient(t *testing.T) {
	nowUnix := int64(1700000000)

	t.Run("null_data_object_is_transient", func(t *testing.T) {
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":null}`)}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Now: func() time.Time { return time.Unix(nowUnix, 0).UTC() }})
		_, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{makeBatchReq(t, 1, 1001)})
		var inc *IncompleteError
		if !errors.As(err, &inc) || inc.Permanent {
			t.Fatalf("data:null err = %v, want transient IncompleteError", err)
		}
		if errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Fatalf("data:null must not map to ErrAuthOrNotFound")
		}
	})

	t.Run("missing_alias_slot_is_transient_while_explicit_null_is_not_found", func(t *testing.T) {
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				if op == "CommitPolicyEntry" {
					return ghexec.Result{Stdout: emptyTreeResponse()}, nil
				}
				// p0 is omitted from data, p1 is explicit JSON null, p2 is healthy.
				p2 := batchSlotJSON(1003, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
				body := fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4999,"resetAt":"2026-12-17T06:00:00Z"},"p1":null,"p2":%s}}`, p2)
				return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Now: func() time.Time { return time.Unix(nowUnix, 0).UTC() }})
		r0 := makeBatchReq(t, 1, 1001)
		r1 := makeBatchReq(t, 2, 1002)
		r2 := makeBatchReq(t, 3, 1003)

		results, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r0, r1, r2})
		if err != nil {
			t.Fatalf("FetchBatchPRSnapshots: %v", err)
		}

		// Missing slot p0 -> transient IncompleteError (never ErrAuthOrNotFound).
		var inc *IncompleteError
		if !errors.As(results[r0.Key].Err, &inc) || inc.Permanent || inc.Reason != "missing_batch_pr_slot" {
			t.Fatalf("missing slot p0 err = %v, want transient missing_batch_pr_slot", results[r0.Key].Err)
		}
		if errors.Is(results[r0.Key].Err, budget.ErrAuthOrNotFound) {
			t.Fatalf("missing slot p0 must not map to ErrAuthOrNotFound")
		}

		// Explicit JSON null slot p1 -> ErrAuthOrNotFound.
		if !errors.Is(results[r1.Key].Err, budget.ErrAuthOrNotFound) {
			t.Fatalf("explicit null slot p1 err = %v, want ErrAuthOrNotFound", results[r1.Key].Err)
		}

		// Healthy slot p2 -> succeeds cleanly.
		if results[r2.Key].Err != nil || results[r2.Key].Result.Snapshot.PRNumber != 3 {
			t.Fatalf("healthy slot p2 mismatch: res=%+v err=%v", results[r2.Key].Result, results[r2.Key].Err)
		}
	})
}

func TestFetchBatchPRSnapshotsMixedAliasAuthAndUnscopedTransient(t *testing.T) {
	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			body := `{"data":{"p0":null,"p1":null},"errors":[` +
				`{"type":"NOT_FOUND","path":["p0"],"message":"Could not resolve to a Repository"},` +
				`{"type":"SERVICE_UNAVAILABLE","message":"upstream timeout"}` +
				`]}`
			return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
		},
	}
	client := NewClient(ClientOptions{
		Runner: runner,
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	_, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{makeBatchReq(t, 1, 1001), makeBatchReq(t, 2, 1002)})
	if errors.Is(err, budget.ErrAuthOrNotFound) {
		t.Fatalf("mixed alias NOT_FOUND + unscoped transient leaked ErrAuthOrNotFound: %v", err)
	}
	var inc *IncompleteError
	if !errors.As(err, &inc) || inc.Permanent {
		t.Fatalf("expected transient IncompleteError, got %v", err)
	}
}

func TestGraphQLNullDataAndOmittedFieldClassification(t *testing.T) {
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	t.Run("single_pr_omitted_and_null_fields", func(t *testing.T) {
		cases := []struct {
			name     string
			body     string
			wantAuth bool
		}{
			{"data_null", `{"data":null}`, false},
			{"omitted_repo", `{"data":{}}`, false},
			{"omitted_pr", `{"data":{"repository":{"fullDatabaseId":"1001","nameWithOwner":"owner/repo"}}}`, false},
			{"explicit_null_pr", `{"data":{"repository":{"fullDatabaseId":"1001","nameWithOwner":"owner/repo","pullRequest":null}}}`, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := NewClient(ClientOptions{
					Runner: &fakeGHRunner{handler: func([]string) (ghexec.Result, error) {
						return ghexec.Result{Stdout: httpInclude(200, nil, tc.body)}, nil
					}},
					Now: nowFn,
				})
				_, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
				if tc.wantAuth {
					if !errors.Is(err, budget.ErrAuthOrNotFound) {
						t.Fatalf("%s err = %v, want ErrAuthOrNotFound", tc.name, err)
					}
				} else {
					var inc *IncompleteError
					if !errors.As(err, &inc) || inc.Permanent || errors.Is(err, budget.ErrAuthOrNotFound) {
						t.Fatalf("%s err = %v, want transient IncompleteError", tc.name, err)
					}
				}
			})
		}
	})

	t.Run("batch_slot_omitted_pr_vs_explicit_null_pr", func(t *testing.T) {
		runner := &fakeGHRunner{
			handler: func([]string) (ghexec.Result, error) {
				body := `{"data":{"p0":{"fullDatabaseId":"1001","nameWithOwner":"owner/repo"},"p1":{"fullDatabaseId":"1002","nameWithOwner":"owner/repo","pullRequest":null}}}`
				return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Now: nowFn})
		r0, r1 := makeBatchReq(t, 1, 1001), makeBatchReq(t, 2, 1002)
		res, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r0, r1})
		if err != nil {
			t.Fatalf("FetchBatchPRSnapshots: %v", err)
		}
		var inc *IncompleteError
		if !errors.As(res[r0.Key].Err, &inc) || inc.Permanent || inc.Reason != "missing_pull_request_field" {
			t.Fatalf("omitted pullRequest err = %v, want transient missing_pull_request_field", res[r0.Key].Err)
		}
		if !errors.Is(res[r1.Key].Err, budget.ErrAuthOrNotFound) {
			t.Fatalf("explicit null pullRequest err = %v, want ErrAuthOrNotFound", res[r1.Key].Err)
		}
	})

	t.Run("probes_omitted_fields_and_invalid_repo_slug", func(t *testing.T) {
		emptyObjClient := NewClient(ClientOptions{
			Runner: &fakeGHRunner{handler: func([]string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{}}`)}, nil
			}},
			Now: nowFn,
		})
		for name, err := range map[string]error{
			"ProbeViewer": func() error { _, e := emptyObjClient.ProbeViewer(context.Background(), config.DefaultHost); return e }(),
			"ResolveRepoIdentity": func() error {
				_, e := emptyObjClient.ResolveRepoIdentity(context.Background(), config.DefaultHost, "owner", "repo")
				return e
			}(),
			"TipBootstrap": func() error {
				_, e := emptyObjClient.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 1)
				return e
			}(),
		} {
			var inc *IncompleteError
			if !errors.As(err, &inc) || inc.Permanent || errors.Is(err, budget.ErrAuthOrNotFound) {
				t.Errorf("%s omitted field err = %v, want transient IncompleteError", name, err)
			}
		}

		badNameClient := NewClient(ClientOptions{
			Runner: &fakeGHRunner{handler: func([]string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"1001","nameWithOwner":"../evil","isArchived":false,"pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"`+testBaseOID+`","headRefOid":"`+testHeadOID+`"}}}}`)}, nil
			}},
			Now: nowFn,
		})
		if _, err := badNameClient.ResolveRepoIdentity(context.Background(), config.DefaultHost, "owner", "repo"); !errors.Is(err, ErrPermanentIncomplete) {
			t.Fatalf("ResolveRepoIdentity malformed nameWithOwner err = %v, want ErrPermanentIncomplete", err)
		}
		if _, err := badNameClient.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 1); !errors.Is(err, ErrPermanentIncomplete) {
			t.Fatalf("TipBootstrap malformed nameWithOwner err = %v, want ErrPermanentIncomplete", err)
		}
	})

	t.Run("batch_slot_malformed_name_with_owner_isolates_per_watch", func(t *testing.T) {
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "BatchPR":
					badSlot := batchSlotJSON(1001, ".hidden/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
					goodSlot := batchSlotJSON(1002, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
					body := fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4999,"resetAt":"2026-12-17T06:00:00Z"},"p0":%s,"p1":%s}}`, badSlot, goodSlot)
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: emptyTreeResponse()}, nil
				default:
					return ghexec.Result{}, fmt.Errorf("unexpected op %q", op)
				}
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Now: nowFn})
		r0, r1 := makeBatchReq(t, 1, 1001), makeBatchReq(t, 2, 1002)
		res, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r0, r1})
		if err != nil {
			t.Fatalf("FetchBatchPRSnapshots: %v", err)
		}
		var inc *IncompleteError
		if !errors.As(res[r0.Key].Err, &inc) || !inc.Permanent || inc.Reason != "invalid_repo_name_with_owner" {
			t.Fatalf("malformed slot err = %v, want permanent invalid_repo_name_with_owner", res[r0.Key].Err)
		}
		if res[r1.Key].Err != nil || res[r1.Key].Result.Snapshot.Repo != "owner/repo" {
			t.Fatalf("healthy sibling slot = (%+v, %v), want clean owner/repo", res[r1.Key].Result.Snapshot.Repo, res[r1.Key].Err)
		}
	})

	t.Run("batch_stepped_page_size_threads_into_single_pr_fallback", func(t *testing.T) {
		var singlePageSizes []string
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, fInt, _ := parseArgs(args)
				switch op {
				case "BatchPR":
					if fInt["pageSize"] == "100" {
						return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
					}
					slot := batchSlotJSON(1001, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, true)
					return ghexec.Result{Stdout: httpInclude(200, nil, fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4999,"resetAt":"2026-12-17T06:00:00Z"},"p0":%s}}`, slot))}, nil
				case "SinglePR":
					singlePageSizes = append(singlePageSizes, fInt["pageSize"])
					slot := batchSlotJSON(1001, "owner/repo", "OPEN", "main", testBaseOID, testHeadOID, false)
					return ghexec.Result{Stdout: httpInclude(200, nil, fmt.Sprintf(`{"data":{"rateLimit":{"cost":1,"remaining":4998,"resetAt":"2026-12-17T06:00:00Z"},"repository":%s}}`, slot))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: emptyTreeResponse()}, nil
				default:
					return ghexec.Result{}, fmt.Errorf("unexpected op %q", op)
				}
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Now: nowFn})
		r0 := makeBatchReq(t, 1, 1001)
		res, err := client.FetchBatchPRSnapshots(context.Background(), []BatchFetchRequest{r0})
		if err != nil || res[r0.Key].Err != nil {
			t.Fatalf("FetchBatchPRSnapshots: err=%v slotErr=%v", err, res[r0.Key].Err)
		}
		if len(singlePageSizes) != 1 || singlePageSizes[0] != "25" {
			t.Fatalf("expected SinglePR fallback to inherit stepped pageSize=25, got %v", singlePageSizes)
		}
	})
}
