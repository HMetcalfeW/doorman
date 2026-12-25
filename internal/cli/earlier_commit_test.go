package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/github"
)

func TestWaitHeldByEarlierCommitChangeRequest(t *testing.T) {
	t.Parallel()

	review := func(id uint64, state, commit string, at int64) eval.Review {
		return eval.Review{
			ID: "REV_" + state, FullDatabaseID: id, State: state, SubmittedAtUnix: at,
			CommitOID: commit, AuthorAssociation: "MEMBER",
			Author: &eval.Actor{TypeName: "User", Login: "maintainer", DatabaseID: 2002},
		}
	}
	request := review(500, "CHANGES_REQUESTED", cliOtherOID, 1699999000)

	cases := []struct {
		name     string
		reviews  []eval.Review
		latest   []eval.Review
		wantCode int
		want     eval.Outcome // empty means the phase passes
		blocked  []string
	}{
		{
			name:     "held until timeout",
			reviews:  []eval.Review{request},
			latest:   []eval.Review{request},
			wantCode: ExitTimeout,
			want:     eval.OutcomePending,
			blocked:  []string{"changes_requested_earlier_commit:maintainer"},
		},
		{
			name:     "cleared by a later approval",
			reviews:  []eval.Review{request, review(501, "APPROVED", cliHeadOID, 1699999500)},
			latest:   []eval.Review{review(501, "APPROVED", cliHeadOID, 1699999500)},
			wantCode: ExitOK,
			blocked:  []string{},
		},
	}

	for _, tc := range cases {
		for phase, pass := range map[string]eval.Outcome{"review": eval.OutcomeReviewPassed, "merge": eval.OutcomeReadyToMerge} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ff := &fakeFetcher{
					fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
						return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
							s.ReviewDecision = ""
							s.Reviews = tc.reviews
							s.LatestOpinionatedReviews = tc.latest
						}), nil
					},
				}
				var stdout, stderr bytes.Buffer
				code := Run([]string{
					"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", phase, "--timeout", "5m",
				}, &stdout, &stderr, makeTestDeps(t, t.TempDir(), newFakeClock(1700000000), ff))
				if code != tc.wantCode {
					t.Fatalf("code = %d, want %d (stderr=%q stdout=%q)", code, tc.wantCode, stderr.String(), stdout.String())
				}
				var v eval.Verdict
				if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
					t.Fatalf("unmarshal verdict %q: %v", stdout.String(), err)
				}
				want := tc.want
				if want == "" {
					want = pass
				}
				if v.Outcome != want || !reflect.DeepEqual(v.BlockedBy, tc.blocked) {
					t.Errorf("got (%q, blocked=%v), want (%q, blocked=%v)", v.Outcome, v.BlockedBy, want, tc.blocked)
				}
				if tc.wantCode == ExitTimeout && v.WaitedSeconds != 300 {
					t.Errorf("waited_seconds = %d, want 300", v.WaitedSeconds)
				}
			})
		}
	}
}
