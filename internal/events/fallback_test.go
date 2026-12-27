package events

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestFallbackFromFixtures(t *testing.T) {
	t.Parallel()

	// A status of -1 stands for a child that a signal ended while it was still
	// running; an empty word means the lease only ended.
	tests := []struct {
		file   string
		status int
		want   Word
	}{
		{"captured-attach-then-timeout.stderr.txt", 8, ""},
		{"captured-attach-then-timeout-home-path-only.stderr.txt", 8, ""},
		{"captured-create-hangs-then-timeout.stderr.txt", 8, ""},
		{"captured-create-refused-then-timeout.stderr.txt", 8, ""},
		{"captured-reconnect-idle-then-timeout.stderr.txt", 8, ""},
		{"captured-reconnect-refused-then-timeout.stderr.txt", 8, ""},
		{"from-source-not-enabled.stderr.txt", 1, WordNotEnabled},
		{"from-source-not-enabled-with-error-item.stderr.txt", 1, WordNotEnabled},
		{"from-source-auth-401-login.stderr.txt", 1, WordAuth},
		{"from-source-auth-401-refreshable-token.stderr.txt", 1, WordAuth},
		{"from-source-auth-none.stderr.txt", 4, WordAuth},
		{"from-source-limit.stderr.txt", 1, WordLimit},
		{"from-source-deleted.stderr.txt", 1, WordDeleted},
		{"from-source-access-revoked.stderr.txt", 1, WordStreamDied},
		{"from-source-not-found-pull-request.stderr.txt", 1, WordStreamDied},
		{"from-source-reconnect-server-end.stderr.txt", -1, WordStreamDied},
		{"from-source-recreated.stderr.txt", -1, WordStreamDied},
	}

	listed := map[string]bool{"captured-event-check-suite-success.stdout.jsonl": true}
	for _, tc := range tests {
		listed[tc.file] = true
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			var lease Lease
			lease.Started(time.Unix(1700000000, 0))
			word, fell := lease.Exited(tc.status, fixture(t, tc.file))
			if word != tc.want || fell != (tc.want != "") {
				t.Fatalf("Exited = (%q, %v), want %q", word, fell, tc.want)
			}
		})
	}

	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	for _, entry := range entries {
		if !listed[entry.Name()] {
			t.Errorf("fixture %s is not exercised", entry.Name())
		}
	}
}

func TestFallbackWord(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		stderr string
		want   Word
	}{
		{"no stderr", 1, "", WordStreamDied},
		{"case is ignored", 1, "Event Subscriptions Are NOT ENABLED For This Account", WordNotEnabled},
		{"a scope hint does not hide not_enabled", 1,
			"HTTP 403: Event subscriptions are not enabled for this account\ngh auth refresh -s x", WordNotEnabled},
		{"only the text of gh marks a limit", 1, "HTTP 422: Unsupported event types", WordStreamDied},
		{"a 403 is not an auth failure", 1, "HTTP 403: Forbidden", WordStreamDied},
		{"no login, whatever the text says", 4, "", WordAuth},
		{"a signal", -1, "", WordStreamDied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FallbackWord(tc.status, []byte(tc.stderr)); got != tc.want {
				t.Fatalf("FallbackWord(%d, %q) = %q, want %q", tc.status, strings.TrimSpace(tc.stderr), got, tc.want)
			}
		})
	}
}
