package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/gitcache"
)

const (
	mergeInfoAcceptHeader = "Accept: application/vnd.github.merge-info-preview+json"
	restJSONAcceptHeader  = "Accept: application/vnd.github+json"
	compareJQFilter       = "{merge_base_sha: .merge_base_commit.sha, message: .message, documentation_url: .documentation_url}"
	maxAnchorShiftPasses  = 3
	maxMultiPageAttempts  = 3
	defaultCommentPage    = 50
)

var defaultPageSizeSteps = []int{100, 25, 10}

var errAnchorShift = errors.New("snapshot anchor shifted mid-pagination")

// RateLimitedError carries the persisted UTC cooldown timestamp from GitHub.
type RateLimitedError struct {
	NextAllowedAtUnix int64
	Reason            string
}

// Error implements the error interface.
func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("%s (%s; next_allowed_at_unix=%d)", budget.ErrRateLimited, e.Reason, e.NextAllowedAtUnix)
}

// Unwrap allows errors.Is(err, budget.ErrRateLimited).
func (e *RateLimitedError) Unwrap() error { return budget.ErrRateLimited }

// IncompleteError classifies a transport or pagination failure as permanent or transient.
type IncompleteError struct {
	Permanent bool
	Reason    string
	Err       error
}

// Error implements the error interface.
func (e *IncompleteError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Reason, e.Err)
	}
	return e.Reason
}

// Unwrap links to ErrPermanentIncomplete or ErrTransient.
func (e *IncompleteError) Unwrap() error {
	if e.Permanent {
		return ErrPermanentIncomplete
	}
	return ErrTransient
}

// RepoIdentity holds immutable repository metadata returned by ResolveRepoIdentity.
type RepoIdentity struct {
	RepoID        uint64
	NameWithOwner string
	IsArchived    bool
}

// TipBootstrapResult holds point-in-time head and base metadata returned by TipBootstrap.
type TipBootstrapResult struct {
	RepoID         uint64
	NameWithOwner  string
	IsArchived     bool
	State          string
	BaseRefName    string
	BaseRefOID     string
	HeadRefOID     string
	MergeCommitOID string
}

// ViewerProbeResult holds authenticated viewer login and current rate-limit info.
type ViewerProbeResult struct {
	Login              string
	RateLimitRemaining int
	RateLimitResetUnix int64
}

// FetchRequest supplies all target and policy parameters for a PR snapshot fetch.
type FetchRequest struct {
	Host                string
	Owner               string
	Repo                string
	PR                  int
	ExpectedRepoID      uint64
	ExpectedBase        string
	ExpectedHead        string
	Phase               eval.Phase
	HeadSource          eval.HeadSource
	PointInTime         bool
	ExitOnHumanGate     bool
	HeadFirstSeenAtUnix int64
	UserConfig          config.UserConfig
	UserConfigSHA256    string
	CommentHighWater    map[string]eval.CommentHighWater
	ColdCache           bool
}

// FetchResult holds the fetched PR snapshot and freshly merged effective policy.
type FetchResult struct {
	Snapshot             eval.PRSnapshot
	Policy               config.EffectivePolicy
	MultiPage            bool
	ConfirmPasses        int
	Step2Ran             bool
	IssueCommentsFetched bool
}

// DoctorProbeRequest configures a live repository/PR diagnostic probe for doctor.
type DoctorProbeRequest struct {
	Host             string
	Owner            string
	Repo             string
	PR               int
	ExpectedBase     string
	UserConfig       config.UserConfig
	UserConfigSHA256 string
}

// DoctorProbeResult summarizes live repository/PR diagnostic findings.
type DoctorProbeResult struct {
	Identity                     RepoIdentity
	PRProbed                     bool
	Step2Ran                     bool
	RepoConfigPresent            bool
	CommentScoreProbed           bool
	ViewerPermission             string
	BranchProtectionReadable     bool
	NeedsRulesetBaselineGuidance bool
	RequiredInventorySource      string
	IncompleteReasons            []string
}

// BatchFetchRequest pairs a caller-assigned key (such as a watch wire_id) with
// its full per-PR FetchRequest.
type BatchFetchRequest struct {
	Key     string
	Request FetchRequest
}

// BatchFetchResult holds the fetched snapshot or per-target error for one watch.
type BatchFetchResult struct {
	Result FetchResult
	Err    error
}

// SnapshotFetcher abstracts all read-only GitHub queries behind a single boundary.
type SnapshotFetcher interface {
	ProbeViewer(ctx context.Context, host string) (ViewerProbeResult, error)
	ResolveRepoIdentity(ctx context.Context, host, owner, repo string) (RepoIdentity, error)
	TipBootstrap(ctx context.Context, host, owner, repo string, pr int) (TipBootstrapResult, error)
	FetchPRSnapshot(ctx context.Context, req FetchRequest) (FetchResult, error)
	FetchBatchPRSnapshots(ctx context.Context, reqs []BatchFetchRequest) (map[string]BatchFetchResult, error)
	DoctorProbeRepo(ctx context.Context, req DoctorProbeRequest) (DoctorProbeResult, error)
}

// ClientOptions configures a GitHub transport Client.
type ClientOptions struct {
	Runner        ghexec.Runner
	Budget        *budget.Store
	Cache         *gitcache.Cache
	Now           func() time.Time
	PageSizeSteps []int
}

// Client implements SnapshotFetcher over a bounded gh CLI supervisor.
type Client struct {
	runner        ghexec.Runner
	budget        *budget.Store
	cache         *gitcache.Cache
	now           func() time.Time
	pageSizeSteps []int
}

// NewClient constructs a read-only GitHub transport Client.
func NewClient(opts ClientOptions) *Client {
	if opts.Cache == nil {
		opts.Cache = gitcache.New()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	steps := opts.PageSizeSteps
	if len(steps) == 0 {
		steps = defaultPageSizeSteps
	}
	return &Client{
		runner:        opts.Runner,
		budget:        opts.Budget,
		cache:         opts.Cache,
		now:           opts.Now,
		pageSizeSteps: append([]int(nil), steps...),
	}
}

// ProbeViewer verifies GraphQL authentication and returns viewer login and remaining points.
func (c *Client) ProbeViewer(ctx context.Context, host string) (ViewerProbeResult, error) {
	if host != config.DefaultHost {
		return ViewerProbeResult{}, fmt.Errorf("%w: unsupported host %q", config.ErrInvalidConfig, host)
	}
	data, _, err := c.execGraphQL(ctx, host, mustLoadQuery("viewer_probe.graphql"), nil, nil)
	if err != nil {
		return ViewerProbeResult{}, err
	}
	rawMap, err := decodeGraphQLObject(data)
	if err != nil {
		return ViewerProbeResult{}, &IncompleteError{Permanent: false, Reason: "malformed_viewer_response", Err: err}
	}
	rawViewer, exists := rawMap["viewer"]
	if !exists {
		return ViewerProbeResult{}, &IncompleteError{Permanent: false, Reason: "missing_viewer_field"}
	}
	if isJSONNull(rawViewer) {
		return ViewerProbeResult{}, fmt.Errorf("%w: viewer identity missing", budget.ErrAuthOrNotFound)
	}
	var viewer struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rawViewer), &viewer); err != nil {
		return ViewerProbeResult{}, &IncompleteError{Permanent: false, Reason: "malformed_viewer_response", Err: err}
	}
	if viewer.Login == "" {
		return ViewerProbeResult{}, fmt.Errorf("%w: viewer identity missing", budget.ErrAuthOrNotFound)
	}
	res := ViewerProbeResult{Login: viewer.Login}
	if rl := decodeOptionalRateLimit(rawMap); rl != nil {
		res.RateLimitRemaining = rl.Remaining
		if ts, ok := budget.ParseResetTimestamp(rl.ResetAt); ok {
			res.RateLimitResetUnix = ts
		}
	}
	return res, nil
}

// ResolveRepoIdentity queries immutable 64-bit Repository.fullDatabaseId and nameWithOwner.
func (c *Client) ResolveRepoIdentity(ctx context.Context, host, owner, repo string) (RepoIdentity, error) {
	if host != config.DefaultHost {
		return RepoIdentity{}, fmt.Errorf("%w: unsupported host %q", config.ErrInvalidConfig, host)
	}
	if _, _, err := ValidateRepoSlug(owner + "/" + repo); err != nil {
		return RepoIdentity{}, err
	}
	data, _, err := c.execGraphQL(ctx, host, mustLoadQuery("resolve_repo_identity.graphql"), map[string]string{
		"owner": owner,
		"name":  repo,
	}, nil)
	if err != nil {
		return RepoIdentity{}, err
	}
	rawMap, err := decodeGraphQLObject(data)
	if err != nil {
		return RepoIdentity{}, &IncompleteError{Permanent: false, Reason: "malformed_repo_identity", Err: err}
	}
	rawRepo, exists := rawMap["repository"]
	if !exists {
		return RepoIdentity{}, &IncompleteError{Permanent: false, Reason: "missing_repository_field"}
	}
	if isJSONNull(rawRepo) {
		return RepoIdentity{}, fmt.Errorf("%w: repository %s/%s not found", budget.ErrAuthOrNotFound, owner, repo)
	}
	var repoObj struct {
		FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
		NameWithOwner  string          `json:"nameWithOwner"`
		IsArchived     bool            `json:"isArchived"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rawRepo), &repoObj); err != nil {
		return RepoIdentity{}, &IncompleteError{Permanent: false, Reason: "malformed_repo_identity", Err: err}
	}
	repoID, err := parseBigIntUint64(repoObj.FullDatabaseID)
	if err != nil {
		return RepoIdentity{}, &IncompleteError{Permanent: true, Reason: "invalid_repo_full_database_id", Err: err}
	}
	if _, _, slugErr := ValidateRepoSlug(repoObj.NameWithOwner); slugErr != nil {
		return RepoIdentity{}, &IncompleteError{Permanent: true, Reason: "invalid_repo_name_with_owner", Err: slugErr}
	}
	return RepoIdentity{
		RepoID:        repoID,
		NameWithOwner: repoObj.NameWithOwner,
		IsArchived:    repoObj.IsArchived,
	}, nil
}

// TipBootstrap queries PR head/base metadata when --head is omitted on status.
func (c *Client) TipBootstrap(ctx context.Context, host, owner, repo string, pr int) (TipBootstrapResult, error) {
	if host != config.DefaultHost {
		return TipBootstrapResult{}, fmt.Errorf("%w: unsupported host %q", config.ErrInvalidConfig, host)
	}
	if _, _, err := ValidateRepoSlug(owner + "/" + repo); err != nil {
		return TipBootstrapResult{}, err
	}
	if pr <= 0 {
		return TipBootstrapResult{}, fmt.Errorf("%w: invalid PR number %d", config.ErrInvalidConfig, pr)
	}
	data, _, err := c.execGraphQL(ctx, host, mustLoadQuery("tip_bootstrap.graphql"), map[string]string{
		"owner": owner,
		"name":  repo,
	}, map[string]int{
		"pr": pr,
	})
	if err != nil {
		return TipBootstrapResult{}, err
	}
	rawMap, err := decodeGraphQLObject(data)
	if err != nil {
		return TipBootstrapResult{}, &IncompleteError{Permanent: false, Reason: "malformed_tip_bootstrap", Err: err}
	}
	rawRepo, exists := rawMap["repository"]
	if !exists {
		return TipBootstrapResult{}, &IncompleteError{Permanent: false, Reason: "missing_repository_field"}
	}
	if isJSONNull(rawRepo) {
		return TipBootstrapResult{}, fmt.Errorf("%w: pull request %s/%s#%d not found", budget.ErrAuthOrNotFound, owner, repo, pr)
	}
	var repoObj struct {
		FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
		NameWithOwner  string          `json:"nameWithOwner"`
		IsArchived     bool            `json:"isArchived"`
		PullRequest    json.RawMessage `json:"pullRequest"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rawRepo), &repoObj); err != nil {
		return TipBootstrapResult{}, &IncompleteError{Permanent: false, Reason: "malformed_tip_bootstrap", Err: err}
	}
	repoID, err := parseBigIntUint64(repoObj.FullDatabaseID)
	if err != nil {
		return TipBootstrapResult{}, &IncompleteError{Permanent: true, Reason: "invalid_repo_full_database_id", Err: err}
	}
	if _, _, slugErr := ValidateRepoSlug(repoObj.NameWithOwner); slugErr != nil {
		return TipBootstrapResult{}, &IncompleteError{Permanent: true, Reason: "invalid_repo_name_with_owner", Err: slugErr}
	}
	trimmedPR := bytes.TrimSpace(repoObj.PullRequest)
	if len(trimmedPR) == 0 {
		return TipBootstrapResult{}, &IncompleteError{Permanent: false, Reason: "missing_pull_request_field"}
	}
	if bytes.Equal(trimmedPR, []byte("null")) {
		return TipBootstrapResult{}, fmt.Errorf("%w: pull request %s/%s#%d not found", budget.ErrAuthOrNotFound, owner, repo, pr)
	}
	var prData struct {
		State       string `json:"state"`
		BaseRefName string `json:"baseRefName"`
		BaseRefOID  string `json:"baseRefOid"`
		HeadRefOID  string `json:"headRefOid"`
		MergeCommit *struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if err := json.Unmarshal(trimmedPR, &prData); err != nil {
		return TipBootstrapResult{}, &IncompleteError{Permanent: false, Reason: "malformed_tip_bootstrap", Err: err}
	}
	res := TipBootstrapResult{
		RepoID:        repoID,
		NameWithOwner: repoObj.NameWithOwner,
		IsArchived:    repoObj.IsArchived,
		State:         prData.State,
		BaseRefName:   prData.BaseRefName,
		BaseRefOID:    prData.BaseRefOID,
		HeadRefOID:    prData.HeadRefOID,
	}
	if prData.MergeCommit != nil {
		res.MergeCommitOID = prData.MergeCommit.OID
	}
	return res, nil
}

// FetchPRSnapshot executes identity/terminal preflight, immutable raw Git policy
// resolution with caching, exhaustive pagination with anchor re-verification,
// oversize page-size halving, and multi-page candidate green confirmation.
func (c *Client) FetchPRSnapshot(ctx context.Context, req FetchRequest) (FetchResult, error) {
	return c.fetchPRSnapshotFromStep(ctx, req, 0)
}

func (c *Client) fetchPRSnapshotFromStep(ctx context.Context, req FetchRequest, startPageSizeIdx int) (FetchResult, error) {
	if req.Host != config.DefaultHost {
		return FetchResult{}, fmt.Errorf("%w: unsupported host %q", config.ErrInvalidConfig, req.Host)
	}
	if _, _, err := ValidateRepoSlug(req.Owner + "/" + req.Repo); err != nil {
		return FetchResult{}, err
	}
	if req.PR <= 0 {
		return FetchResult{}, fmt.Errorf("%w: invalid PR number %d", config.ErrInvalidConfig, req.PR)
	}
	if !isLowerHex40(req.ExpectedHead) {
		return FetchResult{}, fmt.Errorf("%w: invalid expected head %q", config.ErrInvalidConfig, req.ExpectedHead)
	}

	pageSizeIdx := startPageSizeIdx
	if pageSizeIdx < 0 || pageSizeIdx >= len(c.pageSizeSteps) {
		pageSizeIdx = 0
	}
	anchorRestarts := 0
	confirmAttempts := 0
	var prevGreenFingerprint string

	for {
		pageSize := c.pageSizeSteps[pageSizeIdx]
		pass, err := c.fetchOnePass(ctx, req, pageSize)
		if err != nil {
			if errors.Is(err, ghexec.ErrResponseOversize) {
				if pageSizeIdx+1 < len(c.pageSizeSteps) {
					pageSizeIdx++
					continue
				}
				return FetchResult{}, &IncompleteError{Permanent: true, Reason: "gh_response_oversize", Err: err}
			}
			if errors.Is(err, errAnchorShift) {
				anchorRestarts++
				if anchorRestarts >= maxAnchorShiftPasses {
					return FetchResult{}, &IncompleteError{Permanent: false, Reason: "snapshot_anchor_churn"}
				}
				prevGreenFingerprint = ""
				confirmAttempts = 0
				continue
			}
			return FetchResult{}, err
		}

		if !pass.MultiPage {
			return FetchResult{
				Snapshot:             pass.Snapshot,
				Policy:               pass.Policy,
				MultiPage:            false,
				ConfirmPasses:        1,
				Step2Ran:             pass.Step2Ran,
				IssueCommentsFetched: pass.IssueCommentsFetched,
			}, nil
		}

		evalIn := eval.EvalInput{
			Phase:               req.Phase,
			ExpectedBase:        req.ExpectedBase,
			ExpectedHead:        req.ExpectedHead,
			HeadSource:          req.HeadSource,
			PointInTime:         req.PointInTime,
			ExitOnHumanGate:     req.ExitOnHumanGate,
			HeadFirstSeenAtUnix: req.HeadFirstSeenAtUnix,
			Policy:              pass.Policy,
			Snapshot:            pass.Snapshot,
			CommentHighWater:    req.CommentHighWater,
		}
		stageA := eval.EvaluateStageA(evalIn)
		if stageA.Outcome != eval.OutcomeReviewPassed && stageA.Outcome != eval.OutcomeReadyToMerge {
			return FetchResult{
				Snapshot:             pass.Snapshot,
				Policy:               pass.Policy,
				MultiPage:            true,
				ConfirmPasses:        confirmAttempts + 1,
				Step2Ran:             pass.Step2Ran,
				IssueCommentsFetched: pass.IssueCommentsFetched,
			}, nil
		}

		confirmAttempts++
		if prevGreenFingerprint != "" && stageA.SnapshotFingerprint == prevGreenFingerprint {
			return FetchResult{
				Snapshot:             pass.Snapshot,
				Policy:               pass.Policy,
				MultiPage:            true,
				ConfirmPasses:        confirmAttempts,
				Step2Ran:             pass.Step2Ran,
				IssueCommentsFetched: pass.IssueCommentsFetched,
			}, nil
		}
		if confirmAttempts >= maxMultiPageAttempts {
			return FetchResult{}, &IncompleteError{Permanent: false, Reason: "multipage_snapshot_churn"}
		}
		prevGreenFingerprint = stageA.SnapshotFingerprint
	}
}

type onePassResult struct {
	Snapshot             eval.PRSnapshot
	Policy               config.EffectivePolicy
	MultiPage            bool
	Step2Ran             bool
	IssueCommentsFetched bool
}

func (c *Client) fetchOnePass(ctx context.Context, req FetchRequest, pageSize int) (onePassResult, error) {
	data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("single_pr.graphql"), map[string]string{
		"owner":        req.Owner,
		"name":         req.Repo,
		"expectedHead": req.ExpectedHead,
	}, map[string]int{
		"pr":       req.PR,
		"pageSize": pageSize,
	})
	if err != nil {
		return onePassResult{}, err
	}

	parsed, err := parseSinglePRData(data, req.Host, req.PR, c.now().UTC().Unix())
	if err != nil {
		return onePassResult{}, err
	}
	snap := parsed.Snapshot

	// Identity verification precedes any Git object fetches.
	if req.ExpectedRepoID > 0 && snap.RepoID != req.ExpectedRepoID {
		return onePassResult{}, fmt.Errorf("%w: expected %d, got %d", ErrRepoIDMismatch, req.ExpectedRepoID, snap.RepoID)
	}

	// Terminal and stale-head states return immediately without Git blob or compare calls.
	if snap.State == "MERGED" || snap.State == "CLOSED" ||
		(snap.State == "OPEN" && snap.HeadRefOID != req.ExpectedHead) {
		baseOID := snap.BaseRefOID
		if !isLowerHex40(baseOID) {
			baseOID = strings.Repeat("0", 40)
		}
		policy, mergeErr := config.MergeEffective(req.UserConfig, req.UserConfigSHA256, req.Host, baseOID, nil)
		if mergeErr != nil {
			return onePassResult{}, fmt.Errorf("%w: %v", config.ErrInvalidConfig, mergeErr)
		}
		return onePassResult{
			Snapshot:  snap,
			Policy:    policy,
			MultiPage: false,
		}, nil
	}

	// Open matching-head PR: enforce expected_base and allowed_base_branches before Git fetches.
	userHost, ok := req.UserConfig.Hosts[req.Host]
	if !ok {
		return onePassResult{}, fmt.Errorf("%w: missing host policy for %q", config.ErrInvalidConfig, req.Host)
	}
	if snap.BaseRefName != req.ExpectedBase || !containsString(userHost.AllowedBaseBranches, snap.BaseRefName) {
		return onePassResult{}, fmt.Errorf("%w: base %q not authorized (expected %q)", ErrUnauthorizedBaseBranch, snap.BaseRefName, req.ExpectedBase)
	}
	if !isLowerHex40(snap.BaseRefOID) {
		return onePassResult{}, &IncompleteError{Permanent: true, Reason: "invalid_base_ref_oid"}
	}

	// Immutable raw Git evidence fetch, verification, and fresh policy merge.
	effectivePolicy, err := c.resolveEffectivePolicy(ctx, req, snap.RepoID, snap.BaseRefOID)
	if err != nil {
		return onePassResult{}, err
	}

	// Exhaustive forward pagination across all connections with anchor re-verification.
	maxPages := scaledMaxPages(pageSize)
	anchor := parsed.Anchor
	followUpPages := 0
	issueCommentsFetched := false

	if snap.BaseRef != nil && parsed.RulesPage.HasNextPage {
		n, incReason, pErr := c.paginateRules(ctx, req, anchor, pageSize, maxPages, parsed.RulesPage, snap.BaseRef, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		snap.BaseRef.RulesComplete = incReason == ""
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if snap.HeadCommit != nil && parsed.HeadSuitesPage.HasNextPage {
		n, incReason, pErr := c.paginateCheckSuites(ctx, req, anchor, snap.HeadCommit.OID, "head_check_suites", pageSize, maxPages, parsed.HeadSuitesPage, snap.HeadCommit, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if snap.HeadCommit != nil && parsed.HeadContextsPage.HasNextPage {
		n, incReason, pErr := c.paginateChecks(ctx, req, anchor, snap.HeadCommit.OID, "head_checks", pageSize, maxPages, parsed.HeadContextsPage, snap.HeadCommit, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if snap.PotentialMergeCommit != nil && parsed.PMCSuitesPage.HasNextPage {
		n, incReason, pErr := c.paginateCheckSuites(ctx, req, anchor, snap.PotentialMergeCommit.OID, "pmc_check_suites", pageSize, maxPages, parsed.PMCSuitesPage, snap.PotentialMergeCommit, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if snap.PotentialMergeCommit != nil && parsed.PMCContextsPage.HasNextPage {
		n, incReason, pErr := c.paginateChecks(ctx, req, anchor, snap.PotentialMergeCommit.OID, "pmc_checks", pageSize, maxPages, parsed.PMCContextsPage, snap.PotentialMergeCommit, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if parsed.ReviewsPage.HasNextPage {
		n, incReason, pErr := c.paginateReviews(ctx, req, anchor, pageSize, maxPages, parsed.ReviewsPage, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if parsed.LatestReviewsPage.HasNextPage {
		n, incReason, pErr := c.paginateLatestReviews(ctx, req, anchor, pageSize, maxPages, parsed.LatestReviewsPage, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if parsed.ThreadsPage.HasNextPage {
		n, incReason, pErr := c.paginateThreads(ctx, req, anchor, pageSize, maxPages, parsed.ThreadsPage, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if parsed.LabelsPage.HasNextPage {
		n, incReason, pErr := c.paginateLabels(ctx, req, anchor, pageSize, maxPages, parsed.LabelsPage, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if parsed.TimelinePage.HasNextPage {
		n, incReason, pErr := c.paginateTimeline(ctx, req, anchor, pageSize, maxPages, parsed.TimelinePage, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	if hasCommentScoreReviewer(effectivePolicy.HostPolicy) {
		commentPageSize := defaultCommentPage
		if pageSize < commentPageSize {
			commentPageSize = pageSize
		}
		commentMaxPages := scaledMaxPages(commentPageSize)
		n, incReason, pErr := c.fetchIssueComments(ctx, req, anchor, commentPageSize, commentMaxPages, &snap)
		if pErr != nil {
			return onePassResult{}, pErr
		}
		issueCommentsFetched = true
		// Count every IssueComments call as an additional query so candidate green
		// verdicts across SinglePR + IssueComments always undergo 2-pass confirmation.
		followUpPages += n
		if incReason != "" {
			markPermanentIncomplete(&snap, incReason)
		}
	}

	return onePassResult{
		Snapshot:             snap,
		Policy:               effectivePolicy,
		MultiPage:            followUpPages > 0,
		Step2Ran:             true,
		IssueCommentsFetched: issueCommentsFetched,
	}, nil
}

func (c *Client) resolveEffectivePolicy(
	ctx context.Context,
	req FetchRequest,
	repoID uint64,
	baseRefOID string,
) (config.EffectivePolicy, error) {
	baseEntry, err := c.getOrFetchTreeEntry(ctx, req, repoID, baseRefOID)
	if err != nil {
		return config.EffectivePolicy{}, err
	}
	headEntry, err := c.getOrFetchTreeEntry(ctx, req, repoID, req.ExpectedHead)
	if err != nil {
		return config.EffectivePolicy{}, err
	}

	var repoCfg *config.RepoConfig
	if baseEntry.Present {
		if err := gitcache.ValidatePolicyEntryMode(baseEntry.Mode); err != nil {
			return config.EffectivePolicy{}, fmt.Errorf("%w: %v", ErrUnsupportedPolicyMode, err)
		}
		rawBlob, err := c.getOrFetchVerifiedBlob(ctx, req, repoID, baseEntry.OID)
		if err != nil {
			return config.EffectivePolicy{}, err
		}
		parsedRepo, err := config.ParseRepoConfig(rawBlob)
		if err != nil {
			return config.EffectivePolicy{}, fmt.Errorf("%w: %v", ErrInvalidRepoConfig, err)
		}
		repoCfg = &parsedRepo
	}

	if headEntry != baseEntry {
		mergeBaseOID, err := c.getOrFetchMergeBase(ctx, req, repoID, baseRefOID, req.ExpectedHead)
		if err != nil {
			return config.EffectivePolicy{}, err
		}
		mergeBaseEntry, err := c.getOrFetchTreeEntry(ctx, req, repoID, mergeBaseOID)
		if err != nil {
			return config.EffectivePolicy{}, err
		}
		if gitcache.HeadModifiedConfig(baseEntry, headEntry, mergeBaseEntry) && !req.UserConfig.Policy.AllowHeadConfigDiff {
			return config.EffectivePolicy{}, ErrHeadModifiedConfig
		}
	}

	eff, err := config.MergeEffective(req.UserConfig, req.UserConfigSHA256, req.Host, baseRefOID, repoCfg)
	if err != nil {
		return config.EffectivePolicy{}, fmt.Errorf("%w: %v", ErrInvalidRepoConfig, err)
	}
	return eff, nil
}

func (c *Client) getOrFetchTreeEntry(
	ctx context.Context,
	req FetchRequest,
	repoID uint64,
	commitOID string,
) (gitcache.TreeEntryState, error) {
	key := gitcache.TreeKey{Host: req.Host, RepoID: repoID, CommitOID: commitOID}
	if !req.ColdCache {
		if cached, ok := c.cache.GetTree(key); ok {
			return cached, nil
		}
	}
	data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("commit_policy_entry.graphql"), map[string]string{
		"owner": req.Owner,
		"name":  req.Repo,
		"oid":   commitOID,
	}, nil)
	if err != nil {
		if errors.Is(err, ghexec.ErrResponseOversize) {
			return gitcache.TreeEntryState{}, &IncompleteError{Permanent: true, Reason: "git_evidence_oversize", Err: err}
		}
		return gitcache.TreeEntryState{}, err
	}
	entry, err := parseCommitPolicyEntryData(data)
	if err != nil {
		return gitcache.TreeEntryState{}, err
	}
	if err := c.cache.PutTree(key, entry); err != nil {
		return gitcache.TreeEntryState{}, &IncompleteError{Permanent: true, Reason: "git_tree_cache_error", Err: err}
	}
	return entry, nil
}

func (c *Client) getOrFetchVerifiedBlob(
	ctx context.Context,
	req FetchRequest,
	repoID uint64,
	blobOID string,
) ([]byte, error) {
	key := gitcache.BlobKey{Host: req.Host, RepoID: repoID, BlobOID: blobOID}
	if !req.ColdCache {
		if cached, ok := c.cache.GetBlob(key); ok {
			return cached, nil
		}
	}
	endpoint := fmt.Sprintf("repos/%s/%s/git/blobs/%s", req.Owner, req.Repo, blobOID)
	body, err := c.execREST(ctx, req.Host, []string{
		"api", "--include",
		"--hostname", req.Host,
		"-H", restJSONAcceptHeader,
		endpoint,
	}, false)
	if err != nil {
		if errors.Is(err, ghexec.ErrResponseOversize) {
			return nil, &IncompleteError{Permanent: true, Reason: "git_evidence_oversize", Err: err}
		}
		return nil, err
	}
	encoding, content, err := parseGitBlobREST(body)
	if err != nil {
		return nil, err
	}
	raw, err := gitcache.DecodeAndVerifyGitBlob(blobOID, encoding, content, gitcache.DefaultMaxBlobBytes)
	if err != nil {
		if errors.Is(err, gitcache.ErrPolicyBlobOIDMismatch) {
			return nil, fmt.Errorf("%w: %v", ErrPolicyBlobOIDMismatch, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidRepoConfig, err)
	}
	if err := c.cache.PutBlob(key, raw); err != nil {
		return nil, &IncompleteError{Permanent: true, Reason: "git_blob_cache_error", Err: err}
	}
	return raw, nil
}

func (c *Client) getOrFetchMergeBase(
	ctx context.Context,
	req FetchRequest,
	repoID uint64,
	baseRefOID, expectedHead string,
) (string, error) {
	key := gitcache.MergeBaseKey{
		Host:         req.Host,
		RepoID:       repoID,
		BaseRefOID:   baseRefOID,
		ExpectedHead: expectedHead,
	}
	if !req.ColdCache {
		if cached, ok := c.cache.GetMergeBase(key); ok {
			return cached, nil
		}
	}
	endpoint := fmt.Sprintf("repos/%s/%s/compare/%s...%s?per_page=1", req.Owner, req.Repo, baseRefOID, expectedHead)
	body, err := c.execREST(ctx, req.Host, []string{
		"api", "--include",
		"--hostname", req.Host,
		endpoint,
		"--jq", compareJQFilter,
	}, true)
	if err != nil {
		if errors.Is(err, ghexec.ErrResponseOversize) {
			return "", &IncompleteError{Permanent: true, Reason: "git_evidence_oversize", Err: err}
		}
		return "", err
	}
	mergeBaseSHA, _, err := parseCompareJQPayload(body)
	if err != nil {
		return "", &IncompleteError{Permanent: true, Reason: "malformed_compare_response", Err: err}
	}
	if !gitcache.IsValidOID(mergeBaseSHA) {
		return "", &IncompleteError{Permanent: true, Reason: "invalid_compare_merge_base"}
	}
	if err := c.cache.PutMergeBase(key, mergeBaseSHA); err != nil {
		return "", &IncompleteError{Permanent: true, Reason: "git_merge_base_cache_error", Err: err}
	}
	return mergeBaseSHA, nil
}

// DoctorProbeRepo probes repository identity and optionally runs a cold-cache
// PR snapshot + policy blob + comment_score diagnostic check.
func (c *Client) DoctorProbeRepo(ctx context.Context, req DoctorProbeRequest) (DoctorProbeResult, error) {
	ident, err := c.ResolveRepoIdentity(ctx, req.Host, req.Owner, req.Repo)
	if err != nil {
		return DoctorProbeResult{}, err
	}
	out := DoctorProbeResult{Identity: ident}
	if req.PR <= 0 {
		return out, nil
	}

	boot, err := c.TipBootstrap(ctx, req.Host, req.Owner, req.Repo, req.PR)
	if err != nil {
		return out, err
	}
	expectedBase := req.ExpectedBase
	if expectedBase == "" {
		expectedBase = boot.BaseRefName
	}

	fetchRes, err := c.FetchPRSnapshot(ctx, FetchRequest{
		Host:             req.Host,
		Owner:            req.Owner,
		Repo:             req.Repo,
		PR:               req.PR,
		ExpectedRepoID:   ident.RepoID,
		ExpectedBase:     expectedBase,
		ExpectedHead:     boot.HeadRefOID,
		Phase:            eval.PhaseReview,
		HeadSource:       eval.HeadSourceTipBootstrap,
		PointInTime:      true,
		UserConfig:       req.UserConfig,
		UserConfigSHA256: req.UserConfigSHA256,
		ColdCache:        true,
	})
	if err != nil {
		return out, err
	}

	out.PRProbed = true
	out.Step2Ran = fetchRes.Step2Ran
	out.RepoConfigPresent = fetchRes.Policy.RepoConfigPresent
	out.CommentScoreProbed = fetchRes.IssueCommentsFetched
	out.ViewerPermission = fetchRes.Snapshot.ViewerPermission
	if fetchRes.Snapshot.BaseRef != nil && fetchRes.Snapshot.BaseRef.BranchProtectionRule != nil {
		out.BranchProtectionReadable = true
	}

	stageA := eval.EvaluateStageA(eval.EvalInput{
		Phase:        eval.PhaseReview,
		ExpectedBase: expectedBase,
		ExpectedHead: boot.HeadRefOID,
		HeadSource:   eval.HeadSourceTipBootstrap,
		PointInTime:  true,
		Policy:       fetchRes.Policy,
		Snapshot:     fetchRes.Snapshot,
	})
	out.RequiredInventorySource = stageA.RequiredInventorySource
	out.IncompleteReasons = append([]string(nil), stageA.IncompleteReasons...)

	if !out.BranchProtectionReadable &&
		fetchRes.Snapshot.ViewerPermission != "ADMIN" &&
		containsString(stageA.IncompleteReasons, "branch_protection_unreadable") &&
		!fetchRes.Policy.HostPolicy.Checks.TrustConfiguredRequiredBaseline {
		out.NeedsRulesetBaselineGuidance = true
	}
	return out, nil
}

func (c *Client) paginateRules(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	baseRef *eval.BaseRef,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:rules", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_rules.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State       string `json:"state"`
					BaseRefName string `json:"baseRefName"`
					BaseRefOID  string `json:"baseRefOid"`
					HeadRefOID  string `json:"headRefOid"`
					BaseRef     *struct {
						Rules *struct {
							PageInfo gqlPageInfo    `json:"pageInfo"`
							Nodes    []*gqlRuleNode `json:"nodes"`
						} `json:"rules"`
					} `json:"baseRef"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_rules_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.BaseRef == nil || pr.BaseRef.Rules == nil {
			return pages, "follow_up_page_missing:rules", nil
		}
		rules, bad := decodeRuleNodes(pr.BaseRef.Rules.Nodes)
		baseRef.Rules = append(baseRef.Rules, rules...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.BaseRef.Rules.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateCheckSuites(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	commitOID string,
	connName string,
	pageSize, maxPages int,
	page gqlPageInfo,
	target *eval.CommitChecks,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:" + connName, nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_check_suites.graphql"), map[string]string{
			"owner":     req.Owner,
			"name":      req.Repo,
			"commitOid": commitOID,
			"after":     cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				TargetCommit   *struct {
					TypeName    string `json:"__typename"`
					OID         string `json:"oid"`
					CheckSuites *struct {
						PageInfo gqlPageInfo      `json:"pageInfo"`
						Nodes    []*gqlCheckSuite `json:"nodes"`
					} `json:"checkSuites"`
				} `json:"targetCommit"`
				PullRequest *struct {
					State       string `json:"state"`
					BaseRefName string `json:"baseRefName"`
					BaseRefOID  string `json:"baseRefOid"`
					HeadRefOID  string `json:"headRefOid"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_check_suites_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if root.Repository.TargetCommit == nil || root.Repository.TargetCommit.CheckSuites == nil {
			return pages, "follow_up_page_missing:" + connName, nil
		}
		for _, s := range root.Repository.TargetCommit.CheckSuites.Nodes {
			if s == nil {
				markPermanentIncomplete(snap, "null_node:"+connName)
				continue
			}
			target.CheckSuites = append(target.CheckSuites, s.toEval())
		}
		page = root.Repository.TargetCommit.CheckSuites.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateChecks(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	commitOID string,
	connName string,
	pageSize, maxPages int,
	page gqlPageInfo,
	target *eval.CommitChecks,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:" + connName, nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_checks.graphql"), map[string]string{
			"owner":     req.Owner,
			"name":      req.Repo,
			"commitOid": commitOID,
			"after":     cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				TargetCommit   *struct {
					TypeName          string `json:"__typename"`
					OID               string `json:"oid"`
					StatusCheckRollup *struct {
						State    string `json:"state"`
						Contexts *struct {
							PageInfo gqlPageInfo       `json:"pageInfo"`
							Nodes    []json.RawMessage `json:"nodes"`
						} `json:"contexts"`
					} `json:"statusCheckRollup"`
				} `json:"targetCommit"`
				PullRequest *struct {
					State       string `json:"state"`
					BaseRefName string `json:"baseRefName"`
					BaseRefOID  string `json:"baseRefOid"`
					HeadRefOID  string `json:"headRefOid"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_checks_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if root.Repository.TargetCommit == nil || root.Repository.TargetCommit.StatusCheckRollup == nil || root.Repository.TargetCommit.StatusCheckRollup.Contexts == nil {
			return pages, "follow_up_page_missing:" + connName, nil
		}
		runs, statuses, bad := decodeContextNodes(root.Repository.TargetCommit.StatusCheckRollup.Contexts.Nodes)
		target.CheckRuns = append(target.CheckRuns, runs...)
		target.StatusContexts = append(target.StatusContexts, statuses...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = root.Repository.TargetCommit.StatusCheckRollup.Contexts.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateReviews(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:reviews", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_reviews.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State       string `json:"state"`
					BaseRefName string `json:"baseRefName"`
					BaseRefOID  string `json:"baseRefOid"`
					HeadRefOID  string `json:"headRefOid"`
					Reviews     *struct {
						PageInfo gqlPageInfo      `json:"pageInfo"`
						Nodes    []*gqlReviewNode `json:"nodes"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_reviews_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.Reviews == nil {
			return pages, "follow_up_page_missing:reviews", nil
		}
		revs, bad := decodeReviewNodes(pr.Reviews.Nodes, "reviews")
		snap.Reviews = append(snap.Reviews, revs...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.Reviews.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateLatestReviews(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:latest_opinionated_reviews", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_latest_reviews.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State                    string `json:"state"`
					BaseRefName              string `json:"baseRefName"`
					BaseRefOID               string `json:"baseRefOid"`
					HeadRefOID               string `json:"headRefOid"`
					LatestOpinionatedReviews *struct {
						PageInfo gqlPageInfo      `json:"pageInfo"`
						Nodes    []*gqlReviewNode `json:"nodes"`
					} `json:"latestOpinionatedReviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_latest_reviews_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.LatestOpinionatedReviews == nil {
			return pages, "follow_up_page_missing:latest_opinionated_reviews", nil
		}
		revs, bad := decodeReviewNodes(pr.LatestOpinionatedReviews.Nodes, "latest_opinionated_reviews")
		snap.LatestOpinionatedReviews = append(snap.LatestOpinionatedReviews, revs...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.LatestOpinionatedReviews.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateThreads(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:review_threads", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_threads.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State         string `json:"state"`
					BaseRefName   string `json:"baseRefName"`
					BaseRefOID    string `json:"baseRefOid"`
					HeadRefOID    string `json:"headRefOid"`
					ReviewThreads *struct {
						PageInfo gqlPageInfo      `json:"pageInfo"`
						Nodes    []*gqlThreadNode `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_threads_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.ReviewThreads == nil {
			return pages, "follow_up_page_missing:review_threads", nil
		}
		threads, bad := decodeThreadNodes(pr.ReviewThreads.Nodes)
		snap.ReviewThreads = append(snap.ReviewThreads, threads...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.ReviewThreads.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateLabels(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:labels", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_labels.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State       string `json:"state"`
					BaseRefName string `json:"baseRefName"`
					BaseRefOID  string `json:"baseRefOid"`
					HeadRefOID  string `json:"headRefOid"`
					Labels      *struct {
						PageInfo gqlPageInfo     `json:"pageInfo"`
						Nodes    []*gqlLabelNode `json:"nodes"`
					} `json:"labels"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_labels_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.Labels == nil {
			return pages, "follow_up_page_missing:labels", nil
		}
		lbls, bad := decodeLabelNodes(pr.Labels.Nodes)
		snap.Labels = append(snap.Labels, lbls...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.Labels.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) paginateTimeline(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	page gqlPageInfo,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	for page.HasNextPage {
		cursor := page.cursor()
		if cursor == "" || pages+1 >= maxPages {
			return pages, "pagination_cap_exceeded:timeline_items", nil
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("paginate_timeline.graphql"), map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
			"after": cursor,
		}, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		var root struct {
			Repository *struct {
				FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
				PullRequest    *struct {
					State         string `json:"state"`
					BaseRefName   string `json:"baseRefName"`
					BaseRefOID    string `json:"baseRefOid"`
					HeadRefOID    string `json:"headRefOid"`
					TimelineItems *struct {
						PageInfo gqlPageInfo       `json:"pageInfo"`
						Nodes    []json.RawMessage `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return pages, "", &IncompleteError{Permanent: false, Reason: "malformed_timeline_page", Err: err}
		}
		if root.Repository == nil || root.Repository.PullRequest == nil {
			return pages, "", fmt.Errorf("%w: pull request disappeared during pagination", budget.ErrAuthOrNotFound)
		}
		pr := root.Repository.PullRequest
		gotAnchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		if pr.TimelineItems == nil {
			return pages, "follow_up_page_missing:timeline_items", nil
		}
		dels, lbls, disms, bad := decodeTimelineNodes(pr.TimelineItems.Nodes)
		snap.CommentDeletions = append(snap.CommentDeletions, dels...)
		snap.LabelEvents = append(snap.LabelEvents, lbls...)
		snap.ReviewDismissals = append(snap.ReviewDismissals, disms...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		page = pr.TimelineItems.PageInfo
		pages++
	}
	return pages, "", nil
}

func (c *Client) fetchIssueComments(
	ctx context.Context,
	req FetchRequest,
	anchor prAnchor,
	pageSize, maxPages int,
	snap *eval.PRSnapshot,
) (int, string, error) {
	pages := 0
	cursor := ""
	for {
		strVars := map[string]string{
			"owner": req.Owner,
			"name":  req.Repo,
		}
		if cursor != "" {
			strVars["after"] = cursor
		}
		data, _, err := c.execGraphQL(ctx, req.Host, mustLoadQuery("issue_comments.graphql"), strVars, map[string]int{
			"pr":       req.PR,
			"pageSize": pageSize,
		})
		if err != nil {
			return pages, "", err
		}
		gotAnchor, page, comments, bad, err := parseIssueCommentsPage(data)
		if err != nil {
			return pages, "", err
		}
		if !anchor.matches(gotAnchor) {
			return pages, "", errAnchorShift
		}
		snap.IssueComments = append(snap.IssueComments, comments...)
		for _, r := range bad {
			markPermanentIncomplete(snap, r)
		}
		pages++
		if !page.HasNextPage {
			return pages, "", nil
		}
		cursor = page.cursor()
		if cursor == "" || pages >= maxPages {
			return pages, "pagination_cap_exceeded:issue_comments", nil
		}
	}
}

func (c *Client) execGraphQL(
	ctx context.Context,
	host string,
	query string,
	strVars map[string]string,
	intVars map[string]int,
) (json.RawMessage, HTTPResponse, error) {
	args := make([]string, 0, 10+2*len(strVars)+2*len(intVars))
	args = append(args,
		"api", "graphql",
		"--hostname", host,
		"--include",
		"-H", mergeInfoAcceptHeader,
		"-f", "query="+query,
	)

	strKeys := make([]string, 0, len(strVars))
	for k := range strVars {
		strKeys = append(strKeys, k)
	}
	sort.Strings(strKeys)
	for _, k := range strKeys {
		args = append(args, "-f", k+"="+strVars[k])
	}

	intKeys := make([]string, 0, len(intVars))
	for k := range intVars {
		intKeys = append(intKeys, k)
	}
	sort.Strings(intKeys)
	for _, k := range intKeys {
		args = append(args, "-F", k+"="+strconv.Itoa(intVars[k]))
	}

	res, runErr := c.runner.Run(ctx, args)
	if runErr != nil {
		if err := classifyRunnerError(runErr, res); err != nil {
			return nil, HTTPResponse{}, err
		}
	}

	httpResp, err := ParseGHIncludeResponse(res.Stdout)
	if err != nil {
		return nil, HTTPResponse{}, &IncompleteError{Permanent: false, Reason: "malformed_http_response", Err: err}
	}

	nowUnix := c.now().UTC().Unix()
	var env graphQLEnvelope
	var gqlErrs []budget.GraphQLError
	var decodeErr error
	if len(bytesTrimSpace(httpResp.Body)) > 0 {
		env, gqlErrs, decodeErr = decodeGraphQLEnvelope(httpResp.Body)
	}

	sig := budget.ResponseSignal{
		StatusCode:    httpResp.StatusCode,
		Headers:       httpResp.Headers,
		GraphQLErrors: gqlErrs,
	}
	if httpResp.StatusCode >= 400 {
		if env.Message != "" {
			sig.RESTMessage = env.Message
		} else {
			sig.RESTMessage = extractRESTErrorMessage(httpResp.Body)
		}
	} else if decodeErr == nil {
		_, rem, resetUnix := extractRateLimitFromData(env.Data)
		sig.RateLimitRemaining = rem
		sig.RateLimitResetAtUnix = resetUnix
	}

	cls, recErr := c.classifyAndRecord(sig, nowUnix)
	if recErr != nil {
		return nil, httpResp, &IncompleteError{Permanent: false, Reason: "budget_store_error", Err: recErr}
	}

	switch cls.Kind {
	case budget.KindAuthOrNotFound:
		return nil, httpResp, fmt.Errorf("%w: %s", budget.ErrAuthOrNotFound, cls.Reason)
	case budget.KindRateLimited:
		return nil, httpResp, &RateLimitedError{NextAllowedAtUnix: cls.NextAllowedAtUnix, Reason: cls.Reason}
	case budget.KindTransient:
		return nil, httpResp, &IncompleteError{Permanent: false, Reason: cls.Reason}
	}

	if decodeErr != nil {
		return nil, httpResp, &IncompleteError{Permanent: false, Reason: "malformed_graphql_json", Err: decodeErr}
	}
	return env.Data, httpResp, nil
}

func (c *Client) execREST(ctx context.Context, host string, args []string, compareJQ bool) ([]byte, error) {
	res, runErr := c.runner.Run(ctx, args)
	if runErr != nil {
		if err := classifyRunnerError(runErr, res); err != nil {
			return nil, err
		}
	}

	httpResp, err := ParseGHIncludeResponse(res.Stdout)
	if err != nil {
		return nil, &IncompleteError{Permanent: false, Reason: "malformed_http_response", Err: err}
	}

	sig := budget.ResponseSignal{
		StatusCode: httpResp.StatusCode,
		Headers:    httpResp.Headers,
	}
	if httpResp.StatusCode >= 400 {
		if compareJQ {
			if _, msg, parseErr := parseCompareJQPayload(httpResp.Body); parseErr == nil && msg != "" {
				sig.RESTMessage = msg
			} else {
				sig.RESTMessage = extractRESTErrorMessage(httpResp.Body)
			}
		} else {
			sig.RESTMessage = extractRESTErrorMessage(httpResp.Body)
		}
	}

	cls, recErr := c.classifyAndRecord(sig, c.now().UTC().Unix())
	if recErr != nil {
		return nil, &IncompleteError{Permanent: false, Reason: "budget_store_error", Err: recErr}
	}

	switch cls.Kind {
	case budget.KindAuthOrNotFound:
		return nil, fmt.Errorf("%w: %s", budget.ErrAuthOrNotFound, cls.Reason)
	case budget.KindRateLimited:
		return nil, &RateLimitedError{NextAllowedAtUnix: cls.NextAllowedAtUnix, Reason: cls.Reason}
	case budget.KindTransient:
		return nil, &IncompleteError{Permanent: false, Reason: cls.Reason}
	}
	return httpResp.Body, nil
}

func (c *Client) classifyAndRecord(sig budget.ResponseSignal, nowUnix int64) (budget.Classification, error) {
	if c.budget != nil {
		return c.budget.RecordResponse(sig, nowUnix)
	}
	return budget.ClassifyResponse(sig, nowUnix), nil
}

// classifyRunnerError maps gh supervisor errors while letting HTTP error
// responses captured in stdout fall through to HTTP/budget classification.
func classifyRunnerError(runErr error, res ghexec.Result) error {
	if errors.Is(runErr, ghexec.ErrResponseOversize) {
		return ghexec.ErrResponseOversize
	}
	if errors.Is(runErr, ghexec.ErrInvalidEnv) ||
		errors.Is(runErr, ghexec.ErrGHNotFound) ||
		errors.Is(runErr, ghexec.ErrInsecureSupportDir) {
		return runErr
	}
	if errors.Is(runErr, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(runErr, ghexec.ErrTimedOut) || errors.Is(runErr, context.DeadlineExceeded) {
		return &IncompleteError{Permanent: false, Reason: "gh_timeout", Err: runErr}
	}
	if errors.Is(runErr, ghexec.ErrSlotsExhausted) {
		return &IncompleteError{Permanent: false, Reason: "gh_slots_exhausted", Err: runErr}
	}

	var exitErr *ghexec.ExitError
	if errors.As(runErr, &exitErr) {
		// gh api --include writes HTTP 4xx/5xx headers and body to stdout even on exit 1.
		if len(res.Stdout) > 0 && strings.HasPrefix(string(res.Stdout), "HTTP/") {
			return nil
		}
		stderrLower := strings.ToLower(string(res.Stderr))
		if strings.Contains(stderrLower, "not logged into") || strings.Contains(stderrLower, "authentication") {
			return fmt.Errorf("%w: gh authentication required", budget.ErrAuthOrNotFound)
		}
		return &IncompleteError{Permanent: false, Reason: "gh_exit_error", Err: runErr}
	}
	return &IncompleteError{Permanent: false, Reason: "gh_transport_error", Err: runErr}
}

func scaledMaxPages(pageSize int) int {
	if pageSize <= 0 {
		return 10
	}
	pages := (10 * 100) / pageSize
	if pages < 10 {
		return 10
	}
	return pages
}

func markPermanentIncomplete(snap *eval.PRSnapshot, reason string) {
	snap.Complete = false
	snap.IncompletePermanent = true
	if !containsString(snap.IncompleteReasons, reason) {
		snap.IncompleteReasons = append(snap.IncompleteReasons, reason)
	}
}

func hasCommentScoreReviewer(hp config.HostPolicy) bool {
	for _, r := range hp.Reviewers {
		if r.Mode == config.ReviewerModeCommentScore {
			return true
		}
	}
	return false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// Compile-time interface check.
var _ SnapshotFetcher = (*Client)(nil)
var _ = http.StatusOK
