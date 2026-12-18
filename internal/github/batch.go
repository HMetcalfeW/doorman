package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
)

// RunnerStats returns current gh supervisor slot and active child PID stats
// when backed by a ghexec.Supervisor, or zero Stats otherwise.
func (c *Client) RunnerStats() ghexec.Stats {
	if sr, ok := c.runner.(interface{ Stats() ghexec.Stats }); ok {
		return sr.Stats()
	}
	return ghexec.Stats{}
}

// FetchBatchPRSnapshots polls up to 10 pull requests per aliased BatchPR GraphQL
// query, halving batch size (10 -> 5 -> 2 -> 1) and stepping $pageSize down
// (100 -> 25 -> 10) on ErrResponseOversize, while falling back cleanly to
// FetchPRSnapshot for multi-page or comment_score follow-ups.
func (c *Client) FetchBatchPRSnapshots(ctx context.Context, reqs []BatchFetchRequest) (map[string]BatchFetchResult, error) {
	out := make(map[string]BatchFetchResult, len(reqs))
	if len(reqs) == 0 {
		return out, nil
	}

	seen := make(map[string]struct{}, len(reqs))
	valid := make([]BatchFetchRequest, 0, len(reqs))
	for _, item := range reqs {
		if item.Key == "" {
			return nil, fmt.Errorf("%w: empty batch request key", config.ErrInvalidConfig)
		}
		if _, dup := seen[item.Key]; dup {
			return nil, fmt.Errorf("%w: duplicate batch request key %q", config.ErrInvalidConfig, item.Key)
		}
		seen[item.Key] = struct{}{}

		if err := validateBatchFetchTarget(item.Request); err != nil {
			out[item.Key] = BatchFetchResult{Err: err}
			continue
		}
		valid = append(valid, item)
	}

	for start := 0; start < len(valid); start += MaxBatchTargets {
		end := start + MaxBatchTargets
		if end > len(valid) {
			end = len(valid)
		}
		if err := c.fetchBatchChunk(ctx, valid[start:end], 0, out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func validateBatchFetchTarget(req FetchRequest) error {
	if req.Host != config.DefaultHost {
		return fmt.Errorf("%w: unsupported host %q", config.ErrInvalidConfig, req.Host)
	}
	if _, _, err := ValidateRepoSlug(req.Owner + "/" + req.Repo); err != nil {
		return err
	}
	if req.PR <= 0 {
		return fmt.Errorf("%w: invalid PR number %d", config.ErrInvalidConfig, req.PR)
	}
	if !isLowerHex40(req.ExpectedHead) {
		return fmt.Errorf("%w: invalid expected head %q", config.ErrInvalidConfig, req.ExpectedHead)
	}
	return nil
}

func (c *Client) fetchBatchChunk(
	ctx context.Context,
	chunk []BatchFetchRequest,
	pageSizeIdx int,
	out map[string]BatchFetchResult,
) error {
	if len(chunk) == 0 {
		return nil
	}
	pageSize := c.pageSizeSteps[pageSizeIdx]
	targets := make([]BatchTarget, len(chunk))
	for i, item := range chunk {
		targets[i] = BatchTarget{
			Owner:        item.Request.Owner,
			Name:         item.Request.Repo,
			PR:           item.Request.PR,
			ExpectedHead: item.Request.ExpectedHead,
		}
	}

	query, strVars, intVars, err := BuildBatchPRQuery(targets, pageSize)
	if err != nil {
		return err
	}

	data, aliasErrs, err := c.execBatchGraphQL(ctx, config.DefaultHost, query, strVars, intVars, len(chunk))
	if err != nil {
		if errors.Is(err, ghexec.ErrResponseOversize) {
			if len(chunk) > 1 {
				mid := len(chunk) / 2
				if leftErr := c.fetchBatchChunk(ctx, chunk[:mid], pageSizeIdx, out); leftErr != nil {
					return leftErr
				}
				return c.fetchBatchChunk(ctx, chunk[mid:], pageSizeIdx, out)
			}
			if pageSizeIdx+1 < len(c.pageSizeSteps) {
				return c.fetchBatchChunk(ctx, chunk, pageSizeIdx+1, out)
			}
			out[chunk[0].Key] = BatchFetchResult{
				Err: &IncompleteError{Permanent: true, Reason: "gh_response_oversize", Err: err},
			}
			return nil
		}
		return err
	}

	rateLimit, rawMap, err := parseBatchPRRawData(data)
	if err != nil {
		return &IncompleteError{Permanent: false, Reason: "malformed_batch_pr_data", Err: err}
	}

	nowUnix := c.now().UTC().Unix()
	for i, item := range chunk {
		if slotErr, hasErr := aliasErrs[i]; hasErr {
			out[item.Key] = BatchFetchResult{Err: slotErr}
			continue
		}
		rawSlot, exists := rawMap["p"+strconv.Itoa(i)]
		if !exists {
			out[item.Key] = BatchFetchResult{
				Err: &IncompleteError{Permanent: false, Reason: "missing_batch_pr_slot"},
			}
			continue
		}
		parsed, parseErr := parseBatchPRSlot(rawSlot, rateLimit, item.Request.Host, item.Request.PR, nowUnix)
		if parseErr != nil {
			out[item.Key] = BatchFetchResult{Err: parseErr}
			continue
		}
		res, perErr, batchErr := c.finalizeBatchSlot(ctx, item.Request, parsed, pageSizeIdx)
		if batchErr != nil {
			return batchErr
		}
		out[item.Key] = BatchFetchResult{Result: res, Err: perErr}
	}
	return nil
}

func (c *Client) finalizeBatchSlot(
	ctx context.Context,
	req FetchRequest,
	parsed singlePRParsed,
	pageSizeIdx int,
) (FetchResult, error, error) {
	snap := parsed.Snapshot

	if req.ExpectedRepoID > 0 && snap.RepoID != req.ExpectedRepoID {
		return FetchResult{}, fmt.Errorf("%w: expected %d, got %d", ErrRepoIDMismatch, req.ExpectedRepoID, snap.RepoID), nil
	}

	if snap.State == "MERGED" || snap.State == "CLOSED" ||
		(snap.State == "OPEN" && snap.HeadRefOID != req.ExpectedHead) {
		baseOID := snap.BaseRefOID
		if !isLowerHex40(baseOID) {
			baseOID = strings.Repeat("0", 40)
		}
		policy, mergeErr := config.MergeEffective(req.UserConfig, req.UserConfigSHA256, req.Host, baseOID, nil)
		if mergeErr != nil {
			return FetchResult{}, fmt.Errorf("%w: %v", config.ErrInvalidConfig, mergeErr), nil
		}
		return FetchResult{
			Snapshot:      snap,
			Policy:        policy,
			MultiPage:     false,
			ConfirmPasses: 1,
			Step2Ran:      false,
		}, nil, nil
	}

	userHost, ok := req.UserConfig.Hosts[req.Host]
	if !ok {
		return FetchResult{}, fmt.Errorf("%w: missing host policy for %q", config.ErrInvalidConfig, req.Host), nil
	}
	if snap.BaseRefName != req.ExpectedBase || !containsString(userHost.AllowedBaseBranches, snap.BaseRefName) {
		return FetchResult{}, fmt.Errorf("%w: base %q not authorized (expected %q)", ErrUnauthorizedBaseBranch, snap.BaseRefName, req.ExpectedBase), nil
	}
	if !isLowerHex40(snap.BaseRefOID) {
		return FetchResult{}, &IncompleteError{Permanent: true, Reason: "invalid_base_ref_oid"}, nil
	}

	if hasAnyFollowUpPage(parsed) {
		res, err := c.fetchPRSnapshotFromStep(ctx, req, pageSizeIdx)
		if err != nil {
			if isBatchFatalError(err) {
				return FetchResult{}, nil, err
			}
			return FetchResult{}, err, nil
		}
		return res, nil, nil
	}

	effectivePolicy, err := c.resolveEffectivePolicy(ctx, req, snap.RepoID, snap.BaseRefOID)
	if err != nil {
		if isBatchFatalError(err) {
			return FetchResult{}, nil, err
		}
		return FetchResult{}, err, nil
	}

	if hasCommentScoreReviewer(effectivePolicy.HostPolicy) {
		res, err := c.fetchPRSnapshotFromStep(ctx, req, pageSizeIdx)
		if err != nil {
			if isBatchFatalError(err) {
				return FetchResult{}, nil, err
			}
			return FetchResult{}, err, nil
		}
		return res, nil, nil
	}

	return FetchResult{
		Snapshot:      snap,
		Policy:        effectivePolicy,
		MultiPage:     false,
		ConfirmPasses: 1,
		Step2Ran:      true,
	}, nil, nil
}

func (c *Client) execBatchGraphQL(
	ctx context.Context,
	host string,
	query string,
	strVars map[string]string,
	intVars map[string]int,
	slotCount int,
) (json.RawMessage, map[int]error, error) {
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
			return nil, nil, err
		}
	}

	httpResp, err := ParseGHIncludeResponse(res.Stdout)
	if err != nil {
		return nil, nil, &IncompleteError{Permanent: false, Reason: "malformed_http_response", Err: err}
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

	// On HTTP 200 with GraphQL errors, detect any rate-limit error first (even
	// when mixed with NOT_FOUND/FORBIDDEN on another alias) so cooldown is always
	// persisted. Otherwise isolate alias-scoped errors to their affected slot.
	if httpResp.StatusCode >= http.StatusOK && httpResp.StatusCode < 300 && decodeErr == nil && len(gqlErrs) > 0 {
		if rlErrs := extractRateLimitGraphQLErrors(gqlErrs, nowUnix); len(rlErrs) > 0 {
			rlSig := sig
			rlSig.GraphQLErrors = rlErrs
			cls, recErr := c.classifyAndRecord(rlSig, nowUnix)
			if recErr != nil {
				return nil, nil, &IncompleteError{Permanent: false, Reason: "budget_store_error", Err: recErr}
			}
			return nil, nil, &RateLimitedError{NextAllowedAtUnix: cls.NextAllowedAtUnix, Reason: cls.Reason}
		}
		if perSlot, allScoped := partitionBatchAliasErrors(gqlErrs, slotCount, nowUnix); allScoped {
			cleanSig := sig
			cleanSig.GraphQLErrors = nil
			if _, recErr := c.classifyAndRecord(cleanSig, nowUnix); recErr != nil {
				return nil, nil, &IncompleteError{Permanent: false, Reason: "budget_store_error", Err: recErr}
			}
			return env.Data, perSlot, nil
		}
		// Keep only unscoped errors when falling through to batch-level
		// classification so an alias-scoped NOT_FOUND/FORBIDDEN cannot poison
		// healthy sibling watches on an unrelated unscoped transient error.
		sig.GraphQLErrors = filterUnscopedGraphQLErrors(gqlErrs, slotCount)
	}

	cls, recErr := c.classifyAndRecord(sig, nowUnix)
	if recErr != nil {
		return nil, nil, &IncompleteError{Permanent: false, Reason: "budget_store_error", Err: recErr}
	}

	switch cls.Kind {
	case budget.KindAuthOrNotFound:
		return nil, nil, fmt.Errorf("%w: %s", budget.ErrAuthOrNotFound, cls.Reason)
	case budget.KindRateLimited:
		return nil, nil, &RateLimitedError{NextAllowedAtUnix: cls.NextAllowedAtUnix, Reason: cls.Reason}
	case budget.KindTransient:
		return nil, nil, &IncompleteError{Permanent: false, Reason: cls.Reason}
	}

	if decodeErr != nil {
		return nil, nil, &IncompleteError{Permanent: false, Reason: "malformed_graphql_json", Err: decodeErr}
	}
	return env.Data, nil, nil
}

func filterUnscopedGraphQLErrors(errs []budget.GraphQLError, slotCount int) []budget.GraphQLError {
	out := make([]budget.GraphQLError, 0, len(errs))
	for _, e := range errs {
		if _, ok := parseBatchAliasPath(e.Path, slotCount); !ok {
			out = append(out, e)
		}
	}
	return out
}

func extractRateLimitGraphQLErrors(errs []budget.GraphQLError, nowUnix int64) []budget.GraphQLError {
	var rl []budget.GraphQLError
	for _, e := range errs {
		cls := budget.ClassifyResponse(budget.ResponseSignal{
			StatusCode:    http.StatusOK,
			GraphQLErrors: []budget.GraphQLError{e},
		}, nowUnix)
		if cls.Kind == budget.KindRateLimited {
			rl = append(rl, e)
		}
	}
	return rl
}

func partitionBatchAliasErrors(errs []budget.GraphQLError, slotCount int, nowUnix int64) (map[int]error, bool) {
	grouped := make(map[int][]budget.GraphQLError)
	for _, e := range errs {
		idx, ok := parseBatchAliasPath(e.Path, slotCount)
		if !ok {
			return nil, false
		}
		grouped[idx] = append(grouped[idx], e)
	}
	out := make(map[int]error, len(grouped))
	for idx, slotErrs := range grouped {
		cls := budget.ClassifyResponse(budget.ResponseSignal{
			StatusCode:    http.StatusOK,
			GraphQLErrors: slotErrs,
		}, nowUnix)
		switch cls.Kind {
		case budget.KindRateLimited:
			return nil, false
		case budget.KindAuthOrNotFound:
			out[idx] = fmt.Errorf("%w: %s", budget.ErrAuthOrNotFound, cls.Reason)
		default:
			out[idx] = &IncompleteError{Permanent: false, Reason: cls.Reason}
		}
	}
	return out, true
}

func parseBatchAliasPath(path []any, slotCount int) (int, bool) {
	if len(path) == 0 {
		return 0, false
	}
	head, ok := path[0].(string)
	if !ok || len(head) < 2 || head[0] != 'p' {
		return 0, false
	}
	idx, err := strconv.Atoi(head[1:])
	if err != nil || idx < 0 || idx >= slotCount {
		return 0, false
	}
	return idx, true
}

func hasAnyFollowUpPage(p singlePRParsed) bool {
	return p.RulesPage.HasNextPage ||
		p.HeadSuitesPage.HasNextPage ||
		p.HeadContextsPage.HasNextPage ||
		p.PMCSuitesPage.HasNextPage ||
		p.PMCContextsPage.HasNextPage ||
		p.ReviewsPage.HasNextPage ||
		p.LatestReviewsPage.HasNextPage ||
		p.ThreadsPage.HasNextPage ||
		p.LabelsPage.HasNextPage ||
		p.TimelinePage.HasNextPage
}

func isBatchFatalError(err error) bool {
	return errors.Is(err, budget.ErrRateLimited) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, ghexec.ErrInvalidEnv) ||
		errors.Is(err, ghexec.ErrGHNotFound) ||
		errors.Is(err, ghexec.ErrInsecureSupportDir)
}
