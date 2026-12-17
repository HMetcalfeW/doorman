package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// EffectivePolicy is the immutable, tightening-only merge of user configuration
// and optional repository .doorman.json for a specific host and base commit.
type EffectivePolicy struct {
	Host                  string       `json:"host"`
	BaseRefOID            string       `json:"base_ref_oid"`
	UserConfigSHA256      string       `json:"user_config_sha256"`
	RepoConfigPresent     bool         `json:"repo_config_present"`
	GraceAfterPushSeconds int64        `json:"grace_after_push_seconds"`
	SettleWindowSeconds   int64        `json:"settle_window_seconds"`
	Poll                  PollConfig   `json:"poll"`
	Policy                PolicyConfig `json:"policy"`
	Notify                NotifyConfig `json:"notify"`
	HostPolicy            HostPolicy   `json:"host_policy"`
	ActiveOverrides       []string     `json:"active_overrides"`
	PolicyDigest          string       `json:"policy_digest"`
}

// MergeEffective combines user configuration with an optional repository config
// under tightening-only rules, computing a deterministic PolicyDigest and sorted
// ActiveOverrides list.
func MergeEffective(user UserConfig, userConfigSHA256 string, host string, baseRefOID string, repo *RepoConfig) (EffectivePolicy, error) {
	if host != DefaultHost {
		return EffectivePolicy{}, fmt.Errorf("%w: unsupported host %q", ErrInvalidConfig, host)
	}
	if !isLowerHex(baseRefOID, 40) {
		return EffectivePolicy{}, fmt.Errorf("%w: invalid base_ref_oid", ErrInvalidConfig)
	}
	if !isLowerHex(userConfigSHA256, 64) {
		return EffectivePolicy{}, fmt.Errorf("%w: invalid user_config_sha256", ErrInvalidConfig)
	}
	userHost, ok := user.Hosts[host]
	if !ok {
		return EffectivePolicy{}, fmt.Errorf("%w: missing host policy for %q", ErrInvalidConfig, host)
	}
	if err := validateHostPolicyCrossField(userHost); err != nil {
		return EffectivePolicy{}, err
	}
	if userHost.Threads.OutdatedPolicy != OutdatedBlock && userHost.Threads.OutdatedPolicy != OutdatedIgnore {
		return EffectivePolicy{}, fmt.Errorf("%w: invalid user threads.outdated_policy %q", ErrInvalidConfig, userHost.Threads.OutdatedPolicy)
	}

	eff := cloneHostPolicy(userHost)
	if repo != nil {
		if repo.Threads.OutdatedPolicy != "" &&
			repo.Threads.OutdatedPolicy != OutdatedBlock &&
			repo.Threads.OutdatedPolicy != OutdatedIgnore {
			return EffectivePolicy{}, fmt.Errorf("%w: invalid repo threads.outdated_policy %q", ErrInvalidConfig, repo.Threads.OutdatedPolicy)
		}
		var err error
		if eff.Checks.RequiredChecks, err = mergeRequiredChecks(eff.Checks.RequiredChecks, repo.Checks.RequiredChecks); err != nil {
			return EffectivePolicy{}, err
		}
		if eff.Threads.OutdatedPolicy == OutdatedBlock || repo.Threads.OutdatedPolicy == OutdatedBlock {
			eff.Threads.OutdatedPolicy = OutdatedBlock
		} else {
			eff.Threads.OutdatedPolicy = OutdatedIgnore
		}
		if eff.Reviewers, err = mergeReviewers(eff.Reviewers, repo.Reviewers, eff.AllowPRWorkflowReviewer); err != nil {
			return EffectivePolicy{}, err
		}
	} else {
		sortRequiredChecks(eff.Checks.RequiredChecks)
		sortReviewers(eff.Reviewers)
	}

	sort.Strings(eff.AllowedBaseBranches)
	sort.Strings(eff.MergeSignal.Labels)
	sortActorRefs(eff.MergeSignal.AllowedActors)

	overrides := collectActiveOverrides(user.GraceAfterPushSeconds, user.SettleWindowSeconds, user.Policy, eff)

	result := EffectivePolicy{
		Host:                  host,
		BaseRefOID:            baseRefOID,
		UserConfigSHA256:      userConfigSHA256,
		RepoConfigPresent:     repo != nil,
		GraceAfterPushSeconds: user.GraceAfterPushSeconds,
		SettleWindowSeconds:   user.SettleWindowSeconds,
		Poll:                  user.Poll,
		Policy:                user.Policy,
		Notify:                user.Notify,
		HostPolicy:            eff,
		ActiveOverrides:       overrides,
	}

	digest, err := computePolicyDigest(result)
	if err != nil {
		return EffectivePolicy{}, err
	}
	result.PolicyDigest = digest
	return result, nil
}

func mergeRequiredChecks(userRules, repoRules []RequiredCheckRule) ([]RequiredCheckRule, error) {
	byName := make(map[string][]RequiredCheckRule, len(userRules))
	union := make(map[RequiredCheckRule]struct{}, len(userRules)+len(repoRules))

	for _, u := range userRules {
		byName[u.Name] = append(byName[u.Name], u)
		union[u] = struct{}{}
	}

	for _, r := range repoRules {
		for _, u := range byName[r.Name] {
			if err := checkRuleNotLoosened(u, r); err != nil {
				return nil, err
			}
		}
		union[r] = struct{}{}
	}

	merged := make([]RequiredCheckRule, 0, len(union))
	for rule := range union {
		merged = append(merged, rule)
	}
	sortRequiredChecks(merged)
	return merged, nil
}

func checkRuleNotLoosened(userRule, repoRule RequiredCheckRule) error {
	if userRule.Type != CheckTypeAny && repoRule.Type != userRule.Type {
		return fmt.Errorf("%w: %w: required_checks %q loosens pinned type %q to %q",
			ErrInvalidConfig, ErrPolicyLoosening, repoRule.Name, userRule.Type, repoRule.Type)
	}
	if userRule.AppDatabaseID > 0 && repoRule.AppDatabaseID != userRule.AppDatabaseID {
		return fmt.Errorf("%w: %w: required_checks %q loosens pinned app_database_id %d to %d",
			ErrInvalidConfig, ErrPolicyLoosening, repoRule.Name, userRule.AppDatabaseID, repoRule.AppDatabaseID)
	}
	if userRule.WorkflowDatabaseID > 0 && repoRule.WorkflowDatabaseID != userRule.WorkflowDatabaseID {
		return fmt.Errorf("%w: %w: required_checks %q loosens pinned workflow_database_id %d to %d",
			ErrInvalidConfig, ErrPolicyLoosening, repoRule.Name, userRule.WorkflowDatabaseID, repoRule.WorkflowDatabaseID)
	}
	return nil
}

func mergeReviewers(userReviewers, repoReviewers []ReviewerRule, allowPRWorkflow bool) ([]ReviewerRule, error) {
	seen := make(map[string]struct{}, len(userReviewers)+len(repoReviewers))
	merged := make([]ReviewerRule, 0, len(userReviewers)+len(repoReviewers))

	for _, u := range userReviewers {
		seen[u.Name] = struct{}{}
		merged = append(merged, u)
	}

	for _, r := range repoReviewers {
		if _, exists := seen[r.Name]; exists {
			return nil, fmt.Errorf("%w: %w: repo reviewer %q conflicts with existing reviewer name",
				ErrInvalidConfig, ErrPolicyLoosening, r.Name)
		}
		if r.IsGitHubActionsWorkflow() && !allowPRWorkflow {
			return nil, fmt.Errorf("%w: repo reviewer %q uses GitHub Actions without user allow_pr_workflow_reviewer",
				ErrInvalidConfig, r.Name)
		}
		seen[r.Name] = struct{}{}
		merged = append(merged, r)
	}

	sortReviewers(merged)
	return merged, nil
}

func collectActiveOverrides(graceAfterPushSeconds, settleWindowSeconds int64, policy PolicyConfig, hp HostPolicy) []string {
	overrides := make([]string, 0)
	if graceAfterPushSeconds == 0 {
		overrides = append(overrides, "grace_after_push_seconds=0")
	}
	if settleWindowSeconds == 0 {
		overrides = append(overrides, "settle_window_seconds=0")
	}
	if policy.AllowHeadConfigDiff {
		overrides = append(overrides, "policy.allow_head_config_diff")
	}
	if hp.Checks.AllowEmpty {
		overrides = append(overrides, "checks.allow_empty")
	}
	if hp.Checks.RequiredOnly {
		overrides = append(overrides, "checks.required_only")
	}
	if hp.Checks.AllowNonRequiredFail {
		overrides = append(overrides, "checks.allow_non_required_fail")
	}
	if hp.Checks.TrustConfiguredRequiredBaseline {
		overrides = append(overrides, "checks.trust_configured_required_baseline")
	}
	if hp.AllowPRWorkflowReviewer {
		overrides = append(overrides, "allow_pr_workflow_reviewer")
	}
	if hp.Threads.OutdatedPolicy == OutdatedIgnore {
		overrides = append(overrides, "threads.outdated_policy=ignore")
	}
	if hp.MergeSignal.AllowAdvisoryLabel {
		overrides = append(overrides, "merge_signal.allow_advisory_label")
	}
	sort.Strings(overrides)
	return overrides
}

func computePolicyDigest(eff EffectivePolicy) (string, error) {
	eff.PolicyDigest = ""
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(eff); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func cloneHostPolicy(src HostPolicy) HostPolicy {
	dst := src
	dst.AllowedBaseBranches = append([]string{}, src.AllowedBaseBranches...)
	dst.Checks.RequiredChecks = append([]RequiredCheckRule{}, src.Checks.RequiredChecks...)
	dst.Reviewers = append([]ReviewerRule{}, src.Reviewers...)
	dst.MergeSignal.Labels = append([]string{}, src.MergeSignal.Labels...)
	dst.MergeSignal.AllowedActors = append([]ActorRef{}, src.MergeSignal.AllowedActors...)
	return dst
}

func sortRequiredChecks(rules []RequiredCheckRule) {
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

func sortReviewers(reviewers []ReviewerRule) {
	sort.Slice(reviewers, func(i, j int) bool {
		return reviewers[i].Name < reviewers[j].Name
	})
}

func sortActorRefs(actors []ActorRef) {
	sort.Slice(actors, func(i, j int) bool {
		if actors[i].ActorType != actors[j].ActorType {
			return actors[i].ActorType < actors[j].ActorType
		}
		return actors[i].DatabaseID < actors[j].DatabaseID
	})
}

func isLowerHex(s string, exactLen int) bool {
	if len(s) != exactLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}
