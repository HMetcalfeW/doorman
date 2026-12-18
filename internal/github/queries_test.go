package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/eval"
)

// Minimal pure-Go GraphQL query parser and static schema validator against
// GitHub's pinned GraphQL subset schema.

type gqlTokenKind int

const (
	tokEOF gqlTokenKind = iota
	tokName
	tokInt
	tokString
	tokPunct
)

type gqlToken struct {
	kind gqlTokenKind
	val  string
}

func lexGraphQL(src string) ([]gqlToken, error) {
	var tokens []gqlToken
	i := 0
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' {
			i++
			continue
		}
		if c == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if strings.HasPrefix(src[i:], "...") {
			tokens = append(tokens, gqlToken{kind: tokPunct, val: "..."})
			i += 3
			continue
		}
		switch c {
		case '{', '}', '(', ')', '[', ']', ':', '$', '!', '@', '=':
			tokens = append(tokens, gqlToken{kind: tokPunct, val: string(c)})
			i++
			continue
		}
		if c == '"' {
			i++
			start := i
			for i < len(src) && src[i] != '"' {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				i++
			}
			if i >= len(src) {
				return nil, fmt.Errorf("unterminated GraphQL string")
			}
			tokens = append(tokens, gqlToken{kind: tokString, val: src[start:i]})
			i++
			continue
		}
		if (c >= '0' && c <= '9') || c == '-' {
			start := i
			i++
			for i < len(src) && src[i] >= '0' && src[i] <= '9' {
				i++
			}
			tokens = append(tokens, gqlToken{kind: tokInt, val: src[start:i]})
			continue
		}
		if isGQLNameStart(c) {
			start := i
			i++
			for i < len(src) && isGQLNameCont(src[i]) {
				i++
			}
			tokens = append(tokens, gqlToken{kind: tokName, val: src[start:i]})
			continue
		}
		return nil, fmt.Errorf("unexpected character %q at offset %d", c, i)
	}
	tokens = append(tokens, gqlToken{kind: tokEOF})
	return tokens, nil
}

func isGQLNameStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isGQLNameCont(c byte) bool {
	return isGQLNameStart(c) || (c >= '0' && c <= '9')
}

type gqlTypeRef struct {
	name    string
	isList  bool
	nonNull bool
	elem    *gqlTypeRef
}

func (t gqlTypeRef) baseName() string {
	if t.isList && t.elem != nil {
		return t.elem.baseName()
	}
	return t.name
}

type gqlVarDef struct {
	name    string
	typeRef gqlTypeRef
}

type gqlValue struct {
	kind    string // "var", "int", "string", "enum", "list"
	val     string
	listVal []gqlValue
}

type gqlArg struct {
	name string
	val  gqlValue
}

type gqlSelection struct {
	kind       string // "field", "inlineFragment", "fragmentSpread"
	alias      string
	name       string
	typeCond   string
	args       []gqlArg
	selections []gqlSelection
}

type gqlOperation struct {
	name       string
	vars       []gqlVarDef
	selections []gqlSelection
}

type gqlFragment struct {
	name       string
	typeCond   string
	selections []gqlSelection
}

type gqlDoc struct {
	ops       []gqlOperation
	fragments map[string]gqlFragment
}

type gqlParser struct {
	tokens []gqlToken
	pos    int
}

func parseGraphQLDocument(src string) (*gqlDoc, error) {
	toks, err := lexGraphQL(src)
	if err != nil {
		return nil, err
	}
	p := &gqlParser{tokens: toks}
	doc := &gqlDoc{fragments: make(map[string]gqlFragment)}
	for p.peek().kind != tokEOF {
		tok := p.next()
		if tok.kind != tokName {
			return nil, fmt.Errorf("expected operation or fragment, got %q", tok.val)
		}
		switch tok.val {
		case "query":
			op, err := p.parseOperation()
			if err != nil {
				return nil, err
			}
			doc.ops = append(doc.ops, op)
		case "fragment":
			frag, err := p.parseFragment()
			if err != nil {
				return nil, err
			}
			if _, dup := doc.fragments[frag.name]; dup {
				return nil, fmt.Errorf("duplicate fragment %q", frag.name)
			}
			doc.fragments[frag.name] = frag
		default:
			return nil, fmt.Errorf("unsupported definition %q", tok.val)
		}
	}
	if len(doc.ops) == 0 {
		return nil, fmt.Errorf("document contains no query operation")
	}
	return doc, nil
}

func (p *gqlParser) peek() gqlToken { return p.tokens[p.pos] }
func (p *gqlParser) next() gqlToken {
	t := p.tokens[p.pos]
	if p.pos+1 < len(p.tokens) {
		p.pos++
	}
	return t
}

func (p *gqlParser) expectPunct(val string) error {
	t := p.next()
	if t.kind != tokPunct || t.val != val {
		return fmt.Errorf("expected %q, got %q", val, t.val)
	}
	return nil
}

func (p *gqlParser) parseOperation() (gqlOperation, error) {
	var op gqlOperation
	if p.peek().kind == tokName {
		op.name = p.next().val
	}
	if p.peek().kind == tokPunct && p.peek().val == "(" {
		p.next()
		for !(p.peek().kind == tokPunct && p.peek().val == ")") {
			if err := p.expectPunct("$"); err != nil {
				return op, err
			}
			nameTok := p.next()
			if nameTok.kind != tokName {
				return op, fmt.Errorf("expected variable name, got %q", nameTok.val)
			}
			if err := p.expectPunct(":"); err != nil {
				return op, err
			}
			tr, err := p.parseTypeRef()
			if err != nil {
				return op, err
			}
			op.vars = append(op.vars, gqlVarDef{name: nameTok.val, typeRef: tr})
		}
		p.next()
	}
	sels, err := p.parseSelectionSet()
	if err != nil {
		return op, err
	}
	op.selections = sels
	return op, nil
}

func (p *gqlParser) parseFragment() (gqlFragment, error) {
	nameTok := p.next()
	if nameTok.kind != tokName {
		return gqlFragment{}, fmt.Errorf("expected fragment name, got %q", nameTok.val)
	}
	onTok := p.next()
	if onTok.kind != tokName || onTok.val != "on" {
		return gqlFragment{}, fmt.Errorf("expected 'on', got %q", onTok.val)
	}
	condTok := p.next()
	if condTok.kind != tokName {
		return gqlFragment{}, fmt.Errorf("expected fragment type condition, got %q", condTok.val)
	}
	sels, err := p.parseSelectionSet()
	if err != nil {
		return gqlFragment{}, err
	}
	return gqlFragment{name: nameTok.val, typeCond: condTok.val, selections: sels}, nil
}

func (p *gqlParser) parseTypeRef() (gqlTypeRef, error) {
	var tr gqlTypeRef
	if p.peek().kind == tokPunct && p.peek().val == "[" {
		p.next()
		inner, err := p.parseTypeRef()
		if err != nil {
			return tr, err
		}
		if err := p.expectPunct("]"); err != nil {
			return tr, err
		}
		tr = gqlTypeRef{isList: true, elem: &inner}
	} else {
		tok := p.next()
		if tok.kind != tokName {
			return tr, fmt.Errorf("expected type name, got %q", tok.val)
		}
		tr = gqlTypeRef{name: tok.val}
	}
	if p.peek().kind == tokPunct && p.peek().val == "!" {
		p.next()
		tr.nonNull = true
	}
	return tr, nil
}

func (p *gqlParser) parseSelectionSet() ([]gqlSelection, error) {
	if err := p.expectPunct("{"); err != nil {
		return nil, err
	}
	var sels []gqlSelection
	for !(p.peek().kind == tokPunct && p.peek().val == "}") {
		if p.peek().kind == tokEOF {
			return nil, fmt.Errorf("unterminated selection set")
		}
		if p.peek().kind == tokPunct && p.peek().val == "..." {
			p.next()
			if p.peek().kind == tokName && p.peek().val == "on" {
				p.next()
				cond := p.next()
				if cond.kind != tokName {
					return nil, fmt.Errorf("expected type condition after '... on'")
				}
				sub, err := p.parseSelectionSet()
				if err != nil {
					return nil, err
				}
				sels = append(sels, gqlSelection{kind: "inlineFragment", typeCond: cond.val, selections: sub})
				continue
			}
			fragName := p.next()
			if fragName.kind != tokName {
				return nil, fmt.Errorf("expected fragment name after '...'")
			}
			sels = append(sels, gqlSelection{kind: "fragmentSpread", name: fragName.val})
			continue
		}

		first := p.next()
		if first.kind != tokName {
			return nil, fmt.Errorf("expected field name, got %q", first.val)
		}
		sel := gqlSelection{kind: "field", name: first.val}
		if p.peek().kind == tokPunct && p.peek().val == ":" {
			p.next()
			realName := p.next()
			if realName.kind != tokName {
				return nil, fmt.Errorf("expected field name after alias")
			}
			sel.alias = first.val
			sel.name = realName.val
		}
		if p.peek().kind == tokPunct && p.peek().val == "(" {
			p.next()
			for !(p.peek().kind == tokPunct && p.peek().val == ")") {
				argName := p.next()
				if argName.kind != tokName {
					return nil, fmt.Errorf("expected argument name, got %q", argName.val)
				}
				if err := p.expectPunct(":"); err != nil {
					return nil, err
				}
				val, err := p.parseValue()
				if err != nil {
					return nil, err
				}
				sel.args = append(sel.args, gqlArg{name: argName.val, val: val})
			}
			p.next()
		}
		if p.peek().kind == tokPunct && p.peek().val == "{" {
			sub, err := p.parseSelectionSet()
			if err != nil {
				return nil, err
			}
			sel.selections = sub
		}
		sels = append(sels, sel)
	}
	p.next() // '}'
	return sels, nil
}

func (p *gqlParser) parseValue() (gqlValue, error) {
	if p.peek().kind == tokPunct && p.peek().val == "$" {
		p.next()
		n := p.next()
		if n.kind != tokName {
			return gqlValue{}, fmt.Errorf("expected variable name after $")
		}
		return gqlValue{kind: "var", val: n.val}, nil
	}
	if p.peek().kind == tokPunct && p.peek().val == "[" {
		p.next()
		var elems []gqlValue
		for !(p.peek().kind == tokPunct && p.peek().val == "]") {
			v, err := p.parseValue()
			if err != nil {
				return gqlValue{}, err
			}
			elems = append(elems, v)
		}
		p.next()
		return gqlValue{kind: "list", listVal: elems}, nil
	}
	tok := p.next()
	switch tok.kind {
	case tokInt:
		return gqlValue{kind: "int", val: tok.val}, nil
	case tokString:
		return gqlValue{kind: "string", val: tok.val}, nil
	case tokName:
		return gqlValue{kind: "enum", val: tok.val}, nil
	default:
		return gqlValue{}, fmt.Errorf("unexpected value token %q", tok.val)
	}
}

type schemaArg struct {
	typeName string
	isList   bool
	required bool
}

type schemaField struct {
	returnType string
	args       map[string]schemaArg
}

type schemaType struct {
	kind       string // "OBJECT", "INTERFACE", "UNION", "SCALAR", "ENUM"
	fields     map[string]schemaField
	possible   map[string]bool // implementing objects / union members
	enumValues map[string]bool
}

func pinnedGitHubSchema() map[string]schemaType {
	scalar := func() schemaType { return schemaType{kind: "SCALAR"} }
	enum := func(vals ...string) schemaType {
		m := make(map[string]bool, len(vals))
		for _, v := range vals {
			m[v] = true
		}
		return schemaType{kind: "ENUM", enumValues: m}
	}
	obj := func(fields map[string]schemaField) schemaType {
		return schemaType{kind: "OBJECT", fields: fields}
	}
	iface := func(fields map[string]schemaField, impls ...string) schemaType {
		p := make(map[string]bool, len(impls))
		for _, n := range impls {
			p[n] = true
		}
		return schemaType{kind: "INTERFACE", fields: fields, possible: p}
	}
	union := func(members ...string) schemaType {
		p := make(map[string]bool, len(members))
		for _, n := range members {
			p[n] = true
		}
		return schemaType{kind: "UNION", possible: p}
	}
	f := func(ret string) schemaField { return schemaField{returnType: ret} }
	fa := func(ret string, args map[string]schemaArg) schemaField {
		return schemaField{returnType: ret, args: args}
	}
	pageArgs := map[string]schemaArg{
		"first": {typeName: "Int"},
		"last":  {typeName: "Int"},
		"after": {typeName: "String"},
	}

	return map[string]schemaType{
		"String":      scalar(),
		"Int":         scalar(),
		"Boolean":     scalar(),
		"ID":          scalar(),
		"BigInt":      scalar(),
		"DateTime":    scalar(),
		"GitObjectID": scalar(),
		"URI":         scalar(),

		"PullRequestState":                 enum("OPEN", "CLOSED", "MERGED"),
		"MergeableState":                   enum("MERGEABLE", "CONFLICTING", "UNKNOWN"),
		"MergeStateStatus":                 enum("BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE"),
		"PullRequestReviewDecision":        enum("APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED"),
		"PullRequestReviewState":           enum("PENDING", "COMMENTED", "APPROVED", "CHANGES_REQUESTED", "DISMISSED"),
		"RepositoryPermission":             enum("ADMIN", "MAINTAIN", "WRITE", "TRIAGE", "READ"),
		"CommentAuthorAssociation":         enum("OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE"),
		"CheckStatusState":                 enum("QUEUED", "IN_PROGRESS", "COMPLETED", "WAITING", "PENDING", "REQUESTED"),
		"CheckConclusionState":             enum("ACTION_REQUIRED", "TIMED_OUT", "CANCELLED", "FAILURE", "SUCCESS", "NEUTRAL", "SKIPPED", "STARTUP_FAILURE", "STALE"),
		"StatusState":                      enum("EXPECTED", "ERROR", "FAILURE", "PENDING", "SUCCESS"),
		"MergeQueueEntryState":             enum("AWAITING_CHECKS", "QUEUED", "LOCKED", "MERGEABLE", "UNMERGEABLE"),
		"PullRequestTimelineItemsItemType": enum("COMMENT_DELETED_EVENT", "LABELED_EVENT", "REVIEW_DISMISSED_EVENT"),
		"RepositoryRuleType":               enum(eval.KnownRepositoryRuleTypes()...),

		"Query": obj(map[string]schemaField{
			"rateLimit": f("RateLimit"),
			"viewer":    f("User"),
			"repository": fa("Repository", map[string]schemaArg{
				"owner": {typeName: "String", required: true},
				"name":  {typeName: "String", required: true},
			}),
		}),
		"RateLimit": obj(map[string]schemaField{
			"cost":      f("Int"),
			"remaining": f("Int"),
			"resetAt":   f("DateTime"),
		}),
		"PageInfo": obj(map[string]schemaField{
			"hasNextPage": f("Boolean"),
			"endCursor":   f("String"),
		}),
		"Actor": iface(map[string]schemaField{
			"login": f("String"),
		}, "User", "Bot", "Mannequin", "Organization", "EnterpriseUserAccount"),
		"User": obj(map[string]schemaField{
			"login":      f("String"),
			"databaseId": f("Int"),
		}),
		"Bot": obj(map[string]schemaField{
			"login":      f("String"),
			"databaseId": f("Int"),
		}),
		"App": obj(map[string]schemaField{
			"slug":       f("String"),
			"databaseId": f("Int"),
		}),
		"Repository": obj(map[string]schemaField{
			"fullDatabaseId":   f("BigInt"),
			"nameWithOwner":    f("String"),
			"isArchived":       f("Boolean"),
			"viewerPermission": f("RepositoryPermission"),
			"object": fa("GitObject", map[string]schemaArg{
				"oid":        {typeName: "GitObjectID"},
				"expression": {typeName: "String"},
			}),
			"pullRequest": fa("PullRequest", map[string]schemaArg{
				"number": {typeName: "Int", required: true},
			}),
		}),
		"GitObject": iface(map[string]schemaField{
			"oid": f("GitObjectID"),
		}, "Commit", "Tree", "Blob", "Tag"),
		"Commit": obj(map[string]schemaField{
			"oid":               f("GitObjectID"),
			"committedDate":     f("DateTime"),
			"tree":              f("Tree"),
			"checkSuites":       fa("CheckSuiteConnection", pageArgs),
			"statusCheckRollup": f("StatusCheckRollup"),
		}),
		"Tree": obj(map[string]schemaField{
			"entries": f("TreeEntry"),
		}),
		"TreeEntry": obj(map[string]schemaField{
			"name": f("String"),
			"oid":  f("GitObjectID"),
			"mode": f("Int"),
			"type": f("String"),
		}),
		"CheckSuiteConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("CheckSuite"),
		}),
		"CheckSuite": obj(map[string]schemaField{
			"id":          f("ID"),
			"status":      f("CheckStatusState"),
			"conclusion":  f("CheckConclusionState"),
			"createdAt":   f("DateTime"),
			"updatedAt":   f("DateTime"),
			"app":         f("App"),
			"workflowRun": f("WorkflowRun"),
		}),
		"WorkflowRun": obj(map[string]schemaField{
			"id":         f("ID"),
			"runNumber":  f("Int"),
			"runAttempt": f("Int"),
			"event":      f("String"),
			"workflow":   f("Workflow"),
		}),
		"Workflow": obj(map[string]schemaField{
			"databaseId":   f("Int"),
			"name":         f("String"),
			"resourcePath": f("URI"),
		}),
		"StatusCheckRollup": obj(map[string]schemaField{
			"state":    f("StatusState"),
			"contexts": fa("StatusCheckRollupContextConnection", pageArgs),
		}),
		"StatusCheckRollupContextConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("StatusCheckRollupContext"),
		}),
		"StatusCheckRollupContext": union("CheckRun", "StatusContext"),
		"CheckRun": obj(map[string]schemaField{
			"id":          f("ID"),
			"name":        f("String"),
			"status":      f("CheckStatusState"),
			"conclusion":  f("CheckConclusionState"),
			"startedAt":   f("DateTime"),
			"completedAt": f("DateTime"),
			"detailsUrl":  f("URI"),
			"checkSuite":  f("CheckSuite"),
			"isRequired": fa("Boolean", map[string]schemaArg{
				"pullRequestNumber": {typeName: "Int"},
				"pullRequestId":     {typeName: "ID"},
			}),
		}),
		"StatusContext": obj(map[string]schemaField{
			"id":        f("ID"),
			"context":   f("String"),
			"state":     f("StatusState"),
			"createdAt": f("DateTime"),
			"updatedAt": f("DateTime"),
			"targetUrl": f("URI"),
			"isRequired": fa("Boolean", map[string]schemaArg{
				"pullRequestNumber": {typeName: "Int"},
				"pullRequestId":     {typeName: "ID"},
			}),
		}),
		"PullRequest": obj(map[string]schemaField{
			"state":                    f("PullRequestState"),
			"isDraft":                  f("Boolean"),
			"updatedAt":                f("DateTime"),
			"baseRefName":              f("String"),
			"baseRefOid":               f("GitObjectID"),
			"headRefOid":               f("GitObjectID"),
			"mergeable":                f("MergeableState"),
			"mergeStateStatus":         f("MergeStateStatus"),
			"reviewDecision":           f("PullRequestReviewDecision"),
			"mergeCommit":              f("Commit"),
			"isInMergeQueue":           f("Boolean"),
			"mergeQueueEntry":          f("MergeQueueEntry"),
			"autoMergeRequest":         f("AutoMergeRequest"),
			"author":                   f("Actor"),
			"potentialMergeCommit":     f("Commit"),
			"baseRef":                  f("Ref"),
			"reviews":                  fa("PullRequestReviewConnection", pageArgs),
			"latestOpinionatedReviews": fa("PullRequestReviewConnection", pageArgs),
			"reviewThreads":            fa("PullRequestReviewThreadConnection", pageArgs),
			"labels":                   fa("LabelConnection", pageArgs),
			"comments":                 fa("IssueCommentConnection", pageArgs),
			"timelineItems": fa("PullRequestTimelineItemsConnection", map[string]schemaArg{
				"first":     {typeName: "Int"},
				"after":     {typeName: "String"},
				"itemTypes": {typeName: "PullRequestTimelineItemsItemType", isList: true},
			}),
		}),
		"MergeQueueEntry": obj(map[string]schemaField{
			"state": f("MergeQueueEntryState"),
		}),
		"AutoMergeRequest": obj(map[string]schemaField{
			"enabledAt": f("DateTime"),
		}),
		"Ref": obj(map[string]schemaField{
			"branchProtectionRule": f("BranchProtectionRule"),
			"rules":                fa("RepositoryRuleConnection", pageArgs),
		}),
		"BranchProtectionRule": obj(map[string]schemaField{
			"requiresStatusChecks":        f("Boolean"),
			"requiredStatusChecks":        f("RequiredStatusCheckDescription"),
			"requiredStatusCheckContexts": f("String"),
		}),
		"RequiredStatusCheckDescription": obj(map[string]schemaField{
			"context": f("String"),
			"app":     f("App"),
		}),
		"RepositoryRuleConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("RepositoryRule"),
		}),
		"RepositoryRule": obj(map[string]schemaField{
			"type":       f("RepositoryRuleType"),
			"parameters": f("RuleParameters"),
		}),
		"RuleParameters": union("RequiredStatusChecksParameters", "PullRequestParameters"),
		"RequiredStatusChecksParameters": obj(map[string]schemaField{
			"requiredStatusChecks":             f("StatusCheckConfiguration"),
			"strictRequiredStatusChecksPolicy": f("Boolean"),
		}),
		"StatusCheckConfiguration": obj(map[string]schemaField{
			"context":       f("String"),
			"integrationId": f("Int"),
		}),
		"PullRequestReviewConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("PullRequestReview"),
		}),
		"PullRequestReview": obj(map[string]schemaField{
			"id":                f("ID"),
			"fullDatabaseId":    f("BigInt"),
			"state":             f("PullRequestReviewState"),
			"submittedAt":       f("DateTime"),
			"authorAssociation": f("CommentAuthorAssociation"),
			"commit":            f("Commit"),
			"author":            f("Actor"),
			"body":              f("String"),
		}),
		"PullRequestReviewThreadConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("PullRequestReviewThread"),
		}),
		"PullRequestReviewThread": obj(map[string]schemaField{
			"id":         f("ID"),
			"isResolved": f("Boolean"),
			"isOutdated": f("Boolean"),
			"path":       f("String"),
			"line":       f("Int"),
			"comments":   fa("PullRequestReviewCommentConnection", pageArgs),
		}),
		"PullRequestReviewCommentConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("PullRequestReviewComment"),
		}),
		"PullRequestReviewComment": obj(map[string]schemaField{
			"fullDatabaseId":    f("BigInt"),
			"authorAssociation": f("CommentAuthorAssociation"),
			"author":            f("Actor"),
			"body":              f("String"),
		}),
		"LabelConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("Label"),
		}),
		"Label": obj(map[string]schemaField{
			"name": f("String"),
		}),
		"IssueCommentConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("IssueComment"),
		}),
		"IssueComment": obj(map[string]schemaField{
			"id":             f("ID"),
			"fullDatabaseId": f("BigInt"),
			"createdAt":      f("DateTime"),
			"lastEditedAt":   f("DateTime"),
			"author":         f("Actor"),
			"editor":         f("Actor"),
			"body":           f("String"),
		}),
		"PullRequestTimelineItemsConnection": obj(map[string]schemaField{
			"pageInfo": f("PageInfo"),
			"nodes":    f("PullRequestTimelineItems"),
		}),
		"PullRequestTimelineItems": union("CommentDeletedEvent", "LabeledEvent", "ReviewDismissedEvent"),
		"CommentDeletedEvent": obj(map[string]schemaField{
			"id":                   f("ID"),
			"createdAt":            f("DateTime"),
			"actor":                f("Actor"),
			"deletedCommentAuthor": f("Actor"),
		}),
		"LabeledEvent": obj(map[string]schemaField{
			"id":        f("ID"),
			"createdAt": f("DateTime"),
			"label":     f("Label"),
			"actor":     f("Actor"),
		}),
		"ReviewDismissedEvent": obj(map[string]schemaField{
			"id":                  f("ID"),
			"createdAt":           f("DateTime"),
			"previousReviewState": f("PullRequestReviewState"),
			"review":              f("PullRequestReview"),
		}),
	}
}

func validateGraphQLDocument(src string, schema map[string]schemaType, allowBodyField bool) error {
	doc, err := parseGraphQLDocument(src)
	if err != nil {
		return err
	}
	for _, op := range doc.ops {
		varDefs := make(map[string]gqlTypeRef, len(op.vars))
		usedVars := make(map[string]bool, len(op.vars))
		for _, v := range op.vars {
			if _, ok := schema[v.typeRef.baseName()]; !ok {
				return fmt.Errorf("unknown variable type %q for $%s", v.typeRef.baseName(), v.name)
			}
			varDefs[v.name] = v.typeRef
		}
		activeFrags := make(map[string]bool)
		if err := validateSelectionSet(op.selections, "Query", doc.fragments, schema, varDefs, usedVars, activeFrags, allowBodyField); err != nil {
			return fmt.Errorf("operation %s: %w", op.name, err)
		}
		for _, v := range op.vars {
			if !usedVars[v.name] {
				return fmt.Errorf("operation %s: unused variable $%s", op.name, v.name)
			}
		}
	}
	return nil
}

func validateSelectionSet(
	sels []gqlSelection,
	parentTypeName string,
	fragments map[string]gqlFragment,
	schema map[string]schemaType,
	varDefs map[string]gqlTypeRef,
	usedVars map[string]bool,
	activeFrags map[string]bool,
	allowBodyField bool,
) error {
	parentType, ok := schema[parentTypeName]
	if !ok {
		return fmt.Errorf("unknown schema type %q", parentTypeName)
	}
	if len(sels) == 0 {
		return fmt.Errorf("empty selection set on %q", parentTypeName)
	}

	for _, sel := range sels {
		switch sel.kind {
		case "fragmentSpread":
			frag, exists := fragments[sel.name]
			if !exists {
				return fmt.Errorf("unknown fragment %q", sel.name)
			}
			if activeFrags[sel.name] {
				return fmt.Errorf("circular fragment spread %q", sel.name)
			}
			if !typeConditionCompatible(parentTypeName, parentType, frag.typeCond) {
				return fmt.Errorf("fragment %q on %q not compatible with %q", sel.name, frag.typeCond, parentTypeName)
			}
			activeFrags[sel.name] = true
			err := validateSelectionSet(frag.selections, frag.typeCond, fragments, schema, varDefs, usedVars, activeFrags, allowBodyField)
			delete(activeFrags, sel.name)
			if err != nil {
				return err
			}

		case "inlineFragment":
			if _, exists := schema[sel.typeCond]; !exists {
				return fmt.Errorf("unknown inline fragment type %q", sel.typeCond)
			}
			if !typeConditionCompatible(parentTypeName, parentType, sel.typeCond) {
				return fmt.Errorf("inline fragment on %q not compatible with %q", sel.typeCond, parentTypeName)
			}
			if err := validateSelectionSet(sel.selections, sel.typeCond, fragments, schema, varDefs, usedVars, activeFrags, allowBodyField); err != nil {
				return err
			}

		case "field":
			if sel.name == "__typename" {
				if len(sel.selections) > 0 || len(sel.args) > 0 {
					return fmt.Errorf("__typename cannot have arguments or sub-selections")
				}
				continue
			}
			if sel.name == "body" && !allowBodyField {
				return fmt.Errorf("forbidden body field selected on %q in body-free query", parentTypeName)
			}
			if parentType.kind == "UNION" {
				return fmt.Errorf("cannot select field %q directly on union %q", sel.name, parentTypeName)
			}
			fieldDef, exists := parentType.fields[sel.name]
			if !exists {
				return fmt.Errorf("unknown field %q on type %q", sel.name, parentTypeName)
			}
			if err := validateFieldArgs(sel, fieldDef, schema, varDefs, usedVars); err != nil {
				return err
			}
			retType, ok := schema[fieldDef.returnType]
			if !ok {
				return fmt.Errorf("unknown return type %q for %s.%s", fieldDef.returnType, parentTypeName, sel.name)
			}
			isLeaf := retType.kind == "SCALAR" || retType.kind == "ENUM"
			if isLeaf && len(sel.selections) > 0 {
				return fmt.Errorf("leaf field %s.%s cannot have sub-selections", parentTypeName, sel.name)
			}
			if !isLeaf && len(sel.selections) == 0 {
				return fmt.Errorf("composite field %s.%s requires sub-selections", parentTypeName, sel.name)
			}
			if !isLeaf {
				if err := validateSelectionSet(sel.selections, fieldDef.returnType, fragments, schema, varDefs, usedVars, activeFrags, allowBodyField); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func typeConditionCompatible(parentName string, parent schemaType, condName string) bool {
	if parentName == condName {
		return true
	}
	if parent.kind == "INTERFACE" || parent.kind == "UNION" {
		return parent.possible[condName]
	}
	return false
}

func validateFieldArgs(
	sel gqlSelection,
	fieldDef schemaField,
	schema map[string]schemaType,
	varDefs map[string]gqlTypeRef,
	usedVars map[string]bool,
) error {
	provided := make(map[string]bool, len(sel.args))
	for _, arg := range sel.args {
		argDef, exists := fieldDef.args[arg.name]
		if !exists {
			return fmt.Errorf("unknown argument %q on field %q", arg.name, sel.name)
		}
		provided[arg.name] = true
		if err := validateArgValue(arg.val, argDef, schema, varDefs, usedVars); err != nil {
			return fmt.Errorf("field %s(%s): %w", sel.name, arg.name, err)
		}
	}
	for reqName, argDef := range fieldDef.args {
		if argDef.required && !provided[reqName] {
			return fmt.Errorf("field %s missing required argument %q", sel.name, reqName)
		}
	}
	return nil
}

func validateArgValue(
	val gqlValue,
	argDef schemaArg,
	schema map[string]schemaType,
	varDefs map[string]gqlTypeRef,
	usedVars map[string]bool,
) error {
	switch val.kind {
	case "var":
		vRef, exists := varDefs[val.val]
		if !exists {
			return fmt.Errorf("undeclared variable $%s", val.val)
		}
		usedVars[val.val] = true
		if vRef.isList != argDef.isList || vRef.baseName() != argDef.typeName {
			return fmt.Errorf("variable $%s type %s incompatible with expected %s", val.val, vRef.baseName(), argDef.typeName)
		}
		if argDef.required && !vRef.nonNull {
			return fmt.Errorf("nullable variable $%s passed to required argument", val.val)
		}
		return nil
	case "int":
		if argDef.isList || argDef.typeName != "Int" {
			return fmt.Errorf("int literal passed to %s", argDef.typeName)
		}
		return nil
	case "string":
		if argDef.isList || (argDef.typeName != "String" && argDef.typeName != "GitObjectID" && argDef.typeName != "ID") {
			return fmt.Errorf("string literal passed to %s", argDef.typeName)
		}
		return nil
	case "enum":
		if argDef.isList {
			return fmt.Errorf("enum literal passed to list argument")
		}
		t := schema[argDef.typeName]
		if t.kind != "ENUM" || !t.enumValues[val.val] {
			return fmt.Errorf("invalid enum value %q for %s", val.val, argDef.typeName)
		}
		return nil
	case "list":
		if !argDef.isList {
			return fmt.Errorf("list literal passed to non-list argument %s", argDef.typeName)
		}
		elemArg := schemaArg{typeName: argDef.typeName}
		for _, elem := range val.listVal {
			if err := validateArgValue(elem, elemArg, schema, varDefs, usedVars); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported value kind %q", val.kind)
	}
}

func TestPinnedRepositoryRuleTypesMatchFixture(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "milestone0", "repository-rule-types.json"))
	if err != nil {
		t.Fatalf("read pinned rule types fixture: %v", err)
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
		t.Fatalf("unmarshal rule types: %v", err)
	}
	schema := pinnedGitHubSchema()
	enumVals := schema["RepositoryRuleType"].enumValues
	for _, ev := range payload.Data.RuleTypes.EnumValues {
		if !enumVals[ev.Name] {
			t.Errorf("pinned GraphQL schema missing RepositoryRuleType %q", ev.Name)
		}
	}
}

func TestAllCommittedGraphQLQueriesAgainstSchema(t *testing.T) {
	t.Parallel()

	schema := pinnedGitHubSchema()
	files, err := QueryFiles()
	if err != nil {
		t.Fatalf("QueryFiles: %v", err)
	}
	if len(files) < 12 {
		t.Fatalf("expected at least 12 committed .graphql files, got %d (%v)", len(files), files)
	}

	requiredFiles := []string{
		"viewer_probe.graphql",
		"resolve_repo_identity.graphql",
		"tip_bootstrap.graphql",
		"commit_policy_entry.graphql",
		"single_pr.graphql",
		"batch_pr.graphql",
		"issue_comments.graphql",
		"paginate_rules.graphql",
		"paginate_check_suites.graphql",
		"paginate_checks.graphql",
		"paginate_reviews.graphql",
		"paginate_latest_reviews.graphql",
		"paginate_threads.graphql",
		"paginate_labels.graphql",
		"paginate_timeline.graphql",
	}
	fileSet := make(map[string]bool, len(files))
	for _, f := range files {
		fileSet[f] = true
	}
	for _, req := range requiredFiles {
		if !fileSet[req] {
			t.Errorf("missing required committed GraphQL file %q", req)
		}
	}

	for _, name := range files {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src, err := LoadQuery(name)
			if err != nil {
				t.Fatalf("LoadQuery(%s): %v", name, err)
			}
			allowBody := name == "issue_comments.graphql"
			if err := validateGraphQLDocument(src, schema, allowBody); err != nil {
				t.Fatalf("schema validation failed for %s: %v", name, err)
			}
		})
	}
}

func TestBuildBatchPRQuerySchemaValidation(t *testing.T) {
	t.Parallel()

	schema := pinnedGitHubSchema()
	head := strings.Repeat("a", 40)

	for _, count := range []int{1, 2, 5, 10} {
		count := count
		t.Run(fmt.Sprintf("targets_%d", count), func(t *testing.T) {
			t.Parallel()
			targets := make([]BatchTarget, count)
			for i := 0; i < count; i++ {
				targets[i] = BatchTarget{
					Owner:        "owner",
					Name:         fmt.Sprintf("repo-%d", i),
					PR:           i + 1,
					ExpectedHead: head,
				}
			}
			q, strVars, intVars, err := BuildBatchPRQuery(targets, 100)
			if err != nil {
				t.Fatalf("BuildBatchPRQuery(%d): %v", count, err)
			}
			if len(strVars) != count*3 || len(intVars) != count+1 {
				t.Fatalf("unexpected var counts: str=%d int=%d", len(strVars), len(intVars))
			}
			if err := validateGraphQLDocument(q, schema, false); err != nil {
				t.Fatalf("generated BatchPR(%d) failed schema validation: %v", count, err)
			}
		})
	}

	// Negative validation tests for BuildBatchPRQuery.
	badCases := []struct {
		name     string
		targets  []BatchTarget
		pageSize int
	}{
		{"empty_targets", nil, 100},
		{"too_many_targets", make([]BatchTarget, 11), 100},
		{"zero_page_size", []BatchTarget{{Owner: "a", Name: "b", PR: 1, ExpectedHead: head}}, 0},
		{"huge_page_size", []BatchTarget{{Owner: "a", Name: "b", PR: 1, ExpectedHead: head}}, 101},
		{"bad_slug", []BatchTarget{{Owner: "-bad", Name: "b", PR: 1, ExpectedHead: head}}, 100},
		{"zero_pr", []BatchTarget{{Owner: "a", Name: "b", PR: 0, ExpectedHead: head}}, 100},
		{"short_head", []BatchTarget{{Owner: "a", Name: "b", PR: 1, ExpectedHead: "abcd"}}, 100},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, _, err := BuildBatchPRQuery(tc.targets, tc.pageSize); !errors.Is(err, ErrInvalidBatchQuery) {
				t.Fatalf("got %v, want ErrInvalidBatchQuery", err)
			}
		})
	}
}

func TestSchemaValidatorRejectsInvalidQueries(t *testing.T) {
	t.Parallel()

	schema := pinnedGitHubSchema()
	badQueries := []struct {
		name string
		src  string
	}{
		{
			name: "unknown_field",
			src:  `query Bad { viewer { nonexistentField } }`,
		},
		{
			name: "unknown_argument",
			src:  `query Bad($owner: String!, $name: String!) { repository(owner: $owner, name: $name, bogus: 1) { nameWithOwner } }`,
		},
		{
			name: "missing_required_argument",
			src:  `query Bad($owner: String!) { repository(owner: $owner) { nameWithOwner } }`,
		},
		{
			name: "wrong_argument_type",
			src:  `query Bad($owner: String!, $name: String!, $pr: String!) { repository(owner: $owner, name: $name) { pullRequest(number: $pr) { state } } }`,
		},
		{
			name: "incompatible_inline_fragment",
			src:  `query Bad($owner: String!, $name: String!, $oid: GitObjectID!) { repository(owner: $owner, name: $name) { object(oid: $oid) { ... on User { login } } } }`,
		},
		{
			name: "unused_variable",
			src:  `query Bad($unused: String!) { viewer { login } }`,
		},
		{
			name: "undeclared_variable",
			src:  `query Bad { repository(owner: $missing, name: "r") { nameWithOwner } }`,
		},
		{
			name: "forbidden_body_in_body_free_query",
			src:  `query Bad($owner: String!, $name: String!, $pr: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $pr) { reviews(first: 10) { nodes { body } } } } }`,
		},
		{
			name: "circular_fragment",
			src:  `query Bad { viewer { ...A } } fragment A on User { ...B } fragment B on User { ...A }`,
		},
	}

	for _, tc := range badQueries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateGraphQLDocument(tc.src, schema, false); err == nil {
				t.Fatalf("expected schema validator to reject %s", tc.name)
			}
		})
	}
}
