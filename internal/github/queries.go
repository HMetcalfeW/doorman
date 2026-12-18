// Package github implements read-only GitHub GraphQL and REST transport
// adapters over a bounded gh CLI supervisor.
package github

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

//go:embed queries/*.graphql
var embeddedQueries embed.FS

const (
	// MaxBatchTargets is the upper bound on watches polled in one BatchPR query.
	MaxBatchTargets = 10
)

// ErrInvalidBatchQuery indicates invalid arguments to BuildBatchPRQuery.
var ErrInvalidBatchQuery = errors.New("invalid batch PR query")

// QueryFiles returns the sorted names of all committed GraphQL operation files.
func QueryFiles() ([]string, error) {
	entries, err := fs.ReadDir(embeddedQueries, "queries")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".graphql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// LoadQuery returns the raw embedded GraphQL document named queries/<filename>.
func LoadQuery(filename string) (string, error) {
	raw, err := embeddedQueries.ReadFile("queries/" + filename)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func mustLoadQuery(filename string) string {
	q, err := LoadQuery(filename)
	if err != nil {
		panic(fmt.Sprintf("embedded query %s missing: %v", filename, err))
	}
	return q
}

// BatchTarget identifies one pull request included in a batched GraphQL poll.
type BatchTarget struct {
	Owner        string
	Name         string
	PR           int
	ExpectedHead string
}

// BuildBatchPRQuery constructs a schema-validated aliased BatchPR GraphQL query
// and typed variable maps (strings and integers separately so callers pass -f
// for strings and -F only for integers) for 1..10 pull requests.
func BuildBatchPRQuery(targets []BatchTarget, pageSize int) (query string, strVars map[string]string, intVars map[string]int, err error) {
	if len(targets) == 0 || len(targets) > MaxBatchTargets {
		return "", nil, nil, fmt.Errorf("%w: target count %d outside [1..%d]", ErrInvalidBatchQuery, len(targets), MaxBatchTargets)
	}
	if pageSize <= 0 || pageSize > 100 {
		return "", nil, nil, fmt.Errorf("%w: pageSize %d outside [1..100]", ErrInvalidBatchQuery, pageSize)
	}

	strVars = make(map[string]string, len(targets)*3)
	intVars = make(map[string]int, len(targets)+1)
	intVars["pageSize"] = pageSize

	var b strings.Builder
	b.WriteString("query BatchPR(\n")
	b.WriteString("  $pageSize: Int!\n")
	for i, tgt := range targets {
		if _, _, slugErr := ValidateRepoSlug(tgt.Owner + "/" + tgt.Name); slugErr != nil {
			return "", nil, nil, fmt.Errorf("%w: target %d: %v", ErrInvalidBatchQuery, i, slugErr)
		}
		if tgt.PR <= 0 {
			return "", nil, nil, fmt.Errorf("%w: target %d invalid pr %d", ErrInvalidBatchQuery, i, tgt.PR)
		}
		if !isLowerHex40(tgt.ExpectedHead) {
			return "", nil, nil, fmt.Errorf("%w: target %d invalid expected head", ErrInvalidBatchQuery, i)
		}
		idx := strconv.Itoa(i)
		fmt.Fprintf(&b, "  $owner%s: String!\n", idx)
		fmt.Fprintf(&b, "  $name%s: String!\n", idx)
		fmt.Fprintf(&b, "  $pr%s: Int!\n", idx)
		fmt.Fprintf(&b, "  $expectedHead%s: GitObjectID!\n", idx)

		strVars["owner"+idx] = tgt.Owner
		strVars["name"+idx] = tgt.Name
		strVars["expectedHead"+idx] = tgt.ExpectedHead
		intVars["pr"+idx] = tgt.PR
	}
	b.WriteString(") {\n")
	b.WriteString("  rateLimit {\n    cost\n    remaining\n    resetAt\n  }\n")

	for i := range targets {
		idx := strconv.Itoa(i)
		writeBatchPRRepoSelection(&b, idx)
	}
	b.WriteString("}\n\n")
	b.WriteString(batchSharedFragments)
	return b.String(), strVars, intVars, nil
}

func writeBatchPRRepoSelection(b *strings.Builder, idx string) {
	fmt.Fprintf(b, "  p%s: repository(owner: $owner%s, name: $name%s) {\n", idx, idx, idx)
	b.WriteString("    fullDatabaseId\n    nameWithOwner\n    isArchived\n    viewerPermission\n")
	fmt.Fprintf(b, "    headObj: object(oid: $expectedHead%s) {\n", idx)
	b.WriteString("      __typename\n      ... on Commit {\n")
	writeCommitChecksSelection(b, "        ", "$pr"+idx)
	b.WriteString("      }\n    }\n")
	fmt.Fprintf(b, "    pullRequest(number: $pr%s) {\n", idx)
	b.WriteString("      ...BatchPRCoreFields\n")
	b.WriteString("      potentialMergeCommit {\n")
	writeCommitChecksSelection(b, "        ", "$pr"+idx)
	b.WriteString("      }\n    }\n  }\n")
}

func writeCommitChecksSelection(b *strings.Builder, indent, prVar string) {
	fmt.Fprintf(b, "%soid\n%scommittedDate\n", indent, indent)
	fmt.Fprintf(b, "%scheckSuites(first: $pageSize) {\n", indent)
	fmt.Fprintf(b, "%s  pageInfo { hasNextPage endCursor }\n", indent)
	fmt.Fprintf(b, "%s  nodes { ...CheckSuiteFields }\n", indent)
	fmt.Fprintf(b, "%s}\n", indent)
	fmt.Fprintf(b, "%sstatusCheckRollup {\n", indent)
	fmt.Fprintf(b, "%s  state\n", indent)
	fmt.Fprintf(b, "%s  contexts(first: $pageSize) {\n", indent)
	fmt.Fprintf(b, "%s    pageInfo { hasNextPage endCursor }\n", indent)
	fmt.Fprintf(b, "%s    nodes {\n", indent)
	fmt.Fprintf(b, "%s      __typename\n", indent)
	fmt.Fprintf(b, "%s      ... on CheckRun {\n", indent)
	fmt.Fprintf(b, "%s        id name status conclusion startedAt completedAt detailsUrl\n", indent)
	fmt.Fprintf(b, "%s        isRequired(pullRequestNumber: %s)\n", indent, prVar)
	fmt.Fprintf(b, "%s        checkSuite { ...CheckSuiteFields }\n", indent)
	fmt.Fprintf(b, "%s      }\n", indent)
	fmt.Fprintf(b, "%s      ... on StatusContext {\n", indent)
	fmt.Fprintf(b, "%s        id context state createdAt updatedAt targetUrl\n", indent)
	fmt.Fprintf(b, "%s        isRequired(pullRequestNumber: %s)\n", indent, prVar)
	fmt.Fprintf(b, "%s      }\n", indent)
	fmt.Fprintf(b, "%s    }\n", indent)
	fmt.Fprintf(b, "%s  }\n", indent)
	fmt.Fprintf(b, "%s}\n", indent)
}

const batchSharedFragments = `fragment ActorFields on Actor {
  __typename
  login
  ... on User {
    databaseId
  }
  ... on Bot {
    databaseId
  }
}

fragment CheckSuiteFields on CheckSuite {
  id
  status
  conclusion
  createdAt
  updatedAt
  app {
    slug
    databaseId
  }
  workflowRun {
    id
    runNumber
    runAttempt
    event
    workflow {
      databaseId
      name
      resourcePath
    }
  }
}

fragment BatchPRCoreFields on PullRequest {
  state
  isDraft
  updatedAt
  baseRefName
  baseRefOid
  headRefOid
  mergeable
  mergeStateStatus
  reviewDecision
  mergeCommit {
    oid
  }
  isInMergeQueue
  mergeQueueEntry {
    state
  }
  autoMergeRequest {
    enabledAt
  }
  author {
    ...ActorFields
  }
  baseRef {
    branchProtectionRule {
      requiresStatusChecks
      requiredStatusChecks {
        context
        app {
          slug
          databaseId
        }
      }
      requiredStatusCheckContexts
    }
    rules(first: $pageSize) {
      pageInfo {
        hasNextPage
        endCursor
      }
      nodes {
        type
        parameters {
          __typename
          ... on RequiredStatusChecksParameters {
            requiredStatusChecks {
              context
              integrationId
            }
            strictRequiredStatusChecksPolicy
          }
        }
      }
    }
  }
  reviews(first: $pageSize) {
    pageInfo {
      hasNextPage
      endCursor
    }
    nodes {
      id
      fullDatabaseId
      state
      submittedAt
      authorAssociation
      commit {
        oid
      }
      author {
        ...ActorFields
      }
    }
  }
  latestOpinionatedReviews(first: $pageSize) {
    pageInfo {
      hasNextPage
      endCursor
    }
    nodes {
      id
      fullDatabaseId
      state
      submittedAt
      authorAssociation
      commit {
        oid
      }
      author {
        ...ActorFields
      }
    }
  }
  reviewThreads(first: $pageSize) {
    pageInfo {
      hasNextPage
      endCursor
    }
    nodes {
      id
      isResolved
      isOutdated
      path
      line
      firstComment: comments(first: 1) {
        nodes {
          fullDatabaseId
          authorAssociation
          author {
            ...ActorFields
          }
        }
      }
      lastComment: comments(last: 1) {
        nodes {
          fullDatabaseId
        }
      }
    }
  }
  labels(first: $pageSize) {
    pageInfo {
      hasNextPage
      endCursor
    }
    nodes {
      name
    }
  }
  timelineItems(
    first: $pageSize
    itemTypes: [COMMENT_DELETED_EVENT, LABELED_EVENT, REVIEW_DISMISSED_EVENT]
  ) {
    pageInfo {
      hasNextPage
      endCursor
    }
    nodes {
      __typename
      ... on CommentDeletedEvent {
        id
        createdAt
        actor {
          ...ActorFields
        }
        deletedCommentAuthor {
          ...ActorFields
        }
      }
      ... on LabeledEvent {
        id
        createdAt
        label {
          name
        }
        actor {
          ...ActorFields
        }
      }
      ... on ReviewDismissedEvent {
        id
        createdAt
        previousReviewState
        review {
          id
          fullDatabaseId
          state
          submittedAt
          commit {
            oid
          }
          author {
            ...ActorFields
          }
        }
      }
    }
  }
}
`
