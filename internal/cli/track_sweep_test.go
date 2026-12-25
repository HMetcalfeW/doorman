package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/HMetcalfeW/doorman/internal/launchd"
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

type fakeLaunchdRunner struct {
	mu    sync.Mutex
	calls [][]string
	runFn func(ctx context.Context, args ...string) (string, string, error)
}

func (r *fakeLaunchdRunner) Run(ctx context.Context, args ...string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	fn := r.runFn
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, args...)
	}
	return "", "", nil
}

func TestSweepInstallAndUninstallCLI(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	// Install refuses a binary directory that a loose umask leaves group-writable.
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatalf("chmod bin dir: %v", err)
	}
	fakeBin := filepath.Join(binDir, "doorman")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	nonExecBin := filepath.Join(binDir, "nonexec")
	if err := os.WriteFile(nonExecBin, []byte("x"), 0o644); err != nil {
		t.Fatalf("write nonexec: %v", err)
	}

	runner := &fakeLaunchdRunner{
		runFn: func(_ context.Context, args ...string) (string, string, error) {
			if len(args) > 0 && args[0] == "bootout" {
				return "", "Could not find service", errors.New("not loaded")
			}
			return "", "", nil
		},
	}

	deps := makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{})
	deps.LaunchdRunner = runner
	deps.ExecPath = func() (string, error) { return fakeBin, nil }
	deps.UID = func() int { return 501 }

	var out, errBuf bytes.Buffer

	// Reject bad flags, --config, positional args, and out-of-range intervals with exit 20 (never 2).
	for _, bad := range [][]string{
		{"sweep", "install", "--config", "/tmp/c.json"},
		{"sweep", "install", "--unknown"},
		{"sweep", "install", "extra"},
		{"sweep", "install", "--interval", "29s"},
		{"sweep", "install", "--interval", "3601s"},
		{"sweep", "install", "--interval", "bogus"},
		{"sweep", "install", "--bin", nonExecBin},
		{"sweep", "uninstall", "--config", "/tmp/c.json"},
		{"sweep", "uninstall", "--unknown"},
		{"sweep", "uninstall", "extra"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := Run(bad, &out, &errBuf, deps); code != ExitPolicyError {
			t.Errorf("bad args %v: exit = %d, want %d (stderr=%q)", bad, code, ExitPolicyError, errBuf.String())
		}
	}

	// Malformed or policy-invalid canonical config.json fails sweep install with exit 20 without calling launchctl.
	badCfgHome := t.TempDir()
	badCfgDir := filepath.Join(badCfgHome, ".config", "doorman")
	if err := os.MkdirAll(badCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badCfgDir, "config.json"), []byte(`{"schema":"doorman.config.v1","unknown_field":true}`), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	badCfgRunner := &fakeLaunchdRunner{}
	badCfgDeps := makeTestDeps(t, badCfgHome, newFakeClock(1700000000), &fakeFetcher{})
	badCfgDeps.LaunchdRunner = badCfgRunner
	badCfgDeps.ExecPath = func() (string, error) { return fakeBin, nil }
	badCfgDeps.UID = func() int { return 501 }
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install"}, &out, &errBuf, badCfgDeps); code != ExitPolicyError {
		t.Fatalf("invalid config.json sweep install exit = %d, want %d (stderr=%q)", code, ExitPolicyError, errBuf.String())
	}
	if len(badCfgRunner.calls) != 0 {
		t.Fatalf("invalid config.json sweep install must not invoke launchctl, got %+v", badCfgRunner.calls)
	}

	// JSON install with explicit --interval and a symlinked --bin.
	linkBin := filepath.Join(binDir, "doorman-link")
	if err := os.Symlink(fakeBin, linkBin); err != nil {
		t.Fatalf("symlink fake binary: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install", "--interval", "90s", "--bin", linkBin, "--json"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep install --json: exit=%d stderr=%s", code, errBuf.String())
	}
	var instRec SweepInstallReceipt
	if err := json.Unmarshal(out.Bytes(), &instRec); err != nil {
		t.Fatalf("decode SweepInstallReceipt: %v", err)
	}
	wantPaths, err := launchd.Paths(home)
	if err != nil {
		t.Fatalf("launchd.Paths: %v", err)
	}
	if instRec.Schema != "doorman.sweep.install.v1" ||
		instRec.Label != launchd.Label ||
		instRec.BinaryPath != linkBin ||
		instRec.PlistPath != wantPaths.PlistPath ||
		instRec.LogPath != wantPaths.LogPath ||
		instRec.IntervalSeconds != 90 ||
		!instRec.Installed {
		t.Fatalf("unexpected SweepInstallReceipt: %+v", instRec)
	}
	if len(runner.calls) != 2 ||
		!reflect.DeepEqual(runner.calls[0], []string{"bootout", "gui/501/dev.doorman.sweep"}) ||
		!reflect.DeepEqual(runner.calls[1], []string{"bootstrap", "gui/501", wantPaths.PlistPath}) {
		t.Fatalf("unexpected launchctl calls: %+v", runner.calls)
	}

	// Human install using default ExecPath and default 60s interval.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep install human: exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "sweep installed: label=dev.doorman.sweep interval=60s") {
		t.Fatalf("unexpected human install output: %q", out.String())
	}

	// Bootstrap failure exits 20.
	failDeps := deps
	failDeps.LaunchdRunner = &fakeLaunchdRunner{
		runFn: func(_ context.Context, args ...string) (string, string, error) {
			if len(args) > 0 && args[0] == "bootstrap" {
				return "", "bootstrap refused", errors.New("exit status 5")
			}
			return "", "", nil
		},
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install"}, &out, &errBuf, failDeps); code != ExitPolicyError {
		t.Fatalf("bootstrap failure exit = %d, want 20", code)
	}

	// ExecPath error exits 20.
	badExecDeps := deps
	badExecDeps.ExecPath = func() (string, error) { return "", errors.New("exec lookup failed") }
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install"}, &out, &errBuf, badExecDeps); code != ExitPolicyError {
		t.Fatalf("ExecPath error exit = %d, want 20", code)
	}

	// Active uninstall --json unloads and removes plist.
	activeUnRunner := &fakeLaunchdRunner{}
	unDeps := deps
	unDeps.LaunchdRunner = activeUnRunner
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "uninstall", "--json"}, &out, &errBuf, unDeps); code != ExitOK {
		t.Fatalf("sweep uninstall --json: exit=%d stderr=%s", code, errBuf.String())
	}
	var unRec SweepUninstallReceipt
	if err := json.Unmarshal(out.Bytes(), &unRec); err != nil {
		t.Fatalf("decode SweepUninstallReceipt: %v", err)
	}
	if unRec.Schema != "doorman.sweep.uninstall.v1" || !unRec.Unloaded || !unRec.RemovedPlist || !unRec.Uninstalled {
		t.Fatalf("unexpected SweepUninstallReceipt: %+v", unRec)
	}

	// Second human uninstall is idempotent exit 0.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "uninstall"}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep uninstall idempotent: exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "unloaded=false removed_plist=false") {
		t.Fatalf("unexpected human uninstall output: %q", out.String())
	}

	// Unexpected bootout failure on uninstall exits 20.
	failUnDeps := deps
	failUnDeps.LaunchdRunner = &fakeLaunchdRunner{
		runFn: func(_ context.Context, _ ...string) (string, string, error) {
			return "", "permission denied", errors.New("exit status 1")
		},
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "uninstall"}, &out, &errBuf, failUnDeps); code != ExitPolicyError {
		t.Fatalf("uninstall bootout error exit = %d, want 20", code)
	}

	// Signal exit codes: SIGINT (130) on install, SIGTERM (143) on uninstall.
	sigIntCh := make(chan os.Signal, 1)
	sigIntDeps := deps
	sigIntDeps.SignalCh = sigIntCh
	sigIntDeps.LaunchdRunner = &fakeLaunchdRunner{
		runFn: func(ctx context.Context, _ ...string) (string, string, error) {
			sigIntCh <- syscall.SIGINT
			<-ctx.Done()
			return "", "", ctx.Err()
		},
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "install"}, &out, &errBuf, sigIntDeps); code != ExitSIGINT {
		t.Fatalf("sweep install SIGINT exit = %d, want %d", code, ExitSIGINT)
	}

	sigTermCh := make(chan os.Signal, 1)
	sigTermDeps := deps
	sigTermDeps.SignalCh = sigTermCh
	sigTermDeps.LaunchdRunner = &fakeLaunchdRunner{
		runFn: func(ctx context.Context, _ ...string) (string, string, error) {
			sigTermCh <- syscall.SIGTERM
			<-ctx.Done()
			return "", "", ctx.Err()
		},
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "uninstall"}, &out, &errBuf, sigTermDeps); code != ExitSIGTERM {
		t.Fatalf("sweep uninstall SIGTERM exit = %d, want %d", code, ExitSIGTERM)
	}
}

func TestSweepRunWithRotatingLogFile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	clk := newFakeClock(1700000000)
	sender := &fakeExternalSender{}

	fetcher := &fakeFetcher{
		resolveRepoFn: func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
			return github.RepoIdentity{RepoID: 901, NameWithOwner: owner + "/" + repo}, nil
		},
		fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
			return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) { s.RepoID = 901 }), nil
		},
	}
	deps := makeTestDeps(t, home, clk, fetcher)
	deps.ExternalSender = sender

	logDir := filepath.Join(t.TempDir(), "logs")
	logPath := filepath.Join(logDir, "sweep.log")

	var out, errBuf bytes.Buffer
	// Reject relative and control-character --log-file values with exit 20 and sanitized stderr.
	for _, badLog := range []string{"relative/sweep.log", "/tmp/bad\x1b[31m/sweep.log", "/tmp/bad\n/sweep.log"} {
		out.Reset()
		errBuf.Reset()
		if code := Run([]string{"sweep", "run", "--once", "--log-file", badLog}, &out, &errBuf, deps); code != ExitPolicyError {
			t.Errorf("bad --log-file %q exit = %d, want 20", badLog, code)
		}
		if strings.ContainsRune(errBuf.String(), '\x1b') {
			t.Errorf("unsanitized escape sequence in stderr for %q: %q", badLog, errBuf.String())
		}
	}

	// Successful logged --once tick creates 0700 dir and 0600 log file.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once", "--log-file", logPath}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep run --once --log-file exit = %d, stderr = %s", code, errBuf.String())
	}

	dirInfo, err := os.Lstat(logDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("log dir stat: err=%v mode=%04o, want 0700", err, dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Lstat(logPath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("log file stat: err=%v mode=%04o, want 0600", err, fileInfo.Mode().Perm())
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile sweep.log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, "[INFO] sweep started") ||
		!strings.Contains(logText, "[INFO] tick status=ok") ||
		!strings.Contains(logText, "[INFO] sweep stopped cleanly") {
		t.Fatalf("unexpected sweep.log contents:\n%s", logText)
	}

	// Bellhop offline error is logged as WARN.
	sender.offline = true
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once", "--log-file", logPath}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("sweep run offline bellhop exit = %d, stderr = %s", code, errBuf.String())
	}
	rawLog, _ = os.ReadFile(logPath)
	if !strings.Contains(string(rawLog), "[WARN] bellhop delivery error:") {
		t.Fatalf("expected bellhop delivery error WARN in log:\n%s", string(rawLog))
	}

	// Idle-exit with --log-file exits 0 cleanly once registry is idle.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--idle-exit", "--log-file", logPath}, &out, &errBuf, deps); code != ExitOK {
		t.Fatalf("logged sweep run --idle-exit exit = %d, stderr = %s", code, errBuf.String())
	}

	// Tick error under --once --log-file logs ERROR lines and exits 20.
	cfgDir := filepath.Join(home, ".config", "doorman")
	_ = os.MkdirAll(cfgDir, 0o700)
	// Corrupt registry.json after startup so RunOnce fails cleanly during tick.
	regStore, err := registry.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := os.WriteFile(regStore.RegistryPath(), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("corrupt registry: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once", "--log-file", logPath}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("logged sweep run tick error exit = %d, want 20", code)
	}
	rawLog, _ = os.ReadFile(logPath)
	if !strings.Contains(string(rawLog), "[ERROR] tick error:") || !strings.Contains(string(rawLog), "[ERROR] sweep exited with error:") {
		t.Fatalf("expected tick and exit error lines in log:\n%s", string(rawLog))
	}
	_ = os.Remove(regStore.RegistryPath())

	// SIGTERM during logged sweep run logs shutdown line and exits 143.
	sender.offline = false
	sigCh := make(chan os.Signal, 1)
	deps.SignalCh = sigCh
	clk.onSleep = func(_ time.Duration) { sigCh <- syscall.SIGTERM }
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--interval", "10s", "--log-file", logPath}, &out, &errBuf, deps); code != ExitSIGTERM {
		t.Fatalf("logged sweep run SIGTERM exit = %d, want %d", code, ExitSIGTERM)
	}
	rawLog, _ = os.ReadFile(logPath)
	if !strings.Contains(string(rawLog), "sweep stopped on signal exit=143") {
		t.Fatalf("expected signal shutdown line in log:\n%s", string(rawLog))
	}

	// Symlinked log target fails closed exit 20.
	symTarget := filepath.Join(t.TempDir(), "outside.log")
	_ = os.WriteFile(symTarget, []byte("x"), 0o600)
	symLog := filepath.Join(logDir, "sym.log")
	_ = os.Symlink(symTarget, symLog)
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"sweep", "run", "--once", "--log-file", symLog}, &out, &errBuf, deps); code != ExitPolicyError {
		t.Fatalf("symlink --log-file exit = %d, want 20", code)
	}
}

func TestWorkflowCloseOutRepoIDMismatchWatchUIDAndCIFailed(t *testing.T) {
	t.Parallel()

	t.Run("cold wait --repo-id mismatch detects rename and old-name reuse", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000000)

		// Initially org/old has repo_id=100; after rename org/old->org/new, org/old is reused as repo_id=200.
		currentIDs := map[string]uint64{
			"org/old": 200,
			"org/new": 100,
		}
		fetcher := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				slug := req.Owner + "/" + req.Repo
				observedID := currentIDs[slug]
				if req.ExpectedRepoID > 0 && observedID != req.ExpectedRepoID {
					return github.FetchResult{}, fmt.Errorf("%w: expected %d, got %d", github.ErrRepoIDMismatch, req.ExpectedRepoID, observedID)
				}
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.RepoID = observedID
					s.State = "MERGED"
					s.MergeCommitOID = cliMergeOID
				}), nil
			},
		}
		deps := makeTestDeps(t, home, clk, fetcher)

		// Cold verification against reused old name with original repo_id=100 MUST stop with exit 20 + repo_id_mismatch.
		var out, errBuf bytes.Buffer
		code := Run([]string{
			"wait",
			"--repo", "org/old",
			"--repo-id", "100",
			"--pr", "42",
			"--head", cliHeadOID,
			"--base", "main",
			"--phase", "merge",
		}, &out, &errBuf, deps)
		if code != ExitPolicyError {
			t.Fatalf("cold wait repo_id mismatch exit = %d, want %d (stderr=%q)", code, ExitPolicyError, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "repo_id_mismatch") {
			t.Fatalf("expected repo_id_mismatch on stderr, got %q", errBuf.String())
		}
		if out.Len() != 0 {
			t.Fatalf("expected empty stdout on policy error, got %q", out.String())
		}

		// Cold verification against renamed org/new with repo_id=100 confirms merged exit 14 with merge_commit_oid.
		out.Reset()
		errBuf.Reset()
		code = Run([]string{
			"wait",
			"--repo", "org/new",
			"--repo-id", "100",
			"--pr", "42",
			"--head", cliHeadOID,
			"--base", "main",
			"--phase", "merge",
		}, &out, &errBuf, deps)
		if code != eval.ExitMerged {
			t.Fatalf("cold wait merged exit = %d, want %d (stderr=%q)", code, eval.ExitMerged, errBuf.String())
		}
		var verdict eval.Verdict
		if err := json.Unmarshal(out.Bytes(), &verdict); err != nil {
			t.Fatalf("decode merged verdict: %v", err)
		}
		if verdict.Outcome != eval.OutcomeMerged || verdict.RepoID != 100 || verdict.MergeCommitOID == nil || *verdict.MergeCommitOID != cliMergeOID {
			t.Fatalf("unexpected merged verdict: %+v", verdict)
		}
	})

	t.Run("idempotent track remove --watch-uid after retirement and PR reopen", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000000)
		sender := &fakeExternalSender{}

		fetcher := &fakeFetcher{
			resolveRepoFn: func(_ context.Context, _, owner, repo string) (github.RepoIdentity, error) {
				return github.RepoIdentity{RepoID: 300, NameWithOwner: owner + "/" + repo}, nil
			},
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.RepoID = 300
					s.State = "MERGED"
					s.MergeCommitOID = cliMergeOID
				}), nil
			},
		}
		deps := makeTestDeps(t, home, clk, fetcher)
		deps.ExternalSender = sender

		var out, errBuf bytes.Buffer
		if code := Run([]string{"track", "add", "--repo", "acme/app", "--pr", "7", "--head", cliHeadOID}, &out, &errBuf, deps); code != ExitOK {
			t.Fatalf("track add: exit=%d stderr=%s", code, errBuf.String())
		}
		var first TrackAddReceipt
		_ = json.Unmarshal(out.Bytes(), &first)

		// Sweep retires watch on MERGED terminal transition.
		out.Reset()
		if code := Run([]string{"sweep", "run", "--once"}, &out, &errBuf, deps); code != ExitOK {
			t.Fatalf("sweep run --once: exit=%d stderr=%s", code, errBuf.String())
		}

		// Close-out removes original watch_uid idempotently after retirement.
		out.Reset()
		if code := Run([]string{"track", "remove", "--watch-uid", first.WatchUID}, &out, &errBuf, deps); code != ExitOK {
			t.Fatalf("remove retired watch_uid: exit=%d stderr=%s", code, errBuf.String())
		}
		var remRetired TrackRemoveReceipt
		_ = json.Unmarshal(out.Bytes(), &remRetired)
		if remRetired.Removed {
			t.Fatalf("expected removed=false for already-retired watch_uid, got %+v", remRetired)
		}

		// Re-track reopened PR with new head (new watch_uid) and verify removing original watch_uid is still idempotent exit 0.
		out.Reset()
		if code := Run([]string{"track", "add", "--repo", "acme/app", "--pr", "7", "--head", cliOtherOID}, &out, &errBuf, deps); code != ExitOK {
			t.Fatalf("track add reopened: exit=%d stderr=%s", code, errBuf.String())
		}
		var reopened TrackAddReceipt
		_ = json.Unmarshal(out.Bytes(), &reopened)

		out.Reset()
		if code := Run([]string{"track", "remove", "--watch-uid", first.WatchUID}, &out, &errBuf, deps); code != ExitOK {
			t.Fatalf("remove old watch_uid after reopen: exit=%d stderr=%s", code, errBuf.String())
		}
		store, _ := registry.NewStore(home)
		reg, _ := store.Load()
		if w := reg.Watches[reopened.WireID]; w == nil || w.WatchUID != reopened.WatchUID {
			t.Fatalf("old watch_uid removal must preserve reopened watch %q, got %+v", reopened.WatchUID, w)
		}
	})

	t.Run("exit 11 ci_failed verdict carries check failure names and conclusions for runner-loss classification", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		clk := newFakeClock(1700000000)

		fetcher := &fakeFetcher{
			fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
				return makeGreenFetchResult(t, req, func(s *eval.PRSnapshot) {
					s.HeadCommit.StatusCheckRollupState = "FAILURE"
					s.HeadCommit.CheckSuites[0].Conclusion = "FAILURE"
					s.HeadCommit.CheckRuns = []eval.CheckRun{
						{
							ID:           "CR_1",
							Name:         "CI / macos-unit-tests",
							Status:       "COMPLETED",
							Conclusion:   "FAILURE",
							CheckSuiteID: "CS_1",
						},
						{
							ID:           "CR_2",
							Name:         "CI / macos-runner-setup",
							Status:       "COMPLETED",
							Conclusion:   "CANCELLED",
							CheckSuiteID: "CS_1",
						},
					}
				}), nil
			},
		}
		deps := makeTestDeps(t, home, clk, fetcher)

		var out, errBuf bytes.Buffer
		code := Run([]string{
			"wait",
			"--repo", "owner/repo",
			"--pr", "42",
			"--head", cliHeadOID,
			"--phase", "review",
		}, &out, &errBuf, deps)
		if code != eval.ExitCIFailed {
			t.Fatalf("wait ci_failed exit = %d, want %d (stderr=%q)", code, eval.ExitCIFailed, errBuf.String())
		}
		var verdict eval.Verdict
		if err := json.Unmarshal(out.Bytes(), &verdict); err != nil {
			t.Fatalf("decode ci_failed verdict: %v", err)
		}
		if verdict.Schema != eval.VerdictSchemaVersion || verdict.Outcome != eval.OutcomeCIFailed || verdict.Checks.Failed != 2 {
			t.Fatalf("unexpected ci_failed verdict summary: %+v", verdict)
		}
		if len(verdict.Checks.Failures) != 2 {
			t.Fatalf("expected 2 check failures, got %+v", verdict.Checks.Failures)
		}
		got := map[string]string{}
		for _, f := range verdict.Checks.Failures {
			got[f.Name] = f.Conclusion
		}
		if got["CI / macos-unit-tests"] != "FAILURE" || got["CI / macos-runner-setup"] != "CANCELLED" {
			t.Fatalf("unexpected check failure breakdown: %+v", verdict.Checks.Failures)
		}
	})
}
