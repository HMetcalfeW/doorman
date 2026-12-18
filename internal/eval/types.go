// Package eval implements the pure, deterministic pull-request evaluation
// engine, two-stage settlement state machine, normative snapshot fingerprinting,
// and body-free verdict construction.
package eval

import (
	"bytes"
	"encoding/json"

	"github.com/HMetcalfeW/doorman/internal/config"
)

const (
	// VerdictSchemaVersion is the schema identifier for body-free verdict payloads.
	VerdictSchemaVersion = "doorman.verdict.v1"

	// ExitOK indicates a green target verdict or successful command.
	ExitOK = 0
	// ExitChangesRequested indicates actionable review feedback or unresolved threads.
	ExitChangesRequested = 10
	// ExitCIFailed indicates an active-scope check failure.
	ExitCIFailed = 11
	// ExitConflict indicates merge conflict state.
	ExitConflict = 12
	// ExitStaleHead indicates observed PR head diverged from expected head.
	ExitStaleHead = 13
	// ExitMerged indicates the expected head merged into the expected base with a merge commit.
	ExitMerged = 14
	// ExitMergedDifferentHead indicates merge under a different head, wrong base, or missing merge commit.
	ExitMergedDifferentHead = 15
	// ExitClosed indicates the PR was closed without merging.
	ExitClosed = 16
	// ExitNeedsUpdate indicates the PR branch is behind its base branch in merge phase.
	ExitNeedsUpdate = 17
	// ExitAwaitingHuman indicates a human gate when exit-on-human-gate is enabled.
	ExitAwaitingHuman = 18
	// ExitIncompleteSnapshot indicates incomplete, unreadable, or ambiguous snapshot evidence.
	ExitIncompleteSnapshot = 19
	// ExitPolicyError indicates usage, configuration, or policy authorization failure.
	ExitPolicyError = 20
	// ExitTimeout indicates the wait deadline elapsed while still pending.
	ExitTimeout = 124
)

// Phase identifies which workflow stage is being evaluated.
type Phase string

const (
	PhaseReview Phase = "review"
	PhaseMerge  Phase = "merge"
)

// HeadSource describes how ExpectedHead was supplied to the evaluator.
type HeadSource string

const (
	HeadSourcePinnedFlag   HeadSource = "pinned_flag"
	HeadSourceTipBootstrap HeadSource = "tip_bootstrap"
	HeadSourceWatch        HeadSource = "watch"
)

// Outcome is the canonical top-level classification returned by the evaluator.
type Outcome string

const (
	OutcomeReviewPassed        Outcome = "review_passed"
	OutcomeReadyToMerge        Outcome = "ready_to_merge"
	OutcomeChangesRequested    Outcome = "changes_requested"
	OutcomeCIFailed            Outcome = "ci_failed"
	OutcomeConflict            Outcome = "conflict"
	OutcomeStaleHead           Outcome = "stale_head"
	OutcomeMerged              Outcome = "merged"
	OutcomeMergedDifferentHead Outcome = "merged_different_head"
	OutcomeClosed              Outcome = "closed"
	OutcomeNeedsUpdate         Outcome = "needs_update"
	OutcomeAwaitingHuman       Outcome = "awaiting_human"
	OutcomeIncompleteSnapshot  Outcome = "incomplete_snapshot"
	OutcomePending             Outcome = "pending"
)

// ExitCode maps an Outcome to its process exit status. Unrecognized outcomes
// fail closed to ExitIncompleteSnapshot.
func (o Outcome) ExitCode() int {
	switch o {
	case OutcomeReviewPassed, OutcomeReadyToMerge, OutcomePending:
		return ExitOK
	case OutcomeChangesRequested:
		return ExitChangesRequested
	case OutcomeCIFailed:
		return ExitCIFailed
	case OutcomeConflict:
		return ExitConflict
	case OutcomeStaleHead:
		return ExitStaleHead
	case OutcomeMerged:
		return ExitMerged
	case OutcomeMergedDifferentHead:
		return ExitMergedDifferentHead
	case OutcomeClosed:
		return ExitClosed
	case OutcomeNeedsUpdate:
		return ExitNeedsUpdate
	case OutcomeAwaitingHuman:
		return ExitAwaitingHuman
	case OutcomeIncompleteSnapshot:
		return ExitIncompleteSnapshot
	default:
		return ExitIncompleteSnapshot
	}
}

// ExitCodeWithTimeout maps an Outcome to its process exit status, returning
// ExitTimeout when timedOut is true and the outcome is still pending.
func (o Outcome) ExitCodeWithTimeout(timedOut bool) int {
	if timedOut && o == OutcomePending {
		return ExitTimeout
	}
	return o.ExitCode()
}

// SemanticState provides finer-grained state classification than Outcome,
// distinguishing human-gate wait reasons independently of exit-on-human-gate.
type SemanticState string

const (
	SemanticMerged              SemanticState = "merged"
	SemanticMergedDifferentHead SemanticState = "merged_different_head"
	SemanticClosed              SemanticState = "closed"
	SemanticStaleHead           SemanticState = "stale_head"
	SemanticIncompleteSnapshot  SemanticState = "incomplete_snapshot"
	SemanticConflict            SemanticState = "conflict"
	SemanticCIFailed            SemanticState = "ci_failed"
	SemanticChangesRequested    SemanticState = "changes_requested"
	SemanticPending             SemanticState = "pending"
	SemanticReviewPassed        SemanticState = "review_passed"
	SemanticDraft               SemanticState = "draft"
	SemanticQueuedForMerge      SemanticState = "queued_for_merge"
	SemanticNeedsUpdate         SemanticState = "needs_update"
	SemanticBlockedHumanGate    SemanticState = "blocked_human_gate"
	SemanticBlockedOther        SemanticState = "blocked_other"
	SemanticAwaitingMergeSignal SemanticState = "awaiting_merge_signal"
	SemanticReadyToMerge        SemanticState = "ready_to_merge"
)

// AuthoritativeCommitKind identifies which commit supplied the active check view.
type AuthoritativeCommitKind string

const (
	AuthoritativeCommitNone           AuthoritativeCommitKind = ""
	AuthoritativeCommitHead           AuthoritativeCommitKind = "head"
	AuthoritativeCommitPotentialMerge AuthoritativeCommitKind = "potential_merge"
)

// Actor represents a GitHub principal observed in GraphQL responses.
// A nil *Actor pointer indicates a deleted ("ghost") account.
type Actor struct {
	TypeName   string
	Login      string
	DatabaseID int64
}

// PRSnapshot is the transport-decoded, unmodified GitHub evidence for one PR.
type PRSnapshot struct {
	Complete            bool
	IncompletePermanent bool
	IncompleteReasons   []string

	Host             string
	RepoID           uint64
	Repo             string
	ViewerPermission string
	PRNumber         int

	State                string
	IsDraft              bool
	BaseRefName          string
	BaseRefOID           string
	HeadRefOID           string
	Mergeable            string
	MergeStateStatus     string
	ReviewDecision       string
	MergeCommitOID       string
	IsInMergeQueue       bool
	MergeQueueEntryState string
	AutoMergeEnabled     bool
	Author               *Actor

	HeadCommit           *CommitChecks
	PotentialMergeCommit *CommitChecks
	BaseRef              *BaseRef

	Reviews                  []Review
	LatestOpinionatedReviews []Review
	ReviewThreads            []ReviewThread
	Labels                   []string
	IssueComments            []IssueComment
	CommentDeletions         []CommentDeletion
	LabelEvents              []LabelEvent
	ReviewDismissals         []ReviewDismissal

	// Non-semantic metadata excluded from snapshot_fingerprint.
	UpdatedAtUnix      int64
	RateLimitCost      int
	RateLimitRemaining int
	ObservedAtUnix     int64
}

// BaseRef holds the base branch protection and ruleset inventory.
type BaseRef struct {
	BranchProtectionRule *BranchProtection
	Rules                []RepositoryRule
	RulesComplete        bool
}

// BranchProtection models classic GitHub branch protection status-check settings.
type BranchProtection struct {
	RequiresStatusChecks bool
	// RequiredStatusChecks is nil when GraphQL returned null, and non-nil
	// (possibly empty) when the list was present.
	RequiredStatusChecks        []BranchProtectionCheck
	RequiredStatusCheckContexts []string
}

// BranchProtectionCheck is one required status check entry on a classic rule.
type BranchProtectionCheck struct {
	Context       string
	AppSlug       string
	AppDatabaseID int64
}

// RepositoryRule models one rule node from baseRef.rules.
type RepositoryRule struct {
	Type                             string
	ParametersPresent                bool
	StrictRequiredStatusChecksPolicy bool
	RequiredStatusChecks             []RulesetStatusCheck
}

// RulesetStatusCheck is one required check entry inside a REQUIRED_STATUS_CHECKS rule.
type RulesetStatusCheck struct {
	Context       string
	IntegrationID int64
}

// CommitChecks holds check suites, check runs, and status contexts for one commit.
type CommitChecks struct {
	OID                        string
	CommittedAtUnix            int64
	CheckSuites                []CheckSuite
	StatusCheckRollupPresent   bool
	StatusCheckRollupState     string
	StatusCheckRollupMalformed bool
	CheckRuns                  []CheckRun
	StatusContexts             []StatusContext
}

// CheckSuite models one GitHub CheckSuite node.
type CheckSuite struct {
	ID            string
	Status        string
	Conclusion    string
	CreatedAtUnix int64
	UpdatedAtUnix int64
	AppSlug       string
	AppDatabaseID int64
	WorkflowRun   *WorkflowRun
}

// WorkflowRun models GitHub Actions workflow execution metadata on a CheckSuite.
type WorkflowRun struct {
	ID                 string
	RunNumber          int64
	RunAttempt         int64
	Event              string
	WorkflowDatabaseID int64
	WorkflowName       string
	ResourcePath       string
}

// CheckRun models one GitHub CheckRun node inside statusCheckRollup.
type CheckRun struct {
	ID              string
	Name            string
	Status          string
	Conclusion      string
	StartedAtUnix   int64
	CompletedAtUnix int64
	DetailsURL      string
	IsRequired      bool
	CheckSuiteID    string
	CheckSuite      *CheckSuite
}

// StatusContext models one legacy GitHub commit StatusContext node.
type StatusContext struct {
	ID            string
	Context       string
	State         string
	CreatedAtUnix int64
	UpdatedAtUnix int64
	TargetURL     string
	IsRequired    bool
}

// Review models one GitHub pull-request review. Body is retained only so tests
// can assert it never leaks into verdict output.
type Review struct {
	ID                string
	FullDatabaseID    uint64
	State             string
	SubmittedAtUnix   int64
	CommitOID         string
	Author            *Actor
	AuthorAssociation string
	Body              string
}

// ReviewDismissal models one ReviewDismissedEvent timeline item.
type ReviewDismissal struct {
	ID                    string
	CreatedAtUnix         int64
	PreviousReviewState   string
	ReviewID              string
	ReviewFullDatabaseID  uint64
	ReviewState           string
	ReviewSubmittedAtUnix int64
	ReviewCommitOID       string
	ReviewAuthor          *Actor
}

// ReviewThread models one pull-request review thread. Body is retained only so
// tests can assert it never leaks into verdict output.
type ReviewThread struct {
	ID                         string
	IsResolved                 bool
	IsOutdated                 bool
	Path                       string
	Line                       *int
	FirstCommentFullDatabaseID uint64
	LastCommentFullDatabaseID  uint64
	Author                     *Actor
	AuthorAssociation          string
	Body                       string
}

// IssueComment models one PR issue comment fetched in memory for comment_score
// matching. Body is never persisted or emitted in verdicts.
type IssueComment struct {
	ID               string
	FullDatabaseID   uint64
	CreatedAtUnix    int64
	LastEditedAtUnix *int64
	Author           *Actor
	Editor           *Actor
	Body             string
}

// CommentDeletion models one CommentDeletedEvent timeline item.
type CommentDeletion struct {
	ID                   string
	CreatedAtUnix        int64
	Actor                *Actor
	DeletedCommentAuthor *Actor
}

// LabelEvent models one LabeledEvent timeline item.
type LabelEvent struct {
	ID            string
	CreatedAtUnix int64
	LabelName     string
	Actor         *Actor
}

// CommentHighWater records the highest seen comment database ID per reviewer
// for a pinned PR head so silent deletions fail closed.
type CommentHighWater struct {
	ExpectedHead                string
	MaxSeenCommentCreatedAtUnix int64
	MaxSeenFullDatabaseID       uint64
}

// EvalInput bundles all immutable policy, target, and snapshot inputs for one
// Stage-A evaluation pass.
type EvalInput struct {
	Phase               Phase
	ExpectedBase        string
	ExpectedHead        string
	HeadSource          HeadSource
	PointInTime         bool
	ExitOnHumanGate     bool
	HeadFirstSeenAtUnix int64
	Policy              config.EffectivePolicy
	Snapshot            PRSnapshot
	CommentHighWater    map[string]CommentHighWater
}

// StageAResult holds the pure evidence classification produced by EvaluateStageA.
type StageAResult struct {
	Phase                     Phase
	ExpectedBase              string
	ExpectedHead              string
	PolicyDigest              string
	SnapshotFingerprint       string
	AuthoritativeChecksCommit AuthoritativeCommitKind

	Outcome            Outcome
	SemanticState      SemanticState
	CanonicalReasonKey string
	BlockedBy          []string

	IncompletePermanent     bool
	IncompleteReasons       []string
	HasPendingActiveChecks  bool
	RequiredInventorySource string
	AdvisorySignal          bool

	Checks            CheckSummary
	Reviewers         []ReviewerResult
	UnresolvedThreads ThreadSummary
}

// CheckSummary holds normalized check counts and failure/missing metadata.
type CheckSummary struct {
	Complete        bool
	Passed          int
	Failed          int
	Pending         int
	MissingRequired []string
	Failures        []CheckFailure
}

// CheckFailure describes one active-scope check failure without raw prose or full URLs.
type CheckFailure struct {
	Name               string
	Type               string
	Conclusion         string
	Required           bool
	AppDatabaseID      int64
	WorkflowDatabaseID int64
	DetailsURL         string
	CommitScope        string
}

// ReviewerStatus identifies the normalized evaluation state of a configured reviewer.
type ReviewerStatus string

const (
	ReviewerStatusPassed                 ReviewerStatus = "passed"
	ReviewerStatusPending                ReviewerStatus = "pending"
	ReviewerStatusChangesRequested       ReviewerStatus = "changes_requested"
	ReviewerStatusBelowThreshold         ReviewerStatus = "below_threshold"
	ReviewerStatusFailed                 ReviewerStatus = "failed"
	ReviewerStatusDeletedComment         ReviewerStatus = "deleted_comment"
	ReviewerStatusTamperedComment        ReviewerStatus = "tampered_comment"
	ReviewerStatusMalformedScore         ReviewerStatus = "malformed_score"
	ReviewerStatusConflictingScoreBlocks ReviewerStatus = "conflicting_score_blocks"
	ReviewerStatusEditedWithoutScore     ReviewerStatus = "edited_without_score"
	ReviewerStatusRevoked                ReviewerStatus = "revoked"
	ReviewerStatusAdvisoryRejected       ReviewerStatus = "advisory_rejected"
)

// ReviewerResult captures the body-free evaluation result for one configured reviewer.
type ReviewerResult struct {
	Name               string
	ActorType          string
	DatabaseID         int64
	AppDatabaseID      int64
	WorkflowDatabaseID int64
	Login              string
	Status             ReviewerStatus
	BoundBy            string
	Score              *float64
	MinScore           *float64
	Reason             string
}

// ThreadSummary aggregates unresolved review thread counts and blocking items.
type ThreadSummary struct {
	Total    int
	Outdated int
	Items    []ThreadItem
}

// ThreadItem carries body-free metadata for one blocking unresolved review thread.
type ThreadItem struct {
	ThreadID          string
	Path              string
	Line              *int
	Author            string
	AuthorType        string
	AuthorDatabaseID  int64
	AuthorAssociation string
}

// StageBState tracks cross-poll settlement and continuity state for one watch.
type StageBState struct {
	Settled               bool   `json:"settled"`
	AllGreenSinceUnix     *int64 `json:"all_green_since,omitempty"`
	GreenObservationCount int    `json:"green_observation_count"`
	ExpectedHead          string `json:"expected_head"`
	PolicyDigest          string `json:"policy_digest"`
	SnapshotFingerprint   string `json:"snapshot_fingerprint"`
	LastWallUnix          int64  `json:"last_wall_unix"`
}

// StageBOptions configures Stage-B failure withholding and green settlement windows.
type StageBOptions struct {
	GraceAfterPushSeconds  int64
	SettleWindowSeconds    int64
	PollMaxIntervalSeconds int64
	FailFast               bool
}

// StageBResult wraps StageAResult after applying Stage-B withholding and settlement.
type StageBResult struct {
	Outcome            Outcome
	SemanticState      SemanticState
	CanonicalReasonKey string
	BlockedBy          []string
	GraceSettled       bool
	Withheld           bool
	Settling           bool
	StageA             StageAResult
}

// Verdict is the body-free doorman.verdict.v1 JSON document emitted on stdout.
type Verdict struct {
	Schema                               string            `json:"schema"`
	Phase                                Phase             `json:"phase"`
	MergeReadinessUncheckedInReviewPhase bool              `json:"merge_readiness_unchecked_in_review_phase"`
	GradingExternal                      bool              `json:"grading_external"`
	PointInTime                          bool              `json:"point_in_time"`
	GraceSettled                         bool              `json:"grace_settled"`
	HeadSource                           HeadSource        `json:"head_source"`
	Host                                 string            `json:"host"`
	RepoID                               uint64            `json:"repo_id"`
	Repo                                 string            `json:"repo"`
	PR                                   int               `json:"pr"`
	URL                                  string            `json:"url"`
	ExpectedBase                         string            `json:"expected_base"`
	BaseRef                              string            `json:"base_ref"`
	BaseOID                              string            `json:"base_oid"`
	ExpectedHead                         string            `json:"expected_head"`
	ObservedHead                         string            `json:"observed_head"`
	MergeCommitOID                       *string           `json:"merge_commit_oid"`
	PotentialMergeOID                    *string           `json:"potential_merge_oid"`
	AuthoritativeChecksCommit            string            `json:"authoritative_checks_commit"`
	PolicyDigest                         string            `json:"policy_digest"`
	ActiveOverrides                      []string          `json:"active_overrides"`
	Outcome                              Outcome           `json:"outcome"`
	SemanticState                        SemanticState     `json:"semantic_state"`
	CanonicalReasonKey                   string            `json:"canonical_reason_key"`
	BlockedBy                            []string          `json:"blocked_by"`
	MergeState                           string            `json:"merge_state"`
	Mergeable                            string            `json:"mergeable"`
	ReviewDecision                       *string           `json:"review_decision"`
	IsDraft                              bool              `json:"is_draft"`
	IsInMergeQueue                       bool              `json:"is_in_merge_queue"`
	AutoMergeEnabled                     bool              `json:"auto_merge_enabled"`
	RequiredInventorySource              string            `json:"required_inventory_source"`
	Checks                               VerdictChecks     `json:"checks"`
	Reviewers                            []VerdictReviewer `json:"reviewers"`
	UnresolvedThreads                    VerdictThreads    `json:"unresolved_threads"`
	AdvisorySignal                       bool              `json:"advisory_signal"`
	ObservedAt                           string            `json:"observed_at"`
	WaitedSeconds                        int64             `json:"waited_seconds"`
}

// VerdictChecks is the body-free checks section of doorman.verdict.v1.
type VerdictChecks struct {
	Complete        bool                  `json:"complete"`
	Passed          int                   `json:"passed"`
	Failed          int                   `json:"failed"`
	Pending         int                   `json:"pending"`
	MissingRequired []string              `json:"missing_required"`
	Failures        []VerdictCheckFailure `json:"failures"`
}

// VerdictCheckFailure is one body-free check failure entry in doorman.verdict.v1.
type VerdictCheckFailure struct {
	Name               string `json:"name"`
	Type               string `json:"type"`
	Conclusion         string `json:"conclusion"`
	Required           bool   `json:"required"`
	AppDatabaseID      int64  `json:"app_database_id,omitempty"`
	WorkflowDatabaseID int64  `json:"workflow_database_id,omitempty"`
	DetailsHost        string `json:"details_host,omitempty"`
	CommitScope        string `json:"commit_scope,omitempty"`
}

// VerdictReviewer is one body-free reviewer entry in doorman.verdict.v1.
type VerdictReviewer struct {
	Name               string   `json:"name"`
	ActorType          string   `json:"actor_type,omitempty"`
	DatabaseID         int64    `json:"database_id,omitempty"`
	AppDatabaseID      int64    `json:"app_database_id,omitempty"`
	WorkflowDatabaseID int64    `json:"workflow_database_id,omitempty"`
	Login              string   `json:"login,omitempty"`
	Status             string   `json:"status"`
	BoundBy            string   `json:"bound_by"`
	Score              *float64 `json:"score,omitempty"`
	MinScore           *float64 `json:"min_score,omitempty"`
}

// VerdictThreads is the body-free unresolved review threads section of doorman.verdict.v1.
type VerdictThreads struct {
	Total    int                 `json:"total"`
	Outdated int                 `json:"outdated"`
	Items    []VerdictThreadItem `json:"items"`
}

// VerdictThreadItem is one body-free unresolved thread entry in doorman.verdict.v1.
type VerdictThreadItem struct {
	ThreadID          string `json:"thread_id"`
	Path              string `json:"path"`
	Line              *int   `json:"line"`
	Author            string `json:"author"`
	AuthorType        string `json:"author_type"`
	AuthorDatabaseID  int64  `json:"author_database_id"`
	AuthorAssociation string `json:"author_association"`
}

// MarshalVerdict encodes a Verdict as compact UTF-8 JSON without HTML escaping.
func MarshalVerdict(v Verdict) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// MarshalVerdictIndent encodes a Verdict as pretty-printed 2-space UTF-8 JSON
// without HTML escaping.
func MarshalVerdictIndent(v Verdict) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
