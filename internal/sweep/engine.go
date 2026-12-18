package sweep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
	"github.com/HMetcalfeW/doorman/internal/registry"
)

const (
	// DefaultInterval is the default cadence between sweep ticks.
	DefaultInterval = 60 * time.Second
	// transientErrorEmitThreshold is the consecutive transient failure tick at
	// which sweep emits one deduplicated incomplete_snapshot error notice.
	transientErrorEmitThreshold = 3
	transientOutcomeKey         = "incomplete_snapshot:transient"
)

// Clock abstracts wall-clock reads and context-interruptible sleeps.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EngineOptions configures a sweep Engine instance.
type EngineOptions struct {
	HomeDir  string
	Store    *registry.Store
	Budget   *budget.Store
	Fetcher  github.SnapshotFetcher
	Sender   ExternalSender
	Clock    Clock
	Interval time.Duration
	GHStats  func() ghexec.Stats
}

// RunOptions configures Engine.Run loop termination and cadence.
type RunOptions struct {
	Interval time.Duration
	Once     bool
	IdleExit bool
}

// TickResult summarizes the outcome of one sweep tick.
type TickResult struct {
	PolledWatches  int
	RateLimited    bool
	SnapshotPushed bool
	BellhopError   string
	Idle           bool
	Heartbeat      registry.Heartbeat
}

// Engine executes level-triggered sweep ticks over registry.json, GitHub
// batched GraphQL polling, Bellhop external.sock snapshots, and heartbeat.json.
type Engine struct {
	homeDir  string
	store    *registry.Store
	budget   *budget.Store
	fetcher  github.SnapshotFetcher
	sender   ExternalSender
	clock    Clock
	interval time.Duration
	ghStats  func() ghexec.Stats
}

// NewEngine constructs a sweep Engine with safe defaults.
func NewEngine(opts EngineOptions) *Engine {
	if opts.Sender == nil {
		opts.Sender = NewSocketSender()
	}
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.GHStats == nil {
		opts.GHStats = func() ghexec.Stats { return ghexec.Stats{} }
	}
	return &Engine{
		homeDir:  opts.HomeDir,
		store:    opts.Store,
		budget:   opts.Budget,
		fetcher:  opts.Fetcher,
		sender:   opts.Sender,
		clock:    opts.Clock,
		interval: opts.Interval,
		ghStats:  opts.GHStats,
	}
}

// Run executes sweep ticks until --once completes, --idle-exit reaches idle, or
// ctx is canceled by a signal.
func (e *Engine) Run(ctx context.Context, opts RunOptions) error {
	interval := opts.Interval
	if interval <= 0 {
		interval = e.interval
	}
	if interval <= 0 {
		interval = DefaultInterval
	}
	e.interval = interval

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := e.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return err
			}
			if opts.Once {
				return err
			}
		} else {
			if err := ctx.Err(); err != nil {
				return err
			}
			if opts.Once {
				return nil
			}
			if opts.IdleExit && res.Idle {
				return nil
			}
		}

		if err := e.clock.Sleep(ctx, interval); err != nil {
			return err
		}
	}
}

type capturedWatch struct {
	WireID           string
	WatchUID         string
	Host             string
	RepoID           uint64
	CanonicalRepo    string
	PR               int
	ExpectedBase     string
	ExpectedHead     string
	Phase            eval.Phase
	HeadFirstSeenAt  int64
	CommentHighWater map[string]eval.CommentHighWater
}

// RunOnce performs one complete level-triggered sweep tick:
// 1) reload canonical user config, 2) prune & snapshot targets under registry.lock,
// 3) poll GitHub in a batch outside registry.lock, 4) commit guarded transitions
// & project wire-bounded snapshot under registry.lock, 5) push to external.sock
// outside registry.lock, 6) commit ACK notified bits under registry.lock, and
// 7) write heartbeat.json.
func (e *Engine) RunOnce(ctx context.Context) (TickResult, error) {
	nowUnix := e.clock.Now().UTC().Unix()

	// Persistent sweep always loads the single canonical user config fresh on every tick.
	userCfg, userSHA, cfgErr := config.LoadUserConfig(e.homeDir, "")
	if cfgErr != nil {
		hb := e.buildHeartbeat("degraded", nowUnix, 0, nil, sanitizeSingleLine(cfgErr.Error()))
		_ = e.store.WriteHeartbeat(hb)
		return TickResult{Heartbeat: hb}, cfgErr
	}

	captured, err := e.captureWatchesForPoll(nowUnix)
	if err != nil {
		return TickResult{}, err
	}

	step0RateLimited := false
	var batchResults map[string]github.BatchFetchResult
	var batchErr error

	if len(captured) > 0 {
		if e.budget != nil {
			_, active, bErr := e.budget.CheckCooldown(nowUnix)
			if bErr != nil {
				return TickResult{}, bErr
			}
			step0RateLimited = active
		}
		if !step0RateLimited {
			batchReqs := buildBatchFetchRequests(captured, userCfg, userSHA)
			batchResults, batchErr = e.fetcher.FetchBatchPRSnapshots(ctx, batchReqs)
			if errors.Is(batchErr, context.Canceled) {
				return TickResult{}, batchErr
			}
		}
	}

	commitNow := e.clock.Now().UTC().Unix()
	rateLimited := step0RateLimited || errors.Is(batchErr, budget.ErrRateLimited)

	var proj ProjectedSnapshot
	var activeWatches int
	var overdueWatches []string
	hadBatchError := batchErr != nil && !rateLimited
	hadWatchError := false

	err = e.store.Update(func(reg *registry.Registry) error {
		reg.PruneExpired(commitNow)

		for _, capW := range captured {
			cur, exists := reg.Watches[capW.WireID]
			// Commit-time freshness guard: discard results for watches concurrently
			// removed or re-registered with a different (watch_uid, head, base).
			if !exists || cur == nil ||
				cur.WatchUID != capW.WatchUID ||
				cur.ExpectedHead != capW.ExpectedHead ||
				cur.ExpectedBase != capW.ExpectedBase {
				continue
			}

			if step0RateLimited {
				applyRateLimitFreshness(cur, commitNow)
				continue
			}

			item, hasItem := batchResults[capW.WireID]
			if !hasItem {
				if rateLimited {
					applyRateLimitFreshness(cur, commitNow)
				} else if batchErr != nil {
					applyFetchError(cur, batchErr, commitNow)
				} else {
					hadWatchError = true
					applyTransientError(cur, "missing_batch_result", commitNow)
				}
				continue
			}

			if item.Err != nil {
				if errors.Is(item.Err, budget.ErrRateLimited) {
					rateLimited = true
					applyRateLimitFreshness(cur, commitNow)
				} else {
					hadWatchError = true
					applyFetchError(cur, item.Err, commitNow)
				}
				continue
			}

			applyFetchedSnapshot(reg, capW.WireID, cur, item.Result, commitNow)
		}

		var buildErr error
		proj, buildErr = BuildSnapshot(reg, commitNow)
		if buildErr != nil {
			return buildErr
		}
		RetireTerminals(reg, proj.RetiredTerminals)

		activeWatches = len(reg.Watches)
		overdueWatches = collectOverdueWatches(reg, commitNow, e.interval)
		return nil
	})
	if err != nil {
		return TickResult{}, err
	}

	// Never hold registry.lock across external.sock I/O.
	sockPath := ResolveSocketPath(e.homeDir, userCfg)
	ack, sendErr := e.sender.SendSnapshot(ctx, sockPath, proj.Encoded)
	if sendErr != nil && ctx.Err() != nil {
		return TickResult{}, ctx.Err()
	}

	var bellhopErr string
	snapshotPushed := false
	isIdle := false

	if sendErr == nil && ack.Kind == externalwire.AckSnapshotOK {
		snapshotPushed = true
		ackNow := e.clock.Now().UTC().Unix()
		if err := e.commitSnapshotAck(proj.Transmitted, ackNow, &isIdle); err != nil {
			return TickResult{}, err
		}
	} else {
		if sendErr != nil {
			bellhopErr = sanitizeSingleLine(sendErr.Error())
		} else {
			bellhopErr = fmt.Sprintf("unexpected bellhop ack kind %d", ack.Kind)
		}
		if reg, loadErr := e.store.Load(); loadErr == nil {
			isIdle = IsRegistryIdle(reg, e.clock.Now().UTC().Unix())
		}
	}

	hbNow := e.clock.Now().UTC().Unix()
	status := "ok"
	if rateLimited {
		status = "rate_limited"
	} else if bellhopErr != "" || len(overdueWatches) > 0 || hadBatchError || hadWatchError {
		status = "degraded"
	}
	hb := e.buildHeartbeat(status, hbNow, activeWatches, overdueWatches, bellhopErr)
	if len(hb.StuckGHPIDs) > 0 && hb.Status == "ok" {
		hb.Status = "degraded"
	}
	if err := e.store.WriteHeartbeat(hb); err != nil {
		return TickResult{}, err
	}

	return TickResult{
		PolledWatches:  len(captured),
		RateLimited:    rateLimited,
		SnapshotPushed: snapshotPushed,
		BellhopError:   bellhopErr,
		Idle:           isIdle,
		Heartbeat:      hb,
	}, nil
}

// PushCurrentSnapshot projects the current registry state and sends one
// snapshot frame to Bellhop, committing notified bits on ACK. Callers must
// hold sweep.lock exclusively to preserve the single-writer invariant.
func PushCurrentSnapshot(
	ctx context.Context,
	homeDir string,
	store *registry.Store,
	sender ExternalSender,
	nowUnix int64,
) (bool, error) {
	if sender == nil {
		sender = NewSocketSender()
	}
	userCfg, _, err := config.LoadUserConfig(homeDir, "")
	if err != nil {
		return false, err
	}

	var proj ProjectedSnapshot
	err = store.Update(func(reg *registry.Registry) error {
		reg.PruneExpired(nowUnix)
		var buildErr error
		proj, buildErr = BuildSnapshot(reg, nowUnix)
		if buildErr != nil {
			return buildErr
		}
		RetireTerminals(reg, proj.RetiredTerminals)
		return nil
	})
	if err != nil {
		return false, err
	}

	sockPath := ResolveSocketPath(homeDir, userCfg)
	ack, sendErr := sender.SendSnapshot(ctx, sockPath, proj.Encoded)
	if sendErr != nil {
		return false, sendErr
	}
	if ack.Kind != externalwire.AckSnapshotOK {
		return false, fmt.Errorf("unexpected bellhop ack kind %d", ack.Kind)
	}

	if err := markTransmittedNotified(store, proj.Transmitted, nowUnix, nil); err != nil {
		return false, err
	}
	return true, nil
}

// IsRegistryIdle reports whether there are zero active watches and every
// surviving unexpired recent terminal has already been acknowledged by Bellhop.
func IsRegistryIdle(reg *registry.Registry, nowUnix int64) bool {
	if reg == nil {
		return true
	}
	if len(reg.Watches) > 0 {
		return false
	}
	for _, rt := range reg.RecentTerminals {
		if rt == nil {
			continue
		}
		if nowUnix >= rt.ExpiresAtUnix {
			continue
		}
		if !rt.Notified {
			return false
		}
	}
	return true
}

func (e *Engine) captureWatchesForPoll(nowUnix int64) ([]capturedWatch, error) {
	var captured []capturedWatch
	err := e.store.Update(func(reg *registry.Registry) error {
		reg.PruneExpired(nowUnix)
		wireIDs := make([]string, 0, len(reg.Watches))
		for id := range reg.Watches {
			wireIDs = append(wireIDs, id)
		}
		sort.Strings(wireIDs)

		captured = make([]capturedWatch, 0, len(wireIDs))
		for _, id := range wireIDs {
			w := reg.Watches[id]
			if w == nil {
				continue
			}
			hwCopy := copyHighWaterMap(reg.CommentHighWater[id])
			captured = append(captured, capturedWatch{
				WireID:           id,
				WatchUID:         w.WatchUID,
				Host:             w.Host,
				RepoID:           w.RepoID,
				CanonicalRepo:    w.CanonicalRepo,
				PR:               w.PR,
				ExpectedBase:     w.ExpectedBase,
				ExpectedHead:     w.ExpectedHead,
				Phase:            w.Phase,
				HeadFirstSeenAt:  w.HeadFirstSeenAtUnix,
				CommentHighWater: hwCopy,
			})
		}
		return nil
	})
	return captured, err
}

func buildBatchFetchRequests(captured []capturedWatch, userCfg config.UserConfig, userSHA string) []github.BatchFetchRequest {
	reqs := make([]github.BatchFetchRequest, 0, len(captured))
	for _, w := range captured {
		owner, repo, _ := strings.Cut(w.CanonicalRepo, "/")
		reqs = append(reqs, github.BatchFetchRequest{
			Key: w.WireID,
			Request: github.FetchRequest{
				Host:                w.Host,
				Owner:               owner,
				Repo:                repo,
				PR:                  w.PR,
				ExpectedRepoID:      w.RepoID,
				ExpectedBase:        w.ExpectedBase,
				ExpectedHead:        w.ExpectedHead,
				Phase:               w.Phase,
				HeadSource:          eval.HeadSourceWatch,
				PointInTime:         false,
				ExitOnHumanGate:     false,
				HeadFirstSeenAtUnix: w.HeadFirstSeenAt,
				UserConfig:          userCfg,
				UserConfigSHA256:    userSHA,
				CommentHighWater:    w.CommentHighWater,
			},
		})
	}
	return reqs
}

func applyRateLimitFreshness(w *registry.WatchRecord, nowUnix int64) {
	// Preserve SavedPositive (including Notified) across cooldown windows;
	// omit any green notice whose verification age exceeds 600 seconds.
	if w.LastVerifiedAtUnix <= 0 || nowUnix < w.LastVerifiedAtUnix || nowUnix-w.LastVerifiedAtUnix > PositiveFreshnessMaxAgeSeconds {
		w.StageBState.Reset()
		if w.ActiveNotice != nil && IsPositiveKind(w.ActiveNotice.Kind) {
			w.ActiveNotice = nil
		}
	}
}

func applyFetchError(w *registry.WatchRecord, err error, nowUnix int64) {
	if isPolicyOrAuthError(err) {
		reason := policyErrorReason(err)
		applyPermanentNotice(w, externalwire.KindPolicyBlocked, externalwire.UrgencyError, TTLPolicyBlocked,
			"policy_blocked:"+reason, eval.SemanticState(""), eval.StageAResult{}, reason, nowUnix)
		return
	}
	if reason, perm := isPermanentIncompleteError(err); perm {
		applyPermanentNotice(w, externalwire.KindIncompleteSnapshot, externalwire.UrgencyError, TTLIncompleteSnapshot,
			"incomplete_snapshot:permanent:"+reason, eval.SemanticIncompleteSnapshot, eval.StageAResult{}, reason, nowUnix)
		return
	}
	applyTransientError(w, transientErrorReason(err), nowUnix)
}

func applyTransientError(w *registry.WatchRecord, reason string, nowUnix int64) {
	w.ConsecutiveTransientErrors++
	w.StageBState.Reset()
	// Preserve w.SavedPositive (including its Notified bit) across transient outages.

	if w.ConsecutiveTransientErrors < transientErrorEmitThreshold {
		// Ticks 1-2 withdraw only settled positive notices via omission so
		// non-green notices are never orphaned if the failure persists on recovery.
		if w.ActiveNotice != nil && IsPositiveKind(w.ActiveNotice.Kind) {
			w.ActiveNotice = nil
		}
		return
	}

	// Tick >= 3 emits incomplete_snapshot/error ONCE, deduplicated across ticks 4..N.
	if w.LastSettledOutcomeKey == transientOutcomeKey {
		return
	}
	w.LastSettledOutcomeKey = transientOutcomeKey
	w.StateEdgeSeq++
	eventID := registry.ComputeEventID(w.WatchUID, w.ExpectedHead, string(w.Phase), w.StateEdgeSeq, externalwire.KindIncompleteSnapshot)
	w.ActiveNotice = &registry.ActiveNoticeRecord{
		EventID:       eventID,
		Kind:          externalwire.KindIncompleteSnapshot,
		Urgency:       externalwire.UrgencyError,
		Title:         BuildNoticeTitle(w.PR, externalwire.KindIncompleteSnapshot, eval.SemanticIncompleteSnapshot),
		Detail:        BuildNoticeDetail(w.CanonicalRepo, eval.StageAResult{}, reason),
		Worktree:      w.Worktree,
		URL:           CanonicalPRURL(w.Host, w.CanonicalRepo, w.PR),
		ExpiresAtUnix: nowUnix + TTLIncompleteSnapshot,
		Notified:      false,
	}
}

func applyPermanentNotice(
	w *registry.WatchRecord,
	kind externalwire.Kind,
	urgency externalwire.Urgency,
	ttl int64,
	outcomeKey string,
	semantic eval.SemanticState,
	stageA eval.StageAResult,
	reason string,
	nowUnix int64,
) {
	w.ConsecutiveTransientErrors = 0
	w.StageBState.Reset()
	w.SavedPositive = nil

	if w.LastSettledOutcomeKey == outcomeKey {
		if w.ActiveNotice != nil && nowUnix < w.ActiveNotice.ExpiresAtUnix {
			w.ActiveNotice.Title = BuildNoticeTitle(w.PR, kind, semantic)
			w.ActiveNotice.Detail = BuildNoticeDetail(w.CanonicalRepo, stageA, reason)
			w.ActiveNotice.Worktree = w.Worktree
			w.ActiveNotice.URL = CanonicalPRURL(w.Host, w.CanonicalRepo, w.PR)
		}
		return
	}

	w.LastSettledOutcomeKey = outcomeKey
	w.StateEdgeSeq++
	eventID := registry.ComputeEventID(w.WatchUID, w.ExpectedHead, string(w.Phase), w.StateEdgeSeq, kind)
	w.ActiveNotice = &registry.ActiveNoticeRecord{
		EventID:       eventID,
		Kind:          kind,
		Urgency:       urgency,
		Title:         BuildNoticeTitle(w.PR, kind, semantic),
		Detail:        BuildNoticeDetail(w.CanonicalRepo, stageA, reason),
		Worktree:      w.Worktree,
		URL:           CanonicalPRURL(w.Host, w.CanonicalRepo, w.PR),
		ExpiresAtUnix: nowUnix + ttl,
		Notified:      false,
	}
}

func applyFetchedSnapshot(
	reg *registry.Registry,
	wireID string,
	w *registry.WatchRecord,
	res github.FetchResult,
	nowUnix int64,
) {
	if res.Snapshot.Repo != "" {
		if _, _, err := github.ValidateRepoSlug(res.Snapshot.Repo); err == nil {
			w.CanonicalRepo = res.Snapshot.Repo
		}
	}
	updateWatchCommentHighWater(reg, wireID, w.ExpectedHead, res.Policy.HostPolicy, res.Snapshot)

	evalIn := eval.EvalInput{
		Phase:               w.Phase,
		ExpectedBase:        w.ExpectedBase,
		ExpectedHead:        w.ExpectedHead,
		HeadSource:          eval.HeadSourceWatch,
		PointInTime:         false,
		ExitOnHumanGate:     false,
		HeadFirstSeenAtUnix: w.HeadFirstSeenAtUnix,
		Policy:              res.Policy,
		Snapshot:            res.Snapshot,
		CommentHighWater:    reg.CommentHighWater[wireID],
	}
	stageA := eval.EvaluateStageA(evalIn)

	if stageA.Outcome == eval.OutcomeIncompleteSnapshot {
		reason := "incomplete_snapshot"
		if len(stageA.IncompleteReasons) > 0 {
			reason = stageA.IncompleteReasons[0]
		}
		if stageA.IncompletePermanent {
			applyPermanentNotice(w, externalwire.KindIncompleteSnapshot, externalwire.UrgencyError, TTLIncompleteSnapshot,
				"incomplete_snapshot:permanent:"+reason, eval.SemanticIncompleteSnapshot, stageA, reason, nowUnix)
		} else {
			applyTransientError(w, reason, nowUnix)
		}
		return
	}

	samePrevEvidence := w.StageBState.ExpectedHead == stageA.ExpectedHead &&
		w.StageBState.PolicyDigest == stageA.PolicyDigest &&
		w.StageBState.SnapshotFingerprint == stageA.SnapshotFingerprint

	w.ConsecutiveTransientErrors = 0
	stageB := w.StageBState.Observe(stageA, nowUnix, w.HeadFirstSeenAtUnix, eval.StageBOptionsForPhase(res.Policy, w.Phase))

	// Unsettled green (grace/settle waiting, policy/fingerprint change, continuity
	// gap, or backward clock): withdraw immediately via omission, preserving
	// SavedPositive and unchanged positive outcome keys so expired green watches
	// do not re-alert on post-expiry continuity gaps.
	if stageB.Settling {
		w.LastVerifiedAtUnix = nowUnix
		w.ActiveNotice = nil
		posKey := string(stageA.SemanticState)
		if !(w.LastSettledOutcomeKey == posKey && samePrevEvidence) {
			w.LastSettledOutcomeKey = ""
		}
		if w.SavedPositive != nil {
			sameSaved := w.SavedPositive.OutcomeKey == posKey &&
				w.SavedPositive.PolicyDigest == stageA.PolicyDigest &&
				w.SavedPositive.SnapshotFingerprint == stageA.SnapshotFingerprint &&
				nowUnix < w.SavedPositive.ExpiresAtUnix
			if !sameSaved {
				w.SavedPositive = nil
			}
		}
		return
	}

	switch stageB.SemanticState {
	case eval.SemanticReadyToMerge:
		applySettledPositive(w, externalwire.KindReadyToMerge, externalwire.UrgencyAttention, TTLReadyToMerge, stageA, samePrevEvidence, nowUnix)
	case eval.SemanticReviewPassed:
		applySettledPositive(w, externalwire.KindReviewPassed, externalwire.UrgencyDone, TTLReviewPassed, stageA, samePrevEvidence, nowUnix)

	case eval.SemanticMerged:
		retireWatchToTerminal(reg, wireID, w, externalwire.KindMerged, externalwire.UrgencyDone, TTLMerged, stageA, nowUnix)
	case eval.SemanticMergedDifferentHead:
		retireWatchToTerminal(reg, wireID, w, externalwire.KindMergedDifferentHead, externalwire.UrgencyAttention, TTLMergedDifferentHead, stageA, nowUnix)
	case eval.SemanticClosed:
		retireWatchToTerminal(reg, wireID, w, externalwire.KindClosed, externalwire.UrgencyDone, TTLClosed, stageA, nowUnix)

	case eval.SemanticChangesRequested:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindChangesRequested, externalwire.UrgencyAttention, TTLChangesRequested,
			string(eval.SemanticChangesRequested), stageB.SemanticState, stageA, "", nowUnix)
	case eval.SemanticCIFailed:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindCIFailed, externalwire.UrgencyError, TTLCIFailed,
			string(eval.SemanticCIFailed), stageB.SemanticState, stageA, "", nowUnix)
	case eval.SemanticConflict:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindConflict, externalwire.UrgencyError, TTLConflict,
			string(eval.SemanticConflict), stageB.SemanticState, stageA, "", nowUnix)
	case eval.SemanticNeedsUpdate:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindNeedsUpdate, externalwire.UrgencyAttention, TTLNeedsUpdate,
			string(eval.SemanticNeedsUpdate), stageB.SemanticState, stageA, "", nowUnix)
	case eval.SemanticStaleHead:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindStaleHead, externalwire.UrgencyDone, TTLStaleHead,
			string(eval.SemanticStaleHead), stageB.SemanticState, stageA, "", nowUnix)
	case eval.SemanticQueuedForMerge:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindInfo, externalwire.UrgencyDone, TTLQueuedForMerge,
			string(eval.SemanticQueuedForMerge), stageB.SemanticState, stageA, "queued_for_merge", nowUnix)
	case eval.SemanticBlockedHumanGate:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindInfo, externalwire.UrgencyDone, TTLBlockedHumanGate,
			string(eval.SemanticBlockedHumanGate), stageB.SemanticState, stageA, "awaiting_human_review", nowUnix)
	case eval.SemanticAwaitingMergeSignal:
		w.LastVerifiedAtUnix = nowUnix
		applyPermanentNotice(w, externalwire.KindInfo, externalwire.UrgencyDone, TTLAwaitingMergeSignal,
			string(eval.SemanticAwaitingMergeSignal), stageB.SemanticState, stageA, "awaiting_merge_signal", nowUnix)

	default:
		// Confirmed pending, withheld ci_failed, draft, or blocked_other: omit and
		// clear any saved green state so future green requires fresh notification.
		w.LastVerifiedAtUnix = nowUnix
		w.ActiveNotice = nil
		w.SavedPositive = nil
		w.LastSettledOutcomeKey = ""
	}
}

func applySettledPositive(
	w *registry.WatchRecord,
	kind externalwire.Kind,
	urgency externalwire.Urgency,
	ttl int64,
	stageA eval.StageAResult,
	samePrevEvidence bool,
	nowUnix int64,
) {
	w.ConsecutiveTransientErrors = 0
	w.LastVerifiedAtUnix = nowUnix

	outcomeKey := string(stageA.SemanticState)
	title := BuildNoticeTitle(w.PR, kind, stageA.SemanticState)
	detail := BuildNoticeDetail(w.CanonicalRepo, stageA, "")
	prURL := CanonicalPRURL(w.Host, w.CanonicalRepo, w.PR)

	if w.SavedPositive != nil &&
		w.SavedPositive.OutcomeKey == outcomeKey &&
		w.SavedPositive.PolicyDigest == stageA.PolicyDigest &&
		w.SavedPositive.SnapshotFingerprint == stageA.SnapshotFingerprint &&
		nowUnix < w.SavedPositive.ExpiresAtUnix {
		w.LastSettledOutcomeKey = outcomeKey
		w.ActiveNotice = &registry.ActiveNoticeRecord{
			EventID:       w.SavedPositive.EventID,
			Kind:          kind,
			Urgency:       urgency,
			Title:         title,
			Detail:        detail,
			Worktree:      w.Worktree,
			URL:           prURL,
			ExpiresAtUnix: w.SavedPositive.ExpiresAtUnix,
			Notified:      w.SavedPositive.Notified,
		}
		return
	}

	// Keep expired settled green notices suppressed when neither outcome nor
	// semantic evidence changed since the prior settled positive.
	if w.SavedPositive == nil && w.LastSettledOutcomeKey == outcomeKey && samePrevEvidence {
		return
	}

	w.LastSettledOutcomeKey = outcomeKey
	w.StateEdgeSeq++
	eventID := registry.ComputeEventID(w.WatchUID, w.ExpectedHead, string(w.Phase), w.StateEdgeSeq, kind)
	expiresAt := nowUnix + ttl

	w.ActiveNotice = &registry.ActiveNoticeRecord{
		EventID:       eventID,
		Kind:          kind,
		Urgency:       urgency,
		Title:         title,
		Detail:        detail,
		Worktree:      w.Worktree,
		URL:           prURL,
		ExpiresAtUnix: expiresAt,
		Notified:      false,
	}
	w.SavedPositive = &registry.SavedPositiveRecord{
		OutcomeKey:          outcomeKey,
		EventID:             eventID,
		ExpiresAtUnix:       expiresAt,
		PolicyDigest:        stageA.PolicyDigest,
		SnapshotFingerprint: stageA.SnapshotFingerprint,
		Notified:            false,
	}
}

func retireWatchToTerminal(
	reg *registry.Registry,
	wireID string,
	w *registry.WatchRecord,
	kind externalwire.Kind,
	urgency externalwire.Urgency,
	ttl int64,
	stageA eval.StageAResult,
	nowUnix int64,
) {
	w.StateEdgeSeq++
	eventID := registry.ComputeEventID(w.WatchUID, w.ExpectedHead, string(w.Phase), w.StateEdgeSeq, kind)
	reason := ""
	switch stageA.SemanticState {
	case eval.SemanticMerged:
		reason = "merged into " + w.ExpectedBase
	case eval.SemanticClosed:
		reason = "closed without merge"
	}
	rec := &registry.RecentTerminalRecord{
		WireID:         wireID,
		EventID:        eventID,
		Kind:           kind,
		Urgency:        urgency,
		Title:          BuildNoticeTitle(w.PR, kind, stageA.SemanticState),
		Detail:         BuildNoticeDetail(w.CanonicalRepo, stageA, reason),
		Worktree:       w.Worktree,
		URL:            CanonicalPRURL(w.Host, w.CanonicalRepo, w.PR),
		ExpiresAtUnix:  nowUnix + ttl,
		Notified:       false,
		RecordedAtUnix: nowUnix,
	}
	delete(reg.Watches, wireID)
	delete(reg.CommentHighWater, wireID)
	reg.UpsertRecentTerminal(rec)
}

func (e *Engine) commitSnapshotAck(transmitted []TransmittedNotice, nowUnix int64, isIdle *bool) error {
	return markTransmittedNotified(e.store, transmitted, nowUnix, isIdle)
}

func markTransmittedNotified(store *registry.Store, transmitted []TransmittedNotice, nowUnix int64, isIdle *bool) error {
	return store.Update(func(reg *registry.Registry) error {
		for _, tx := range transmitted {
			if tx.IsTerminal {
				for _, rt := range reg.RecentTerminals {
					if rt != nil && rt.WireID == tx.WireID && rt.EventID == tx.EventID {
						rt.Notified = true
					}
				}
				continue
			}
			w, ok := reg.Watches[tx.WireID]
			if !ok || w == nil {
				continue
			}
			if w.ActiveNotice != nil && w.ActiveNotice.EventID == tx.EventID {
				w.ActiveNotice.Notified = true
			}
			if w.SavedPositive != nil && w.SavedPositive.EventID == tx.EventID {
				w.SavedPositive.Notified = true
			}
		}
		if isIdle != nil {
			*isIdle = IsRegistryIdle(reg, nowUnix)
		}
		return nil
	})
}

func (e *Engine) buildHeartbeat(
	status string,
	nowUnix int64,
	activeWatches int,
	overdueWatches []string,
	lastBellhopErr string,
) registry.Heartbeat {
	stats := e.ghStats()
	stuck := append([]int(nil), stats.ActivePIDs...)
	if stuck == nil {
		stuck = []int{}
	}
	if overdueWatches == nil {
		overdueWatches = []string{}
	}
	return registry.Heartbeat{
		Schema:           registry.HeartbeatSchemaVersion,
		Status:           status,
		UpdatedAtUnix:    nowUnix,
		PID:              os.Getpid(),
		StuckGHPIDs:      stuck,
		OverdueWatches:   overdueWatches,
		ActiveWatches:    activeWatches,
		LastBellhopError: lastBellhopErr,
	}
}

func collectOverdueWatches(reg *registry.Registry, nowUnix int64, interval time.Duration) []string {
	threshold := int64(3 * interval / time.Second)
	if threshold < PositiveFreshnessMaxAgeSeconds {
		threshold = PositiveFreshnessMaxAgeSeconds
	}
	overdue := make([]string, 0)
	for wireID, w := range reg.Watches {
		if w == nil {
			continue
		}
		ref := w.LastVerifiedAtUnix
		if ref <= 0 {
			ref = w.HeadFirstSeenAtUnix
		}
		if ref > 0 && nowUnix-ref > threshold {
			overdue = append(overdue, wireID)
		}
	}
	sort.Strings(overdue)
	return overdue
}

func updateWatchCommentHighWater(
	reg *registry.Registry,
	wireID string,
	expectedHead string,
	policy config.HostPolicy,
	snap eval.PRSnapshot,
) {
	hasCommentScore := false
	for _, r := range policy.Reviewers {
		if r.Mode == config.ReviewerModeCommentScore {
			hasCommentScore = true
			break
		}
	}
	if !hasCommentScore {
		delete(reg.CommentHighWater, wireID)
		return
	}
	prevHW := reg.CommentHighWater[wireID]
	nextHW := make(map[string]eval.CommentHighWater)
	for _, r := range policy.Reviewers {
		if r.Mode != config.ReviewerModeCommentScore {
			continue
		}
		cur := prevHW[r.Name]
		if cur.ExpectedHead != expectedHead {
			cur = eval.CommentHighWater{ExpectedHead: expectedHead}
		}
		for _, c := range snap.IssueComments {
			if c.Author == nil || c.Author.TypeName != string(r.ActorType) || c.Author.DatabaseID != r.DatabaseID {
				continue
			}
			if c.FullDatabaseID > cur.MaxSeenFullDatabaseID {
				cur.MaxSeenFullDatabaseID = c.FullDatabaseID
			}
			if c.CreatedAtUnix > cur.MaxSeenCommentCreatedAtUnix {
				cur.MaxSeenCommentCreatedAtUnix = c.CreatedAtUnix
			}
		}
		if cur.MaxSeenFullDatabaseID > 0 {
			nextHW[r.Name] = cur
		}
	}
	if len(nextHW) > 0 {
		reg.CommentHighWater[wireID] = nextHW
	} else {
		delete(reg.CommentHighWater, wireID)
	}
}

func copyHighWaterMap(src map[string]eval.CommentHighWater) map[string]eval.CommentHighWater {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]eval.CommentHighWater, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func isPolicyOrAuthError(err error) bool {
	return errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, github.ErrInvalidRepo) ||
		errors.Is(err, github.ErrGitNotFound) ||
		errors.Is(err, github.ErrRepoIDMismatch) ||
		errors.Is(err, github.ErrUnauthorizedBaseBranch) ||
		errors.Is(err, github.ErrHeadModifiedConfig) ||
		errors.Is(err, github.ErrUnsupportedPolicyMode) ||
		errors.Is(err, github.ErrInvalidRepoConfig) ||
		errors.Is(err, budget.ErrAuthOrNotFound) ||
		errors.Is(err, ghexec.ErrInvalidEnv) ||
		errors.Is(err, ghexec.ErrGHNotFound) ||
		errors.Is(err, ghexec.ErrInsecureSupportDir)
}

func policyErrorReason(err error) string {
	switch {
	case errors.Is(err, github.ErrRepoIDMismatch):
		return "repo_id_mismatch"
	case errors.Is(err, github.ErrUnauthorizedBaseBranch):
		return "unauthorized_base_branch"
	case errors.Is(err, github.ErrHeadModifiedConfig):
		return "head_modified_config"
	case errors.Is(err, github.ErrUnsupportedPolicyMode):
		return "unsupported_config_entry_mode"
	case errors.Is(err, github.ErrInvalidRepoConfig):
		return "invalid_repo_config"
	case errors.Is(err, budget.ErrAuthOrNotFound):
		return "auth_or_not_found"
	default:
		return "policy_error"
	}
}

func isPermanentIncompleteError(err error) (string, bool) {
	if errors.Is(err, github.ErrPolicyBlobOIDMismatch) {
		return "policy_blob_oid_mismatch", true
	}
	var inc *github.IncompleteError
	if errors.As(err, &inc) && inc.Permanent {
		return inc.Reason, true
	}
	if errors.Is(err, github.ErrPermanentIncomplete) {
		return "incomplete_snapshot", true
	}
	return "", false
}

func transientErrorReason(err error) string {
	var inc *github.IncompleteError
	if errors.As(err, &inc) && inc.Reason != "" {
		return inc.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "gh_timeout"
	}
	return "transport_error"
}

func sanitizeSingleLine(raw string) string {
	return externalwire.Truncate(raw, 200)
}
