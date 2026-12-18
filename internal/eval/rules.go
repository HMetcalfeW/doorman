package eval

import (
	"sort"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

// RuleClass classifies a GitHub GraphQL RepositoryRuleType for required-check
// inventory completeness.
type RuleClass string

const (
	// RuleClassNonCheck identifies repository rules that do not introduce hidden
	// check, workflow, scanning, or deployment status requirements.
	RuleClassNonCheck RuleClass = "non_check"
	// RuleClassRequiredStatusChecks identifies the REQUIRED_STATUS_CHECKS rule
	// whose parameters contribute required check entries.
	RuleClassRequiredStatusChecks RuleClass = "required_status_checks"
	// RuleClassFailClosed identifies check, workflow, scanning, deployment, or
	// unrecognized rule types that must fail inventory completeness closed.
	RuleClassFailClosed RuleClass = "fail_closed"
)

// repositoryRuleClassifications exhaustively classifies every known GitHub
// GraphQL RepositoryRuleType enum value. Unrecognized values default to
// RuleClassFailClosed.
var repositoryRuleClassifications = map[string]RuleClass{
	// Non-check repository rules.
	"CREATION":                          RuleClassNonCheck,
	"UPDATE":                            RuleClassNonCheck,
	"DELETION":                          RuleClassNonCheck,
	"REQUIRED_LINEAR_HISTORY":           RuleClassNonCheck,
	"MERGE_QUEUE":                       RuleClassNonCheck,
	"REQUIRED_REVIEW_THREAD_RESOLUTION": RuleClassNonCheck,
	"REQUIRED_SIGNATURES":               RuleClassNonCheck,
	"PULL_REQUEST":                      RuleClassNonCheck,
	"NON_FAST_FORWARD":                  RuleClassNonCheck,
	"AUTHORIZATION":                     RuleClassNonCheck,
	"TAG":                               RuleClassNonCheck,
	"MERGE_QUEUE_LOCKED_REF":            RuleClassNonCheck,
	"LOCK_BRANCH":                       RuleClassNonCheck,
	"MAX_REF_UPDATES":                   RuleClassNonCheck,
	"COMMIT_MESSAGE_PATTERN":            RuleClassNonCheck,
	"COMMIT_AUTHOR_EMAIL_PATTERN":       RuleClassNonCheck,
	"COMMITTER_EMAIL_PATTERN":           RuleClassNonCheck,
	"BRANCH_NAME_PATTERN":               RuleClassNonCheck,
	"TAG_NAME_PATTERN":                  RuleClassNonCheck,
	"FILE_PATH_RESTRICTION":             RuleClassNonCheck,
	"MAX_FILE_PATH_LENGTH":              RuleClassNonCheck,
	"FILE_EXTENSION_RESTRICTION":        RuleClassNonCheck,
	"MAX_FILE_SIZE":                     RuleClassNonCheck,

	// Status-check rule handled explicitly via RequiredStatusChecksParameters.
	"REQUIRED_STATUS_CHECKS": RuleClassRequiredStatusChecks,

	// Check, workflow, scanning, deployment, and unknown rules fail closed.
	"WORKFLOWS":                       RuleClassFailClosed,
	"WORKFLOW_UPDATES":                RuleClassFailClosed,
	"REQUIRED_WORKFLOW_STATUS_CHECKS": RuleClassFailClosed,
	"CODE_SCANNING":                   RuleClassFailClosed,
	"CODE_COVERAGE":                   RuleClassFailClosed,
	"CODE_QUALITY":                    RuleClassFailClosed,
	"COPILOT_CODE_REVIEW":             RuleClassFailClosed,
	"LICENSE_COMPLIANCE_SCANNING":     RuleClassFailClosed,
	"SECRET_SCANNING":                 RuleClassFailClosed,
	"REQUIRED_DEPLOYMENTS":            RuleClassFailClosed,
	"UNKNOWN":                         RuleClassFailClosed,
}

// ClassifyRepositoryRuleType returns the inventory classification for a GitHub
// GraphQL RepositoryRuleType string. Unknown values fail closed.
func ClassifyRepositoryRuleType(ruleType string) RuleClass {
	if cls, ok := repositoryRuleClassifications[ruleType]; ok {
		return cls
	}
	return RuleClassFailClosed
}

// KnownRepositoryRuleTypes returns all explicitly classified RepositoryRuleType
// names in sorted order.
func KnownRepositoryRuleTypes() []string {
	out := make([]string, 0, len(repositoryRuleClassifications))
	for k := range repositoryRuleClassifications {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type observedRequiredCheck struct {
	Name               string
	Kind               checkKind
	AppDatabaseID      int64
	WorkflowDatabaseID int64
}

type requiredInventoryResult struct {
	EffectiveRules     []config.RequiredCheckRule
	Complete           bool
	Source             string
	FatalReasons       []string
	UnreadableReasons  []string
	UsedConfigBaseline bool
}

const (
	inventorySourceGitHubBoth         = "github_rulesets_and_protection"
	inventorySourceGitHubRulesetsOnly = "github_rulesets_only"
	inventorySourceGitHubAdminEmpty   = "github_admin_empty"
	inventorySourceConfiguredBaseline = "configured_baseline_override"
	inventorySourceIncomplete         = "incomplete"
	inventorySourceNotApplicable      = "not_applicable"
)

func buildRequiredInventory(snap PRSnapshot, policy config.HostPolicy, observedReq []observedRequiredCheck) requiredInventoryResult {
	res := requiredInventoryResult{
		Complete: true,
	}

	githubRules := make([]config.RequiredCheckRule, 0)
	hasRulesetChecks := false
	hasClassicProtection := false

	if snap.BaseRef == nil {
		res.UnreadableReasons = append(res.UnreadableReasons, "missing_base_ref")
	} else {
		if !snap.BaseRef.RulesComplete {
			res.UnreadableReasons = append(res.UnreadableReasons, "base_ref_rules_incomplete")
		}
		for _, rule := range snap.BaseRef.Rules {
			switch ClassifyRepositoryRuleType(rule.Type) {
			case RuleClassNonCheck:
				continue
			case RuleClassRequiredStatusChecks:
				if !rule.ParametersPresent {
					res.UnreadableReasons = append(res.UnreadableReasons, "required_status_checks_parameters_missing")
					continue
				}
				hasRulesetChecks = true
				for _, sc := range rule.RequiredStatusChecks {
					if transportguard.HasCaretControlAmbiguity(sc.Context) {
						res.FatalReasons = append(res.FatalReasons, "transport_sanitized_ambiguity")
						continue
					}
					if sc.Context == "" {
						res.UnreadableReasons = append(res.UnreadableReasons, "empty_required_check_context")
						continue
					}
					githubRules = append(githubRules, normalizeRulesetCheck(sc))
				}
			default:
				res.UnreadableReasons = append(res.UnreadableReasons, "unsupported_repository_rule:"+rule.Type)
			}
		}

		bpr := snap.BaseRef.BranchProtectionRule
		if bpr != nil {
			hasClassicProtection = true
			if bpr.RequiresStatusChecks {
				if bpr.RequiredStatusChecks == nil {
					res.UnreadableReasons = append(res.UnreadableReasons, "branch_protection_required_checks_null")
				} else {
					seenClassicContexts := make(map[string]struct{}, len(bpr.RequiredStatusChecks))
					for _, c := range bpr.RequiredStatusChecks {
						if transportguard.HasCaretControlAmbiguity(c.Context) {
							res.FatalReasons = append(res.FatalReasons, "transport_sanitized_ambiguity")
							continue
						}
						if c.Context == "" {
							res.UnreadableReasons = append(res.UnreadableReasons, "empty_required_check_context")
							continue
						}
						seenClassicContexts[c.Context] = struct{}{}
						githubRules = append(githubRules, normalizeBranchProtectionCheck(c))
					}
					for _, ctx := range bpr.RequiredStatusCheckContexts {
						if transportguard.HasCaretControlAmbiguity(ctx) {
							res.FatalReasons = append(res.FatalReasons, "transport_sanitized_ambiguity")
							continue
						}
						if ctx == "" {
							continue
						}
						if _, covered := seenClassicContexts[ctx]; !covered {
							githubRules = append(githubRules, config.RequiredCheckRule{
								Name: ctx,
								Type: config.CheckTypeAny,
							})
						}
					}
				}
			}
		} else if snap.ViewerPermission != "ADMIN" {
			res.UnreadableReasons = append(res.UnreadableReasons, "branch_protection_unreadable")
		}
	}

	for _, cfgRule := range policy.Checks.RequiredChecks {
		if transportguard.HasCaretControlAmbiguity(cfgRule.Name) {
			res.FatalReasons = append(res.FatalReasons, "transport_sanitized_ambiguity")
		}
	}

	// Verify observed eligible isRequired checks are covered by GitHub inventory
	// and check for cross-commit conflicting Actions workflow IDs.
	configPinnedWorkflows := make(map[string][]int64)
	for _, r := range policy.Checks.RequiredChecks {
		if r.AppDatabaseID == config.GitHubActionsAppID && r.WorkflowDatabaseID > 0 {
			configPinnedWorkflows[r.Name] = append(configPinnedWorkflows[r.Name], r.WorkflowDatabaseID)
		}
	}

	observedActionsWorkflows := make(map[string]map[int64]struct{})
	for _, obs := range observedReq {
		if !isCoveredByRules(obs, githubRules) {
			res.UnreadableReasons = append(res.UnreadableReasons, "observed_required_check_uncovered:"+obs.Name)
		}
		if obs.Kind == checkKindCheckRun && obs.AppDatabaseID == config.GitHubActionsAppID && obs.WorkflowDatabaseID > 0 {
			if observedActionsWorkflows[obs.Name] == nil {
				observedActionsWorkflows[obs.Name] = make(map[int64]struct{})
			}
			observedActionsWorkflows[obs.Name][obs.WorkflowDatabaseID] = struct{}{}
		}
	}

	unambiguousWorkflowByName := make(map[string]int64)
	for name, wfSet := range observedActionsWorkflows {
		if len(wfSet) > 1 {
			if len(configPinnedWorkflows[name]) == 0 {
				res.FatalReasons = append(res.FatalReasons, "conflicting_required_workflow_ids:"+name)
			}
			continue
		}
		for wfID := range wfSet {
			unambiguousWorkflowByName[name] = wfID
		}
	}

	res.FatalReasons = dedupeStrings(res.FatalReasons)
	res.UnreadableReasons = dedupeStrings(res.UnreadableReasons)

	if len(res.FatalReasons) > 0 {
		res.Complete = false
		res.Source = inventorySourceIncomplete
		return res
	}

	if len(res.UnreadableReasons) > 0 {
		if policy.Checks.TrustConfiguredRequiredBaseline && len(policy.Checks.RequiredChecks) > 0 {
			res.Complete = true
			res.UsedConfigBaseline = true
			res.Source = inventorySourceConfiguredBaseline
		} else {
			res.Complete = false
			res.Source = inventorySourceIncomplete
			return res
		}
	} else {
		switch {
		case hasClassicProtection:
			res.Source = inventorySourceGitHubBoth
		case hasRulesetChecks:
			res.Source = inventorySourceGitHubRulesetsOnly
		default:
			res.Source = inventorySourceGitHubAdminEmpty
		}
	}

	// Build effective required inventory by merging GitHub rules, configured
	// rules, and promoted observed isRequired checks, tightening unpinned
	// Actions rules with unambiguous workflow IDs or configured pins.
	ruleSet := make(map[config.RequiredCheckRule]struct{})

	for _, r := range githubRules {
		if r.AppDatabaseID == config.GitHubActionsAppID && r.WorkflowDatabaseID == 0 {
			if pinned := configPinnedWorkflows[r.Name]; len(pinned) > 0 {
				for _, wfID := range pinned {
					tightened := r
					tightened.Type = config.CheckTypeCheckRun
					tightened.WorkflowDatabaseID = wfID
					ruleSet[tightened] = struct{}{}
				}
				continue
			}
			if wfID, ok := unambiguousWorkflowByName[r.Name]; ok {
				tightened := r
				tightened.Type = config.CheckTypeCheckRun
				tightened.WorkflowDatabaseID = wfID
				ruleSet[tightened] = struct{}{}
				continue
			}
		}
		ruleSet[r] = struct{}{}
	}

	for _, r := range policy.Checks.RequiredChecks {
		ruleSet[r] = struct{}{}
	}

	for _, obs := range observedReq {
		switch obs.Kind {
		case checkKindStatusContext:
			ruleSet[config.RequiredCheckRule{
				Name: obs.Name,
				Type: config.CheckTypeStatusContext,
			}] = struct{}{}
		case checkKindCheckRun:
			if obs.AppDatabaseID == config.GitHubActionsAppID {
				if pinned := configPinnedWorkflows[obs.Name]; len(pinned) > 0 {
					for _, wfID := range pinned {
						ruleSet[config.RequiredCheckRule{
							Name:               obs.Name,
							Type:               config.CheckTypeCheckRun,
							AppDatabaseID:      config.GitHubActionsAppID,
							WorkflowDatabaseID: wfID,
						}] = struct{}{}
					}
					continue
				}
				wfID := unambiguousWorkflowByName[obs.Name]
				ruleSet[config.RequiredCheckRule{
					Name:               obs.Name,
					Type:               config.CheckTypeCheckRun,
					AppDatabaseID:      config.GitHubActionsAppID,
					WorkflowDatabaseID: wfID,
				}] = struct{}{}
			} else {
				ruleSet[config.RequiredCheckRule{
					Name:          obs.Name,
					Type:          config.CheckTypeCheckRun,
					AppDatabaseID: obs.AppDatabaseID,
				}] = struct{}{}
			}
		}
	}

	effective := make([]config.RequiredCheckRule, 0, len(ruleSet))
	for r := range ruleSet {
		effective = append(effective, r)
	}
	sortRequiredCheckRules(effective)
	res.EffectiveRules = effective
	return res
}

func normalizeRulesetCheck(sc RulesetStatusCheck) config.RequiredCheckRule {
	if sc.IntegrationID <= 0 {
		return config.RequiredCheckRule{
			Name: sc.Context,
			Type: config.CheckTypeAny,
		}
	}
	return config.RequiredCheckRule{
		Name:          sc.Context,
		Type:          config.CheckTypeCheckRun,
		AppDatabaseID: sc.IntegrationID,
	}
}

func normalizeBranchProtectionCheck(c BranchProtectionCheck) config.RequiredCheckRule {
	if c.AppDatabaseID <= 0 {
		return config.RequiredCheckRule{
			Name: c.Context,
			Type: config.CheckTypeAny,
		}
	}
	return config.RequiredCheckRule{
		Name:          c.Context,
		Type:          config.CheckTypeCheckRun,
		AppDatabaseID: c.AppDatabaseID,
	}
}

func isCoveredByRules(obs observedRequiredCheck, rules []config.RequiredCheckRule) bool {
	for _, r := range rules {
		if r.Name != obs.Name {
			continue
		}
		switch r.Type {
		case config.CheckTypeAny:
			if r.AppDatabaseID == 0 {
				return true
			}
			if obs.Kind == checkKindCheckRun && obs.AppDatabaseID == r.AppDatabaseID {
				if r.WorkflowDatabaseID == 0 || obs.WorkflowDatabaseID == r.WorkflowDatabaseID {
					return true
				}
			}
		case config.CheckTypeStatusContext:
			if obs.Kind == checkKindStatusContext {
				return true
			}
		case config.CheckTypeCheckRun:
			if obs.Kind == checkKindCheckRun {
				if r.AppDatabaseID == 0 || obs.AppDatabaseID == r.AppDatabaseID {
					if r.WorkflowDatabaseID == 0 || obs.WorkflowDatabaseID == r.WorkflowDatabaseID {
						return true
					}
				}
			}
		}
	}
	return false
}

func sortRequiredCheckRules(rules []config.RequiredCheckRule) {
	sort.Slice(rules, func(i, j int) bool {
		if rules[i].Name != rules[j].Name {
			return rules[i].Name < rules[j].Name
		}
		if rules[i].Type != rules[j].Type {
			return rules[i].Type < rules[j].Type
		}
		if rules[i].AppDatabaseID != rules[j].AppDatabaseID {
			return rules[i].AppDatabaseID < rules[j].AppDatabaseID
		}
		return rules[i].WorkflowDatabaseID < rules[j].WorkflowDatabaseID
	})
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
