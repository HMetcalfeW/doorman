package eval

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

const (
	maxDisplayRepoScalars   = 201
	maxDisplayNameScalars   = 128
	maxDisplayPathScalars   = 256
	maxDisplayReasonScalars = 160
	maxDisplayHostScalars   = 253
)

// EvaluateStageA runs the pure, deterministic Stage-A evidence evaluation over
// a pull-request snapshot without applying Stage-B grace, settle, or fail-fast
// withholding windows.
func EvaluateStageA(in EvalInput) StageAResult {
	snap := in.Snapshot
	policy := in.Policy.HostPolicy

	res := StageAResult{
		Phase:                   in.Phase,
		ExpectedBase:            in.ExpectedBase,
		ExpectedHead:            in.ExpectedHead,
		PolicyDigest:            in.Policy.PolicyDigest,
		BlockedBy:               []string{},
		RequiredInventorySource: inventorySourceNotApplicable,
		Checks: CheckSummary{
			MissingRequired: []string{},
			Failures:        []CheckFailure{},
		},
		Reviewers: []ReviewerResult{},
		UnresolvedThreads: ThreadSummary{
			Items: []ThreadItem{},
		},
	}

	if in.Phase != PhaseReview && in.Phase != PhaseMerge {
		res.SnapshotFingerprint = computeTerminalFingerprint(in)
		return failIncomplete(res, true, []string{"invalid_phase"})
	}

	// Terminal merged states are evaluated before open-PR check/inventory logic
	// so deleted head branches on merged PRs never fail closed.
	if snap.State == "MERGED" {
		res.SnapshotFingerprint = computeTerminalFingerprint(in)
		res.Checks.Complete = true
		var mismatches []string
		if !isValid40Hex(in.ExpectedHead) || snap.HeadRefOID != in.ExpectedHead {
			mismatches = append(mismatches, "merged_head_mismatch")
		}
		if snap.BaseRefName != in.ExpectedBase {
			mismatches = append(mismatches, "merged_base_mismatch")
		}
		if !isAllowedBaseBranch(snap.BaseRefName, policy.AllowedBaseBranches) {
			mismatches = append(mismatches, "merged_base_not_allowed")
		}
		if !isValid40Hex(snap.MergeCommitOID) {
			mismatches = append(mismatches, "merged_missing_merge_commit")
		}
		if len(mismatches) == 0 {
			res.Outcome = OutcomeMerged
			res.SemanticState = SemanticMerged
			res.CanonicalReasonKey = string(SemanticMerged)
			return res
		}
		res.Outcome = OutcomeMergedDifferentHead
		res.SemanticState = SemanticMergedDifferentHead
		res.CanonicalReasonKey = string(SemanticMergedDifferentHead)
		res.BlockedBy = mismatches
		return res
	}

	if snap.State == "CLOSED" {
		res.SnapshotFingerprint = computeTerminalFingerprint(in)
		res.Checks.Complete = true
		res.Outcome = OutcomeClosed
		res.SemanticState = SemanticClosed
		res.CanonicalReasonKey = string(SemanticClosed)
		return res
	}

	if isValid40Hex(snap.HeadRefOID) && isValid40Hex(in.ExpectedHead) && snap.HeadRefOID != in.ExpectedHead {
		res.SnapshotFingerprint = computeTerminalFingerprint(in)
		res.Checks.Complete = true
		res.Outcome = OutcomeStaleHead
		res.SemanticState = SemanticStaleHead
		res.CanonicalReasonKey = string(SemanticStaleHead)
		res.BlockedBy = []string{"stale_head"}
		return res
	}

	// Open matching-head evaluation: validate transport-ambiguity guards,
	// commit anchors, required-check inventory, checks, reviewers, and threads.
	var permIncomplete []string
	var transIncomplete []string

	if !snap.Complete {
		if snap.IncompletePermanent {
			if len(snap.IncompleteReasons) == 0 {
				permIncomplete = append(permIncomplete, "snapshot_incomplete")
			} else {
				permIncomplete = append(permIncomplete, snap.IncompleteReasons...)
			}
		} else {
			if len(snap.IncompleteReasons) == 0 {
				transIncomplete = append(transIncomplete, "snapshot_incomplete_transient")
			} else {
				transIncomplete = append(transIncomplete, snap.IncompleteReasons...)
			}
		}
	}

	if transportguard.HasCaretControlAmbiguity(snap.BaseRefName) || transportguard.HasCaretControlAmbiguity(in.ExpectedBase) {
		permIncomplete = append(permIncomplete, "transport_sanitized_ambiguity")
	}
	if snap.BaseRefName != in.ExpectedBase || !isAllowedBaseBranch(snap.BaseRefName, policy.AllowedBaseBranches) {
		permIncomplete = append(permIncomplete, "unauthorized_base_branch")
	}
	for _, lbl := range snap.Labels {
		if transportguard.HasCaretControlAmbiguity(lbl) {
			permIncomplete = append(permIncomplete, "transport_sanitized_ambiguity")
		}
	}
	if !isValid40Hex(in.ExpectedHead) {
		permIncomplete = append(permIncomplete, "invalid_expected_head")
	}
	if !isValid40Hex(snap.HeadRefOID) {
		permIncomplete = append(permIncomplete, "invalid_observed_head")
	}
	if snap.HeadCommit == nil || snap.HeadCommit.OID != in.ExpectedHead {
		permIncomplete = append(permIncomplete, "missing_head_commit")
	}

	checkRes := evaluateChecks(snap, policy)
	revRes := evaluateReviewersAndThreads(in, checkRes.Authoritative)

	var msRes mergeSignalEvalResult
	if in.Phase == PhaseMerge {
		msRes = evaluateMergeSignal(in)
		permIncomplete = append(permIncomplete, msRes.PermanentIncomplete...)
	}

	permIncomplete = append(permIncomplete, checkRes.PermanentIncomplete...)
	permIncomplete = append(permIncomplete, revRes.PermanentIncomplete...)
	transIncomplete = append(transIncomplete, checkRes.TransientIncomplete...)

	permIncomplete = dedupeStrings(permIncomplete)
	transIncomplete = dedupeStrings(transIncomplete)

	res.AuthoritativeChecksCommit = checkRes.AuthoritativeKind
	res.RequiredInventorySource = checkRes.Inventory.Source
	res.Checks = checkRes.Summary
	res.Reviewers = revRes.Reviewers
	res.UnresolvedThreads = revRes.Threads
	res.AdvisorySignal = revRes.AdvisorySignal
	res.HasPendingActiveChecks = checkRes.HasPendingObservedChecks
	res.SnapshotFingerprint = computeSnapshotFingerprint(in, checkRes, revRes)

	if len(permIncomplete) > 0 || len(transIncomplete) > 0 {
		allReasons := dedupeStrings(append(append([]string{}, permIncomplete...), transIncomplete...))
		return failIncomplete(res, len(permIncomplete) > 0, allReasons)
	}

	// Unknown PR enum values fail closed to pending.
	if unknownEnums := unknownPREnums(snap); len(unknownEnums) > 0 {
		res.Outcome = OutcomePending
		res.SemanticState = SemanticPending
		res.CanonicalReasonKey = "pending:unknown_pr_enum"
		res.BlockedBy = unknownEnums
		return res
	}

	// Merge conflict takes precedence over check and review states.
	if snap.Mergeable == "CONFLICTING" || snap.MergeStateStatus == "DIRTY" {
		res.Outcome = OutcomeConflict
		res.SemanticState = SemanticConflict
		res.CanonicalReasonKey = string(SemanticConflict)
		res.BlockedBy = []string{"merge_conflict"}
		return res
	}

	// Active-scope check failures are classified unconditionally as ci_failed
	// in Stage A; Stage B decides whether to withhold them while checks run.
	if checkRes.HasActiveFailure {
		res.Outcome = OutcomeCIFailed
		res.SemanticState = SemanticCIFailed
		res.CanonicalReasonKey = string(SemanticCIFailed)
		res.BlockedBy = checkRes.FailureBlockedBy
		return res
	}

	// Actionable CHANGES_REQUESTED on expected_head, failing reviewers, and
	// blocking unresolved threads apply in both phases before merge gates.
	if revRes.HasChangesRequested {
		res.Outcome = OutcomeChangesRequested
		res.SemanticState = SemanticChangesRequested
		res.CanonicalReasonKey = string(SemanticChangesRequested)
		res.BlockedBy = revRes.ChangesBlockedBy
		return res
	}

	// Pending active checks, missing required checks, empty checks without
	// allow_empty, UNKNOWN mergeability, or pending/revoked reviewers wait.
	pendingBlockers := make([]string, 0, len(checkRes.PendingBlockedBy)+len(revRes.PendingBlockedBy)+1)
	pendingBlockers = append(pendingBlockers, checkRes.PendingBlockedBy...)
	pendingBlockers = append(pendingBlockers, revRes.PendingBlockedBy...)
	if snap.Mergeable == "UNKNOWN" {
		pendingBlockers = append(pendingBlockers, "mergeable_unknown")
	}
	if len(pendingBlockers) > 0 {
		pendingBlockers = append(pendingBlockers, revRes.EarlierCommitChanges...)
		res.Outcome = OutcomePending
		res.SemanticState = SemanticPending
		res.CanonicalReasonKey = string(SemanticPending)
		res.BlockedBy = dedupeStrings(pendingBlockers)
		return res
	}

	if snap.MergeStateStatus == "UNSTABLE" && !policy.Checks.AllowNonRequiredFail {
		res.Outcome = OutcomePending
		res.SemanticState = SemanticPending
		res.CanonicalReasonKey = "pending:unstable"
		res.BlockedBy = []string{"merge_state:UNSTABLE"}
		return res
	}

	// Review phase terminates here without enforcing merge-time readiness.
	if in.Phase == PhaseReview {
		return passResult(res, OutcomeReviewPassed, SemanticReviewPassed, revRes.EarlierCommitChanges)
	}

	// Merge phase evaluation.
	if snap.IsDraft {
		return humanGateResult(res, in.ExitOnHumanGate, SemanticDraft, []string{"pr_draft"})
	}

	if snap.IsInMergeQueue {
		return humanGateResult(res, in.ExitOnHumanGate, SemanticQueuedForMerge, []string{"queued_for_merge"})
	}

	if snap.MergeStateStatus == "BEHIND" {
		res.Outcome = OutcomeNeedsUpdate
		res.SemanticState = SemanticNeedsUpdate
		res.CanonicalReasonKey = string(SemanticNeedsUpdate)
		res.BlockedBy = []string{"branch_behind"}
		return res
	}

	if snap.MergeStateStatus == "BLOCKED" ||
		snap.ReviewDecision == "REVIEW_REQUIRED" ||
		snap.ReviewDecision == "CHANGES_REQUESTED" {
		if snap.ReviewDecision == "REVIEW_REQUIRED" || snap.ReviewDecision == "CHANGES_REQUESTED" {
			return humanGateResult(res, in.ExitOnHumanGate, SemanticBlockedHumanGate, []string{"review_decision:" + snap.ReviewDecision})
		}
		res.Outcome = OutcomePending
		res.SemanticState = SemanticBlockedOther
		res.CanonicalReasonKey = string(SemanticBlockedOther)
		res.BlockedBy = []string{"merge_state:BLOCKED"}
		return res
	}

	mergeStatusEligible := snap.MergeStateStatus == "CLEAN" ||
		snap.MergeStateStatus == "HAS_HOOKS" ||
		(snap.MergeStateStatus == "UNSTABLE" && policy.Checks.AllowNonRequiredFail)
	reviewDecisionPermitted := snap.ReviewDecision == "" || snap.ReviewDecision == "APPROVED"

	if snap.Mergeable == "MERGEABLE" && reviewDecisionPermitted && mergeStatusEligible {
		if msRes.Satisfied {
			if msRes.Advisory {
				res.AdvisorySignal = true
			}
			return passResult(res, OutcomeReadyToMerge, SemanticReadyToMerge, revRes.EarlierCommitChanges)
		}
		return humanGateResult(res, in.ExitOnHumanGate, SemanticAwaitingMergeSignal, []string{"merge_signal:" + string(policy.MergeSignal.Mode)})
	}

	// Fail-closed catch-all for inconsistent GitHub merge-state tuples.
	res.Outcome = OutcomePending
	res.SemanticState = SemanticPending
	res.CanonicalReasonKey = "pending:inconsistent_state"
	res.BlockedBy = []string{"inconsistent_merge_state:" + snap.MergeStateStatus}
	return res
}

// passResult reports a pass, unless a change request on an earlier commit is
// still outstanding and holds the verdict at pending.
func passResult(res StageAResult, outcome Outcome, semantic SemanticState, earlierCommitChanges []string) StageAResult {
	if len(earlierCommitChanges) > 0 {
		res.Outcome = OutcomePending
		res.SemanticState = SemanticPending
		res.CanonicalReasonKey = "pending:changes_requested_earlier_commit"
		res.BlockedBy = earlierCommitChanges
		return res
	}
	res.Outcome = outcome
	res.SemanticState = semantic
	res.CanonicalReasonKey = string(semantic)
	res.BlockedBy = []string{}
	return res
}

func failIncomplete(res StageAResult, permanent bool, reasons []string) StageAResult {
	res.Outcome = OutcomeIncompleteSnapshot
	res.SemanticState = SemanticIncompleteSnapshot
	res.CanonicalReasonKey = string(SemanticIncompleteSnapshot)
	res.IncompletePermanent = permanent
	res.IncompleteReasons = reasons
	res.Checks.Complete = false
	blocked := make([]string, 0, len(reasons))
	for _, r := range reasons {
		blocked = append(blocked, "incomplete_snapshot:"+r)
	}
	res.BlockedBy = blocked
	return res
}

func humanGateResult(res StageAResult, exitOnHumanGate bool, semantic SemanticState, blockedBy []string) StageAResult {
	if exitOnHumanGate {
		res.Outcome = OutcomeAwaitingHuman
	} else {
		res.Outcome = OutcomePending
	}
	res.SemanticState = semantic
	res.CanonicalReasonKey = string(semantic)
	res.BlockedBy = blockedBy
	return res
}

func unknownPREnums(snap PRSnapshot) []string {
	var unknown []string
	switch snap.State {
	case "OPEN", "CLOSED", "MERGED":
	default:
		unknown = append(unknown, "unknown_pr_enum:state:"+snap.State)
	}
	switch snap.Mergeable {
	case "MERGEABLE", "CONFLICTING", "UNKNOWN":
	default:
		unknown = append(unknown, "unknown_pr_enum:mergeable:"+snap.Mergeable)
	}
	switch snap.MergeStateStatus {
	case "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE":
	default:
		unknown = append(unknown, "unknown_pr_enum:merge_state_status:"+snap.MergeStateStatus)
	}
	switch snap.ReviewDecision {
	case "", "APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED":
	default:
		unknown = append(unknown, "unknown_pr_enum:review_decision:"+snap.ReviewDecision)
	}
	return unknown
}

// MaxSettleObservationGapSeconds returns the maximum allowed wall-clock gap
// between consecutive green observations before settlement resets.
func MaxSettleObservationGapSeconds(pollMaxIntervalSeconds int64) int64 {
	gap := 3 * pollMaxIntervalSeconds
	if gap < 300 {
		return 300
	}
	return gap
}

// StageBOptionsForPhase derives StageBOptions from an EffectivePolicy and phase.
func StageBOptionsForPhase(policy config.EffectivePolicy, phase Phase) StageBOptions {
	failFast := policy.HostPolicy.Checks.FailFastReview
	if phase == PhaseMerge {
		failFast = policy.HostPolicy.Checks.FailFastMerge
	}
	return StageBOptions{
		GraceAfterPushSeconds:  policy.GraceAfterPushSeconds,
		SettleWindowSeconds:    policy.SettleWindowSeconds,
		PollMaxIntervalSeconds: policy.Poll.MaxIntervalSeconds,
		FailFast:               failFast,
	}
}

// Reset clears green settlement progress, such as after a transient transport
// error or rate-limit interruption.
func (s *StageBState) Reset() {
	s.Settled = false
	s.AllGreenSinceUnix = nil
	s.GreenObservationCount = 0
}

// Observe advances Stage-B failure withholding and green settlement state from
// a Stage-A result at wall-clock timestamp nowUnix.
func (s *StageBState) Observe(
	stageA StageAResult,
	nowUnix int64,
	headPushedAtUnix int64,
	opts StageBOptions,
) StageBResult {
	maxGap := MaxSettleObservationGapSeconds(opts.PollMaxIntervalSeconds)

	clockBackward := s.LastWallUnix > 0 && nowUnix < s.LastWallUnix
	gapExceeded := s.LastWallUnix > 0 && nowUnix-s.LastWallUnix > maxGap
	headChanged := s.ExpectedHead != "" && s.ExpectedHead != stageA.ExpectedHead
	policyChanged := s.PolicyDigest != "" && s.PolicyDigest != stageA.PolicyDigest
	fingerprintChanged := s.SnapshotFingerprint != "" && s.SnapshotFingerprint != stageA.SnapshotFingerprint

	if clockBackward || gapExceeded || headChanged || policyChanged || fingerprintChanged {
		s.Reset()
	}

	s.ExpectedHead = stageA.ExpectedHead
	s.PolicyDigest = stageA.PolicyDigest
	s.SnapshotFingerprint = stageA.SnapshotFingerprint
	s.LastWallUnix = nowUnix

	if stageA.Outcome == OutcomeCIFailed {
		s.Reset()
		if !opts.FailFast && stageA.HasPendingActiveChecks {
			blocked := append([]string{"ci_failed_withheld_pending_checks"}, stageA.BlockedBy...)
			return StageBResult{
				Outcome:            OutcomePending,
				SemanticState:      SemanticPending,
				CanonicalReasonKey: "pending:withholding_ci_failed",
				BlockedBy:          dedupeStrings(blocked),
				GraceSettled:       false,
				Withheld:           true,
				StageA:             stageA,
			}
		}
		return StageBResult{
			Outcome:            OutcomeCIFailed,
			SemanticState:      stageA.SemanticState,
			CanonicalReasonKey: stageA.CanonicalReasonKey,
			BlockedBy:          copyStrings(stageA.BlockedBy),
			GraceSettled:       false,
			StageA:             stageA,
		}
	}

	if stageA.Outcome == OutcomeReviewPassed || stageA.Outcome == OutcomeReadyToMerge {
		if s.AllGreenSinceUnix == nil {
			t := nowUnix
			s.AllGreenSinceUnix = &t
			s.GreenObservationCount = 1
		} else {
			s.GreenObservationCount++
		}

		graceAnchor := headPushedAtUnix
		if graceAnchor <= 0 {
			graceAnchor = *s.AllGreenSinceUnix
		}
		graceElapsed := opts.GraceAfterPushSeconds <= 0 || nowUnix-graceAnchor >= opts.GraceAfterPushSeconds
		settleElapsed := opts.SettleWindowSeconds <= 0 || nowUnix-*s.AllGreenSinceUnix >= opts.SettleWindowSeconds

		minObservations := 1
		if opts.GraceAfterPushSeconds > 0 || opts.SettleWindowSeconds > 0 {
			minObservations = 2
		}

		if graceElapsed && settleElapsed && s.GreenObservationCount >= minObservations {
			s.Settled = true
			return StageBResult{
				Outcome:            stageA.Outcome,
				SemanticState:      stageA.SemanticState,
				CanonicalReasonKey: stageA.CanonicalReasonKey,
				BlockedBy:          []string{},
				GraceSettled:       true,
				StageA:             stageA,
			}
		}

		s.Settled = false
		var waiting []string
		if !graceElapsed {
			waiting = append(waiting, "grace_window")
		}
		if !settleElapsed {
			waiting = append(waiting, "settle_window")
		}
		if s.GreenObservationCount < minObservations {
			waiting = append(waiting, "settle_observations")
		}
		return StageBResult{
			Outcome:            OutcomePending,
			SemanticState:      SemanticPending,
			CanonicalReasonKey: "pending:settling",
			BlockedBy:          waiting,
			GraceSettled:       false,
			Settling:           true,
			StageA:             stageA,
		}
	}

	// Non-green outcomes reset settlement state immediately.
	s.Reset()
	return StageBResult{
		Outcome:            stageA.Outcome,
		SemanticState:      stageA.SemanticState,
		CanonicalReasonKey: stageA.CanonicalReasonKey,
		BlockedBy:          copyStrings(stageA.BlockedBy),
		GraceSettled:       false,
		StageA:             stageA,
	}
}

// BuildStageAVerdict constructs a point-in-time body-free Verdict directly from
// a StageAResult without Stage-B settlement (point_in_time is always true and
// grace_settled is always false).
func BuildStageAVerdict(in EvalInput, stageA StageAResult, observedAtUnix int64, waitedSeconds int64) Verdict {
	in.PointInTime = true
	sb := StageBResult{
		Outcome:            stageA.Outcome,
		SemanticState:      stageA.SemanticState,
		CanonicalReasonKey: stageA.CanonicalReasonKey,
		BlockedBy:          copyStrings(stageA.BlockedBy),
		GraceSettled:       false,
		StageA:             stageA,
	}
	return BuildVerdict(in, sb, observedAtUnix, waitedSeconds)
}

// BuildVerdict constructs a body-free doorman.verdict.v1 document, sanitizing
// all untrusted display fields strictly at the presentation boundary and
// deriving the PR URL locally from canonical owner/repo/number components.
func BuildVerdict(in EvalInput, stageB StageBResult, observedAtUnix int64, waitedSeconds int64) Verdict {
	snap := in.Snapshot
	stageA := stageB.StageA

	if waitedSeconds < 0 {
		waitedSeconds = 0
	}

	host := snap.Host
	if host == "" {
		host = in.Policy.Host
	}
	if host == "" {
		host = config.DefaultHost
	}

	headSource := in.HeadSource
	if headSource == "" {
		headSource = HeadSourcePinnedFlag
	}

	var mergeCommitOID *string
	if snap.MergeCommitOID != "" {
		v := externalwire.Truncate(snap.MergeCommitOID, maxDisplayNameScalars)
		mergeCommitOID = &v
	}

	var potentialMergeOID *string
	if snap.PotentialMergeCommit != nil && snap.PotentialMergeCommit.OID != "" {
		v := externalwire.Truncate(snap.PotentialMergeCommit.OID, maxDisplayNameScalars)
		potentialMergeOID = &v
	}

	var reviewDecision *string
	if snap.ReviewDecision != "" {
		v := externalwire.Truncate(snap.ReviewDecision, maxDisplayNameScalars)
		reviewDecision = &v
	}

	overrides := make([]string, 0, len(in.Policy.ActiveOverrides))
	for _, ov := range in.Policy.ActiveOverrides {
		overrides = append(overrides, externalwire.Truncate(ov, maxDisplayNameScalars))
	}

	blockedBy := make([]string, 0, len(stageB.BlockedBy))
	for _, b := range stageB.BlockedBy {
		blockedBy = append(blockedBy, externalwire.Truncate(b, maxDisplayReasonScalars))
	}

	missingReq := make([]string, 0, len(stageA.Checks.MissingRequired))
	for _, name := range stageA.Checks.MissingRequired {
		missingReq = append(missingReq, externalwire.Truncate(name, maxDisplayNameScalars))
	}

	failures := make([]VerdictCheckFailure, 0, len(stageA.Checks.Failures))
	for _, f := range stageA.Checks.Failures {
		failures = append(failures, VerdictCheckFailure{
			Name:               externalwire.Truncate(f.Name, maxDisplayNameScalars),
			Type:               f.Type,
			Conclusion:         externalwire.Truncate(f.Conclusion, maxDisplayNameScalars),
			Required:           f.Required,
			AppDatabaseID:      f.AppDatabaseID,
			WorkflowDatabaseID: f.WorkflowDatabaseID,
			DetailsHost:        extractDetailsHost(f.DetailsURL),
			CommitScope:        f.CommitScope,
		})
	}

	reviewers := make([]VerdictReviewer, 0, len(stageA.Reviewers))
	for _, r := range stageA.Reviewers {
		var scorePtr, minScorePtr *float64
		if r.Score != nil {
			v := *r.Score
			scorePtr = &v
		}
		if r.MinScore != nil {
			v := *r.MinScore
			minScorePtr = &v
		}
		reviewers = append(reviewers, VerdictReviewer{
			Name:               externalwire.Truncate(r.Name, maxDisplayNameScalars),
			ActorType:          r.ActorType,
			DatabaseID:         r.DatabaseID,
			AppDatabaseID:      r.AppDatabaseID,
			WorkflowDatabaseID: r.WorkflowDatabaseID,
			Login:              externalwire.Truncate(r.Login, maxDisplayNameScalars),
			Status:             string(r.Status),
			BoundBy:            r.BoundBy,
			Score:              scorePtr,
			MinScore:           minScorePtr,
		})
	}

	threadItems := make([]VerdictThreadItem, 0, len(stageA.UnresolvedThreads.Items))
	for _, item := range stageA.UnresolvedThreads.Items {
		var linePtr *int
		if item.Line != nil {
			v := *item.Line
			linePtr = &v
		}
		threadItems = append(threadItems, VerdictThreadItem{
			ThreadID:          externalwire.Truncate(item.ThreadID, maxDisplayNameScalars),
			Path:              externalwire.Truncate(item.Path, maxDisplayPathScalars),
			Line:              linePtr,
			Author:            externalwire.Truncate(item.Author, maxDisplayNameScalars),
			AuthorType:        item.AuthorType,
			AuthorDatabaseID:  item.AuthorDatabaseID,
			AuthorAssociation: externalwire.Truncate(item.AuthorAssociation, maxDisplayNameScalars),
		})
	}

	return Verdict{
		Schema:                               VerdictSchemaVersion,
		Phase:                                in.Phase,
		MergeReadinessUncheckedInReviewPhase: in.Phase == PhaseReview,
		GradingExternal:                      true,
		PointInTime:                          in.PointInTime,
		GraceSettled:                         stageB.GraceSettled,
		HeadSource:                           headSource,
		Host:                                 externalwire.Truncate(host, maxDisplayHostScalars),
		RepoID:                               snap.RepoID,
		Repo:                                 externalwire.Truncate(snap.Repo, maxDisplayRepoScalars),
		PR:                                   snap.PRNumber,
		URL:                                  canonicalPullURL(host, snap.Repo, snap.PRNumber),
		ExpectedBase:                         externalwire.Truncate(in.ExpectedBase, maxDisplayNameScalars),
		BaseRef:                              externalwire.Truncate(snap.BaseRefName, maxDisplayNameScalars),
		BaseOID:                              externalwire.Truncate(snap.BaseRefOID, maxDisplayNameScalars),
		ExpectedHead:                         externalwire.Truncate(in.ExpectedHead, maxDisplayNameScalars),
		ObservedHead:                         externalwire.Truncate(snap.HeadRefOID, maxDisplayNameScalars),
		MergeCommitOID:                       mergeCommitOID,
		PotentialMergeOID:                    potentialMergeOID,
		AuthoritativeChecksCommit:            string(stageA.AuthoritativeChecksCommit),
		PolicyDigest:                         externalwire.Truncate(in.Policy.PolicyDigest, maxDisplayNameScalars),
		ActiveOverrides:                      overrides,
		Outcome:                              stageB.Outcome,
		SemanticState:                        stageB.SemanticState,
		CanonicalReasonKey:                   externalwire.Truncate(stageB.CanonicalReasonKey, maxDisplayReasonScalars),
		BlockedBy:                            blockedBy,
		MergeState:                           externalwire.Truncate(snap.MergeStateStatus, maxDisplayNameScalars),
		Mergeable:                            externalwire.Truncate(snap.Mergeable, maxDisplayNameScalars),
		ReviewDecision:                       reviewDecision,
		IsDraft:                              snap.IsDraft,
		IsInMergeQueue:                       snap.IsInMergeQueue,
		AutoMergeEnabled:                     snap.AutoMergeEnabled,
		RequiredInventorySource:              stageA.RequiredInventorySource,
		Checks: VerdictChecks{
			Complete:        stageA.Checks.Complete,
			Passed:          stageA.Checks.Passed,
			Failed:          stageA.Checks.Failed,
			Pending:         stageA.Checks.Pending,
			MissingRequired: missingReq,
			Failures:        failures,
		},
		Reviewers: reviewers,
		UnresolvedThreads: VerdictThreads{
			Total:    stageA.UnresolvedThreads.Total,
			Outdated: stageA.UnresolvedThreads.Outdated,
			Items:    threadItems,
		},
		AdvisorySignal: stageA.AdvisorySignal,
		ObservedAt:     time.Unix(observedAtUnix, 0).UTC().Format(time.RFC3339),
		WaitedSeconds:  waitedSeconds,
	}
}

func canonicalPullURL(host, repo string, pr int) string {
	if host != config.DefaultHost || pr <= 0 {
		return ""
	}
	candidate := "https://github.com/" + repo + "/pull/" + strconv.Itoa(pr)
	if !externalwire.ValidatePublicPullOrIssue(candidate) {
		return ""
	}
	return candidate
}

func extractDetailsHost(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return ""
	}
	hostname := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if hostname == "" {
		return ""
	}
	sanitized := externalwire.Truncate(hostname, maxDisplayHostScalars)
	if strings.ContainsAny(sanitized, " /?#@\\") {
		return ""
	}
	return sanitized
}

func copyStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}
