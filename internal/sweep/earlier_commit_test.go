package sweep

import (
	"context"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/github"
	"github.com/HMetcalfeW/doorman/internal/registry"
)

func TestSweepWithdrawsReportedPassOnEarlierCommitChangeRequest(t *testing.T) {
	cases := []struct {
		phase eval.Phase
		kind  externalwire.Kind
	}{
		{phase: eval.PhaseReview, kind: externalwire.KindReviewPassed},
		{phase: eval.PhaseMerge, kind: externalwire.KindReadyToMerge},
	}

	for _, tc := range cases {
		t.Run(string(tc.phase), func(t *testing.T) {
			home := t.TempDir()
			store, err := registry.NewStore(home)
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}
			clk := newFakeClock(1700000000)
			wid, _ := seedWatch(t, store, 801, 31, swHeadOID, tc.phase, clk.Now().Unix())
			sender := &fakeSender{}

			held := false
			fetcher := &fakeBatchFetcher{
				batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
							s.ReviewDecision = ""
							if !held {
								return
							}
							request := eval.Review{
								ID: "REV_1", FullDatabaseID: 500, State: "CHANGES_REQUESTED",
								SubmittedAtUnix: 1699999000, CommitOID: swHeadOID2, AuthorAssociation: "MEMBER",
								Author: &eval.Actor{TypeName: "User", Login: "maintainer", DatabaseID: 2002},
							}
							s.Reviews = []eval.Review{request}
							s.LatestOpinionatedReviews = []eval.Review{request}
						})},
					}, nil
				},
			}
			eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
			tick := func() externalwire.Frame {
				t.Helper()
				clk.Advance(60 * time.Second)
				if _, err := eng.RunOnce(context.Background()); err != nil {
					t.Fatalf("RunOnce: %v", err)
				}
				return sender.LastFrame(t, clk.Now().Unix())
			}

			tick()
			passed := tick()
			if len(passed.Notices) != 1 || passed.Notices[0].Kind != tc.kind {
				t.Fatalf("expected a settled %s notice, got %+v", tc.kind, passed.Notices)
			}
			if again := tick(); len(again.Notices) != 1 || !again.Notices[0].Reconcile {
				t.Fatalf("expected the reported pass to be retained, got %+v", again.Notices)
			}

			held = true
			for i := 0; i < 3; i++ {
				if f := tick(); len(f.Notices) != 0 {
					t.Fatalf("held tick %d still reports: %+v", i, f.Notices)
				}
			}
			reg, err := store.Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			w := reg.Watches[wid]
			if w == nil || w.ActiveNotice != nil || w.SavedPositive != nil || w.LastSettledOutcomeKey != "" {
				t.Fatalf("held watch keeps pass state: %+v", w)
			}
		})
	}
}
