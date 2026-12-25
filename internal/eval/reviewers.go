package eval

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

// CommentScoreBodyResult holds the parsed outcome of evaluating a comment_score
// reviewer's latest comment body against expectedHead.
type CommentScoreBodyResult struct {
	Status         ReviewerStatus
	BoundBy        string
	Score          *float64
	CaretAmbiguity bool
	InvalidRegex   bool
}

// EvaluateCommentScoreBody evaluates a single comment body against scoreRe and
// optional pendingRe for exact 40-hex expectedHead binding.
func EvaluateCommentScoreBody(
	body string,
	expectedHead string,
	scoreRe *regexp.Regexp,
	pendingRe *regexp.Regexp,
	minScore float64,
	selfEdited bool,
) CommentScoreBodyResult {
	if transportguard.HasCaretControlAmbiguity(body) {
		return CommentScoreBodyResult{CaretAmbiguity: true, BoundBy: "score_block_regex"}
	}
	if !isValid40Hex(expectedHead) || math.IsNaN(minScore) || math.IsInf(minScore, 0) {
		return CommentScoreBodyResult{InvalidRegex: true, BoundBy: "score_block_regex"}
	}
	shaIdx, scoreIdx, ok := uniqueScoreRegexGroups(scoreRe)
	if !ok {
		return CommentScoreBodyResult{InvalidRegex: true, BoundBy: "score_block_regex"}
	}
	if pendingRe != nil {
		pShaIdx, pOK := uniqueNamedGroup(pendingRe, "sha")
		if !pOK {
			return CommentScoreBodyResult{InvalidRegex: true, BoundBy: "pending_block_regex"}
		}
		for _, sub := range pendingRe.FindAllStringSubmatch(body, -1) {
			if pShaIdx < len(sub) && sub[pShaIdx] == expectedHead {
				return CommentScoreBodyResult{
					Status:  ReviewerStatusPending,
					BoundBy: "pending_block_regex",
				}
			}
		}
	}

	var headScores []string
	hasValidOtherHeadBlock := false
	for _, sub := range scoreRe.FindAllStringSubmatch(body, -1) {
		if shaIdx >= len(sub) || scoreIdx >= len(sub) {
			continue
		}
		sha := sub[shaIdx]
		if sha == expectedHead {
			headScores = append(headScores, sub[scoreIdx])
			continue
		}
		if isValid40Hex(sha) {
			if _, valid := parseStrictFiniteFloat(sub[scoreIdx]); valid {
				hasValidOtherHeadBlock = true
			}
		}
	}
	if !hasValidOtherHeadBlock && pendingRe != nil {
		if pShaIdx, pOK := uniqueNamedGroup(pendingRe, "sha"); pOK {
			for _, sub := range pendingRe.FindAllStringSubmatch(body, -1) {
				if pShaIdx < len(sub) && sub[pShaIdx] != expectedHead && isValid40Hex(sub[pShaIdx]) {
					hasValidOtherHeadBlock = true
					break
				}
			}
		}
	}

	switch len(headScores) {
	case 0:
		if selfEdited && !hasValidOtherHeadBlock {
			return CommentScoreBodyResult{
				Status:  ReviewerStatusEditedWithoutScore,
				BoundBy: "score_block_regex",
			}
		}
		return CommentScoreBodyResult{
			Status:  ReviewerStatusPending,
			BoundBy: "score_block_regex",
		}
	case 1:
		scoreVal, valid := parseStrictFiniteFloat(headScores[0])
		if !valid {
			return CommentScoreBodyResult{
				Status:  ReviewerStatusMalformedScore,
				BoundBy: "score_block_regex",
			}
		}
		if scoreVal < minScore {
			return CommentScoreBodyResult{
				Status:  ReviewerStatusBelowThreshold,
				BoundBy: "score_block_regex",
				Score:   &scoreVal,
			}
		}
		return CommentScoreBodyResult{
			Status:  ReviewerStatusPassed,
			BoundBy: "score_block_regex",
			Score:   &scoreVal,
		}
	default:
		return CommentScoreBodyResult{
			Status:  ReviewerStatusConflictingScoreBlocks,
			BoundBy: "score_block_regex",
		}
	}
}

func uniqueScoreRegexGroups(re *regexp.Regexp) (shaIdx, scoreIdx int, ok bool) {
	if re == nil {
		return -1, -1, false
	}
	shaIdx, okSHA := uniqueNamedGroup(re, "sha")
	scoreIdx, okScore := uniqueNamedGroup(re, "score")
	if !okSHA || !okScore {
		return -1, -1, false
	}
	return shaIdx, scoreIdx, true
}

func uniqueNamedGroup(re *regexp.Regexp, name string) (int, bool) {
	if re == nil {
		return -1, false
	}
	idx := -1
	count := 0
	for i, n := range re.SubexpNames() {
		if n == name {
			idx = i
			count++
		}
	}
	if count != 1 || idx <= 0 {
		return -1, false
	}
	return idx, true
}

// parseStrictFiniteFloat accepts strictly formatted finite decimal numbers,
// rejecting underscores, hex floats, whitespace, NaN, and Inf.
func parseStrictFiniteFloat(s string) (float64, bool) {
	if !isStrictDecimalNumber(s) {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f == 0 {
		f = 0
	}
	return f, true
}

func isStrictDecimalNumber(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	if i >= len(s) {
		return false
	}
	intDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		intDigits++
		i++
	}
	fracDigits := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			fracDigits++
			i++
		}
		if fracDigits == 0 && intDigits == 0 {
			return false
		}
	}
	if intDigits == 0 && fracDigits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

type actorApprovalStatus int

const (
	actorApprovalPending actorApprovalStatus = iota
	actorApprovalApproved
	actorApprovalChangesRequested
	actorApprovalRevoked
)

type actorApprovalResult struct {
	Status              actorApprovalStatus
	Login               string
	PermanentIncomplete []string
}

// evaluateActorApproval is the single shared review and dismissal
// anti-resurrection evaluator used by both formal_review reviewers and
// merge_signal approval mode.
func evaluateActorApproval(
	actor config.ActorRef,
	expectedHead string,
	excludeAuthor *Actor,
	snap PRSnapshot,
) actorApprovalResult {
	var res actorApprovalResult

	if excludeAuthor != nil && actorMatches(excludeAuthor, actor.ActorType, actor.DatabaseID) {
		res.Status = actorApprovalPending
		return res
	}

	var actorReviews []Review
	for _, r := range snap.Reviews {
		if r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if !actorMatches(r.Author, actor.ActorType, actor.DatabaseID) {
			continue
		}
		if r.Author != nil && r.Author.Login != "" {
			res.Login = r.Author.Login
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			res.PermanentIncomplete = append(res.PermanentIncomplete, "unknown_review_state:"+r.State)
			continue
		}
		if r.FullDatabaseID == 0 || r.SubmittedAtUnix <= 0 {
			res.PermanentIncomplete = append(res.PermanentIncomplete, "review_missing_metadata")
			continue
		}
		actorReviews = append(actorReviews, r)
	}

	sortReviewsByOrder(actorReviews)

	// Index dismissals matching this actor.
	dismissalsByReviewDBID := make(map[uint64]ReviewDismissal)
	dismissalsByReviewID := make(map[string]ReviewDismissal)
	var actorDismissals []ReviewDismissal
	for _, d := range snap.ReviewDismissals {
		if !actorMatches(d.ReviewAuthor, actor.ActorType, actor.DatabaseID) {
			continue
		}
		actorDismissals = append(actorDismissals, d)
		if d.ReviewFullDatabaseID > 0 {
			dismissalsByReviewDBID[d.ReviewFullDatabaseID] = d
		}
		if d.ReviewID != "" {
			dismissalsByReviewID[d.ReviewID] = d
		}
	}

	// Find latest live APPROVED review on expectedHead, latest non-dismissed
	// opinionated review overall, and latest opinionated entry from GitHub.
	var latestApprovedOnHead *Review
	var latestLiveOpinionated *Review
	for i := range actorReviews {
		r := &actorReviews[i]
		if r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" {
			latestLiveOpinionated = r
		}
		if r.State == "APPROVED" && r.CommitOID == expectedHead {
			latestApprovedOnHead = r
		}
	}

	var latestOpinionatedFromGH *Review
	for i := range snap.LatestOpinionatedReviews {
		r := &snap.LatestOpinionatedReviews[i]
		if r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if !actorMatches(r.Author, actor.ActorType, actor.DatabaseID) {
			continue
		}
		if r.Author != nil && r.Author.Login != "" && res.Login == "" {
			res.Login = r.Author.Login
		}
		if r.FullDatabaseID == 0 || r.SubmittedAtUnix <= 0 {
			res.PermanentIncomplete = append(res.PermanentIncomplete, "latest_opinionated_review_missing_metadata")
			continue
		}
		if latestOpinionatedFromGH == nil ||
			compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, latestOpinionatedFromGH.SubmittedAtUnix, latestOpinionatedFromGH.FullDatabaseID) > 0 {
			latestOpinionatedFromGH = r
		}
	}

	// Verify completeness on all non-superseded opinionated/dismissed reviews.
	var cutoff *Review
	if latestApprovedOnHead != nil {
		cutoff = latestApprovedOnHead
	} else if latestLiveOpinionated != nil {
		cutoff = latestLiveOpinionated
	}

	for _, r := range actorReviews {
		if cutoff != nil && compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, cutoff.SubmittedAtUnix, cutoff.FullDatabaseID) < 0 {
			continue
		}
		if !isValid40Hex(r.CommitOID) {
			res.PermanentIncomplete = append(res.PermanentIncomplete, "review_missing_commit_oid")
		}
		if r.State == "DISMISSED" {
			d, ok := findMatchingDismissal(r, dismissalsByReviewDBID, dismissalsByReviewID)
			if !ok {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "dismissed_review_missing_event")
			} else if !isValid40Hex(d.ReviewCommitOID) {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "review_dismissal_missing_commit_oid")
			}
		}
	}

	// Verify dismissal timeline entries targeting this actor are conclusive
	// and check for any dismissal at or after A (including mid-pagination
	// dismissal of A itself).
	laterDismissalFromEvents := false
	for _, d := range actorDismissals {
		if d.ReviewFullDatabaseID == 0 || d.ReviewSubmittedAtUnix <= 0 || !isValid40Hex(d.ReviewCommitOID) {
			res.PermanentIncomplete = append(res.PermanentIncomplete, "review_dismissal_missing_metadata")
			continue
		}
		if latestApprovedOnHead != nil {
			sameReviewID := d.ReviewID != "" && latestApprovedOnHead.ID != "" && d.ReviewID == latestApprovedOnHead.ID
			if sameReviewID || compareReviewOrder(d.ReviewSubmittedAtUnix, d.ReviewFullDatabaseID, latestApprovedOnHead.SubmittedAtUnix, latestApprovedOnHead.FullDatabaseID) >= 0 {
				laterDismissalFromEvents = true
			}
		}
	}

	res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
	if len(res.PermanentIncomplete) > 0 {
		res.Status = actorApprovalPending
		return res
	}

	// Check for effective live CHANGES_REQUESTED on expectedHead.
	if hasEffectiveChangesRequested(latestLiveOpinionated, latestOpinionatedFromGH, expectedHead) {
		res.Status = actorApprovalChangesRequested
		return res
	}

	if latestApprovedOnHead == nil {
		res.Status = actorApprovalPending
		return res
	}

	// Latest live APPROVED review A on expectedHead must be present in
	// latestOpinionatedReviews.
	if latestOpinionatedFromGH == nil ||
		latestOpinionatedFromGH.FullDatabaseID != latestApprovedOnHead.FullDatabaseID ||
		latestOpinionatedFromGH.State != "APPROVED" ||
		latestOpinionatedFromGH.CommitOID != expectedHead {
		res.Status = actorApprovalPending
		return res
	}

	// Anti-resurrection: no later CHANGES_REQUESTED or DISMISSED review by this
	// actor (regardless of its commit OID) may have (submittedAt, fullDatabaseId)
	// strictly greater than A. Older superseded dismissals remain allowed.
	if laterDismissalFromEvents {
		res.Status = actorApprovalRevoked
		return res
	}
	for _, r := range actorReviews {
		if r.State != "CHANGES_REQUESTED" && r.State != "DISMISSED" {
			continue
		}
		if compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, latestApprovedOnHead.SubmittedAtUnix, latestApprovedOnHead.FullDatabaseID) > 0 {
			res.Status = actorApprovalRevoked
			return res
		}
	}

	res.Status = actorApprovalApproved
	return res
}

func findMatchingDismissal(
	r Review,
	byDBID map[uint64]ReviewDismissal,
	byID map[string]ReviewDismissal,
) (ReviewDismissal, bool) {
	if r.FullDatabaseID > 0 {
		if d, ok := byDBID[r.FullDatabaseID]; ok {
			return d, true
		}
	}
	if r.ID != "" {
		if d, ok := byID[r.ID]; ok {
			return d, true
		}
	}
	return ReviewDismissal{}, false
}

func hasEffectiveChangesRequested(latestLive, latestGH *Review, expectedHead string) bool {
	if latestLive != nil && latestLive.State == "CHANGES_REQUESTED" && latestLive.CommitOID == expectedHead {
		return true
	}
	if latestGH != nil && latestGH.State == "CHANGES_REQUESTED" && latestGH.CommitOID == expectedHead {
		if latestLive != nil && latestLive.State == "APPROVED" &&
			latestLive.CommitOID == expectedHead &&
			compareReviewOrder(latestLive.SubmittedAtUnix, latestLive.FullDatabaseID, latestGH.SubmittedAtUnix, latestGH.FullDatabaseID) > 0 {
			return false
		}
		return true
	}
	return false
}

type reviewerEvalResult struct {
	Reviewers           []ReviewerResult
	Threads             ThreadSummary
	HasChangesRequested bool
	HasPendingReviewer  bool
	AdvisorySignal      bool
	ChangesBlockedBy    []string
	PendingBlockedBy    []string
	PermanentIncomplete []string
	// EarlierCommitChanges names change requests on an earlier commit that are
	// still outstanding. They hold a pass without being feedback on this head.
	EarlierCommitChanges []string
	// MatchedComments collects configured comment_score comments for fingerprinting.
	MatchedComments []IssueComment
	// MatchedDeletions collects matching comment deletion events for fingerprinting.
	MatchedDeletions []CommentDeletion
}

func evaluateReviewersAndThreads(
	in EvalInput,
	auth reducedCommit,
) reviewerEvalResult {
	snap := in.Snapshot
	policy := in.Policy.HostPolicy
	var res reviewerEvalResult
	res.Reviewers = make([]ReviewerResult, 0, len(policy.Reviewers))

	// Validate snapshot actors, review states, and metadata across PR author,
	// opinionated/dismissed reviews, dismissals, and comment_score inputs.
	if reason := validateActor(snap.Author, "pr_author"); reason != "" {
		res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
	}
	for _, r := range snap.Reviews {
		if r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if reason := validateReviewIntegrity(r, "review"); reason != "" {
			res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
		}
		if reason := validateActor(r.Author, "review"); reason != "" {
			res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
		}
	}
	for _, r := range snap.LatestOpinionatedReviews {
		if r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if reason := validateReviewIntegrity(r, "latest_opinionated_review"); reason != "" {
			res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
		}
		if reason := validateActor(r.Author, "latest_opinionated_review"); reason != "" {
			res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
		}
	}
	for _, d := range snap.ReviewDismissals {
		if reason := validateActor(d.ReviewAuthor, "review_dismissal"); reason != "" {
			res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
		}
	}

	hasCommentScoreReviewer := false
	for _, rr := range policy.Reviewers {
		if rr.Mode == config.ReviewerModeCommentScore {
			hasCommentScoreReviewer = true
			break
		}
	}
	if hasCommentScoreReviewer {
		for _, c := range snap.IssueComments {
			if reason := validateActor(c.Author, "issue_comment"); reason != "" {
				res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
			}
		}
	}

	// Evaluate configured reviewers.
	configuredActorKeys := make(map[config.ActorRef]struct{})
	alreadyReportedFormalCR := make(map[config.ActorRef]struct{})
	for _, rule := range policy.Reviewers {
		if rule.IsGitHubActionsWorkflow() {
			if !policy.AllowPRWorkflowReviewer {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "policy_pr_workflow_reviewer_disallowed:"+rule.Name)
				res.Reviewers = append(res.Reviewers, ReviewerResult{
					Name:               rule.Name,
					ActorType:          string(rule.ActorType),
					DatabaseID:         rule.DatabaseID,
					AppDatabaseID:      rule.AppDatabaseID,
					WorkflowDatabaseID: rule.WorkflowDatabaseID,
					Status:             ReviewerStatusAdvisoryRejected,
					BoundBy:            string(rule.Mode),
				})
				continue
			}
			res.AdvisorySignal = true
		}

		switch rule.Mode {
		case config.ReviewerModeFormalReview:
			actor := config.ActorRef{ActorType: rule.ActorType, DatabaseID: rule.DatabaseID}
			configuredActorKeys[actor] = struct{}{}
			ar := evaluateActorApproval(actor, in.ExpectedHead, nil, snap)
			res.PermanentIncomplete = append(res.PermanentIncomplete, ar.PermanentIncomplete...)
			rr := ReviewerResult{
				Name:       rule.Name,
				ActorType:  string(rule.ActorType),
				DatabaseID: rule.DatabaseID,
				Login:      ar.Login,
				BoundBy:    "formal_review",
			}
			switch ar.Status {
			case actorApprovalApproved:
				rr.Status = ReviewerStatusPassed
			case actorApprovalChangesRequested:
				rr.Status = ReviewerStatusChangesRequested
				alreadyReportedFormalCR[actor] = struct{}{}
				res.HasChangesRequested = true
				res.ChangesBlockedBy = append(res.ChangesBlockedBy, fmt.Sprintf("reviewer:%s:changes_requested", rule.Name))
			case actorApprovalRevoked:
				rr.Status = ReviewerStatusRevoked
				res.HasPendingReviewer = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, fmt.Sprintf("reviewer:%s:approval_revoked", rule.Name))
			default:
				rr.Status = ReviewerStatusPending
				res.HasPendingReviewer = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, fmt.Sprintf("reviewer:%s:pending", rule.Name))
			}
			res.Reviewers = append(res.Reviewers, rr)

		case config.ReviewerModeCheckRun:
			rr := evaluateCheckRunReviewer(rule, auth)
			res.Reviewers = append(res.Reviewers, rr)
			switch rr.Status {
			case ReviewerStatusPassed:
			case ReviewerStatusFailed:
				res.HasChangesRequested = true
				res.ChangesBlockedBy = append(res.ChangesBlockedBy, fmt.Sprintf("reviewer:%s:check_failed", rule.Name))
			default:
				res.HasPendingReviewer = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, fmt.Sprintf("reviewer:%s:pending", rule.Name))
			}

		case config.ReviewerModeCommentScore:
			configuredActorKeys[config.ActorRef{ActorType: rule.ActorType, DatabaseID: rule.DatabaseID}] = struct{}{}
			crRes, matchedComments, matchedDels, incomplete := evaluateCommentScoreReviewer(rule, in)
			res.PermanentIncomplete = append(res.PermanentIncomplete, incomplete...)
			res.MatchedComments = append(res.MatchedComments, matchedComments...)
			res.MatchedDeletions = append(res.MatchedDeletions, matchedDels...)
			res.Reviewers = append(res.Reviewers, crRes)
			switch crRes.Status {
			case ReviewerStatusPassed:
			case ReviewerStatusPending:
				res.HasPendingReviewer = true
				res.PendingBlockedBy = append(res.PendingBlockedBy, fmt.Sprintf("reviewer:%s:pending", rule.Name))
			default:
				res.HasChangesRequested = true
				res.ChangesBlockedBy = append(res.ChangesBlockedBy, crRes.Reason)
			}
		default:
			res.PermanentIncomplete = append(res.PermanentIncomplete, "unknown_reviewer_mode:"+string(rule.Mode))
		}
	}

	// Evaluate actionable CHANGES_REQUESTED on expectedHead from any configured
	// reviewer (e.g. comment_score bot submitting a formal review), allowed_actors
	// entry, or maintainer (OWNER|MEMBER|COLLABORATOR, excluding pr.author).
	crReasons, earlierReasons, crIncomplete := evaluateActionableChangesRequested(in, configuredActorKeys, alreadyReportedFormalCR)
	res.EarlierCommitChanges = dedupeStrings(earlierReasons)
	res.PermanentIncomplete = append(res.PermanentIncomplete, crIncomplete...)
	if len(crReasons) > 0 {
		res.HasChangesRequested = true
		res.ChangesBlockedBy = append(res.ChangesBlockedBy, crReasons...)
	}

	// Evaluate unresolved review threads according to threads.outdated_policy.
	threads, threadIncomplete := evaluateThreads(snap.ReviewThreads, policy.Threads.OutdatedPolicy)
	res.PermanentIncomplete = append(res.PermanentIncomplete, threadIncomplete...)
	res.Threads = threads
	if len(threads.Items) > 0 {
		res.HasChangesRequested = true
		res.ChangesBlockedBy = append(res.ChangesBlockedBy, fmt.Sprintf("unresolved_threads:%d", len(threads.Items)))
	}

	res.ChangesBlockedBy = dedupeStrings(res.ChangesBlockedBy)
	res.PendingBlockedBy = dedupeStrings(res.PendingBlockedBy)
	res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
	return res
}

func evaluateCheckRunReviewer(rule config.ReviewerRule, auth reducedCommit) ReviewerResult {
	res := ReviewerResult{
		Name:               rule.Name,
		AppDatabaseID:      rule.AppDatabaseID,
		WorkflowDatabaseID: rule.WorkflowDatabaseID,
		BoundBy:            "check_run",
		Status:             ReviewerStatusPending,
	}

	var matched []effectiveCheckRun
	for _, cr := range auth.CheckRuns {
		if cr.AppDatabaseID != rule.AppDatabaseID || cr.Name != rule.CheckName {
			continue
		}
		if rule.WorkflowDatabaseID > 0 && cr.WorkflowDatabaseID != rule.WorkflowDatabaseID {
			continue
		}
		matched = append(matched, cr)
	}
	if len(matched) == 0 {
		return res
	}

	allStrictSuccess := true
	for _, cr := range matched {
		if cr.Status == "COMPLETED" {
			switch cr.Conclusion {
			case "SUCCESS":
				continue
			case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "CANCELLED":
				res.Status = ReviewerStatusFailed
				return res
			default:
				// SKIPPED, NEUTRAL, STALE, null, or unknown remain pending for check_run reviewers.
				allStrictSuccess = false
			}
		} else {
			allStrictSuccess = false
		}
	}
	if allStrictSuccess {
		res.Status = ReviewerStatusPassed
	}
	return res
}

func evaluateCommentScoreReviewer(
	rule config.ReviewerRule,
	in EvalInput,
) (ReviewerResult, []IssueComment, []CommentDeletion, []string) {
	snap := in.Snapshot
	minScore := rule.MinScore
	rr := ReviewerResult{
		Name:       rule.Name,
		ActorType:  string(rule.ActorType),
		DatabaseID: rule.DatabaseID,
		BoundBy:    "score_block_regex",
		MinScore:   &minScore,
		Status:     ReviewerStatusPending,
	}

	var incomplete []string
	scoreRe, err := regexp.Compile(rule.ScoreBlockRegex)
	if err != nil {
		return rr, nil, nil, []string{"invalid_reviewer_regex:" + rule.Name}
	}
	var pendingRe *regexp.Regexp
	if rule.PendingBlockRegex != "" {
		pendingRe, err = regexp.Compile(rule.PendingBlockRegex)
		if err != nil {
			return rr, nil, nil, []string{"invalid_reviewer_regex:" + rule.Name}
		}
	}

	// Collect all comments authored by the configured reviewer.
	var comments []IssueComment
	for _, c := range snap.IssueComments {
		if !actorMatches(c.Author, rule.ActorType, rule.DatabaseID) {
			continue
		}
		if c.Author != nil && c.Author.Login != "" {
			rr.Login = c.Author.Login
		}
		if c.FullDatabaseID == 0 || c.CreatedAtUnix <= 0 {
			incomplete = append(incomplete, "comment_missing_metadata:"+rule.Name)
			continue
		}
		if transportguard.HasCaretControlAmbiguity(c.Body) {
			incomplete = append(incomplete, "transport_sanitized_ambiguity")
			continue
		}
		comments = append(comments, c)
	}

	sort.Slice(comments, func(i, j int) bool {
		if comments[i].CreatedAtUnix != comments[j].CreatedAtUnix {
			return comments[i].CreatedAtUnix < comments[j].CreatedAtUnix
		}
		return comments[i].FullDatabaseID < comments[j].FullDatabaseID
	})

	var latest *IssueComment
	if len(comments) > 0 {
		latest = &comments[len(comments)-1]
	}

	// Determine deletion guard threshold.
	delThreshold := commentDeletionThreshold(latest, in.HeadFirstSeenAtUnix, snap.HeadCommit)

	// Check CommentDeletedEvents targeting this reviewer. Every deletion event
	// must carry a valid DeletedCommentAuthor and positive timestamp; never fall
	// back to the deleting Actor to prove non-match.
	var matchedDeletions []CommentDeletion
	deletionDetected := false
	for _, del := range snap.CommentDeletions {
		if reason := validateActor(del.DeletedCommentAuthor, "comment_deletion"); reason != "" {
			incomplete = append(incomplete, reason)
			continue
		}
		if del.CreatedAtUnix <= 0 {
			incomplete = append(incomplete, "comment_deletion_missing_timestamp")
			continue
		}
		if !actorMatches(del.DeletedCommentAuthor, rule.ActorType, rule.DatabaseID) {
			continue
		}
		matchedDeletions = append(matchedDeletions, del)
		if del.CreatedAtUnix >= delThreshold {
			deletionDetected = true
		}
	}

	if len(incomplete) > 0 {
		return rr, comments, matchedDeletions, dedupeStrings(incomplete)
	}

	if deletionDetected {
		rr.Status = ReviewerStatusDeletedComment
		rr.Reason = fmt.Sprintf("reviewer:%s:deleted_comment", rule.Name)
		return rr, comments, matchedDeletions, nil
	}

	// Check per-head high-water mark regression (silent comment deletion).
	if hw, ok := in.CommentHighWater[rule.Name]; ok && hw.ExpectedHead == in.ExpectedHead && hw.MaxSeenFullDatabaseID > 0 {
		if latest == nil || latest.FullDatabaseID < hw.MaxSeenFullDatabaseID {
			rr.Status = ReviewerStatusDeletedComment
			rr.Reason = fmt.Sprintf("reviewer:%s:comment_high_water_regression", rule.Name)
			return rr, comments, matchedDeletions, nil
		}
	}

	if latest == nil {
		rr.Status = ReviewerStatusPending
		return rr, comments, matchedDeletions, nil
	}

	// Third-party edit guard on C_latest.
	selfEdited := false
	if latest.LastEditedAtUnix != nil {
		if latest.Editor != nil && (latest.Editor.TypeName == "User" || latest.Editor.TypeName == "Bot") && latest.Editor.DatabaseID <= 0 {
			return rr, comments, matchedDeletions, []string{"comment_editor_missing_database_id"}
		}
		if !actorMatches(latest.Editor, rule.ActorType, rule.DatabaseID) {
			rr.Status = ReviewerStatusTamperedComment
			rr.Reason = fmt.Sprintf("reviewer:%s:tampered_comment", rule.Name)
			return rr, comments, matchedDeletions, nil
		}
		selfEdited = true
	}

	bodyRes := EvaluateCommentScoreBody(latest.Body, in.ExpectedHead, scoreRe, pendingRe, rule.MinScore, selfEdited)
	if bodyRes.CaretAmbiguity {
		return rr, comments, matchedDeletions, []string{"transport_sanitized_ambiguity"}
	}
	if bodyRes.InvalidRegex {
		return rr, comments, matchedDeletions, []string{"invalid_reviewer_regex:" + rule.Name}
	}

	rr.Status = bodyRes.Status
	rr.BoundBy = bodyRes.BoundBy
	rr.Score = bodyRes.Score
	switch bodyRes.Status {
	case ReviewerStatusPassed, ReviewerStatusPending:
	case ReviewerStatusBelowThreshold:
		rr.Reason = fmt.Sprintf("reviewer:%s:score_%g_below_%g", rule.Name, *bodyRes.Score, rule.MinScore)
	case ReviewerStatusMalformedScore:
		rr.Reason = fmt.Sprintf("reviewer:%s:malformed_score", rule.Name)
	case ReviewerStatusConflictingScoreBlocks:
		rr.Reason = fmt.Sprintf("reviewer:%s:conflicting_score_blocks", rule.Name)
	case ReviewerStatusEditedWithoutScore:
		rr.Reason = fmt.Sprintf("reviewer:%s:edited_without_score", rule.Name)
	default:
		rr.Reason = fmt.Sprintf("reviewer:%s:%s", rule.Name, bodyRes.Status)
	}
	return rr, comments, matchedDeletions, nil
}

func commentDeletionThreshold(latest *IssueComment, headFirstSeenAt int64, headCommit *CommitChecks) int64 {
	if latest != nil {
		return latest.CreatedAtUnix
	}
	var committedAt int64
	if headCommit != nil {
		committedAt = headCommit.CommittedAtUnix
	}
	switch {
	case headFirstSeenAt > 0 && committedAt > 0:
		if headFirstSeenAt < committedAt {
			return headFirstSeenAt
		}
		return committedAt
	case committedAt > 0:
		return committedAt
	case headFirstSeenAt > 0:
		return headFirstSeenAt
	default:
		return 0
	}
}

func validateReviewIntegrity(r Review, scope string) string {
	switch r.State {
	case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
	default:
		return "unknown_review_state:" + r.State
	}
	if r.FullDatabaseID == 0 || r.SubmittedAtUnix <= 0 {
		return scope + "_missing_metadata"
	}
	return ""
}

func evaluateActionableChangesRequested(
	in EvalInput,
	configuredActorKeys map[config.ActorRef]struct{},
	alreadyReportedFormalCR map[config.ActorRef]struct{},
) (blockedBy, earlierCommit, incomplete []string) {
	snap := in.Snapshot
	policy := in.Policy.HostPolicy

	allowedActors := make(map[config.ActorRef]struct{}, len(policy.MergeSignal.AllowedActors))
	for _, a := range policy.MergeSignal.AllowedActors {
		allowedActors[a] = struct{}{}
	}

	// Group live (non-commented, non-pending, non-dismissed) reviews per actor.
	type actorKey struct {
		typeName string
		id       int64
		login    string
	}
	keyOf := func(a *Actor) actorKey {
		if a == nil {
			return actorKey{}
		}
		if a.TypeName == "User" || a.TypeName == "Bot" {
			return actorKey{typeName: a.TypeName, id: a.DatabaseID}
		}
		return actorKey{typeName: a.TypeName, login: a.Login}
	}

	latestLiveByActor := make(map[actorKey]Review)
	for _, r := range snap.Reviews {
		if r.State != "APPROVED" && r.State != "CHANGES_REQUESTED" {
			continue
		}
		if r.Author == nil {
			continue
		}
		k := keyOf(r.Author)
		prev, exists := latestLiveByActor[k]
		if !exists || compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, prev.SubmittedAtUnix, prev.FullDatabaseID) > 0 {
			latestLiveByActor[k] = r
		}
	}

	latestGHByActor := make(map[actorKey]Review)
	for _, r := range snap.LatestOpinionatedReviews {
		if r.State != "APPROVED" && r.State != "CHANGES_REQUESTED" {
			continue
		}
		if r.Author == nil {
			continue
		}
		k := keyOf(r.Author)
		prev, exists := latestGHByActor[k]
		if !exists || compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, prev.SubmittedAtUnix, prev.FullDatabaseID) > 0 {
			latestGHByActor[k] = r
		}
	}

	// A later approval or dismissal answers a change request on an earlier
	// commit. Dismissed reviews count because branch protection can dismiss the
	// approval that answered it.
	latestAnswerByActor := make(map[actorKey]Review)
	for _, reviews := range [][]Review{snap.Reviews, snap.LatestOpinionatedReviews} {
		for _, r := range reviews {
			if (r.State != "APPROVED" && r.State != "DISMISSED") || r.Author == nil {
				continue
			}
			k := keyOf(r.Author)
			prev, exists := latestAnswerByActor[k]
			if !exists || compareReviewOrder(r.SubmittedAtUnix, r.FullDatabaseID, prev.SubmittedAtUnix, prev.FullDatabaseID) > 0 {
				latestAnswerByActor[k] = r
			}
		}
	}

	dismissedReviewIDs := make(map[uint64]bool)
	for _, r := range snap.Reviews {
		if r.State == "DISMISSED" {
			dismissedReviewIDs[r.FullDatabaseID] = true
		}
	}

	allKeys := make(map[actorKey]struct{}, len(latestLiveByActor)+len(latestGHByActor))
	for k := range latestLiveByActor {
		allKeys[k] = struct{}{}
	}
	for k := range latestGHByActor {
		allKeys[k] = struct{}{}
	}

	for k := range allKeys {
		var livePtr, ghPtr *Review
		if r, ok := latestLiveByActor[k]; ok {
			cp := r
			livePtr = &cp
		}
		if r, ok := latestGHByActor[k]; ok {
			cp := r
			ghPtr = &cp
		}

		// Pick representative review to check actor category and commit OID.
		var candidate *Review
		if livePtr != nil && livePtr.State == "CHANGES_REQUESTED" {
			candidate = livePtr
			// The newer request speaks for the actor, unless Reviews already shows
			// it dismissed or it would take a block off the expected head.
			if ghPtr != nil && ghPtr.State == "CHANGES_REQUESTED" && !dismissedReviewIDs[ghPtr.FullDatabaseID] &&
				(livePtr.CommitOID != in.ExpectedHead || ghPtr.CommitOID == in.ExpectedHead) &&
				compareReviewOrder(ghPtr.SubmittedAtUnix, ghPtr.FullDatabaseID, livePtr.SubmittedAtUnix, livePtr.FullDatabaseID) > 0 {
				candidate = ghPtr
			}
		} else if ghPtr != nil && ghPtr.State == "CHANGES_REQUESTED" {
			if livePtr != nil && livePtr.State == "APPROVED" &&
				livePtr.CommitOID == in.ExpectedHead &&
				compareReviewOrder(livePtr.SubmittedAtUnix, livePtr.FullDatabaseID, ghPtr.SubmittedAtUnix, ghPtr.FullDatabaseID) > 0 {
				continue
			}
			candidate = ghPtr
		}
		if candidate == nil {
			continue
		}

		if !isActionableChangesRequestedActor(candidate.Author, candidate.AuthorAssociation, snap.Author, configuredActorKeys, allowedActors) {
			continue
		}
		if !isValid40Hex(candidate.CommitOID) {
			incomplete = append(incomplete, "changes_requested_missing_commit_oid")
			continue
		}
		label := candidate.Author.Login
		if label == "" {
			label = fmt.Sprintf("%s:%d", candidate.Author.TypeName, candidate.Author.DatabaseID)
		}
		if candidate.CommitOID != in.ExpectedHead {
			answer, answered := latestAnswerByActor[k]
			if !answered || compareReviewOrder(answer.SubmittedAtUnix, answer.FullDatabaseID, candidate.SubmittedAtUnix, candidate.FullDatabaseID) < 0 {
				earlierCommit = append(earlierCommit, "changes_requested_earlier_commit:"+label)
			}
			continue
		}
		if candidate.Author.TypeName == "User" || candidate.Author.TypeName == "Bot" {
			ref := config.ActorRef{ActorType: config.ActorType(candidate.Author.TypeName), DatabaseID: candidate.Author.DatabaseID}
			if _, dup := alreadyReportedFormalCR[ref]; dup {
				continue
			}
		}
		blockedBy = append(blockedBy, "changes_requested:"+label)
	}

	return dedupeStrings(blockedBy), earlierCommit, dedupeStrings(incomplete)
}

func isActionableChangesRequestedActor(
	actor *Actor,
	association string,
	prAuthor *Actor,
	configured map[config.ActorRef]struct{},
	allowed map[config.ActorRef]struct{},
) bool {
	if actor == nil {
		return false
	}
	if actor.TypeName == "User" || actor.TypeName == "Bot" {
		ref := config.ActorRef{ActorType: config.ActorType(actor.TypeName), DatabaseID: actor.DatabaseID}
		if _, ok := configured[ref]; ok {
			return true
		}
		if !sameActor(actor, prAuthor) {
			if _, ok := allowed[ref]; ok {
				return true
			}
		}
	}
	if sameActor(actor, prAuthor) {
		return false
	}
	return isMaintainerAssociation(association)
}

func isMaintainerAssociation(assoc string) bool {
	switch assoc {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	default:
		return false
	}
}

func evaluateThreads(threads []ReviewThread, outdatedPolicy config.OutdatedPolicy) (ThreadSummary, []string) {
	summary := ThreadSummary{
		Items: []ThreadItem{},
	}
	var incomplete []string

	for _, t := range threads {
		if t.IsResolved {
			continue
		}
		summary.Total++
		if t.IsOutdated {
			summary.Outdated++
		}
		blocking := outdatedPolicy == config.OutdatedBlock || !t.IsOutdated
		if !blocking {
			continue
		}
		if reason := validateActor(t.Author, "review_thread"); reason != "" {
			incomplete = append(incomplete, reason)
			continue
		}
		var lineCopy *int
		if t.Line != nil {
			v := *t.Line
			lineCopy = &v
		}
		summary.Items = append(summary.Items, ThreadItem{
			ThreadID:          t.ID,
			Path:              t.Path,
			Line:              lineCopy,
			Author:            t.Author.Login,
			AuthorType:        t.Author.TypeName,
			AuthorDatabaseID:  t.Author.DatabaseID,
			AuthorAssociation: t.AuthorAssociation,
		})
	}

	sort.Slice(summary.Items, func(i, j int) bool {
		return summary.Items[i].ThreadID < summary.Items[j].ThreadID
	})
	return summary, dedupeStrings(incomplete)
}

type mergeSignalEvalResult struct {
	Satisfied           bool
	Advisory            bool
	PermanentIncomplete []string
}

func evaluateMergeSignal(in EvalInput) mergeSignalEvalResult {
	snap := in.Snapshot
	ms := in.Policy.HostPolicy.MergeSignal

	switch ms.Mode {
	case "", config.MergeSignalNone:
		return mergeSignalEvalResult{Satisfied: true}

	case config.MergeSignalApproval:
		var res mergeSignalEvalResult
		for _, actor := range ms.AllowedActors {
			if actor.IsGitHubActionsBot() {
				continue
			}
			ar := evaluateActorApproval(actor, in.ExpectedHead, snap.Author, snap)
			res.PermanentIncomplete = append(res.PermanentIncomplete, ar.PermanentIncomplete...)
			if ar.Status == actorApprovalApproved && len(ar.PermanentIncomplete) == 0 {
				res.Satisfied = true
			}
		}
		res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
		if len(res.PermanentIncomplete) > 0 {
			res.Satisfied = false
		}
		return res

	case config.MergeSignalLabel:
		var res mergeSignalEvalResult
		for _, lbl := range snap.Labels {
			if transportguard.HasCaretControlAmbiguity(lbl) {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "transport_sanitized_ambiguity")
			}
		}
		for _, lbl := range ms.Labels {
			if transportguard.HasCaretControlAmbiguity(lbl) {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "transport_sanitized_ambiguity")
			}
		}
		for _, ev := range snap.LabelEvents {
			if transportguard.HasCaretControlAmbiguity(ev.LabelName) {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "transport_sanitized_ambiguity")
			}
		}
		res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
		if len(res.PermanentIncomplete) > 0 {
			return res
		}
		if !ms.AllowAdvisoryLabel || len(ms.Labels) == 0 || len(ms.AllowedActors) == 0 {
			return res
		}

		present := make(map[string]struct{}, len(snap.Labels))
		for _, lbl := range snap.Labels {
			present[lbl] = struct{}{}
		}
		configuredPresent := make(map[string]struct{}, len(ms.Labels))
		for _, wantLabel := range ms.Labels {
			if _, ok := present[wantLabel]; ok {
				configuredPresent[wantLabel] = struct{}{}
			}
		}

		// Collect all LABELED_EVENT entries sharing the maximal CreatedAtUnix
		// per configured present label without breaking same-second ties by ID.
		maxTimeByLabel := make(map[string]int64, len(configuredPresent))
		maxEventsByLabel := make(map[string][]LabelEvent, len(configuredPresent))
		for _, ev := range snap.LabelEvents {
			if _, ok := configuredPresent[ev.LabelName]; !ok {
				continue
			}
			if ev.CreatedAtUnix <= 0 {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "label_event_missing_timestamp")
				continue
			}
			if reason := validateActor(ev.Actor, "label_event"); reason != "" {
				res.PermanentIncomplete = append(res.PermanentIncomplete, reason)
				continue
			}
			prevMax, exists := maxTimeByLabel[ev.LabelName]
			switch {
			case !exists || ev.CreatedAtUnix > prevMax:
				maxTimeByLabel[ev.LabelName] = ev.CreatedAtUnix
				maxEventsByLabel[ev.LabelName] = []LabelEvent{ev}
			case ev.CreatedAtUnix == prevMax:
				maxEventsByLabel[ev.LabelName] = append(maxEventsByLabel[ev.LabelName], ev)
			}
		}

		for _, wantLabel := range ms.Labels {
			events := maxEventsByLabel[wantLabel]
			if len(events) == 0 {
				continue
			}
			allAllowed := true
			anyAllowed := false
			for _, ev := range events {
				if isAllowedMergeActor(ev.Actor, ms.AllowedActors) {
					anyAllowed = true
				} else {
					allAllowed = false
				}
			}
			if allAllowed {
				res.Satisfied = true
				res.Advisory = true
			} else if anyAllowed {
				res.PermanentIncomplete = append(res.PermanentIncomplete, "label_event_tie:"+wantLabel)
			}
		}
		res.PermanentIncomplete = dedupeStrings(res.PermanentIncomplete)
		if len(res.PermanentIncomplete) > 0 {
			res.Satisfied = false
			res.Advisory = false
		}
		return res

	default:
		return mergeSignalEvalResult{
			PermanentIncomplete: []string{"unknown_merge_signal_mode:" + string(ms.Mode)},
		}
	}
}

func isAllowedMergeActor(actor *Actor, allowed []config.ActorRef) bool {
	if actor == nil {
		return false
	}
	for _, ref := range allowed {
		if ref.IsGitHubActionsBot() {
			continue
		}
		if actorMatches(actor, ref.ActorType, ref.DatabaseID) {
			return true
		}
	}
	return false
}

func validateActor(actor *Actor, scope string) string {
	if actor == nil {
		return scope + "_null_actor"
	}
	switch actor.TypeName {
	case "User", "Bot":
		if actor.DatabaseID <= 0 {
			return scope + "_missing_actor_database_id"
		}
		return ""
	case "Mannequin", "Organization", "EnterpriseUserAccount":
		return ""
	default:
		return scope + "_unknown_actor_type"
	}
}

func actorMatches(actor *Actor, wantType config.ActorType, wantID int64) bool {
	return actor != nil &&
		actor.TypeName == string(wantType) &&
		actor.DatabaseID > 0 &&
		actor.DatabaseID == wantID
}

func sameActor(a, b *Actor) bool {
	if a == nil || b == nil {
		return false
	}
	if (a.TypeName != "User" && a.TypeName != "Bot") || a.TypeName != b.TypeName {
		return false
	}
	return a.DatabaseID > 0 && a.DatabaseID == b.DatabaseID
}

func sortReviewsByOrder(reviews []Review) {
	sort.Slice(reviews, func(i, j int) bool {
		cmp := compareReviewOrder(reviews[i].SubmittedAtUnix, reviews[i].FullDatabaseID, reviews[j].SubmittedAtUnix, reviews[j].FullDatabaseID)
		if cmp != 0 {
			return cmp < 0
		}
		return reviews[i].ID < reviews[j].ID
	})
}

func compareReviewOrder(subA int64, idA uint64, subB int64, idB uint64) int {
	if subA != subB {
		if subA > subB {
			return 1
		}
		return -1
	}
	if idA != idB {
		if idA > idB {
			return 1
		}
		return -1
	}
	return 0
}

func isValid40Hex(s string) bool {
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

func isAllowedBaseBranch(branch string, allowed []string) bool {
	if branch == "" {
		return false
	}
	for _, b := range allowed {
		if b == branch {
			return true
		}
	}
	return false
}
