package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	testBaseOID  = "1111111111111111111111111111111111111111"
	testBaseOID2 = "2222222222222222222222222222222222222222"
	testUserSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testUserSHA2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParseUserConfigDefaultsAndFullValid(t *testing.T) {
	t.Parallel()

	minimal, err := ParseUserConfig([]byte(`{"schema":"doorman.config.v1"}`))
	if err != nil {
		t.Fatalf("ParseUserConfig minimal failed: %v", err)
	}
	if !reflect.DeepEqual(minimal, DefaultUserConfig()) {
		t.Fatalf("minimal user config mismatch:\ngot:  %+v\nwant: %+v", minimal, DefaultUserConfig())
	}

	sock103 := "/" + strings.Repeat("s", MaxExternalSocketBytes-1)
	fullJSON := `{
		"schema": "doorman.config.v1",
		"grace_after_push_seconds": 0,
		"settle_window_seconds": 300,
		"poll": {
			"min_interval_seconds": 15,
			"backoff_after_unchanged": 1,
			"backoff_interval_seconds": 30,
			"max_interval_seconds": 600,
			"max_consecutive_errors": 20
		},
		"policy": {
			"allow_head_config_diff": true
		},
		"notify": {
			"external_socket": "` + sock103 + `"
		},
		"hosts": {
			"github.com": {
				"allowed_base_branches": ["main", "release/v1.0_rc-1"],
				"allow_pr_workflow_reviewer": true,
				"checks": {
					"allow_empty": true,
					"required_only": true,
					"allow_non_required_fail": true,
					"fail_fast_review": true,
					"fail_fast_merge": false,
					"trust_configured_required_baseline": true,
					"required_checks": [
						{"name": "CI", "type": "check_run", "app_database_id": 15368, "workflow_database_id": 1001},
						{"name": "legacy/status", "type": "status_context"},
						{"name": "any-check"}
					]
				},
				"threads": {
					"outdated_policy": "ignore"
				},
				"reviewers": [
					{"name": "human", "mode": "formal_review", "actor_type": "User", "database_id": 1001},
					{"name": "gha_formal", "mode": "formal_review", "actor_type": "Bot", "database_id": 41898282},
					{"name": "gha_check", "mode": "check_run", "app_database_id": 15368, "check_name": "Review", "workflow_database_id": 2002},
					{"name": "score_bot", "mode": "comment_score", "actor_type": "Bot", "database_id": 41898282, "score_block_regex": "sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9.]+)", "min_score": -0.0, "pending_block_regex": "pending=(?P<sha>[0-9a-f]{40})"}
				],
				"merge_signal": {
					"mode": "label",
					"allow_advisory_label": true,
					"labels": ["ready-to-merge", "ship-it"],
					"allowed_actors": [
						{"actor_type": "User", "database_id": 1001},
						{"actor_type": "Bot", "database_id": 9999}
					]
				}
			}
		}
	}`

	cfg, err := ParseUserConfig([]byte(fullJSON))
	if err != nil {
		t.Fatalf("ParseUserConfig full failed: %v", err)
	}
	if cfg.Notify.ExternalSocket != sock103 || len(cfg.Notify.ExternalSocket) != MaxExternalSocketBytes {
		t.Errorf("external_socket mismatch")
	}
	hp := cfg.Hosts[DefaultHost]
	if len(hp.Reviewers) != 4 || len(hp.Checks.RequiredChecks) != 3 {
		t.Errorf("unexpected counts: reviewers=%d checks=%d", len(hp.Reviewers), len(hp.Checks.RequiredChecks))
	}
	if hp.Checks.RequiredChecks[2].Type != CheckTypeAny {
		t.Errorf("expected default check type 'any', got %q", hp.Checks.RequiredChecks[2].Type)
	}

	// Approval merge_signal mode with valid allowed_actors.
	approvalJSON := `{
		"schema": "doorman.config.v1",
		"hosts": {
			"github.com": {
				"merge_signal": {
					"mode": "approval",
					"allowed_actors": [{"actor_type": "User", "database_id": 42}]
				}
			}
		}
	}`
	if _, err := ParseUserConfig([]byte(approvalJSON)); err != nil {
		t.Fatalf("ParseUserConfig approval mode failed: %v", err)
	}
}

func TestParseUserConfigRejections(t *testing.T) {
	t.Parallel()

	sock104 := "/" + strings.Repeat("s", MaxExternalSocketBytes)
	branch129 := strings.Repeat("a", MaxBranchNameLength+1)

	cases := []struct {
		name    string
		payload string
		wantErr error
	}{
		{"malformed_json", `{`, ErrInvalidConfig},
		{"root_array", `[]`, ErrInvalidConfig},
		{"trailing_bytes", `{"schema":"doorman.config.v1"} {}`, ErrInvalidConfig},
		{"duplicate_key", `{"schema":"doorman.config.v1","schema":"doorman.config.v1"}`, ErrInvalidConfig},
		{"missing_schema", `{}`, ErrInvalidConfig},
		{"wrong_schema", `{"schema":"doorman.config.v2"}`, ErrInvalidConfig},
		{"schema_null", `{"schema":null}`, ErrInvalidConfig},
		{"unknown_top_key", `{"schema":"doorman.config.v1","extra":1}`, ErrUnknownField},
		{"case_variant_key", `{"schema":"doorman.config.v1","Poll":{}}`, ErrUnknownField},
		{"kelvin_key_in_checks", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_chec\u212As":[]}}}}`, ErrUnknownField},
		{"grace_negative", `{"schema":"doorman.config.v1","grace_after_push_seconds":-1}`, ErrInvalidConfig},
		{"grace_too_high", `{"schema":"doorman.config.v1","grace_after_push_seconds":601}`, ErrInvalidConfig},
		{"grace_float", `{"schema":"doorman.config.v1","grace_after_push_seconds":10.0}`, ErrInvalidConfig},
		{"grace_null", `{"schema":"doorman.config.v1","grace_after_push_seconds":null}`, ErrInvalidConfig},
		{"settle_too_high", `{"schema":"doorman.config.v1","settle_window_seconds":301}`, ErrInvalidConfig},
		{"poll_not_object", `{"schema":"doorman.config.v1","poll":null}`, ErrInvalidConfig},
		{"poll_unknown_key", `{"schema":"doorman.config.v1","poll":{"unknown":1}}`, ErrUnknownField},
		{"poll_min_low", `{"schema":"doorman.config.v1","poll":{"min_interval_seconds":14}}`, ErrInvalidConfig},
		{"poll_backoff_unchanged_zero", `{"schema":"doorman.config.v1","poll":{"backoff_after_unchanged":0}}`, ErrInvalidConfig},
		{"poll_backoff_low", `{"schema":"doorman.config.v1","poll":{"backoff_interval_seconds":29}}`, ErrInvalidConfig},
		{"poll_max_high", `{"schema":"doorman.config.v1","poll":{"max_interval_seconds":601}}`, ErrInvalidConfig},
		{"poll_max_errors_high", `{"schema":"doorman.config.v1","poll":{"max_consecutive_errors":21}}`, ErrInvalidConfig},
		{"poll_min_gt_backoff", `{"schema":"doorman.config.v1","poll":{"min_interval_seconds":90,"backoff_interval_seconds":60,"max_interval_seconds":120}}`, ErrInvalidConfig},
		{"poll_backoff_gt_max", `{"schema":"doorman.config.v1","poll":{"min_interval_seconds":30,"backoff_interval_seconds":120,"max_interval_seconds":90}}`, ErrInvalidConfig},
		{"policy_not_object", `{"schema":"doorman.config.v1","policy":true}`, ErrInvalidConfig},
		{"policy_unknown_key", `{"schema":"doorman.config.v1","policy":{"extra":true}}`, ErrUnknownField},
		{"policy_bool_null", `{"schema":"doorman.config.v1","policy":{"allow_head_config_diff":null}}`, ErrInvalidConfig},
		{"notify_not_object", `{"schema":"doorman.config.v1","notify":[]}`, ErrInvalidConfig},
		{"notify_unknown_key", `{"schema":"doorman.config.v1","notify":{"extra":""}}`, ErrUnknownField},
		{"notify_socket_non_string", `{"schema":"doorman.config.v1","notify":{"external_socket":null}}`, ErrInvalidConfig},
		{"notify_socket_relative", `{"schema":"doorman.config.v1","notify":{"external_socket":"external.sock"}}`, ErrInvalidConfig},
		{"notify_socket_too_long", `{"schema":"doorman.config.v1","notify":{"external_socket":"` + sock104 + `"}}`, ErrInvalidConfig},
		{"notify_socket_nul", `{"schema":"doorman.config.v1","notify":{"external_socket":"/tmp/a\u0000b"}}`, ErrInvalidConfig},
		{"notify_socket_u2028", `{"schema":"doorman.config.v1","notify":{"external_socket":"/tmp/a\u2028b"}}`, ErrInvalidConfig},
		{"notify_socket_u2029", `{"schema":"doorman.config.v1","notify":{"external_socket":"/tmp/a\u2029b"}}`, ErrInvalidConfig},
		{"events_not_object", `{"schema":"doorman.config.v1","events":false}`, ErrInvalidConfig},
		{"events_null", `{"schema":"doorman.config.v1","events":null}`, ErrInvalidConfig},
		{"events_unknown_key", `{"schema":"doorman.config.v1","events":{"extra":true}}`, ErrUnknownField},
		{"events_case_variant_key", `{"schema":"doorman.config.v1","events":{"Enabled":false}}`, ErrUnknownField},
		{"events_enabled_string", `{"schema":"doorman.config.v1","events":{"enabled":"false"}}`, ErrInvalidConfig},
		{"events_enabled_number", `{"schema":"doorman.config.v1","events":{"enabled":0}}`, ErrInvalidConfig},
		{"events_enabled_null", `{"schema":"doorman.config.v1","events":{"enabled":null}}`, ErrInvalidConfig},
		{"events_duplicate_key", `{"schema":"doorman.config.v1","events":{"enabled":true,"enabled":false}}`, ErrInvalidConfig},
		{"hosts_not_object", `{"schema":"doorman.config.v1","hosts":[]}`, ErrInvalidConfig},
		{"hosts_empty", `{"schema":"doorman.config.v1","hosts":{}}`, ErrInvalidConfig},
		{"hosts_non_github", `{"schema":"doorman.config.v1","hosts":{"ghe.example.com":{}}}`, ErrInvalidConfig},
		{"hosts_uppercase_github", `{"schema":"doorman.config.v1","hosts":{"GitHub.com":{}}}`, ErrInvalidConfig},
		{"host_policy_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":null}}`, ErrInvalidConfig},
		{"host_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"extra":1}}}`, ErrUnknownField},
		{"branches_empty", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allowed_base_branches":[]}}}`, ErrInvalidConfig},
		{"branches_non_array", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allowed_base_branches":"main"}}}`, ErrInvalidConfig},
		{"branches_invalid_char", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allowed_base_branches":["main branch"]}}}`, ErrInvalidConfig},
		{"branches_too_long", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allowed_base_branches":["` + branch129 + `"]}}}`, ErrInvalidConfig},
		{"branches_duplicate", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allowed_base_branches":["main","main"]}}}`, ErrInvalidConfig},
		{"allow_pr_workflow_non_bool", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allow_pr_workflow_reviewer":1}}}`, ErrInvalidConfig},
		{"checks_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":[]}}}`, ErrInvalidConfig},
		{"checks_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"extra":true}}}}`, ErrUnknownField},
		{"checks_required_only_without_allow_fail", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_only":true}}}}`, ErrInvalidConfig},
		{"checks_trust_baseline_empty", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"trust_configured_required_baseline":true}}}}`, ErrInvalidConfig},
		{"checks_required_not_array", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":{}}}}}`, ErrInvalidConfig},
		{"checks_rule_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":["ci"]}}}}`, ErrInvalidConfig},
		{"checks_rule_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","extra":1}]}}}}`, ErrUnknownField},
		{"checks_rule_empty_name", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"   "}]}}}}`, ErrInvalidConfig},
		{"checks_rule_bad_type", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","type":"other"}]}}}}`, ErrInvalidConfig},
		{"checks_rule_status_with_app", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","type":"status_context","app_database_id":1}]}}}}`, ErrInvalidConfig},
		{"checks_rule_status_with_workflow", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","type":"status_context","workflow_database_id":1}]}}}}`, ErrInvalidConfig},
		{"checks_rule_workflow_non_gha", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","type":"check_run","app_database_id":999,"workflow_database_id":1}]}}}}`, ErrInvalidConfig},
		{"checks_rule_workflow_zero_app", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","workflow_database_id":1}]}}}}`, ErrInvalidConfig},
		{"checks_rule_negative_app", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci","app_database_id":-1}]}}}}`, ErrInvalidConfig},
		{"checks_rule_duplicate", `{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci"},{"name":"ci"}]}}}}`, ErrInvalidConfig},
		{"threads_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":{"threads":null}}}`, ErrInvalidConfig},
		{"threads_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"threads":{"extra":"block"}}}}`, ErrUnknownField},
		{"threads_invalid_policy", `{"schema":"doorman.config.v1","hosts":{"github.com":{"threads":{"outdated_policy":"warn"}}}}`, ErrInvalidConfig},
		{"threads_non_string", `{"schema":"doorman.config.v1","hosts":{"github.com":{"threads":{"outdated_policy":1}}}}`, ErrInvalidConfig},
		{"reviewers_not_array", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":{}}}}`, ErrInvalidConfig},
		{"reviewer_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[1]}}}`, ErrInvalidConfig},
		{"reviewer_missing_name", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"mode":"formal_review"}]}}}`, ErrInvalidConfig},
		{"reviewer_bad_mode", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"magic"}]}}}`, ErrInvalidConfig},
		{"reviewer_dup_name", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"formal_review","actor_type":"User","database_id":1},{"name":"r","mode":"formal_review","actor_type":"User","database_id":2}]}}}`, ErrInvalidConfig},
		{"reviewer_formal_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"formal_review","actor_type":"User","database_id":1,"check_name":"x"}]}}}`, ErrUnknownField},
		{"reviewer_formal_bad_actor_type", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"formal_review","actor_type":"Org","database_id":1}]}}}`, ErrInvalidConfig},
		{"reviewer_formal_zero_id", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"formal_review","actor_type":"User","database_id":0}]}}}`, ErrInvalidConfig},
		{"reviewer_check_run_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"check_run","app_database_id":1,"check_name":"c","min_score":1}]}}}`, ErrUnknownField},
		{"reviewer_check_run_zero_app", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"check_run","app_database_id":0,"check_name":"c"}]}}}`, ErrInvalidConfig},
		{"reviewer_check_run_workflow_non_gha", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"check_run","app_database_id":99,"check_name":"c","workflow_database_id":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>a)(?P<score>1)","min_score":1,"extra":1}]}}}`, ErrUnknownField},
		{"reviewer_comment_bad_regex", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"[unclosed","min_score":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_missing_score_group", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>[a-f]+)","min_score":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_missing_sha_group", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<score>[0-9]+)","min_score":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_duplicate_sha_group", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>[a-f]+)-(?P<sha>[a-f]+)-(?P<score>[0-9]+)","min_score":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_duplicate_score_group", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>[a-f]+)-(?P<score>[0-9]+)-(?P<score>[0-9]+)","min_score":1}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_missing_min_score", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>a)(?P<score>1)"}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_non_finite_min_score", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>a)(?P<score>1)","min_score":1e500}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_bad_pending_regex", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>a)(?P<score>1)","min_score":1,"pending_block_regex":"no-group"}]}}}`, ErrInvalidConfig},
		{"reviewer_comment_duplicate_pending_sha_group", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>a)(?P<score>1)","min_score":1,"pending_block_regex":"(?P<sha>a)(?P<sha>b)"}]}}}`, ErrInvalidConfig},
		{"reviewer_gha_check_run_blocked", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"check_run","app_database_id":15368,"check_name":"Review"}]}}}`, ErrInvalidConfig},
		{"reviewer_gha_formal_blocked", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"formal_review","actor_type":"Bot","database_id":41898282}]}}}`, ErrInvalidConfig},
		{"reviewer_gha_comment_blocked", `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":41898282,"score_block_regex":"(?P<sha>a)(?P<score>1)","min_score":1}]}}}`, ErrInvalidConfig},
		{"merge_signal_not_object", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":null}}}`, ErrInvalidConfig},
		{"merge_signal_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"extra":1}}}}`, ErrUnknownField},
		{"merge_signal_bad_mode", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"mode":"auto"}}}}`, ErrInvalidConfig},
		{"merge_signal_gha_bot_even_when_allow_pr_workflow", `{"schema":"doorman.config.v1","hosts":{"github.com":{"allow_pr_workflow_reviewer":true,"merge_signal":{"mode":"approval","allowed_actors":[{"actor_type":"Bot","database_id":41898282}]}}}}`, ErrInvalidConfig},
		{"merge_signal_label_without_advisory", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"mode":"label","labels":["merge"],"allowed_actors":[{"actor_type":"User","database_id":1}]}}}}`, ErrInvalidConfig},
		{"merge_signal_label_empty_labels", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"mode":"label","allow_advisory_label":true,"labels":[],"allowed_actors":[{"actor_type":"User","database_id":1}]}}}}`, ErrInvalidConfig},
		{"merge_signal_label_empty_actors", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"mode":"label","allow_advisory_label":true,"labels":["merge"],"allowed_actors":[]}}}}`, ErrInvalidConfig},
		{"merge_signal_approval_empty_actors", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"mode":"approval","allowed_actors":[]}}}}`, ErrInvalidConfig},
		{"merge_signal_dup_label", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"labels":["a","a"]}}}}`, ErrInvalidConfig},
		{"merge_signal_empty_label", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"labels":[""]}}}}`, ErrInvalidConfig},
		{"merge_signal_dup_actor", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"allowed_actors":[{"actor_type":"User","database_id":1},{"actor_type":"User","database_id":1}]}}}}`, ErrInvalidConfig},
		{"merge_signal_actor_unknown_key", `{"schema":"doorman.config.v1","hosts":{"github.com":{"merge_signal":{"allowed_actors":[{"actor_type":"User","database_id":1,"login":"x"}]}}}}`, ErrUnknownField},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseUserConfig([]byte(tc.payload))
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("expected ErrInvalidConfig wrap, got %v", err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("expected %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestParseUserConfigEventsEnabled(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{"block_absent", `{"schema":"doorman.config.v1"}`, true},
		{"key_absent", `{"schema":"doorman.config.v1","events":{}}`, true},
		{"on", `{"schema":"doorman.config.v1","events":{"enabled":true}}`, true},
		{"off", `{"schema":"doorman.config.v1","events":{"enabled":false}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := ParseUserConfig([]byte(tc.payload))
			if err != nil {
				t.Fatalf("ParseUserConfig: %v", err)
			}
			if cfg.Events.Enabled != tc.want {
				t.Errorf("Events.Enabled = %v, want %v", cfg.Events.Enabled, tc.want)
			}
		})
	}
}

func TestLoadUserConfigEventsEnabled(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		file string
		want bool
	}{
		"no_file": {"", true},
		"off":     {`{"schema":"doorman.config.v1","events":{"enabled":false}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if tc.file != "" {
				if err := os.MkdirAll(DefaultConfigDir(home), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(DefaultUserConfigPath(home), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, _, err := LoadUserConfig(home, "")
			if err != nil {
				t.Fatalf("LoadUserConfig: %v", err)
			}
			if cfg.Events.Enabled != tc.want {
				t.Errorf("Events.Enabled = %v, want %v", cfg.Events.Enabled, tc.want)
			}
		})
	}
}

func TestEventsSwitchIsNotPolicy(t *testing.T) {
	t.Parallel()

	on := DefaultUserConfig()
	off := DefaultUserConfig()
	off.Events.Enabled = false

	want, err := MergeEffective(on, testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective on: %v", err)
	}
	got, err := MergeEffective(off, testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective off: %v", err)
	}
	if got.PolicyDigest != want.PolicyDigest {
		t.Errorf("PolicyDigest changed with events off: %s != %s", got.PolicyDigest, want.PolicyDigest)
	}

	_, err = ParseRepoConfig([]byte(`{"schema":"doorman.config.v1","events":{"enabled":false}}`))
	if !errors.Is(err, ErrUnknownField) {
		t.Errorf("repo config events key: got %v, want %v", err, ErrUnknownField)
	}
}

func TestParseRepoConfigPositiveAndNegative(t *testing.T) {
	t.Parallel()

	validRepo := `{
		"schema": "doorman.config.v1",
		"checks": {
			"required_checks": [
				{"name": "unit", "type": "check_run", "app_database_id": 15368, "workflow_database_id": 55}
			]
		},
		"threads": {
			"outdated_policy": "block"
		},
		"reviewers": [
			{"name": "repo_bot", "mode": "check_run", "app_database_id": 15368, "check_name": "Lint"}
		]
	}`
	rc, err := ParseRepoConfig([]byte(validRepo))
	if err != nil {
		t.Fatalf("ParseRepoConfig valid failed: %v", err)
	}
	if len(rc.Checks.RequiredChecks) != 1 || rc.Threads.OutdatedPolicy != OutdatedBlock || len(rc.Reviewers) != 1 {
		t.Fatalf("unexpected repo config: %+v", rc)
	}

	// Minimal valid repo config.
	if _, err := ParseRepoConfig([]byte(`{"schema":"doorman.config.v1"}`)); err != nil {
		t.Fatalf("ParseRepoConfig minimal failed: %v", err)
	}

	// Reject every user-only top-level key and every user-only checks key.
	forbiddenTopKeys := []string{
		`{"schema":"doorman.config.v1","grace_after_push_seconds":10}`,
		`{"schema":"doorman.config.v1","settle_window_seconds":10}`,
		`{"schema":"doorman.config.v1","poll":{}}`,
		`{"schema":"doorman.config.v1","policy":{}}`,
		`{"schema":"doorman.config.v1","notify":{}}`,
		`{"schema":"doorman.config.v1","hosts":{}}`,
		`{"schema":"doorman.config.v1","merge_signal":{}}`,
		`{"schema":"doorman.config.v1","allow_pr_workflow_reviewer":true}`,
		`{"schema":"doorman.config.v1","allowed_base_branches":["main"]}`,
		`{"schema":"doorman.config.v1","checks":{"allow_empty":true}}`,
		`{"schema":"doorman.config.v1","checks":{"required_only":true}}`,
		`{"schema":"doorman.config.v1","checks":{"allow_non_required_fail":true}}`,
		`{"schema":"doorman.config.v1","checks":{"fail_fast_review":true}}`,
		`{"schema":"doorman.config.v1","checks":{"fail_fast_merge":false}}`,
		`{"schema":"doorman.config.v1","checks":{"trust_configured_required_baseline":true}}`,
		`{"schema":"doorman.config.v1","checks":{"required_chec\u212As":[]}}`,
	}
	for _, raw := range forbiddenTopKeys {
		if _, err := ParseRepoConfig([]byte(raw)); !errors.Is(err, ErrUnknownField) {
			t.Errorf("expected ErrUnknownField for repo payload %s, got %v", raw, err)
		}
	}

	// Non-object roots / invalid subtypes.
	badRepo := []string{
		`[]`,
		`{}`,
		`{"schema":"doorman.config.v1","checks":[]}`,
		`{"schema":"doorman.config.v1","threads":[]}`,
		`{"schema":"doorman.config.v1","threads":{"outdated_policy":"bad"}}`,
		`{"schema":"doorman.config.v1","reviewers":{}}`,
	}
	for _, raw := range badRepo {
		if _, err := ParseRepoConfig([]byte(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("expected ErrInvalidConfig for repo payload %s, got %v", raw, err)
		}
	}
}

func TestLoadUserConfigAndPathContainment(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	cfgDir := DefaultConfigDir(home)
	if DefaultUserConfigPath(home) != filepath.Join(home, ".config", "doorman", "config.json") {
		t.Fatalf("unexpected DefaultUserConfigPath: %s", DefaultUserConfigPath(home))
	}

	// Missing ~/.config/doorman returns default config and SHA-256 of empty bytes.
	cfg, digest, err := LoadUserConfig(home, "")
	if err != nil {
		t.Fatalf("LoadUserConfig missing default dir failed: %v", err)
	}
	if !reflect.DeepEqual(cfg, DefaultUserConfig()) {
		t.Fatalf("expected DefaultUserConfig")
	}
	emptySum := sha256.Sum256(nil)
	if digest != hex.EncodeToString(emptySum[:]) {
		t.Fatalf("unexpected default digest %q", digest)
	}

	// Create config directory and verify missing config.json still returns defaults.
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	cfg, _, err = LoadUserConfig(home, "")
	if err != nil || !reflect.DeepEqual(cfg, DefaultUserConfig()) {
		t.Fatalf("expected defaults when config.json absent: %v", err)
	}

	// Write valid default config.json and verify SHA-256 + parsed fields.
	rawCfg := []byte(`{"schema":"doorman.config.v1","grace_after_push_seconds":12}`)
	defaultPath := DefaultUserConfigPath(home)
	if err := os.WriteFile(defaultPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, digest, err = LoadUserConfig(home, "")
	if err != nil {
		t.Fatalf("LoadUserConfig default file failed: %v", err)
	}
	wantSum := sha256.Sum256(rawCfg)
	if cfg.GraceAfterPushSeconds != 12 || digest != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("loaded default config mismatch: grace=%d digest=%s", cfg.GraceAfterPushSeconds, digest)
	}

	// Explicit path in nested subdirectory inside ~/.config/doorman/ succeeds.
	subDir := filepath.Join(cfgDir, "profiles")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("mkdir profiles: %v", err)
	}
	nestedPath := filepath.Join(subDir, "strict.json")
	if err := os.WriteFile(nestedPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write strict.json: %v", err)
	}
	cfg, _, err = LoadUserConfig(home, nestedPath)
	if err != nil || cfg.GraceAfterPushSeconds != 12 {
		t.Fatalf("LoadUserConfig explicit nested failed: %v", err)
	}

	// Reject explicit path outside configDir.
	outsidePath := filepath.Join(home, "outside.json")
	if err := os.WriteFile(outsidePath, rawCfg, 0o600); err != nil {
		t.Fatalf("write outside.json: %v", err)
	}
	if _, _, err := LoadUserConfig(home, outsidePath); !errors.Is(err, ErrPathOutsideConfigDir) {
		t.Errorf("expected ErrPathOutsideConfigDir for outside path, got %v", err)
	}
	if _, _, err := LoadUserConfig(home, "relative.json"); !errors.Is(err, ErrPathOutsideConfigDir) {
		t.Errorf("expected ErrPathOutsideConfigDir for relative path, got %v", err)
	}
	if _, _, err := LoadUserConfig(home, cfgDir); !errors.Is(err, ErrPathOutsideConfigDir) {
		t.Errorf("expected ErrPathOutsideConfigDir for configDir itself, got %v", err)
	}
	if _, _, err := LoadUserConfig("relative-home", ""); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for relative homeDir, got %v", err)
	}

	// Reject symlinked subdirectory escaping configDir.
	escapeSub := filepath.Join(cfgDir, "escape")
	if err := os.Symlink(home, escapeSub); err != nil {
		t.Fatalf("symlink escape dir: %v", err)
	}
	if _, _, err := LoadUserConfig(home, filepath.Join(escapeSub, "outside.json")); !errors.Is(err, ErrPathOutsideConfigDir) {
		t.Errorf("expected ErrPathOutsideConfigDir for symlinked subdir escape, got %v", err)
	}

	// Reject symlink file inside configDir (even pointing to valid config.json inside configDir).
	linkCfg := filepath.Join(cfgDir, "link.json")
	if err := os.Symlink(defaultPath, linkCfg); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if _, _, err := LoadUserConfig(home, linkCfg); !errors.Is(err, strictjson.ErrSymlink) {
		t.Errorf("expected ErrSymlink for symlinked config file, got %v", err)
	}

	// Reject > 64 KiB file.
	hugePath := filepath.Join(cfgDir, "huge.json")
	hugeData := append([]byte(`{"schema":"doorman.config.v1"}`), make([]byte, MaxConfigBytes)...)
	if err := os.WriteFile(hugePath, hugeData, 0o600); err != nil {
		t.Fatalf("write huge.json: %v", err)
	}
	if _, _, err := LoadUserConfig(home, hugePath); !errors.Is(err, strictjson.ErrFileTooLarge) {
		t.Errorf("expected ErrFileTooLarge for >64KiB config, got %v", err)
	}

	// Reject symlinked configDir itself and dangling symlink at default config.json.
	symHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symHome, ".config"), 0o700); err != nil {
		t.Fatalf("mkdir .config: %v", err)
	}
	if err := os.Symlink(cfgDir, DefaultConfigDir(symHome)); err != nil {
		t.Fatalf("symlink doorman dir: %v", err)
	}
	if _, _, err := LoadUserConfig(symHome, ""); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for symlinked default configDir, got %v", err)
	}
	if _, _, err := LoadUserConfig(symHome, filepath.Join(DefaultConfigDir(symHome), "config.json")); !errors.Is(err, ErrPathOutsideConfigDir) {
		t.Errorf("expected ErrPathOutsideConfigDir for explicit path through symlinked configDir, got %v", err)
	}

	danglingHome := t.TempDir()
	if err := os.MkdirAll(DefaultConfigDir(danglingHome), 0o700); err != nil {
		t.Fatalf("mkdir dangling configDir: %v", err)
	}
	if err := os.Symlink(filepath.Join(danglingHome, "missing.json"), DefaultUserConfigPath(danglingHome)); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	if _, _, err := LoadUserConfig(danglingHome, ""); !errors.Is(err, strictjson.ErrSymlink) {
		t.Errorf("expected ErrSymlink for dangling default config.json symlink, got %v", err)
	}
}

func TestResolveDefaultConfigDirHonorsHomeEnv(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	got, err := ResolveDefaultConfigDir()
	if err != nil {
		t.Fatalf("ResolveDefaultConfigDir failed: %v", err)
	}
	want := filepath.Join(fakeHome, ".config", "doorman")
	if got != want {
		t.Fatalf("ResolveDefaultConfigDir = %q, want %q", got, want)
	}

	t.Setenv("HOME", "")
	if _, err := ResolveDefaultConfigDir(); err == nil {
		t.Errorf("expected error when HOME is empty")
	}
}

func TestMergeEffectiveTighteningOverridesAndDigest(t *testing.T) {
	t.Parallel()

	user, err := ParseUserConfig([]byte(`{
		"schema": "doorman.config.v1",
		"policy": {"allow_head_config_diff": true},
		"hosts": {
			"github.com": {
				"allowed_base_branches": ["release", "main"],
				"checks": {
					"required_checks": [
						{"name": "build", "type": "check_run", "app_database_id": 15368},
						{"name": "lint", "type": "any"}
					]
				},
				"threads": {"outdated_policy": "ignore"},
				"reviewers": [
					{"name": "sec", "mode": "formal_review", "actor_type": "User", "database_id": 1001}
				]
			}
		}
	}`))
	if err != nil {
		t.Fatalf("parse user: %v", err)
	}

	// Merge without repo config preserves user ignore override.
	effNoRepo, err := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective nil repo failed: %v", err)
	}
	if !strings.HasPrefix(effNoRepo.PolicyDigest, "sha256:") || len(effNoRepo.PolicyDigest) != len("sha256:")+64 {
		t.Fatalf("malformed PolicyDigest: %q", effNoRepo.PolicyDigest)
	}
	wantNoRepoOverrides := []string{"policy.allow_head_config_diff", "threads.outdated_policy=ignore"}
	if !reflect.DeepEqual(effNoRepo.ActiveOverrides, wantNoRepoOverrides) {
		t.Fatalf("ActiveOverrides(no repo) = %v, want %v", effNoRepo.ActiveOverrides, wantNoRepoOverrides)
	}

	// Tightening repo config: pins workflow on "build", pins check_run on "lint", adds "test", tightens outdated_policy to "block", adds reviewer.
	repo, err := ParseRepoConfig([]byte(`{
		"schema": "doorman.config.v1",
		"checks": {
			"required_checks": [
				{"name": "build", "type": "check_run", "app_database_id": 15368, "workflow_database_id": 77},
				{"name": "lint", "type": "check_run", "app_database_id": 15368},
				{"name": "test", "type": "status_context"}
			]
		},
		"threads": {"outdated_policy": "block"},
		"reviewers": [
			{"name": "qa", "mode": "formal_review", "actor_type": "Bot", "database_id": 2002}
		]
	}`))
	if err != nil {
		t.Fatalf("parse repo: %v", err)
	}

	eff, err := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID, &repo)
	if err != nil {
		t.Fatalf("MergeEffective tightening repo failed: %v", err)
	}
	if eff.HostPolicy.Threads.OutdatedPolicy != OutdatedBlock {
		t.Errorf("expected block to win, got %q", eff.HostPolicy.Threads.OutdatedPolicy)
	}
	if len(eff.HostPolicy.Checks.RequiredChecks) != 5 {
		t.Errorf("expected 5 unioned required checks, got %d", len(eff.HostPolicy.Checks.RequiredChecks))
	}
	if len(eff.HostPolicy.Reviewers) != 2 || eff.HostPolicy.Reviewers[0].Name != "qa" || eff.HostPolicy.Reviewers[1].Name != "sec" {
		t.Errorf("expected sorted disjoint reviewers [qa, sec], got %+v", eff.HostPolicy.Reviewers)
	}
	// threads.outdated_policy=ignore must disappear once repo tightens to block!
	if !reflect.DeepEqual(eff.ActiveOverrides, []string{"policy.allow_head_config_diff"}) {
		t.Errorf("ActiveOverrides after block tightening = %v", eff.ActiveOverrides)
	}
	// Caller's user config must remain unmodified.
	if user.Hosts[DefaultHost].Threads.OutdatedPolicy != OutdatedIgnore || len(user.Hosts[DefaultHost].Reviewers) != 1 {
		t.Errorf("MergeEffective mutated caller UserConfig")
	}

	// Identical repo rules in reversed order produce identical PolicyDigest.
	repoReordered, err := ParseRepoConfig([]byte(`{
		"schema": "doorman.config.v1",
		"checks": {
			"required_checks": [
				{"name": "test", "type": "status_context"},
				{"name": "lint", "type": "check_run", "app_database_id": 15368},
				{"name": "build", "type": "check_run", "app_database_id": 15368, "workflow_database_id": 77}
			]
		},
		"threads": {"outdated_policy": "block"},
		"reviewers": [
			{"name": "qa", "mode": "formal_review", "actor_type": "Bot", "database_id": 2002}
		]
	}`))
	if err != nil {
		t.Fatalf("parse reordered repo: %v", err)
	}
	eff2, err := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID, &repoReordered)
	if err != nil {
		t.Fatalf("MergeEffective reordered failed: %v", err)
	}
	if eff.PolicyDigest != eff2.PolicyDigest {
		t.Errorf("PolicyDigest not order-invariant: %s != %s", eff.PolicyDigest, eff2.PolicyDigest)
	}

	// Changing baseRefOID or userConfigSHA256 must change PolicyDigest.
	effDiffBase, _ := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID2, &repo)
	effDiffSHA, _ := MergeEffective(user, testUserSHA2, DefaultHost, testBaseOID, &repo)
	if effDiffBase.PolicyDigest == eff.PolicyDigest || effDiffSHA.PolicyDigest == eff.PolicyDigest {
		t.Errorf("PolicyDigest must depend on baseRefOID and userConfigSHA256")
	}

	// User block beats repo ignore.
	blockUser := DefaultUserConfig()
	ignoreRepo, _ := ParseRepoConfig([]byte(`{"schema":"doorman.config.v1","threads":{"outdated_policy":"ignore"}}`))
	effBlock, err := MergeEffective(blockUser, testUserSHA, DefaultHost, testBaseOID, &ignoreRepo)
	if err != nil || effBlock.HostPolicy.Threads.OutdatedPolicy != OutdatedBlock {
		t.Errorf("user block must beat repo ignore: %+v, err=%v", effBlock.HostPolicy.Threads, err)
	}

	// Verify all override flags (including zero grace/settle windows) appear sorted in ActiveOverrides and actor refs sort canonically.
	allOverridesUser, err := ParseUserConfig([]byte(`{
		"schema": "doorman.config.v1",
		"grace_after_push_seconds": 0,
		"settle_window_seconds": 0,
		"policy": {"allow_head_config_diff": true},
		"hosts": {
			"github.com": {
				"allow_pr_workflow_reviewer": true,
				"checks": {
					"allow_empty": true,
					"required_only": true,
					"allow_non_required_fail": true,
					"trust_configured_required_baseline": true,
					"required_checks": [{"name": "ci"}]
				},
				"threads": {"outdated_policy": "ignore"},
				"merge_signal": {
					"mode": "label",
					"allow_advisory_label": true,
					"labels": ["ship", "ready"],
					"allowed_actors": [
						{"actor_type": "User", "database_id": 20},
						{"actor_type": "User", "database_id": 10},
						{"actor_type": "Bot", "database_id": 5}
					]
				}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("parse allOverridesUser: %v", err)
	}
	effAll, err := MergeEffective(allOverridesUser, testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective allOverridesUser failed: %v", err)
	}
	wantAllOverrides := []string{
		"allow_pr_workflow_reviewer",
		"checks.allow_empty",
		"checks.allow_non_required_fail",
		"checks.required_only",
		"checks.trust_configured_required_baseline",
		"grace_after_push_seconds=0",
		"merge_signal.allow_advisory_label",
		"policy.allow_head_config_diff",
		"settle_window_seconds=0",
		"threads.outdated_policy=ignore",
	}
	if !reflect.DeepEqual(effAll.ActiveOverrides, wantAllOverrides) {
		t.Errorf("ActiveOverrides = %v, want %v", effAll.ActiveOverrides, wantAllOverrides)
	}

	// Non-zero grace and settle windows must not appear in ActiveOverrides and change PolicyDigest.
	nonZeroWindows := allOverridesUser
	nonZeroWindows.GraceAfterPushSeconds = 45
	nonZeroWindows.SettleWindowSeconds = 15
	effNonZero, err := MergeEffective(nonZeroWindows, testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective nonZeroWindows failed: %v", err)
	}
	for _, ov := range effNonZero.ActiveOverrides {
		if ov == "grace_after_push_seconds=0" || ov == "settle_window_seconds=0" {
			t.Errorf("unexpected zero-window override %q when values are non-zero", ov)
		}
	}
	if effNonZero.PolicyDigest == effAll.PolicyDigest {
		t.Errorf("PolicyDigest must change when grace/settle overrides change")
	}

	// Default config has zero active overrides.
	effDefaults, err := MergeEffective(DefaultUserConfig(), testUserSHA, DefaultHost, testBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective defaults failed: %v", err)
	}
	if len(effDefaults.ActiveOverrides) != 0 {
		t.Errorf("expected empty ActiveOverrides for default config, got %v", effDefaults.ActiveOverrides)
	}
	wantActors := []ActorRef{
		{ActorType: ActorTypeBot, DatabaseID: 5},
		{ActorType: ActorTypeUser, DatabaseID: 10},
		{ActorType: ActorTypeUser, DatabaseID: 20},
	}
	if !reflect.DeepEqual(effAll.HostPolicy.MergeSignal.AllowedActors, wantActors) {
		t.Errorf("AllowedActors = %+v, want %+v", effAll.HostPolicy.MergeSignal.AllowedActors, wantActors)
	}
}

func TestMergeEffectiveRejectsLooseningAndInvalidInputs(t *testing.T) {
	t.Parallel()

	user, err := ParseUserConfig([]byte(`{
		"schema": "doorman.config.v1",
		"hosts": {
			"github.com": {
				"checks": {
					"required_checks": [
						{"name": "ci", "type": "check_run", "app_database_id": 15368, "workflow_database_id": 500}
					]
				},
				"reviewers": [
					{"name": "lead", "mode": "formal_review", "actor_type": "User", "database_id": 1001}
				]
			}
		}
	}`))
	if err != nil {
		t.Fatalf("parse user: %v", err)
	}

	looseningCases := []struct {
		name     string
		repoJSON string
		wantErr  error
	}{
		{"loosen_type_to_any", `{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci","type":"any"}]}}`, ErrPolicyLoosening},
		{"loosen_app_to_zero", `{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci","type":"check_run","app_database_id":0}]}}`, ErrPolicyLoosening},
		{"loosen_app_to_different", `{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci","type":"check_run","app_database_id":999}]}}`, ErrPolicyLoosening},
		{"loosen_workflow_to_zero", `{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci","type":"check_run","app_database_id":15368,"workflow_database_id":0}]}}`, ErrPolicyLoosening},
		{"loosen_workflow_to_different", `{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci","type":"check_run","app_database_id":15368,"workflow_database_id":999}]}}`, ErrPolicyLoosening},
		{"redefine_user_reviewer_name", `{"schema":"doorman.config.v1","reviewers":[{"name":"lead","mode":"formal_review","actor_type":"User","database_id":2002}]}`, ErrPolicyLoosening},
		{"repo_gha_reviewer_without_user_opt_in", `{"schema":"doorman.config.v1","reviewers":[{"name":"actions_rev","mode":"check_run","app_database_id":15368,"check_name":"Review"}]}`, ErrInvalidConfig},
	}

	for _, tc := range looseningCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo, err := ParseRepoConfig([]byte(tc.repoJSON))
			if err != nil {
				t.Fatalf("ParseRepoConfig(%s) failed: %v", tc.name, err)
			}
			if _, err := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID, &repo); !errors.Is(err, tc.wantErr) {
				t.Errorf("expected %v, got %v", tc.wantErr, err)
			}
		})
	}

	// Repo GHA reviewer succeeds when user explicitly opts in to allow_pr_workflow_reviewer.
	userOptIn := user
	hpOptIn := cloneHostPolicy(user.Hosts[DefaultHost])
	hpOptIn.AllowPRWorkflowReviewer = true
	userOptIn.Hosts = map[string]HostPolicy{DefaultHost: hpOptIn}
	ghaRepo, _ := ParseRepoConfig([]byte(`{"schema":"doorman.config.v1","reviewers":[{"name":"actions_rev","mode":"check_run","app_database_id":15368,"check_name":"Review"}]}`))
	effOptIn, err := MergeEffective(userOptIn, testUserSHA, DefaultHost, testBaseOID, &ghaRepo)
	if err != nil || len(effOptIn.HostPolicy.Reviewers) != 2 {
		t.Fatalf("expected repo GHA reviewer allowed with opt-in: %v", err)
	}

	// Invalid MergeEffective parameters.
	if _, err := MergeEffective(user, testUserSHA, "ghe.example.com", testBaseOID, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected error for non-github host")
	}
	if _, err := MergeEffective(user, testUserSHA, DefaultHost, "NOT_HEX", nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected error for invalid baseRefOID")
	}
	if _, err := MergeEffective(user, "short", DefaultHost, testBaseOID, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected error for invalid userConfigSHA256")
	}
	missingHostUser := DefaultUserConfig()
	missingHostUser.Hosts = map[string]HostPolicy{}
	if _, err := MergeEffective(missingHostUser, testUserSHA, DefaultHost, testBaseOID, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected error for missing host policy")
	}

	// Direct Go-struct inputs with unset or invalid Threads.OutdatedPolicy must fail closed.
	unsetUserOutdated := DefaultUserConfig()
	hpUnset := unsetUserOutdated.Hosts[DefaultHost]
	hpUnset.Threads.OutdatedPolicy = ""
	unsetUserOutdated.Hosts[DefaultHost] = hpUnset
	if _, err := MergeEffective(unsetUserOutdated, testUserSHA, DefaultHost, testBaseOID, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for unset user threads.outdated_policy, got %v", err)
	}

	invalidUserOutdated := DefaultUserConfig()
	hpInvalid := invalidUserOutdated.Hosts[DefaultHost]
	hpInvalid.Threads.OutdatedPolicy = OutdatedPolicy("bogus")
	invalidUserOutdated.Hosts[DefaultHost] = hpInvalid
	if _, err := MergeEffective(invalidUserOutdated, testUserSHA, DefaultHost, testBaseOID, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for invalid user threads.outdated_policy, got %v", err)
	}

	invalidRepoOutdated := RepoConfig{
		Schema:  SchemaVersion,
		Threads: RepoThreadsConfig{OutdatedPolicy: OutdatedPolicy("bogus")},
	}
	if _, err := MergeEffective(DefaultUserConfig(), testUserSHA, DefaultHost, testBaseOID, &invalidRepoOutdated); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for invalid repo threads.outdated_policy, got %v", err)
	}
	emptyRepoOutdated := RepoConfig{Schema: SchemaVersion}
	if eff, err := MergeEffective(DefaultUserConfig(), testUserSHA, DefaultHost, testBaseOID, &emptyRepoOutdated); err != nil || eff.HostPolicy.Threads.OutdatedPolicy != OutdatedBlock {
		t.Errorf("expected omitted repo threads.outdated_policy to keep user block policy: %+v, err=%v", eff.HostPolicy.Threads, err)
	}
}

func FuzzConfigParser(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"schema":"doorman.config.v1"}`),
		[]byte(`{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_checks":[{"name":"ci"}]}}}}`),
		[]byte(`{"schema":"doorman.config.v1","checks":{"required_checks":[{"name":"ci"}]},"threads":{"outdated_policy":"block"}}`),
		[]byte(`{"schema":"doorman.config.v1","hosts":{"github.com":{"checks":{"required_chec\u212As":[]}}}}`),
		[]byte(`{"schema":"doorman.config.v1","reviewers":[{"name":"r","mode":"comment_score","actor_type":"Bot","database_id":1,"score_block_regex":"(?P<sha>[0-9a-f]+)(?P<score>[0-9]+)","min_score":8}]}`),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if user, err := ParseUserConfig(data); err == nil {
			if user.Schema != SchemaVersion {
				t.Fatalf("accepted invalid schema %q", user.Schema)
			}
			if user.Poll.MinIntervalSeconds > user.Poll.BackoffIntervalSeconds ||
				user.Poll.BackoffIntervalSeconds > user.Poll.MaxIntervalSeconds {
				t.Fatalf("accepted invalid poll ordering: %+v", user.Poll)
			}
			for host, hp := range user.Hosts {
				if host != DefaultHost {
					t.Fatalf("accepted non-github host %q", host)
				}
				for _, actor := range hp.MergeSignal.AllowedActors {
					if actor.IsGitHubActionsBot() {
						t.Fatalf("accepted github-actions[bot] in merge_signal.allowed_actors")
					}
				}
				for _, r := range hp.Reviewers {
					if r.IsGitHubActionsWorkflow() && !hp.AllowPRWorkflowReviewer {
						t.Fatalf("accepted GitHub Actions reviewer without opt-in")
					}
				}
			}
			if _, err := MergeEffective(user, testUserSHA, DefaultHost, testBaseOID, nil); err != nil {
				t.Fatalf("valid UserConfig failed MergeEffective: %v", err)
			}
		}

		if repo, err := ParseRepoConfig(data); err == nil {
			if repo.Schema != SchemaVersion {
				t.Fatalf("accepted invalid repo schema %q", repo.Schema)
			}
		}
	})
}
