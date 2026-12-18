package budget

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func TestNewStoreValidation(t *testing.T) {
	t.Parallel()

	if _, err := NewStore(t.TempDir(), "ghe.example.com"); !errors.Is(err, ErrInvalidBudget) {
		t.Fatalf("non-github host got %v, want ErrInvalidBudget", err)
	}
	if _, err := NewStore("relative/dir", DefaultHost); !errors.Is(err, ErrInvalidBudget) {
		t.Fatalf("relative supportDir got %v, want ErrInvalidBudget", err)
	}
	if _, err := NewStore("/tmp/bad\x00dir", DefaultHost); !errors.Is(err, ErrInvalidBudget) {
		t.Fatalf("NUL supportDir got %v, want ErrInvalidBudget", err)
	}
}

func TestCheckCooldownReadOnlyAndExpiry(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store, err := NewStore(dir, DefaultHost)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Cooldown pre-check on a fresh directory must be strictly read-only and create no files.
	next, active, err := store.CheckCooldown(1700000000)
	if err != nil {
		t.Fatalf("CheckCooldown on absent file: %v", err)
	}
	if active || next != 0 {
		t.Fatalf("got (next=%d, active=%v), want (0, false)", next, active)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("CheckCooldown must not create any files, found %d entries", len(entries))
	}

	// Record a cooldown and verify CheckCooldown detects active vs expired timestamps.
	merged, err := store.RecordCooldown(1700000120, "http_429_secondary_rate_limit", 1700000000)
	if err != nil {
		t.Fatalf("RecordCooldown: %v", err)
	}
	if merged != 1700000120 {
		t.Fatalf("merged = %d, want 1700000120", merged)
	}

	info, err := os.Lstat(store.BudgetPath())
	if err != nil {
		t.Fatalf("Lstat budget file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("budget file mode = %04o, want 0600", info.Mode().Perm())
	}

	next, active, err = store.CheckCooldown(1700000119)
	if err != nil || !active || next != 1700000120 {
		t.Fatalf("before expiry got (next=%d, active=%v, err=%v), want (1700000120, true, nil)", next, active, err)
	}

	next, active, err = store.CheckCooldown(1700000120)
	if err != nil || active || next != 1700000120 {
		t.Fatalf("at expiry got (next=%d, active=%v, err=%v), want (1700000120, false, nil)", next, active, err)
	}
}

func TestRecordCooldownMonotonicAndConcurrent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store, err := NewStore(dir, DefaultHost)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, err := store.RecordCooldown(0, "bad", 1700000000); !errors.Is(err, ErrInvalidBudget) {
		t.Fatalf("zero cooldown got %v, want ErrInvalidBudget", err)
	}

	if got, err := store.RecordCooldown(1700000500, "first", 1700000000); err != nil || got != 1700000500 {
		t.Fatalf("first record got (%d, %v), want (1700000500, nil)", got, err)
	}
	// Earlier timestamp must not lower existing next_allowed_at_unix.
	if got, err := store.RecordCooldown(1700000200, "earlier", 1700000010); err != nil || got != 1700000500 {
		t.Fatalf("earlier record got (%d, %v), want monotonic 1700000500", got, err)
	}

	// Concurrent writers under flock must converge to exact max.
	var wg sync.WaitGroup
	const workers = 8
	for i := 0; i < workers; i++ {
		wg.Add(1)
		ts := int64(1700000600 + i*10)
		go func(v int64) {
			defer wg.Done()
			if _, err := store.RecordCooldown(v, "", 1700000020); err != nil {
				t.Errorf("concurrent RecordCooldown(%d): %v", v, err)
			}
		}(ts)
	}
	wg.Wait()

	wantMax := int64(1700000600 + (workers-1)*10)
	next, active, err := store.CheckCooldown(1700000020)
	if err != nil || !active || next != wantMax {
		t.Fatalf("after concurrent updates got (%d, %v, %v), want (%d, true, nil)", next, active, err, wantMax)
	}
}

func TestClassifyResponseMatrix(t *testing.T) {
	t.Parallel()

	const nowUnix = int64(1700000000)
	httpDate := time.Unix(nowUnix+180, 0).UTC().Format(http.TimeFormat)

	cases := []struct {
		name          string
		sig           ResponseSignal
		wantKind      Kind
		wantProactive bool
		wantMinNext   int64
	}{
		{
			name:     "http_200_healthy",
			sig:      ResponseSignal{StatusCode: 200, RateLimitRemaining: intPtr(4500), RateLimitResetAtUnix: int64Ptr(nowUnix + 1800)},
			wantKind: KindOK,
		},
		{
			name:          "http_200_proactive_remaining_zero_graphql",
			sig:           ResponseSignal{StatusCode: 200, RateLimitRemaining: intPtr(0), RateLimitResetAtUnix: int64Ptr(nowUnix + 900)},
			wantKind:      KindOK,
			wantProactive: true,
			wantMinNext:   nowUnix + 900,
		},
		{
			name: "http_200_proactive_remaining_zero_header",
			sig: ResponseSignal{
				StatusCode: 200,
				Headers: http.Header{
					"X-Ratelimit-Remaining": []string{"0"},
					"X-Ratelimit-Reset":     []string{"1700000400"},
				},
			},
			wantKind:      KindOK,
			wantProactive: true,
			wantMinNext:   1700000400,
		},
		{
			name:     "http_401_auth",
			sig:      ResponseSignal{StatusCode: 401},
			wantKind: KindAuthOrNotFound,
		},
		{
			name:     "http_404_not_found",
			sig:      ResponseSignal{StatusCode: 404},
			wantKind: KindAuthOrNotFound,
		},
		{
			name:     "http_403_plain_forbidden",
			sig:      ResponseSignal{StatusCode: 403, RESTMessage: "Resource not accessible by integration"},
			wantKind: KindAuthOrNotFound,
		},
		{
			name: "http_403_primary_remaining_zero",
			sig: ResponseSignal{
				StatusCode: 403,
				Headers: http.Header{
					"X-Ratelimit-Remaining": []string{"0"},
					"X-Ratelimit-Reset":     []string{"1700001200"},
				},
			},
			wantKind:    KindRateLimited,
			wantMinNext: 1700001200,
		},
		{
			name: "http_403_retry_after_seconds",
			sig: ResponseSignal{
				StatusCode: 403,
				Headers:    http.Header{"Retry-After": []string{"120"}},
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + 120,
		},
		{
			name: "http_403_retry_after_http_date",
			sig: ResponseSignal{
				StatusCode: 403,
				Headers:    http.Header{"Retry-After": []string{httpDate}},
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + 180,
		},
		{
			name: "http_403_secondary_message_without_retry_after",
			sig: ResponseSignal{
				StatusCode:  403,
				RESTMessage: "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.",
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + DefaultSecondaryCooldownSeconds,
		},
		{
			name: "http_429_secondary_no_headers",
			sig: ResponseSignal{
				StatusCode: 429,
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + DefaultSecondaryCooldownSeconds,
		},
		{
			name: "http_200_graphql_rate_limited_type",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "RATE_LIMITED", Message: "API rate limit exceeded"}},
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + DefaultSecondaryCooldownSeconds,
		},
		{
			name: "http_200_graphql_secondary_message_in_errors",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "", Message: "You have triggered an abuse detection mechanism"}},
			},
			wantKind:    KindRateLimited,
			wantMinNext: nowUnix + DefaultSecondaryCooldownSeconds,
		},
		{
			name: "http_200_graphql_forbidden",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "FORBIDDEN", Message: "forbidden"}},
			},
			wantKind: KindAuthOrNotFound,
		},
		{
			name: "http_200_graphql_insufficient_scopes",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "INSUFFICIENT_SCOPES", Message: "missing scope"}},
			},
			wantKind: KindAuthOrNotFound,
		},
		{
			name: "http_200_graphql_not_found",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "NOT_FOUND", Message: "Could not resolve to a Repository"}},
			},
			wantKind: KindAuthOrNotFound,
		},
		{
			name: "http_200_graphql_other_error_transient",
			sig: ResponseSignal{
				StatusCode:    200,
				GraphQLErrors: []GraphQLError{{Type: "SERVICE_UNAVAILABLE", Message: "try again"}},
			},
			wantKind: KindTransient,
		},
		{
			name:     "http_502_transient",
			sig:      ResponseSignal{StatusCode: 502},
			wantKind: KindTransient,
		},
		{
			name:     "http_400_transient",
			sig:      ResponseSignal{StatusCode: 400},
			wantKind: KindTransient,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cls := ClassifyResponse(tc.sig, nowUnix)
			if cls.Kind != tc.wantKind {
				t.Fatalf("Kind = %v, want %v (reason=%q)", cls.Kind, tc.wantKind, cls.Reason)
			}
			if cls.ProactiveCooldown != tc.wantProactive {
				t.Fatalf("ProactiveCooldown = %v, want %v", cls.ProactiveCooldown, tc.wantProactive)
			}
			if tc.wantMinNext > 0 && cls.NextAllowedAtUnix < tc.wantMinNext {
				t.Fatalf("NextAllowedAtUnix = %d, want >= %d", cls.NextAllowedAtUnix, tc.wantMinNext)
			}
			if tc.wantMinNext == 0 && cls.NextAllowedAtUnix != 0 {
				t.Fatalf("unexpected NextAllowedAtUnix = %d", cls.NextAllowedAtUnix)
			}
		})
	}
}

func TestRecordResponseOnlyPersistsCooldownSignals(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store, err := NewStore(dir, DefaultHost)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Healthy HTTP 200 must NOT write any budget file.
	cls, err := store.RecordResponse(ResponseSignal{
		StatusCode:         200,
		RateLimitRemaining: intPtr(4999),
	}, 1700000000)
	if err != nil || cls.Kind != KindOK {
		t.Fatalf("healthy 200 got (%+v, %v)", cls, err)
	}
	if _, statErr := os.Stat(store.BudgetPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("budget file must not exist after healthy 200")
	}

	// HTTP 403 auth error must NOT write any budget file.
	cls, err = store.RecordResponse(ResponseSignal{
		StatusCode:  403,
		RESTMessage: "Forbidden",
	}, 1700000001)
	if err != nil || cls.Kind != KindAuthOrNotFound {
		t.Fatalf("403 auth got (%+v, %v)", cls, err)
	}
	if _, statErr := os.Stat(store.BudgetPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("budget file must not exist after 403 auth")
	}

	// Proactive remaining==0 on HTTP 200 MUST persist cooldown.
	cls, err = store.RecordResponse(ResponseSignal{
		StatusCode:           200,
		RateLimitRemaining:   intPtr(0),
		RateLimitResetAtUnix: int64Ptr(1700000900),
	}, 1700000002)
	if err != nil || cls.Kind != KindOK || !cls.ProactiveCooldown || cls.NextAllowedAtUnix != 1700000900 {
		t.Fatalf("proactive 200 got (%+v, %v)", cls, err)
	}
	next, active, err := store.CheckCooldown(1700000100)
	if err != nil || !active || next != 1700000900 {
		t.Fatalf("CheckCooldown after proactive got (%d, %v, %v)", next, active, err)
	}
}

func TestBudgetFileCorruptionAndSymlinkRejected(t *testing.T) {
	t.Parallel()

	t.Run("rejects symlinked and non-regular budget path", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store, err := NewStore(dir, DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		target := filepath.Join(dir, "real.json")
		if err := os.WriteFile(target, []byte(`{"schema":"doorman.budget.v1","host":"github.com","next_allowed_at_unix":1,"reason":"x","updated_at_unix":1}`), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if err := os.Symlink(target, store.BudgetPath()); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, _, err := store.CheckCooldown(1); !errors.Is(err, ErrInvalidBudget) || !errors.Is(err, strictjson.ErrSymlink) {
			t.Fatalf("symlink CheckCooldown got %v, want ErrInvalidBudget+ErrSymlink", err)
		}

		// Directory at budget path must also fail closed with ErrNotRegularFile.
		dir2 := t.TempDir()
		store2, err := NewStore(dir2, DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if err := os.Mkdir(store2.BudgetPath(), 0o700); err != nil {
			t.Fatalf("mkdir budget path: %v", err)
		}
		if _, _, err := store2.CheckCooldown(1); !errors.Is(err, ErrInvalidBudget) || !errors.Is(err, strictjson.ErrNotRegularFile) {
			t.Fatalf("directory CheckCooldown got %v, want ErrInvalidBudget+ErrNotRegularFile", err)
		}
	})

	t.Run("CheckCooldown treats corrupt JSON as inactive without modifying disk", func(t *testing.T) {
		t.Parallel()
		for _, payload := range []string{
			`not-json`,
			`[]`,
			`{"schema":"doorman.budget.v1","host":"github.com","next_allowed_at_unix":1,"reason":"x","updated_at_unix":1,"extra":1}`,
			`{"schema":"wrong","host":"github.com","next_allowed_at_unix":1,"reason":"x","updated_at_unix":1}`,
			`{"schema":"doorman.budget.v1","host":"other","next_allowed_at_unix":1,"reason":"x","updated_at_unix":1}`,
		} {
			dir := t.TempDir()
			store, _ := NewStore(dir, DefaultHost)
			if err := os.WriteFile(store.BudgetPath(), []byte(payload), 0o600); err != nil {
				t.Fatalf("write payload: %v", err)
			}
			// Internal parser detects ErrInvalidBudget.
			if _, _, err := store.readBudgetFile(); !errors.Is(err, ErrInvalidBudget) {
				t.Errorf("readBudgetFile(%s): got %v, want ErrInvalidBudget", payload, err)
			}
			// Read-only CheckCooldown treats corrupt JSON as inactive and does not mutate disk.
			next, active, err := store.CheckCooldown(1700000000)
			if err != nil || active || next != 0 {
				t.Errorf("CheckCooldown(%s): got (%d, %v, %v), want (0, false, nil)", payload, next, active, err)
			}
			after, readErr := os.ReadFile(store.BudgetPath())
			if readErr != nil || string(after) != payload {
				t.Errorf("CheckCooldown mutated corrupt file: got (%q, %v), want %q", string(after), readErr, payload)
			}
			// Subsequent RecordCooldown heals the file atomically.
			merged, recErr := store.RecordCooldown(1700000060, "http_429", 1700000000)
			if recErr != nil || merged != 1700000060 {
				t.Errorf("RecordCooldown heal(%s): got (%d, %v)", payload, merged, recErr)
			}
			next2, active2, err2 := store.CheckCooldown(1700000010)
			if err2 != nil || !active2 || next2 != 1700000060 {
				t.Errorf("CheckCooldown after heal(%s): got (%d, %v, %v)", payload, next2, active2, err2)
			}
		}
	})

	t.Run("ParseResetTimestamp", func(t *testing.T) {
		t.Parallel()
		if ts, ok := ParseResetTimestamp("2026-12-17T18:59:33Z"); !ok || ts <= 0 {
			t.Fatalf("valid RFC3339 got (%d, %v)", ts, ok)
		}
		if _, ok := ParseResetTimestamp(""); ok {
			t.Fatalf("empty string should fail")
		}
		if _, ok := ParseResetTimestamp("not-a-timestamp"); ok {
			t.Fatalf("invalid timestamp should fail")
		}
	})
}

func TestCooldownClampingOverflowAndEdgeCases(t *testing.T) {
	t.Parallel()

	const nowUnix = int64(1700000000)

	t.Run("saturating Retry-After clamps huge integers and year-9999 dates", func(t *testing.T) {
		t.Parallel()
		for _, hdrVal := range []string{
			"9223372036854775807",
			"99999999999999999999999999",
			"Fri, 31 Dec 9999 23:59:59 GMT",
		} {
			cls := ClassifyResponse(ResponseSignal{
				StatusCode: 429,
				Headers:    http.Header{"Retry-After": []string{hdrVal}},
			}, nowUnix)
			if cls.Kind != KindRateLimited {
				t.Fatalf("Retry-After %q: kind = %v, want KindRateLimited", hdrVal, cls.Kind)
			}
			want := nowUnix + MaxSecondaryCooldownSeconds
			if cls.NextAllowedAtUnix != want {
				t.Errorf("Retry-After %q: NextAllowedAtUnix = %d, want clamped %d", hdrVal, cls.NextAllowedAtUnix, want)
			}
		}

		// Negative, past HTTP-date, and garbage Retry-After fall back to default secondary cooldown.
		for _, hdrVal := range []string{"-50", "0", "Thu, 01 Jan 1970 00:00:00 GMT", "not-a-date"} {
			cls := ClassifyResponse(ResponseSignal{
				StatusCode: 429,
				Headers:    http.Header{"Retry-After": []string{hdrVal}},
			}, nowUnix)
			want := nowUnix + DefaultSecondaryCooldownSeconds
			if cls.NextAllowedAtUnix != want {
				t.Errorf("Retry-After %q: got %d, want %d", hdrVal, cls.NextAllowedAtUnix, want)
			}
		}
	})

	t.Run("secondary limit with remaining > 0 ignores 1h X-RateLimit-Reset", func(t *testing.T) {
		t.Parallel()
		cls := ClassifyResponse(ResponseSignal{
			StatusCode: 429,
			Headers: http.Header{
				"X-Ratelimit-Remaining": []string{"4500"},
				"X-Ratelimit-Reset":     []string{"1700003000"},
			},
		}, nowUnix)
		if cls.Kind != KindRateLimited || cls.NextAllowedAtUnix != nowUnix+DefaultSecondaryCooldownSeconds {
			t.Fatalf("got (%v, %d), want (KindRateLimited, %d)", cls.Kind, cls.NextAllowedAtUnix, nowUnix+DefaultSecondaryCooldownSeconds)
		}

		// Primary limit with far-future reset clamps to MaxPrimaryCooldownSeconds.
		clsPrim := ClassifyResponse(ResponseSignal{
			StatusCode: 403,
			Headers: http.Header{
				"X-Ratelimit-Remaining": []string{"0"},
				"X-Ratelimit-Reset":     []string{"9999999999"},
			},
		}, nowUnix)
		if clsPrim.NextAllowedAtUnix != nowUnix+MaxPrimaryCooldownSeconds {
			t.Fatalf("primary clamp got %d, want %d", clsPrim.NextAllowedAtUnix, nowUnix+MaxPrimaryCooldownSeconds)
		}
	})

	t.Run("GraphQL FORBIDDEN and NOT_FOUND echoing rate limit phrase stay KindAuthOrNotFound", func(t *testing.T) {
		t.Parallel()
		for _, errType := range []string{"FORBIDDEN", "INSUFFICIENT_SCOPES", "NOT_FOUND"} {
			cls := ClassifyResponse(ResponseSignal{
				StatusCode: 200,
				GraphQLErrors: []GraphQLError{{
					Type:    errType,
					Message: "Could not resolve repository 'org/rate-limit-exceeded' (secondary rate limit)",
				}},
			}, nowUnix)
			if cls.Kind != KindAuthOrNotFound {
				t.Errorf("%s echoed phrase got kind %v, want KindAuthOrNotFound", errType, cls.Kind)
			}
		}
	})

	t.Run("CheckCooldown clamps persisted far-future value and RecordCooldown self-heals corrupt JSON", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store, err := NewStore(dir, DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		farFuture := `{"schema":"doorman.budget.v1","host":"github.com","next_allowed_at_unix":253402300799,"reason":"x","updated_at_unix":1700000000}`
		if err := os.WriteFile(store.BudgetPath(), []byte(farFuture), 0o600); err != nil {
			t.Fatalf("write far-future budget: %v", err)
		}
		next, active, err := store.CheckCooldown(nowUnix)
		if err != nil || !active || next != nowUnix+MaxPrimaryCooldownSeconds {
			t.Fatalf("CheckCooldown far-future got (%d, %v, %v), want clamped %d", next, active, err, nowUnix+MaxPrimaryCooldownSeconds)
		}

		// Corrupt budget JSON is self-healed on RecordCooldown, and unsafe reason is normalized.
		if err := os.WriteFile(store.BudgetPath(), []byte("{corrupt"), 0o600); err != nil {
			t.Fatalf("write corrupt: %v", err)
		}
		merged, err := store.RecordCooldown(nowUnix+120, "INVALID REASON\n!", nowUnix)
		if err != nil || merged != nowUnix+120 {
			t.Fatalf("RecordCooldown self-heal got (%d, %v)", merged, err)
		}
		raw, err := os.ReadFile(store.BudgetPath())
		if err != nil {
			t.Fatalf("read healed budget: %v", err)
		}
		if string(raw) == "" || !bytesContains(raw, `"reason":"rate_limited"`) {
			t.Fatalf("expected normalized reason in %s", string(raw))
		}
	})

	t.Run("RecordCooldown refuses symlinked lock file and symlinked budget file", func(t *testing.T) {
		t.Parallel()
		dir1 := t.TempDir()
		store1, _ := NewStore(dir1, DefaultHost)
		target := filepath.Join(dir1, "real-lock")
		_ = os.WriteFile(target, nil, 0o600)
		_ = os.Symlink(target, filepath.Join(dir1, "budget-github.com.lock"))
		if _, err := store1.RecordCooldown(nowUnix+60, "test", nowUnix); err == nil {
			t.Fatal("expected symlinked lock file to be rejected via O_NOFOLLOW")
		}

		dir2 := t.TempDir()
		store2, _ := NewStore(dir2, DefaultHost)
		target2 := filepath.Join(dir2, "real-budget.json")
		_ = os.WriteFile(target2, []byte("{}"), 0o600)
		_ = os.Symlink(target2, store2.BudgetPath())
		if _, err := store2.RecordCooldown(nowUnix+60, "test", nowUnix); err == nil {
			t.Fatal("expected symlinked budget file to be rejected")
		}
	})
}

func bytesContains(b []byte, sub string) bool {
	return len(b) >= len(sub) && stringContains(string(b), sub)
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
