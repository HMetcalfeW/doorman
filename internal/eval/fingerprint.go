package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"sort"
	"strconv"

	"github.com/HMetcalfeW/doorman/internal/config"
)

// ComputeSnapshotFingerprint computes the normative SHA-256 semantic snapshot
// fingerprint ("sha256:" + lowercase hex) over deterministically sorted,
// length-delimited semantic inputs only, explicitly excluding rate limits,
// polling timestamps, and connection ordering.
func ComputeSnapshotFingerprint(in EvalInput) string {
	snap := in.Snapshot
	if snap.State == "MERGED" || snap.State == "CLOSED" ||
		(isValid40Hex(snap.HeadRefOID) && snap.HeadRefOID != in.ExpectedHead) {
		return computeTerminalFingerprint(in)
	}
	checkRes := evaluateChecks(snap, in.Policy.HostPolicy)
	revRes := evaluateReviewersAndThreads(in, checkRes.Authoritative)
	return computeSnapshotFingerprint(in, checkRes, revRes)
}

func computeTerminalFingerprint(in EvalInput) string {
	snap := in.Snapshot
	w := newFingerprintWriter()
	w.tag("v1:terminal")
	w.field("phase", string(in.Phase))
	w.u64("repo_id", snap.RepoID)
	w.field("base_ref", snap.BaseRefName)
	w.field("base_oid", snap.BaseRefOID)
	w.field("expected_head", in.ExpectedHead)
	w.field("observed_head", snap.HeadRefOID)
	w.field("merge_commit_oid", snap.MergeCommitOID)
	w.field("policy_digest", in.Policy.PolicyDigest)
	w.field("state", snap.State)
	w.bool("is_draft", snap.IsDraft)
	w.bool("is_in_merge_queue", snap.IsInMergeQueue)
	w.field("mergeable", snap.Mergeable)
	w.field("merge_state_status", snap.MergeStateStatus)
	w.field("review_decision", snap.ReviewDecision)
	return w.sum()
}

func computeSnapshotFingerprint(in EvalInput, checkRes checkEvalResult, revRes reviewerEvalResult) string {
	snap := in.Snapshot
	w := newFingerprintWriter()

	// 1. Core identity and policy anchor.
	w.tag("v1:identity")
	w.field("phase", string(in.Phase))
	w.u64("repo_id", snap.RepoID)
	w.field("base_ref", snap.BaseRefName)
	w.field("base_oid", snap.BaseRefOID)
	w.field("expected_head", in.ExpectedHead)
	w.field("observed_head", snap.HeadRefOID)
	w.field("authoritative_checks_commit", string(checkRes.AuthoritativeKind))
	w.field("policy_digest", in.Policy.PolicyDigest)
	w.bool("inventory_complete", checkRes.Inventory.Complete)
	w.field("inventory_source", checkRes.Inventory.Source)

	w.tag("v1:required_rules")
	for _, r := range checkRes.Inventory.EffectiveRules {
		w.field("rule_name", r.Name)
		w.field("rule_type", string(r.Type))
		w.i64("rule_app", r.AppDatabaseID)
		w.i64("rule_wf", r.WorkflowDatabaseID)
	}

	// 2. Sorted effective checks on authoritative commit and unsuperseded failures.
	w.tag("v1:check_suites")
	for _, s := range checkRes.Authoritative.Suites {
		w.i64("app", s.AppDatabaseID)
		w.i64("wf", s.WorkflowDatabaseID)
		w.i64("run_num", s.RunNumber)
		w.i64("run_attempt", s.RunAttempt)
		w.field("event", s.Event)
		w.field("status", s.Status)
		w.field("conclusion", s.Conclusion)
		w.field("outcome", string(s.Outcome))
		w.i64("created", s.CreatedAtUnix)
		w.i64("updated", s.UpdatedAtUnix)
	}

	w.tag("v1:check_runs")
	for _, cr := range checkRes.Authoritative.CheckRuns {
		w.i64("app", cr.AppDatabaseID)
		w.i64("wf", cr.WorkflowDatabaseID)
		w.field("name", cr.Name)
		w.field("status", cr.Status)
		w.field("conclusion", cr.Conclusion)
		w.field("outcome", string(cr.Outcome))
		w.i64("started", cr.StartedAtUnix)
		w.i64("completed", cr.CompletedAtUnix)
		w.bool("is_required", cr.IsRequired)
		w.bool("req_policy", cr.RequiredByPolicy)
	}

	w.tag("v1:status_contexts")
	for _, sc := range checkRes.Authoritative.StatusContexts {
		w.field("context", sc.Context)
		w.field("state", sc.State)
		w.field("outcome", string(sc.Outcome))
		w.i64("created", sc.CreatedAtUnix)
		w.i64("updated", sc.UpdatedAtUnix)
		w.bool("is_required", sc.IsRequired)
		w.bool("req_policy", sc.RequiredByPolicy)
	}

	w.tag("v1:non_auth_failures")
	for _, f := range checkRes.NonAuthFailures {
		w.field("scope", f.CommitScope)
		w.field("name", f.Name)
		w.field("type", f.Type)
		w.field("conclusion", f.Conclusion)
		w.bool("required", f.Required)
		w.i64("app", f.AppDatabaseID)
		w.i64("wf", f.WorkflowDatabaseID)
	}

	// 3. Effective reviewer and merge-signal evidence.
	w.tag("v1:reviews")
	writeFilteredReviews(w, snap.Reviews)

	w.tag("v1:latest_opinionated_reviews")
	writeFilteredReviews(w, snap.LatestOpinionatedReviews)

	w.tag("v1:review_dismissals")
	dismissals := make([]ReviewDismissal, len(snap.ReviewDismissals))
	copy(dismissals, snap.ReviewDismissals)
	sort.Slice(dismissals, func(i, j int) bool {
		if dismissals[i].ReviewSubmittedAtUnix != dismissals[j].ReviewSubmittedAtUnix {
			return dismissals[i].ReviewSubmittedAtUnix < dismissals[j].ReviewSubmittedAtUnix
		}
		if dismissals[i].ReviewFullDatabaseID != dismissals[j].ReviewFullDatabaseID {
			return dismissals[i].ReviewFullDatabaseID < dismissals[j].ReviewFullDatabaseID
		}
		if dismissals[i].CreatedAtUnix != dismissals[j].CreatedAtUnix {
			return dismissals[i].CreatedAtUnix < dismissals[j].CreatedAtUnix
		}
		return dismissals[i].ID < dismissals[j].ID
	})
	for _, d := range dismissals {
		w.field("id", d.ID)
		w.i64("created", d.CreatedAtUnix)
		w.field("prev_state", d.PreviousReviewState)
		w.field("review_id", d.ReviewID)
		w.u64("review_dbid", d.ReviewFullDatabaseID)
		w.i64("review_sub", d.ReviewSubmittedAtUnix)
		w.field("review_commit", d.ReviewCommitOID)
		writeActorRef(w, d.ReviewAuthor)
	}

	w.tag("v1:comment_score_comments")
	comments := make([]IssueComment, len(revRes.MatchedComments))
	copy(comments, revRes.MatchedComments)
	sort.Slice(comments, func(i, j int) bool {
		if comments[i].CreatedAtUnix != comments[j].CreatedAtUnix {
			return comments[i].CreatedAtUnix < comments[j].CreatedAtUnix
		}
		if comments[i].FullDatabaseID != comments[j].FullDatabaseID {
			return comments[i].FullDatabaseID < comments[j].FullDatabaseID
		}
		return comments[i].ID < comments[j].ID
	})
	for _, c := range comments {
		w.u64("dbid", c.FullDatabaseID)
		w.field("id", c.ID)
		w.i64("created", c.CreatedAtUnix)
		if c.LastEditedAtUnix != nil {
			w.i64("edited", *c.LastEditedAtUnix)
		} else {
			w.i64("edited", -1)
		}
		writeActorRef(w, c.Author)
		writeActorRef(w, c.Editor)
		bodyHash := sha256.Sum256([]byte(c.Body))
		w.field("body_sha256", hex.EncodeToString(bodyHash[:]))
	}

	w.tag("v1:comment_deletions")
	deletions := make([]CommentDeletion, len(revRes.MatchedDeletions))
	copy(deletions, revRes.MatchedDeletions)
	sort.Slice(deletions, func(i, j int) bool {
		if deletions[i].CreatedAtUnix != deletions[j].CreatedAtUnix {
			return deletions[i].CreatedAtUnix < deletions[j].CreatedAtUnix
		}
		return deletions[i].ID < deletions[j].ID
	})
	for _, del := range deletions {
		w.field("id", del.ID)
		w.i64("created", del.CreatedAtUnix)
		writeActorRef(w, del.Actor)
		writeActorRef(w, del.DeletedCommentAuthor)
	}

	w.tag("v1:comment_high_water")
	if len(in.CommentHighWater) > 0 {
		names := make([]string, 0, len(in.CommentHighWater))
		for name := range in.CommentHighWater {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			hw := in.CommentHighWater[name]
			if hw.ExpectedHead != in.ExpectedHead {
				continue
			}
			w.field("name", name)
			w.field("head", hw.ExpectedHead)
			w.i64("max_created", hw.MaxSeenCommentCreatedAtUnix)
			w.u64("max_dbid", hw.MaxSeenFullDatabaseID)
		}
	}

	w.tag("v1:labels")
	sortedLabels := dedupeStrings(snap.Labels)
	presentLabels := make(map[string]struct{}, len(sortedLabels))
	for _, lbl := range sortedLabels {
		presentLabels[lbl] = struct{}{}
		w.field("label", lbl)
	}
	maxLabelTime := make(map[string]int64)
	maxLabelEvs := make(map[string][]LabelEvent)
	for _, ev := range snap.LabelEvents {
		if _, ok := presentLabels[ev.LabelName]; !ok {
			continue
		}
		prev, exists := maxLabelTime[ev.LabelName]
		switch {
		case !exists || ev.CreatedAtUnix > prev:
			maxLabelTime[ev.LabelName] = ev.CreatedAtUnix
			maxLabelEvs[ev.LabelName] = []LabelEvent{ev}
		case ev.CreatedAtUnix == prev:
			maxLabelEvs[ev.LabelName] = append(maxLabelEvs[ev.LabelName], ev)
		}
	}
	for _, lbl := range sortedLabels {
		evs := maxLabelEvs[lbl]
		sort.Slice(evs, func(i, j int) bool {
			if evs[i].ID != evs[j].ID {
				return evs[i].ID < evs[j].ID
			}
			return actorSortKey(evs[i].Actor) < actorSortKey(evs[j].Actor)
		})
		for _, ev := range evs {
			w.field("ev_label", ev.LabelName)
			w.field("ev_id", ev.ID)
			w.i64("ev_created", ev.CreatedAtUnix)
			writeActorRef(w, ev.Actor)
		}
	}

	// 4. Unresolved review threads and outdated/blocking states.
	w.tag("v1:unresolved_threads")
	unresolved := make([]ReviewThread, 0, len(snap.ReviewThreads))
	for _, t := range snap.ReviewThreads {
		if !t.IsResolved {
			unresolved = append(unresolved, t)
		}
	}
	sort.Slice(unresolved, func(i, j int) bool {
		return unresolved[i].ID < unresolved[j].ID
	})
	outdatedPolicy := in.Policy.HostPolicy.Threads.OutdatedPolicy
	for _, t := range unresolved {
		blocking := outdatedPolicy == config.OutdatedBlock || !t.IsOutdated
		w.field("id", t.ID)
		w.bool("resolved", t.IsResolved)
		w.bool("outdated", t.IsOutdated)
		w.bool("blocking", blocking)
		w.field("path", t.Path)
		if t.Line != nil {
			w.i64("line", int64(*t.Line))
		} else {
			w.i64("line", -1)
		}
		w.u64("first_dbid", t.FirstCommentFullDatabaseID)
		w.u64("last_dbid", t.LastCommentFullDatabaseID)
		writeActorRef(w, t.Author)
		w.field("assoc", t.AuthorAssociation)
	}

	// 5. Phase-relevant merge-readiness fields.
	w.tag("v1:merge_readiness")
	w.field("state", snap.State)
	w.bool("is_draft", snap.IsDraft)
	w.bool("is_in_merge_queue", snap.IsInMergeQueue)
	w.field("mergeable", snap.Mergeable)
	w.field("merge_state_status", snap.MergeStateStatus)
	w.field("review_decision", snap.ReviewDecision)

	return w.sum()
}

func writeFilteredReviews(w *fingerprintWriter, reviews []Review) {
	filtered := make([]Review, 0, len(reviews))
	for _, r := range reviews {
		if r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		filtered = append(filtered, r)
	}
	sortReviewsByOrder(filtered)
	for _, r := range filtered {
		w.u64("dbid", r.FullDatabaseID)
		w.field("id", r.ID)
		w.field("state", r.State)
		w.i64("submitted", r.SubmittedAtUnix)
		w.field("commit", r.CommitOID)
		writeActorRef(w, r.Author)
		w.field("assoc", r.AuthorAssociation)
	}
}

func writeActorRef(w *fingerprintWriter, a *Actor) {
	if a == nil {
		w.field("actor", "<nil>")
		return
	}
	w.field("actor_type", a.TypeName)
	w.i64("actor_id", a.DatabaseID)
	if a.TypeName != "User" && a.TypeName != "Bot" {
		w.field("actor_login", a.Login)
	}
}

func actorSortKey(a *Actor) string {
	if a == nil {
		return ""
	}
	return a.TypeName + ":" + strconv.FormatInt(a.DatabaseID, 10) + ":" + a.Login
}

type fingerprintWriter struct {
	h hash.Hash
}

func newFingerprintWriter() *fingerprintWriter {
	return &fingerprintWriter{h: sha256.New()}
}

func (w *fingerprintWriter) tag(t string) {
	w.writeLenPrefixed("T", t)
}

func (w *fingerprintWriter) field(k, v string) {
	w.writeLenPrefixed(k, v)
}

func (w *fingerprintWriter) i64(k string, v int64) {
	w.writeLenPrefixed(k, strconv.FormatInt(v, 10))
}

func (w *fingerprintWriter) u64(k string, v uint64) {
	w.writeLenPrefixed(k, strconv.FormatUint(v, 10))
}

func (w *fingerprintWriter) bool(k string, v bool) {
	if v {
		w.writeLenPrefixed(k, "1")
		return
	}
	w.writeLenPrefixed(k, "0")
}

func (w *fingerprintWriter) writeLenPrefixed(k, v string) {
	_, _ = w.h.Write([]byte(k))
	_, _ = w.h.Write([]byte{'='})
	_, _ = w.h.Write([]byte(strconv.Itoa(len(v))))
	_, _ = w.h.Write([]byte{':'})
	_, _ = w.h.Write([]byte(v))
	_, _ = w.h.Write([]byte{'\n'})
}

func (w *fingerprintWriter) sum() string {
	return "sha256:" + hex.EncodeToString(w.h.Sum(nil))
}
