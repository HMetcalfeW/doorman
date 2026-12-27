// Package config parses, validates, loads, and merges doorman user and
// repository policy configurations using strict RFC 8259 JSON parsing.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	SchemaVersion          = "doorman.config.v1"
	MaxConfigBytes         = 65536
	DefaultHost            = "github.com"
	GitHubActionsAppID     = int64(15368)
	GitHubActionsBotUserID = int64(41898282)
	MaxExternalSocketBytes = 103
	MaxBranchNameLength    = 128
)

var (
	// ErrInvalidConfig is wrapped by all configuration schema and validation errors.
	ErrInvalidConfig = errors.New("invalid config")
	// ErrUnknownField indicates an object contained an unlisted key.
	ErrUnknownField = errors.New("unknown config field")
	// ErrPathOutsideConfigDir indicates an explicit config path escaped the config directory.
	ErrPathOutsideConfigDir = errors.New("config path outside config directory")
	// ErrPolicyLoosening indicates a repository config attempted to weaken user policy.
	ErrPolicyLoosening = errors.New("repository config loosens user policy")
)

// CheckType restricts how a required check rule matches GitHub check contexts.
type CheckType string

const (
	CheckTypeAny           CheckType = "any"
	CheckTypeCheckRun      CheckType = "check_run"
	CheckTypeStatusContext CheckType = "status_context"
)

// OutdatedPolicy controls whether unresolved outdated review threads block readiness.
type OutdatedPolicy string

const (
	OutdatedBlock  OutdatedPolicy = "block"
	OutdatedIgnore OutdatedPolicy = "ignore"
)

// ReviewerMode identifies how a configured reviewer reports its verdict.
type ReviewerMode string

const (
	ReviewerModeFormalReview ReviewerMode = "formal_review"
	ReviewerModeCheckRun     ReviewerMode = "check_run"
	ReviewerModeCommentScore ReviewerMode = "comment_score"
)

// ActorType identifies a GitHub actor principal kind.
type ActorType string

const (
	ActorTypeUser ActorType = "User"
	ActorTypeBot  ActorType = "Bot"
)

// MergeSignalMode controls what explicit human/bot signal gates merge readiness.
type MergeSignalMode string

const (
	MergeSignalNone     MergeSignalMode = "none"
	MergeSignalApproval MergeSignalMode = "approval"
	MergeSignalLabel    MergeSignalMode = "label"
)

// PollConfig holds polling cadence and error backoff settings.
type PollConfig struct {
	MinIntervalSeconds     int64 `json:"min_interval_seconds"`
	BackoffAfterUnchanged  int64 `json:"backoff_after_unchanged"`
	BackoffIntervalSeconds int64 `json:"backoff_interval_seconds"`
	MaxIntervalSeconds     int64 `json:"max_interval_seconds"`
	MaxConsecutiveErrors   int64 `json:"max_consecutive_errors"`
}

// PolicyConfig holds global repository-policy handling flags.
type PolicyConfig struct {
	AllowHeadConfigDiff bool `json:"allow_head_config_diff"`
}

// NotifyConfig holds local notification bus settings.
type NotifyConfig struct {
	ExternalSocket string `json:"external_socket"`
}

// EventsConfig controls GitHub event wake-ups.
type EventsConfig struct {
	Enabled bool `json:"enabled"`
}

// RequiredCheckRule identifies one required CI check or commit status context.
type RequiredCheckRule struct {
	Name               string    `json:"name"`
	Type               CheckType `json:"type"`
	AppDatabaseID      int64     `json:"app_database_id"`
	WorkflowDatabaseID int64     `json:"workflow_database_id"`
}

// ChecksPolicy configures check-suite and status-context gating for a host.
type ChecksPolicy struct {
	AllowEmpty                      bool                `json:"allow_empty"`
	RequiredOnly                    bool                `json:"required_only"`
	AllowNonRequiredFail            bool                `json:"allow_non_required_fail"`
	FailFastReview                  bool                `json:"fail_fast_review"`
	FailFastMerge                   bool                `json:"fail_fast_merge"`
	TrustConfiguredRequiredBaseline bool                `json:"trust_configured_required_baseline"`
	RequiredChecks                  []RequiredCheckRule `json:"required_checks"`
}

// ThreadsPolicy configures review thread resolution gating.
type ThreadsPolicy struct {
	OutdatedPolicy OutdatedPolicy `json:"outdated_policy"`
}

// ReviewerRule configures one named review gate.
type ReviewerRule struct {
	Name               string       `json:"name"`
	Mode               ReviewerMode `json:"mode"`
	ActorType          ActorType    `json:"actor_type,omitempty"`
	DatabaseID         int64        `json:"database_id,omitempty"`
	AppDatabaseID      int64        `json:"app_database_id,omitempty"`
	CheckName          string       `json:"check_name,omitempty"`
	WorkflowDatabaseID int64        `json:"workflow_database_id,omitempty"`
	ScoreBlockRegex    string       `json:"score_block_regex,omitempty"`
	MinScore           float64      `json:"min_score,omitempty"`
	PendingBlockRegex  string       `json:"pending_block_regex,omitempty"`
}

// IsGitHubActionsWorkflow reports whether the reviewer relies on GitHub Actions
// workflow execution or github-actions[bot], which is advisory for PR heads.
func (r ReviewerRule) IsGitHubActionsWorkflow() bool {
	if r.Mode == ReviewerModeCheckRun {
		return r.AppDatabaseID == GitHubActionsAppID
	}
	return r.ActorType == ActorTypeBot && r.DatabaseID == GitHubActionsBotUserID
}

// ActorRef identifies a specific GitHub user or bot by immutable database ID.
type ActorRef struct {
	ActorType  ActorType `json:"actor_type"`
	DatabaseID int64     `json:"database_id"`
}

// IsGitHubActionsBot reports whether a identifies github-actions[bot].
func (a ActorRef) IsGitHubActionsBot() bool {
	return a.ActorType == ActorTypeBot && a.DatabaseID == GitHubActionsBotUserID
}

// MergeSignalPolicy configures the optional merge-ready authorization signal.
type MergeSignalPolicy struct {
	Mode               MergeSignalMode `json:"mode"`
	AllowAdvisoryLabel bool            `json:"allow_advisory_label"`
	Labels             []string        `json:"labels"`
	AllowedActors      []ActorRef      `json:"allowed_actors"`
}

// HostPolicy defines all policy rules scoped to one GitHub host.
type HostPolicy struct {
	AllowedBaseBranches     []string          `json:"allowed_base_branches"`
	Checks                  ChecksPolicy      `json:"checks"`
	AllowPRWorkflowReviewer bool              `json:"allow_pr_workflow_reviewer"`
	Threads                 ThreadsPolicy     `json:"threads"`
	Reviewers               []ReviewerRule    `json:"reviewers"`
	MergeSignal             MergeSignalPolicy `json:"merge_signal"`
}

// UserConfig is the parsed, validated user-level configuration.
type UserConfig struct {
	Schema                string                `json:"schema"`
	GraceAfterPushSeconds int64                 `json:"grace_after_push_seconds"`
	SettleWindowSeconds   int64                 `json:"settle_window_seconds"`
	Poll                  PollConfig            `json:"poll"`
	Policy                PolicyConfig          `json:"policy"`
	Notify                NotifyConfig          `json:"notify"`
	Events                EventsConfig          `json:"events"`
	Hosts                 map[string]HostPolicy `json:"hosts"`
}

// RepoChecksConfig holds the repository-allowed subset of check rules.
type RepoChecksConfig struct {
	RequiredChecks []RequiredCheckRule `json:"required_checks"`
}

// RepoThreadsConfig holds the repository-allowed subset of thread rules.
type RepoThreadsConfig struct {
	OutdatedPolicy OutdatedPolicy `json:"outdated_policy,omitempty"`
}

// RepoConfig is the parsed, validated repository .doorman.json configuration.
type RepoConfig struct {
	Schema    string            `json:"schema"`
	Checks    RepoChecksConfig  `json:"checks"`
	Threads   RepoThreadsConfig `json:"threads"`
	Reviewers []ReviewerRule    `json:"reviewers"`
}

// DefaultHostPolicy returns the fail-closed default HostPolicy for github.com.
func DefaultHostPolicy() HostPolicy {
	return HostPolicy{
		AllowedBaseBranches: []string{"main"},
		Checks: ChecksPolicy{
			FailFastMerge:  true,
			RequiredChecks: []RequiredCheckRule{},
		},
		Threads: ThreadsPolicy{
			OutdatedPolicy: OutdatedBlock,
		},
		Reviewers: []ReviewerRule{},
		MergeSignal: MergeSignalPolicy{
			Mode:          MergeSignalNone,
			Labels:        []string{},
			AllowedActors: []ActorRef{},
		},
	}
}

// DefaultUserConfig returns the fail-closed default UserConfig.
func DefaultUserConfig() UserConfig {
	return UserConfig{
		Schema:                SchemaVersion,
		GraceAfterPushSeconds: 45,
		SettleWindowSeconds:   15,
		Poll: PollConfig{
			MinIntervalSeconds:     30,
			BackoffAfterUnchanged:  5,
			BackoffIntervalSeconds: 60,
			MaxIntervalSeconds:     90,
			MaxConsecutiveErrors:   6,
		},
		Events: EventsConfig{Enabled: true},
		Hosts: map[string]HostPolicy{
			DefaultHost: DefaultHostPolicy(),
		},
	}
}

// DefaultConfigDir returns <homeDir>/.config/doorman.
func DefaultConfigDir(homeDir string) string {
	return filepath.Join(homeDir, ".config", "doorman")
}

// DefaultUserConfigPath returns <homeDir>/.config/doorman/config.json.
func DefaultUserConfigPath(homeDir string) string {
	return filepath.Join(DefaultConfigDir(homeDir), "config.json")
}

// ResolveDefaultConfigDir resolves the default config directory using os.UserHomeDir.
func ResolveDefaultConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return DefaultConfigDir(home), nil
}

// LoadUserConfig loads and parses the user configuration file bounded to
// MaxConfigBytes without following symlinks, returning the parsed config and
// lowercase SHA-256 hex digest of the loaded file bytes.
func LoadUserConfig(homeDir string, explicitPath string) (UserConfig, string, error) {
	if homeDir == "" || !filepath.IsAbs(homeDir) {
		return UserConfig{}, "", fmt.Errorf("%w: home directory must be an absolute path", ErrInvalidConfig)
	}
	configDir := filepath.Clean(DefaultConfigDir(homeDir))

	if explicitPath == "" {
		return loadDefaultUserConfig(configDir)
	}
	return loadExplicitUserConfig(configDir, explicitPath)
}

func loadDefaultUserConfig(configDir string) (UserConfig, string, error) {
	info, err := os.Lstat(configDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultUserConfig(), sha256Hex(nil), nil
		}
		return UserConfig{}, "", err
	}
	if !info.Mode().IsDir() {
		return UserConfig{}, "", fmt.Errorf("%w: config directory is not a real directory", ErrInvalidConfig)
	}

	target := filepath.Join(configDir, "config.json")
	raw, err := strictjson.ReadRegularFileBounded(target, MaxConfigBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultUserConfig(), sha256Hex(nil), nil
		}
		return UserConfig{}, "", err
	}
	cfg, err := ParseUserConfig(raw)
	if err != nil {
		return UserConfig{}, "", err
	}
	return cfg, sha256Hex(raw), nil
}

func loadExplicitUserConfig(configDir string, explicitPath string) (UserConfig, string, error) {
	if strings.ContainsRune(explicitPath, '\x00') || !filepath.IsAbs(explicitPath) {
		return UserConfig{}, "", fmt.Errorf("%w: %w", ErrInvalidConfig, ErrPathOutsideConfigDir)
	}

	dirInfo, err := os.Lstat(configDir)
	if err != nil {
		return UserConfig{}, "", fmt.Errorf("%w: %w: %v", ErrInvalidConfig, ErrPathOutsideConfigDir, err)
	}
	if !dirInfo.Mode().IsDir() {
		return UserConfig{}, "", fmt.Errorf("%w: %w: config directory is not a real directory", ErrInvalidConfig, ErrPathOutsideConfigDir)
	}

	realConfigDir, err := filepath.EvalSymlinks(configDir)
	if err != nil {
		return UserConfig{}, "", fmt.Errorf("%w: %w: %v", ErrInvalidConfig, ErrPathOutsideConfigDir, err)
	}
	realConfigDir = filepath.Clean(realConfigDir)

	cleanExplicit := filepath.Clean(explicitPath)
	base := filepath.Base(cleanExplicit)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return UserConfig{}, "", fmt.Errorf("%w: %w", ErrInvalidConfig, ErrPathOutsideConfigDir)
	}
	parent := filepath.Dir(cleanExplicit)
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return UserConfig{}, "", fmt.Errorf("%w: %w: %v", ErrInvalidConfig, ErrPathOutsideConfigDir, err)
	}
	realParent = filepath.Clean(realParent)

	if !isWithinDir(realConfigDir, realParent) {
		return UserConfig{}, "", fmt.Errorf("%w: %w", ErrInvalidConfig, ErrPathOutsideConfigDir)
	}
	resolvedTarget := filepath.Join(realParent, base)
	if resolvedTarget == realConfigDir || !isWithinDir(realConfigDir, resolvedTarget) {
		return UserConfig{}, "", fmt.Errorf("%w: %w", ErrInvalidConfig, ErrPathOutsideConfigDir)
	}

	raw, err := strictjson.ReadRegularFileBounded(resolvedTarget, MaxConfigBytes)
	if err != nil {
		return UserConfig{}, "", err
	}
	cfg, err := ParseUserConfig(raw)
	if err != nil {
		return UserConfig{}, "", err
	}
	return cfg, sha256Hex(raw), nil
}

func isWithinDir(baseDir, candidate string) bool {
	rel, err := filepath.Rel(baseDir, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var (
	userTopAllowedKeys = keySet(
		"schema", "grace_after_push_seconds", "settle_window_seconds",
		"poll", "policy", "notify", "events", "hosts",
	)
	pollAllowedKeys = keySet(
		"min_interval_seconds", "backoff_after_unchanged",
		"backoff_interval_seconds", "max_interval_seconds",
		"max_consecutive_errors",
	)
	policyAllowedKeys = keySet("allow_head_config_diff")
	notifyAllowedKeys = keySet("external_socket")
	eventsAllowedKeys = keySet("enabled")
	hostAllowedKeys   = keySet(
		"allowed_base_branches", "checks", "allow_pr_workflow_reviewer",
		"threads", "reviewers", "merge_signal",
	)
	checksAllowedKeys = keySet(
		"allow_empty", "required_only", "allow_non_required_fail",
		"fail_fast_review", "fail_fast_merge", "trust_configured_required_baseline",
		"required_checks",
	)
	requiredCheckAllowedKeys = keySet("name", "type", "app_database_id", "workflow_database_id")
	threadsAllowedKeys       = keySet("outdated_policy")
	formalReviewerKeys       = keySet("name", "mode", "actor_type", "database_id")
	checkRunReviewerKeys     = keySet("name", "mode", "app_database_id", "check_name", "workflow_database_id")
	commentScoreReviewerKeys = keySet(
		"name", "mode", "actor_type", "database_id",
		"score_block_regex", "min_score", "pending_block_regex",
	)
	mergeSignalAllowedKeys = keySet("mode", "allow_advisory_label", "labels", "allowed_actors")
	actorRefAllowedKeys    = keySet("actor_type", "database_id")
	repoTopAllowedKeys     = keySet("schema", "checks", "threads", "reviewers")
	repoChecksAllowedKeys  = keySet("required_checks")
)

// ParseUserConfig strictly parses and validates a user config JSON payload.
func ParseUserConfig(data []byte) (UserConfig, error) {
	root, err := strictjson.Parse(data)
	if err != nil {
		return UserConfig{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	obj, ok := root.Object()
	if !ok {
		return UserConfig{}, fmt.Errorf("%w: root must be a JSON object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, userTopAllowedKeys, "user config"); err != nil {
		return UserConfig{}, err
	}
	if err := requireSchema(obj); err != nil {
		return UserConfig{}, err
	}

	cfg := DefaultUserConfig()
	if cfg.GraceAfterPushSeconds, err = optionalInt64InRange(obj, "grace_after_push_seconds", cfg.GraceAfterPushSeconds, 0, 600); err != nil {
		return UserConfig{}, err
	}
	if cfg.SettleWindowSeconds, err = optionalInt64InRange(obj, "settle_window_seconds", cfg.SettleWindowSeconds, 0, 300); err != nil {
		return UserConfig{}, err
	}
	if v, exists := obj["poll"]; exists {
		if cfg.Poll, err = parsePollConfig(v, cfg.Poll); err != nil {
			return UserConfig{}, err
		}
	}
	if v, exists := obj["policy"]; exists {
		if cfg.Policy, err = parsePolicyConfig(v); err != nil {
			return UserConfig{}, err
		}
	}
	if v, exists := obj["notify"]; exists {
		if cfg.Notify, err = parseNotifyConfig(v); err != nil {
			return UserConfig{}, err
		}
	}
	if v, exists := obj["events"]; exists {
		if cfg.Events, err = parseEventsConfig(v, cfg.Events); err != nil {
			return UserConfig{}, err
		}
	}
	if v, exists := obj["hosts"]; exists {
		if cfg.Hosts, err = parseHosts(v); err != nil {
			return UserConfig{}, err
		}
	}
	return cfg, nil
}

// ParseRepoConfig strictly parses and validates a repository .doorman.json payload.
func ParseRepoConfig(data []byte) (RepoConfig, error) {
	root, err := strictjson.Parse(data)
	if err != nil {
		return RepoConfig{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	obj, ok := root.Object()
	if !ok {
		return RepoConfig{}, fmt.Errorf("%w: root must be a JSON object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, repoTopAllowedKeys, "repo config"); err != nil {
		return RepoConfig{}, err
	}
	if err := requireSchema(obj); err != nil {
		return RepoConfig{}, err
	}

	cfg := RepoConfig{
		Schema: SchemaVersion,
		Checks: RepoChecksConfig{
			RequiredChecks: []RequiredCheckRule{},
		},
		Reviewers: []ReviewerRule{},
	}

	if v, exists := obj["checks"]; exists {
		checksObj, ok := v.Object()
		if !ok {
			return RepoConfig{}, fmt.Errorf("%w: checks must be an object", ErrInvalidConfig)
		}
		if err := checkAllowedKeys(checksObj, repoChecksAllowedKeys, "repo checks"); err != nil {
			return RepoConfig{}, err
		}
		if rcVal, ok := checksObj["required_checks"]; ok {
			rules, err := parseRequiredCheckRules(rcVal)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.Checks.RequiredChecks = rules
		}
	}

	if v, exists := obj["threads"]; exists {
		threadsObj, ok := v.Object()
		if !ok {
			return RepoConfig{}, fmt.Errorf("%w: threads must be an object", ErrInvalidConfig)
		}
		if err := checkAllowedKeys(threadsObj, threadsAllowedKeys, "repo threads"); err != nil {
			return RepoConfig{}, err
		}
		if pVal, ok := threadsObj["outdated_policy"]; ok {
			p, err := parseOutdatedPolicy(pVal)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.Threads.OutdatedPolicy = p
		}
	}

	if v, exists := obj["reviewers"]; exists {
		reviewers, err := parseReviewers(v)
		if err != nil {
			return RepoConfig{}, err
		}
		cfg.Reviewers = reviewers
	}
	return cfg, nil
}

func parsePollConfig(val strictjson.Value, base PollConfig) (PollConfig, error) {
	obj, ok := val.Object()
	if !ok {
		return PollConfig{}, fmt.Errorf("%w: poll must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, pollAllowedKeys, "poll"); err != nil {
		return PollConfig{}, err
	}

	var err error
	if base.MinIntervalSeconds, err = optionalInt64InRange(obj, "min_interval_seconds", base.MinIntervalSeconds, 15, 300); err != nil {
		return PollConfig{}, err
	}
	if base.BackoffAfterUnchanged, err = optionalInt64InRange(obj, "backoff_after_unchanged", base.BackoffAfterUnchanged, 1, 50); err != nil {
		return PollConfig{}, err
	}
	if base.BackoffIntervalSeconds, err = optionalInt64InRange(obj, "backoff_interval_seconds", base.BackoffIntervalSeconds, 30, 600); err != nil {
		return PollConfig{}, err
	}
	if base.MaxIntervalSeconds, err = optionalInt64InRange(obj, "max_interval_seconds", base.MaxIntervalSeconds, 30, 600); err != nil {
		return PollConfig{}, err
	}
	if base.MaxConsecutiveErrors, err = optionalInt64InRange(obj, "max_consecutive_errors", base.MaxConsecutiveErrors, 1, 20); err != nil {
		return PollConfig{}, err
	}
	if base.MinIntervalSeconds > base.BackoffIntervalSeconds || base.BackoffIntervalSeconds > base.MaxIntervalSeconds {
		return PollConfig{}, fmt.Errorf("%w: poll intervals must satisfy min <= backoff <= max", ErrInvalidConfig)
	}
	return base, nil
}

func parsePolicyConfig(val strictjson.Value) (PolicyConfig, error) {
	obj, ok := val.Object()
	if !ok {
		return PolicyConfig{}, fmt.Errorf("%w: policy must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, policyAllowedKeys, "policy"); err != nil {
		return PolicyConfig{}, err
	}
	allowDiff, err := optionalBool(obj, "allow_head_config_diff", false)
	if err != nil {
		return PolicyConfig{}, err
	}
	return PolicyConfig{AllowHeadConfigDiff: allowDiff}, nil
}

func parseNotifyConfig(val strictjson.Value) (NotifyConfig, error) {
	obj, ok := val.Object()
	if !ok {
		return NotifyConfig{}, fmt.Errorf("%w: notify must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, notifyAllowedKeys, "notify"); err != nil {
		return NotifyConfig{}, err
	}
	sock, err := optionalString(obj, "external_socket", "")
	if err != nil {
		return NotifyConfig{}, err
	}
	if sock != "" && !isValidSocketPath(sock) {
		return NotifyConfig{}, fmt.Errorf("%w: invalid notify.external_socket", ErrInvalidConfig)
	}
	return NotifyConfig{ExternalSocket: sock}, nil
}

func parseEventsConfig(val strictjson.Value, base EventsConfig) (EventsConfig, error) {
	obj, ok := val.Object()
	if !ok {
		return EventsConfig{}, fmt.Errorf("%w: events must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, eventsAllowedKeys, "events"); err != nil {
		return EventsConfig{}, err
	}
	enabled, err := optionalBool(obj, "enabled", base.Enabled)
	if err != nil {
		return EventsConfig{}, err
	}
	return EventsConfig{Enabled: enabled}, nil
}

func parseHosts(val strictjson.Value) (map[string]HostPolicy, error) {
	obj, ok := val.Object()
	if !ok {
		return nil, fmt.Errorf("%w: hosts must be an object", ErrInvalidConfig)
	}
	if len(obj) == 0 {
		return nil, fmt.Errorf("%w: hosts must include %q", ErrInvalidConfig, DefaultHost)
	}
	hosts := make(map[string]HostPolicy, len(obj))
	for hostKey, hostVal := range obj {
		if hostKey != DefaultHost {
			return nil, fmt.Errorf("%w: unsupported host %q", ErrInvalidConfig, hostKey)
		}
		hp, err := parseHostPolicy(hostVal)
		if err != nil {
			return nil, err
		}
		hosts[hostKey] = hp
	}
	return hosts, nil
}

func parseHostPolicy(val strictjson.Value) (HostPolicy, error) {
	obj, ok := val.Object()
	if !ok {
		return HostPolicy{}, fmt.Errorf("%w: host policy must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, hostAllowedKeys, "host policy"); err != nil {
		return HostPolicy{}, err
	}

	hp := DefaultHostPolicy()
	var err error
	if v, exists := obj["allowed_base_branches"]; exists {
		if hp.AllowedBaseBranches, err = parseBranchList(v); err != nil {
			return HostPolicy{}, err
		}
	}
	if hp.AllowPRWorkflowReviewer, err = optionalBool(obj, "allow_pr_workflow_reviewer", false); err != nil {
		return HostPolicy{}, err
	}
	if v, exists := obj["checks"]; exists {
		if hp.Checks, err = parseChecksPolicy(v, hp.Checks); err != nil {
			return HostPolicy{}, err
		}
	}
	if v, exists := obj["threads"]; exists {
		if hp.Threads, err = parseThreadsPolicy(v, hp.Threads); err != nil {
			return HostPolicy{}, err
		}
	}
	if v, exists := obj["reviewers"]; exists {
		if hp.Reviewers, err = parseReviewers(v); err != nil {
			return HostPolicy{}, err
		}
	}
	if v, exists := obj["merge_signal"]; exists {
		if hp.MergeSignal, err = parseMergeSignalPolicy(v); err != nil {
			return HostPolicy{}, err
		}
	}
	if err := validateHostPolicyCrossField(hp); err != nil {
		return HostPolicy{}, err
	}
	return hp, nil
}

func validateHostPolicyCrossField(hp HostPolicy) error {
	for _, r := range hp.Reviewers {
		if r.IsGitHubActionsWorkflow() && !hp.AllowPRWorkflowReviewer {
			return fmt.Errorf("%w: reviewer %q uses GitHub Actions without allow_pr_workflow_reviewer", ErrInvalidConfig, r.Name)
		}
	}
	for _, actor := range hp.MergeSignal.AllowedActors {
		if actor.IsGitHubActionsBot() {
			return fmt.Errorf("%w: github-actions[bot] is never permitted in merge_signal.allowed_actors", ErrInvalidConfig)
		}
	}
	return nil
}

func parseBranchList(val strictjson.Value) ([]string, error) {
	arr, ok := val.Array()
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: allowed_base_branches must be a non-empty array", ErrInvalidConfig)
	}
	out := make([]string, 0, len(arr))
	seen := make(map[string]struct{}, len(arr))
	for _, elem := range arr {
		name, ok := elem.String()
		if !ok || !isValidBranchName(name) {
			return nil, fmt.Errorf("%w: invalid base branch name", ErrInvalidConfig)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("%w: duplicate base branch %q", ErrInvalidConfig, name)
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

func parseChecksPolicy(val strictjson.Value, base ChecksPolicy) (ChecksPolicy, error) {
	obj, ok := val.Object()
	if !ok {
		return ChecksPolicy{}, fmt.Errorf("%w: checks must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, checksAllowedKeys, "checks"); err != nil {
		return ChecksPolicy{}, err
	}

	var err error
	if base.AllowEmpty, err = optionalBool(obj, "allow_empty", base.AllowEmpty); err != nil {
		return ChecksPolicy{}, err
	}
	if base.RequiredOnly, err = optionalBool(obj, "required_only", base.RequiredOnly); err != nil {
		return ChecksPolicy{}, err
	}
	if base.AllowNonRequiredFail, err = optionalBool(obj, "allow_non_required_fail", base.AllowNonRequiredFail); err != nil {
		return ChecksPolicy{}, err
	}
	if base.FailFastReview, err = optionalBool(obj, "fail_fast_review", base.FailFastReview); err != nil {
		return ChecksPolicy{}, err
	}
	if base.FailFastMerge, err = optionalBool(obj, "fail_fast_merge", base.FailFastMerge); err != nil {
		return ChecksPolicy{}, err
	}
	if base.TrustConfiguredRequiredBaseline, err = optionalBool(obj, "trust_configured_required_baseline", base.TrustConfiguredRequiredBaseline); err != nil {
		return ChecksPolicy{}, err
	}
	if v, exists := obj["required_checks"]; exists {
		if base.RequiredChecks, err = parseRequiredCheckRules(v); err != nil {
			return ChecksPolicy{}, err
		}
	}

	if base.RequiredOnly && !base.AllowNonRequiredFail {
		return ChecksPolicy{}, fmt.Errorf("%w: checks.required_only requires checks.allow_non_required_fail", ErrInvalidConfig)
	}
	if base.TrustConfiguredRequiredBaseline && len(base.RequiredChecks) == 0 {
		return ChecksPolicy{}, fmt.Errorf("%w: checks.trust_configured_required_baseline requires non-empty required_checks", ErrInvalidConfig)
	}
	return base, nil
}

func parseRequiredCheckRules(val strictjson.Value) ([]RequiredCheckRule, error) {
	arr, ok := val.Array()
	if !ok {
		return nil, fmt.Errorf("%w: required_checks must be an array", ErrInvalidConfig)
	}
	out := make([]RequiredCheckRule, 0, len(arr))
	seen := make(map[RequiredCheckRule]struct{}, len(arr))
	for _, elem := range arr {
		rule, err := parseRequiredCheckRule(elem)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rule]; dup {
			return nil, fmt.Errorf("%w: duplicate required_checks entry %q", ErrInvalidConfig, rule.Name)
		}
		seen[rule] = struct{}{}
		out = append(out, rule)
	}
	return out, nil
}

func parseRequiredCheckRule(val strictjson.Value) (RequiredCheckRule, error) {
	obj, ok := val.Object()
	if !ok {
		return RequiredCheckRule{}, fmt.Errorf("%w: required_checks element must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, requiredCheckAllowedKeys, "required_checks"); err != nil {
		return RequiredCheckRule{}, err
	}

	name, err := requiredCleanString(obj, "name")
	if err != nil {
		return RequiredCheckRule{}, err
	}
	rawType, err := optionalString(obj, "type", string(CheckTypeAny))
	if err != nil {
		return RequiredCheckRule{}, err
	}
	checkType := CheckType(rawType)
	if checkType != CheckTypeAny && checkType != CheckTypeCheckRun && checkType != CheckTypeStatusContext {
		return RequiredCheckRule{}, fmt.Errorf("%w: invalid required check type %q", ErrInvalidConfig, rawType)
	}

	appID, err := optionalInt64InRange(obj, "app_database_id", 0, 0, math.MaxInt64)
	if err != nil {
		return RequiredCheckRule{}, err
	}
	workflowID, err := optionalInt64InRange(obj, "workflow_database_id", 0, 0, math.MaxInt64)
	if err != nil {
		return RequiredCheckRule{}, err
	}
	if checkType == CheckTypeStatusContext && (appID > 0 || workflowID > 0) {
		return RequiredCheckRule{}, fmt.Errorf("%w: status_context cannot pin app_database_id or workflow_database_id", ErrInvalidConfig)
	}
	if workflowID > 0 && appID != GitHubActionsAppID {
		return RequiredCheckRule{}, fmt.Errorf("%w: workflow_database_id requires app_database_id == %d", ErrInvalidConfig, GitHubActionsAppID)
	}

	return RequiredCheckRule{
		Name:               name,
		Type:               checkType,
		AppDatabaseID:      appID,
		WorkflowDatabaseID: workflowID,
	}, nil
}

func parseThreadsPolicy(val strictjson.Value, base ThreadsPolicy) (ThreadsPolicy, error) {
	obj, ok := val.Object()
	if !ok {
		return ThreadsPolicy{}, fmt.Errorf("%w: threads must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, threadsAllowedKeys, "threads"); err != nil {
		return ThreadsPolicy{}, err
	}
	if pVal, exists := obj["outdated_policy"]; exists {
		p, err := parseOutdatedPolicy(pVal)
		if err != nil {
			return ThreadsPolicy{}, err
		}
		base.OutdatedPolicy = p
	}
	return base, nil
}

func parseOutdatedPolicy(val strictjson.Value) (OutdatedPolicy, error) {
	raw, ok := val.String()
	if !ok {
		return "", fmt.Errorf("%w: threads.outdated_policy must be a string", ErrInvalidConfig)
	}
	switch OutdatedPolicy(raw) {
	case OutdatedBlock:
		return OutdatedBlock, nil
	case OutdatedIgnore:
		return OutdatedIgnore, nil
	default:
		return "", fmt.Errorf("%w: invalid threads.outdated_policy %q", ErrInvalidConfig, raw)
	}
}

func parseReviewers(val strictjson.Value) ([]ReviewerRule, error) {
	arr, ok := val.Array()
	if !ok {
		return nil, fmt.Errorf("%w: reviewers must be an array", ErrInvalidConfig)
	}
	out := make([]ReviewerRule, 0, len(arr))
	seen := make(map[string]struct{}, len(arr))
	for _, elem := range arr {
		rule, err := parseReviewerRule(elem)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rule.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate reviewer name %q", ErrInvalidConfig, rule.Name)
		}
		seen[rule.Name] = struct{}{}
		out = append(out, rule)
	}
	return out, nil
}

func parseReviewerRule(val strictjson.Value) (ReviewerRule, error) {
	obj, ok := val.Object()
	if !ok {
		return ReviewerRule{}, fmt.Errorf("%w: reviewer entry must be an object", ErrInvalidConfig)
	}
	name, err := requiredCleanString(obj, "name")
	if err != nil {
		return ReviewerRule{}, err
	}
	rawMode, err := requiredCleanString(obj, "mode")
	if err != nil {
		return ReviewerRule{}, err
	}

	switch ReviewerMode(rawMode) {
	case ReviewerModeFormalReview:
		return parseFormalReviewer(obj, name)
	case ReviewerModeCheckRun:
		return parseCheckRunReviewer(obj, name)
	case ReviewerModeCommentScore:
		return parseCommentScoreReviewer(obj, name)
	default:
		return ReviewerRule{}, fmt.Errorf("%w: unsupported reviewer mode %q", ErrInvalidConfig, rawMode)
	}
}

func parseFormalReviewer(obj map[string]strictjson.Value, name string) (ReviewerRule, error) {
	if err := checkAllowedKeys(obj, formalReviewerKeys, "formal_review reviewer"); err != nil {
		return ReviewerRule{}, err
	}
	actorType, err := requiredActorType(obj)
	if err != nil {
		return ReviewerRule{}, err
	}
	dbID, err := requiredPositiveInt64(obj, "database_id")
	if err != nil {
		return ReviewerRule{}, err
	}
	return ReviewerRule{
		Name:       name,
		Mode:       ReviewerModeFormalReview,
		ActorType:  actorType,
		DatabaseID: dbID,
	}, nil
}

func parseCheckRunReviewer(obj map[string]strictjson.Value, name string) (ReviewerRule, error) {
	if err := checkAllowedKeys(obj, checkRunReviewerKeys, "check_run reviewer"); err != nil {
		return ReviewerRule{}, err
	}
	appID, err := requiredPositiveInt64(obj, "app_database_id")
	if err != nil {
		return ReviewerRule{}, err
	}
	checkName, err := requiredCleanString(obj, "check_name")
	if err != nil {
		return ReviewerRule{}, err
	}
	workflowID, err := optionalInt64InRange(obj, "workflow_database_id", 0, 0, math.MaxInt64)
	if err != nil {
		return ReviewerRule{}, err
	}
	if workflowID > 0 && appID != GitHubActionsAppID {
		return ReviewerRule{}, fmt.Errorf("%w: reviewer workflow_database_id requires app_database_id == %d", ErrInvalidConfig, GitHubActionsAppID)
	}
	return ReviewerRule{
		Name:               name,
		Mode:               ReviewerModeCheckRun,
		AppDatabaseID:      appID,
		CheckName:          checkName,
		WorkflowDatabaseID: workflowID,
	}, nil
}

func parseCommentScoreReviewer(obj map[string]strictjson.Value, name string) (ReviewerRule, error) {
	if err := checkAllowedKeys(obj, commentScoreReviewerKeys, "comment_score reviewer"); err != nil {
		return ReviewerRule{}, err
	}
	actorType, err := requiredActorType(obj)
	if err != nil {
		return ReviewerRule{}, err
	}
	dbID, err := requiredPositiveInt64(obj, "database_id")
	if err != nil {
		return ReviewerRule{}, err
	}
	scoreRegex, err := requiredNonEmptyRawString(obj, "score_block_regex")
	if err != nil {
		return ReviewerRule{}, err
	}
	if err := validateNamedRegex(scoreRegex, "sha", "score"); err != nil {
		return ReviewerRule{}, fmt.Errorf("%w: score_block_regex: %v", ErrInvalidConfig, err)
	}
	minScoreVal, exists := obj["min_score"]
	if !exists {
		return ReviewerRule{}, fmt.Errorf("%w: missing min_score", ErrInvalidConfig)
	}
	minScore, ok := minScoreVal.Float64()
	if !ok {
		return ReviewerRule{}, fmt.Errorf("%w: min_score must be a finite number", ErrInvalidConfig)
	}
	if minScore == 0 {
		minScore = 0
	}
	pendingRegex, err := optionalString(obj, "pending_block_regex", "")
	if err != nil {
		return ReviewerRule{}, err
	}
	if pendingRegex != "" {
		if err := validateNamedRegex(pendingRegex, "sha"); err != nil {
			return ReviewerRule{}, fmt.Errorf("%w: pending_block_regex: %v", ErrInvalidConfig, err)
		}
	}

	return ReviewerRule{
		Name:              name,
		Mode:              ReviewerModeCommentScore,
		ActorType:         actorType,
		DatabaseID:        dbID,
		ScoreBlockRegex:   scoreRegex,
		MinScore:          minScore,
		PendingBlockRegex: pendingRegex,
	}, nil
}

func parseMergeSignalPolicy(val strictjson.Value) (MergeSignalPolicy, error) {
	obj, ok := val.Object()
	if !ok {
		return MergeSignalPolicy{}, fmt.Errorf("%w: merge_signal must be an object", ErrInvalidConfig)
	}
	if err := checkAllowedKeys(obj, mergeSignalAllowedKeys, "merge_signal"); err != nil {
		return MergeSignalPolicy{}, err
	}

	rawMode, err := optionalString(obj, "mode", string(MergeSignalNone))
	if err != nil {
		return MergeSignalPolicy{}, err
	}
	mode := MergeSignalMode(rawMode)
	if mode != MergeSignalNone && mode != MergeSignalApproval && mode != MergeSignalLabel {
		return MergeSignalPolicy{}, fmt.Errorf("%w: invalid merge_signal.mode %q", ErrInvalidConfig, rawMode)
	}
	allowAdvisory, err := optionalBool(obj, "allow_advisory_label", false)
	if err != nil {
		return MergeSignalPolicy{}, err
	}

	labels := []string{}
	if v, exists := obj["labels"]; exists {
		labels, err = parseLabelList(v)
		if err != nil {
			return MergeSignalPolicy{}, err
		}
	}
	actors := []ActorRef{}
	if v, exists := obj["allowed_actors"]; exists {
		actors, err = parseActorRefList(v)
		if err != nil {
			return MergeSignalPolicy{}, err
		}
	}

	for _, actor := range actors {
		if actor.IsGitHubActionsBot() {
			return MergeSignalPolicy{}, fmt.Errorf("%w: github-actions[bot] is never permitted in merge_signal.allowed_actors", ErrInvalidConfig)
		}
	}
	if mode == MergeSignalLabel && (!allowAdvisory || len(labels) == 0 || len(actors) == 0) {
		return MergeSignalPolicy{}, fmt.Errorf("%w: merge_signal label mode requires allow_advisory_label, labels, and allowed_actors", ErrInvalidConfig)
	}
	if mode == MergeSignalApproval && len(actors) == 0 {
		return MergeSignalPolicy{}, fmt.Errorf("%w: merge_signal approval mode requires allowed_actors", ErrInvalidConfig)
	}

	return MergeSignalPolicy{
		Mode:               mode,
		AllowAdvisoryLabel: allowAdvisory,
		Labels:             labels,
		AllowedActors:      actors,
	}, nil
}

func parseLabelList(val strictjson.Value) ([]string, error) {
	arr, ok := val.Array()
	if !ok {
		return nil, fmt.Errorf("%w: merge_signal.labels must be an array", ErrInvalidConfig)
	}
	out := make([]string, 0, len(arr))
	seen := make(map[string]struct{}, len(arr))
	for _, elem := range arr {
		s, ok := elem.String()
		if !ok || !isCleanNonEmpty(s) {
			return nil, fmt.Errorf("%w: invalid merge_signal label", ErrInvalidConfig)
		}
		if _, dup := seen[s]; dup {
			return nil, fmt.Errorf("%w: duplicate merge_signal label %q", ErrInvalidConfig, s)
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

func parseActorRefList(val strictjson.Value) ([]ActorRef, error) {
	arr, ok := val.Array()
	if !ok {
		return nil, fmt.Errorf("%w: merge_signal.allowed_actors must be an array", ErrInvalidConfig)
	}
	out := make([]ActorRef, 0, len(arr))
	seen := make(map[ActorRef]struct{}, len(arr))
	for _, elem := range arr {
		obj, ok := elem.Object()
		if !ok {
			return nil, fmt.Errorf("%w: allowed_actors entry must be an object", ErrInvalidConfig)
		}
		if err := checkAllowedKeys(obj, actorRefAllowedKeys, "allowed_actors"); err != nil {
			return nil, err
		}
		actorType, err := requiredActorType(obj)
		if err != nil {
			return nil, err
		}
		dbID, err := requiredPositiveInt64(obj, "database_id")
		if err != nil {
			return nil, err
		}
		ref := ActorRef{ActorType: actorType, DatabaseID: dbID}
		if _, dup := seen[ref]; dup {
			return nil, fmt.Errorf("%w: duplicate allowed_actors entry", ErrInvalidConfig)
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	return out, nil
}

func requireSchema(obj map[string]strictjson.Value) error {
	val, exists := obj["schema"]
	if !exists {
		return fmt.Errorf("%w: missing required schema field", ErrInvalidConfig)
	}
	s, ok := val.String()
	if !ok || s != SchemaVersion {
		return fmt.Errorf("%w: unsupported schema %q", ErrInvalidConfig, s)
	}
	return nil
}

func checkAllowedKeys(obj map[string]strictjson.Value, allowed map[string]struct{}, scope string) error {
	for key := range obj {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("%w: %w %q in %s", ErrInvalidConfig, ErrUnknownField, key, scope)
		}
	}
	return nil
}

func keySet(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func optionalInt64InRange(obj map[string]strictjson.Value, key string, def, minVal, maxVal int64) (int64, error) {
	v, exists := obj[key]
	if !exists {
		return def, nil
	}
	iv, ok := v.Int64()
	if !ok {
		return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidConfig, key)
	}
	if iv < minVal || iv > maxVal {
		return 0, fmt.Errorf("%w: %s=%d out of range [%d..%d]", ErrInvalidConfig, key, iv, minVal, maxVal)
	}
	return iv, nil
}

func requiredPositiveInt64(obj map[string]strictjson.Value, key string) (int64, error) {
	v, exists := obj[key]
	if !exists {
		return 0, fmt.Errorf("%w: missing %s", ErrInvalidConfig, key)
	}
	iv, ok := v.Int64()
	if !ok || iv <= 0 {
		return 0, fmt.Errorf("%w: %s must be a positive integer", ErrInvalidConfig, key)
	}
	return iv, nil
}

func optionalBool(obj map[string]strictjson.Value, key string, def bool) (bool, error) {
	v, exists := obj[key]
	if !exists {
		return def, nil
	}
	b, ok := v.Bool()
	if !ok {
		return false, fmt.Errorf("%w: %s must be a boolean", ErrInvalidConfig, key)
	}
	return b, nil
}

func optionalString(obj map[string]strictjson.Value, key string, def string) (string, error) {
	v, exists := obj[key]
	if !exists {
		return def, nil
	}
	s, ok := v.String()
	if !ok {
		return "", fmt.Errorf("%w: %s must be a string", ErrInvalidConfig, key)
	}
	return s, nil
}

func requiredCleanString(obj map[string]strictjson.Value, key string) (string, error) {
	v, exists := obj[key]
	if !exists {
		return "", fmt.Errorf("%w: missing %s", ErrInvalidConfig, key)
	}
	s, ok := v.String()
	if !ok || !isCleanNonEmpty(s) {
		return "", fmt.Errorf("%w: %s must be a non-empty string without control characters", ErrInvalidConfig, key)
	}
	return s, nil
}

func requiredNonEmptyRawString(obj map[string]strictjson.Value, key string) (string, error) {
	v, exists := obj[key]
	if !exists {
		return "", fmt.Errorf("%w: missing %s", ErrInvalidConfig, key)
	}
	s, ok := v.String()
	if !ok || s == "" {
		return "", fmt.Errorf("%w: %s must be a non-empty string", ErrInvalidConfig, key)
	}
	return s, nil
}

func requiredActorType(obj map[string]strictjson.Value) (ActorType, error) {
	raw, err := requiredCleanString(obj, "actor_type")
	if err != nil {
		return "", err
	}
	at := ActorType(raw)
	if at != ActorTypeUser && at != ActorTypeBot {
		return "", fmt.Errorf("%w: invalid actor_type %q", ErrInvalidConfig, raw)
	}
	return at, nil
}

func validateNamedRegex(pattern string, groups ...string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	counts := make(map[string]int)
	for _, name := range re.SubexpNames() {
		if name != "" {
			counts[name]++
		}
	}
	for _, g := range groups {
		switch counts[g] {
		case 0:
			return fmt.Errorf("missing named capture group %q", g)
		case 1:
			continue
		default:
			return fmt.Errorf("duplicate named capture group %q", g)
		}
	}
	return nil
}

func isValidSocketPath(s string) bool {
	if len(s) == 0 || len(s) > MaxExternalSocketBytes || s[0] != '/' {
		return false
	}
	return !hasForbiddenControl(s)
}

func isValidBranchName(s string) bool {
	if len(s) < 1 || len(s) > MaxBranchNameLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		alnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !alnum && b != '.' && b != '_' && b != '/' && b != '-' {
			return false
		}
	}
	return true
}

func isCleanNonEmpty(s string) bool {
	return strings.TrimSpace(s) != "" && !hasForbiddenControl(s)
}

func hasForbiddenControl(s string) bool {
	for _, r := range s {
		if r <= 0x001F || (r >= 0x007F && r <= 0x009F) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}
