package eval

import (
	"reflect"
	"slices"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/config"
)

const (
	earlierAt = int64(1700000100)
	laterAt   = int64(1700000200)

	heldReason = "changes_requested_earlier_commit:maintainer"
)

func maintainerActor() *Actor {
	return &Actor{TypeName: "User", Login: "maintainer", DatabaseID: 2002}
}

func reviewBy(actor *Actor, id uint64, state, commit string, at int64) Review {
	return Review{
		ID: "REV_" + state, FullDatabaseID: id, State: state, SubmittedAtUnix: at,
		CommitOID: commit, Author: actor, AuthorAssociation: "MEMBER",
		Body: "PRIVATE_PROSE_SHOULD_NEVER_APPEAR",
	}
}

func earlierRequest() Review {
	return reviewBy(maintainerActor(), 500, "CHANGES_REQUESTED", testOtherOID, earlierAt)
}

func setReviews(in *EvalInput, reviews, latest []Review) {
	in.Snapshot.Reviews = reviews
	in.Snapshot.LatestOpinionatedReviews = latest
}

// ungatedInput passes in both phases with no GitHub review decision.
func ungatedInput(t *testing.T, phase Phase) EvalInput {
	t.Helper()
	in := makeCleanInput(t, phase)
	in.Snapshot.ReviewDecision = ""
	return in
}

func passFor(phase Phase) Outcome {
	if phase == PhaseReview {
		return OutcomeReviewPassed
	}
	return OutcomeReadyToMerge
}

func TestEarlierCommitChangeRequestHoldsPass(t *testing.T) {
	t.Parallel()

	author := &Actor{TypeName: "User", Login: "author-user", DatabaseID: 1001}
	outsider := &Actor{TypeName: "User", Login: "driveby", DatabaseID: 9001}
	other := &Actor{TypeName: "User", Login: "other-maintainer", DatabaseID: 3003}

	both := func(in *EvalInput, reviews ...Review) { setReviews(in, reviews, reviews) }
	// allow lists actor next to a second allowed actor whose head approval
	// satisfies the merge signal.
	allow := func(t *testing.T, in *EvalInput, actor *Actor) {
		t.Helper()
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.MergeSignal = config.MergeSignalPolicy{
				Mode: config.MergeSignalApproval,
				AllowedActors: []config.ActorRef{
					{ActorType: config.ActorTypeUser, DatabaseID: actor.DatabaseID},
					{ActorType: config.ActorTypeUser, DatabaseID: other.DatabaseID},
				},
			}
			uc.Hosts[config.DefaultHost] = hp
		})
	}
	association := func(value string) func(*testing.T, *EvalInput) {
		return func(_ *testing.T, in *EvalInput) {
			r := earlierRequest()
			r.AuthorAssociation = value
			both(in, r)
		}
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, in *EvalInput)
		held  string
	}{
		{name: "owner", setup: association("OWNER"), held: heldReason},
		{name: "member", setup: association("MEMBER"), held: heldReason},
		{name: "collaborator", setup: association("COLLABORATOR"), held: heldReason},
		{name: "contributor does not hold", setup: association("CONTRIBUTOR")},
		{name: "no association does not hold", setup: association("NONE")},
		{
			name: "allowed actor",
			setup: func(t *testing.T, in *EvalInput) {
				allow(t, in, outsider)
				r := reviewBy(outsider, 500, "CHANGES_REQUESTED", testOtherOID, earlierAt)
				r.AuthorAssociation = "NONE"
				both(in, r, reviewBy(other, 501, "APPROVED", testHeadOID, laterAt))
			},
			held: "changes_requested_earlier_commit:driveby",
		},
		{
			name: "configured comment_score reviewer that passes on score",
			setup: func(t *testing.T, in *EvalInput) {
				bot := &Actor{TypeName: "Bot", Login: "score-bot", DatabaseID: 12345678}
				in.Policy = makePolicy(t, func(uc *config.UserConfig) {
					hp := uc.Hosts[config.DefaultHost]
					hp.Reviewers = []config.ReviewerRule{{
						Name: "score-bot", Mode: config.ReviewerModeCommentScore,
						ActorType: config.ActorTypeBot, DatabaseID: bot.DatabaseID,
						ScoreBlockRegex: `score=(?P<score>[0-9.]+) sha=(?P<sha>[0-9a-f]{40})`,
						MinScore:        85,
					}}
					uc.Hosts[config.DefaultHost] = hp
				})
				in.Snapshot.IssueComments = []IssueComment{{
					ID: "IC_1", FullDatabaseID: 900, CreatedAtUnix: laterAt,
					Author: bot, Body: "score=95 sha=" + testHeadOID,
				}}
				r := reviewBy(bot, 500, "CHANGES_REQUESTED", testOtherOID, earlierAt)
				r.AuthorAssociation = "NONE"
				both(in, r)
			},
			held: "changes_requested_earlier_commit:score-bot",
		},
		{
			name: "PR author with maintainer association does not hold",
			setup: func(_ *testing.T, in *EvalInput) {
				both(in, reviewBy(author, 500, "CHANGES_REQUESTED", testOtherOID, earlierAt))
			},
		},
		{
			name: "PR author in allowed_actors does not hold",
			setup: func(t *testing.T, in *EvalInput) {
				allow(t, in, author)
				both(in,
					reviewBy(author, 500, "CHANGES_REQUESTED", testOtherOID, earlierAt),
					reviewBy(other, 501, "APPROVED", testHeadOID, laterAt))
			},
		},
		{
			name: "present only in reviews",
			setup: func(_ *testing.T, in *EvalInput) {
				setReviews(in, []Review{earlierRequest()}, nil)
			},
			held: heldReason,
		},
		{
			name: "present only in latest opinionated reviews",
			setup: func(_ *testing.T, in *EvalInput) {
				setReviews(in, nil, []Review{earlierRequest()})
			},
			held: heldReason,
		},
		{
			name: "later comment does not clear",
			setup: func(_ *testing.T, in *EvalInput) {
				comment := reviewBy(maintainerActor(), 501, "COMMENTED", testHeadOID, laterAt)
				setReviews(in, []Review{earlierRequest(), comment}, []Review{earlierRequest()})
			},
			held: heldReason,
		},
		{
			name: "earlier approval does not clear",
			setup: func(_ *testing.T, in *EvalInput) {
				approval := reviewBy(maintainerActor(), 499, "APPROVED", testOtherOID, earlierAt-50)
				setReviews(in, []Review{approval, earlierRequest()}, []Review{earlierRequest()})
			},
			held: heldReason,
		},
		{
			name: "earlier dismissed review does not clear",
			setup: func(_ *testing.T, in *EvalInput) {
				old := reviewBy(maintainerActor(), 499, "DISMISSED", testOtherOID, earlierAt-50)
				setReviews(in, []Review{old, earlierRequest()}, []Review{earlierRequest()})
			},
			held: heldReason,
		},
		{
			name: "another actor's approval does not clear",
			setup: func(_ *testing.T, in *EvalInput) {
				both(in, earlierRequest(), reviewBy(other, 501, "APPROVED", testHeadOID, laterAt))
			},
			held: heldReason,
		},
		{
			name: "later approval of the head clears",
			setup: func(_ *testing.T, in *EvalInput) {
				approval := reviewBy(maintainerActor(), 501, "APPROVED", testHeadOID, laterAt)
				setReviews(in, []Review{earlierRequest(), approval}, []Review{approval})
			},
		},
		{
			name: "later approval of an earlier commit clears",
			setup: func(_ *testing.T, in *EvalInput) {
				approval := reviewBy(maintainerActor(), 501, "APPROVED", testOtherOID, laterAt)
				setReviews(in, []Review{earlierRequest(), approval}, []Review{approval})
			},
		},
		{
			name: "later approval seen only by latest opinionated reviews clears",
			setup: func(_ *testing.T, in *EvalInput) {
				approval := reviewBy(maintainerActor(), 501, "APPROVED", testOtherOID, laterAt)
				setReviews(in, []Review{earlierRequest()}, []Review{approval})
			},
		},
		{
			name: "later approval seen only by reviews clears",
			setup: func(_ *testing.T, in *EvalInput) {
				approval := reviewBy(maintainerActor(), 501, "APPROVED", testOtherOID, laterAt)
				setReviews(in, []Review{approval}, []Review{earlierRequest()})
			},
		},
		{
			name: "later approval that was dismissed still clears",
			setup: func(_ *testing.T, in *EvalInput) {
				dismissed := reviewBy(maintainerActor(), 501, "DISMISSED", testOtherOID, laterAt)
				setReviews(in, []Review{earlierRequest(), dismissed}, nil)
			},
		},
		{
			name: "dismissed request clears",
			setup: func(_ *testing.T, in *EvalInput) {
				dismissed := earlierRequest()
				dismissed.State = "DISMISSED"
				setReviews(in, []Review{dismissed}, nil)
			},
		},
		{
			name: "dismissing the latest request clears the ones before it",
			setup: func(_ *testing.T, in *EvalInput) {
				dismissed := reviewBy(maintainerActor(), 501, "DISMISSED", testOtherOID, laterAt)
				setReviews(in, []Review{earlierRequest(), dismissed}, nil)
			},
		},
		{
			name: "request after a dismissal holds",
			setup: func(_ *testing.T, in *EvalInput) {
				dismissed := reviewBy(maintainerActor(), 499, "DISMISSED", testOtherOID, earlierAt-50)
				setReviews(in, []Review{dismissed, earlierRequest()}, []Review{dismissed, earlierRequest()})
			},
			held: heldReason,
		},
	}

	for _, tc := range cases {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			t.Run(string(phase)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				in := ungatedInput(t, phase)
				tc.setup(t, &in)
				got := EvaluateStageA(in)

				if tc.held == "" {
					if got.Outcome != passFor(phase) || len(got.BlockedBy) != 0 {
						t.Fatalf("got (%q, blocked=%v), want %q", got.Outcome, got.BlockedBy, passFor(phase))
					}
					return
				}
				if got.Outcome != OutcomePending || got.SemanticState != SemanticPending ||
					got.CanonicalReasonKey != "pending:changes_requested_earlier_commit" {
					t.Fatalf("got (%q,%q,%q), want held pending", got.Outcome, got.SemanticState, got.CanonicalReasonKey)
				}
				if !reflect.DeepEqual(got.BlockedBy, []string{tc.held}) {
					t.Errorf("blocked_by = %v, want [%s]", got.BlockedBy, tc.held)
				}
				if code := got.Outcome.ExitCodeWithTimeout(true); code != ExitTimeout {
					t.Errorf("wait exit code = %d, want %d", code, ExitTimeout)
				}
			})
		}
	}
}

func TestNewerChangeRequestSpeaksForActor(t *testing.T) {
	t.Parallel()

	request := func(id uint64, commit string, at int64) Review {
		return reviewBy(maintainerActor(), id, "CHANGES_REQUESTED", commit, at)
	}
	dismissed := func(r Review) Review {
		r.State = "DISMISSED"
		return r
	}
	between := dismissed(request(501, testOtherOID, earlierAt+50))
	onHead := request(502, testHeadOID, laterAt)
	onSecondCommit := request(502, testMergeOID, laterAt)

	cases := []struct {
		name    string
		reviews []Review
		latest  []Review
		want    Outcome // empty means the phase passes
	}{
		{
			name:    "newer head request only in latest",
			reviews: []Review{earlierRequest()},
			latest:  []Review{onHead},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "newer head request only in latest after a dismissal",
			reviews: []Review{earlierRequest(), between},
			latest:  []Review{onHead},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "newer earlier-commit request only in latest after a dismissal",
			reviews: []Review{earlierRequest(), between},
			latest:  []Review{onSecondCommit},
			want:    OutcomePending,
		},
		{
			name:    "newer earlier-commit request in latest does not replace an older head request",
			reviews: []Review{request(500, testHeadOID, earlierAt)},
			latest:  []Review{onSecondCommit},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "older request in latest does not replace a newer head request",
			reviews: []Review{onHead},
			latest:  []Review{earlierRequest()},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "newer request live in latest and dismissed in reviews after an older one",
			reviews: []Review{earlierRequest(), dismissed(onHead)},
			latest:  []Review{onHead},
		},
		{
			name:    "only head request live in latest and dismissed in reviews",
			reviews: []Review{dismissed(onHead)},
			latest:  []Review{onHead},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "earlier-commit request live in latest and dismissed in reviews",
			reviews: []Review{dismissed(earlierRequest())},
			latest:  []Review{earlierRequest()},
		},
		{
			name:    "head request live in reviews and dismissed in latest",
			reviews: []Review{onHead},
			latest:  []Review{dismissed(onHead)},
			want:    OutcomeChangesRequested,
		},
		{
			name:    "earlier-commit request live in reviews and dismissed in latest",
			reviews: []Review{earlierRequest()},
			latest:  []Review{dismissed(earlierRequest())},
		},
	}

	for _, tc := range cases {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			t.Run(string(phase)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				in := ungatedInput(t, phase)
				setReviews(&in, tc.reviews, tc.latest)
				got := EvaluateStageA(in)

				want, blocked := tc.want, []string{}
				switch tc.want {
				case "":
					want = passFor(phase)
				case OutcomeChangesRequested:
					blocked = []string{"changes_requested:maintainer"}
				case OutcomePending:
					blocked = []string{heldReason}
				}
				if got.Outcome != want || !reflect.DeepEqual(got.BlockedBy, blocked) {
					t.Errorf("got (%q, blocked=%v), want (%q, blocked=%v)", got.Outcome, got.BlockedBy, want, blocked)
				}
			})
		}
	}
}

func TestEarlierCommitChangeRequestKeepsPrecedence(t *testing.T) {
	t.Parallel()

	reviewOnly := []Phase{PhaseReview, PhaseMerge}
	mergeOnly := []Phase{PhaseMerge}
	other := &Actor{TypeName: "User", Login: "other-maintainer", DatabaseID: 3003}

	cases := []struct {
		name       string
		phases     []Phase
		setup      func(t *testing.T, in *EvalInput)
		want       Outcome
		wantAtGate Outcome
	}{
		{name: "merged", phases: reviewOnly, want: OutcomeMerged, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.State = "MERGED"
			in.Snapshot.MergeCommitOID = testMergeOID
		}},
		{name: "merged different head", phases: reviewOnly, want: OutcomeMergedDifferentHead, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.State = "MERGED"
		}},
		{name: "closed", phases: reviewOnly, want: OutcomeClosed, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.State = "CLOSED"
		}},
		{name: "stale head", phases: reviewOnly, want: OutcomeStaleHead, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.HeadRefOID = testMergeOID
		}},
		{name: "permanent incomplete", phases: reviewOnly, want: OutcomeIncompleteSnapshot, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.Complete = false
			in.Snapshot.IncompletePermanent = true
		}},
		{name: "transient incomplete", phases: reviewOnly, want: OutcomeIncompleteSnapshot, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.Complete = false
		}},
		{name: "conflict", phases: reviewOnly, want: OutcomeConflict, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.Mergeable = "CONFLICTING"
		}},
		{name: "ci_failed", phases: reviewOnly, want: OutcomeCIFailed, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
		}},
		{name: "another maintainer's request on the head", phases: reviewOnly, want: OutcomeChangesRequested, setup: func(_ *testing.T, in *EvalInput) {
			r := reviewBy(other, 600, "CHANGES_REQUESTED", testHeadOID, laterAt)
			in.Snapshot.Reviews = append(in.Snapshot.Reviews, r)
			in.Snapshot.LatestOpinionatedReviews = append(in.Snapshot.LatestOpinionatedReviews, r)
		}},
		{name: "same maintainer's later request on the head", phases: reviewOnly, want: OutcomeChangesRequested, setup: func(_ *testing.T, in *EvalInput) {
			r := reviewBy(maintainerActor(), 600, "CHANGES_REQUESTED", testHeadOID, laterAt)
			in.Snapshot.Reviews = append(in.Snapshot.Reviews, r)
			in.Snapshot.LatestOpinionatedReviews = []Review{r}
		}},
		{name: "unresolved thread", phases: reviewOnly, want: OutcomeChangesRequested, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.ReviewThreads = []ReviewThread{{ID: "T_1", Path: "a.go", Author: other}}
		}},
		{name: "needs_update", phases: mergeOnly, want: OutcomeNeedsUpdate, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.MergeStateStatus = "BEHIND"
		}},
		{name: "draft", phases: mergeOnly, want: OutcomePending, wantAtGate: OutcomeAwaitingHuman, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.IsDraft = true
			in.Snapshot.MergeStateStatus = "DRAFT"
		}},
		{name: "queued", phases: mergeOnly, want: OutcomePending, wantAtGate: OutcomeAwaitingHuman, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.IsInMergeQueue = true
		}},
		{name: "review required", phases: mergeOnly, want: OutcomePending, wantAtGate: OutcomeAwaitingHuman, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.ReviewDecision = "REVIEW_REQUIRED"
		}},
		{name: "GitHub still reports changes requested", phases: mergeOnly, want: OutcomePending, wantAtGate: OutcomeAwaitingHuman, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.ReviewDecision = "CHANGES_REQUESTED"
		}},
		{name: "awaiting merge signal", phases: mergeOnly, want: OutcomePending, wantAtGate: OutcomeAwaitingHuman, setup: func(t *testing.T, in *EvalInput) {
			t.Helper()
			in.Policy = makePolicy(t, func(uc *config.UserConfig) {
				hp := uc.Hosts[config.DefaultHost]
				hp.MergeSignal = config.MergeSignalPolicy{
					Mode:          config.MergeSignalApproval,
					AllowedActors: []config.ActorRef{{ActorType: config.ActorTypeUser, DatabaseID: other.DatabaseID}},
				}
				uc.Hosts[config.DefaultHost] = hp
			})
		}},
		{name: "unstable", phases: reviewOnly, want: OutcomePending, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.MergeStateStatus = "UNSTABLE"
		}},
		{name: "blocked other", phases: mergeOnly, want: OutcomePending, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.MergeStateStatus = "BLOCKED"
		}},
		{name: "inconsistent merge state", phases: mergeOnly, want: OutcomePending, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.MergeStateStatus = "UNKNOWN"
		}},
		{name: "unknown enum", phases: reviewOnly, want: OutcomePending, setup: func(_ *testing.T, in *EvalInput) {
			in.Snapshot.Mergeable = "MAYBE"
		}},
	}

	for _, tc := range cases {
		for _, phase := range tc.phases {
			for _, exitOnGate := range []bool{false, true} {
				name := string(phase) + "/" + tc.name
				if exitOnGate {
					name += "/exit on human gate"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					evaluate := func(reviews ...Review) StageAResult {
						in := ungatedInput(t, phase)
						in.ExitOnHumanGate = exitOnGate
						setReviews(&in, slices.Clone(reviews), slices.Clone(reviews))
						tc.setup(t, &in)
						return EvaluateStageA(in)
					}
					without, with := evaluate(), evaluate(earlierRequest())

					want := tc.want
					if exitOnGate && tc.wantAtGate != "" {
						want = tc.wantAtGate
					}
					if with.Outcome != want {
						t.Fatalf("outcome = %q, want %q", with.Outcome, want)
					}
					if with.Outcome != without.Outcome || with.SemanticState != without.SemanticState ||
						with.CanonicalReasonKey != without.CanonicalReasonKey ||
						!reflect.DeepEqual(with.BlockedBy, without.BlockedBy) {
						t.Errorf("earlier request changed the verdict: (%q,%q,%q,%v), want (%q,%q,%q,%v)",
							with.Outcome, with.SemanticState, with.CanonicalReasonKey, with.BlockedBy,
							without.Outcome, without.SemanticState, without.CanonicalReasonKey, without.BlockedBy)
					}
				})
			}
		}
	}
}

func TestEarlierCommitChangeRequestNamedWhileWaiting(t *testing.T) {
	t.Parallel()

	formalReviewer := func(t *testing.T, in *EvalInput) {
		t.Helper()
		in.Policy = makePolicy(t, func(uc *config.UserConfig) {
			hp := uc.Hosts[config.DefaultHost]
			hp.Reviewers = []config.ReviewerRule{{
				Name: "lead", Mode: config.ReviewerModeFormalReview,
				ActorType: config.ActorTypeUser, DatabaseID: maintainerActor().DatabaseID,
			}}
			uc.Hosts[config.DefaultHost] = hp
		})
	}
	runningCheck := func(_ *testing.T, in *EvalInput) {
		in.Snapshot.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
		in.Snapshot.HeadCommit.CheckRuns[0].Conclusion = ""
	}

	cases := []struct {
		name    string
		setup   func(t *testing.T, in *EvalInput)
		request bool
		want    []string
	}{
		{name: "formal reviewer", setup: formalReviewer, request: true, want: []string{heldReason, "reviewer:lead:pending"}},
		{name: "formal reviewer without a request", setup: formalReviewer, want: []string{"reviewer:lead:pending"}},
		{name: "running check", setup: runningCheck, request: true, want: []string{heldReason, "check_pending:CI / test"}},
	}

	for _, tc := range cases {
		for _, phase := range []Phase{PhaseReview, PhaseMerge} {
			t.Run(string(phase)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				in := ungatedInput(t, phase)
				tc.setup(t, &in)
				if tc.request {
					setReviews(&in, []Review{earlierRequest()}, []Review{earlierRequest()})
				}
				got := EvaluateStageA(in)
				if got.Outcome != OutcomePending || got.CanonicalReasonKey != string(SemanticPending) {
					t.Fatalf("got (%q,%q), want pending", got.Outcome, got.CanonicalReasonKey)
				}
				if !reflect.DeepEqual(got.BlockedBy, tc.want) {
					t.Errorf("blocked_by = %q, want %q", got.BlockedBy, tc.want)
				}
			})
		}
	}
}
