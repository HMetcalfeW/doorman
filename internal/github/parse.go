package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/gitcache"
)

// HTTPResponse represents a parsed gh api --include response.
type HTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// ParseGHIncludeResponse splits an HTTP response written by `gh api --include`
// into status code, canonical headers, and raw body bytes, handling multiple
// header sections such as 100 Continue or proxy tunnel headers.
func ParseGHIncludeResponse(raw []byte) (HTTPResponse, error) {
	rest := raw
	for {
		statusLine, headerBlock, body, ok := splitHeaderBlock(rest)
		if !ok {
			return HTTPResponse{}, fmt.Errorf("malformed HTTP include response: missing header separator")
		}
		code, reason, err := parseStatusLine(statusLine)
		if err != nil {
			return HTTPResponse{}, err
		}
		headers := parseHeaders(headerBlock)

		// Skip intermediate 1xx responses or HTTP proxy CONNECT tunnel headers.
		isTunnel := code == http.StatusOK && strings.Contains(strings.ToLower(reason), "connection established")
		if ((code >= 100 && code < 200) || isTunnel) && bytes.HasPrefix(body, []byte("HTTP/")) {
			rest = body
			continue
		}
		return HTTPResponse{
			StatusCode: code,
			Headers:    headers,
			Body:       body,
		}, nil
	}
}

func splitHeaderBlock(raw []byte) (statusLine string, headerLines []byte, body []byte, ok bool) {
	sepIdx := -1
	sepLen := 0
	if idx := bytes.Index(raw, []byte("\r\n\r\n")); idx >= 0 {
		sepIdx = idx
		sepLen = 4
	}
	if idx := bytes.Index(raw, []byte("\n\n")); idx >= 0 && (sepIdx < 0 || idx < sepIdx) {
		sepIdx = idx
		sepLen = 2
	}
	if sepIdx < 0 {
		return "", nil, nil, false
	}
	head := raw[:sepIdx]
	body = raw[sepIdx+sepLen:]

	lineEnd := bytes.IndexByte(head, '\n')
	if lineEnd < 0 {
		return strings.TrimRight(string(head), "\r"), nil, body, true
	}
	statusLine = strings.TrimRight(string(head[:lineEnd]), "\r")
	headerLines = head[lineEnd+1:]
	return statusLine, headerLines, body, true
}

func parseStatusLine(line string) (int, string, error) {
	if !strings.HasPrefix(line, "HTTP/") {
		return 0, "", fmt.Errorf("malformed HTTP status line %q", line)
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 2 {
		return 0, "", fmt.Errorf("malformed HTTP status line %q", line)
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil || code < 100 || code > 599 {
		return 0, "", fmt.Errorf("invalid HTTP status code in %q", line)
	}
	reason := ""
	if len(parts) == 3 {
		reason = parts[2]
	}
	return code, reason, nil
}

func parseHeaders(block []byte) http.Header {
	h := make(http.Header)
	if len(block) == 0 {
		return h
	}
	for _, rawLine := range bytes.Split(block, []byte("\n")) {
		line := strings.TrimRight(string(rawLine), "\r")
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		h.Add(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	return h
}

// parseBigIntUint64 strictly parses a GitHub GraphQL BigInt from a JSON decimal
// string (> 0). Numeric tokens, zero, negative values, and nulls are rejected.
func parseBigIntUint64(raw json.RawMessage) (uint64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 3 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return 0, fmt.Errorf("BigInt must be a non-empty JSON decimal string")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return 0, fmt.Errorf("decode BigInt string: %w", err)
	}
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, fmt.Errorf("BigInt string %q must be a positive decimal integer", s)
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("BigInt string %q contains non-digit character", s)
		}
	}
	val, err := strconv.ParseUint(s, 10, 64)
	if err != nil || val == 0 {
		return 0, fmt.Errorf("BigInt string %q out of uint64 range", s)
	}
	return val, nil
}

func parseOptionalBigIntUint64(raw json.RawMessage) (uint64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	v, err := parseBigIntUint64(trimmed)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

func parseRFC3339Unix(raw string) int64 {
	if raw == "" {
		return 0
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0
	}
	return ts.UTC().Unix()
}

func parseOptionalRFC3339Unix(raw *string) (*int64, error) {
	if raw == nil {
		return nil, nil
	}
	if *raw == "" {
		return nil, fmt.Errorf("empty RFC3339 timestamp")
	}
	ts, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, err
	}
	u := ts.UTC().Unix()
	return &u, nil
}

type graphQLEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Path    []any  `json:"path"`
	} `json:"errors"`
	Message string `json:"message"`
}

func decodeGraphQLEnvelope(body []byte) (graphQLEnvelope, []budget.GraphQLError, error) {
	var env graphQLEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(body), &env); err != nil {
		return graphQLEnvelope{}, nil, fmt.Errorf("decode GraphQL JSON: %w", err)
	}
	gqlErrs := make([]budget.GraphQLError, 0, len(env.Errors))
	for _, e := range env.Errors {
		gqlErrs = append(gqlErrs, budget.GraphQLError{
			Type:    e.Type,
			Message: e.Message,
			Path:    e.Path,
		})
	}
	return env, gqlErrs, nil
}

func extractRESTErrorMessage(body []byte) string {
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &obj); err != nil {
		return ""
	}
	return obj.Message
}

type gqlRateLimit struct {
	Cost      int    `json:"cost"`
	Remaining int    `json:"remaining"`
	ResetAt   string `json:"resetAt"`
}

func extractRateLimitFromData(data json.RawMessage) (cost int, remaining *int, resetUnix *int64) {
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, nil, nil
	}
	var root struct {
		RateLimit *gqlRateLimit `json:"rateLimit"`
	}
	if err := json.Unmarshal(data, &root); err != nil || root.RateLimit == nil {
		return 0, nil, nil
	}
	rem := root.RateLimit.Remaining
	remaining = &rem
	if ts, ok := budget.ParseResetTimestamp(root.RateLimit.ResetAt); ok {
		resetUnix = &ts
	}
	return root.RateLimit.Cost, remaining, resetUnix
}

type gqlPageInfo struct {
	HasNextPage bool    `json:"hasNextPage"`
	EndCursor   *string `json:"endCursor"`
}

func (p gqlPageInfo) cursor() string {
	if p.EndCursor == nil {
		return ""
	}
	return *p.EndCursor
}

type gqlActor struct {
	TypeName   string `json:"__typename"`
	Login      string `json:"login"`
	DatabaseID *int64 `json:"databaseId"`
}

func (a *gqlActor) toEval() *eval.Actor {
	if a == nil {
		return nil
	}
	var dbID int64
	if a.DatabaseID != nil {
		dbID = *a.DatabaseID
	}
	return &eval.Actor{
		TypeName:   a.TypeName,
		Login:      a.Login,
		DatabaseID: dbID,
	}
}

type gqlWorkflow struct {
	DatabaseID   *int64 `json:"databaseId"`
	Name         string `json:"name"`
	ResourcePath string `json:"resourcePath"`
}

type gqlWorkflowRun struct {
	ID         string       `json:"id"`
	RunNumber  int64        `json:"runNumber"`
	RunAttempt int64        `json:"runAttempt"`
	Event      string       `json:"event"`
	Workflow   *gqlWorkflow `json:"workflow"`
}

type gqlApp struct {
	Slug       string `json:"slug"`
	DatabaseID *int64 `json:"databaseId"`
}

type gqlCheckSuite struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	Conclusion  *string         `json:"conclusion"`
	CreatedAt   string          `json:"createdAt"`
	UpdatedAt   string          `json:"updatedAt"`
	App         *gqlApp         `json:"app"`
	WorkflowRun *gqlWorkflowRun `json:"workflowRun"`
}

func (s gqlCheckSuite) toEval() eval.CheckSuite {
	out := eval.CheckSuite{
		ID:            s.ID,
		Status:        s.Status,
		CreatedAtUnix: parseRFC3339Unix(s.CreatedAt),
		UpdatedAtUnix: parseRFC3339Unix(s.UpdatedAt),
	}
	if s.Conclusion != nil {
		out.Conclusion = *s.Conclusion
	}
	if s.App != nil {
		out.AppSlug = s.App.Slug
		if s.App.DatabaseID != nil {
			out.AppDatabaseID = *s.App.DatabaseID
		}
	}
	if s.WorkflowRun != nil {
		wr := &eval.WorkflowRun{
			ID:         s.WorkflowRun.ID,
			RunNumber:  s.WorkflowRun.RunNumber,
			RunAttempt: s.WorkflowRun.RunAttempt,
			Event:      s.WorkflowRun.Event,
		}
		if s.WorkflowRun.Workflow != nil {
			if s.WorkflowRun.Workflow.DatabaseID != nil {
				wr.WorkflowDatabaseID = *s.WorkflowRun.Workflow.DatabaseID
			}
			wr.WorkflowName = s.WorkflowRun.Workflow.Name
			wr.ResourcePath = s.WorkflowRun.Workflow.ResourcePath
		}
		out.WorkflowRun = wr
	}
	return out
}

type gqlContextNode struct {
	TypeName    string         `json:"__typename"`
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Status      string         `json:"status"`
	Conclusion  *string        `json:"conclusion"`
	StartedAt   string         `json:"startedAt"`
	CompletedAt string         `json:"completedAt"`
	DetailsURL  string         `json:"detailsUrl"`
	IsRequired  bool           `json:"isRequired"`
	CheckSuite  *gqlCheckSuite `json:"checkSuite"`
	Context     string         `json:"context"`
	State       string         `json:"state"`
	CreatedAt   string         `json:"createdAt"`
	UpdatedAt   string         `json:"updatedAt"`
	TargetURL   string         `json:"targetUrl"`
}

func decodeContextNodes(rawNodes []json.RawMessage) ([]eval.CheckRun, []eval.StatusContext, []string) {
	var runs []eval.CheckRun
	var statuses []eval.StatusContext
	var badReasons []string
	for _, raw := range rawNodes {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			badReasons = append(badReasons, "unknown_status_check_context_node")
			continue
		}
		var n gqlContextNode
		if err := json.Unmarshal(trimmed, &n); err != nil {
			badReasons = append(badReasons, "unknown_status_check_context_node")
			continue
		}
		switch n.TypeName {
		case "CheckRun":
			cr := eval.CheckRun{
				ID:              n.ID,
				Name:            n.Name,
				Status:          n.Status,
				StartedAtUnix:   parseRFC3339Unix(n.StartedAt),
				CompletedAtUnix: parseRFC3339Unix(n.CompletedAt),
				DetailsURL:      n.DetailsURL,
				IsRequired:      n.IsRequired,
			}
			if n.Conclusion != nil {
				cr.Conclusion = *n.Conclusion
			}
			if n.CheckSuite != nil {
				cs := n.CheckSuite.toEval()
				cr.CheckSuiteID = cs.ID
				cr.CheckSuite = &cs
			}
			runs = append(runs, cr)
		case "StatusContext":
			statuses = append(statuses, eval.StatusContext{
				ID:            n.ID,
				Context:       n.Context,
				State:         n.State,
				CreatedAtUnix: parseRFC3339Unix(n.CreatedAt),
				UpdatedAtUnix: parseRFC3339Unix(n.UpdatedAt),
				TargetURL:     n.TargetURL,
				IsRequired:    n.IsRequired,
			})
		default:
			badReasons = append(badReasons, "unknown_status_check_context_node")
		}
	}
	return runs, statuses, badReasons
}

type gqlCommitChecks struct {
	TypeName      string `json:"__typename"`
	OID           string `json:"oid"`
	CommittedDate string `json:"committedDate"`
	CheckSuites   *struct {
		PageInfo gqlPageInfo      `json:"pageInfo"`
		Nodes    []*gqlCheckSuite `json:"nodes"`
	} `json:"checkSuites"`
	StatusCheckRollup json.RawMessage `json:"statusCheckRollup"`
}

type parsedCommitChecks struct {
	Commit       *eval.CommitChecks
	SuitesPage   gqlPageInfo
	ContextsPage gqlPageInfo
	BadReasons   []string
}

func parseCommitChecks(raw *gqlCommitChecks, requireCommitType bool, suiteConnName string) parsedCommitChecks {
	if raw == nil {
		return parsedCommitChecks{}
	}
	if requireCommitType && raw.TypeName != "Commit" {
		return parsedCommitChecks{}
	}
	cc := &eval.CommitChecks{
		OID:             raw.OID,
		CommittedAtUnix: parseRFC3339Unix(raw.CommittedDate),
	}
	var out parsedCommitChecks
	out.Commit = cc

	if raw.CheckSuites != nil {
		out.SuitesPage = raw.CheckSuites.PageInfo
		cc.CheckSuites = make([]eval.CheckSuite, 0, len(raw.CheckSuites.Nodes))
		for _, s := range raw.CheckSuites.Nodes {
			if s == nil {
				out.BadReasons = append(out.BadReasons, "null_node:"+suiteConnName)
				continue
			}
			cc.CheckSuites = append(cc.CheckSuites, s.toEval())
		}
	}

	rollupTrimmed := bytes.TrimSpace(raw.StatusCheckRollup)
	if len(rollupTrimmed) == 0 || bytes.Equal(rollupTrimmed, []byte("null")) {
		cc.StatusCheckRollupPresent = false
		return out
	}

	cc.StatusCheckRollupPresent = true
	var rollup struct {
		State    string `json:"state"`
		Contexts *struct {
			PageInfo gqlPageInfo       `json:"pageInfo"`
			Nodes    []json.RawMessage `json:"nodes"`
		} `json:"contexts"`
	}
	if err := json.Unmarshal(rollupTrimmed, &rollup); err != nil || rollup.Contexts == nil {
		cc.StatusCheckRollupMalformed = true
		return out
	}
	cc.StatusCheckRollupState = rollup.State
	out.ContextsPage = rollup.Contexts.PageInfo
	var ctxBad []string
	cc.CheckRuns, cc.StatusContexts, ctxBad = decodeContextNodes(rollup.Contexts.Nodes)
	out.BadReasons = append(out.BadReasons, ctxBad...)
	return out
}

type gqlRuleNode struct {
	Type       string          `json:"type"`
	Parameters json.RawMessage `json:"parameters"`
}

func decodeRuleNodes(nodes []*gqlRuleNode) ([]eval.RepositoryRule, []string) {
	out := make([]eval.RepositoryRule, 0, len(nodes))
	var badReasons []string
	for _, n := range nodes {
		if n == nil {
			badReasons = append(badReasons, "null_node:rules")
			continue
		}
		rule := eval.RepositoryRule{Type: n.Type}
		trimmed := bytes.TrimSpace(n.Parameters)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			rule.ParametersPresent = true
			if n.Type == "REQUIRED_STATUS_CHECKS" {
				var params struct {
					TypeName                         string `json:"__typename"`
					StrictRequiredStatusChecksPolicy bool   `json:"strictRequiredStatusChecksPolicy"`
					RequiredStatusChecks             []*struct {
						Context       string `json:"context"`
						IntegrationID *int64 `json:"integrationId"`
					} `json:"requiredStatusChecks"`
				}
				if err := json.Unmarshal(trimmed, &params); err == nil && params.TypeName == "RequiredStatusChecksParameters" {
					rule.StrictRequiredStatusChecksPolicy = params.StrictRequiredStatusChecksPolicy
					rule.RequiredStatusChecks = make([]eval.RulesetStatusCheck, 0, len(params.RequiredStatusChecks))
					for _, sc := range params.RequiredStatusChecks {
						if sc == nil {
							badReasons = append(badReasons, "null_node:required_status_checks")
							continue
						}
						var intID int64
						if sc.IntegrationID != nil {
							intID = *sc.IntegrationID
						}
						rule.RequiredStatusChecks = append(rule.RequiredStatusChecks, eval.RulesetStatusCheck{
							Context:       sc.Context,
							IntegrationID: intID,
						})
					}
				} else {
					rule.ParametersPresent = false
				}
			}
		}
		out = append(out, rule)
	}
	return out, badReasons
}

type gqlReviewNode struct {
	ID                string          `json:"id"`
	FullDatabaseID    json.RawMessage `json:"fullDatabaseId"`
	State             string          `json:"state"`
	SubmittedAt       string          `json:"submittedAt"`
	AuthorAssociation string          `json:"authorAssociation"`
	Commit            *struct {
		OID string `json:"oid"`
	} `json:"commit"`
	Author *gqlActor `json:"author"`
}

func decodeReviewNodes(nodes []*gqlReviewNode, connName string) ([]eval.Review, []string) {
	out := make([]eval.Review, 0, len(nodes))
	var badReasons []string
	for _, n := range nodes {
		if n == nil {
			badReasons = append(badReasons, "null_node:"+connName)
			continue
		}
		rev := eval.Review{
			ID:                n.ID,
			State:             n.State,
			SubmittedAtUnix:   parseRFC3339Unix(n.SubmittedAt),
			Author:            n.Author.toEval(),
			AuthorAssociation: n.AuthorAssociation,
		}
		if n.Commit != nil {
			rev.CommitOID = n.Commit.OID
		}
		dbID, present, err := parseOptionalBigIntUint64(n.FullDatabaseID)
		if err != nil {
			if n.State != "COMMENTED" && n.State != "PENDING" {
				badReasons = append(badReasons, "invalid_review_full_database_id")
			}
		} else if present {
			rev.FullDatabaseID = dbID
		}
		out = append(out, rev)
	}
	return out, badReasons
}

type gqlThreadNode struct {
	ID           string `json:"id"`
	IsResolved   bool   `json:"isResolved"`
	IsOutdated   bool   `json:"isOutdated"`
	Path         string `json:"path"`
	Line         *int   `json:"line"`
	FirstComment *struct {
		Nodes []*struct {
			FullDatabaseID    json.RawMessage `json:"fullDatabaseId"`
			AuthorAssociation string          `json:"authorAssociation"`
			Author            *gqlActor       `json:"author"`
		} `json:"nodes"`
	} `json:"firstComment"`
	LastComment *struct {
		Nodes []*struct {
			FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
		} `json:"nodes"`
	} `json:"lastComment"`
}

func decodeThreadNodes(nodes []*gqlThreadNode) ([]eval.ReviewThread, []string) {
	out := make([]eval.ReviewThread, 0, len(nodes))
	var badReasons []string
	for _, n := range nodes {
		if n == nil {
			badReasons = append(badReasons, "null_node:review_threads")
			continue
		}
		th := eval.ReviewThread{
			ID:         n.ID,
			IsResolved: n.IsResolved,
			IsOutdated: n.IsOutdated,
			Path:       n.Path,
			Line:       n.Line,
		}
		if n.FirstComment != nil && len(n.FirstComment.Nodes) > 0 {
			fc := n.FirstComment.Nodes[0]
			if fc == nil {
				badReasons = append(badReasons, "null_node:review_thread_comments")
			} else {
				th.Author = fc.Author.toEval()
				th.AuthorAssociation = fc.AuthorAssociation
				dbID, present, err := parseOptionalBigIntUint64(fc.FullDatabaseID)
				if err != nil {
					badReasons = append(badReasons, "invalid_thread_comment_full_database_id")
				} else if present {
					th.FirstCommentFullDatabaseID = dbID
				}
			}
		}
		if n.LastComment != nil && len(n.LastComment.Nodes) > 0 {
			lc := n.LastComment.Nodes[0]
			if lc == nil {
				badReasons = append(badReasons, "null_node:review_thread_comments")
			} else {
				dbID, present, err := parseOptionalBigIntUint64(lc.FullDatabaseID)
				if err != nil {
					badReasons = append(badReasons, "invalid_thread_comment_full_database_id")
				} else if present {
					th.LastCommentFullDatabaseID = dbID
				}
			}
		}
		out = append(out, th)
	}
	return out, badReasons
}

type gqlLabelNode struct {
	Name string `json:"name"`
}

func decodeLabelNodes(nodes []*gqlLabelNode) ([]string, []string) {
	out := make([]string, 0, len(nodes))
	var badReasons []string
	for _, l := range nodes {
		if l == nil {
			badReasons = append(badReasons, "null_node:labels")
			continue
		}
		out = append(out, l.Name)
	}
	return out, badReasons
}

type gqlTimelineNode struct {
	TypeName             string    `json:"__typename"`
	ID                   string    `json:"id"`
	CreatedAt            string    `json:"createdAt"`
	Actor                *gqlActor `json:"actor"`
	DeletedCommentAuthor *gqlActor `json:"deletedCommentAuthor"`
	Label                *struct {
		Name string `json:"name"`
	} `json:"label"`
	PreviousReviewState string `json:"previousReviewState"`
	Review              *struct {
		ID             string          `json:"id"`
		FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
		State          string          `json:"state"`
		SubmittedAt    string          `json:"submittedAt"`
		Commit         *struct {
			OID string `json:"oid"`
		} `json:"commit"`
		Author *gqlActor `json:"author"`
	} `json:"review"`
}

func decodeTimelineNodes(rawNodes []json.RawMessage) ([]eval.CommentDeletion, []eval.LabelEvent, []eval.ReviewDismissal, []string) {
	var dels []eval.CommentDeletion
	var labels []eval.LabelEvent
	var dismissals []eval.ReviewDismissal
	var badReasons []string
	for _, raw := range rawNodes {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			badReasons = append(badReasons, "unknown_timeline_item_node")
			continue
		}
		var n gqlTimelineNode
		if err := json.Unmarshal(trimmed, &n); err != nil {
			badReasons = append(badReasons, "unknown_timeline_item_node")
			continue
		}
		switch n.TypeName {
		case "CommentDeletedEvent":
			dels = append(dels, eval.CommentDeletion{
				ID:                   n.ID,
				CreatedAtUnix:        parseRFC3339Unix(n.CreatedAt),
				Actor:                n.Actor.toEval(),
				DeletedCommentAuthor: n.DeletedCommentAuthor.toEval(),
			})
		case "LabeledEvent":
			labelName := ""
			if n.Label != nil {
				labelName = n.Label.Name
			}
			labels = append(labels, eval.LabelEvent{
				ID:            n.ID,
				CreatedAtUnix: parseRFC3339Unix(n.CreatedAt),
				LabelName:     labelName,
				Actor:         n.Actor.toEval(),
			})
		case "ReviewDismissedEvent":
			rd := eval.ReviewDismissal{
				ID:                  n.ID,
				CreatedAtUnix:       parseRFC3339Unix(n.CreatedAt),
				PreviousReviewState: n.PreviousReviewState,
			}
			if n.Review != nil {
				rd.ReviewID = n.Review.ID
				rd.ReviewState = n.Review.State
				rd.ReviewSubmittedAtUnix = parseRFC3339Unix(n.Review.SubmittedAt)
				rd.ReviewAuthor = n.Review.Author.toEval()
				if n.Review.Commit != nil {
					rd.ReviewCommitOID = n.Review.Commit.OID
				}
				dbID, present, err := parseOptionalBigIntUint64(n.Review.FullDatabaseID)
				if err != nil {
					badReasons = append(badReasons, "invalid_dismissed_review_full_database_id")
				} else if present {
					rd.ReviewFullDatabaseID = dbID
				}
			}
			dismissals = append(dismissals, rd)
		default:
			badReasons = append(badReasons, "unknown_timeline_item_node")
		}
	}
	return dels, labels, dismissals, badReasons
}

type prAnchor struct {
	RepoID      uint64
	State       string
	BaseRefName string
	BaseRefOID  string
	HeadRefOID  string
}

func (a prAnchor) matches(b prAnchor) bool {
	return a.RepoID == b.RepoID &&
		a.State == b.State &&
		a.BaseRefName == b.BaseRefName &&
		a.BaseRefOID == b.BaseRefOID &&
		a.HeadRefOID == b.HeadRefOID
}

type singlePRParsed struct {
	Snapshot          eval.PRSnapshot
	IsArchived        bool
	Anchor            prAnchor
	RulesPage         gqlPageInfo
	HeadSuitesPage    gqlPageInfo
	HeadContextsPage  gqlPageInfo
	PMCSuitesPage     gqlPageInfo
	PMCContextsPage   gqlPageInfo
	ReviewsPage       gqlPageInfo
	LatestReviewsPage gqlPageInfo
	ThreadsPage       gqlPageInfo
	LabelsPage        gqlPageInfo
	TimelinePage      gqlPageInfo
}

type gqlPullRequestNode struct {
	State            string  `json:"state"`
	IsDraft          bool    `json:"isDraft"`
	UpdatedAt        string  `json:"updatedAt"`
	BaseRefName      string  `json:"baseRefName"`
	BaseRefOID       string  `json:"baseRefOid"`
	HeadRefOID       string  `json:"headRefOid"`
	Mergeable        string  `json:"mergeable"`
	MergeStateStatus string  `json:"mergeStateStatus"`
	ReviewDecision   *string `json:"reviewDecision"`
	MergeCommit      *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	IsInMergeQueue  bool `json:"isInMergeQueue"`
	MergeQueueEntry *struct {
		State string `json:"state"`
	} `json:"mergeQueueEntry"`
	AutoMergeRequest *struct {
		EnabledAt string `json:"enabledAt"`
	} `json:"autoMergeRequest"`
	Author               *gqlActor        `json:"author"`
	PotentialMergeCommit *gqlCommitChecks `json:"potentialMergeCommit"`
	BaseRef              *struct {
		BranchProtectionRule *struct {
			RequiresStatusChecks bool `json:"requiresStatusChecks"`
			RequiredStatusChecks *[]*struct {
				Context string  `json:"context"`
				App     *gqlApp `json:"app"`
			} `json:"requiredStatusChecks"`
			RequiredStatusCheckContexts []string `json:"requiredStatusCheckContexts"`
		} `json:"branchProtectionRule"`
		Rules *struct {
			PageInfo gqlPageInfo    `json:"pageInfo"`
			Nodes    []*gqlRuleNode `json:"nodes"`
		} `json:"rules"`
	} `json:"baseRef"`
	Reviews *struct {
		PageInfo gqlPageInfo      `json:"pageInfo"`
		Nodes    []*gqlReviewNode `json:"nodes"`
	} `json:"reviews"`
	LatestOpinionatedReviews *struct {
		PageInfo gqlPageInfo      `json:"pageInfo"`
		Nodes    []*gqlReviewNode `json:"nodes"`
	} `json:"latestOpinionatedReviews"`
	ReviewThreads *struct {
		PageInfo gqlPageInfo      `json:"pageInfo"`
		Nodes    []*gqlThreadNode `json:"nodes"`
	} `json:"reviewThreads"`
	Labels *struct {
		PageInfo gqlPageInfo     `json:"pageInfo"`
		Nodes    []*gqlLabelNode `json:"nodes"`
	} `json:"labels"`
	TimelineItems *struct {
		PageInfo gqlPageInfo       `json:"pageInfo"`
		Nodes    []json.RawMessage `json:"nodes"`
	} `json:"timelineItems"`
}

type gqlPRRepository struct {
	FullDatabaseID   json.RawMessage  `json:"fullDatabaseId"`
	NameWithOwner    string           `json:"nameWithOwner"`
	IsArchived       bool             `json:"isArchived"`
	ViewerPermission string           `json:"viewerPermission"`
	HeadObj          *gqlCommitChecks `json:"headObj"`
	PullRequest      json.RawMessage  `json:"pullRequest"`
}

func decodeGraphQLObject(data json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("GraphQL data is null or empty")
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return nil, fmt.Errorf("decode GraphQL data object: %w", err)
	}
	if rawMap == nil {
		return nil, fmt.Errorf("GraphQL data is not an object")
	}
	return rawMap, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeOptionalRateLimit(rawMap map[string]json.RawMessage) *gqlRateLimit {
	rawRL, ok := rawMap["rateLimit"]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(rawRL)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var parsedRL gqlRateLimit
	if err := json.Unmarshal(trimmed, &parsedRL); err != nil {
		return nil
	}
	return &parsedRL
}

func parseSinglePRData(data json.RawMessage, host string, pr int, observedAtUnix int64) (singlePRParsed, error) {
	rawMap, err := decodeGraphQLObject(data)
	if err != nil {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "malformed_single_pr_data", Err: err}
	}
	rl := decodeOptionalRateLimit(rawMap)
	rawRepo, exists := rawMap["repository"]
	if !exists {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "missing_repository_field"}
	}
	if isJSONNull(rawRepo) {
		return singlePRParsed{}, fmt.Errorf("%w: repository or pull request not found", budget.ErrAuthOrNotFound)
	}
	var repo gqlPRRepository
	if err := json.Unmarshal(bytes.TrimSpace(rawRepo), &repo); err != nil {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "malformed_single_pr_data", Err: err}
	}
	return parsePRRepositoryNode(&repo, rl, host, pr, observedAtUnix)
}

func parseBatchPRRawData(data json.RawMessage) (*gqlRateLimit, map[string]json.RawMessage, error) {
	rawMap, err := decodeGraphQLObject(data)
	if err != nil {
		return nil, nil, err
	}
	return decodeOptionalRateLimit(rawMap), rawMap, nil
}

func parseBatchPRSlot(raw json.RawMessage, rateLimit *gqlRateLimit, host string, pr int, observedAtUnix int64) (singlePRParsed, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "missing_batch_pr_slot"}
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return singlePRParsed{}, fmt.Errorf("%w: repository or pull request not found", budget.ErrAuthOrNotFound)
	}
	var repo gqlPRRepository
	if err := json.Unmarshal(trimmed, &repo); err != nil {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "malformed_batch_pr_slot", Err: err}
	}
	return parsePRRepositoryNode(&repo, rateLimit, host, pr, observedAtUnix)
}

func parsePRRepositoryNode(repo *gqlPRRepository, rateLimit *gqlRateLimit, host string, pr int, observedAtUnix int64) (singlePRParsed, error) {
	if repo == nil {
		return singlePRParsed{}, fmt.Errorf("%w: repository or pull request not found", budget.ErrAuthOrNotFound)
	}

	repoID, err := parseBigIntUint64(repo.FullDatabaseID)
	if err != nil {
		return singlePRParsed{}, fmt.Errorf("%w: repository fullDatabaseId: %v", ErrPermanentIncomplete, err)
	}
	if _, _, slugErr := ValidateRepoSlug(repo.NameWithOwner); slugErr != nil {
		return singlePRParsed{}, &IncompleteError{Permanent: true, Reason: "invalid_repo_name_with_owner", Err: slugErr}
	}

	trimmedPR := bytes.TrimSpace(repo.PullRequest)
	if len(trimmedPR) == 0 {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "missing_pull_request_field"}
	}
	if bytes.Equal(trimmedPR, []byte("null")) {
		return singlePRParsed{}, fmt.Errorf("%w: repository or pull request not found", budget.ErrAuthOrNotFound)
	}
	var prData gqlPullRequestNode
	if err := json.Unmarshal(trimmedPR, &prData); err != nil {
		return singlePRParsed{}, &IncompleteError{Permanent: false, Reason: "malformed_pull_request", Err: err}
	}

	snap := eval.PRSnapshot{
		Complete:         true,
		Host:             host,
		RepoID:           repoID,
		Repo:             repo.NameWithOwner,
		ViewerPermission: repo.ViewerPermission,
		PRNumber:         pr,
		State:            prData.State,
		IsDraft:          prData.IsDraft,
		BaseRefName:      prData.BaseRefName,
		BaseRefOID:       prData.BaseRefOID,
		HeadRefOID:       prData.HeadRefOID,
		Mergeable:        prData.Mergeable,
		MergeStateStatus: prData.MergeStateStatus,
		IsInMergeQueue:   prData.IsInMergeQueue,
		Author:           prData.Author.toEval(),
		UpdatedAtUnix:    parseRFC3339Unix(prData.UpdatedAt),
		ObservedAtUnix:   observedAtUnix,
	}
	if rateLimit != nil {
		snap.RateLimitCost = rateLimit.Cost
		snap.RateLimitRemaining = rateLimit.Remaining
	}
	if prData.ReviewDecision != nil {
		snap.ReviewDecision = *prData.ReviewDecision
	}
	if prData.MergeCommit != nil {
		snap.MergeCommitOID = prData.MergeCommit.OID
	}
	if prData.MergeQueueEntry != nil {
		snap.MergeQueueEntryState = prData.MergeQueueEntry.State
	}
	if prData.AutoMergeRequest != nil && prData.AutoMergeRequest.EnabledAt != "" {
		snap.AutoMergeEnabled = true
	}

	headParsed := parseCommitChecks(repo.HeadObj, true, "head_check_suites")
	snap.HeadCommit = headParsed.Commit
	pmcParsed := parseCommitChecks(prData.PotentialMergeCommit, false, "pmc_check_suites")
	snap.PotentialMergeCommit = pmcParsed.Commit

	out := singlePRParsed{
		IsArchived:       repo.IsArchived,
		HeadSuitesPage:   headParsed.SuitesPage,
		HeadContextsPage: headParsed.ContextsPage,
		PMCSuitesPage:    pmcParsed.SuitesPage,
		PMCContextsPage:  pmcParsed.ContextsPage,
		Anchor: prAnchor{
			RepoID:      repoID,
			State:       prData.State,
			BaseRefName: prData.BaseRefName,
			BaseRefOID:  prData.BaseRefOID,
			HeadRefOID:  prData.HeadRefOID,
		},
	}

	var permReasons []string
	permReasons = append(permReasons, headParsed.BadReasons...)
	permReasons = append(permReasons, pmcParsed.BadReasons...)

	if prData.BaseRef != nil {
		br := &eval.BaseRef{}
		if prData.BaseRef.BranchProtectionRule != nil {
			bpr := prData.BaseRef.BranchProtectionRule
			bp := &eval.BranchProtection{
				RequiresStatusChecks:        bpr.RequiresStatusChecks,
				RequiredStatusCheckContexts: append([]string(nil), bpr.RequiredStatusCheckContexts...),
			}
			if bpr.RequiredStatusChecks != nil {
				list := make([]eval.BranchProtectionCheck, 0, len(*bpr.RequiredStatusChecks))
				for _, item := range *bpr.RequiredStatusChecks {
					if item == nil {
						permReasons = append(permReasons, "null_node:branch_protection_required_checks")
						continue
					}
					entry := eval.BranchProtectionCheck{Context: item.Context}
					if item.App != nil {
						entry.AppSlug = item.App.Slug
						if item.App.DatabaseID != nil {
							entry.AppDatabaseID = *item.App.DatabaseID
						}
					}
					list = append(list, entry)
				}
				bp.RequiredStatusChecks = list
			}
			br.BranchProtectionRule = bp
		}
		if prData.BaseRef.Rules != nil {
			out.RulesPage = prData.BaseRef.Rules.PageInfo
			rules, errs := decodeRuleNodes(prData.BaseRef.Rules.Nodes)
			br.Rules = rules
			br.RulesComplete = !prData.BaseRef.Rules.PageInfo.HasNextPage
			permReasons = append(permReasons, errs...)
		}
		snap.BaseRef = br
	}

	if prData.Reviews != nil {
		out.ReviewsPage = prData.Reviews.PageInfo
		revs, errs := decodeReviewNodes(prData.Reviews.Nodes, "reviews")
		snap.Reviews = revs
		permReasons = append(permReasons, errs...)
	}
	if prData.LatestOpinionatedReviews != nil {
		out.LatestReviewsPage = prData.LatestOpinionatedReviews.PageInfo
		revs, errs := decodeReviewNodes(prData.LatestOpinionatedReviews.Nodes, "latest_opinionated_reviews")
		snap.LatestOpinionatedReviews = revs
		permReasons = append(permReasons, errs...)
	}
	if prData.ReviewThreads != nil {
		out.ThreadsPage = prData.ReviewThreads.PageInfo
		threads, errs := decodeThreadNodes(prData.ReviewThreads.Nodes)
		snap.ReviewThreads = threads
		permReasons = append(permReasons, errs...)
	}
	if prData.Labels != nil {
		out.LabelsPage = prData.Labels.PageInfo
		lbls, errs := decodeLabelNodes(prData.Labels.Nodes)
		snap.Labels = lbls
		permReasons = append(permReasons, errs...)
	}
	if prData.TimelineItems != nil {
		out.TimelinePage = prData.TimelineItems.PageInfo
		dels, lbls, disms, errs := decodeTimelineNodes(prData.TimelineItems.Nodes)
		snap.CommentDeletions = dels
		snap.LabelEvents = lbls
		snap.ReviewDismissals = disms
		permReasons = append(permReasons, errs...)
	}

	for _, r := range permReasons {
		markPermanentIncomplete(&snap, r)
	}
	out.Snapshot = snap
	return out, nil
}

func parseCommitPolicyEntryData(data json.RawMessage) (gitcache.TreeEntryState, error) {
	var root struct {
		Repository *struct {
			Object *struct {
				TypeName string `json:"__typename"`
				Tree     *struct {
					Entries *[]*struct {
						Name string `json:"name"`
						OID  string `json:"oid"`
						Mode int    `json:"mode"`
						Type string `json:"type"`
					} `json:"entries"`
				} `json:"tree"`
			} `json:"object"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return gitcache.TreeEntryState{}, fmt.Errorf("decode CommitPolicyEntry: %w", err)
	}
	if root.Repository == nil {
		return gitcache.TreeEntryState{}, fmt.Errorf("%w: repository not found", budget.ErrAuthOrNotFound)
	}
	if root.Repository.Object == nil || root.Repository.Object.TypeName != "Commit" ||
		root.Repository.Object.Tree == nil || root.Repository.Object.Tree.Entries == nil {
		return gitcache.TreeEntryState{}, fmt.Errorf("%w: commit tree entries missing", ErrPermanentIncomplete)
	}
	for _, entry := range *root.Repository.Object.Tree.Entries {
		if entry == nil {
			return gitcache.TreeEntryState{}, fmt.Errorf("%w: null commit tree entry", ErrPermanentIncomplete)
		}
		if entry.Name == ".doorman.json" {
			return gitcache.TreeEntryState{
				Present: true,
				OID:     entry.OID,
				Mode:    entry.Mode,
			}, nil
		}
	}
	return gitcache.TreeEntryState{Present: false}, nil
}

func parseGitBlobREST(body []byte) (encoding, content string, err error) {
	var payload struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &payload); err != nil {
		return "", "", fmt.Errorf("%w: decode git blob JSON: %v", ErrPermanentIncomplete, err)
	}
	return payload.Encoding, payload.Content, nil
}

func parseCompareJQPayload(body []byte) (mergeBaseSHA, message string, err error) {
	var payload struct {
		MergeBaseSHA *string `json:"merge_base_sha"`
		Message      *string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &payload); err != nil {
		return "", "", fmt.Errorf("decode compare JSON: %w", err)
	}
	if payload.MergeBaseSHA != nil {
		mergeBaseSHA = *payload.MergeBaseSHA
	}
	if payload.Message != nil {
		message = *payload.Message
	}
	return mergeBaseSHA, message, nil
}

func extractAnchorFromPRPage(repoFullDBID json.RawMessage, state, baseRefName, baseRefOID, headRefOID string) (prAnchor, error) {
	repoID, err := parseBigIntUint64(repoFullDBID)
	if err != nil {
		return prAnchor{}, fmt.Errorf("%w: invalid repository fullDatabaseId on follow-up page: %v", ErrPermanentIncomplete, err)
	}
	return prAnchor{
		RepoID:      repoID,
		State:       state,
		BaseRefName: baseRefName,
		BaseRefOID:  baseRefOID,
		HeadRefOID:  headRefOID,
	}, nil
}

type gqlIssueCommentNode struct {
	ID             string          `json:"id"`
	FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
	CreatedAt      string          `json:"createdAt"`
	LastEditedAt   *string         `json:"lastEditedAt"`
	Author         *gqlActor       `json:"author"`
	Editor         *gqlActor       `json:"editor"`
	Body           string          `json:"body"`
}

func parseIssueCommentsPage(data json.RawMessage) (prAnchor, gqlPageInfo, []eval.IssueComment, []string, error) {
	var root struct {
		Repository *struct {
			FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
			PullRequest    *struct {
				State       string `json:"state"`
				BaseRefName string `json:"baseRefName"`
				BaseRefOID  string `json:"baseRefOid"`
				HeadRefOID  string `json:"headRefOid"`
				Comments    *struct {
					PageInfo gqlPageInfo            `json:"pageInfo"`
					Nodes    []*gqlIssueCommentNode `json:"nodes"`
				} `json:"comments"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return prAnchor{}, gqlPageInfo{}, nil, nil, fmt.Errorf("decode IssueComments: %w", err)
	}
	if root.Repository == nil || root.Repository.PullRequest == nil || root.Repository.PullRequest.Comments == nil {
		return prAnchor{}, gqlPageInfo{}, nil, nil, fmt.Errorf("%w: pull request comments missing", budget.ErrAuthOrNotFound)
	}
	pr := root.Repository.PullRequest
	anchor, err := extractAnchorFromPRPage(root.Repository.FullDatabaseID, pr.State, pr.BaseRefName, pr.BaseRefOID, pr.HeadRefOID)
	if err != nil {
		return prAnchor{}, gqlPageInfo{}, nil, nil, err
	}
	comments := make([]eval.IssueComment, 0, len(pr.Comments.Nodes))
	var badReasons []string
	for _, n := range pr.Comments.Nodes {
		if n == nil {
			badReasons = append(badReasons, "null_node:issue_comments")
			continue
		}
		lastEditedAt, editErr := parseOptionalRFC3339Unix(n.LastEditedAt)
		if editErr != nil || (lastEditedAt == nil && n.Editor != nil) {
			badReasons = append(badReasons, "invalid_comment_last_edited_at")
		}
		c := eval.IssueComment{
			ID:               n.ID,
			CreatedAtUnix:    parseRFC3339Unix(n.CreatedAt),
			LastEditedAtUnix: lastEditedAt,
			Author:           n.Author.toEval(),
			Editor:           n.Editor.toEval(),
			Body:             n.Body,
		}
		dbID, present, dbErr := parseOptionalBigIntUint64(n.FullDatabaseID)
		if dbErr != nil {
			badReasons = append(badReasons, "invalid_comment_full_database_id")
		} else if present {
			c.FullDatabaseID = dbID
		}
		comments = append(comments, c)
	}
	return anchor, pr.Comments.PageInfo, comments, badReasons, nil
}

// Sentinel errors used across transport and CLI classification.
var (
	ErrRepoIDMismatch         = errors.New("repo_id_mismatch")
	ErrUnauthorizedBaseBranch = errors.New("policy:unauthorized_base_branch")
	ErrHeadModifiedConfig     = errors.New("policy:head_modified_config")
	ErrUnsupportedPolicyMode  = errors.New("policy:unsupported_config_entry_mode")
	ErrInvalidRepoConfig      = errors.New("policy:invalid_repo_config")
	ErrPolicyBlobOIDMismatch  = errors.New("policy_blob_oid_mismatch")
	ErrPermanentIncomplete    = errors.New("permanent incomplete snapshot")
	ErrTransient              = errors.New("transient transport failure")
)
