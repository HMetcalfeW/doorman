package eval

import (
	"fmt"
	"sort"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

// CheckOutcome is the normalized tri-state outcome of a check suite, check run,
// or commit status context.
type CheckOutcome string

const (
	CheckOutcomePending CheckOutcome = "pending"
	CheckOutcomePassed  CheckOutcome = "passed"
	CheckOutcomeFailed  CheckOutcome = "failed"
)

type checkKind string

const (
	checkKindCheckSuite    checkKind = "check_suite"
	checkKindCheckRun      checkKind = "check_run"
	checkKindStatusContext checkKind = "status_context"
)

// NormalizeCheckSuite normalizes a GitHub CheckSuite status and conclusion.
// Null, STALE, and unrecognized values fail closed to pending.
func NormalizeCheckSuite(status, conclusion string) CheckOutcome {
	return normalizeCheckStatusConclusion(status, conclusion)
}

// NormalizeCheckRun normalizes a GitHub CheckRun status and conclusion.
// Null, STALE, and unrecognized values fail closed to pending.
func NormalizeCheckRun(status, conclusion string) CheckOutcome {
	return normalizeCheckStatusConclusion(status, conclusion)
}

func normalizeCheckStatusConclusion(status, conclusion string) CheckOutcome {
	if status != "COMPLETED" {
		return CheckOutcomePending
	}
	switch conclusion {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return CheckOutcomePassed
	case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "CANCELLED":
		return CheckOutcomeFailed
	default:
		return CheckOutcomePending
	}
}

// NormalizeStatusContext normalizes a GitHub StatusContext state.
// Unrecognized values fail closed to pending.
func NormalizeStatusContext(state string) CheckOutcome {
	switch state {
	case "SUCCESS":
		return CheckOutcomePassed
	case "FAILURE", "ERROR":
		return CheckOutcomeFailed
	case "PENDING", "EXPECTED":
		return CheckOutcomePending
	default:
		return CheckOutcomePending
	}
}

// IsPREligibleActionsEvent reports whether event is one of the six GitHub
// Actions workflow events eligible to govern a pull request.
func IsPREligibleActionsEvent(event string) bool {
	switch event {
	case "push",
		"pull_request",
		"pull_request_review",
		"pull_request_target",
		"deployment",
		"deployment_status":
		return true
	default:
		return false
	}
}

// HasPREligibleContext reports whether commit carries at least one PR-eligible
// check context: a PR-eligible GitHub Actions CheckSuite, an external
// non-Actions CheckRun, or a StatusContext.
func HasPREligibleContext(commit *CommitChecks) bool {
	if commit == nil {
		return false
	}
	if len(commit.StatusContexts) > 0 {
		return true
	}
	suitesByID := indexCommitSuites(commit)
	for _, suite := range commit.CheckSuites {
		if isPREligibleActionsSuite(suite) {
			return true
		}
	}
	for _, cr := range commit.CheckRuns {
		suite := resolveCheckRunSuite(cr, suitesByID)
		if suite == nil {
			continue
		}
		if suite.AppDatabaseID == config.GitHubActionsAppID {
			if isPREligibleActionsSuite(*suite) {
				return true
			}
			continue
		}
		if suite.AppDatabaseID > 0 {
			return true
		}
	}
	return false
}

func isPREligibleActionsSuite(suite CheckSuite) bool {
	return suite.AppDatabaseID == config.GitHubActionsAppID &&
		suite.WorkflowRun != nil &&
		IsPREligibleActionsEvent(suite.WorkflowRun.Event)
}

func indexCommitSuites(commit *CommitChecks) map[string]CheckSuite {
	suites := make(map[string]CheckSuite, len(commit.CheckSuites))
	for _, s := range commit.CheckSuites {
		if s.ID != "" {
			suites[s.ID] = s
		}
	}
	for _, cr := range commit.CheckRuns {
		if cr.CheckSuite != nil && cr.CheckSuite.ID != "" {
			if _, exists := suites[cr.CheckSuite.ID]; !exists {
				suites[cr.CheckSuite.ID] = *cr.CheckSuite
			}
		}
	}
	return suites
}

func resolveCheckRunSuite(cr CheckRun, suitesByID map[string]CheckSuite) *CheckSuite {
	if cr.CheckSuite != nil {
		cp := *cr.CheckSuite
		if cp.WorkflowRun == nil && cp.ID != "" {
			if fromCommit, ok := suitesByID[cp.ID]; ok && fromCommit.WorkflowRun != nil {
				cp.WorkflowRun = fromCommit.WorkflowRun
			}
		}
		if cp.AppDatabaseID <= 0 && cp.ID != "" {
			if fromCommit, ok := suitesByID[cp.ID]; ok {
				cp.AppDatabaseID = fromCommit.AppDatabaseID
				if cp.AppSlug == "" {
					cp.AppSlug = fromCommit.AppSlug
				}
			}
		}
		return &cp
	}
	if cr.CheckSuiteID != "" {
		if fromCommit, ok := suitesByID[cr.CheckSuiteID]; ok {
			cp := fromCommit
			return &cp
		}
	}
	return nil
}

type effectiveSuite struct {
	ID                 string
	AppDatabaseID      int64
	WorkflowDatabaseID int64
	WorkflowName       string
	RunNumber          int64
	RunAttempt         int64
	Event              string
	Status             string
	Conclusion         string
	Outcome            CheckOutcome
	CreatedAtUnix      int64
	UpdatedAtUnix      int64
}

type effectiveCheckRun struct {
	ID                 string
	Name               string
	AppDatabaseID      int64
	WorkflowDatabaseID int64
	SuiteID            string
	Status             string
	Conclusion         string
	Outcome            CheckOutcome
	StartedAtUnix      int64
	CompletedAtUnix    int64
	DetailsURL         string
	IsRequired         bool
	RequiredByPolicy   bool
}

type effectiveStatusContext struct {
	ID               string
	Context          string
	State            string
	Outcome          CheckOutcome
	CreatedAtUnix    int64
	UpdatedAtUnix    int64
	TargetURL        string
	IsRequired       bool
	RequiredByPolicy bool
}

type reducedCommit struct {
	Suites           []effectiveSuite
	CheckRuns        []effectiveCheckRun
	StatusContexts   []effectiveStatusContext
	ObservedRequired []observedRequiredCheck
	PermanentReasons []string
	TransientReasons []string
}

func reduceCommitChecks(commit *CommitChecks) reducedCommit {
	var out reducedCommit
	if commit == nil {
		return out
	}
	if commit.StatusCheckRollupMalformed {
		out.PermanentReasons = append(out.PermanentReasons, "malformed_status_check_rollup")
	}

	suitesByID := indexCommitSuites(commit)
	allSuites := collectUniqueSuites(commit, suitesByID)

	// Validate every CheckSuite and pick the winning Actions suite per workflow.
	type actionsSuiteKey struct {
		appID      int64
		workflowID int64
	}
	bestActionsSuite := make(map[actionsSuiteKey]CheckSuite)
	actionsTied := make(map[actionsSuiteKey]bool)

	for _, suite := range allSuites {
		if suite.AppDatabaseID <= 0 {
			out.PermanentReasons = append(out.PermanentReasons, "check_suite_missing_app_id")
			continue
		}
		if suite.AppDatabaseID != config.GitHubActionsAppID {
			continue
		}
		if suite.WorkflowRun == nil {
			if suite.Status != "COMPLETED" {
				out.TransientReasons = append(out.TransientReasons, "actions_suite_workflow_run_initializing")
			} else {
				out.PermanentReasons = append(out.PermanentReasons, "actions_suite_missing_workflow_run")
			}
			continue
		}
		if !IsPREligibleActionsEvent(suite.WorkflowRun.Event) {
			continue
		}
		if suite.WorkflowRun.WorkflowDatabaseID <= 0 || suite.WorkflowRun.RunNumber <= 0 || suite.WorkflowRun.RunAttempt <= 0 {
			out.PermanentReasons = append(out.PermanentReasons, "actions_suite_missing_workflow_metadata")
			continue
		}

		key := actionsSuiteKey{
			appID:      suite.AppDatabaseID,
			workflowID: suite.WorkflowRun.WorkflowDatabaseID,
		}
		prev, exists := bestActionsSuite[key]
		if !exists {
			bestActionsSuite[key] = suite
			continue
		}
		cmp := compareRunOrder(suite.WorkflowRun.RunNumber, suite.WorkflowRun.RunAttempt, prev.WorkflowRun.RunNumber, prev.WorkflowRun.RunAttempt)
		switch {
		case cmp > 0:
			bestActionsSuite[key] = suite
			actionsTied[key] = false
		case cmp == 0:
			sameID := suite.ID != "" && suite.ID == prev.ID
			if !sameID &&
				(NormalizeCheckSuite(suite.Status, suite.Conclusion) != NormalizeCheckSuite(prev.Status, prev.Conclusion) ||
					isStrictCheckRunSuccess(suite.Status, suite.Conclusion) != isStrictCheckRunSuccess(prev.Status, prev.Conclusion)) {
				actionsTied[key] = true
			} else if suite.ID < prev.ID {
				bestActionsSuite[key] = suite
			}
		}
	}

	winningSuiteIDs := make(map[string]effectiveSuite, len(bestActionsSuite))
	for key, suite := range bestActionsSuite {
		if actionsTied[key] {
			out.PermanentReasons = append(out.PermanentReasons, fmt.Sprintf("actions_suite_tie:%d", key.workflowID))
			continue
		}
		es := effectiveSuite{
			ID:                 suite.ID,
			AppDatabaseID:      suite.AppDatabaseID,
			WorkflowDatabaseID: suite.WorkflowRun.WorkflowDatabaseID,
			WorkflowName:       suite.WorkflowRun.WorkflowName,
			RunNumber:          suite.WorkflowRun.RunNumber,
			RunAttempt:         suite.WorkflowRun.RunAttempt,
			Event:              suite.WorkflowRun.Event,
			Status:             suite.Status,
			Conclusion:         suite.Conclusion,
			Outcome:            NormalizeCheckSuite(suite.Status, suite.Conclusion),
			CreatedAtUnix:      suite.CreatedAtUnix,
			UpdatedAtUnix:      suite.UpdatedAtUnix,
		}
		out.Suites = append(out.Suites, es)
		if suite.ID != "" {
			winningSuiteIDs[suite.ID] = es
		}
	}
	sortEffectiveSuites(out.Suites)

	// Group eligible CheckRuns after filtering Actions runs to winning suites.
	type checkRunGroupKey struct {
		appID      int64
		workflowID int64
		name       string
	}
	groupedRuns := make(map[checkRunGroupKey][]effectiveCheckRun)

	for _, cr := range commit.CheckRuns {
		if transportguard.HasCaretControlAmbiguity(cr.Name) {
			out.PermanentReasons = append(out.PermanentReasons, "transport_sanitized_ambiguity")
			continue
		}
		suite := resolveCheckRunSuite(cr, suitesByID)
		if suite == nil || suite.AppDatabaseID <= 0 {
			out.PermanentReasons = append(out.PermanentReasons, "check_run_missing_app_id")
			continue
		}

		var workflowID int64
		var suiteID string
		if suite.AppDatabaseID == config.GitHubActionsAppID {
			if suite.WorkflowRun == nil {
				if cr.Status != "COMPLETED" || suite.Status != "COMPLETED" {
					out.TransientReasons = append(out.TransientReasons, "actions_suite_workflow_run_initializing")
				} else {
					out.PermanentReasons = append(out.PermanentReasons, "actions_suite_missing_workflow_run")
				}
				continue
			}
			if !IsPREligibleActionsEvent(suite.WorkflowRun.Event) {
				continue
			}
			if suite.WorkflowRun.WorkflowDatabaseID <= 0 || suite.WorkflowRun.RunNumber <= 0 || suite.WorkflowRun.RunAttempt <= 0 {
				out.PermanentReasons = append(out.PermanentReasons, "actions_suite_missing_workflow_metadata")
				continue
			}
			key := actionsSuiteKey{
				appID:      suite.AppDatabaseID,
				workflowID: suite.WorkflowRun.WorkflowDatabaseID,
			}
			winner, hasWinner := bestActionsSuite[key]
			if !hasWinner || actionsTied[key] {
				continue
			}
			if !matchesWinningSuite(*suite, winner) {
				continue
			}
			workflowID = suite.WorkflowRun.WorkflowDatabaseID
			suiteID = winner.ID
		} else {
			suiteID = suite.ID
		}

		ecr := effectiveCheckRun{
			ID:                 cr.ID,
			Name:               cr.Name,
			AppDatabaseID:      suite.AppDatabaseID,
			WorkflowDatabaseID: workflowID,
			SuiteID:            suiteID,
			Status:             cr.Status,
			Conclusion:         cr.Conclusion,
			Outcome:            NormalizeCheckRun(cr.Status, cr.Conclusion),
			StartedAtUnix:      cr.StartedAtUnix,
			CompletedAtUnix:    cr.CompletedAtUnix,
			DetailsURL:         cr.DetailsURL,
			IsRequired:         cr.IsRequired,
		}
		gk := checkRunGroupKey{
			appID:      ecr.AppDatabaseID,
			workflowID: ecr.WorkflowDatabaseID,
			name:       ecr.Name,
		}
		groupedRuns[gk] = append(groupedRuns[gk], ecr)
	}

	for gk, runs := range groupedRuns {
		var resolved effectiveCheckRun
		var tieReason string
		if gk.appID == config.GitHubActionsAppID {
			resolved, tieReason = resolveActionsCheckRunGroup(runs)
		} else {
			resolved, tieReason = resolveCheckRunGroup(runs)
		}
		if tieReason != "" {
			out.PermanentReasons = append(out.PermanentReasons, tieReason)
			continue
		}
		out.CheckRuns = append(out.CheckRuns, resolved)
		if resolved.IsRequired {
			out.ObservedRequired = append(out.ObservedRequired, observedRequiredCheck{
				Name:               resolved.Name,
				Kind:               checkKindCheckRun,
				AppDatabaseID:      resolved.AppDatabaseID,
				WorkflowDatabaseID: resolved.WorkflowDatabaseID,
			})
		}
	}
	sortEffectiveCheckRuns(out.CheckRuns)

	// Group StatusContexts by exact context name and pick latest.
	groupedStatus := make(map[string][]StatusContext)
	for _, sc := range commit.StatusContexts {
		if transportguard.HasCaretControlAmbiguity(sc.Context) {
			out.PermanentReasons = append(out.PermanentReasons, "transport_sanitized_ambiguity")
			continue
		}
		groupedStatus[sc.Context] = append(groupedStatus[sc.Context], sc)
	}
	for _, group := range groupedStatus {
		resolved, tieReason := resolveStatusContextGroup(group)
		if tieReason != "" {
			out.PermanentReasons = append(out.PermanentReasons, tieReason)
			continue
		}
		out.StatusContexts = append(out.StatusContexts, resolved)
		if resolved.IsRequired {
			out.ObservedRequired = append(out.ObservedRequired, observedRequiredCheck{
				Name: resolved.Context,
				Kind: checkKindStatusContext,
			})
		}
	}
	sortEffectiveStatusContexts(out.StatusContexts)

	out.PermanentReasons = dedupeStrings(out.PermanentReasons)
	out.TransientReasons = dedupeStrings(out.TransientReasons)
	return out
}

func collectUniqueSuites(commit *CommitChecks, suitesByID map[string]CheckSuite) []CheckSuite {
	seenIDs := make(map[string]struct{}, len(commit.CheckSuites))
	out := make([]CheckSuite, 0, len(commit.CheckSuites))
	for _, s := range commit.CheckSuites {
		if s.ID != "" {
			if _, dup := seenIDs[s.ID]; dup {
				continue
			}
			seenIDs[s.ID] = struct{}{}
		}
		out = append(out, s)
	}
	for _, cr := range commit.CheckRuns {
		if cr.CheckSuite == nil {
			continue
		}
		if cr.CheckSuite.ID != "" {
			if _, dup := seenIDs[cr.CheckSuite.ID]; dup {
				continue
			}
			seenIDs[cr.CheckSuite.ID] = struct{}{}
			if full, ok := suitesByID[cr.CheckSuite.ID]; ok {
				out = append(out, full)
				continue
			}
		}
		out = append(out, *cr.CheckSuite)
	}
	return out
}

func matchesWinningSuite(candidate, winner CheckSuite) bool {
	if candidate.ID != "" && winner.ID != "" {
		return candidate.ID == winner.ID
	}
	if candidate.WorkflowRun == nil || winner.WorkflowRun == nil {
		return false
	}
	return candidate.WorkflowRun.WorkflowDatabaseID == winner.WorkflowRun.WorkflowDatabaseID &&
		candidate.WorkflowRun.RunNumber == winner.WorkflowRun.RunNumber &&
		candidate.WorkflowRun.RunAttempt == winner.WorkflowRun.RunAttempt
}

func compareRunOrder(runNumA, attemptA, runNumB, attemptB int64) int {
	if runNumA != runNumB {
		if runNumA > runNumB {
			return 1
		}
		return -1
	}
	if attemptA != attemptB {
		if attemptA > attemptB {
			return 1
		}
		return -1
	}
	return 0
}

func isStrictCheckRunSuccess(status, conclusion string) bool {
	return status == "COMPLETED" && conclusion == "SUCCESS"
}

// resolveActionsCheckRunGroup resolves duplicate-name CheckRuns inside a single
// winning Actions CheckSuite. Differing outcomes or differing strict-success
// states fail closed rather than allowing a later timestamp to mask a failure.
func resolveActionsCheckRunGroup(runs []effectiveCheckRun) (effectiveCheckRun, string) {
	if len(runs) == 1 {
		return runs[0], ""
	}

	best := runs[0]
	anyRequired := runs[0].IsRequired
	wantOutcome := runs[0].Outcome
	wantStrictSuccess := isStrictCheckRunSuccess(runs[0].Status, runs[0].Conclusion)

	for _, r := range runs[1:] {
		if r.IsRequired {
			anyRequired = true
		}
		if r.Outcome != wantOutcome || isStrictCheckRunSuccess(r.Status, r.Conclusion) != wantStrictSuccess {
			return effectiveCheckRun{}, fmt.Sprintf("actions_duplicate_check_run_conflict:%d:%s", best.WorkflowDatabaseID, best.Name)
		}
		cmp := compareTimestampPair(r.CompletedAtUnix, r.StartedAtUnix, best.CompletedAtUnix, best.StartedAtUnix)
		if cmp > 0 || (cmp == 0 && r.ID < best.ID) {
			best = r
		}
	}

	best.IsRequired = anyRequired
	return best, ""
}

// resolveCheckRunGroup applies strict dominance among multiple external
// non-Actions CheckRuns for the same (app, name): non-completed runs remain
// pending unless strictly dominated by a newer completed run, and completed
// runs with differing outcomes must be strictly non-overlapping and dominated
// or fail closed.
func resolveCheckRunGroup(runs []effectiveCheckRun) (effectiveCheckRun, string) {
	if len(runs) == 1 {
		return runs[0], ""
	}

	var completed []effectiveCheckRun
	var nonCompleted []effectiveCheckRun
	anyRequired := false
	for _, r := range runs {
		if r.IsRequired {
			anyRequired = true
		}
		if r.Status == "COMPLETED" && r.Outcome != CheckOutcomePending {
			completed = append(completed, r)
		} else {
			nonCompleted = append(nonCompleted, r)
		}
	}

	if len(completed) == 0 {
		bestPending := pickLatestPendingRun(nonCompleted)
		bestPending.IsRequired = anyRequired
		return bestPending, ""
	}

	// Find maximal (CompletedAtUnix, StartedAtUnix) among decisively completed runs.
	bestCompleted := completed[0]
	for _, r := range completed[1:] {
		cmp := compareTimestampPair(r.CompletedAtUnix, r.StartedAtUnix, bestCompleted.CompletedAtUnix, bestCompleted.StartedAtUnix)
		if cmp > 0 || (cmp == 0 && r.ID < bestCompleted.ID) {
			bestCompleted = r
		}
	}

	// Every completed run with a differing outcome (or differing strict-success
	// state) must be strictly non-overlapping and dominated by bestCompleted.
	for _, r := range completed {
		if r.Outcome == bestCompleted.Outcome &&
			isStrictCheckRunSuccess(r.Status, r.Conclusion) == isStrictCheckRunSuccess(bestCompleted.Status, bestCompleted.Conclusion) {
			continue
		}
		if !completedStrictlyDominates(bestCompleted, r) {
			return effectiveCheckRun{}, fmt.Sprintf("check_run_overlap_or_tie:%d:%s", bestCompleted.AppDatabaseID, bestCompleted.Name)
		}
	}

	// Keep any non-completed run pending unless strictly dominated by bestCompleted.
	var undominated []effectiveCheckRun
	for _, p := range nonCompleted {
		if !isStrictlyDominatedByCompleted(p, bestCompleted) {
			undominated = append(undominated, p)
		}
	}
	if len(undominated) > 0 {
		bestPending := pickLatestPendingRun(undominated)
		bestPending.IsRequired = anyRequired
		return bestPending, ""
	}

	bestCompleted.IsRequired = anyRequired
	return bestCompleted, ""
}

func completedStrictlyDominates(winner, older effectiveCheckRun) bool {
	if winner.StartedAtUnix <= 0 || winner.CompletedAtUnix <= 0 ||
		older.StartedAtUnix <= 0 || older.CompletedAtUnix <= 0 {
		return false
	}
	if winner.CompletedAtUnix < winner.StartedAtUnix || older.CompletedAtUnix < older.StartedAtUnix {
		return false
	}
	return winner.CompletedAtUnix > older.CompletedAtUnix &&
		winner.StartedAtUnix > older.StartedAtUnix &&
		winner.StartedAtUnix >= older.CompletedAtUnix
}

func isStrictlyDominatedByCompleted(pendingRun, completedRun effectiveCheckRun) bool {
	if pendingRun.StartedAtUnix <= 0 {
		return false
	}
	pendingAnchor := pendingRun.StartedAtUnix
	if pendingRun.CompletedAtUnix > pendingAnchor {
		pendingAnchor = pendingRun.CompletedAtUnix
	}
	return completedRun.StartedAtUnix > pendingRun.StartedAtUnix &&
		completedRun.CompletedAtUnix > pendingAnchor
}

func pickLatestPendingRun(runs []effectiveCheckRun) effectiveCheckRun {
	best := runs[0]
	for _, r := range runs[1:] {
		cmp := compareTimestampPair(r.StartedAtUnix, r.CompletedAtUnix, best.StartedAtUnix, best.CompletedAtUnix)
		if cmp > 0 || (cmp == 0 && r.ID < best.ID) {
			best = r
		}
	}
	return best
}

func resolveStatusContextGroup(group []StatusContext) (effectiveStatusContext, string) {
	best := group[0]
	tied := []StatusContext{group[0]}
	anyRequired := group[0].IsRequired
	for _, sc := range group[1:] {
		if sc.IsRequired {
			anyRequired = true
		}
		cmp := compareTimestampPair(sc.UpdatedAtUnix, sc.CreatedAtUnix, best.UpdatedAtUnix, best.CreatedAtUnix)
		switch {
		case cmp > 0:
			best = sc
			tied = []StatusContext{sc}
		case cmp == 0:
			tied = append(tied, sc)
			if sc.ID < best.ID {
				best = sc
			}
		}
	}
	bestOutcome := NormalizeStatusContext(best.State)
	for _, sc := range tied[1:] {
		if NormalizeStatusContext(sc.State) != bestOutcome {
			return effectiveStatusContext{}, fmt.Sprintf("status_context_tie:%s", best.Context)
		}
	}
	return effectiveStatusContext{
		ID:            best.ID,
		Context:       best.Context,
		State:         best.State,
		Outcome:       bestOutcome,
		CreatedAtUnix: best.CreatedAtUnix,
		UpdatedAtUnix: best.UpdatedAtUnix,
		TargetURL:     best.TargetURL,
		IsRequired:    anyRequired,
	}, ""
}

func compareTimestampPair(a1, a2, b1, b2 int64) int {
	if a1 != b1 {
		if a1 > b1 {
			return 1
		}
		return -1
	}
	if a2 != b2 {
		if a2 > b2 {
			return 1
		}
		return -1
	}
	return 0
}

type checkEvalResult struct {
	AuthoritativeKind        AuthoritativeCommitKind
	Authoritative            reducedCommit
	Inventory                requiredInventoryResult
	Summary                  CheckSummary
	HasActiveFailure         bool
	HasPendingObservedChecks bool
	EmptyChecksPending       bool
	PendingBlockedBy         []string
	FailureBlockedBy         []string
	NonAuthFailures          []CheckFailure
	PermanentIncomplete      []string
	TransientIncomplete      []string
}

func evaluateChecks(snap PRSnapshot, policy config.HostPolicy) checkEvalResult {
	var res checkEvalResult

	var authCommit, nonAuthCommit *CommitChecks
	if HasPREligibleContext(snap.PotentialMergeCommit) {
		res.AuthoritativeKind = AuthoritativeCommitPotentialMerge
		authCommit = snap.PotentialMergeCommit
		nonAuthCommit = snap.HeadCommit
	} else {
		res.AuthoritativeKind = AuthoritativeCommitHead
		authCommit = snap.HeadCommit
		nonAuthCommit = snap.PotentialMergeCommit
	}

	authReduced := reduceCommitChecks(authCommit)
	nonAuthReduced := reduceCommitChecks(nonAuthCommit)
	res.Authoritative = authReduced

	res.PermanentIncomplete = append(res.PermanentIncomplete, authReduced.PermanentReasons...)
	res.PermanentIncomplete = append(res.PermanentIncomplete, nonAuthReduced.PermanentReasons...)
	res.TransientIncomplete = append(res.TransientIncomplete, authReduced.TransientReasons...)
	res.TransientIncomplete = append(res.TransientIncomplete, nonAuthReduced.TransientReasons...)

	allObservedRequired := make([]observedRequiredCheck, 0, len(authReduced.ObservedRequired)+len(nonAuthReduced.ObservedRequired))
	allObservedRequired = append(allObservedRequired, authReduced.ObservedRequired...)
	allObservedRequired = append(allObservedRequired, nonAuthReduced.ObservedRequired...)

	inv := buildRequiredInventory(snap, policy, allObservedRequired)
	res.Inventory = inv
	if !inv.Complete {
		res.PermanentIncomplete = append(res.PermanentIncomplete, inv.FatalReasons...)
		res.PermanentIncomplete = append(res.PermanentIncomplete, inv.UnreadableReasons...)
	}

	res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
	res.TransientIncomplete = dedupeStrings(res.TransientIncomplete)

	// Match effective required rules against authoritative commit checks.
	missingRequired := make([]string, 0)
	for _, rule := range inv.EffectiveRules {
		matched := false
		for i := range authReduced.CheckRuns {
			if ruleMatchesCheckRun(rule, authReduced.CheckRuns[i]) {
				authReduced.CheckRuns[i].RequiredByPolicy = true
				matched = true
			}
		}
		for i := range authReduced.StatusContexts {
			if ruleMatchesStatusContext(rule, authReduced.StatusContexts[i]) {
				authReduced.StatusContexts[i].RequiredByPolicy = true
				matched = true
			}
		}
		if !matched {
			missingRequired = append(missingRequired, rule.Name)
		}
	}
	res.Authoritative = authReduced
	missingRequired = dedupeStrings(missingRequired)
	if missingRequired == nil {
		missingRequired = []string{}
	}
	missingRequiredSet := make(map[string]struct{}, len(missingRequired))
	for _, name := range missingRequired {
		missingRequiredSet[name] = struct{}{}
	}

	// Build check_run reviewer matcher so configured check_run reviewer failures
	// are classified as reviewer feedback rather than CI failures.
	checkRunReviewers := make([]config.ReviewerRule, 0)
	for _, rr := range policy.Reviewers {
		if rr.Mode == config.ReviewerModeCheckRun {
			checkRunReviewers = append(checkRunReviewers, rr)
		}
	}

	summary := CheckSummary{
		Complete:        len(res.PermanentIncomplete) == 0 && len(res.TransientIncomplete) == 0,
		MissingRequired: missingRequired,
		Failures:        []CheckFailure{},
	}

	// Track which winning Actions suites already have a failing or pending CheckRun.
	suiteHasFailingRun := make(map[string]bool)
	suiteHasPendingRun := make(map[string]bool)

	for _, cr := range authReduced.CheckRuns {
		isReviewerCR := matchesAnyCheckRunReviewer(cr, checkRunReviewers)
		isReq := cr.IsRequired || cr.RequiredByPolicy
		if cr.SuiteID != "" {
			if cr.Outcome == CheckOutcomeFailed {
				suiteHasFailingRun[cr.SuiteID] = true
			}
			if cr.Outcome == CheckOutcomePending {
				suiteHasPendingRun[cr.SuiteID] = true
			}
		}

		switch cr.Outcome {
		case CheckOutcomePassed:
			summary.Passed++
		case CheckOutcomePending:
			summary.Pending++
			if !isReviewerCR && (isReq || !policy.Checks.RequiredOnly) {
				res.HasPendingObservedChecks = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, "check_pending:"+cr.Name)
			}
		case CheckOutcomeFailed:
			summary.Failed++
			if !isReviewerCR && (isReq || !policy.Checks.AllowNonRequiredFail) {
				res.HasActiveFailure = true
				summary.Failures = append(summary.Failures, CheckFailure{
					Name:               cr.Name,
					Type:               string(checkKindCheckRun),
					Conclusion:         cr.Conclusion,
					Required:           isReq,
					AppDatabaseID:      cr.AppDatabaseID,
					WorkflowDatabaseID: cr.WorkflowDatabaseID,
					DetailsURL:         cr.DetailsURL,
					CommitScope:        "authoritative",
				})
				res.FailureBlockedBy = append(res.FailureBlockedBy, "check_failed:"+cr.Name)
			}
		}
	}

	for _, sc := range authReduced.StatusContexts {
		isReq := sc.IsRequired || sc.RequiredByPolicy
		switch sc.Outcome {
		case CheckOutcomePassed:
			summary.Passed++
		case CheckOutcomePending:
			summary.Pending++
			if isReq || !policy.Checks.RequiredOnly {
				res.HasPendingObservedChecks = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, "check_pending:"+sc.Context)
			}
		case CheckOutcomeFailed:
			summary.Failed++
			if isReq || !policy.Checks.AllowNonRequiredFail {
				res.HasActiveFailure = true
				summary.Failures = append(summary.Failures, CheckFailure{
					Name:        sc.Context,
					Type:        string(checkKindStatusContext),
					Conclusion:  sc.State,
					Required:    isReq,
					DetailsURL:  sc.TargetURL,
					CommitScope: "authoritative",
				})
				res.FailureBlockedBy = append(res.FailureBlockedBy, "check_failed:"+sc.Context)
			}
		}
	}

	// Evaluate winning Actions CheckSuites independently of CheckRuns so 0-job,
	// initializing, and startup-failed suites are never masked.
	for _, suite := range authReduced.Suites {
		suiteReq := suiteOwnsRequiredCheck(suite, inv.EffectiveRules, missingRequiredSet)
		suiteName := suite.WorkflowName
		if suiteName == "" {
			suiteName = fmt.Sprintf("workflow-%d", suite.WorkflowDatabaseID)
		}
		switch suite.Outcome {
		case CheckOutcomeFailed:
			if !suiteHasFailingRun[suite.ID] {
				summary.Failed++
				if suiteReq || !policy.Checks.AllowNonRequiredFail {
					res.HasActiveFailure = true
					summary.Failures = append(summary.Failures, CheckFailure{
						Name:               suiteName,
						Type:               string(checkKindCheckSuite),
						Conclusion:         suite.Conclusion,
						Required:           suiteReq,
						AppDatabaseID:      suite.AppDatabaseID,
						WorkflowDatabaseID: suite.WorkflowDatabaseID,
						CommitScope:        "authoritative",
					})
					res.FailureBlockedBy = append(res.FailureBlockedBy, "check_failed:"+suiteName)
				}
			}
		case CheckOutcomePending:
			if !suiteHasPendingRun[suite.ID] {
				summary.Pending++
				if suiteReq || !policy.Checks.RequiredOnly {
					res.HasPendingObservedChecks = true
					res.PendingBlockedBy = append(res.PendingBlockedBy, "check_pending:"+suiteName)
				}
			}
		}
	}

	// Detect unsuperseded active-scope failures on the non-authoritative commit.
	nonAuthFailures := collectUnsupersededNonAuthFailures(authReduced, nonAuthReduced, inv.EffectiveRules, missingRequiredSet, checkRunReviewers, policy)
	if len(nonAuthFailures) > 0 {
		res.NonAuthFailures = nonAuthFailures
		res.HasActiveFailure = true
		summary.Failed += len(nonAuthFailures)
		summary.Failures = append(summary.Failures, nonAuthFailures...)
		for _, f := range nonAuthFailures {
			res.FailureBlockedBy = append(res.FailureBlockedBy, "check_failed:"+f.Name)
		}
	}

	for _, name := range missingRequired {
		res.PendingBlockedBy = append(res.PendingBlockedBy, "missing_required:"+name)
	}

	observedContextCount := len(authReduced.CheckRuns) + len(authReduced.StatusContexts)
	if len(inv.EffectiveRules) == 0 && !policy.Checks.AllowEmpty && observedContextCount == 0 {
		res.EmptyChecksPending = true
		res.PendingBlockedBy = append(res.PendingBlockedBy, "checks_empty")
	}

	sortCheckFailures(summary.Failures)
	res.Summary = summary
	res.FailureBlockedBy = dedupeStrings(res.FailureBlockedBy)
	res.PendingBlockedBy = dedupeStrings(res.PendingBlockedBy)
	return res
}

func collectUnsupersededNonAuthFailures(
	auth reducedCommit,
	nonAuth reducedCommit,
	effectiveRules []config.RequiredCheckRule,
	missingRequiredSet map[string]struct{},
	checkRunReviewers []config.ReviewerRule,
	policy config.HostPolicy,
) []CheckFailure {
	type runIdentity struct {
		appID      int64
		workflowID int64
		name       string
	}
	authRuns := make(map[runIdentity]struct{}, len(auth.CheckRuns))
	for _, cr := range auth.CheckRuns {
		authRuns[runIdentity{appID: cr.AppDatabaseID, workflowID: cr.WorkflowDatabaseID, name: cr.Name}] = struct{}{}
	}
	authStatuses := make(map[string]struct{}, len(auth.StatusContexts))
	for _, sc := range auth.StatusContexts {
		authStatuses[sc.Context] = struct{}{}
	}
	authWorkflows := make(map[int64]struct{}, len(auth.Suites))
	for _, s := range auth.Suites {
		authWorkflows[s.WorkflowDatabaseID] = struct{}{}
	}

	var failures []CheckFailure
	nonAuthSuiteHasFailedRun := make(map[string]bool)
	for _, cr := range nonAuth.CheckRuns {
		if cr.Outcome != CheckOutcomeFailed {
			continue
		}
		if cr.SuiteID != "" {
			nonAuthSuiteHasFailedRun[cr.SuiteID] = true
		}
		if matchesAnyCheckRunReviewer(cr, checkRunReviewers) {
			continue
		}
		if _, superseded := authRuns[runIdentity{appID: cr.AppDatabaseID, workflowID: cr.WorkflowDatabaseID, name: cr.Name}]; superseded {
			continue
		}
		isReq := cr.IsRequired || matchesAnyRuleCheckRun(cr, effectiveRules)
		if !isReq && policy.Checks.AllowNonRequiredFail {
			continue
		}
		failures = append(failures, CheckFailure{
			Name:               cr.Name,
			Type:               string(checkKindCheckRun),
			Conclusion:         cr.Conclusion,
			Required:           isReq,
			AppDatabaseID:      cr.AppDatabaseID,
			WorkflowDatabaseID: cr.WorkflowDatabaseID,
			DetailsURL:         cr.DetailsURL,
			CommitScope:        "non_authoritative",
		})
	}

	for _, sc := range nonAuth.StatusContexts {
		if sc.Outcome != CheckOutcomeFailed {
			continue
		}
		if _, superseded := authStatuses[sc.Context]; superseded {
			continue
		}
		isReq := sc.IsRequired || matchesAnyRuleStatusContext(sc, effectiveRules)
		if !isReq && policy.Checks.AllowNonRequiredFail {
			continue
		}
		failures = append(failures, CheckFailure{
			Name:        sc.Context,
			Type:        string(checkKindStatusContext),
			Conclusion:  sc.State,
			Required:    isReq,
			DetailsURL:  sc.TargetURL,
			CommitScope: "non_authoritative",
		})
	}

	for _, suite := range nonAuth.Suites {
		if suite.Outcome != CheckOutcomeFailed || nonAuthSuiteHasFailedRun[suite.ID] {
			continue
		}
		if _, superseded := authWorkflows[suite.WorkflowDatabaseID]; superseded {
			continue
		}
		suiteReq := suiteOwnsRequiredCheck(suite, effectiveRules, missingRequiredSet)
		if !suiteReq && policy.Checks.AllowNonRequiredFail {
			continue
		}
		name := suite.WorkflowName
		if name == "" {
			name = fmt.Sprintf("workflow-%d", suite.WorkflowDatabaseID)
		}
		failures = append(failures, CheckFailure{
			Name:               name,
			Type:               string(checkKindCheckSuite),
			Conclusion:         suite.Conclusion,
			Required:           suiteReq,
			AppDatabaseID:      suite.AppDatabaseID,
			WorkflowDatabaseID: suite.WorkflowDatabaseID,
			CommitScope:        "non_authoritative",
		})
	}

	sortCheckFailures(failures)
	return failures
}

func ruleMatchesCheckRun(rule config.RequiredCheckRule, cr effectiveCheckRun) bool {
	if rule.Name != cr.Name {
		return false
	}
	if rule.Type == config.CheckTypeStatusContext {
		return false
	}
	if rule.AppDatabaseID > 0 && cr.AppDatabaseID != rule.AppDatabaseID {
		return false
	}
	if rule.WorkflowDatabaseID > 0 && cr.WorkflowDatabaseID != rule.WorkflowDatabaseID {
		return false
	}
	return true
}

func ruleMatchesStatusContext(rule config.RequiredCheckRule, sc effectiveStatusContext) bool {
	if rule.Name != sc.Context {
		return false
	}
	if rule.Type == config.CheckTypeCheckRun {
		return false
	}
	return rule.AppDatabaseID == 0 && rule.WorkflowDatabaseID == 0
}

func matchesAnyRuleCheckRun(cr effectiveCheckRun, rules []config.RequiredCheckRule) bool {
	for _, r := range rules {
		if ruleMatchesCheckRun(r, cr) {
			return true
		}
	}
	return false
}

func matchesAnyRuleStatusContext(sc effectiveStatusContext, rules []config.RequiredCheckRule) bool {
	for _, r := range rules {
		if ruleMatchesStatusContext(r, sc) {
			return true
		}
	}
	return false
}

func suiteOwnsRequiredCheck(suite effectiveSuite, rules []config.RequiredCheckRule, missingRequired map[string]struct{}) bool {
	for _, r := range rules {
		if r.Type == config.CheckTypeStatusContext {
			continue
		}
		if r.AppDatabaseID == config.GitHubActionsAppID {
			if r.WorkflowDatabaseID == 0 || r.WorkflowDatabaseID == suite.WorkflowDatabaseID {
				return true
			}
			continue
		}
		// An unmatched wildcard required rule (integrationId <= 0 or unpinned app)
		// may belong to a 0-job Actions suite that failed before creating jobs.
		if r.AppDatabaseID == 0 {
			if _, missing := missingRequired[r.Name]; missing {
				return true
			}
		}
	}
	return false
}

func matchesAnyCheckRunReviewer(cr effectiveCheckRun, reviewers []config.ReviewerRule) bool {
	for _, rr := range reviewers {
		if cr.AppDatabaseID != rr.AppDatabaseID || cr.Name != rr.CheckName {
			continue
		}
		if rr.WorkflowDatabaseID > 0 && cr.WorkflowDatabaseID != rr.WorkflowDatabaseID {
			continue
		}
		return true
	}
	return false
}

func sortEffectiveSuites(suites []effectiveSuite) {
	sort.Slice(suites, func(i, j int) bool {
		if suites[i].AppDatabaseID != suites[j].AppDatabaseID {
			return suites[i].AppDatabaseID < suites[j].AppDatabaseID
		}
		if suites[i].WorkflowDatabaseID != suites[j].WorkflowDatabaseID {
			return suites[i].WorkflowDatabaseID < suites[j].WorkflowDatabaseID
		}
		if suites[i].RunNumber != suites[j].RunNumber {
			return suites[i].RunNumber < suites[j].RunNumber
		}
		if suites[i].RunAttempt != suites[j].RunAttempt {
			return suites[i].RunAttempt < suites[j].RunAttempt
		}
		return suites[i].ID < suites[j].ID
	})
}

func sortEffectiveCheckRuns(runs []effectiveCheckRun) {
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].Name != runs[j].Name {
			return runs[i].Name < runs[j].Name
		}
		if runs[i].AppDatabaseID != runs[j].AppDatabaseID {
			return runs[i].AppDatabaseID < runs[j].AppDatabaseID
		}
		if runs[i].WorkflowDatabaseID != runs[j].WorkflowDatabaseID {
			return runs[i].WorkflowDatabaseID < runs[j].WorkflowDatabaseID
		}
		return runs[i].ID < runs[j].ID
	})
}

func sortEffectiveStatusContexts(ctxs []effectiveStatusContext) {
	sort.Slice(ctxs, func(i, j int) bool {
		if ctxs[i].Context != ctxs[j].Context {
			return ctxs[i].Context < ctxs[j].Context
		}
		return ctxs[i].ID < ctxs[j].ID
	})
}

func sortCheckFailures(failures []CheckFailure) {
	sort.Slice(failures, func(i, j int) bool {
		if failures[i].CommitScope != failures[j].CommitScope {
			return failures[i].CommitScope < failures[j].CommitScope
		}
		if failures[i].Name != failures[j].Name {
			return failures[i].Name < failures[j].Name
		}
		if failures[i].Type != failures[j].Type {
			return failures[i].Type < failures[j].Type
		}
		if failures[i].AppDatabaseID != failures[j].AppDatabaseID {
			return failures[i].AppDatabaseID < failures[j].AppDatabaseID
		}
		return failures[i].WorkflowDatabaseID < failures[j].WorkflowDatabaseID
	})
}
