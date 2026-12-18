package sweep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
	swBaseOID  = "1111111111111111111111111111111111111111"
	swHeadOID  = "2222222222222222222222222222222222222222"
	swHeadOID2 = "3333333333333333333333333333333333333333"
	swMergeOID = "4444444444444444444444444444444444444444"
)

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock(startUnix int64) *fakeClock {
	return &fakeClock{now: time.Unix(startUnix, 0).UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) SetUnix(u int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = time.Unix(u, 0).UTC()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

type fakeSender struct {
	mu      sync.Mutex
	frames  []externalwire.Frame
	raws    [][]byte
	offline bool
	reject  externalwire.ErrorCode
	sendFn  func(ctx context.Context, sockPath string, encodedFrame []byte) (externalwire.Ack, error)
}

func (s *fakeSender) SendSnapshot(ctx context.Context, sockPath string, encodedFrame []byte) (externalwire.Ack, error) {
	s.mu.Lock()
	fn := s.sendFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, sockPath, encodedFrame)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		return externalwire.Ack{}, errors.New("dial unix: connection refused")
	}
	if s.reject != "" {
		return externalwire.RejectedAck(s.reject), fmt.Errorf("bellhop rejected snapshot: %s", s.reject)
	}
	frame, err := externalwire.DecodeFrame(encodedFrame, time.Now().UTC().Unix())
	if err != nil {
		// Decode with an unbounded timestamp anchor matching test fake clocks.
		frame, err = externalwire.DecodeFrame(encodedFrame, 1700000000)
	}
	if err == nil {
		s.frames = append(s.frames, frame)
	}
	s.raws = append(s.raws, append([]byte(nil), encodedFrame...))
	return externalwire.SnapshotOKAck(len(frame.Notices)), nil
}

func (s *fakeSender) LastFrame(t *testing.T, nowUnix int64) externalwire.Frame {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.raws) == 0 {
		t.Fatal("no snapshot frames transmitted")
	}
	raw := s.raws[len(s.raws)-1]
	frame, err := externalwire.DecodeFrame(raw, nowUnix)
	if err != nil {
		t.Fatalf("DecodeFrame last raw (%d bytes): %v", len(raw), err)
	}
	return frame
}

func (s *fakeSender) FrameCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.raws)
}

type fakeBatchFetcher struct {
	batchFn func(ctx context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error)
}

func (f *fakeBatchFetcher) ProbeViewer(context.Context, string) (github.ViewerProbeResult, error) {
	return github.ViewerProbeResult{}, nil
}
func (f *fakeBatchFetcher) ResolveRepoIdentity(context.Context, string, string, string) (github.RepoIdentity, error) {
	return github.RepoIdentity{}, nil
}
func (f *fakeBatchFetcher) TipBootstrap(context.Context, string, string, string, int) (github.TipBootstrapResult, error) {
	return github.TipBootstrapResult{}, nil
}
func (f *fakeBatchFetcher) FetchPRSnapshot(context.Context, github.FetchRequest) (github.FetchResult, error) {
	return github.FetchResult{}, nil
}
func (f *fakeBatchFetcher) DoctorProbeRepo(context.Context, github.DoctorProbeRequest) (github.DoctorProbeResult, error) {
	return github.DoctorProbeResult{}, nil
}
func (f *fakeBatchFetcher) FetchBatchPRSnapshots(ctx context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
	return f.batchFn(ctx, reqs)
}

func greenFetchResult(t *testing.T, req github.FetchRequest, mut func(*eval.PRSnapshot)) github.FetchResult {
	t.Helper()
	sum := sha256.Sum256(nil)
	sha := req.UserConfigSHA256
	if sha == "" {
		sha = hex.EncodeToString(sum[:])
	}
	eff, err := config.MergeEffective(req.UserConfig, sha, config.DefaultHost, swBaseOID, nil)
	if err != nil {
		t.Fatalf("MergeEffective: %v", err)
	}
	snap := eval.PRSnapshot{
		Complete:         true,
		Host:             config.DefaultHost,
		RepoID:           req.ExpectedRepoID,
		Repo:             req.Owner + "/" + req.Repo,
		ViewerPermission: "ADMIN",
		PRNumber:         req.PR,
		State:            "OPEN",
		BaseRefName:      req.ExpectedBase,
		BaseRefOID:       swBaseOID,
		HeadRefOID:       req.ExpectedHead,
		Mergeable:        "MERGEABLE",
		MergeStateStatus: "CLEAN",
		ReviewDecision:   "APPROVED",
		Author:           &eval.Actor{TypeName: "User", Login: "alice", DatabaseID: 101},
		HeadCommit: &eval.CommitChecks{
			OID:                      req.ExpectedHead,
			CommittedAtUnix:          1700000000,
			StatusCheckRollupPresent: true,
			StatusCheckRollupState:   "SUCCESS",
			CheckSuites: []eval.CheckSuite{{
				ID:            "CS_1",
				Status:        "COMPLETED",
				Conclusion:    "SUCCESS",
				AppSlug:       "github-actions",
				AppDatabaseID: config.GitHubActionsAppID,
				WorkflowRun: &eval.WorkflowRun{
					ID:                 "WFR_1",
					RunNumber:          1,
					RunAttempt:         1,
					Event:              "pull_request",
					WorkflowDatabaseID: 500,
					WorkflowName:       "CI",
				},
			}},
			CheckRuns: []eval.CheckRun{{
				ID:           "CR_1",
				Name:         "CI / test",
				Status:       "COMPLETED",
				Conclusion:   "SUCCESS",
				CheckSuiteID: "CS_1",
			}},
		},
		BaseRef: &eval.BaseRef{
			BranchProtectionRule: &eval.BranchProtection{RequiresStatusChecks: false},
			RulesComplete:        true,
		},
	}
	if mut != nil {
		mut(&snap)
	}
	return github.FetchResult{Snapshot: snap, Policy: eff, Step2Ran: true}
}

func seedWatch(t *testing.T, store *registry.Store, repoID uint64, pr int, head string, phase eval.Phase, nowUnix int64) (string, string) {
	t.Helper()
	uid, err := registry.NewWatchUID()
	if err != nil {
		t.Fatalf("NewWatchUID: %v", err)
	}
	wireID := registry.WireID(repoID, pr)
	err = store.Update(func(reg *registry.Registry) error {
		reg.Watches[wireID] = &registry.WatchRecord{
			WatchUID:            uid,
			Host:                config.DefaultHost,
			RepoID:              repoID,
			CanonicalRepo:       "acme/widget",
			PR:                  pr,
			ExpectedBase:        "main",
			ExpectedHead:        head,
			Phase:               phase,
			Worktree:            "/tmp/wt/widget",
			Workstream:          "ws-1",
			HeadFirstSeenAtUnix: nowUnix,
		}
		reg.DeleteRecentTerminal(wireID)
		return nil
	})
	if err != nil {
		t.Fatalf("seedWatch: %v", err)
	}
	return wireID, uid
}

func writeCustomUserConfig(t *testing.T, home string, body string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "doorman")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
}

// Snapshot projection enforces <= 12 notices, live watch supersession on the same
// wire_id, and deterministic detail -> worktree -> oldest terminal trimming <= 16,384 bytes.
func TestBuildSnapshotCapacityAndByteBudgetTrimming(t *testing.T) {
	nowUnix := int64(1700001000)
	reg := registry.NewEmpty()

	// 1,024-byte worktree containing quotes and backslashes that double under JSON escaping.
	heavyWorktree := "/" + strings.Repeat(`a\"b`, 255) + "xyz"
	if len(heavyWorktree) != externalwire.MaxWorktreeBytes {
		t.Fatalf("heavyWorktree len = %d, want %d", len(heavyWorktree), externalwire.MaxWorktreeBytes)
	}
	// 120-scalar 3-byte CJK detail (360 UTF-8 bytes).
	cjkDetail := strings.Repeat("漢", externalwire.MaxDetailScalars)

	// 10 live settled watches with max worktrees + CJK details.
	for i := 1; i <= registry.MaxConcurrentWatches; i++ {
		uid, _ := registry.NewWatchUID()
		wid := registry.WireID(100, i)
		reg.Watches[wid] = &registry.WatchRecord{
			WatchUID:           uid,
			Host:               config.DefaultHost,
			RepoID:             100,
			CanonicalRepo:      "acme/widget",
			PR:                 i,
			ExpectedBase:       "main",
			ExpectedHead:       swHeadOID,
			Phase:              eval.PhaseMerge,
			Worktree:           heavyWorktree,
			LastVerifiedAtUnix: nowUnix,
			StageBState:        eval.StageBState{Settled: true},
			ActiveNotice: &registry.ActiveNoticeRecord{
				EventID:       registry.ComputeEventID(uid, swHeadOID, "merge", 1, externalwire.KindReadyToMerge),
				Kind:          externalwire.KindReadyToMerge,
				Urgency:       externalwire.UrgencyAttention,
				Title:         fmt.Sprintf("PR #%d · ready to merge", i),
				Detail:        cjkDetail,
				Worktree:      heavyWorktree,
				URL:           fmt.Sprintf("https://github.com/acme/widget/pull/%d", i),
				ExpiresAtUnix: nowUnix + TTLReadyToMerge,
				Notified:      false,
			},
		}
	}

	// 10 recent terminals: one collides with live watch PR #1 (reopened PR),
	// 9 distinct terminals with timestamps 1001..1009 (so #9 and #8 are newest).
	reg.RecentTerminals = append(reg.RecentTerminals, &registry.RecentTerminalRecord{
		WireID:         registry.WireID(100, 1), // collides with live watch!
		EventID:        "dm:reopenedcolliding",
		Kind:           externalwire.KindClosed,
		Urgency:        externalwire.UrgencyDone,
		Title:          "PR #1 · closed",
		Detail:         cjkDetail,
		Worktree:       heavyWorktree,
		ExpiresAtUnix:  nowUnix + TTLClosed,
		RecordedAtUnix: 9999,
	})
	for i := 1; i <= 9; i++ {
		reg.RecentTerminals = append(reg.RecentTerminals, &registry.RecentTerminalRecord{
			WireID:         registry.WireID(200, i),
			EventID:        fmt.Sprintf("dm:term%d", i),
			Kind:           externalwire.KindMerged,
			Urgency:        externalwire.UrgencyDone,
			Title:          fmt.Sprintf("PR #%d · merged", i),
			Detail:         cjkDetail,
			Worktree:       heavyWorktree,
			URL:            fmt.Sprintf("https://github.com/acme/widget/pull/%d", i),
			ExpiresAtUnix:  nowUnix + TTLMerged,
			RecordedAtUnix: int64(1000 + i),
		})
	}

	proj, err := BuildSnapshot(reg, nowUnix)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if len(proj.Frame.Notices) > externalwire.MaxNoticesPerSnapshot {
		t.Fatalf("notices = %d, want <= %d", len(proj.Frame.Notices), externalwire.MaxNoticesPerSnapshot)
	}
	if len(proj.Encoded) > externalwire.MaxFrameBytes {
		t.Fatalf("encoded bytes = %d, want <= %d", len(proj.Encoded), externalwire.MaxFrameBytes)
	}

	// Verify frame strictly decodes under bellhop.external.v1 wire rules.
	decoded, err := externalwire.DecodeFrame(proj.Encoded, nowUnix)
	if err != nil {
		t.Fatalf("DecodeFrame rejected projected snapshot: %v", err)
	}
	if len(decoded.Notices) != 12 {
		t.Fatalf("decoded notices = %d, want 12 (10 live + 2 newest terminals)", len(decoded.Notices))
	}

	// Verify colliding live watch PR #1 superseded the retained closed terminal.
	for _, n := range decoded.Notices {
		if n.ID == registry.WireID(100, 1) && n.Kind != externalwire.KindReadyToMerge {
			t.Fatalf("PR #1 should carry live ready_to_merge, got %s", n.Kind)
		}
	}
	// Verify newest two non-colliding terminals (200:9 and 200:8) kept, and lower-priority terminals retired.
	foundTerm9, foundTerm8 := false, false
	for _, n := range decoded.Notices {
		if n.ID == registry.WireID(200, 9) {
			foundTerm9 = true
		}
		if n.ID == registry.WireID(200, 8) {
			foundTerm8 = true
		}
	}
	if !foundTerm9 || !foundTerm8 {
		t.Fatalf("expected newest two terminals 200:9 and 200:8 in snapshot, got %+v", decoded.Notices)
	}

	// Verify details were trimmed before worktrees, and higher-priority worktrees were retained where budget allowed.
	for _, n := range decoded.Notices {
		if n.Detail != "" {
			t.Errorf("expected detail trimmed under byte pressure on %s, got %q", n.ID, n.Detail)
		}
	}
	if decoded.Notices[0].Worktree == "" {
		t.Errorf("expected highest-priority watch to preserve worktree after trimming lower-priority items")
	}
	if decoded.Notices[11].Worktree != "" {
		t.Errorf("expected lowest-priority item worktree trimmed to fit 16,384-byte budget")
	}

	// Retire dropped terminals and verify --idle-exit will not stall once watches clear.
	RetireTerminals(reg, proj.RetiredTerminals)
	if len(reg.RecentTerminals) != 2 {
		t.Fatalf("surviving RecentTerminals = %d, want 2", len(reg.RecentTerminals))
	}
}

// Level-triggered state-machine tests: edge reconcile=false -> ACK -> reconcile=true,
// offline ready -> transient error -> re-settle -> reconnect preserves reconcile=false,
// Bellhop restart restores silently (reconcile=true), continuity loss (360s gap & clock rollback)
// withdraws green card immediately, and transient ticks 1-2 omit green while tick 3 emits
// incomplete_snapshot once (ticks 4..100 deduplicated) and recovery restores saved_positive.notified.
func TestSweepStateMachineTransitions(t *testing.T) {
	t.Run("edge_ack_and_bellhop_restart", func(t *testing.T) {
		home := t.TempDir()
		store, err := registry.NewStore(home)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Tick 1 (t=0): 1st green observation -> still settling -> omitted.
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
			t.Fatalf("tick 1 expected 0 notices while settling, got %d", len(f.Notices))
		}

		// Tick 2 (t+60s): grace(45s) & settle(15s) elapsed, 2nd obs -> settled! reconcile: false.
		clk.Advance(60 * time.Second)
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		f2 := sender.LastFrame(t, clk.Now().Unix())
		if len(f2.Notices) != 1 || f2.Notices[0].ID != wid || f2.Notices[0].Kind != externalwire.KindReadyToMerge || f2.Notices[0].Reconcile {
			t.Fatalf("tick 2 unexpected frame: %+v", f2.Notices)
		}
		eventID := f2.Notices[0].EventID

		// Verify ACK marked BOTH active_notice.notified and saved_positive.notified = true.
		reg, _ := store.Load()
		if !reg.Watches[wid].ActiveNotice.Notified || !reg.Watches[wid].SavedPositive.Notified {
			t.Fatalf("expected active_notice and saved_positive notified=true after ACK")
		}

		// Tick 3 (t+120s, simulating Bellhop restart clearing in-memory store):
		// sends same event_id with reconcile: true (0 chimes!).
		clk.Advance(60 * time.Second)
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 3: %v", err)
		}
		f3 := sender.LastFrame(t, clk.Now().Unix())
		if len(f3.Notices) != 1 || f3.Notices[0].EventID != eventID || !f3.Notices[0].Reconcile {
			t.Fatalf("tick 3 expected reconcile:true with same event_id %q, got %+v", eventID, f3.Notices)
		}
	})

	t.Run("offline_ready_transient_error_resettle_reconnect_preserves_first_alert", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

		sender := &fakeSender{offline: true}
		transientMode := false
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				if transientMode {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Err: &github.IncompleteError{Permanent: false, Reason: "gh_timeout"}},
					}, nil
				}
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Settle while Bellhop is offline (ticks 1 & 2).
		_, _ = eng.RunOnce(context.Background())
		clk.Advance(60 * time.Second)
		res2, err := eng.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if res2.SnapshotPushed || res2.BellhopError == "" {
			t.Fatalf("expected offline bellhop error, got %+v", res2)
		}
		reg, _ := store.Load()
		if reg.Watches[wid].SavedPositive == nil || reg.Watches[wid].SavedPositive.Notified {
			t.Fatalf("expected SavedPositive with Notified=false while offline, got %+v", reg.Watches[wid].SavedPositive)
		}
		origEventID := reg.Watches[wid].SavedPositive.EventID

		// Tick 3: transient error resets StageBState & omits active_notice, preserving SavedPositive.Notified=false.
		transientMode = true
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		reg, _ = store.Load()
		if reg.Watches[wid].ActiveNotice != nil || reg.Watches[wid].SavedPositive == nil || reg.Watches[wid].SavedPositive.Notified {
			t.Fatalf("transient error must omit ActiveNotice and preserve SavedPositive(Notified=false)")
		}

		// Bellhop reconnects! Ticks 4 & 5: PR recovers green and re-settles.
		transientMode = false
		sender.offline = false
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background()) // obs 1 (settling -> omitted)
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
			t.Fatalf("expected omitted while re-settling, got %+v", f.Notices)
		}

		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background()) // obs 2 (settled!)
		fFinal := sender.LastFrame(t, clk.Now().Unix())
		if len(fFinal.Notices) != 1 || fFinal.Notices[0].EventID != origEventID || fFinal.Notices[0].Reconcile {
			t.Fatalf("expected restored origEventID %q with reconcile:false (first alert preserved!), got %+v", origEventID, fFinal.Notices)
		}
	})

	t.Run("offline_green_then_pending_sends_zero_obsolete_green", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

		sender := &fakeSender{offline: true}
		pendingMode := false
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
						if pendingMode {
							s.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
							s.HeadCommit.CheckRuns[0].Conclusion = ""
						}
					})},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Settle while offline.
		_, _ = eng.RunOnce(context.Background())
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())

		// Flip to pending while still offline.
		pendingMode = true
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())

		// Bellhop reconnects: 0 obsolete green sent!
		sender.offline = false
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
			t.Fatalf("expected 0 obsolete green notices after reconnect, got %+v", f.Notices)
		}
	})

	t.Run("continuity_gap_and_clock_rollback_withdraw_green_until_resettled", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

		sender := &fakeSender{}
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Settle at t=0 and t=60.
		_, _ = eng.RunOnce(context.Background())
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if len(sender.LastFrame(t, clk.Now().Unix()).Notices) != 1 {
			t.Fatal("expected settled notice on tick 2")
		}

		// 360s observation gap (> 300s max_settle_observation_gap_seconds) resets settled=false -> omitted immediately!
		clk.Advance(360 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
			t.Fatalf("expected green withdrawn immediately on 360s gap, got %+v", f.Notices)
		}
		reg, _ := store.Load()
		if reg.Watches[wid].StageBState.Settled {
			t.Fatal("StageBState.Settled should be false after 360s gap")
		}

		// Re-settle cleanly after 60s.
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 1 || !f.Notices[0].Reconcile {
			t.Fatalf("expected re-settled notice with reconcile:true, got %+v", f.Notices)
		}

		// Backward wall-clock jump also resets settled=false and omits immediately!
		clk.SetUnix(clk.Now().Unix() - 10)
		_, _ = eng.RunOnce(context.Background())
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
			t.Fatalf("expected green withdrawn immediately on backward clock, got %+v", f.Notices)
		}
	})

	t.Run("transient_outage_ticks_1_2_omit_tick3_once_ticks_4_100_dedup_recovery_restores", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

		sender := &fakeSender{}
		outage := false
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				if outage {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Err: &github.IncompleteError{Permanent: false, Reason: "http_503"}},
					}, nil
				}
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Settle and ACK green notice.
		_, _ = eng.RunOnce(context.Background())
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		greenEventID := sender.LastFrame(t, clk.Now().Unix()).Notices[0].EventID

		// Outage ticks 1-2: green omitted immediately, SavedPositive preserved.
		outage = true
		for tick := 1; tick <= 2; tick++ {
			clk.Advance(60 * time.Second)
			_, _ = eng.RunOnce(context.Background())
			if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
				t.Fatalf("outage tick %d expected 0 notices, got %+v", tick, f.Notices)
			}
		}

		// Outage tick 3: emits incomplete_snapshot/error ONCE with reconcile=false.
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		f3 := sender.LastFrame(t, clk.Now().Unix())
		if len(f3.Notices) != 1 || f3.Notices[0].Kind != externalwire.KindIncompleteSnapshot || f3.Notices[0].Urgency != externalwire.UrgencyError || f3.Notices[0].Reconcile {
			t.Fatalf("outage tick 3 unexpected frame: %+v", f3.Notices)
		}
		errEventID := f3.Notices[0].EventID

		// Outage ticks 4..100: deduplicated (same event_id, zero state_edge_seq bumps, reconcile: true).
		regBefore, _ := store.Load()
		seqAtTick3 := regBefore.Watches[wid].StateEdgeSeq
		for tick := 4; tick <= 100; tick++ {
			clk.Advance(60 * time.Second)
			_, _ = eng.RunOnce(context.Background())
			ft := sender.LastFrame(t, clk.Now().Unix())
			if len(ft.Notices) != 1 || ft.Notices[0].EventID != errEventID || !ft.Notices[0].Reconcile {
				t.Fatalf("outage tick %d not deduplicated: %+v", tick, ft.Notices)
			}
		}
		regAfter, _ := store.Load()
		if regAfter.Watches[wid].StateEdgeSeq != seqAtTick3 {
			t.Fatalf("state_edge_seq bumped during deduplicated outage: %d -> %d", seqAtTick3, regAfter.Watches[wid].StateEdgeSeq)
		}

		// Recovery: matching green re-settles and restores SavedPositive with reconcile: true (since SavedPositive.Notified == true!).
		outage = false
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background()) // obs 1 settling
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background()) // obs 2 settled
		fRec := sender.LastFrame(t, clk.Now().Unix())
		if len(fRec.Notices) != 1 || fRec.Notices[0].Kind != externalwire.KindReadyToMerge || fRec.Notices[0].EventID != greenEventID || !fRec.Notices[0].Reconcile {
			t.Fatalf("expected recovered greenEventID %q with reconcile:true, got %+v", greenEventID, fRec.Notices)
		}
	})
}

// Rate-limit throttling > 600s omits green cards without writing budget state.
func TestSweepRateLimitOver600sOmitsGreen(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	bStore, err := budget.NewStore(store.SupportDir(), config.DefaultHost)
	if err != nil {
		t.Fatalf("budget.NewStore: %v", err)
	}
	clk := newFakeClock(1700000000)
	wid, _ := seedWatch(t, store, 100, 42, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

	sender := &fakeSender{}
	calls := 0
	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			calls++
			return map[string]github.BatchFetchResult{
				reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
			}, nil
		},
	}
	eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Budget: bStore, Fetcher: fetcher, Sender: sender, Clock: clk})

	// Settle green at t=0 and t=60.
	_, _ = eng.RunOnce(context.Background())
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background())
	if calls != 2 || len(sender.LastFrame(t, clk.Now().Unix()).Notices) != 1 {
		t.Fatalf("expected settled notice, calls=%d", calls)
	}

	// Activate primary cooldown for 1800s.
	if _, err := bStore.RecordCooldown(clk.Now().Unix()+1800, "http_403_primary_rate_limit", clk.Now().Unix()); err != nil {
		t.Fatalf("RecordCooldown: %v", err)
	}
	statBefore, _ := os.Stat(bStore.BudgetPath())

	// At +300s (<= 600s since last verified): skips GitHub, green still visible, heartbeat status=rate_limited.
	clk.Advance(300 * time.Second)
	resMid, err := eng.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rate-limit +300s tick: %v", err)
	}
	if !resMid.RateLimited || resMid.Heartbeat.Status != "rate_limited" || calls != 2 {
		t.Fatalf("expected Step-0 skip with status=rate_limited, got res=%+v calls=%d", resMid, calls)
	}
	if len(sender.LastFrame(t, clk.Now().Unix()).Notices) != 1 {
		t.Fatalf("expected green card retained within 600s freshness window")
	}

	// At +601s (> 600s since last verified): skips GitHub AND omits green card while preserving SavedPositive!
	clk.Advance(301 * time.Second)
	resLate, err := eng.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rate-limit +601s tick: %v", err)
	}
	if !resLate.RateLimited || calls != 2 {
		t.Fatalf("expected Step-0 skip at +601s, calls=%d", calls)
	}
	if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
		t.Fatalf("expected green card omitted after > 600s throttle, got %+v", f.Notices)
	}
	reg, _ := store.Load()
	if reg.Watches[wid].SavedPositive == nil {
		t.Fatal("SavedPositive must be preserved across rate-limit throttle")
	}
	statAfter, _ := os.Stat(bStore.BudgetPath())
	if !statAfter.ModTime().Equal(statBefore.ModTime()) {
		t.Fatal("Step-0 rate-limit check must never mutate budget file")
	}
}

// Concurrent track remove / track add during in-flight sweep poll proves commit-time
// (watch_uid, expected_head, expected_base) freshness guard discards stale results!
func TestSweepCommitTimeFreshnessGuardDiscardsStalePolls(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)

	wRemoved, _ := seedWatch(t, store, 100, 1, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
	wReadded, _ := seedWatch(t, store, 100, 2, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
	sender := &fakeSender{}

	// Disable grace/settle so any uncommitted green would immediately surface if not guarded.
	writeCustomUserConfig(t, home, `{"schema":"doorman.config.v1","grace_after_push_seconds":0,"settle_window_seconds":0}`)

	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			// Simulate concurrent `track remove` on PR #1 and `track add --head new` on PR #2
			// while the GitHub poll is in flight (registry.lock is NOT held!).
			newUID, _ := registry.NewWatchUID()
			err := store.Update(func(reg *registry.Registry) error {
				delete(reg.Watches, wRemoved)
				reg.Watches[wReadded].WatchUID = newUID
				reg.Watches[wReadded].ExpectedHead = swHeadOID2
				return nil
			})
			if err != nil {
				t.Errorf("concurrent store.Update failed (registry.lock held across poll?): %v", err)
			}

			out := make(map[string]github.BatchFetchResult, len(reqs))
			for _, r := range reqs {
				out[r.Key] = github.BatchFetchResult{Result: greenFetchResult(t, r.Request, nil)}
			}
			return out, nil
		},
	}

	eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
	if _, err := eng.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	reg, _ := store.Load()
	if _, exists := reg.Watches[wRemoved]; exists {
		t.Fatal("removed watch was resurrected by stale poll")
	}
	w2 := reg.Watches[wReadded]
	if w2 == nil || w2.ExpectedHead != swHeadOID2 || w2.ActiveNotice != nil || w2.StageBState.Settled {
		t.Fatalf("re-registered watch was polluted by stale head poll: %+v", w2)
	}
	if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 0 {
		t.Fatalf("expected 0 stale notices emitted, got %+v", f.Notices)
	}
}

// Idle exit completes cleanly once zero active watches remain and all surviving
// unexpired recent terminals have been acknowledged (or expired).
func TestSweepRunIdleExitAndTerminalRetirement(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)
	wid, _ := seedWatch(t, store, 100, 7, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

	sender := &fakeSender{offline: true}
	ticks := 0
	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			return map[string]github.BatchFetchResult{
				reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
					s.State = "MERGED"
					s.MergeCommitOID = swMergeOID
				})},
			}, nil
		},
	}

	// Custom clock reconnects Bellhop on the 2nd sleep so tick 1 retires PR to recent_terminals
	// (unnotified while offline -> must NOT exit yet!), and tick 2 delivers & ACKs -> exits 0!
	loopClock := &scriptedClock{
		fakeClock: clk,
		onSleep: func() {
			ticks++
			if ticks == 1 {
				sender.offline = false
			}
		},
	}

	eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: loopClock})
	if err := eng.Run(context.Background(), RunOptions{Interval: 60 * time.Second, IdleExit: true}); err != nil {
		t.Fatalf("Run --idle-exit: %v", err)
	}
	if ticks != 1 {
		t.Fatalf("expected exactly 1 sleep (2 ticks: retire offline, then ACK online), got %d sleeps", ticks)
	}

	reg, _ := store.Load()
	if len(reg.Watches) != 0 {
		t.Fatalf("expected 0 active watches, got %d", len(reg.Watches))
	}
	if len(reg.RecentTerminals) != 1 || reg.RecentTerminals[0].WireID != wid || !reg.RecentTerminals[0].Notified {
		t.Fatalf("expected 1 notified recent terminal for %q, got %+v", wid, reg.RecentTerminals)
	}
}

type scriptedClock struct {
	*fakeClock
	onSleep func()
}

func (c *scriptedClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := c.fakeClock.Sleep(ctx, d); err != nil {
		return err
	}
	if c.onSleep != nil {
		c.onSleep()
	}
	return nil
}

// Real AF_UNIX external.sock round-trip test verifying shutdown(SHUT_WR),
// externalwire.DecodeFrame on the server side, and externalwire.Ack.EncodeLine back.
func TestRealUnixSocketExternalSockRoundTrip(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "dm-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "external.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	nowUnix := time.Now().UTC().Unix()
	var srvMu sync.Mutex
	var received []externalwire.Frame
	var rejectNext externalwire.ErrorCode

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// io.ReadAll returns ONLY when the client half-closes via shutdown(SHUT_WR)!
			raw, readErr := io.ReadAll(io.LimitReader(conn, externalwire.MaxFrameBytes+1))
			if readErr != nil {
				_ = conn.Close()
				continue
			}
			srvMu.Lock()
			rej := rejectNext
			srvMu.Unlock()
			var ack externalwire.Ack
			if rej != "" {
				ack = externalwire.RejectedAck(rej)
			} else {
				frame, decErr := externalwire.DecodeFrame(raw, nowUnix)
				if decErr != nil {
					ack = externalwire.RejectedAck(externalwire.ErrMalformedJSON)
				} else {
					srvMu.Lock()
					received = append(received, frame)
					srvMu.Unlock()
					ack = externalwire.SnapshotOKAck(len(frame.Notices))
				}
			}
			line, _ := ack.EncodeLine()
			_, _ = conn.Write(line)
			_ = conn.Close()
		}
	}()

	home := t.TempDir()
	writeCustomUserConfig(t, home, fmt.Sprintf(`{"schema":"doorman.config.v1","grace_after_push_seconds":0,"settle_window_seconds":0,"notify":{"external_socket":%q}}`, sockPath))
	store, _ := registry.NewStore(home)
	clk := newFakeClock(nowUnix)
	wid, _ := seedWatch(t, store, 777, 12, swHeadOID, eval.PhaseMerge, nowUnix)

	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			return map[string]github.BatchFetchResult{
				reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
			}, nil
		},
	}

	eng := NewEngine(EngineOptions{
		HomeDir: home,
		Store:   store,
		Fetcher: fetcher,
		Sender:  NewSocketSender(),
		Clock:   clk,
		GHStats: func() ghexec.Stats { return ghexec.Stats{ActivePIDs: []int{}} },
	})

	res, err := eng.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce over real unix socket: %v", err)
	}
	if !res.SnapshotPushed || res.BellhopError != "" || res.Heartbeat.Status != "ok" {
		t.Fatalf("unexpected real-socket tick result: %+v", res)
	}

	srvMu.Lock()
	gotCount := len(received)
	var gotFrame externalwire.Frame
	if gotCount > 0 {
		gotFrame = received[0]
	}
	srvMu.Unlock()
	if gotCount != 1 || len(gotFrame.Notices) != 1 || gotFrame.Notices[0].ID != wid || gotFrame.Notices[0].Reconcile {
		t.Fatalf("server received unexpected frame: count=%d frame=%+v", gotCount, gotFrame)
	}

	// Test PushCurrentSnapshot helper + rejection handling over real unix socket.
	pushed, err := PushCurrentSnapshot(context.Background(), home, store, NewSocketSender(), nowUnix)
	if err != nil || !pushed {
		t.Fatalf("PushCurrentSnapshot: pushed=%v err=%v", pushed, err)
	}

	srvMu.Lock()
	rejectNext = externalwire.ErrStoreFull
	srvMu.Unlock()
	if _, err := NewSocketSender().SendSnapshot(context.Background(), sockPath, []byte(`{"kind":"snapshot","notices":[],"schema":"bellhop.external.v1","source":"doorman"}`)); err == nil || !strings.Contains(err.Error(), "store_full") {
		t.Fatalf("expected store_full rejection, got %v", err)
	}

	_ = ln.Close()
	<-srvDone
}

// Cover all remaining semantic outcomes, permanent errors, review_passed, and heartbeat fields.
func TestSweepOutcomeMatrixAndPolicyErrors(t *testing.T) {
	home := t.TempDir()
	writeCustomUserConfig(t, home, `{"schema":"doorman.config.v1","grace_after_push_seconds":0,"settle_window_seconds":0}`)
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)
	sender := &fakeSender{}

	cases := []struct {
		name     string
		phase    eval.Phase
		mut      func(*eval.PRSnapshot)
		fetchErr error
		wantKind externalwire.Kind
		wantUrg  externalwire.Urgency
		wantOmit bool
		terminal bool
	}{
		{"review_passed", eval.PhaseReview, nil, nil, externalwire.KindReviewPassed, externalwire.UrgencyDone, false, false},
		{"conflict", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.Mergeable = "CONFLICTING" }, nil, externalwire.KindConflict, externalwire.UrgencyError, false, false},
		{"ci_failed", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE" }, nil, externalwire.KindCIFailed, externalwire.UrgencyError, false, false},
		{"changes_requested", eval.PhaseMerge, func(s *eval.PRSnapshot) {
			s.ReviewThreads = []eval.ReviewThread{{
				ID:         "T1",
				Path:       "a.go",
				IsResolved: false,
				Author:     &eval.Actor{TypeName: "User", Login: "reviewer", DatabaseID: 202},
			}}
		}, nil, externalwire.KindChangesRequested, externalwire.UrgencyAttention, false, false},
		{"needs_update", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.MergeStateStatus = "BEHIND" }, nil, externalwire.KindNeedsUpdate, externalwire.UrgencyAttention, false, false},
		{"stale_head", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.HeadRefOID = swHeadOID2 }, nil, externalwire.KindStaleHead, externalwire.UrgencyDone, false, false},
		{"queued_for_merge", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.IsInMergeQueue = true }, nil, externalwire.KindInfo, externalwire.UrgencyDone, false, false},
		{"blocked_human_gate", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.MergeStateStatus = "BLOCKED"; s.ReviewDecision = "REVIEW_REQUIRED" }, nil, externalwire.KindInfo, externalwire.UrgencyDone, false, false},
		{"draft_omitted", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.IsDraft = true }, nil, "", "", true, false},
		{"policy_blocked", eval.PhaseMerge, nil, github.ErrRepoIDMismatch, externalwire.KindPolicyBlocked, externalwire.UrgencyError, false, false},
		{"perm_incomplete", eval.PhaseMerge, nil, github.ErrPolicyBlobOIDMismatch, externalwire.KindIncompleteSnapshot, externalwire.UrgencyError, false, false},
		{"merged_diff_head", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.State = "MERGED"; s.MergeCommitOID = "" }, nil, externalwire.KindMergedDifferentHead, externalwire.UrgencyAttention, false, true},
		{"closed", eval.PhaseMerge, func(s *eval.PRSnapshot) { s.State = "CLOSED" }, nil, externalwire.KindClosed, externalwire.UrgencyDone, false, true},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Clear registry between subcases.
			_ = store.Update(func(reg *registry.Registry) error {
				reg.Watches = map[string]*registry.WatchRecord{}
				reg.RecentTerminals = []*registry.RecentTerminalRecord{}
				return nil
			})
			wid, _ := seedWatch(t, store, uint64(300+idx), idx+1, swHeadOID, tc.phase, clk.Now().Unix())
			fetcher := &fakeBatchFetcher{
				batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
					if tc.fetchErr != nil {
						return map[string]github.BatchFetchResult{reqs[0].Key: {Err: tc.fetchErr}}, nil
					}
					return map[string]github.BatchFetchResult{reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, tc.mut)}}, nil
				},
			}
			eng := NewEngine(EngineOptions{
				HomeDir: home,
				Store:   store,
				Fetcher: fetcher,
				Sender:  sender,
				Clock:   clk,
				GHStats: func() ghexec.Stats { return ghexec.Stats{ActivePIDs: []int{999}} },
			})
			res, err := eng.RunOnce(context.Background())
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if len(res.Heartbeat.StuckGHPIDs) != 1 || res.Heartbeat.Status != "degraded" {
				t.Fatalf("expected stuck gh pid to mark heartbeat degraded, got %+v", res.Heartbeat)
			}
			f := sender.LastFrame(t, clk.Now().Unix())
			if tc.wantOmit {
				if len(f.Notices) != 0 {
					t.Fatalf("expected omitted, got %+v", f.Notices)
				}
				return
			}
			if len(f.Notices) != 1 || f.Notices[0].ID != wid || f.Notices[0].Kind != tc.wantKind || f.Notices[0].Urgency != tc.wantUrg {
				t.Fatalf("got notices %+v, want (%s, %s)", f.Notices, tc.wantKind, tc.wantUrg)
			}
			reg, _ := store.Load()
			if tc.terminal {
				if _, stillLive := reg.Watches[wid]; stillLive {
					t.Fatalf("terminal watch %q was not retired", wid)
				}
			}
		})
	}
}

func TestSweepAdditionalEdgeCoverage(t *testing.T) {
	t.Run("real_clock_zero_sleep_and_canceled", func(t *testing.T) {
		var rc realClock
		if rc.Now().IsZero() {
			t.Fatal("realClock.Now returned zero time")
		}
		if err := rc.Sleep(context.Background(), 0); err != nil {
			t.Fatalf("realClock.Sleep(0) = %v, want nil", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := rc.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("realClock.Sleep(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("run_once_and_cancel_and_bad_config", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		sender := &fakeSender{}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: &fakeBatchFetcher{batchFn: func(context.Context, []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			return map[string]github.BatchFetchResult{}, nil
		}}, Sender: sender, Clock: clk})

		if err := eng.Run(context.Background(), RunOptions{Once: true}); err != nil {
			t.Fatalf("Run --once: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := eng.Run(ctx, RunOptions{Interval: time.Second}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Run err = %v, want context.Canceled", err)
		}

		// Invalid canonical user config fails --once and writes degraded heartbeat.
		writeCustomUserConfig(t, home, `{"schema":"doorman.config.v1","unknown_key":true}`)
		if err := eng.Run(context.Background(), RunOptions{Once: true}); err == nil {
			t.Fatal("expected error for invalid canonical config")
		}
		hb, ok, err := store.ReadHeartbeat()
		if err != nil || !ok || hb.Status != "degraded" {
			t.Fatalf("expected degraded heartbeat on config error, got hb=%+v ok=%v err=%v", hb, ok, err)
		}
	})

	t.Run("batch_errors_policy_dedup_comment_hw_and_awaiting_signal", func(t *testing.T) {
		home := t.TempDir()
		writeCustomUserConfig(t, home, `{
			"schema":"doorman.config.v1",
			"grace_after_push_seconds":0,
			"settle_window_seconds":0,
			"hosts":{
				"github.com":{
					"reviewers":[{
						"name":"score-bot",
						"mode":"comment_score",
						"actor_type":"Bot",
						"database_id":888,
						"score_block_regex":"sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)",
						"min_score":80
					}],
					"merge_signal":{
						"mode":"approval",
						"allowed_actors":[{"actor_type":"User","database_id":999}]
					}
				}
			}
		}`)
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 400, 1, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}

		var fetchMode string
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				switch fetchMode {
				case "batch_transient":
					return nil, &github.IncompleteError{Permanent: false, Reason: "http_502"}
				case "batch_rl":
					return nil, &github.RateLimitedError{NextAllowedAtUnix: clk.Now().Unix() + 120, Reason: "graphql_rate_limited"}
				case "policy_auth":
					return map[string]github.BatchFetchResult{reqs[0].Key: {Err: budget.ErrAuthOrNotFound}}, nil
				default:
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
							s.IssueComments = []eval.IssueComment{{
								ID:             "IC_1",
								FullDatabaseID: 555001,
								CreatedAtUnix:  1700000010,
								Author:         &eval.Actor{TypeName: "Bot", Login: "score-bot", DatabaseID: 888},
								Body:           fmt.Sprintf("sha=%s score=90", swHeadOID),
							}}
						})},
					}, nil
				}
			},
		}

		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
		// Awaiting merge_signal + CommentHighWater recorded!
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("awaiting_merge_signal tick: %v", err)
		}
		f := sender.LastFrame(t, clk.Now().Unix())
		if len(f.Notices) != 1 || f.Notices[0].Kind != externalwire.KindInfo || f.Notices[0].Urgency != externalwire.UrgencyDone {
			t.Fatalf("expected silent info/done awaiting_merge_signal, got %+v", f.Notices)
		}
		reg, _ := store.Load()
		if reg.CommentHighWater[wid]["score-bot"].MaxSeenFullDatabaseID != 555001 {
			t.Fatalf("expected comment_high_water updated, got %+v", reg.CommentHighWater[wid])
		}
		// Second identical tick deduplicates permanent notice without bumping StateEdgeSeq.
		seqBefore := reg.Watches[wid].StateEdgeSeq
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		reg2, _ := store.Load()
		if reg2.Watches[wid].StateEdgeSeq != seqBefore {
			t.Fatalf("expected deduped StateEdgeSeq %d, got %d", seqBefore, reg2.Watches[wid].StateEdgeSeq)
		}

		// Policy auth error maps to policy_blocked.
		fetchMode = "policy_auth"
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if f := sender.LastFrame(t, clk.Now().Unix()); len(f.Notices) != 1 || f.Notices[0].Kind != externalwire.KindPolicyBlocked {
			t.Fatalf("expected policy_blocked, got %+v", f.Notices)
		}

		// Batch-level transient & batch-level rate-limit errors.
		fetchMode = "batch_transient"
		clk.Advance(60 * time.Second)
		if res, err := eng.RunOnce(context.Background()); err != nil || res.Heartbeat.Status != "degraded" {
			t.Fatalf("expected degraded on batch transient, got res=%+v err=%v", res, err)
		}
		fetchMode = "batch_rl"
		clk.Advance(700 * time.Second)
		if res, err := eng.RunOnce(context.Background()); err != nil || !res.RateLimited || len(res.Heartbeat.OverdueWatches) != 1 {
			t.Fatalf("expected rate_limited + overdue watch, got res=%+v err=%v", res, err)
		}
	})

	t.Run("snapshot_helpers_and_byte_budget_terminal_drop", func(t *testing.T) {
		if proj, err := BuildSnapshot(nil, 100); err != nil || len(proj.Frame.Notices) != 0 {
			t.Fatalf("BuildSnapshot(nil) = %+v, %v", proj, err)
		}
		if !IsRegistryIdle(nil, 100) {
			t.Fatal("nil registry should be idle")
		}
		reg := registry.NewEmpty()
		reg.RecentTerminals = []*registry.RecentTerminalRecord{{
			WireID:        registry.WireID(1, 1),
			EventID:       "dm:expired",
			Kind:          externalwire.KindClosed,
			Urgency:       externalwire.UrgencyDone,
			Title:         "PR #1 · closed",
			ExpiresAtUnix: 90,
			Notified:      false,
		}}
		if !IsRegistryIdle(reg, 100) {
			t.Fatal("registry with only expired unnotified terminal should be idle")
		}
		if CanonicalPRURL("other.example", "a/b", 1) != "" || CanonicalPRURL("github.com", "bad slug", 1) != "" {
			t.Fatal("expected invalid CanonicalPRURL to return empty")
		}

		// Verify terminal eviction drops oldest excess terminals under tight byte cap.
		items := []projectionItem{
			{wireID: "gh:repo:1:pr:1", isTerminal: false, notice: externalwire.Notice{ID: "gh:repo:1:pr:1", EventID: "dm:1", Kind: externalwire.KindReadyToMerge, Urgency: externalwire.UrgencyAttention, Title: "PR #1 · ready to merge", ExpiresAtUnix: 5000}},
			{wireID: "gh:repo:1:pr:2", isTerminal: true, notice: externalwire.Notice{ID: "gh:repo:1:pr:2", EventID: "dm:2", Kind: externalwire.KindMerged, Urgency: externalwire.UrgencyDone, Title: "PR #2 · merged", ExpiresAtUnix: 5000}},
			{wireID: "gh:repo:1:pr:3", isTerminal: true, notice: externalwire.Notice{ID: "gh:repo:1:pr:3", EventID: "dm:3", Kind: externalwire.KindClosed, Urgency: externalwire.UrgencyDone, Title: "PR #3 · closed", ExpiresAtUnix: 5000}},
		}
		fitted, retired, err := fitFrameByteBudget(items, nil, 300)
		if err != nil {
			t.Fatalf("fitFrameByteBudget: %v", err)
		}
		if len(fitted) != 1 || len(retired) != 2 {
			t.Fatalf("expected byte-budget eviction to drop 2 terminals, got fitted=%d retired=%v", len(fitted), retired)
		}
	})

	t.Run("socket_sender_negative_cases_and_push_current_snapshot_errors", func(t *testing.T) {
		sender := NewSocketSender()
		// Oversize rejected locally without dialing.
		if _, err := sender.SendSnapshot(context.Background(), "/nonexistent", make([]byte, externalwire.MaxFrameBytes+1)); !errors.Is(err, externalwire.ErrOversize) {
			t.Fatalf("oversize err = %v, want ErrOversize", err)
		}
		// Unreachable socket returns dial error.
		if _, err := sender.SendSnapshot(context.Background(), "/tmp/dm-does-not-exist-999999.sock", []byte(`{}`)); err == nil {
			t.Fatal("expected dial error on missing socket")
		}
		// Unexpected PingOK ACK fails SendSnapshot.
		sockDir, _ := os.MkdirTemp("/tmp", "dm-")
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "badack.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for i := 0; i < 2; i++ {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.ReadAll(conn)
				if i == 0 {
					_, _ = conn.Write([]byte("{\"ok\":true}\n"))
				} else {
					_, _ = conn.Write([]byte("not-json\n"))
				}
				_ = conn.Close()
			}
		}()
		ctxDL, cancelDL := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancelDL()
		if _, err := sender.SendSnapshot(ctxDL, sockPath, []byte(`{"kind":"snapshot","notices":[],"schema":"bellhop.external.v1","source":"doorman"}`)); err == nil {
			t.Fatal("expected error for unexpected PingOK ack on snapshot")
		}
		if _, err := (&SocketSender{}).SendSnapshot(context.Background(), sockPath, []byte(`{"kind":"snapshot","notices":[],"schema":"bellhop.external.v1","source":"doorman"}`)); err == nil {
			t.Fatal("expected error for malformed ack line")
		}

		// PushCurrentSnapshot error paths (offline, rejected, nil sender default, invalid config).
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		if pushed, err := PushCurrentSnapshot(context.Background(), home, store, &fakeSender{offline: true}, 1700000000); err == nil || pushed {
			t.Fatalf("PushCurrentSnapshot offline = (%v, %v), want (false, err)", pushed, err)
		}
		if pushed, err := PushCurrentSnapshot(context.Background(), home, store, &fakeSender{reject: externalwire.ErrDisabled}, 1700000000); err == nil || pushed {
			t.Fatalf("PushCurrentSnapshot rejected = (%v, %v), want (false, err)", pushed, err)
		}
		if pushed, err := PushCurrentSnapshot(context.Background(), home, store, nil, 1700000000); err == nil || pushed {
			t.Fatalf("PushCurrentSnapshot default missing socket = (%v, %v), want (false, err)", pushed, err)
		}
		writeCustomUserConfig(t, home, `{"schema":"doorman.config.v1","bad_key":1}`)
		if pushed, err := PushCurrentSnapshot(context.Background(), home, store, &fakeSender{}, 1700000000); err == nil || pushed {
			t.Fatalf("PushCurrentSnapshot bad config = (%v, %v), want (false, err)", pushed, err)
		}
	})
}

func TestSweepNonGreenRetentionAndSettlingReset(t *testing.T) {
	t.Run("transient_error_does_not_orphan_non_green_notice", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 501, 1, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}

		mode := "ci_failed"
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				if mode == "transient" {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Err: &github.IncompleteError{Permanent: false, Reason: "gh_timeout"}},
					}, nil
				}
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
						s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
					})},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Tick 1: ci_failed emitted and ACKed.
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		f1 := sender.LastFrame(t, clk.Now().Unix())
		if len(f1.Notices) != 1 || f1.Notices[0].ID != wid || f1.Notices[0].Kind != externalwire.KindCIFailed || f1.Notices[0].Reconcile {
			t.Fatalf("tick 1 unexpected notices: %+v", f1.Notices)
		}
		origEventID := f1.Notices[0].EventID

		// Tick 2: single transient error retains non-green ci_failed card.
		mode = "transient"
		clk.Advance(60 * time.Second)
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		f2 := sender.LastFrame(t, clk.Now().Unix())
		if len(f2.Notices) != 1 || f2.Notices[0].EventID != origEventID || !f2.Notices[0].Reconcile {
			t.Fatalf("tick 2 transient error dropped non-green notice: %+v", f2.Notices)
		}

		// Tick 3: recovery still ci_failed preserves card without orphaning or re-alerting.
		mode = "ci_failed"
		clk.Advance(60 * time.Second)
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 3: %v", err)
		}
		f3 := sender.LastFrame(t, clk.Now().Unix())
		if len(f3.Notices) != 1 || f3.Notices[0].EventID != origEventID || !f3.Notices[0].Reconcile {
			t.Fatalf("tick 3 recovery orphaned non-green notice: %+v", f3.Notices)
		}
	})

	t.Run("settling_clears_last_outcome_so_recurring_ci_failed_reemits", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 502, 2, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}

		failing := true
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
						if failing {
							s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE"
						}
					})},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// Tick 1: ci_failed emitted.
		_, _ = eng.RunOnce(context.Background())
		f1 := sender.LastFrame(t, clk.Now().Unix())
		if len(f1.Notices) != 1 || f1.Notices[0].Kind != externalwire.KindCIFailed {
			t.Fatalf("tick 1 expected ci_failed, got %+v", f1.Notices)
		}
		firstEventID := f1.Notices[0].EventID

		// Tick 2: first green observation enters Stage-B settling -> withdraws ci_failed card.
		failing = false
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if f2 := sender.LastFrame(t, clk.Now().Unix()); len(f2.Notices) != 0 {
			t.Fatalf("tick 2 expected empty settling snapshot, got %+v", f2.Notices)
		}

		// Tick 3: check fails again before green settles -> must re-emit ci_failed with fresh event_id!
		failing = true
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		f3 := sender.LastFrame(t, clk.Now().Unix())
		if len(f3.Notices) != 1 || f3.Notices[0].ID != wid || f3.Notices[0].Kind != externalwire.KindCIFailed || f3.Notices[0].EventID == firstEventID || f3.Notices[0].Reconcile {
			t.Fatalf("tick 3 expected fresh ci_failed notice after settling interruption, got %+v", f3.Notices)
		}
	})

	t.Run("settling_resets_transient_key_so_subsequent_outage_alerts_again", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		wid, _ := seedWatch(t, store, 503, 3, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}

		outage := true
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				if outage {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Err: &github.IncompleteError{Permanent: false, Reason: "http_503"}},
					}, nil
				}
				return map[string]github.BatchFetchResult{
					reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)},
				}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

		// First 3-tick transient outage emits incomplete_snapshot.
		for i := 0; i < 3; i++ {
			clk.Advance(60 * time.Second)
			_, _ = eng.RunOnce(context.Background())
		}
		fFirst := sender.LastFrame(t, clk.Now().Unix())
		if len(fFirst.Notices) != 1 || fFirst.Notices[0].Kind != externalwire.KindIncompleteSnapshot {
			t.Fatalf("first outage expected incomplete_snapshot, got %+v", fFirst.Notices)
		}
		firstErrID := fFirst.Notices[0].EventID

		// Single green-settling poll clears the outage notice and resets LastSettledOutcomeKey.
		outage = false
		clk.Advance(60 * time.Second)
		_, _ = eng.RunOnce(context.Background())
		if fMid := sender.LastFrame(t, clk.Now().Unix()); len(fMid.Notices) != 0 {
			t.Fatalf("expected settling poll to withdraw outage notice, got %+v", fMid.Notices)
		}

		// Second 3-tick transient outage must emit a fresh incomplete_snapshot notice.
		outage = true
		for i := 0; i < 3; i++ {
			clk.Advance(60 * time.Second)
			_, _ = eng.RunOnce(context.Background())
		}
		fSecond := sender.LastFrame(t, clk.Now().Unix())
		if len(fSecond.Notices) != 1 || fSecond.Notices[0].ID != wid || fSecond.Notices[0].Kind != externalwire.KindIncompleteSnapshot || fSecond.Notices[0].EventID == firstErrID || fSecond.Notices[0].Reconcile {
			t.Fatalf("second outage expected fresh incomplete_snapshot notice, got %+v", fSecond.Notices)
		}
	})
}

func TestSweepTerminalDetailTextClean(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)
	sender := &fakeSender{}

	cases := []struct {
		name         string
		pr           int
		mut          func(*eval.PRSnapshot)
		wantContains string
	}{
		{
			name: "merged_terminal_detail",
			pr:   11,
			mut: func(s *eval.PRSnapshot) {
				s.State = "MERGED"
				s.MergeCommitOID = swMergeOID
			},
			wantContains: "merged into main",
		},
		{
			name: "closed_terminal_detail",
			pr:   12,
			mut: func(s *eval.PRSnapshot) {
				s.State = "CLOSED"
			},
			wantContains: "closed without merge",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = store.Update(func(reg *registry.Registry) error {
				reg.Watches = map[string]*registry.WatchRecord{}
				reg.RecentTerminals = []*registry.RecentTerminalRecord{}
				return nil
			})
			seedWatch(t, store, 600, tc.pr, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
			fetcher := &fakeBatchFetcher{
				batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
					return map[string]github.BatchFetchResult{
						reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, tc.mut)},
					}, nil
				},
			}
			eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
			if _, err := eng.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			f := sender.LastFrame(t, clk.Now().Unix())
			if len(f.Notices) != 1 {
				t.Fatalf("expected 1 terminal notice, got %+v", f.Notices)
			}
			detail := f.Notices[0].Detail
			if strings.Contains(detail, "checks green") {
				t.Fatalf("terminal detail must not claim check counts: %q", detail)
			}
			if !strings.Contains(detail, tc.wantContains) {
				t.Fatalf("terminal detail = %q, want substring %q", detail, tc.wantContains)
			}
		})
	}

	// Direct BuildNoticeDetail with empty reason on terminal StageAResult also suppresses check counts.
	mergedStageA := eval.StageAResult{
		SemanticState: eval.SemanticMerged,
		Checks:        eval.CheckSummary{Complete: true},
	}
	if d := BuildNoticeDetail("acme/widget", mergedStageA, ""); strings.Contains(d, "checks green") {
		t.Fatalf("BuildNoticeDetail on SemanticMerged emitted misleading check counts: %q", d)
	}
}

func TestSweepExpiredSettledPositiveDoesNotRefire(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)
	wid, _ := seedWatch(t, store, 701, 21, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
	sender := &fakeSender{}

	extraCheck := false
	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			return map[string]github.BatchFetchResult{
				reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, func(s *eval.PRSnapshot) {
					if extraCheck {
						s.HeadCommit.CheckRuns = append(s.HeadCommit.CheckRuns, eval.CheckRun{
							ID:           "CR_2",
							Name:         "CI / lint",
							Status:       "COMPLETED",
							Conclusion:   "SUCCESS",
							CheckSuiteID: "CS_1",
						})
					}
				})},
			}, nil
		},
	}
	eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

	// Settle and ACK initial ready_to_merge (TTL = 6h).
	_, _ = eng.RunOnce(context.Background())
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background())
	fSettled := sender.LastFrame(t, clk.Now().Unix())
	if len(fSettled.Notices) != 1 || fSettled.Notices[0].Kind != externalwire.KindReadyToMerge {
		t.Fatalf("expected initial settled ready_to_merge, got %+v", fSettled.Notices)
	}
	reg0, _ := store.Load()
	seqAfterFirst := reg0.Watches[wid].StateEdgeSeq

	// Advance past 6h TTL in small steps so continuity stays unbroken: must stay expired (no re-alert!).
	for i := 0; i < 6*60+2; i++ {
		clk.Advance(60 * time.Second)
		if i == 6*60-1 || i == 6*60 || i == 6*60+1 {
			if _, err := eng.RunOnce(context.Background()); err != nil {
				t.Fatalf("post-expiry tick %d: %v", i, err)
			}
		} else if i%4 == 0 {
			// Keep LastWallUnix within max continuity gap (300s) while advancing to 6h.
			_ = store.Update(func(reg *registry.Registry) error {
				reg.Watches[wid].StageBState.LastWallUnix = clk.Now().Unix()
				reg.Watches[wid].LastVerifiedAtUnix = clk.Now().Unix()
				return nil
			})
		}
	}
	if fExp := sender.LastFrame(t, clk.Now().Unix()); len(fExp.Notices) != 0 {
		t.Fatalf("expired settled positive re-fired on unchanged evidence: %+v", fExp.Notices)
	}
	regExp, _ := store.Load()
	if regExp.Watches[wid].StateEdgeSeq != seqAfterFirst || regExp.Watches[wid].ActiveNotice != nil {
		t.Fatalf("expired settled positive mutated seq/notice: seq=%d (want %d) notice=%+v",
			regExp.Watches[wid].StateEdgeSeq, seqAfterFirst, regExp.Watches[wid].ActiveNotice)
	}

	// Post-expiry continuity gap (> 300s) followed by re-settlement on unchanged evidence must ALSO stay expired!
	clk.Advance(360 * time.Second)
	_, _ = eng.RunOnce(context.Background()) // settling
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background()) // re-settled
	if fGap := sender.LastFrame(t, clk.Now().Unix()); len(fGap.Notices) != 0 {
		t.Fatalf("expired settled positive re-fired after continuity gap: %+v", fGap.Notices)
	}
	regGap, _ := store.Load()
	if regGap.Watches[wid].StateEdgeSeq != seqAfterFirst {
		t.Fatalf("StateEdgeSeq bumped after continuity gap on unchanged evidence: %d -> %d", seqAfterFirst, regGap.Watches[wid].StateEdgeSeq)
	}

	// Changing semantic evidence (SnapshotFingerprint) DOES settle and emit a fresh notice!
	extraCheck = true
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background()) // obs 1 settling
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background()) // obs 2 settled
	fNew := sender.LastFrame(t, clk.Now().Unix())
	if len(fNew.Notices) != 1 || fNew.Notices[0].Kind != externalwire.KindReadyToMerge || fNew.Notices[0].Reconcile {
		t.Fatalf("expected fresh ready_to_merge notice after evidence change, got %+v", fNew.Notices)
	}
}

func TestSocketSenderTrailingBytesOversizeAndCancel(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "dm-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	frame := []byte(`{"kind":"snapshot","notices":[],"schema":"bellhop.external.v1","source":"doorman"}`)

	t.Run("rejects_trailing_bytes_after_newline", func(t *testing.T) {
		sockPath := filepath.Join(sockDir, "trailing.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadAll(conn)
			_, _ = conn.Write([]byte("{\"ok\":true,\"accepted\":0}\nTRAILING"))
			_ = conn.Close()
		}()
		_, sendErr := NewSocketSender().SendSnapshot(context.Background(), sockPath, frame)
		if !errors.Is(sendErr, externalwire.ErrMalformedJSON) {
			t.Fatalf("trailing ACK err = %v, want ErrMalformedJSON", sendErr)
		}
	})

	t.Run("rejects_oversize_ack_without_newline", func(t *testing.T) {
		sockPath := filepath.Join(sockDir, "oversize.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadAll(conn)
			_, _ = conn.Write([]byte(strings.Repeat("x", externalwire.MaxAckBytes+10)))
			_ = conn.Close()
		}()
		_, sendErr := NewSocketSender().SendSnapshot(context.Background(), sockPath, frame)
		if !errors.Is(sendErr, externalwire.ErrOversize) {
			t.Fatalf("oversize ACK err = %v, want ErrOversize", sendErr)
		}
	})

	t.Run("ctx_cancel_unblocks_blocked_read", func(t *testing.T) {
		sockPath := filepath.Join(sockDir, "cancel.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		accepted := make(chan struct{})
		releaseSrv := make(chan struct{})
		t.Cleanup(func() { close(releaseSrv) })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			close(accepted)
			<-releaseSrv
			_ = conn.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-accepted
			cancel()
		}()
		sender := &SocketSender{Timeout: 10 * time.Second}
		_, sendErr := sender.SendSnapshot(ctx, sockPath, frame)
		if !errors.Is(sendErr, context.Canceled) {
			t.Fatalf("canceled SendSnapshot err = %v, want context.Canceled", sendErr)
		}
	})

	t.Run("oversize_frame_default_timeout_ctx_deadline_and_unexpected_ack", func(t *testing.T) {
		sockPath := filepath.Join(sockDir, "misc.sock")
		if _, err := (&SocketSender{}).SendSnapshot(context.Background(), sockPath, make([]byte, externalwire.MaxFrameBytes+1)); !errors.Is(err, externalwire.ErrOversize) {
			t.Fatalf("oversize frame err = %v, want ErrOversize", err)
		}

		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		// 1) Unexpected ACK kind (AckPingOK instead of AckSnapshotOK) with zero Timeout (uses DefaultSocketTimeout).
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadAll(conn)
			_, _ = conn.Write([]byte("{\"ok\":true}\n"))
			_ = conn.Close()
		}()
		ctxShort, cancelShort := context.WithTimeout(context.Background(), time.Second)
		defer cancelShort()
		if _, err := (&SocketSender{Timeout: 0}).SendSnapshot(ctxShort, sockPath, frame); err == nil || !strings.Contains(err.Error(), "unexpected ack kind") {
			t.Fatalf("unexpected ack kind err = %v", err)
		}

		// 2) SocketSender.Timeout expires on stalled peer without ctx cancellation.
		releaseStall := make(chan struct{})
		t.Cleanup(func() { close(releaseStall) })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			<-releaseStall
			_ = conn.Close()
		}()
		if _, err := (&SocketSender{Timeout: 25 * time.Millisecond}).SendSnapshot(context.Background(), sockPath, frame); err == nil || !strings.Contains(err.Error(), "read bellhop ack") {
			t.Fatalf("stalled peer timeout err = %v, want read bellhop ack error", err)
		}
	})
}

func TestSweepMissingBatchResultPerWatchErrorAndSettlingFreshness(t *testing.T) {
	home := t.TempDir()
	store, _ := registry.NewStore(home)
	clk := newFakeClock(1700000000)
	wid, _ := seedWatch(t, store, 702, 22, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
	sender := &fakeSender{}

	mode := "green"
	fetcher := &fakeBatchFetcher{
		batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
			switch mode {
			case "missing":
				return map[string]github.BatchFetchResult{}, nil
			case "item_err":
				return map[string]github.BatchFetchResult{reqs[0].Key: {Err: &github.IncompleteError{Permanent: false, Reason: "gh_timeout"}}}, nil
			default:
				return map[string]github.BatchFetchResult{reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)}}, nil
			}
		},
	}
	eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})

	// Tick 1: green settling refreshes LastVerifiedAtUnix so recovering watch isn't overdue.
	res1, err := eng.RunOnce(context.Background())
	if err != nil || res1.Heartbeat.Status != "ok" {
		t.Fatalf("tick 1 settling: res=%+v err=%v", res1, err)
	}
	reg1, _ := store.Load()
	if reg1.Watches[wid].LastVerifiedAtUnix != clk.Now().Unix() {
		t.Fatalf("settling did not update LastVerifiedAtUnix: got %d, want %d", reg1.Watches[wid].LastVerifiedAtUnix, clk.Now().Unix())
	}

	// Tick 2: settle green.
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background())
	if len(sender.LastFrame(t, clk.Now().Unix()).Notices) != 1 {
		t.Fatal("expected settled green notice on tick 2")
	}

	// Tick 3: missing batch result map key must withdraw green & mark heartbeat degraded.
	mode = "missing"
	clk.Advance(60 * time.Second)
	resMiss, err := eng.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("missing result tick: %v", err)
	}
	if resMiss.Heartbeat.Status != "degraded" {
		t.Fatalf("missing batch result heartbeat status = %q, want degraded", resMiss.Heartbeat.Status)
	}
	if len(sender.LastFrame(t, clk.Now().Unix()).Notices) != 0 {
		t.Fatal("missing batch result failed open instead of withdrawing green notice")
	}

	// Tick 4: per-watch item.Err must also mark heartbeat degraded.
	mode = "item_err"
	clk.Advance(60 * time.Second)
	resErr, err := eng.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("item_err tick: %v", err)
	}
	if resErr.Heartbeat.Status != "degraded" {
		t.Fatalf("per-watch item.Err heartbeat status = %q, want degraded", resErr.Heartbeat.Status)
	}

	// Verify updateWatchCommentHighWater deletes stale entry when config drops comment_score.
	_ = store.Update(func(reg *registry.Registry) error {
		reg.CommentHighWater[wid] = map[string]eval.CommentHighWater{
			"old-bot": {ExpectedHead: swHeadOID, MaxSeenFullDatabaseID: 123},
		}
		return nil
	})
	mode = "green"
	clk.Advance(60 * time.Second)
	_, _ = eng.RunOnce(context.Background())
	regClean, _ := store.Load()
	if _, still := regClean.CommentHighWater[wid]; still {
		t.Fatalf("expected CommentHighWater cleared when no comment_score reviewer active, got %+v", regClean.CommentHighWater[wid])
	}
}

func TestSweepMalformedRepoIsolationAndSendCancel(t *testing.T) {
	t.Run("malformed_repo_slug_isolated_from_sibling_watch", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		widBad, _ := seedWatch(t, store, 710, 1, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		widGood, _ := seedWatch(t, store, 711, 2, swHeadOID, eval.PhaseMerge, clk.Now().Unix())
		sender := &fakeSender{}

		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				out := make(map[string]github.BatchFetchResult, len(reqs))
				for _, r := range reqs {
					if r.Key == widBad {
						// Return a result with an invalid repo slug to also exercise the defense-in-depth guard.
						res := greenFetchResult(t, r.Request, func(s *eval.PRSnapshot) {
							s.Repo = "../evil"
						})
						out[r.Key] = github.BatchFetchResult{Result: res}
					} else {
						out[r.Key] = github.BatchFetchResult{Result: greenFetchResult(t, r.Request, nil)}
					}
				}
				return out, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 1 failed: %v", err)
		}
		clk.Advance(60 * time.Second)
		if _, err := eng.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 2 failed: %v", err)
		}
		reg, _ := store.Load()
		if reg.Watches[widBad].CanonicalRepo != "acme/widget" {
			t.Fatalf("invalid Snapshot.Repo overwrote CanonicalRepo: got %q", reg.Watches[widBad].CanonicalRepo)
		}
		f := sender.LastFrame(t, clk.Now().Unix())
		foundGood := false
		for _, n := range f.Notices {
			if n.ID == widGood && n.Kind == externalwire.KindReadyToMerge {
				foundGood = true
			}
		}
		if !foundGood {
			t.Fatalf("healthy sibling watch did not settle and project: %+v", f.Notices)
		}
	})

	t.Run("ctx_cancel_during_send_snapshot_skips_degraded_heartbeat", func(t *testing.T) {
		home := t.TempDir()
		store, _ := registry.NewStore(home)
		clk := newFakeClock(1700000000)
		seedWatch(t, store, 712, 3, swHeadOID, eval.PhaseMerge, clk.Now().Unix())

		ctx, cancel := context.WithCancel(context.Background())
		sender := &fakeSender{
			sendFn: func(_ context.Context, _ string, _ []byte) (externalwire.Ack, error) {
				cancel()
				return externalwire.Ack{}, context.Canceled
			},
		}
		fetcher := &fakeBatchFetcher{
			batchFn: func(_ context.Context, reqs []github.BatchFetchRequest) (map[string]github.BatchFetchResult, error) {
				return map[string]github.BatchFetchResult{reqs[0].Key: {Result: greenFetchResult(t, reqs[0].Request, nil)}}, nil
			},
		}
		eng := NewEngine(EngineOptions{HomeDir: home, Store: store, Fetcher: fetcher, Sender: sender, Clock: clk})
		if err := eng.Run(ctx, RunOptions{Once: true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Engine.Run canceled during SendSnapshot err = %v, want context.Canceled", err)
		}
		if hb, exists, err := store.ReadHeartbeat(); err != nil || exists {
			t.Fatalf("expected no heartbeat.json on ctx cancel during SendSnapshot, got (%+v, %v, %v)", hb, exists, err)
		}

		// Cancel observed right after SendSnapshot succeeds also surfaces ctx.Err() from Engine.Run.
		ctx2, cancel2 := context.WithCancel(context.Background())
		sender.sendFn = func(_ context.Context, _ string, _ []byte) (externalwire.Ack, error) {
			cancel2()
			return externalwire.SnapshotOKAck(0), nil
		}
		if err := eng.Run(ctx2, RunOptions{Once: true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Engine.Run canceled after SendSnapshot ACK err = %v, want context.Canceled", err)
		}
	})
}
