package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

type fakeExternalSender struct {
	mu      sync.Mutex
	frames  []externalwire.Frame
	offline bool
}

func (s *fakeExternalSender) SendSnapshot(_ context.Context, _ string, encodedFrame []byte) (externalwire.Ack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		return externalwire.Ack{}, os.ErrNotExist
	}
	frame, err := externalwire.DecodeFrame(encodedFrame, 1700000000)
	if err != nil {
		frame, err = externalwire.DecodeFrame(encodedFrame, time.Now().UTC().Unix())
	}
	if err != nil {
		return externalwire.RejectedAck(externalwire.ErrMalformedJSON), err
	}
	s.frames = append(s.frames, frame)
	return externalwire.SnapshotOKAck(len(frame.Notices)), nil
}

func (s *fakeExternalSender) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

func (s *fakeExternalSender) Last() externalwire.Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frames[len(s.frames)-1]
}

func TestTrackAddValidationCapacityAndLifecycle(t *testing.T) {
	home := t.TempDir()
	clk := newFakeClock(1700000000)
	sender := &fakeExternalSender{}

	repoIDs := map[string]uint64{
		"acme/alpha": 5000001,
		"acme/beta":  5000002,
	}
	fetcher := &fakeFetcher{
		resolveRepoFn: func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
			slug := owner + "/" + repo
			id, ok := repoIDs[slug]
			if !ok {
				id = 5000099
			}
			return github.RepoIdentity{RepoID: id, NameWithOwner: slug}, nil
		},
	}
	deps := makeTestDeps(t, home, clk, fetcher)
	deps.ExternalSender = sender

	// Reject --config flag on persistent track commands (canonical single config only).
	var out, errBuf bytes.Buffer
	if code := Run([]string{"track", "add", "--config", "/tmp/c.json", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("track add --config exit = %d, want %d", code, ExitPolicyError)
	}

	// Reject invalid worktree, workstream, base, head, host, phase, missing/unknown subcommands.
	invalidCalls := [][]string{
		{"track"},
		{"track", "bogus"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--worktree", "relative/path"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--worktree", "/tmp/bad\u2028wt"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--worktree", "/" + strings.Repeat("x", 1024)},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--workstream", "bad/stream"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", "badsha"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--base", "unauthorized-branch"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--host", "enterprise.example"},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--phase", ""},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "--phase", "bogus"},
		{"track", "add", "--repo", "acme/alpha", "--workdir", "/tmp", "--pr", "1", "--head", cliHeadOID},
		{"track", "add", "--repo", "acme/alpha", "--pr", "1", "--head", cliHeadOID, "extra-pos"},
	}
	for i, args := range invalidCalls {
		out.Reset()
		errBuf.Reset()
		if code := Run(args, &out, &errBuf, deps); code != ExitPolicyError {
			t.Errorf("invalid case %d (%v): exit = %d, want %d (stderr=%s)", i, args, code, ExitPolicyError, errBuf.String())
		}
	}

	// Pre-populate a colliding RecentTerminal and CommentHighWater to verify supersession & pruning.
	store, err := registry.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	wid1 := registry.WireID(5000001, 42)
	_ = store.Update(func(reg *registry.Registry) error {
		reg.UpsertRecentTerminal(&registry.RecentTerminalRecord{
			WireID:         wid1,
			EventID:        "dm:oldterm",
			Kind:           externalwire.KindClosed,
			Urgency:        externalwire.UrgencyDone,
			Title:          "PR #42 · closed",
			ExpiresAtUnix:  1700003600,
			RecordedAtUnix: 1699999900,
		})
		return nil
	})

	// Add PR #42 cleanly.
	out.Reset()
	errBuf.Reset()
	code := Run([]string{
		"track", "add",
		"--repo", "acme/alpha",
		"--pr", "42",
		"--head", cliHeadOID,
		"--base", "main",
		"--worktree", "/tmp/wt/alpha",
		"--workstream", "ws-alpha-1",
	}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("track add exit = %d, stderr = %s", code, errBuf.String())
	}
	var rec1 TrackAddReceipt
	if err := json.Unmarshal(out.Bytes(), &rec1); err != nil {
		t.Fatalf("decode TrackAddReceipt: %v", err)
	}
	if rec1.RepoID != 5000001 || rec1.WireID != wid1 || rec1.Phase != eval.PhaseMerge || rec1.WatchUID == "" {
		t.Fatalf("unexpected TrackAddReceipt: %+v", rec1)
	}

	// Verify colliding recent terminal was immediately deleted.
	reg, _ := store.Load()
	if len(reg.RecentTerminals) != 0 {
		t.Fatalf("expected colliding recent terminal deleted on track add, got %+v", reg.RecentTerminals)
	}

	// Seed comment high-water and re-add with a new head: must mint new watch_uid and prune high-water.
	_ = store.Update(func(reg *registry.Registry) error {
		reg.CommentHighWater[wid1] = map[string]eval.CommentHighWater{
			"bot": {ExpectedHead: cliHeadOID, MaxSeenFullDatabaseID: 9001},
		}
		return nil
	})
	out.Reset()
	code = Run([]string{
		"track", "add",
		"--repo", "acme/alpha",
		"--pr", "42",
		"--head", cliOtherOID,
		"--phase", "review",
	}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("track add updated head exit = %d, stderr = %s", code, errBuf.String())
	}
	var rec2 TrackAddReceipt
	_ = json.Unmarshal(out.Bytes(), &rec2)
	if rec2.WatchUID == rec1.WatchUID || rec2.Phase != eval.PhaseReview {
		t.Fatalf("expected fresh WatchUID on head/phase update, got %+v vs %+v", rec2, rec1)
	}
	reg, _ = store.Load()
	if len(reg.CommentHighWater[wid1]) != 0 {
		t.Fatalf("expected CommentHighWater pruned on head change, got %+v", reg.CommentHighWater[wid1])
	}

	// Re-add identical (wire_id, head, base, phase) with updated worktree: preserves WatchUID.
	out.Reset()
	errBuf.Reset()
	code = Run([]string{
		"track", "add",
		"--repo", "acme/alpha",
		"--pr", "42",
		"--head", cliOtherOID,
		"--phase", "review",
		"--worktree", "/tmp/wt/alpha-2",
		"--workstream", "ws-alpha-2",
	}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("track add metadata update exit = %d, stderr = %s", code, errBuf.String())
	}
	var rec3 TrackAddReceipt
	_ = json.Unmarshal(out.Bytes(), &rec3)
	if rec3.WatchUID != rec2.WatchUID || rec3.Worktree != "/tmp/wt/alpha-2" {
		t.Fatalf("expected WatchUID preserved on metadata-only update, got %+v vs %+v", rec3, rec2)
	}

	// Fill remaining 9 watch slots (total 10: alpha#42 + beta#1..#9), then verify 11th fails closed.
	for pr := 1; pr <= 9; pr++ {
		out.Reset()
		errBuf.Reset()
		if c := Run([]string{"track", "add", "--repo", "acme/beta", "--pr", strconv.Itoa(pr), "--head", cliHeadOID}, &out, &errBuf, deps); c != ExitOK {
			t.Fatalf("add watch beta#%d failed: code=%d stderr=%s", pr, c, errBuf.String())
		}
	}
	// 11th distinct watch MUST fail closed exit 20 with watch_capacity_full!
	out.Reset()
	errBuf.Reset()
	if c := Run([]string{"track", "add", "--repo", "acme/beta", "--pr", "10", "--head", cliHeadOID}, &out, &errBuf, deps); c != ExitPolicyError || !strings.Contains(errBuf.String(), "watch_capacity_full") {
		t.Fatalf("11th watch: code=%d stderr=%q, want 20 with watch_capacity_full", c, errBuf.String())
	}
}

// Offline rename + namespace reuse test, idempotent --watch-uid removal after PR reopen,
// and non-blocking sweep.lock guard before optional offline snapshot push.
func TestTrackRemoveIdentitySafetyIdempotencyAndSweepLock(t *testing.T) {
	home := t.TempDir()
	clk := newFakeClock(1700000000)
	sender := &fakeExternalSender{}

	// Phase 1: org/old initially points to repo_id=100.
	currentOldRepoID := uint64(100)
	var resolveCalls int
	fetcher := &fakeFetcher{
		resolveRepoFn: func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
			resolveCalls++
			if owner == "org" && repo == "old" {
				return github.RepoIdentity{RepoID: currentOldRepoID, NameWithOwner: "org/old"}, nil
			}
			return github.RepoIdentity{RepoID: 100, NameWithOwner: "org/new"}, nil
		},
	}
	deps := makeTestDeps(t, home, clk, fetcher)
	deps.ExternalSender = sender

	// Register org/old PR #42 (repo_id=100).
	var out, errBuf bytes.Buffer
	if code := Run([]string{"track", "add", "--repo", "org/old", "--pr", "42", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("track add: code=%d stderr=%s", code, errBuf.String())
	}
	var added TrackAddReceipt
	_ = json.Unmarshal(out.Bytes(), &added)

	// Simulate repo rename org/old -> org/new and namespace reuse: org/old now resolves to repo_id=200!
	currentOldRepoID = 200
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"track", "remove", "--repo", "org/old", "--pr", "42"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("track remove reused name: code=%d stderr=%s", code, errBuf.String())
	}
	var remReused TrackRemoveReceipt
	_ = json.Unmarshal(out.Bytes(), &remReused)
	if remReused.Removed {
		t.Fatal("reused namespace org/old (repo_id=200) must NOT delete original watch repo_id=100")
	}

	// Simulate PR reopen replacing watch_uid: removing old watch_uid is offline & idempotent exit 0!
	out.Reset()
	if code := Run([]string{"track", "add", "--repo", "org/new", "--pr", "42", "--head", cliOtherOID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("re-add org/new: code=%d stderr=%s", code, errBuf.String())
	}
	var reopened TrackAddReceipt
	_ = json.Unmarshal(out.Bytes(), &reopened)

	callsBeforeOffline := resolveCalls
	out.Reset()
	if code := Run([]string{"track", "remove", "--watch-uid", added.WatchUID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("idempotent old --watch-uid remove: code=%d stderr=%s", code, errBuf.String())
	}
	if resolveCalls != callsBeforeOffline {
		t.Fatal("--watch-uid remove must be completely offline")
	}
	var remOldUID TrackRemoveReceipt
	_ = json.Unmarshal(out.Bytes(), &remOldUID)
	if remOldUID.Removed {
		t.Fatal("old watch_uid must not remove reopened watch with new watch_uid")
	}

	// While sweep.lock is held by an active daemon, track remove must skip snapshot push.
	store, _ := registry.NewStore(home)
	sweepLock, err := store.TryAcquireSweepLock()
	if err != nil {
		t.Fatalf("TryAcquireSweepLock: %v", err)
	}

	out.Reset()
	if code := Run([]string{"track", "remove", "--watch-uid", reopened.WatchUID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("remove while sweep locked: code=%d stderr=%s", code, errBuf.String())
	}
	var remWhileLocked TrackRemoveReceipt
	_ = json.Unmarshal(out.Bytes(), &remWhileLocked)
	if !remWhileLocked.Removed || remWhileLocked.SnapshotPushed || sender.Count() != 0 {
		t.Fatalf("expected removed=true, snapshot_pushed=false while sweep.lock held; got %+v senderCount=%d", remWhileLocked, sender.Count())
	}
	_ = sweepLock.Release()

	// With sweep stopped (sweep.lock free), offline --repo-id remove acquires sweep.lock and pushes snapshot.
	out.Reset()
	if code := Run([]string{"track", "add", "--repo", "org/new", "--pr", "99", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("add PR #99: code=%d stderr=%s", code, errBuf.String())
	}
	callsBeforeRepoID := resolveCalls
	out.Reset()
	if code := Run([]string{"track", "remove", "--repo-id", "100", "--pr", "99"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("offline --repo-id remove: code=%d stderr=%s", code, errBuf.String())
	}
	if resolveCalls != callsBeforeRepoID {
		t.Fatal("--repo-id remove must be completely offline")
	}
	var remOffline TrackRemoveReceipt
	_ = json.Unmarshal(out.Bytes(), &remOffline)
	if !remOffline.Removed || !remOffline.SnapshotPushed || sender.Count() != 1 || len(sender.Last().Notices) != 0 {
		t.Fatalf("expected offline snapshot push with 0 notices, got %+v senderCount=%d", remOffline, sender.Count())
	}

	// Negative flag validation on track remove.
	for _, bad := range [][]string{
		{"track", "remove"},
		{"track", "remove", "--watch-uid", reopened.WatchUID, "--pr", "99"},
		{"track", "remove", "--watch-uid", "not-a-uuid"},
		{"track", "remove", "--repo", "org/new", "--repo-id", "100", "--pr", "99"},
		{"track", "remove", "--repo", "org/new"},
		{"track", "remove", "--config", "/tmp/x.json", "--repo-id", "100", "--pr", "99"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := Run(bad, &out, &errBuf, deps); code != ExitPolicyError {
			t.Errorf("track remove bad %v: code=%d, want 20", bad, code)
		}
	}
}

func TestTrackListAndSweepRunAndStatus(t *testing.T) {
	home := t.TempDir()
	clk := newFakeClock(1700000000)
	sender := &fakeExternalSender{}

	// Disable grace/settle so 1st tick settles cleanly.
	cfgDir := filepath.Join(home, ".config", "doorman")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"schema":"doorman.config.v1","grace_after_push_seconds":0,"settle_window_seconds":0}`), 0o600)

	fetcher := &fakeFetcher{
		resolveRepoFn: func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
			return github.RepoIdentity{RepoID: 888, NameWithOwner: owner + "/" + repo}, nil
		},
		fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
			return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
				s.RepoID = 888
			}), nil
		},
	}
	deps := makeTestDeps(t, home, clk, fetcher)
	deps.ExternalSender = sender
	deps.GHStats = func() ghexec.Stats { return ghexec.Stats{ActivePIDs: []int{7777}} }

	var out, errBuf bytes.Buffer

	// Reject --config and invalid flags on sweep commands.
	for _, bad := range [][]string{
		{"sweep"},
		{"sweep", "bogus"},
		{"sweep", "run", "--config", "/tmp/c.json"},
		{"sweep", "run", "--interval", "0s"},
		{"sweep", "run", "--interval", "notadur"},
		{"sweep", "run", "extra"},
		{"sweep", "status", "extra"},
		{"track", "list", "--config", "/tmp/c.json"},
		{"track", "list", "extra"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := Run(bad, &out, &errBuf, deps); code != ExitPolicyError {
			t.Errorf("bad args %v: exit = %d, want 20", bad, code)
		}
	}

	// Add one watch and run `doorman sweep run --once`.
	if code := Run([]string{"track", "add", "--repo", "acme/app", "--pr", "15", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("track add: code=%d stderr=%s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once", "--interval", "30s"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep run --once: code=%d stderr=%s", code, errBuf.String())
	}
	if sender.Count() != 1 || len(sender.Last().Notices) != 1 || sender.Last().Notices[0].Kind != externalwire.KindReadyToMerge {
		t.Fatalf("expected 1 ready_to_merge snapshot from sweep run --once, got count=%d", sender.Count())
	}

	// Duplicate sweep run while sweep.lock is held MUST fail exit 20.
	store, _ := registry.NewStore(home)
	heldLock, err := store.TryAcquireSweepLock()
	if err != nil {
		t.Fatalf("TryAcquireSweepLock: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once"}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("duplicate sweep run exit = %d, want 20", code)
	}

	// `sweep status --json` while lock is held reports running=true, stuck_gh_pids=[7777].
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "status", "--json"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep status --json exit = %d, stderr = %s", code, errBuf.String())
	}
	var st SweepStatusReport
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("decode SweepStatusReport: %v", err)
	}
	if !st.Running || !st.HeartbeatPresent || st.ActiveWatches != 1 || len(st.StuckGHPIDs) != 1 || st.StuckGHPIDs[0] != 7777 {
		t.Fatalf("unexpected SweepStatusReport: %+v", st)
	}
	_ = heldLock.Release()

	// Human & JSON output paths for `sweep status` when stopped must report status="stopped"
	// even when heartbeat.json still exists from a prior healthy run.
	out.Reset()
	if code := Run([]string{"sweep", "status"}, &out, &errBuf, deps); code != ExitOK || !strings.Contains(out.String(), "running=false status=stopped") {
		t.Fatalf("sweep status human stopped: code=%d out=%q", code, out.String())
	}
	out.Reset()
	if code := Run([]string{"sweep", "status", "--json"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep status --json stopped: code=%d stderr=%s", code, errBuf.String())
	}
	var stStopped SweepStatusReport
	if err := json.Unmarshal(out.Bytes(), &stStopped); err != nil {
		t.Fatalf("decode stopped SweepStatusReport: %v", err)
	}
	if stStopped.Running || stStopped.Status != "stopped" || !stStopped.HeartbeatPresent || len(stStopped.StuckGHPIDs) != 1 {
		t.Fatalf("expected stopped status with preserved diagnostics, got %+v", stStopped)
	}

	// Step-0 persisted cooldown blocks online track add and track remove --repo without calling ResolveRepoIdentity.
	bStore, err := budget.NewStore(store.SupportDir(), config.DefaultHost)
	if err != nil {
		t.Fatalf("budget.NewStore: %v", err)
	}
	if _, err := bStore.RecordCooldown(clk.Now().Unix()+300, "http_429_secondary_rate_limit", clk.Now().Unix()); err != nil {
		t.Fatalf("RecordCooldown: %v", err)
	}
	resolvedDuringCooldown := false
	fetcher.resolveRepoFn = func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
		resolvedDuringCooldown = true
		return github.RepoIdentity{RepoID: 888, NameWithOwner: owner + "/" + repo}, nil
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"track", "add", "--repo", "acme/app", "--pr", "16", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("track add during cooldown exit = %d, want 20", code)
	}
	if code := Run([]string{"track", "remove", "--repo", "acme/app", "--pr", "15"}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("track remove --repo during cooldown exit = %d, want 20", code)
	}
	if resolvedDuringCooldown {
		t.Fatal("Step-0 cooldown must block online ResolveRepoIdentity in track add/remove")
	}

	// Clear cooldown and verify metadata-only re-add updates ActiveNotice.Worktree.
	clk.mu.Lock()
	clk.now = clk.now.Add(400 * time.Second)
	clk.mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"track", "add", "--repo", "acme/app", "--pr", "15", "--head", cliHeadOID, "--worktree", "/tmp/wt/updated"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("metadata-only re-add exit = %d, stderr = %s", code, errBuf.String())
	}
	regUpdated, _ := store.Load()
	w15 := regUpdated.Watches[registry.WireID(888, 15)]
	if w15 == nil || w15.ActiveNotice == nil || w15.ActiveNotice.Worktree != "/tmp/wt/updated" {
		t.Fatalf("expected ActiveNotice.Worktree updated on metadata re-add, got %+v", w15)
	}
	out.Reset()
	if code := Run([]string{"track", "list"}, &out, &errBuf, deps); code != ExitOK || !strings.Contains(out.String(), "Active watches (1/10)") || !strings.Contains(out.String(), "Heartbeat:") {
		t.Fatalf("track list human: code=%d out=%q", code, out.String())
	}
	out.Reset()
	if code := Run([]string{"track", "list", "--json"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("track list --json: code=%d stderr=%s", code, errBuf.String())
	}
	var listRep TrackListReport
	if err := json.Unmarshal(out.Bytes(), &listRep); err != nil {
		t.Fatalf("decode TrackListReport: %v", err)
	}
	if len(listRep.Watches) != 1 || listRep.Heartbeat == nil {
		t.Fatalf("unexpected TrackListReport: %+v", listRep)
	}

	// Verify SIGTERM cleanly exits 143 from `sweep run`.
	sigCh := make(chan os.Signal, 1)
	deps.SignalCh = sigCh
	clk.onSleep = func(_ time.Duration) {
		sigCh <- syscall.SIGTERM
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--interval", "10s"}, &out, &errBuf, deps); code != ExitSIGTERM {
		t.Fatalf("sweep run SIGTERM exit = %d, want %d", code, ExitSIGTERM)
	}
}
