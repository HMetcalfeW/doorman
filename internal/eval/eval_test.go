package eval

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	testBaseOID    = "0123456789abcdef0123456789abcdef01234567"
	testHeadOID    = "418b132d1615f29eb6a0815a33bafee212fccbe5"
	testOtherOID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testMergeOID   = "5555555555555555555555555555555555555555"
	testPMCOID     = "fedcba9876543210fedcba9876543210fedcba98"
	testUserSHA    = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	testObservedAt = int64(1797485400) // 2026-12-17T05:30:00Z
)

func testIntPtr(v int) *int       { return &v }
func testInt64Ptr(v int64) *int64 { return &v }

func makePolicy(t *testing.T, mutate func(*config.UserConfig)) config.EffectivePolicy {
	t.Helper()
	uc := config.DefaultUserConfig()
	if mutate != nil {
		mutate(&uc)
	}
	eff, err := config.MergeEffective(uc, testUserSHA, config.DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective failed: %v", err)
	}
	return eff
}

func makeActionsSuite(id string, wfID int64, wfName string, runNum, attempt int64, event, status, conclusion string) CheckSuite {
	return CheckSuite{
		ID:            id,
		Status:        status,
		Conclusion:    conclusion,
		CreatedAtUnix: 1700000000,
		UpdatedAtUnix: 1700000060,
		AppSlug:       "github-actions",
		AppDatabaseID: config.GitHubActionsAppID,
		WorkflowRun: &WorkflowRun{
			ID:                 "WFR_" + id,
			RunNumber:          runNum,
			RunAttempt:         attempt,
			Event:              event,
			WorkflowDatabaseID: wfID,
			WorkflowName:       wfName,
		},
	}
}

func makeActionsCheckRun(id, name string, suite CheckSuite, status, conclusion string, required bool) CheckRun {
	sCopy := suite
	return CheckRun{
		ID:              id,
		Name:            name,
		Status:          status,
		Conclusion:      conclusion,
		StartedAtUnix:   1700000010,
		CompletedAtUnix: 1700000050,
		DetailsURL:      "https://github.com/owner/repo/actions/runs/1",
		IsRequired:      required,
		CheckSuiteID:    suite.ID,
		CheckSuite:      &sCopy,
	}
}

func makeExternalCheckRun(id, name string, appID int64, status, conclusion string, started, completed int64, required bool) CheckRun {
	return CheckRun{
		ID:              id,
		Name:            name,
		Status:          status,
		Conclusion:      conclusion,
		StartedAtUnix:   started,
		CompletedAtUnix: completed,
		DetailsURL:      "https://ci.example.com/builds/42?secret=nope",
		IsRequired:      required,
		CheckSuiteID:    "CS_ext_" + id,
		CheckSuite: &CheckSuite{
			ID:            "CS_ext_" + id,
			Status:        status,
			Conclusion:    conclusion,
			AppSlug:       "external-ci",
			AppDatabaseID: appID,
		},
	}
}

func makeCleanInput(t *testing.T, phase Phase) EvalInput {
	t.Helper()
	suite := makeActionsSuite("CS_1", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "SUCCESS")
	run := makeActionsCheckRun("CR_1", "CI / test", suite, "COMPLETED", "SUCCESS", true)
	return EvalInput{
		Phase:               phase,
		ExpectedBase:        "main",
		ExpectedHead:        testHeadOID,
		HeadSource:          HeadSourcePinnedFlag,
		HeadFirstSeenAtUnix: 1700000000,
		Policy:              makePolicy(t, nil),
		Snapshot: PRSnapshot{
			Complete:         true,
			Host:             config.DefaultHost,
			RepoID:           987654321,
			Repo:             "owner/repo",
			ViewerPermission: "ADMIN",
			PRNumber:         42,
			State:            "OPEN",
			IsDraft:          false,
			BaseRefName:      "main",
			BaseRefOID:       testBaseOID,
			HeadRefOID:       testHeadOID,
			Mergeable:        "MERGEABLE",
			MergeStateStatus: "CLEAN",
			ReviewDecision:   "APPROVED",
			Author:           &Actor{TypeName: "User", Login: "author-user", DatabaseID: 1001},
			HeadCommit: &CommitChecks{
				OID:                      testHeadOID,
				CommittedAtUnix:          1700000000,
				CheckSuites:              []CheckSuite{suite},
				StatusCheckRollupPresent: true,
				CheckRuns:                []CheckRun{run},
			},
			BaseRef: &BaseRef{
				RulesComplete: true,
				BranchProtectionRule: &BranchProtection{
					RequiresStatusChecks: true,
					RequiredStatusChecks: []BranchProtectionCheck{
						{Context: "CI / test", AppSlug: "github-actions", AppDatabaseID: config.GitHubActionsAppID},
					},
				},
			},
		},
	}
}

func TestOutcomeExitCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		outcome  Outcome
		wantCode int
		wantTO   int
	}{
		{OutcomeReviewPassed, ExitOK, ExitOK},
		{OutcomeReadyToMerge, ExitOK, ExitOK},
		{OutcomePending, ExitOK, ExitTimeout},
		{OutcomeChangesRequested, ExitChangesRequested, ExitChangesRequested},
		{OutcomeCIFailed, ExitCIFailed, ExitCIFailed},
		{OutcomeConflict, ExitConflict, ExitConflict},
		{OutcomeStaleHead, ExitStaleHead, ExitStaleHead},
		{OutcomeMerged, ExitMerged, ExitMerged},
		{OutcomeMergedDifferentHead, ExitMergedDifferentHead, ExitMergedDifferentHead},
		{OutcomeClosed, ExitClosed, ExitClosed},
		{OutcomeNeedsUpdate, ExitNeedsUpdate, ExitNeedsUpdate},
		{OutcomeAwaitingHuman, ExitAwaitingHuman, ExitAwaitingHuman},
		{OutcomeIncompleteSnapshot, ExitIncompleteSnapshot, ExitIncompleteSnapshot},
		{Outcome("unknown_outcome"), ExitIncompleteSnapshot, ExitIncompleteSnapshot},
	}

	for _, tc := range cases {
		if got := tc.outcome.ExitCode(); got != tc.wantCode {
			t.Errorf("%q.ExitCode() = %d, want %d", tc.outcome, got, tc.wantCode)
		}
		if got := tc.outcome.ExitCodeWithTimeout(true); got != tc.wantTO {
			t.Errorf("%q.ExitCodeWithTimeout(true) = %d, want %d", tc.outcome, got, tc.wantTO)
		}
		if got := tc.outcome.ExitCodeWithTimeout(false); got != tc.wantCode {
			t.Errorf("%q.ExitCodeWithTimeout(false) = %d, want %d", tc.outcome, got, tc.wantCode)
		}
	}
}

func TestCheckNormalization(t *testing.T) {
	t.Parallel()

	checkCases := []struct {
		status     string
		conclusion string
		want       CheckOutcome
	}{
		{"QUEUED", "", CheckOutcomePending},
		{"IN_PROGRESS", "SUCCESS", CheckOutcomePending},
		{"COMPLETED", "", CheckOutcomePending},
		{"COMPLETED", "STALE", CheckOutcomePending},
		{"COMPLETED", "UNKNOWN_FUTURE", CheckOutcomePending},
		{"COMPLETED", "SUCCESS", CheckOutcomePassed},
		{"COMPLETED", "NEUTRAL", CheckOutcomePassed},
		{"COMPLETED", "SKIPPED", CheckOutcomePassed},
		{"COMPLETED", "FAILURE", CheckOutcomeFailed},
		{"COMPLETED", "TIMED_OUT", CheckOutcomeFailed},
		{"COMPLETED", "ACTION_REQUIRED", CheckOutcomeFailed},
		{"COMPLETED", "STARTUP_FAILURE", CheckOutcomeFailed},
		{"COMPLETED", "CANCELLED", CheckOutcomeFailed},
	}
	for _, tc := range checkCases {
		if got := NormalizeCheckSuite(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("NormalizeCheckSuite(%q,%q) = %q, want %q", tc.status, tc.conclusion, got, tc.want)
		}
		if got := NormalizeCheckRun(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("NormalizeCheckRun(%q,%q) = %q, want %q", tc.status, tc.conclusion, got, tc.want)
		}
	}

	statusCases := []struct {
		state string
		want  CheckOutcome
	}{
		{"PENDING", CheckOutcomePending},
		{"EXPECTED", CheckOutcomePending},
		{"", CheckOutcomePending},
		{"UNKNOWN", CheckOutcomePending},
		{"SUCCESS", CheckOutcomePassed},
		{"FAILURE", CheckOutcomeFailed},
		{"ERROR", CheckOutcomeFailed},
	}
	for _, tc := range statusCases {
		if got := NormalizeStatusContext(tc.state); got != tc.want {
			t.Errorf("NormalizeStatusContext(%q) = %q, want %q", tc.state, got, tc.want)
		}
	}
}

func TestRepositoryRuleTypeCoverage(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "milestone0", "repository-rule-types.json"))
	if err != nil {
		t.Fatalf("read repository-rule-types.json: %v", err)
	}
	var payload struct {
		Data struct {
			RuleTypes struct {
				EnumValues []struct {
					Name string `json:"name"`
				} `json:"enumValues"`
			} `json:"ruleTypes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal repository-rule-types.json: %v", err)
	}
	if len(payload.Data.RuleTypes.EnumValues) != 35 {
		t.Fatalf("expected 35 enum values in fixture, got %d", len(payload.Data.RuleTypes.EnumValues))
	}

	known := make(map[string]struct{})
	for _, k := range KnownRepositoryRuleTypes() {
		known[k] = struct{}{}
	}
	if len(known) != len(payload.Data.RuleTypes.EnumValues) {
		t.Fatalf("known rule type count %d != fixture count %d", len(known), len(payload.Data.RuleTypes.EnumValues))
	}

	expectedFailClosed := map[string]bool{
		"WORKFLOWS":                       true,
		"WORKFLOW_UPDATES":                true,
		"REQUIRED_WORKFLOW_STATUS_CHECKS": true,
		"CODE_SCANNING":                   true,
		"CODE_COVERAGE":                   true,
		"CODE_QUALITY":                    true,
		"COPILOT_CODE_REVIEW":             true,
		"LICENSE_COMPLIANCE_SCANNING":     true,
		"SECRET_SCANNING":                 true,
		"REQUIRED_DEPLOYMENTS":            true,
		"UNKNOWN":                         true,
	}

	for _, ev := range payload.Data.RuleTypes.EnumValues {
		if _, ok := known[ev.Name]; !ok {
			t.Errorf("fixture rule type %q is not explicitly classified in KnownRepositoryRuleTypes", ev.Name)
		}
		cls := ClassifyRepositoryRuleType(ev.Name)
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.BaseRef.Rules = []RepositoryRule{{Type: ev.Name, ParametersPresent: true}}

		switch {
		case ev.Name == "REQUIRED_STATUS_CHECKS":
			if cls != RuleClassRequiredStatusChecks {
				t.Errorf("rule %q classified as %q, want %q", ev.Name, cls, RuleClassRequiredStatusChecks)
			}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeReviewPassed {
				t.Errorf("rule %q with valid params gave %q, want review_passed", ev.Name, got.Outcome)
			}
		case expectedFailClosed[ev.Name]:
			if cls != RuleClassFailClosed {
				t.Errorf("rule %q classified as %q, want %q", ev.Name, cls, RuleClassFailClosed)
			}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
				t.Errorf("fail-closed rule %q gave (%q, perm=%v), want permanent incomplete_snapshot", ev.Name, got.Outcome, got.IncompletePermanent)
			}
		default:
			if cls != RuleClassNonCheck {
				t.Errorf("non-check rule %q classified as %q, want %q", ev.Name, cls, RuleClassNonCheck)
			}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeReviewPassed {
				t.Errorf("non-check rule %q gave %q, want review_passed", ev.Name, got.Outcome)
			}
		}
	}

	// Unrecognized future rule types must fail closed.
	if cls := ClassifyRepositoryRuleType("FUTURE_UNDOCUMENTED_SCAN_RULE"); cls != RuleClassFailClosed {
		t.Errorf("unrecognized rule type classified as %q, want fail_closed", cls)
	}
	in := makeCleanInput(t, PhaseReview)
	in.Snapshot.BaseRef.Rules = []RepositoryRule{{Type: "FUTURE_UNDOCUMENTED_SCAN_RULE"}}
	if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
		t.Errorf("unrecognized rule type gave (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
	}
}

func TestStageAEighteenRowTruthTable(t *testing.T) {
	t.Parallel()

	t.Run("merged valid deleted head", func(t *testing.T) {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			in := makeCleanInput(t, phase)
			in.Snapshot.State = "MERGED"
			in.Snapshot.MergeCommitOID = testMergeOID
			in.Snapshot.HeadCommit = nil
			in.Snapshot.PotentialMergeCommit = nil
			in.Snapshot.Mergeable = "UNKNOWN"
			in.Snapshot.MergeStateStatus = "UNKNOWN"

			got := EvaluateStageA(in)
			if got.Outcome != OutcomeMerged || got.SemanticState != SemanticMerged {
				t.Errorf("phase=%s: got (%q,%q), want (merged,merged)", phase, got.Outcome, got.SemanticState)
			}
		}
	})

	t.Run("merged different head wrong base or null mergeCommit", func(t *testing.T) {
		variants := []struct {
			name   string
			mutate func(*EvalInput)
		}{
			{"different_head", func(in *EvalInput) { in.Snapshot.HeadRefOID = testOtherOID }},
			{"wrong_base", func(in *EvalInput) { in.Snapshot.BaseRefName = "release" }},
			{"disallowed_base", func(in *EvalInput) {
				in.ExpectedBase = "release"
				in.Snapshot.BaseRefName = "release"
			}},
			{"null_merge_commit", func(in *EvalInput) { in.Snapshot.MergeCommitOID = "" }},
			{"malformed_merge_commit", func(in *EvalInput) { in.Snapshot.MergeCommitOID = "not-a-sha" }},
		}
		for _, v := range variants {
			for _, phase := range []Phase{PhaseReview, PhaseMerge} {
				in := makeCleanInput(t, phase)
				in.Snapshot.State = "MERGED"
				in.Snapshot.MergeCommitOID = testMergeOID
				in.Snapshot.HeadCommit = nil
				v.mutate(&in)

				got := EvaluateStageA(in)
				if got.Outcome != OutcomeMergedDifferentHead || got.SemanticState != SemanticMergedDifferentHead {
					t.Errorf("%s phase=%s: got (%q,%q), want merged_different_head", v.name, phase, got.Outcome, got.SemanticState)
				}
			}
		}
	})

	t.Run("closed", func(t *testing.T) {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			in := makeCleanInput(t, phase)
			in.Snapshot.State = "CLOSED"
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeClosed || got.SemanticState != SemanticClosed {
				t.Errorf("phase=%s: got (%q,%q), want closed", phase, got.Outcome, got.SemanticState)
			}
		}
	})

	t.Run("stale head", func(t *testing.T) {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			in := makeCleanInput(t, phase)
			in.Snapshot.HeadRefOID = testOtherOID
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeStaleHead || got.SemanticState != SemanticStaleHead {
				t.Errorf("phase=%s: got (%q,%q), want stale_head", phase, got.Outcome, got.SemanticState)
			}
		}
	})

	t.Run("incomplete snapshot permanent vs transient", func(t *testing.T) {
		inPerm := makeCleanInput(t, PhaseReview)
		inPerm.Snapshot.Complete = false
		inPerm.Snapshot.IncompletePermanent = true
		inPerm.Snapshot.IncompleteReasons = []string{"pagination_cap_hit"}
		gotPerm := EvaluateStageA(inPerm)
		if gotPerm.Outcome != OutcomeIncompleteSnapshot || !gotPerm.IncompletePermanent {
			t.Fatalf("permanent incomplete got (%q, perm=%v)", gotPerm.Outcome, gotPerm.IncompletePermanent)
		}

		inTrans := makeCleanInput(t, PhaseMerge)
		inTrans.Snapshot.Complete = false
		inTrans.Snapshot.IncompletePermanent = false
		gotTrans := EvaluateStageA(inTrans)
		if gotTrans.Outcome != OutcomeIncompleteSnapshot || gotTrans.IncompletePermanent {
			t.Fatalf("transient incomplete got (%q, perm=%v)", gotTrans.Outcome, gotTrans.IncompletePermanent)
		}

		// Invalid phase also fails closed.
		inBadPhase := makeCleanInput(t, Phase("unknown"))
		if got := EvaluateStageA(inBadPhase); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("invalid phase got (%q, perm=%v)", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("unknown PR enums fail closed to pending", func(t *testing.T) {
		mutators := []struct {
			name string
			fn   func(*PRSnapshot)
		}{
			{"state", func(s *PRSnapshot) { s.State = "FUTURE_STATE" }},
			{"mergeable", func(s *PRSnapshot) { s.Mergeable = "MAYBE" }},
			{"mergeStateStatus", func(s *PRSnapshot) { s.MergeStateStatus = "STRANGE" }},
			{"reviewDecision", func(s *PRSnapshot) { s.ReviewDecision = "DEFERRED" }},
		}
		for _, m := range mutators {
			in := makeCleanInput(t, PhaseMerge)
			m.fn(&in.Snapshot)
			got := EvaluateStageA(in)
			if got.Outcome != OutcomePending || got.CanonicalReasonKey != "pending:unknown_pr_enum" {
				t.Errorf("%s: got (%q,%q), want pending:unknown_pr_enum", m.name, got.Outcome, got.CanonicalReasonKey)
			}
		}
	})

	t.Run("conflict via CONFLICTING or DIRTY", func(t *testing.T) {
		for _, mode := range []string{"CONFLICTING", "DIRTY"} {
			in := makeCleanInput(t, PhaseReview)
			if mode == "CONFLICTING" {
				in.Snapshot.Mergeable = "CONFLICTING"
			} else {
				in.Snapshot.MergeStateStatus = "DIRTY"
			}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeConflict {
				t.Errorf("%s: got %q, want conflict", mode, got.Outcome)
			}
		}
	})

	t.Run("active check failure unconditional in Stage A on DRAFT BLOCKED CLEAN", func(t *testing.T) {
		for _, state := range []struct {
			draft bool
			ms    string
		}{
			{true, "DRAFT"},
			{false, "BLOCKED"},
			{false, "CLEAN"},
		} {
			for _, phase := range []Phase{PhaseReview, PhaseMerge} {
				in := makeCleanInput(t, phase)
				in.Policy = makePolicy(t, func(uc *config.UserConfig) {
					hp := uc.Hosts[config.DefaultHost]
					hp.Checks.FailFastReview = false
					hp.Checks.FailFastMerge = false
					uc.Hosts[config.DefaultHost] = hp
				})
				in.Snapshot.IsDraft = state.draft
				in.Snapshot.MergeStateStatus = state.ms
				in.Snapshot.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"

				got := EvaluateStageA(in)
				if got.Outcome != OutcomeCIFailed {
					t.Errorf("phase=%s ms=%s draft=%v: got %q, want ci_failed", phase, state.ms, state.draft, got.Outcome)
				}
			}
		}
	})

	t.Run("changes requested and unresolved threads before merge gates", func(t *testing.T) {
		in := makeCleanInput(t, PhaseMerge)
		in.Snapshot.MergeStateStatus = "BLOCKED"
		in.Snapshot.ReviewDecision = "CHANGES_REQUESTED"
		in.Snapshot.Reviews = []Review{{
			ID:                "REV_1",
			FullDatabaseID:    101,
			State:             "CHANGES_REQUESTED",
			SubmittedAtUnix:   1700000100,
			CommitOID:         testHeadOID,
			Author:            &Actor{TypeName: "User", Login: "maintainer", DatabaseID: 2002},
			AuthorAssociation: "MEMBER",
			Body:              "PRIVATE_PROSE_SHOULD_NEVER_APPEAR",
		}}
		in.Snapshot.LatestOpinionatedReviews = in.Snapshot.Reviews

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeChangesRequested || got.SemanticState != SemanticChangesRequested {
			t.Fatalf("expected changes_requested precedence over blocked human gate, got (%q,%q)", got.Outcome, got.SemanticState)
		}

		// Non-maintainer contributor CHANGES_REQUESTED does not hit changes_requested
		// in review phase; in merge phase, aggregate reviewDecision hits blocked_human_gate.
		inContrib := makeCleanInput(t, PhaseReview)
		inContrib.Snapshot.ReviewDecision = "CHANGES_REQUESTED"
		inContrib.Snapshot.Reviews = []Review{{
			ID:                "REV_2",
			FullDatabaseID:    102,
			State:             "CHANGES_REQUESTED",
			SubmittedAtUnix:   1700000100,
			CommitOID:         testHeadOID,
			Author:            &Actor{TypeName: "User", Login: "driveby", DatabaseID: 9001},
			AuthorAssociation: "CONTRIBUTOR",
		}}
		inContrib.Snapshot.LatestOpinionatedReviews = inContrib.Snapshot.Reviews
		if got := EvaluateStageA(inContrib); got.Outcome != OutcomeReviewPassed {
			t.Errorf("non-maintainer CHANGES_REQUESTED in review phase got %q, want review_passed", got.Outcome)
		}

		// PR author excluded from maintainer CHANGES_REQUESTED.
		inSelf := makeCleanInput(t, PhaseReview)
		inSelf.Snapshot.Reviews = []Review{{
			ID:                "REV_3",
			FullDatabaseID:    103,
			State:             "CHANGES_REQUESTED",
			SubmittedAtUnix:   1700000100,
			CommitOID:         testHeadOID,
			Author:            &Actor{TypeName: "User", Login: "author-user", DatabaseID: 1001},
			AuthorAssociation: "OWNER",
		}}
		inSelf.Snapshot.LatestOpinionatedReviews = inSelf.Snapshot.Reviews
		if got := EvaluateStageA(inSelf); got.Outcome != OutcomeReviewPassed {
			t.Errorf("pr.author CHANGES_REQUESTED got %q, want review_passed", got.Outcome)
		}
	})

	t.Run("pending on pending check missing required empty checks or UNKNOWN mergeability", func(t *testing.T) {
		inPendingCheck := makeCleanInput(t, PhaseReview)
		inPendingCheck.Snapshot.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
		inPendingCheck.Snapshot.HeadCommit.CheckRuns[0].Conclusion = ""
		if got := EvaluateStageA(inPendingCheck); got.Outcome != OutcomePending {
			t.Errorf("pending check got %q, want pending", got.Outcome)
		}

		inMissingReq := makeCleanInput(t, PhaseReview)
		inMissingReq.Snapshot.HeadCommit.CheckRuns = nil
		if got := EvaluateStageA(inMissingReq); got.Outcome != OutcomePending || len(got.Checks.MissingRequired) != 1 {
			t.Errorf("missing required got (%q, missing=%v)", got.Outcome, got.Checks.MissingRequired)
		}

		inEmpty := makeCleanInput(t, PhaseReview)
		inEmpty.Snapshot.BaseRef.BranchProtectionRule.RequiresStatusChecks = false
		inEmpty.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusChecks = nil
		inEmpty.Snapshot.HeadCommit.CheckSuites = nil
		inEmpty.Snapshot.HeadCommit.CheckRuns = nil
		if got := EvaluateStageA(inEmpty); got.Outcome != OutcomePending {
			t.Errorf("empty checks without allow_empty got %q, want pending", got.Outcome)
		}
		inEmpty.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Checks.AllowEmpty = true
			uc.Hosts[config.DefaultHost] = hp
		})
		if got := EvaluateStageA(inEmpty); got.Outcome != OutcomeReviewPassed {
			t.Errorf("empty checks with allow_empty got %q, want review_passed", got.Outcome)
		}

		inUnknownMergeable := makeCleanInput(t, PhaseReview)
		inUnknownMergeable.Snapshot.Mergeable = "UNKNOWN"
		if got := EvaluateStageA(inUnknownMergeable); got.Outcome != OutcomePending {
			t.Errorf("UNKNOWN mergeable got %q, want pending", got.Outcome)
		}
	})

	t.Run("UNSTABLE mergeStateStatus respects allow_non_required_fail", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.MergeStateStatus = "UNSTABLE"
		if got := EvaluateStageA(in); got.Outcome != OutcomePending {
			t.Errorf("UNSTABLE with allow_non_required_fail=false got %q, want pending", got.Outcome)
		}

		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Checks.AllowNonRequiredFail = true
			uc.Hosts[config.DefaultHost] = hp
		})
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Errorf("UNSTABLE with allow_non_required_fail=true in review got %q, want review_passed", got.Outcome)
		}
		in.Phase = PhaseMerge
		if got := EvaluateStageA(in); got.Outcome != OutcomeReadyToMerge {
			t.Errorf("UNSTABLE with allow_non_required_fail=true in merge got %q, want ready_to_merge", got.Outcome)
		}
	})

	t.Run("review phase passes on draft behind or blocked merge states", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.IsDraft = true
		in.Snapshot.MergeStateStatus = "DRAFT"
		in.Snapshot.ReviewDecision = "REVIEW_REQUIRED"
		got := EvaluateStageA(in)
		if got.Outcome != OutcomeReviewPassed {
			t.Fatalf("review phase draft got %q, want review_passed", got.Outcome)
		}
	})

	t.Run("merge phase draft queued needs_update blocked_human_gate blocked_other ready catchall", func(t *testing.T) {
		// Draft
		for _, exitHG := range []bool{false, true} {
			in := makeCleanInput(t, PhaseMerge)
			in.ExitOnHumanGate = exitHG
			in.Snapshot.IsDraft = true
			in.Snapshot.MergeStateStatus = "DRAFT"
			got := EvaluateStageA(in)
			wantOutcome := OutcomePending
			if exitHG {
				wantOutcome = OutcomeAwaitingHuman
			}
			if got.Outcome != wantOutcome || got.SemanticState != SemanticDraft {
				t.Errorf("draft exitHG=%v: got (%q,%q), want (%q,draft)", exitHG, got.Outcome, got.SemanticState, wantOutcome)
			}
		}

		// Merge queue
		for _, exitHG := range []bool{false, true} {
			in := makeCleanInput(t, PhaseMerge)
			in.ExitOnHumanGate = exitHG
			in.Snapshot.IsInMergeQueue = true
			got := EvaluateStageA(in)
			wantOutcome := OutcomePending
			if exitHG {
				wantOutcome = OutcomeAwaitingHuman
			}
			if got.Outcome != wantOutcome || got.SemanticState != SemanticQueuedForMerge {
				t.Errorf("queued exitHG=%v: got (%q,%q), want (%q,queued_for_merge)", exitHG, got.Outcome, got.SemanticState, wantOutcome)
			}
		}

		// Behind -> needs_update (17)
		inBehind := makeCleanInput(t, PhaseMerge)
		inBehind.Snapshot.MergeStateStatus = "BEHIND"
		if got := EvaluateStageA(inBehind); got.Outcome != OutcomeNeedsUpdate || got.SemanticState != SemanticNeedsUpdate {
			t.Errorf("BEHIND got (%q,%q), want needs_update", got.Outcome, got.SemanticState)
		}

		// Blocked with non-negative reviewDecision -> pending (blocked_other)
		inBlockedOther := makeCleanInput(t, PhaseMerge)
		inBlockedOther.ExitOnHumanGate = true
		inBlockedOther.Snapshot.MergeStateStatus = "BLOCKED"
		inBlockedOther.Snapshot.ReviewDecision = "APPROVED"
		if got := EvaluateStageA(inBlockedOther); got.Outcome != OutcomePending || got.SemanticState != SemanticBlockedOther {
			t.Errorf("BLOCKED+APPROVED got (%q,%q), want (pending,blocked_other)", got.Outcome, got.SemanticState)
		}

		// Negative reviewDecision with CLEAN, HAS_HOOKS, and permitted UNSTABLE must NEVER return ready_to_merge.
		for _, ms := range []string{"CLEAN", "HAS_HOOKS", "UNSTABLE", "BLOCKED"} {
			for _, rd := range []string{"REVIEW_REQUIRED", "CHANGES_REQUESTED"} {
				for _, exitHG := range []bool{false, true} {
					in := makeCleanInput(t, PhaseMerge)
					in.ExitOnHumanGate = exitHG
					in.Policy = makePolicy(t, func(uc *config.UserConfig) {
						hp := uc.Hosts[config.DefaultHost]
						hp.Checks.AllowNonRequiredFail = true
						uc.Hosts[config.DefaultHost] = hp
					})
					in.Snapshot.MergeStateStatus = ms
					in.Snapshot.ReviewDecision = rd
					got := EvaluateStageA(in)
					wantOutcome := OutcomePending
					if exitHG {
						wantOutcome = OutcomeAwaitingHuman
					}
					if got.Outcome != wantOutcome || got.SemanticState != SemanticBlockedHumanGate {
						t.Errorf("ms=%s rd=%s exitHG=%v: got (%q,%q), want (%q,blocked_human_gate)", ms, rd, exitHG, got.Outcome, got.SemanticState, wantOutcome)
					}
				}
			}
		}

		// Null reviewDecision ("") passes with CLEAN, HAS_HOOKS, and permitted UNSTABLE.
		for _, ms := range []string{"CLEAN", "HAS_HOOKS", "UNSTABLE"} {
			in := makeCleanInput(t, PhaseMerge)
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Checks.AllowNonRequiredFail = true
				uc.Hosts[config.DefaultHost] = hp
			})
			in.Snapshot.MergeStateStatus = ms
			in.Snapshot.ReviewDecision = ""
			if got := EvaluateStageA(in); got.Outcome != OutcomeReadyToMerge {
				t.Errorf("null reviewDecision ms=%s got %q, want ready_to_merge", ms, got.Outcome)
			}
		}

		// Fail-closed catch-all for inconsistent tuple (!isDraft && mergeStateStatus == DRAFT or UNKNOWN).
		for _, ms := range []string{"DRAFT", "UNKNOWN"} {
			in := makeCleanInput(t, PhaseMerge)
			in.Snapshot.IsDraft = false
			in.Snapshot.MergeStateStatus = ms
			got := EvaluateStageA(in)
			if got.Outcome != OutcomePending || got.CanonicalReasonKey != "pending:inconsistent_state" {
				t.Errorf("inconsistent ms=%s got (%q,%q), want pending:inconsistent_state", ms, got.Outcome, got.CanonicalReasonKey)
			}
		}
	})
}

func TestRequiredInventoryAndRulesets(t *testing.T) {
	t.Parallel()

	t.Run("requiresStatusChecks false has empty classic inventory", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.BaseRef.BranchProtectionRule = &BranchProtection{
			RequiresStatusChecks: false,
			RequiredStatusChecks: nil,
		}
		in.Snapshot.HeadCommit.CheckRuns[0].IsRequired = false
		got := EvaluateStageA(in)
		if got.Outcome != OutcomeReviewPassed || got.RequiredInventorySource != inventorySourceGitHubBoth {
			t.Fatalf("got (%q, source=%q), want review_passed", got.Outcome, got.RequiredInventorySource)
		}
	})

	t.Run("requiresStatusChecks true with null requiredStatusChecks fails closed", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.BaseRef.BranchProtectionRule = &BranchProtection{
			RequiresStatusChecks: true,
			RequiredStatusChecks: nil,
		}
		got := EvaluateStageA(in)
		if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("null branchProtectionRule allowed for ADMIN and rejected for non-ADMIN", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.BaseRef.BranchProtectionRule = nil
		in.Snapshot.HeadCommit.CheckRuns[0].IsRequired = false
		in.Snapshot.ViewerPermission = "ADMIN"
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed || got.RequiredInventorySource != inventorySourceGitHubAdminEmpty {
			t.Fatalf("ADMIN null bpr got (%q, %q), want review_passed", got.Outcome, got.RequiredInventorySource)
		}

		in.Snapshot.ViewerPermission = "WRITE"
		if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("WRITE null bpr got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("rulesets integrationId <= 0 normalizes to wildcard matching both CheckRun and StatusContext", func(t *testing.T) {
		for _, integrationID := range []int64{-1, 0} {
			in := makeCleanInput(t, PhaseReview)
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Checks.RequiredOnly = true
				hp.Checks.AllowNonRequiredFail = true
				uc.Hosts[config.DefaultHost] = hp
			})
			in.Snapshot.BaseRef.BranchProtectionRule = nil
			in.Snapshot.BaseRef.Rules = []RepositoryRule{{
				Type:              "REQUIRED_STATUS_CHECKS",
				ParametersPresent: true,
				RequiredStatusChecks: []RulesetStatusCheck{
					{Context: "CI / test", IntegrationID: integrationID},
				},
			}}
			// CheckRun passes, StatusContext with same name fails -> BOTH must pass under wildcard!
			in.Snapshot.HeadCommit.StatusContexts = []StatusContext{{
				ID:            "SC_1",
				Context:       "CI / test",
				State:         "FAILURE",
				CreatedAtUnix: 1700000010,
				UpdatedAtUnix: 1700000020,
			}}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeCIFailed {
				t.Errorf("integrationId=%d with failing StatusContext got %q, want ci_failed", integrationID, got.Outcome)
			}

			// When StatusContext is PENDING, stays pending even with required_only.
			in.Snapshot.HeadCommit.StatusContexts[0].State = "PENDING"
			if got := EvaluateStageA(in); got.Outcome != OutcomePending {
				t.Errorf("integrationId=%d with pending StatusContext got %q, want pending", integrationID, got.Outcome)
			}

			// When both pass -> review_passed.
			in.Snapshot.HeadCommit.StatusContexts[0].State = "SUCCESS"
			if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed || got.RequiredInventorySource != inventorySourceGitHubRulesetsOnly {
				t.Errorf("integrationId=%d with both passing got (%q,%q), want review_passed", integrationID, got.Outcome, got.RequiredInventorySource)
			}
		}
	})

	t.Run("trust_configured_required_baseline allows unreadable inventory while still promoting observed isRequired", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.ViewerPermission = "READ"
		in.Snapshot.BaseRef.BranchProtectionRule = nil
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Checks.TrustConfiguredRequiredBaseline = true
			hp.Checks.RequiredOnly = true
			hp.Checks.AllowNonRequiredFail = true
			hp.Checks.RequiredChecks = []config.RequiredCheckRule{
				{Name: "CI / test", Type: config.CheckTypeCheckRun, AppDatabaseID: config.GitHubActionsAppID},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
		// Add an observed isRequired=true external check that fails: must still be promoted and fail!
		extFail := makeExternalCheckRun("CR_ext", "hidden-org-required", 55555, "COMPLETED", "FAILURE", 10, 20, true)
		in.Snapshot.HeadCommit.CheckRuns = append(in.Snapshot.HeadCommit.CheckRuns, extFail)

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeCIFailed || got.RequiredInventorySource != inventorySourceConfiguredBaseline {
			t.Fatalf("expected promoted required failure under baseline override, got (%q, source=%q)", got.Outcome, got.RequiredInventorySource)
		}

		// When the promoted check also passes -> review_passed.
		in.Snapshot.HeadCommit.CheckRuns[1].Conclusion = "SUCCESS"
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Fatalf("expected review_passed when baseline and promoted check pass, got %q", got.Outcome)
		}
	})

	t.Run("incomplete baseRef missing rules parameters or incomplete pagination", func(t *testing.T) {
		inNilBase := makeCleanInput(t, PhaseReview)
		inNilBase.Snapshot.BaseRef = nil
		if got := EvaluateStageA(inNilBase); got.Outcome != OutcomeIncompleteSnapshot {
			t.Errorf("nil BaseRef got %q, want incomplete_snapshot", got.Outcome)
		}

		inIncRules := makeCleanInput(t, PhaseReview)
		inIncRules.Snapshot.BaseRef.RulesComplete = false
		if got := EvaluateStageA(inIncRules); got.Outcome != OutcomeIncompleteSnapshot {
			t.Errorf("RulesComplete=false got %q, want incomplete_snapshot", got.Outcome)
		}

		inNullParams := makeCleanInput(t, PhaseReview)
		inNullParams.Snapshot.BaseRef.Rules = []RepositoryRule{{Type: "REQUIRED_STATUS_CHECKS", ParametersPresent: false}}
		if got := EvaluateStageA(inNullParams); got.Outcome != OutcomeIncompleteSnapshot {
			t.Errorf("ParametersPresent=false got %q, want incomplete_snapshot", got.Outcome)
		}
	})
}

func TestActionsEventsSupersessionCommitPrecedenceAndTies(t *testing.T) {
	t.Parallel()

	t.Run("all 6 PR-eligible Actions events accepted and non-eligible discarded before supersession", func(t *testing.T) {
		for _, ev := range []string{"push", "pull_request", "pull_request_review", "pull_request_target", "deployment", "deployment_status"} {
			if !IsPREligibleActionsEvent(ev) {
				t.Errorf("expected %q to be PR-eligible", ev)
			}
		}
		for _, ev := range []string{"workflow_dispatch", "schedule", "issues", "merge_group", ""} {
			if IsPREligibleActionsEvent(ev) {
				t.Errorf("expected %q NOT to be PR-eligible", ev)
			}
		}

		in := makeCleanInput(t, PhaseReview)
		// Higher runNumber workflow_dispatch with FAILURE must be discarded BEFORE supersession.
		badDispatch := makeActionsSuite("CS_dispatch", 100001, "CI", 99, 1, "workflow_dispatch", "COMPLETED", "FAILURE")
		badDispatchRun := makeActionsCheckRun("CR_dispatch", "CI / test", badDispatch, "COMPLETED", "FAILURE", false)
		in.Snapshot.HeadCommit.CheckSuites = append(in.Snapshot.HeadCommit.CheckSuites, badDispatch)
		in.Snapshot.HeadCommit.CheckRuns = append(in.Snapshot.HeadCommit.CheckRuns, badDispatchRun)

		// PotentialMergeCommit with ONLY workflow_dispatch does NOT become authoritative.
		pmcDispatch := makeActionsSuite("CS_pmc_dispatch", 100001, "CI", 100, 1, "workflow_dispatch", "COMPLETED", "FAILURE")
		in.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID:         testPMCOID,
			CheckSuites: []CheckSuite{pmcDispatch},
		}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeReviewPassed || got.AuthoritativeChecksCommit != AuthoritativeCommitHead {
			t.Fatalf("got (%q, auth=%q), want (review_passed, head)", got.Outcome, got.AuthoritativeChecksCommit)
		}
	})

	t.Run("empty potentialMergeCommit keeps head authoritative", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID:         testPMCOID,
			CheckSuites: []CheckSuite{},
		}
		got := EvaluateStageA(in)
		if got.AuthoritativeChecksCommit != AuthoritativeCommitHead || got.Outcome != OutcomeReviewPassed {
			t.Fatalf("empty pmc got (%q, auth=%q), want (review_passed, head)", got.Outcome, got.AuthoritativeChecksCommit)
		}
	})

	t.Run("per-workflow supersession discards older failed run on same-head retry", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		oldFailed := makeActionsSuite("CS_old", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "FAILURE")
		oldRun := makeActionsCheckRun("CR_old", "CI / test", oldFailed, "COMPLETED", "FAILURE", true)
		newPassed := makeActionsSuite("CS_new", 100001, "CI", 10, 2, "pull_request", "COMPLETED", "SUCCESS")
		newRun := makeActionsCheckRun("CR_new", "CI / test", newPassed, "COMPLETED", "SUCCESS", true)

		in.Snapshot.HeadCommit.CheckSuites = []CheckSuite{oldFailed, newPassed}
		in.Snapshot.HeadCommit.CheckRuns = []CheckRun{oldRun, newRun}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeReviewPassed || got.Checks.Failed != 0 || got.Checks.Passed != 1 {
			t.Fatalf("superseded failure should pass: got (%q, checks=%+v)", got.Outcome, got.Checks)
		}
	})

	t.Run("0-job initializing skipped and startup-failed Actions suites on potentialMergeCommit", func(t *testing.T) {
		// 0-job QUEUED (initializing) suite on PMC switches authoritative commit and stays pending.
		inInit := makeCleanInput(t, PhaseReview)
		inInit.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID: testPMCOID,
			CheckSuites: []CheckSuite{
				makeActionsSuite("CS_pmc_init", 100001, "CI", 11, 1, "pull_request", "QUEUED", ""),
			},
		}
		gotInit := EvaluateStageA(inInit)
		if gotInit.AuthoritativeChecksCommit != AuthoritativeCommitPotentialMerge || gotInit.Outcome != OutcomePending {
			t.Fatalf("0-job init on pmc got (%q, auth=%q), want (pending, potential_merge)", gotInit.Outcome, gotInit.AuthoritativeChecksCommit)
		}

		// 0-job STARTUP_FAILURE suite on PMC -> ci_failed.
		inStartup := makeCleanInput(t, PhaseReview)
		inStartup.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID: testPMCOID,
			CheckSuites: []CheckSuite{
				makeActionsSuite("CS_pmc_sf", 100001, "CI", 11, 1, "pull_request", "COMPLETED", "STARTUP_FAILURE"),
			},
		}
		gotStartup := EvaluateStageA(inStartup)
		if gotStartup.AuthoritativeChecksCommit != AuthoritativeCommitPotentialMerge || gotStartup.Outcome != OutcomeCIFailed {
			t.Fatalf("0-job startup failure on pmc got (%q, auth=%q), want (ci_failed, potential_merge)", gotStartup.Outcome, gotStartup.AuthoritativeChecksCommit)
		}

		// 0-job SKIPPED suite on PMC switches authoritative commit and fails closed pending when required check missing or !allow_empty.
		inSkipped := makeCleanInput(t, PhaseReview)
		inSkipped.Snapshot.BaseRef.BranchProtectionRule.RequiresStatusChecks = false
		inSkipped.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusChecks = nil
		inSkipped.Snapshot.HeadCommit.CheckRuns[0].IsRequired = false
		inSkipped.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID: testPMCOID,
			CheckSuites: []CheckSuite{
				makeActionsSuite("CS_pmc_skip", 100001, "CI", 11, 1, "pull_request", "COMPLETED", "SKIPPED"),
			},
		}
		gotSkipped := EvaluateStageA(inSkipped)
		if gotSkipped.AuthoritativeChecksCommit != AuthoritativeCommitPotentialMerge || gotSkipped.Outcome != OutcomePending {
			t.Fatalf("0-job skipped on pmc without allow_empty got (%q, auth=%q), want (pending, potential_merge)", gotSkipped.Outcome, gotSkipped.AuthoritativeChecksCommit)
		}
	})

	t.Run("Actions suite workflowRun nil transient vs permanent and missing app id", func(t *testing.T) {
		inTrans := makeCleanInput(t, PhaseReview)
		inTrans.Snapshot.HeadCommit.CheckSuites = append(inTrans.Snapshot.HeadCommit.CheckSuites, CheckSuite{
			ID:            "CS_nil_wf_queued",
			Status:        "QUEUED",
			AppDatabaseID: config.GitHubActionsAppID,
			WorkflowRun:   nil,
		})
		gotTrans := EvaluateStageA(inTrans)
		if gotTrans.Outcome != OutcomeIncompleteSnapshot || gotTrans.IncompletePermanent {
			t.Fatalf("nil workflowRun QUEUED got (%q, perm=%v), want transient incomplete_snapshot", gotTrans.Outcome, gotTrans.IncompletePermanent)
		}

		inPerm := makeCleanInput(t, PhaseReview)
		inPerm.Snapshot.HeadCommit.CheckSuites = append(inPerm.Snapshot.HeadCommit.CheckSuites, CheckSuite{
			ID:            "CS_nil_wf_done",
			Status:        "COMPLETED",
			Conclusion:    "SUCCESS",
			AppDatabaseID: config.GitHubActionsAppID,
			WorkflowRun:   nil,
		})
		gotPerm := EvaluateStageA(inPerm)
		if gotPerm.Outcome != OutcomeIncompleteSnapshot || !gotPerm.IncompletePermanent {
			t.Fatalf("nil workflowRun COMPLETED got (%q, perm=%v), want permanent incomplete_snapshot", gotPerm.Outcome, gotPerm.IncompletePermanent)
		}

		inBadApp := makeCleanInput(t, PhaseReview)
		inBadApp.Snapshot.HeadCommit.CheckSuites = append(inBadApp.Snapshot.HeadCommit.CheckSuites, CheckSuite{
			ID:            "CS_no_app",
			Status:        "COMPLETED",
			Conclusion:    "SUCCESS",
			AppDatabaseID: 0,
		})
		if got := EvaluateStageA(inBadApp); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("missing app ID got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("cross-commit conflicting Actions workflow IDs fail closed unless config pins workflow_database_id", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		// Head has workflow 100001 with isRequired=true; PMC has workflow 200002 with same name & isRequired=true.
		pmcSuite := makeActionsSuite("CS_pmc_wf2", 200002, "CI-alt", 5, 1, "pull_request", "COMPLETED", "SUCCESS")
		pmcRun := makeActionsCheckRun("CR_pmc_wf2", "CI / test", pmcSuite, "COMPLETED", "SUCCESS", true)
		in.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID:         testPMCOID,
			CheckSuites: []CheckSuite{pmcSuite},
			CheckRuns:   []CheckRun{pmcRun},
		}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("conflicting workflow IDs without pin got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}

		// Pinning workflow_database_id=200002 in policy resolves the conflict cleanly.
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Checks.RequiredChecks = []config.RequiredCheckRule{{
				Name:               "CI / test",
				Type:               config.CheckTypeCheckRun,
				AppDatabaseID:      config.GitHubActionsAppID,
				WorkflowDatabaseID: 200002,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Fatalf("pinned workflow_database_id should resolve conflict, got %q (%v)", got.Outcome, got.BlockedBy)
		}
	})

	t.Run("external check run dominance and tied differing conclusions fail closed", func(t *testing.T) {
		// Newer completed run strictly dominates older abandoned pending run.
		inDom := makeCleanInput(t, PhaseReview)
		oldPending := makeExternalCheckRun("CR_ext_1", "lint", 77777, "IN_PROGRESS", "", 100, 0, false)
		newDone := makeExternalCheckRun("CR_ext_2", "lint", 77777, "COMPLETED", "SUCCESS", 200, 250, false)
		inDom.Snapshot.HeadCommit.CheckRuns = append(inDom.Snapshot.HeadCommit.CheckRuns, oldPending, newDone)
		if got := EvaluateStageA(inDom); got.Outcome != OutcomeReviewPassed {
			t.Fatalf("strictly dominated pending run got %q, want review_passed", got.Outcome)
		}

		// Overlapping newer pending run (started after completed started) stays pending.
		inOverlap := makeCleanInput(t, PhaseReview)
		doneRun := makeExternalCheckRun("CR_ext_1", "lint", 77777, "COMPLETED", "SUCCESS", 100, 250, false)
		newerPending := makeExternalCheckRun("CR_ext_2", "lint", 77777, "IN_PROGRESS", "", 150, 0, false)
		inOverlap.Snapshot.HeadCommit.CheckRuns = append(inOverlap.Snapshot.HeadCommit.CheckRuns, doneRun, newerPending)
		if got := EvaluateStageA(inOverlap); got.Outcome != OutcomePending {
			t.Fatalf("overlapping pending run got %q, want pending", got.Outcome)
		}

		// Tied maximal (completedAt, startedAt) with differing conclusions -> permanent incomplete_snapshot.
		inTie := makeCleanInput(t, PhaseReview)
		tiePass := makeExternalCheckRun("CR_ext_a", "lint", 77777, "COMPLETED", "SUCCESS", 100, 200, false)
		tieFail := makeExternalCheckRun("CR_ext_b", "lint", 77777, "COMPLETED", "FAILURE", 100, 200, false)
		inTie.Snapshot.HeadCommit.CheckRuns = append(inTie.Snapshot.HeadCommit.CheckRuns, tiePass, tieFail)
		if got := EvaluateStageA(inTie); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("tied external check runs got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}

		// StatusContext tie with differing outcomes -> permanent incomplete_snapshot.
		inSCTie := makeCleanInput(t, PhaseReview)
		inSCTie.Snapshot.HeadCommit.StatusContexts = []StatusContext{
			{ID: "SC_1", Context: "deploy/check", State: "SUCCESS", CreatedAtUnix: 100, UpdatedAtUnix: 200},
			{ID: "SC_2", Context: "deploy/check", State: "FAILURE", CreatedAtUnix: 100, UpdatedAtUnix: 200},
		}
		if got := EvaluateStageA(inSCTie); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("tied StatusContext got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("unsuperseded non-authoritative failure triggers ci_failed", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		// Head has a failing push check; PMC has a DIFFERENT passing pull_request check.
		headFailSuite := makeActionsSuite("CS_head_push", 300001, "PushLint", 1, 1, "push", "COMPLETED", "FAILURE")
		headFailRun := makeActionsCheckRun("CR_head_push", "Push / lint", headFailSuite, "COMPLETED", "FAILURE", false)
		in.Snapshot.HeadCommit.CheckSuites = append(in.Snapshot.HeadCommit.CheckSuites, headFailSuite)
		in.Snapshot.HeadCommit.CheckRuns = append(in.Snapshot.HeadCommit.CheckRuns, headFailRun)

		pmcSuite := makeActionsSuite("CS_pmc", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "SUCCESS")
		pmcRun := makeActionsCheckRun("CR_pmc", "CI / test", pmcSuite, "COMPLETED", "SUCCESS", true)
		in.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID:         testPMCOID,
			CheckSuites: []CheckSuite{pmcSuite},
			CheckRuns:   []CheckRun{pmcRun},
		}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeCIFailed || got.AuthoritativeChecksCommit != AuthoritativeCommitPotentialMerge {
			t.Fatalf("unsuperseded non-auth failure got (%q, auth=%q), want (ci_failed, potential_merge)", got.Outcome, got.AuthoritativeChecksCommit)
		}
		if len(got.Checks.Failures) != 1 || got.Checks.Failures[0].CommitScope != "non_authoritative" {
			t.Fatalf("expected non_authoritative failure, got %+v", got.Checks.Failures)
		}
	})
}

func TestActorClassificationMannequinVsGhost(t *testing.T) {
	t.Parallel()

	// Concrete non-User/non-Bot actors with non-maintainer association are cleanly non-matching.
	for _, typeName := range []string{"Mannequin", "Organization", "EnterpriseUserAccount"} {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.Reviews = []Review{{
			ID:                "REV_m",
			FullDatabaseID:    501,
			State:             "CHANGES_REQUESTED",
			SubmittedAtUnix:   1700000100,
			CommitOID:         testHeadOID,
			Author:            &Actor{TypeName: typeName, Login: "imported-actor", DatabaseID: 0},
			AuthorAssociation: "NONE",
		}}
		in.Snapshot.LatestOpinionatedReviews = in.Snapshot.Reviews
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Errorf("%s non-maintainer review got %q, want review_passed", typeName, got.Outcome)
		}
	}

	// Null ("ghost") actor or missing User/Bot databaseId fails closed incomplete_snapshot.
	ghostCases := []struct {
		name   string
		mutate func(*EvalInput)
	}{
		{"null_pr_author", func(in *EvalInput) { in.Snapshot.Author = nil }},
		{"missing_pr_author_dbid", func(in *EvalInput) { in.Snapshot.Author.DatabaseID = 0 }},
		{"null_review_author", func(in *EvalInput) {
			in.Snapshot.Reviews = []Review{{
				ID: "REV_g", FullDatabaseID: 601, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: nil,
			}}
		}},
		{"bot_review_missing_dbid", func(in *EvalInput) {
			in.Snapshot.Reviews = []Review{{
				ID: "REV_b", FullDatabaseID: 602, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID,
				Author: &Actor{TypeName: "Bot", Login: "broken-bot", DatabaseID: 0},
			}}
		}},
		{"null_thread_author", func(in *EvalInput) {
			in.Snapshot.ReviewThreads = []ReviewThread{{
				ID: "PRRT_1", IsResolved: false, Path: "a.go", Line: testIntPtr(1), Author: nil,
			}}
		}},
		{"unknown_actor_type", func(in *EvalInput) {
			in.Snapshot.Author = &Actor{TypeName: "AlienActor", Login: "x"}
		}},
	}
	for _, tc := range ghostCases {
		in := makeCleanInput(t, PhaseReview)
		tc.mutate(&in)
		if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Errorf("%s: got (%q, perm=%v), want permanent incomplete_snapshot", tc.name, got.Outcome, got.IncompletePermanent)
		}
	}
}

func TestSharedReviewDismissalAntiResurrectionAndMergeSignals(t *testing.T) {
	t.Parallel()

	reviewer := &Actor{TypeName: "User", Login: "reviewer-one", DatabaseID: 2001}

	setupForMode := func(t *testing.T, mode string) EvalInput {
		t.Helper()
		if mode == "formal_review" {
			in := makeCleanInput(t, PhaseReview)
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Reviewers = []config.ReviewerRule{{
					Name:       "sec-reviewer",
					Mode:       config.ReviewerModeFormalReview,
					ActorType:  config.ActorTypeUser,
					DatabaseID: 2001,
				}}
				uc.Hosts[config.DefaultHost] = hp
			})
			return in
		}
		in := makeCleanInput(t, PhaseMerge)
		in.ExitOnHumanGate = true
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.MergeSignal = config.MergeSignalPolicy{
				Mode: config.MergeSignalApproval,
				AllowedActors: []config.ActorRef{
					{ActorType: config.ActorTypeUser, DatabaseID: 2001},
				},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
		return in
	}

	for _, mode := range []string{"formal_review", "merge_signal_approval"} {
		t.Run(mode+"/valid approval plus ignored PENDING and COMMENTED drafts", func(t *testing.T) {
			in := setupForMode(t, mode)
			approved := Review{
				ID: "REV_A", FullDatabaseID: 100, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer,
			}
			pendingDraft := Review{
				ID: "REV_P", FullDatabaseID: 200, State: "PENDING",
				SubmittedAtUnix: 0, CommitOID: "", Author: reviewer,
			}
			commented := Review{
				ID: "REV_C", FullDatabaseID: 201, State: "COMMENTED",
				SubmittedAtUnix: 1700000200, CommitOID: "", Author: reviewer,
			}
			in.Snapshot.Reviews = []Review{approved, pendingDraft, commented}
			in.Snapshot.LatestOpinionatedReviews = []Review{approved}

			got := EvaluateStageA(in)
			want := OutcomeReviewPassed
			if mode == "merge_signal_approval" {
				want = OutcomeReadyToMerge
			}
			if got.Outcome != want {
				t.Fatalf("got %q (%v), want %q", got.Outcome, got.BlockedBy, want)
			}
		})

		t.Run(mode+"/per-commit dismissal resurrection blocked regardless of dismissed commit OID", func(t *testing.T) {
			for _, dismissedOID := range []string{testHeadOID, testOtherOID} {
				in := setupForMode(t, mode)
				approved := Review{
					ID: "REV_A", FullDatabaseID: 100, State: "APPROVED",
					SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer,
				}
				dismissedLater := Review{
					ID: "REV_D", FullDatabaseID: 200, State: "DISMISSED",
					SubmittedAtUnix: 1700000200, CommitOID: dismissedOID, Author: reviewer,
				}
				in.Snapshot.Reviews = []Review{approved, dismissedLater}
				// GitHub resurrects REV_A into latestOpinionatedReviews after REV_D is dismissed.
				in.Snapshot.LatestOpinionatedReviews = []Review{approved}
				in.Snapshot.ReviewDismissals = []ReviewDismissal{{
					ID: "RD_1", CreatedAtUnix: 1700000300, PreviousReviewState: "CHANGES_REQUESTED",
					ReviewID: "REV_D", ReviewFullDatabaseID: 200, ReviewState: "DISMISSED",
					ReviewSubmittedAtUnix: 1700000200, ReviewCommitOID: dismissedOID, ReviewAuthor: reviewer,
				}}

				got := EvaluateStageA(in)
				if got.Outcome == OutcomeReviewPassed || got.Outcome == OutcomeReadyToMerge {
					t.Fatalf("dismissedOID=%s: resurrection MUST be blocked, got %q", dismissedOID, got.Outcome)
				}
				if mode == "formal_review" && got.Reviewers[0].Status != ReviewerStatusRevoked {
					t.Errorf("expected reviewer status revoked, got %q", got.Reviewers[0].Status)
				}
				if mode == "merge_signal_approval" && got.Outcome != OutcomeAwaitingHuman {
					t.Errorf("expected awaiting_human on resurrected merge_signal approval, got %q", got.Outcome)
				}
			}
		})

		t.Run(mode+"/housekeeping dismissal of older superseded review allowed", func(t *testing.T) {
			in := setupForMode(t, mode)
			oldDismissed := Review{
				ID: "REV_OLD", FullDatabaseID: 50, State: "DISMISSED",
				SubmittedAtUnix: 1700000050, CommitOID: testOtherOID, Author: reviewer,
			}
			approved := Review{
				ID: "REV_A", FullDatabaseID: 100, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer,
			}
			in.Snapshot.Reviews = []Review{oldDismissed, approved}
			in.Snapshot.LatestOpinionatedReviews = []Review{approved}
			// Dismissal event happened AFTER REV_A, but dismissed review was submitted BEFORE REV_A.
			in.Snapshot.ReviewDismissals = []ReviewDismissal{{
				ID: "RD_OLD", CreatedAtUnix: 1700000500, PreviousReviewState: "CHANGES_REQUESTED",
				ReviewID: "REV_OLD", ReviewFullDatabaseID: 50, ReviewState: "DISMISSED",
				ReviewSubmittedAtUnix: 1700000050, ReviewCommitOID: testOtherOID, ReviewAuthor: reviewer,
			}}

			got := EvaluateStageA(in)
			want := OutcomeReviewPassed
			if mode == "merge_signal_approval" {
				want = OutcomeReadyToMerge
			}
			if got.Outcome != want {
				t.Fatalf("housekeeping dismissal should pass: got %q (%v), want %q", got.Outcome, got.BlockedBy, want)
			}
		})

		t.Run(mode+"/dismissed non-superseded review missing dismissal event fails closed incomplete", func(t *testing.T) {
			in := setupForMode(t, mode)
			approved := Review{
				ID: "REV_A", FullDatabaseID: 100, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer,
			}
			dismissedLater := Review{
				ID: "REV_D", FullDatabaseID: 200, State: "DISMISSED",
				SubmittedAtUnix: 1700000200, CommitOID: testHeadOID, Author: reviewer,
			}
			in.Snapshot.Reviews = []Review{approved, dismissedLater}
			in.Snapshot.LatestOpinionatedReviews = []Review{approved}
			in.Snapshot.ReviewDismissals = nil

			if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
				t.Fatalf("missing ReviewDismissedEvent got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
			}
		})
	}

	t.Run("merge_signal approval rejects self-approval by pr.author", func(t *testing.T) {
		in := makeCleanInput(t, PhaseMerge)
		in.ExitOnHumanGate = true
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.MergeSignal = config.MergeSignalPolicy{
				Mode: config.MergeSignalApproval,
				AllowedActors: []config.ActorRef{
					{ActorType: config.ActorTypeUser, DatabaseID: 1001}, // matches pr.author
				},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
		selfApprove := Review{
			ID: "REV_SELF", FullDatabaseID: 100, State: "APPROVED",
			SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: in.Snapshot.Author,
		}
		in.Snapshot.Reviews = []Review{selfApprove}
		in.Snapshot.LatestOpinionatedReviews = []Review{selfApprove}

		if got := EvaluateStageA(in); got.Outcome != OutcomeAwaitingHuman || got.SemanticState != SemanticAwaitingMergeSignal {
			t.Fatalf("self-approval should not satisfy merge_signal, got (%q,%q)", got.Outcome, got.SemanticState)
		}
	})

	t.Run("merge_signal label requires allow_advisory_label allowed_actors and marks advisory_signal", func(t *testing.T) {
		in := makeCleanInput(t, PhaseMerge)
		in.ExitOnHumanGate = true
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.MergeSignal = config.MergeSignalPolicy{
				Mode:               config.MergeSignalLabel,
				AllowAdvisoryLabel: true,
				Labels:             []string{"ready-to-merge"},
				AllowedActors: []config.ActorRef{
					{ActorType: config.ActorTypeUser, DatabaseID: 2001},
				},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
		in.Snapshot.Labels = []string{"ready-to-merge"}
		// Unauthorized labeler fails to satisfy.
		in.Snapshot.LabelEvents = []LabelEvent{{
			ID: "LE_1", CreatedAtUnix: 1700000100, LabelName: "ready-to-merge",
			Actor: &Actor{TypeName: "User", Login: "unauthorized", DatabaseID: 9999},
		}}
		if got := EvaluateStageA(in); got.Outcome != OutcomeAwaitingHuman {
			t.Fatalf("unauthorized labeler got %q, want awaiting_human", got.Outcome)
		}

		// Latest event by allowed actor satisfies and sets advisory_signal=true.
		in.Snapshot.LabelEvents = append(in.Snapshot.LabelEvents, LabelEvent{
			ID: "LE_2", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge",
			Actor: reviewer,
		})
		got := EvaluateStageA(in)
		if got.Outcome != OutcomeReadyToMerge || !got.AdvisorySignal {
			t.Fatalf("authorized label got (%q, advisory=%v), want (ready_to_merge, true)", got.Outcome, got.AdvisorySignal)
		}
	})
}

func TestCheckRunReviewerAndActionsAdvisoryGuard(t *testing.T) {
	t.Parallel()

	t.Run("check_run reviewer strict COMPLETED+SUCCESS only and failure always changes_requested", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			status     string
			conclusion string
			want       Outcome
		}{
			{"success", "COMPLETED", "SUCCESS", OutcomeReviewPassed},
			{"skipped_stays_pending", "COMPLETED", "SKIPPED", OutcomePending},
			{"neutral_stays_pending", "COMPLETED", "NEUTRAL", OutcomePending},
			{"in_progress_pending", "IN_PROGRESS", "", OutcomePending},
			{"failure_triggers_changes_requested_even_with_required_only", "COMPLETED", "FAILURE", OutcomeChangesRequested},
			{"cancelled_triggers_changes_requested", "COMPLETED", "CANCELLED", OutcomeChangesRequested},
		} {
			in := makeCleanInput(t, PhaseReview)
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Checks.RequiredOnly = true
				hp.Checks.AllowNonRequiredFail = true
				hp.Reviewers = []config.ReviewerRule{{
					Name:          "review-app",
					Mode:          config.ReviewerModeCheckRun,
					AppDatabaseID: 88888,
					CheckName:     "AI Code Review",
				}}
				uc.Hosts[config.DefaultHost] = hp
			})
			in.Snapshot.HeadCommit.CheckRuns = append(
				in.Snapshot.HeadCommit.CheckRuns,
				makeExternalCheckRun("CR_rev", "AI Code Review", 88888, tc.status, tc.conclusion, 10, 20, false),
			)
			got := EvaluateStageA(in)
			if got.Outcome != tc.want {
				t.Errorf("%s: got %q, want %q", tc.name, got.Outcome, tc.want)
			}
		}
	})

	t.Run("unified Actions advisory guard rejects without opt-in and marks advisory with opt-in", func(t *testing.T) {
		// Unvalidated in-memory struct bypassing config parser must still fail closed.
		inDisallowed := makeCleanInput(t, PhaseReview)
		inDisallowed.Policy.HostPolicy.AllowPRWorkflowReviewer = false
		inDisallowed.Policy.HostPolicy.Reviewers = []config.ReviewerRule{{
			Name:       "gha-bot",
			Mode:       config.ReviewerModeFormalReview,
			ActorType:  config.ActorTypeBot,
			DatabaseID: config.GitHubActionsBotUserID,
		}}
		if got := EvaluateStageA(inDisallowed); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("disallowed Actions reviewer got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}

		// With allow_pr_workflow_reviewer=true, passes and marks advisory_signal=true.
		inAllowed := makeCleanInput(t, PhaseReview)
		inAllowed.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.AllowPRWorkflowReviewer = true
			hp.Reviewers = []config.ReviewerRule{{
				Name:               "gha-review",
				Mode:               config.ReviewerModeCheckRun,
				AppDatabaseID:      config.GitHubActionsAppID,
				CheckName:          "CI / test",
				WorkflowDatabaseID: 100001,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		got := EvaluateStageA(inAllowed)
		if got.Outcome != OutcomeReviewPassed || !got.AdvisorySignal {
			t.Fatalf("allowed Actions reviewer got (%q, advisory=%v), want (review_passed, true)", got.Outcome, got.AdvisorySignal)
		}
	})
}

func TestCommentScoreMatrixAndGuards(t *testing.T) {
	t.Parallel()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}
	otherUser := &Actor{TypeName: "User", Login: "someone-else", DatabaseID: 7777}
	scoreRegex := `(?m)^score:\s*(?P<score>\S+)\s+sha:\s*(?P<sha>[0-9a-fA-F]+)\s*$`
	pendingRegex := `(?m)^pending:\s*(?P<sha>[0-9a-fA-F]+)\s*$`

	makeScoreInput := func(t *testing.T) EvalInput {
		t.Helper()
		in := makeCleanInput(t, PhaseReview)
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name:              "review-bot",
				Mode:              config.ReviewerModeCommentScore,
				ActorType:         config.ActorTypeBot,
				DatabaseID:        12345678,
				ScoreBlockRegex:   scoreRegex,
				MinScore:          85.0,
				PendingBlockRegex: pendingRegex,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		return in
	}

	cases := []struct {
		name       string
		setup      func(*EvalInput)
		want       Outcome
		wantStatus ReviewerStatus
	}{
		{
			name: "exact 40-hex head passing score",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 90.5 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeReviewPassed,
			wantStatus: ReviewerStatusPassed,
		},
		{
			name: "below threshold triggers changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 78 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusBelowThreshold,
		},
		{
			name: "stale SHA stays pending and never falls back to older passing comment",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{
					{
						ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
						Body: "score: 99 sha: " + testHeadOID,
					},
					{
						ID: "IC_2", FullDatabaseID: 20, CreatedAtUnix: 1700000200, Author: bot,
						Body: "score: 99 sha: " + testOtherOID,
					},
				}
			},
			want:       OutcomePending,
			wantStatus: ReviewerStatusPending,
		},
		{
			name: "abbreviated SHA stays pending",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 95 sha: " + testHeadOID[:7],
				}}
			},
			want:       OutcomePending,
			wantStatus: ReviewerStatusPending,
		},
		{
			name: "uppercase SHA does not pass",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 95 sha: " + strings.ToUpper(testHeadOID),
				}}
			},
			want:       OutcomePending,
			wantStatus: ReviewerStatusPending,
		},
		{
			name: "unrelated unedited comment stays pending",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "Thanks for opening this PR!",
				}}
			},
			want:       OutcomePending,
			wantStatus: ReviewerStatusPending,
		},
		{
			name: "malformed score triggers changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: not-a-number sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusMalformedScore,
		},
		{
			name: "NaN score rejected",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: NaN sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusMalformedScore,
		},
		{
			name: "Inf score rejected",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: +Inf sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusMalformedScore,
		},
		{
			name: "underscore number rejected",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 1_00 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusMalformedScore,
		},
		{
			name: "conflicting score blocks trigger changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 95 sha: " + testHeadOID + "\nscore: 70 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusConflictingScoreBlocks,
		},
		{
			name: "pending_block_regex keeps review pending",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "pending: " + testHeadOID + "\nscore: 95 sha: " + testHeadOID,
				}}
			},
			want:       OutcomePending,
			wantStatus: ReviewerStatusPending,
		},
		{
			name: "comment deletion at or after C_latest triggers changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 95 sha: " + testHeadOID,
				}}
				in.Snapshot.CommentDeletions = []CommentDeletion{{
					ID: "CD_1", CreatedAtUnix: 1700000150, Actor: otherUser, DeletedCommentAuthor: bot,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusDeletedComment,
		},
		{
			name: "comment deletion before C_latest does not poison newer passing comment",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_2", FullDatabaseID: 20, CreatedAtUnix: 1700000200, Author: bot,
					Body: "score: 95 sha: " + testHeadOID,
				}}
				in.Snapshot.CommentDeletions = []CommentDeletion{{
					ID: "CD_1", CreatedAtUnix: 1700000100, Actor: bot, DeletedCommentAuthor: bot,
				}}
			},
			want:       OutcomeReviewPassed,
			wantStatus: ReviewerStatusPassed,
		},
		{
			name: "comment deletion when C_latest is nil at >= min(headFirstSeenAt, committedDate)",
			setup: func(in *EvalInput) {
				in.HeadFirstSeenAtUnix = 1700000050
				in.Snapshot.HeadCommit.CommittedAtUnix = 1700000000
				in.Snapshot.CommentDeletions = []CommentDeletion{{
					ID: "CD_1", CreatedAtUnix: 1700000020, DeletedCommentAuthor: bot,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusDeletedComment,
		},
		{
			name: "comment high-water regression triggers changes_requested",
			setup: func(in *EvalInput) {
				in.CommentHighWater = map[string]CommentHighWater{
					"review-bot": {
						ExpectedHead:                testHeadOID,
						MaxSeenCommentCreatedAtUnix: 1700000200,
						MaxSeenFullDatabaseID:       50,
					},
				}
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100, Author: bot,
					Body: "score: 95 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusDeletedComment,
		},
		{
			name: "third-party edit triggers changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100,
					LastEditedAtUnix: testInt64Ptr(1700000150),
					Author:           bot,
					Editor:           otherUser,
					Body:             "score: 99 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusTamperedComment,
		},
		{
			name: "self-edit with valid score passes",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100,
					LastEditedAtUnix: testInt64Ptr(1700000150),
					Author:           bot,
					Editor:           bot,
					Body:             "score: 95 sha: " + testHeadOID,
				}}
			},
			want:       OutcomeReviewPassed,
			wantStatus: ReviewerStatusPassed,
		},
		{
			name: "self-edit without valid score triggers changes_requested",
			setup: func(in *EvalInput) {
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 10, CreatedAtUnix: 1700000100,
					LastEditedAtUnix: testInt64Ptr(1700000150),
					Author:           bot,
					Editor:           bot,
					Body:             "score block removed",
				}}
			},
			want:       OutcomeChangesRequested,
			wantStatus: ReviewerStatusEditedWithoutScore,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := makeScoreInput(t)
			tc.setup(&in)
			got := EvaluateStageA(in)
			if got.Outcome != tc.want {
				t.Fatalf("got outcome %q (%v), want %q", got.Outcome, got.BlockedBy, tc.want)
			}
			if len(got.Reviewers) != 1 || got.Reviewers[0].Status != tc.wantStatus {
				t.Fatalf("got reviewers %+v, want status %q", got.Reviewers, tc.wantStatus)
			}
		})
	}
}

func TestThreadsOutdatedPolicy(t *testing.T) {
	t.Parallel()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}

	inBlock := makeCleanInput(t, PhaseReview)
	inBlock.Snapshot.ReviewThreads = []ReviewThread{
		{ID: "PRRT_resolved", IsResolved: true, IsOutdated: false, Path: "a.go", Line: testIntPtr(1), Author: bot},
		{ID: "PRRT_outdated", IsResolved: false, IsOutdated: true, Path: "b.go", Line: testIntPtr(10), Author: bot},
	}
	gotBlock := EvaluateStageA(inBlock)
	if gotBlock.Outcome != OutcomeChangesRequested || gotBlock.UnresolvedThreads.Total != 1 || gotBlock.UnresolvedThreads.Outdated != 1 || len(gotBlock.UnresolvedThreads.Items) != 1 {
		t.Fatalf("block policy got (%q, threads=%+v), want changes_requested with 1 blocking item", gotBlock.Outcome, gotBlock.UnresolvedThreads)
	}

	inIgnore := inBlock
	inIgnore.Policy = makePolicy(t, func(uc *config.UserConfig) {
		hp := uc.Hosts[config.DefaultHost]
		hp.Threads.OutdatedPolicy = config.OutdatedIgnore
		uc.Hosts[config.DefaultHost] = hp
	})
	gotIgnore := EvaluateStageA(inIgnore)
	if gotIgnore.Outcome != OutcomeReviewPassed || gotIgnore.UnresolvedThreads.Total != 1 || gotIgnore.UnresolvedThreads.Outdated != 1 || len(gotIgnore.UnresolvedThreads.Items) != 0 {
		t.Fatalf("ignore policy got (%q, threads=%+v), want review_passed with 0 blocking items", gotIgnore.Outcome, gotIgnore.UnresolvedThreads)
	}
}

func TestStageBWithholdingRetryRecoveryAndSettlement(t *testing.T) {
	t.Parallel()

	t.Run("MaxSettleObservationGapSeconds formula", func(t *testing.T) {
		if got := MaxSettleObservationGapSeconds(30); got != 300 {
			t.Errorf("maxInterval=30 -> %d, want 300", got)
		}
		if got := MaxSettleObservationGapSeconds(90); got != 300 {
			t.Errorf("maxInterval=90 -> %d, want 300", got)
		}
		if got := MaxSettleObservationGapSeconds(120); got != 360 {
			t.Errorf("maxInterval=120 -> %d, want 360", got)
		}
	})

	t.Run("fail_fast=false withholds ci_failed while pending checks run and recovers on retry", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		suite1 := makeActionsSuite("CS_1", 100001, "Unit", 10, 1, "pull_request", "COMPLETED", "FAILURE")
		suite2 := makeActionsSuite("CS_2", 100002, "Lint", 20, 1, "pull_request", "IN_PROGRESS", "")
		in.Snapshot.HeadCommit.CheckSuites = []CheckSuite{suite1, suite2}
		in.Snapshot.HeadCommit.CheckRuns = []CheckRun{
			makeActionsCheckRun("CR_1", "CI / test", suite1, "COMPLETED", "FAILURE", true),
			makeActionsCheckRun("CR_2", "CI / lint", suite2, "IN_PROGRESS", "", false),
		}

		opts := StageBOptionsForPhase(in.Policy, PhaseReview)
		if opts.FailFast {
			t.Fatalf("default fail_fast_review should be false")
		}

		var sb StageBState
		sa1 := EvaluateStageA(in)
		if sa1.Outcome != OutcomeCIFailed || !sa1.HasPendingActiveChecks {
			t.Fatalf("Stage A must classify failure unconditionally with pending=true, got (%q, pending=%v)", sa1.Outcome, sa1.HasPendingActiveChecks)
		}
		r1 := sb.Observe(sa1, 1000, 900, opts)
		if r1.Outcome != OutcomePending || !r1.Withheld || sb.Settled {
			t.Fatalf("Stage B should withhold ci_failed while other check runs, got %+v", r1)
		}

		// With fail_fast=true, emits ci_failed immediately.
		optsFast := opts
		optsFast.FailFast = true
		var sbFast StageBState
		if rFast := sbFast.Observe(sa1, 1000, 900, optsFast); rFast.Outcome != OutcomeCIFailed || rFast.Withheld {
			t.Fatalf("fail_fast=true should emit ci_failed immediately, got %+v", rFast)
		}

		// Same-head runner-loss auto-retry passes both checks -> recovers cleanly to settled review_passed!
		suite1Retry := makeActionsSuite("CS_1r", 100001, "Unit", 10, 2, "pull_request", "COMPLETED", "SUCCESS")
		suite2Done := makeActionsSuite("CS_2", 100002, "Lint", 20, 1, "pull_request", "COMPLETED", "SUCCESS")
		in.Snapshot.HeadCommit.CheckSuites = []CheckSuite{suite1, suite1Retry, suite2Done}
		in.Snapshot.HeadCommit.CheckRuns = []CheckRun{
			makeActionsCheckRun("CR_1", "CI / test", suite1, "COMPLETED", "FAILURE", true),
			makeActionsCheckRun("CR_1r", "CI / test", suite1Retry, "COMPLETED", "SUCCESS", true),
			makeActionsCheckRun("CR_2", "CI / lint", suite2Done, "COMPLETED", "SUCCESS", false),
		}
		sa2 := EvaluateStageA(in)
		r2 := sb.Observe(sa2, 1030, 900, opts)
		if r2.Outcome != OutcomePending || !r2.Settling {
			t.Fatalf("first green after recovery should be settling, got %+v", r2)
		}
		r3 := sb.Observe(sa2, 1050, 900, opts)
		if r3.Outcome != OutcomeReviewPassed || !r3.GraceSettled || !sb.Settled {
			t.Fatalf("second green after settle window should settle, got %+v", r3)
		}

		// Conversely, if all checks finish with failure still present, emits ci_failed.
		inStillFail := makeCleanInput(t, PhaseReview)
		inStillFail.Snapshot.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
		saFail := EvaluateStageA(inStillFail)
		var sb2 StageBState
		rFail := sb2.Observe(saFail, 1000, 900, opts)
		if rFail.Outcome != OutcomeCIFailed || rFail.Withheld {
			t.Fatalf("all finished with failure should emit ci_failed, got %+v", rFail)
		}
	})

	t.Run("settlement resets on policy change fingerprint change head change gap > maxGap backward clock and Reset", func(t *testing.T) {
		in := makeCleanInput(t, PhaseMerge)
		sa := EvaluateStageA(in)
		opts := StageBOptions{
			GraceAfterPushSeconds:  45,
			SettleWindowSeconds:    15,
			PollMaxIntervalSeconds: 90, // maxGap = 300
			FailFast:               true,
		}

		var sb StageBState
		// Observation 1 at t=1000 (head pushed at 990 -> grace not elapsed, obs=1).
		if r := sb.Observe(sa, 1000, 990, opts); r.Outcome != OutcomePending || sb.Settled {
			t.Fatalf("obs 1 should settle-wait, got %+v", r)
		}
		// Observation 2 at t=1020 (settle elapsed 20>=15, obs=2, but grace 30<45).
		if r := sb.Observe(sa, 1020, 990, opts); r.Outcome != OutcomePending || sb.Settled {
			t.Fatalf("obs 2 before grace should wait, got %+v", r)
		}
		// Observation 3 at t=1040 (grace 50>=45, settle 40>=15, obs=3) -> settled!
		if r := sb.Observe(sa, 1040, 990, opts); r.Outcome != OutcomeReadyToMerge || !r.GraceSettled || !sb.Settled {
			t.Fatalf("obs 3 should settle, got %+v", r)
		}

		// Exact maxGap (300s) keeps settled.
		if r := sb.Observe(sa, 1340, 990, opts); r.Outcome != OutcomeReadyToMerge || !sb.Settled {
			t.Fatalf("exact maxGap=300s should stay settled, got %+v", r)
		}

		// Gap > maxGap (301s) resets settled!
		if r := sb.Observe(sa, 1641, 990, opts); r.Outcome != OutcomePending || sb.Settled || sb.GreenObservationCount != 1 {
			t.Fatalf("gap 301s > 300s must reset settled, got %+v state=%+v", r, sb)
		}
		// Re-settle at 1660.
		if r := sb.Observe(sa, 1660, 990, opts); r.Outcome != OutcomeReadyToMerge || !sb.Settled {
			t.Fatalf("expected re-settle at 1660, got %+v", r)
		}

		// Backward wall clock resets settled!
		if r := sb.Observe(sa, 1659, 990, opts); r.Outcome != OutcomePending || sb.Settled || sb.GreenObservationCount != 1 {
			t.Fatalf("backward clock must reset settled, got %+v state=%+v", r, sb)
		}
		sb.Observe(sa, 1680, 990, opts)
		if !sb.Settled {
			t.Fatalf("expected re-settled before policy mutation test")
		}

		// Policy digest change resets settled!
		saPol := sa
		saPol.PolicyDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		if r := sb.Observe(saPol, 1700, 990, opts); r.Outcome != OutcomePending || sb.Settled {
			t.Fatalf("policy change must reset settled, got %+v", r)
		}
		sb.Observe(saPol, 1720, 990, opts)

		// Snapshot fingerprint change resets settled!
		saFP := saPol
		saFP.SnapshotFingerprint = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		if r := sb.Observe(saFP, 1740, 990, opts); r.Outcome != OutcomePending || sb.Settled {
			t.Fatalf("fingerprint change must reset settled, got %+v", r)
		}
		sb.Observe(saFP, 1760, 990, opts)

		// Expected head change resets settled!
		saHead := saFP
		saHead.ExpectedHead = testOtherOID
		if r := sb.Observe(saHead, 1780, 990, opts); r.Outcome != OutcomePending || sb.Settled {
			t.Fatalf("head change must reset settled, got %+v", r)
		}
		sb.Observe(saHead, 1800, 990, opts)

		// Explicit Reset clears settled.
		sb.Reset()
		if sb.Settled || sb.AllGreenSinceUnix != nil || sb.GreenObservationCount != 0 {
			t.Fatalf("Reset did not clear state: %+v", sb)
		}
	})

	t.Run("grace==0 and settle==0 settles immediately on first observation", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		sa := EvaluateStageA(in)
		var sb StageBState
		r := sb.Observe(sa, 1000, 1000, StageBOptions{
			GraceAfterPushSeconds:  0,
			SettleWindowSeconds:    0,
			PollMaxIntervalSeconds: 90,
		})
		if r.Outcome != OutcomeReviewPassed || !r.GraceSettled || !sb.Settled {
			t.Fatalf("grace=0 && settle=0 should settle immediately, got %+v", r)
		}
	})
}

func TestSnapshotFingerprintSemanticMutationAndInvariance(t *testing.T) {
	t.Parallel()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}
	reviewer := &Actor{TypeName: "User", Login: "reviewer-one", DatabaseID: 2001}

	baseInput := func(t *testing.T) EvalInput {
		t.Helper()
		in := makeCleanInput(t, PhaseMerge)
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name:            "review-bot",
				Mode:            config.ReviewerModeCommentScore,
				ActorType:       config.ActorTypeBot,
				DatabaseID:      12345678,
				ScoreBlockRegex: `score=(?P<score>[0-9.]+) sha=(?P<sha>[0-9a-f]{40})`,
				MinScore:        85,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		suite2 := makeActionsSuite("CS_2", 100002, "Lint", 5, 1, "pull_request", "COMPLETED", "SUCCESS")
		in.Snapshot.HeadCommit.CheckSuites = append(in.Snapshot.HeadCommit.CheckSuites, suite2)
		in.Snapshot.HeadCommit.CheckRuns = append(
			in.Snapshot.HeadCommit.CheckRuns,
			makeActionsCheckRun("CR_2", "CI / lint", suite2, "COMPLETED", "SUCCESS", false),
		)
		in.Snapshot.HeadCommit.StatusContexts = []StatusContext{
			{ID: "SC_1", Context: "ext/a", State: "SUCCESS", CreatedAtUnix: 10, UpdatedAtUnix: 20, TargetURL: "https://a.example.com/1"},
			{ID: "SC_2", Context: "ext/b", State: "SUCCESS", CreatedAtUnix: 10, UpdatedAtUnix: 20, TargetURL: "https://b.example.com/2"},
		}
		rev1 := Review{ID: "R_1", FullDatabaseID: 10, State: "APPROVED", SubmittedAtUnix: 100, CommitOID: testHeadOID, Author: reviewer, AuthorAssociation: "MEMBER"}
		in.Snapshot.Reviews = []Review{rev1}
		in.Snapshot.LatestOpinionatedReviews = []Review{rev1}
		in.Snapshot.IssueComments = []IssueComment{
			{ID: "IC_1", FullDatabaseID: 100, CreatedAtUnix: 100, Author: bot, Body: "score=90 sha=" + testHeadOID},
		}
		in.Snapshot.Labels = []string{"alpha", "beta"}
		in.Snapshot.LabelEvents = []LabelEvent{
			{ID: "LE_1", CreatedAtUnix: 100, LabelName: "alpha", Actor: reviewer},
		}
		in.Snapshot.ReviewThreads = []ReviewThread{
			{ID: "T_1", IsResolved: false, IsOutdated: false, Path: "a.go", Line: testIntPtr(10), Author: bot},
			{ID: "T_2", IsResolved: false, IsOutdated: true, Path: "b.go", Line: testIntPtr(20), Author: bot},
		}
		return in
	}

	base := baseInput(t)
	baseFP := ComputeSnapshotFingerprint(base)
	if !strings.HasPrefix(baseFP, "sha256:") || len(baseFP) != len("sha256:")+64 {
		t.Fatalf("invalid fingerprint format: %q", baseFP)
	}
	if saFP := EvaluateStageA(base).SnapshotFingerprint; saFP != baseFP {
		t.Fatalf("EvaluateStageA fingerprint %q != ComputeSnapshotFingerprint %q", saFP, baseFP)
	}

	// Non-semantic mutations MUST leave snapshot_fingerprint identical.
	nonSemantic := baseInput(t)
	nonSemantic.Snapshot.RateLimitCost = 99
	nonSemantic.Snapshot.RateLimitRemaining = 123
	nonSemantic.Snapshot.ObservedAtUnix = 1999999999
	nonSemantic.Snapshot.UpdatedAtUnix = 1999999999
	nonSemantic.Snapshot.HeadCommit.CheckSuites = []CheckSuite{
		nonSemantic.Snapshot.HeadCommit.CheckSuites[1],
		nonSemantic.Snapshot.HeadCommit.CheckSuites[0],
	}
	nonSemantic.Snapshot.HeadCommit.CheckRuns = []CheckRun{
		nonSemantic.Snapshot.HeadCommit.CheckRuns[1],
		nonSemantic.Snapshot.HeadCommit.CheckRuns[0],
	}
	nonSemantic.Snapshot.HeadCommit.CheckRuns[0].DetailsURL = "https://changed.example.com/path"
	nonSemantic.Snapshot.HeadCommit.StatusContexts = []StatusContext{
		nonSemantic.Snapshot.HeadCommit.StatusContexts[1],
		nonSemantic.Snapshot.HeadCommit.StatusContexts[0],
	}
	nonSemantic.Snapshot.Labels = []string{"beta", "alpha"}
	nonSemantic.Snapshot.ReviewThreads = []ReviewThread{
		nonSemantic.Snapshot.ReviewThreads[1],
		nonSemantic.Snapshot.ReviewThreads[0],
	}
	nonSemantic.Snapshot.Reviews = append(nonSemantic.Snapshot.Reviews,
		Review{ID: "R_COMMENT", FullDatabaseID: 999, State: "COMMENTED", SubmittedAtUnix: 500, Author: reviewer},
		Review{ID: "R_PEND", FullDatabaseID: 1000, State: "PENDING", SubmittedAtUnix: 501, Author: reviewer},
	)
	if got := ComputeSnapshotFingerprint(nonSemantic); got != baseFP {
		t.Fatalf("non-semantic mutation changed fingerprint: got %q, want %q", got, baseFP)
	}

	// Every semantic field mutation MUST change snapshot_fingerprint.
	semanticMutations := []struct {
		name string
		fn   func(*EvalInput)
	}{
		{"phase", func(in *EvalInput) { in.Phase = PhaseReview }},
		{"repo_id", func(in *EvalInput) { in.Snapshot.RepoID = 111111 }},
		{"base_ref", func(in *EvalInput) { in.Snapshot.BaseRefName = "release" }},
		{"base_oid", func(in *EvalInput) { in.Snapshot.BaseRefOID = testOtherOID }},
		{"expected_head", func(in *EvalInput) { in.ExpectedHead = testOtherOID }},
		{"policy_digest", func(in *EvalInput) {
			in.Policy.PolicyDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
		}},
		{"authoritative_commit", func(in *EvalInput) {
			in.Snapshot.PotentialMergeCommit = &CommitChecks{
				OID:            testPMCOID,
				StatusContexts: []StatusContext{{ID: "SC_p", Context: "p", State: "SUCCESS"}},
			}
		}},
		{"suite_run_attempt", func(in *EvalInput) { in.Snapshot.HeadCommit.CheckSuites[0].WorkflowRun.RunAttempt = 2 }},
		{"check_run_conclusion", func(in *EvalInput) { in.Snapshot.HeadCommit.CheckRuns[0].Conclusion = "FAILURE" }},
		{"check_run_is_required", func(in *EvalInput) { in.Snapshot.HeadCommit.CheckRuns[1].IsRequired = true }},
		{"status_context_state", func(in *EvalInput) { in.Snapshot.HeadCommit.StatusContexts[0].State = "FAILURE" }},
		{"review_state", func(in *EvalInput) { in.Snapshot.Reviews[0].State = "CHANGES_REQUESTED" }},
		{"review_dismissal", func(in *EvalInput) {
			in.Snapshot.ReviewDismissals = []ReviewDismissal{{
				ID: "RD_1", CreatedAtUnix: 200, ReviewID: "R_1", ReviewFullDatabaseID: 10,
				ReviewSubmittedAtUnix: 100, ReviewCommitOID: testHeadOID, ReviewAuthor: reviewer,
			}}
		}},
		{"comment_body_hash", func(in *EvalInput) { in.Snapshot.IssueComments[0].Body = "score=91 sha=" + testHeadOID }},
		{"comment_deletion", func(in *EvalInput) {
			in.Snapshot.CommentDeletions = []CommentDeletion{{ID: "CD_1", CreatedAtUnix: 150, DeletedCommentAuthor: bot}}
		}},
		{"label_added", func(in *EvalInput) { in.Snapshot.Labels = append(in.Snapshot.Labels, "gamma") }},
		{"label_event_actor", func(in *EvalInput) { in.Snapshot.LabelEvents[0].Actor = bot }},
		{"thread_resolved", func(in *EvalInput) { in.Snapshot.ReviewThreads[0].IsResolved = true }},
		{"thread_outdated", func(in *EvalInput) { in.Snapshot.ReviewThreads[0].IsOutdated = true }},
		{"is_draft", func(in *EvalInput) { in.Snapshot.IsDraft = true }},
		{"is_in_merge_queue", func(in *EvalInput) { in.Snapshot.IsInMergeQueue = true }},
		{"mergeable", func(in *EvalInput) { in.Snapshot.Mergeable = "CONFLICTING" }},
		{"merge_state_status", func(in *EvalInput) { in.Snapshot.MergeStateStatus = "BEHIND" }},
		{"review_decision", func(in *EvalInput) { in.Snapshot.ReviewDecision = "REVIEW_REQUIRED" }},
		{"state_closed", func(in *EvalInput) { in.Snapshot.State = "CLOSED" }},
	}

	for _, tc := range semanticMutations {
		in := baseInput(t)
		tc.fn(&in)
		if got := ComputeSnapshotFingerprint(in); got == baseFP {
			t.Errorf("semantic mutation %q did not change snapshot_fingerprint", tc.name)
		}
	}
}

func TestCaretControlAmbiguityFailsClosed(t *testing.T) {
	t.Parallel()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}

	cases := []struct {
		name   string
		mutate func(*EvalInput)
	}{
		{"check_run_name", func(in *EvalInput) {
			in.Snapshot.HeadCommit.CheckRuns[0].Name = "CI / ^@test"
		}},
		{"status_context_name", func(in *EvalInput) {
			in.Snapshot.HeadCommit.StatusContexts = []StatusContext{{
				ID: "SC_1", Context: "deploy/^[prod", State: "SUCCESS",
			}}
		}},
		{"branch_name", func(in *EvalInput) {
			in.Snapshot.BaseRefName = "main^_"
		}},
		{"label_name", func(in *EvalInput) {
			in.Snapshot.Labels = []string{"ready^G"}
		}},
		{"ruleset_required_context", func(in *EvalInput) {
			in.Snapshot.BaseRef.Rules = []RepositoryRule{{
				Type:                 "REQUIRED_STATUS_CHECKS",
				ParametersPresent:    true,
				RequiredStatusChecks: []RulesetStatusCheck{{Context: "build^H", IntegrationID: 0}},
			}}
		}},
		{"branch_protection_required_context", func(in *EvalInput) {
			in.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusChecks[0].Context = "CI^Mtest"
		}},
		{"comment_score_body", func(in *EvalInput) {
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Reviewers = []config.ReviewerRule{{
					Name:            "review-bot",
					Mode:            config.ReviewerModeCommentScore,
					ActorType:       config.ActorTypeBot,
					DatabaseID:      12345678,
					ScoreBlockRegex: `score=(?P<score>[0-9.]+) sha=(?P<sha>[0-9a-f]{40})`,
					MinScore:        85,
				}}
				uc.Hosts[config.DefaultHost] = hp
			})
			in.Snapshot.IssueComments = []IssueComment{{
				ID: "IC_1", FullDatabaseID: 1, CreatedAtUnix: 100, Author: bot,
				Body: "score=99 sha=" + testHeadOID + " ^[31m",
			}}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := makeCleanInput(t, PhaseReview)
			// Even with trust_configured_required_baseline=true, caret ambiguity MUST fail closed!
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Checks.TrustConfiguredRequiredBaseline = true
				hp.Checks.RequiredChecks = []config.RequiredCheckRule{{Name: "CI / test", Type: config.CheckTypeAny}}
				uc.Hosts[config.DefaultHost] = hp
			})
			tc.mutate(&in)

			got := EvaluateStageA(in)
			if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
				t.Fatalf("caret ambiguity in %s got (%q, perm=%v), want permanent incomplete_snapshot", tc.name, got.Outcome, got.IncompletePermanent)
			}
			found := false
			for _, r := range got.IncompleteReasons {
				if r == "transport_sanitized_ambiguity" {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected transport_sanitized_ambiguity in reasons %v", got.IncompleteReasons)
			}
		})
	}
}

func TestVerdictSanitizationAndBodyFreeGuarantee(t *testing.T) {
	t.Parallel()

	const (
		canaryReviewBody  = "CANARY_RAW_REVIEW_PROSE_NEVER_EMIT"
		canaryCommentBody = "CANARY_RAW_COMMENT_PROSE_NEVER_EMIT"
		canaryThreadBody  = "CANARY_RAW_THREAD_PROSE_NEVER_EMIT"
		phishToken        = "phish-secret-token-xyz"
	)

	in := makeCleanInput(t, PhaseReview)
	in.Snapshot.HeadCommit.CheckRuns[0].Name = "\x1b[31mCI\x1b[0m / test\t\x07"
	in.Snapshot.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
	in.Snapshot.HeadCommit.CheckRuns[0].DetailsURL = "https://Evil.Example.COM/steal/path?token=" + phishToken + "#frag"
	in.Snapshot.Reviews = []Review{{
		ID: "R_1", FullDatabaseID: 1, State: "CHANGES_REQUESTED",
		SubmittedAtUnix: 1700000100, CommitOID: testHeadOID,
		Author:            &Actor{TypeName: "User", Login: "reviewer", DatabaseID: 2001},
		AuthorAssociation: "MEMBER",
		Body:              canaryReviewBody,
	}}
	in.Snapshot.LatestOpinionatedReviews = in.Snapshot.Reviews
	in.Snapshot.ReviewThreads = []ReviewThread{{
		ID: "PRRT_1", IsResolved: false, Path: "pkg/\x1b[32mmain.go\x1b[0m", Line: testIntPtr(42),
		Author: &Actor{TypeName: "Bot", Login: "bot\x00name", DatabaseID: 9001},
		Body:   canaryThreadBody,
	}}
	in.Snapshot.IssueComments = []IssueComment{{
		ID: "IC_1", FullDatabaseID: 1, CreatedAtUnix: 1700000100,
		Author: &Actor{TypeName: "Bot", Login: "bot", DatabaseID: 9001},
		Body:   canaryCommentBody,
	}}

	sa := EvaluateStageA(in)
	v := BuildStageAVerdict(in, sa, testObservedAt, -5)
	if v.WaitedSeconds != 0 {
		t.Errorf("negative waitedSeconds should clamp to 0, got %d", v.WaitedSeconds)
	}
	if v.URL != "https://github.com/owner/repo/pull/42" {
		t.Errorf("unexpected canonical URL: %q", v.URL)
	}
	if len(v.Checks.Failures) != 1 {
		t.Fatalf("expected 1 check failure, got %+v", v.Checks.Failures)
	}
	if v.Checks.Failures[0].Name != "CI / test " {
		t.Errorf("check name not sanitized: %q", v.Checks.Failures[0].Name)
	}
	if v.Checks.Failures[0].DetailsHost != "evil.example.com" {
		t.Errorf("details_host = %q, want evil.example.com", v.Checks.Failures[0].DetailsHost)
	}

	raw, err := MarshalVerdict(v)
	if err != nil {
		t.Fatalf("MarshalVerdict failed: %v", err)
	}
	encoded := string(raw)
	for _, forbidden := range []string{canaryReviewBody, canaryCommentBody, canaryThreadBody, phishToken, "\x1b", "\x00"} {
		if strings.Contains(encoded, forbidden) {
			t.Errorf("verdict JSON leaked forbidden content %q: %s", forbidden, encoded)
		}
	}
}

func TestHasPREligibleContext(t *testing.T) {
	t.Parallel()

	if HasPREligibleContext(nil) {
		t.Errorf("nil commit must not have PR-eligible context")
	}
	if HasPREligibleContext(&CommitChecks{}) {
		t.Errorf("empty commit must not have PR-eligible context")
	}
	// Empty external non-Actions CheckSuite with 0 CheckRuns must NOT flip authoritative commit.
	if HasPREligibleContext(&CommitChecks{
		CheckSuites: []CheckSuite{{ID: "CS_ext", AppDatabaseID: 99999, Status: "QUEUED"}},
	}) {
		t.Errorf("empty external CheckSuite without CheckRuns must return false")
	}
	// Non-eligible Actions suite and CheckRun must return false.
	dispatchSuite := makeActionsSuite("CS_d", 100, "Manual", 1, 1, "workflow_dispatch", "COMPLETED", "SUCCESS")
	if HasPREligibleContext(&CommitChecks{
		CheckSuites: []CheckSuite{dispatchSuite},
		CheckRuns:   []CheckRun{makeActionsCheckRun("CR_d", "job", dispatchSuite, "COMPLETED", "SUCCESS", false)},
	}) {
		t.Errorf("workflow_dispatch Actions suite/run must return false")
	}
	// CheckRun with nil suite and unresolved CheckSuiteID returns false.
	if HasPREligibleContext(&CommitChecks{
		CheckRuns: []CheckRun{{ID: "CR_orphan", Name: "orphan", CheckSuiteID: "missing"}},
	}) {
		t.Errorf("orphan CheckRun without suite must return false")
	}
	// PR-eligible Actions CheckRun referencing suite only inline returns true.
	prSuite := makeActionsSuite("CS_pr", 100, "CI", 1, 1, "pull_request", "COMPLETED", "SUCCESS")
	if !HasPREligibleContext(&CommitChecks{
		CheckRuns: []CheckRun{makeActionsCheckRun("CR_pr", "job", prSuite, "COMPLETED", "SUCCESS", false)},
	}) {
		t.Errorf("inline PR-eligible Actions CheckRun must return true")
	}
	// External non-Actions CheckRun returns true.
	if !HasPREligibleContext(&CommitChecks{
		CheckRuns: []CheckRun{makeExternalCheckRun("CR_e", "ext", 77777, "COMPLETED", "SUCCESS", 10, 20, false)},
	}) {
		t.Errorf("external non-Actions CheckRun must return true")
	}
	// StatusContext returns true.
	if !HasPREligibleContext(&CommitChecks{
		StatusContexts: []StatusContext{{ID: "SC_1", Context: "ci", State: "SUCCESS"}},
	}) {
		t.Errorf("StatusContext must return true")
	}
}

func TestVerdictBuilderEdgeCases(t *testing.T) {
	t.Parallel()

	in := makeCleanInput(t, PhaseMerge)
	in.HeadSource = ""
	in.Snapshot.Host = ""
	in.Policy = makePolicy(t, func(uc *config.UserConfig) {
		uc.GraceAfterPushSeconds = 0
		hp := uc.Hosts[config.DefaultHost]
		hp.Checks.AllowEmpty = true
		uc.Hosts[config.DefaultHost] = hp
	})
	in.Snapshot.State = "MERGED"
	in.Snapshot.MergeCommitOID = testMergeOID
	in.Snapshot.HeadCommit = nil

	sa := EvaluateStageA(in)
	v := BuildStageAVerdict(in, sa, testObservedAt, 10)
	if v.Host != config.DefaultHost || v.HeadSource != HeadSourcePinnedFlag {
		t.Errorf("expected default host and head_source, got (%q, %q)", v.Host, v.HeadSource)
	}
	if v.MergeCommitOID == nil || *v.MergeCommitOID != testMergeOID {
		t.Errorf("expected merge_commit_oid %q, got %v", testMergeOID, v.MergeCommitOID)
	}
	if len(v.ActiveOverrides) == 0 {
		t.Errorf("expected active_overrides to be populated")
	}

	// Missing required check names sanitized in verdict.
	inMissing := makeCleanInput(t, PhaseReview)
	inMissing.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusChecks[0].Context = "CI\x1b[31m / req\x1b[0m"
	inMissing.Snapshot.HeadCommit.CheckRuns = nil
	saMissing := EvaluateStageA(inMissing)
	vMissing := BuildStageAVerdict(inMissing, saMissing, testObservedAt, 5)
	if len(vMissing.Checks.MissingRequired) != 1 || vMissing.Checks.MissingRequired[0] != "CI / req" {
		t.Errorf("expected sanitized missing_required, got %v", vMissing.Checks.MissingRequired)
	}

	// Non-github.com host or invalid PR produces empty canonical URL.
	if got := canonicalPullURL("ghe.example.com", "owner/repo", 42); got != "" {
		t.Errorf("non-github.com URL should be empty, got %q", got)
	}
	if got := canonicalPullURL("github.com", "bad repo/name", 42); got != "" {
		t.Errorf("invalid repo URL should be empty, got %q", got)
	}
	if got := canonicalPullURL("github.com", "owner/repo", 0); got != "" {
		t.Errorf("PR 0 URL should be empty, got %q", got)
	}

	// extractDetailsHost edge cases.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"javascript:alert(1)", ""},
		{"ftp://files.example.com/a", ""},
		{"://bad-url", ""},
		{"https://", ""},
		{"http://Build.Example.Org:8080/run/1?x=1", "build.example.org"},
		{"https://ci.example.com/path#frag", "ci.example.com"},
	} {
		if got := extractDetailsHost(tc.raw); got != tc.want {
			t.Errorf("extractDetailsHost(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestEvaluatorAdditionalEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("CheckRun resolves suite via CheckSuiteID and handles QUEUED external run", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		suite := in.Snapshot.HeadCommit.CheckSuites[0]
		in.Snapshot.HeadCommit.CheckRuns[0].CheckSuite = nil
		in.Snapshot.HeadCommit.CheckRuns[0].CheckSuiteID = suite.ID
		// Add an external completed run plus a QUEUED run with StartedAtUnix=0 (must stay pending).
		doneExt := makeExternalCheckRun("CR_ext_done", "deploy-check", 55555, "COMPLETED", "SUCCESS", 100, 200, false)
		queuedExt := makeExternalCheckRun("CR_ext_q", "deploy-check", 55555, "QUEUED", "", 0, 0, false)
		in.Snapshot.HeadCommit.CheckRuns = append(in.Snapshot.HeadCommit.CheckRuns, doneExt, queuedExt)

		if got := EvaluateStageA(in); got.Outcome != OutcomePending {
			t.Fatalf("QUEUED external run with StartedAt=0 should stay pending, got %q", got.Outcome)
		}
	})

	t.Run("non-authoritative StatusContext and CheckSuite unsuperseded failures", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.HeadCommit.StatusContexts = []StatusContext{{
			ID: "SC_head_fail", Context: "legacy/status", State: "FAILURE",
			CreatedAtUnix: 10, UpdatedAtUnix: 20, TargetURL: "https://status.example.com/1",
		}}
		in.Snapshot.HeadCommit.CheckSuites = append(
			in.Snapshot.HeadCommit.CheckSuites,
			makeActionsSuite("CS_head_sf", 400001, "StartupBroken", 1, 1, "push", "COMPLETED", "STARTUP_FAILURE"),
		)
		pmcSuite := makeActionsSuite("CS_pmc", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "SUCCESS")
		in.Snapshot.PotentialMergeCommit = &CommitChecks{
			OID:         testPMCOID,
			CheckSuites: []CheckSuite{pmcSuite},
			CheckRuns:   []CheckRun{makeActionsCheckRun("CR_pmc", "CI / test", pmcSuite, "COMPLETED", "SUCCESS", true)},
		}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeCIFailed || len(got.Checks.Failures) != 2 {
			t.Fatalf("expected 2 unsuperseded non-auth failures, got (%q, failures=%+v)", got.Outcome, got.Checks.Failures)
		}
	})

	t.Run("branchProtection RequiredStatusCheckContexts fallback and Actions suite tie", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusChecks = []BranchProtectionCheck{}
		in.Snapshot.BaseRef.BranchProtectionRule.RequiredStatusCheckContexts = []string{"CI / test"}
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Fatalf("RequiredStatusCheckContexts fallback got %q, want review_passed", got.Outcome)
		}

		// Two distinct Actions suites with identical (wf, runNumber, runAttempt) and differing conclusions -> fail closed.
		inTie := makeCleanInput(t, PhaseReview)
		inTie.Snapshot.HeadCommit.CheckSuites = append(
			inTie.Snapshot.HeadCommit.CheckSuites,
			makeActionsSuite("CS_1_dup", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "FAILURE"),
		)
		if got := EvaluateStageA(inTie); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("Actions suite tie got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("formal_review reviewer changes_requested and ghost comment deletion", func(t *testing.T) {
		reviewer := &Actor{TypeName: "User", Login: "reviewer-one", DatabaseID: 2001}
		in := makeCleanInput(t, PhaseReview)
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name:       "sec-reviewer",
				Mode:       config.ReviewerModeFormalReview,
				ActorType:  config.ActorTypeUser,
				DatabaseID: 2001,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		crRev := Review{
			ID: "REV_CR", FullDatabaseID: 300, State: "CHANGES_REQUESTED",
			SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer, AuthorAssociation: "MEMBER",
		}
		in.Snapshot.Reviews = []Review{crRev}
		in.Snapshot.LatestOpinionatedReviews = []Review{crRev}
		got := EvaluateStageA(in)
		if got.Outcome != OutcomeChangesRequested || len(got.BlockedBy) != 1 || got.BlockedBy[0] != "reviewer:sec-reviewer:changes_requested" {
			t.Fatalf("formal_review CHANGES_REQUESTED got (%q, blocked=%v)", got.Outcome, got.BlockedBy)
		}

		// Ghost CommentDeletion (both DeletedCommentAuthor and Actor nil) fails closed incomplete_snapshot.
		inGhostDel := makeCleanInput(t, PhaseReview)
		inGhostDel.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name:            "score-bot",
				Mode:            config.ReviewerModeCommentScore,
				ActorType:       config.ActorTypeBot,
				DatabaseID:      12345678,
				ScoreBlockRegex: `score=(?P<score>[0-9.]+) sha=(?P<sha>[0-9a-f]{40})`,
				MinScore:        85,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		inGhostDel.Snapshot.CommentDeletions = []CommentDeletion{{ID: "CD_ghost", CreatedAtUnix: 1700000100}}
		if got := EvaluateStageA(inGhostDel); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("ghost CommentDeletion got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("merge_signal label caret ambiguity and null label actor fail closed", func(t *testing.T) {
		in := makeCleanInput(t, PhaseMerge)
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.MergeSignal = config.MergeSignalPolicy{
				Mode:               config.MergeSignalLabel,
				AllowAdvisoryLabel: true,
				Labels:             []string{"ship-it"},
				AllowedActors:      []config.ActorRef{{ActorType: config.ActorTypeUser, DatabaseID: 2001}},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
		in.Snapshot.Labels = []string{"ship-it"}
		in.Snapshot.LabelEvents = []LabelEvent{{
			ID: "LE_ghost", CreatedAtUnix: 1700000100, LabelName: "ship-it", Actor: nil,
		}}
		if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("null label event actor got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
		}
	})
}

func TestStageBNoWithholdOnMissingRequiredAfterStartupFailure(t *testing.T) {
	t.Parallel()

	// 0-job Actions STARTUP_FAILURE causes the required check to be missing,
	// with zero observed in-progress checks. Stage B must emit ci_failed
	// immediately even when fail_fast_review is false.
	in := makeCleanInput(t, PhaseReview)
	in.Snapshot.HeadCommit.CheckSuites = []CheckSuite{
		makeActionsSuite("CS_sf", 100001, "CI", 11, 1, "pull_request", "COMPLETED", "STARTUP_FAILURE"),
	}
	in.Snapshot.HeadCommit.CheckRuns = nil

	sa := EvaluateStageA(in)
	if sa.Outcome != OutcomeCIFailed {
		t.Fatalf("Stage A got %q, want ci_failed", sa.Outcome)
	}
	if len(sa.Checks.MissingRequired) != 1 || sa.Checks.MissingRequired[0] != "CI / test" {
		t.Fatalf("expected missing required CI / test, got %v", sa.Checks.MissingRequired)
	}
	if sa.HasPendingActiveChecks {
		t.Fatalf("HasPendingActiveChecks must be false when only missing_required exists without observed pending checks")
	}

	opts := StageBOptionsForPhase(in.Policy, PhaseReview)
	var sb StageBState
	res := sb.Observe(sa, 1000, 900, opts)
	if res.Outcome != OutcomeCIFailed || res.Withheld {
		t.Fatalf("Stage B must emit ci_failed immediately (not withhold), got %+v", res)
	}

	// Wildcard ruleset (integrationId <= 0) with required_only=true and
	// allow_non_required_fail=true must still classify a 0-job Actions
	// STARTUP_FAILURE as ci_failed when the wildcard required check is unmatched.
	inWildcard := makeCleanInput(t, PhaseReview)
	inWildcard.Policy = makePolicy(t, func(uc *config.UserConfig) {
		hp := uc.Hosts[config.DefaultHost]
		hp.Checks.RequiredOnly = true
		hp.Checks.AllowNonRequiredFail = true
		uc.Hosts[config.DefaultHost] = hp
	})
	inWildcard.Snapshot.BaseRef.BranchProtectionRule = nil
	inWildcard.Snapshot.BaseRef.Rules = []RepositoryRule{{
		Type:                 "REQUIRED_STATUS_CHECKS",
		ParametersPresent:    true,
		RequiredStatusChecks: []RulesetStatusCheck{{Context: "CI / test", IntegrationID: -1}},
	}}
	inWildcard.Snapshot.HeadCommit.CheckSuites = []CheckSuite{
		makeActionsSuite("CS_sf_wc", 100001, "CI", 11, 1, "pull_request", "COMPLETED", "STARTUP_FAILURE"),
	}
	inWildcard.Snapshot.HeadCommit.CheckRuns = nil

	saWildcard := EvaluateStageA(inWildcard)
	if saWildcard.Outcome != OutcomeCIFailed || saWildcard.HasPendingActiveChecks {
		t.Fatalf("wildcard required_only 0-job startup failure got (%q, pending=%v), want (ci_failed, false)",
			saWildcard.Outcome, saWildcard.HasPendingActiveChecks)
	}

	// Positive counterpart: when the wildcard required check already passed,
	// a separate optional 0-job Actions STARTUP_FAILURE stays allowed under required_only.
	passingSuite := makeActionsSuite("CS_ok", 100001, "CI", 12, 1, "pull_request", "COMPLETED", "SUCCESS")
	inWildcard.Snapshot.HeadCommit.CheckSuites = []CheckSuite{
		passingSuite,
		makeActionsSuite("CS_opt_sf", 999999, "Optional", 1, 1, "pull_request", "COMPLETED", "STARTUP_FAILURE"),
	}
	inWildcard.Snapshot.HeadCommit.CheckRuns = []CheckRun{
		makeActionsCheckRun("CR_ok", "CI / test", passingSuite, "COMPLETED", "SUCCESS", true),
	}
	if got := EvaluateStageA(inWildcard); got.Outcome != OutcomeReviewPassed {
		t.Fatalf("optional 0-job startup failure after wildcard required passed got %q, want review_passed", got.Outcome)
	}
}

func TestOverlappingExternalCheckRunsAndDuplicateActionsRuns(t *testing.T) {
	t.Parallel()

	t.Run("overlapping external completed CheckRuns with differing outcomes fail closed", func(t *testing.T) {
		overlapCases := []struct {
			name    string
			aStart  int64
			aEnd    int64
			aConcl  string
			bStart  int64
			bEnd    int64
			bConcl  string
			wantErr bool
		}{
			{"nested_overlap_fail_inside_pass", 200, 250, "FAILURE", 100, 300, "SUCCESS", true},
			{"partial_overlap_pass_after_fail", 100, 250, "FAILURE", 200, 300, "SUCCESS", true},
			{"same_second_instant_fail_concurrent_pass", 100, 100, "FAILURE", 100, 200, "SUCCESS", true},
			{"exact_tie_differing", 100, 200, "FAILURE", 100, 200, "SUCCESS", true},
			{"missing_timestamps_differing", 0, 200, "FAILURE", 0, 300, "SUCCESS", true},
			{"sequential_non_overlapping_retry_passes", 100, 200, "FAILURE", 200, 300, "SUCCESS", false},
			{"strictly_later_retry_passes", 100, 200, "FAILURE", 210, 300, "SUCCESS", false},
			{"overlapping_identical_success_passes", 100, 250, "SUCCESS", 200, 300, "SUCCESS", false},
		}

		for _, tc := range overlapCases {
			t.Run(tc.name, func(t *testing.T) {
				in := makeCleanInput(t, PhaseReview)
				runA := makeExternalCheckRun("CR_ext_a", "lint", 77777, "COMPLETED", tc.aConcl, tc.aStart, tc.aEnd, false)
				runB := makeExternalCheckRun("CR_ext_b", "lint", 77777, "COMPLETED", tc.bConcl, tc.bStart, tc.bEnd, false)
				in.Snapshot.HeadCommit.CheckRuns = append(in.Snapshot.HeadCommit.CheckRuns, runA, runB)

				got := EvaluateStageA(in)
				if tc.wantErr {
					if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
						t.Fatalf("got (%q, perm=%v), want permanent incomplete_snapshot", got.Outcome, got.IncompletePermanent)
					}
				} else if got.Outcome != OutcomeReviewPassed {
					t.Fatalf("got %q (%v), want review_passed", got.Outcome, got.BlockedBy)
				}
			})
		}
	})

	t.Run("duplicate-name runs inside the same winning Actions CheckSuite fail closed on conflict", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		suite := in.Snapshot.HeadCommit.CheckSuites[0]
		failRun := makeActionsCheckRun("CR_fail", "CI / test", suite, "COMPLETED", "FAILURE", true)
		failRun.StartedAtUnix = 100
		failRun.CompletedAtUnix = 200
		spoofPass := makeActionsCheckRun("CR_spoof", "CI / test", suite, "COMPLETED", "SUCCESS", true)
		spoofPass.StartedAtUnix = 250
		spoofPass.CompletedAtUnix = 300
		in.Snapshot.HeadCommit.CheckRuns = []CheckRun{failRun, spoofPass}

		got := EvaluateStageA(in)
		if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("conflicting duplicate-name runs in same winning Actions suite got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}

		// Identical passing duplicate-name runs inside the same winning Actions suite succeed.
		pass1 := failRun
		pass1.Conclusion = "SUCCESS"
		in.Snapshot.HeadCommit.CheckRuns = []CheckRun{pass1, spoofPass}
		if got := EvaluateStageA(in); got.Outcome != OutcomeReviewPassed {
			t.Fatalf("identical passing duplicate-name runs got %q, want review_passed", got.Outcome)
		}
	})

	t.Run("Actions CheckSuite tie with empty IDs fails closed", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		s1 := makeActionsSuite("", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "SUCCESS")
		s2 := makeActionsSuite("", 100001, "CI", 10, 1, "pull_request", "COMPLETED", "FAILURE")
		in.Snapshot.HeadCommit.CheckSuites = []CheckSuite{s1, s2}
		in.Snapshot.HeadCommit.CheckRuns = nil

		if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("empty-ID conflicting Actions suites got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}
	})
}

func TestStickyCommentSelfEditAndDeletionValidation(t *testing.T) {
	t.Parallel()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}
	maintainer := &Actor{TypeName: "User", Login: "maintainer", DatabaseID: 2001}
	scoreRegex := `(?m)^score:\s*(?P<score>\S+)\s+sha:\s*(?P<sha>[0-9a-fA-F]+)\s*$`
	pendingRegex := `(?m)^pending:\s*(?P<sha>[0-9a-fA-F]+)\s*$`

	makeScoreInput := func(t *testing.T) EvalInput {
		t.Helper()
		in := makeCleanInput(t, PhaseReview)
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name:              "review-bot",
				Mode:              config.ReviewerModeCommentScore,
				ActorType:         config.ActorTypeBot,
				DatabaseID:        12345678,
				ScoreBlockRegex:   scoreRegex,
				MinScore:          85.0,
				PendingBlockRegex: pendingRegex,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
		return in
	}

	t.Run("self-edited sticky comment from older 40-hex SHA stays pending", func(t *testing.T) {
		for _, body := range []string{
			"score: 92 sha: " + testOtherOID,
			"pending: " + testOtherOID,
		} {
			in := makeScoreInput(t)
			in.Snapshot.IssueComments = []IssueComment{{
				ID: "IC_sticky", FullDatabaseID: 42, CreatedAtUnix: 1700000050,
				LastEditedAtUnix: testInt64Ptr(1700000100),
				Author:           bot,
				Editor:           bot,
				Body:             body,
			}}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomePending || got.Reviewers[0].Status != ReviewerStatusPending {
				t.Errorf("sticky self-edit %q got (%q, %q), want (pending, pending)", body, got.Outcome, got.Reviewers[0].Status)
			}
		}

		// Self-edited comment with malformed older score or stripped score triggers changes_requested.
		for _, body := range []string{
			"score: NaN sha: " + testOtherOID,
			"score: 95 sha: " + testOtherOID[:7],
			"edited comment with no score block",
		} {
			in := makeScoreInput(t)
			in.Snapshot.IssueComments = []IssueComment{{
				ID: "IC_strip", FullDatabaseID: 42, CreatedAtUnix: 1700000050,
				LastEditedAtUnix: testInt64Ptr(1700000100),
				Author:           bot,
				Editor:           bot,
				Body:             body,
			}}
			got := EvaluateStageA(in)
			if got.Outcome != OutcomeChangesRequested || got.Reviewers[0].Status != ReviewerStatusEditedWithoutScore {
				t.Errorf("corrupted self-edit %q got (%q, %q), want (changes_requested, edited_without_score)", body, got.Outcome, got.Reviewers[0].Status)
			}
		}
	})

	t.Run("CommentDeletedEvent fails closed on missing DeletedCommentAuthor bad DBID or zero timestamp", func(t *testing.T) {
		passingComment := IssueComment{
			ID: "IC_ok", FullDatabaseID: 42, CreatedAtUnix: 1700000100, Author: bot,
			Body: "score: 95 sha: " + testHeadOID,
		}

		// DeletedCommentAuthor == nil must fail closed even when Actor is a different valid user.
		inNilAuthor := makeScoreInput(t)
		inNilAuthor.Snapshot.IssueComments = []IssueComment{passingComment}
		inNilAuthor.Snapshot.CommentDeletions = []CommentDeletion{{
			ID: "CD_1", CreatedAtUnix: 1700000200, Actor: maintainer, DeletedCommentAuthor: nil,
		}}
		if got := EvaluateStageA(inNilAuthor); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Errorf("nil DeletedCommentAuthor with valid Actor got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}

		// DeletedCommentAuthor with Bot DatabaseID == 0 fails closed.
		inZeroID := makeScoreInput(t)
		inZeroID.Snapshot.IssueComments = []IssueComment{passingComment}
		inZeroID.Snapshot.CommentDeletions = []CommentDeletion{{
			ID: "CD_2", CreatedAtUnix: 1700000200, Actor: maintainer,
			DeletedCommentAuthor: &Actor{TypeName: "Bot", Login: "broken-bot", DatabaseID: 0},
		}}
		if got := EvaluateStageA(inZeroID); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Errorf("zero DBID DeletedCommentAuthor got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}

		// CreatedAtUnix <= 0 fails closed.
		inZeroTime := makeScoreInput(t)
		inZeroTime.Snapshot.IssueComments = []IssueComment{passingComment}
		inZeroTime.Snapshot.CommentDeletions = []CommentDeletion{{
			ID: "CD_3", CreatedAtUnix: 0, Actor: maintainer, DeletedCommentAuthor: maintainer,
		}}
		if got := EvaluateStageA(inZeroTime); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Errorf("zero timestamp CommentDeletion got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}

		// Concrete Mannequin DeletedCommentAuthor with positive timestamp is cleanly non-matching.
		inMannequin := makeScoreInput(t)
		inMannequin.Snapshot.IssueComments = []IssueComment{passingComment}
		inMannequin.Snapshot.CommentDeletions = []CommentDeletion{{
			ID: "CD_4", CreatedAtUnix: 1700000200, Actor: maintainer,
			DeletedCommentAuthor: &Actor{TypeName: "Mannequin", Login: "legacy"},
		}}
		if got := EvaluateStageA(inMannequin); got.Outcome != OutcomeReviewPassed {
			t.Errorf("Mannequin DeletedCommentAuthor got %q, want review_passed", got.Outcome)
		}
	})
}

func TestMidPaginationDismissalLabelTiesOpenBaseAndReviewIntegrity(t *testing.T) {
	t.Parallel()

	reviewer := &Actor{TypeName: "User", Login: "reviewer-one", DatabaseID: 2001}
	other := &Actor{TypeName: "User", Login: "unauthorized", DatabaseID: 9999}

	t.Run("mid-pagination dismissal of latestApprovedOnHead revokes approval", func(t *testing.T) {
		for _, matchBy := range []string{"same_order", "same_id"} {
			in := makeCleanInput(t, PhaseReview)
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.Reviewers = []config.ReviewerRule{{
					Name:       "sec-reviewer",
					Mode:       config.ReviewerModeFormalReview,
					ActorType:  config.ActorTypeUser,
					DatabaseID: 2001,
				}}
				uc.Hosts[config.DefaultHost] = hp
			})
			approved := Review{
				ID: "REV_A", FullDatabaseID: 100, State: "APPROVED",
				SubmittedAtUnix: 1700000100, CommitOID: testHeadOID, Author: reviewer,
			}
			in.Snapshot.Reviews = []Review{approved}
			in.Snapshot.LatestOpinionatedReviews = []Review{approved}

			dismissal := ReviewDismissal{
				ID: "RD_mid", CreatedAtUnix: 1700000200, PreviousReviewState: "APPROVED",
				ReviewID: "REV_A", ReviewFullDatabaseID: 100, ReviewState: "DISMISSED",
				ReviewSubmittedAtUnix: 1700000100, ReviewCommitOID: testHeadOID, ReviewAuthor: reviewer,
			}
			if matchBy == "same_order" {
				dismissal.ReviewID = "REV_OTHER_NODE_ID"
			} else {
				dismissal.ReviewFullDatabaseID = 99
				dismissal.ReviewSubmittedAtUnix = 1700000099
			}
			in.Snapshot.ReviewDismissals = []ReviewDismissal{dismissal}

			got := EvaluateStageA(in)
			if got.Outcome != OutcomePending || got.Reviewers[0].Status != ReviewerStatusRevoked {
				t.Errorf("%s: got (%q, %q), want (pending, revoked)", matchBy, got.Outcome, got.Reviewers[0].Status)
			}
		}
	})

	t.Run("same-second LABELED_EVENT ties fail closed regardless of ID order", func(t *testing.T) {
		makeLabelInput := func(events []LabelEvent) EvalInput {
			in := makeCleanInput(t, PhaseMerge)
			in.ExitOnHumanGate = true
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.MergeSignal = config.MergeSignalPolicy{
					Mode:               config.MergeSignalLabel,
					AllowAdvisoryLabel: true,
					Labels:             []string{"ready-to-merge"},
					AllowedActors:      []config.ActorRef{{ActorType: config.ActorTypeUser, DatabaseID: 2001}},
				}
				uc.Hosts[config.DefaultHost] = hp
			})
			in.Snapshot.Labels = []string{"ready-to-merge"}
			in.Snapshot.LabelEvents = events
			return in
		}

		// Mixed allowed + unauthorized at same maximal timestamp fails closed in BOTH ID orders.
		for _, events := range [][]LabelEvent{
			{
				{ID: "LE_a", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: reviewer},
				{ID: "LE_z", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: other},
			},
			{
				{ID: "LE_a", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: other},
				{ID: "LE_z", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: reviewer},
			},
		} {
			got := EvaluateStageA(makeLabelInput(events))
			if got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
				t.Fatalf("same-second mixed label tie got (%q, perm=%v), want permanent incomplete_snapshot",
					got.Outcome, got.IncompletePermanent)
			}
		}

		// Zero timestamp on configured present label event fails closed.
		gotZero := EvaluateStageA(makeLabelInput([]LabelEvent{
			{ID: "LE_0", CreatedAtUnix: 0, LabelName: "ready-to-merge", Actor: reviewer},
		}))
		if gotZero.Outcome != OutcomeIncompleteSnapshot || !gotZero.IncompletePermanent {
			t.Fatalf("zero timestamp label event got (%q, perm=%v), want permanent incomplete_snapshot",
				gotZero.Outcome, gotZero.IncompletePermanent)
		}

		// Same-second events BOTH from allowed actors pass cleanly.
		gotAllowed := EvaluateStageA(makeLabelInput([]LabelEvent{
			{ID: "LE_1", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: reviewer},
			{ID: "LE_2", CreatedAtUnix: 1700000200, LabelName: "ready-to-merge", Actor: reviewer},
		}))
		if gotAllowed.Outcome != OutcomeReadyToMerge || !gotAllowed.AdvisorySignal {
			t.Fatalf("same-second all-allowed labels got (%q, advisory=%v), want (ready_to_merge, true)",
				gotAllowed.Outcome, gotAllowed.AdvisorySignal)
		}
	})

	t.Run("open PR retargeted to wrong or disallowed base branch fails closed", func(t *testing.T) {
		// Retargeted to another allowed base branch != ExpectedBase.
		inWrongBase := makeCleanInput(t, PhaseReview)
		inWrongBase.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.AllowedBaseBranches = []string{"main", "release"}
			uc.Hosts[config.DefaultHost] = hp
		})
		inWrongBase.Snapshot.BaseRefName = "release"
		if got := EvaluateStageA(inWrongBase); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("open PR wrong base got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}

		// Targeting disallowed base branch even if ExpectedBase matches it.
		inDisallowed := makeCleanInput(t, PhaseMerge)
		inDisallowed.ExpectedBase = "staging"
		inDisallowed.Snapshot.BaseRefName = "staging"
		if got := EvaluateStageA(inDisallowed); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
			t.Fatalf("open PR disallowed base got (%q, perm=%v), want permanent incomplete_snapshot",
				got.Outcome, got.IncompletePermanent)
		}
	})

	t.Run("all non-COMMENTED non-PENDING reviews validated for state and metadata", func(t *testing.T) {
		badReviews := []struct {
			name string
			rev  Review
			inGH bool
		}{
			{"unknown_state", Review{ID: "R1", FullDatabaseID: 1, State: "FUTURE", SubmittedAtUnix: 100, CommitOID: testHeadOID, Author: other}, false},
			{"zero_dbid", Review{ID: "R2", FullDatabaseID: 0, State: "APPROVED", SubmittedAtUnix: 100, CommitOID: testHeadOID, Author: other}, false},
			{"zero_submitted_latest", Review{ID: "R3", FullDatabaseID: 3, State: "APPROVED", SubmittedAtUnix: 0, CommitOID: testHeadOID, Author: other}, true},
		}
		for _, tc := range badReviews {
			in := makeCleanInput(t, PhaseReview)
			if tc.inGH {
				in.Snapshot.LatestOpinionatedReviews = []Review{tc.rev}
			} else {
				in.Snapshot.Reviews = []Review{tc.rev}
			}
			if got := EvaluateStageA(in); got.Outcome != OutcomeIncompleteSnapshot || !got.IncompletePermanent {
				t.Errorf("%s: got (%q, perm=%v), want permanent incomplete_snapshot", tc.name, got.Outcome, got.IncompletePermanent)
			}
		}
	})

	t.Run("BuildStageAVerdict forces PointInTime true and BuildVerdict sanitizes OIDs and AuthorAssociation", func(t *testing.T) {
		in := makeCleanInput(t, PhaseReview)
		in.PointInTime = false
		in.Snapshot.BaseRefOID = "\x1b[31m" + testBaseOID + "\x00"
		in.Snapshot.PotentialMergeCommit = &CommitChecks{OID: "\x1b[32m" + testPMCOID + "\x07"}
		in.Snapshot.ReviewThreads = []ReviewThread{{
			ID: "PRRT_x", IsResolved: false, Path: "a.go", Line: testIntPtr(7),
			Author: reviewer, AuthorAssociation: "MEMBER\x1b[31m\x00",
		}}

		sa := EvaluateStageA(in)
		v := BuildStageAVerdict(in, sa, testObservedAt, 10)
		if !v.PointInTime || v.GraceSettled {
			t.Fatalf("BuildStageAVerdict must set PointInTime=true, GraceSettled=false; got (%v, %v)", v.PointInTime, v.GraceSettled)
		}
		if v.BaseOID != testBaseOID {
			t.Errorf("BaseOID not sanitized: %q", v.BaseOID)
		}
		if v.PotentialMergeOID == nil || *v.PotentialMergeOID != testPMCOID {
			t.Errorf("PotentialMergeOID not sanitized: %v", v.PotentialMergeOID)
		}
		if len(v.UnresolvedThreads.Items) != 1 || v.UnresolvedThreads.Items[0].AuthorAssociation != "MEMBER" {
			t.Errorf("AuthorAssociation not sanitized: %+v", v.UnresolvedThreads.Items)
		}

		// Also verify malformed MergeCommitOID is sanitized on a merged verdict.
		inMerged := makeCleanInput(t, PhaseMerge)
		inMerged.Snapshot.State = "MERGED"
		inMerged.Snapshot.MergeCommitOID = "\x1b[31mbad\x00oid"
		vMerged := BuildStageAVerdict(inMerged, EvaluateStageA(inMerged), testObservedAt, 0)
		if vMerged.MergeCommitOID == nil || *vMerged.MergeCommitOID != "badoid" {
			t.Errorf("MergeCommitOID not sanitized: %v", vMerged.MergeCommitOID)
		}
	})
}

func buildGoldenVerdicts(t *testing.T) map[string]Verdict {
	t.Helper()

	bot := &Actor{TypeName: "Bot", Login: "review-bot", DatabaseID: 12345678}
	approver := &Actor{TypeName: "User", Login: "maintainer-one", DatabaseID: 2001}
	scoreRegex := `(?m)^score:\s*(?P<score>[0-9.]+)\s+sha:\s*(?P<sha>[0-9a-f]{40})\s*$`

	// 1. review-changes-requested.json
	inReviewCR := makeCleanInput(t, PhaseReview)
	inReviewCR.Policy = makePolicy(t, func(uc *config.UserConfig) {
		hp := uc.Hosts[config.DefaultHost]
		hp.Reviewers = []config.ReviewerRule{{
			Name:            "review-bot",
			Mode:            config.ReviewerModeCommentScore,
			ActorType:       config.ActorTypeBot,
			DatabaseID:      12345678,
			ScoreBlockRegex: scoreRegex,
			MinScore:        85.0,
		}}
		uc.Hosts[config.DefaultHost] = hp
	})
	inReviewCR.Snapshot.IsDraft = true
	inReviewCR.Snapshot.MergeStateStatus = "DRAFT"
	inReviewCR.Snapshot.ReviewDecision = "REVIEW_REQUIRED"
	inReviewCR.Snapshot.PotentialMergeCommit = &CommitChecks{OID: testPMCOID}
	inReviewCR.Snapshot.IssueComments = []IssueComment{{
		ID: "IC_1", FullDatabaseID: 500, CreatedAtUnix: 1700000100, Author: bot,
		Body: "INTERNAL_PROSE_NEVER_EMIT\nscore: 78 sha: " + testHeadOID,
	}}
	inReviewCR.Snapshot.ReviewThreads = []ReviewThread{
		{
			ID: "PRRT_abc", IsResolved: false, IsOutdated: false,
			Path: "pkg/service/policy.go", Line: testIntPtr(93),
			Author: bot, AuthorAssociation: "NONE", Body: "THREAD_PROSE_NEVER_EMIT",
		},
		{
			ID: "PRRT_def", IsResolved: false, IsOutdated: false,
			Path: "pkg/service/policy.go", Line: testIntPtr(128),
			Author: bot, AuthorAssociation: "NONE", Body: "THREAD_PROSE_NEVER_EMIT_2",
		},
	}
	saReviewCR := EvaluateStageA(inReviewCR)
	var sbReviewCR StageBState
	resReviewCR := sbReviewCR.Observe(saReviewCR, testObservedAt, 1700000000, StageBOptionsForPhase(inReviewCR.Policy, PhaseReview))

	// 2. review-passed.json
	inReviewPass := makeCleanInput(t, PhaseReview)
	inReviewPass.Snapshot.IsDraft = true
	inReviewPass.Snapshot.MergeStateStatus = "DRAFT"
	inReviewPass.Snapshot.ReviewDecision = "REVIEW_REQUIRED"
	saReviewPass := EvaluateStageA(inReviewPass)
	var sbReviewPass StageBState
	optsReviewPass := StageBOptionsForPhase(inReviewPass.Policy, PhaseReview)
	sbReviewPass.Observe(saReviewPass, testObservedAt-30, 1700000000, optsReviewPass)
	resReviewPass := sbReviewPass.Observe(saReviewPass, testObservedAt, 1700000000, optsReviewPass)

	// 3. merge-ready.json
	inMergeReady := makeCleanInput(t, PhaseMerge)
	inMergeReady.Policy = makePolicy(t, func(uc *config.UserConfig) {
		hp := uc.Hosts[config.DefaultHost]
		hp.MergeSignal = config.MergeSignalPolicy{
			Mode: config.MergeSignalApproval,
			AllowedActors: []config.ActorRef{
				{ActorType: config.ActorTypeUser, DatabaseID: 2001},
			},
		}
		uc.Hosts[config.DefaultHost] = hp
	})
	approvalRev := Review{
		ID: "REV_1", FullDatabaseID: 900, State: "APPROVED",
		SubmittedAtUnix: 1700000200, CommitOID: testHeadOID,
		Author: approver, AuthorAssociation: "MEMBER", Body: "APPROVAL_PROSE_NEVER_EMIT",
	}
	inMergeReady.Snapshot.Reviews = []Review{approvalRev}
	inMergeReady.Snapshot.LatestOpinionatedReviews = []Review{approvalRev}
	saMergeReady := EvaluateStageA(inMergeReady)
	var sbMergeReady StageBState
	optsMergeReady := StageBOptionsForPhase(inMergeReady.Policy, PhaseMerge)
	sbMergeReady.Observe(saMergeReady, testObservedAt-30, 1700000000, optsMergeReady)
	resMergeReady := sbMergeReady.Observe(saMergeReady, testObservedAt, 1700000000, optsMergeReady)

	// 4. merge-different-head.json
	inMergeDiff := makeCleanInput(t, PhaseMerge)
	inMergeDiff.Snapshot.State = "MERGED"
	inMergeDiff.Snapshot.HeadRefOID = testOtherOID
	inMergeDiff.Snapshot.MergeCommitOID = ""
	inMergeDiff.Snapshot.HeadCommit = nil
	inMergeDiff.Snapshot.PotentialMergeCommit = nil
	inMergeDiff.Snapshot.Mergeable = "UNKNOWN"
	inMergeDiff.Snapshot.MergeStateStatus = "UNKNOWN"
	inMergeDiff.Snapshot.ReviewDecision = ""
	saMergeDiff := EvaluateStageA(inMergeDiff)
	var sbMergeDiff StageBState
	resMergeDiff := sbMergeDiff.Observe(saMergeDiff, testObservedAt, 1700000000, StageBOptionsForPhase(inMergeDiff.Policy, PhaseMerge))

	// 5. incomplete-snapshot.json
	inIncomplete := makeCleanInput(t, PhaseReview)
	inIncomplete.PointInTime = true
	inIncomplete.Snapshot.ViewerPermission = "READ"
	inIncomplete.Snapshot.BaseRef.BranchProtectionRule = nil
	saIncomplete := EvaluateStageA(inIncomplete)

	return map[string]Verdict{
		"review-changes-requested.json": BuildVerdict(inReviewCR, resReviewCR, testObservedAt, 94),
		"review-passed.json":            BuildVerdict(inReviewPass, resReviewPass, testObservedAt, 60),
		"merge-ready.json":              BuildVerdict(inMergeReady, resMergeReady, testObservedAt, 120),
		"merge-different-head.json":     BuildVerdict(inMergeDiff, resMergeDiff, testObservedAt, 15),
		"incomplete-snapshot.json":      BuildStageAVerdict(inIncomplete, saIncomplete, testObservedAt, 0),
	}
}

func TestVerdictV1GoldenFixtures(t *testing.T) {
	t.Parallel()

	verdicts := buildGoldenVerdicts(t)
	allowedTopKeys := []string{
		"schema", "phase", "merge_readiness_unchecked_in_review_phase", "grading_external",
		"point_in_time", "grace_settled", "head_source", "host", "repo_id", "repo", "pr", "url",
		"expected_base", "base_ref", "base_oid", "expected_head", "observed_head",
		"merge_commit_oid", "potential_merge_oid", "authoritative_checks_commit",
		"policy_digest", "active_overrides", "outcome", "semantic_state", "canonical_reason_key",
		"blocked_by", "merge_state", "mergeable", "review_decision", "is_draft",
		"is_in_merge_queue", "auto_merge_enabled", "required_inventory_source",
		"checks", "reviewers", "unresolved_threads", "advisory_signal",
		"observed_at", "waited_seconds",
	}
	sort.Strings(allowedTopKeys)

	fixtureDir := filepath.Join("..", "..", "testdata", "verdict-v1")
	for name, verdict := range verdicts {
		t.Run(name, func(t *testing.T) {
			gotBytes, err := MarshalVerdictIndent(verdict)
			if err != nil {
				t.Fatalf("MarshalVerdictIndent(%s): %v", name, err)
			}

			// Verify zero body prose leakage.
			for _, leak := range []string{"INTERNAL_PROSE_NEVER_EMIT", "THREAD_PROSE_NEVER_EMIT", "APPROVAL_PROSE_NEVER_EMIT"} {
				if bytes.Contains(gotBytes, []byte(leak)) {
					t.Fatalf("fixture %s leaked raw prose %q", name, leak)
				}
			}

			// Verify strict JSON parsing and exact top-level schema key set.
			parsed, err := strictjson.Parse(gotBytes)
			if err != nil {
				t.Fatalf("strictjson.Parse(%s): %v", name, err)
			}
			obj, ok := parsed.Object()
			if !ok {
				t.Fatalf("%s root is not JSON object", name)
			}
			gotKeys := make([]string, 0, len(obj))
			for k := range obj {
				gotKeys = append(gotKeys, k)
			}
			sort.Strings(gotKeys)
			if !reflect.DeepEqual(gotKeys, allowedTopKeys) {
				t.Fatalf("%s top-level keys mismatch:\ngot:  %v\nwant: %v", name, gotKeys, allowedTopKeys)
			}
			if _, hasBody := obj["body"]; hasBody {
				t.Fatalf("%s must not contain body field", name)
			}

			goldenPath := filepath.Join(fixtureDir, name)
			wantBytes, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden fixture %s: %v\ngenerated:\n%s", goldenPath, err, string(gotBytes))
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("golden fixture %s mismatch:\ngot:\n%s\nwant:\n%s", name, string(gotBytes), string(wantBytes))
			}
		})
	}
}
