package registry

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	testHead1 = "1111111111111111111111111111111111111111"
	testHead2 = "2222222222222222222222222222222222222222"
	testUID1  = "12345678-1234-4123-8123-123456789abc"
	testUID2  = "abcdef01-2345-4678-9abc-def012345678"
)

func sampleWatch(repoID uint64, pr int, uid string) *WatchRecord {
	allGreen := int64(1700000100)
	return &WatchRecord{
		WatchUID:            uid,
		Host:                config.DefaultHost,
		RepoID:              repoID,
		CanonicalRepo:       "acme/widget",
		PR:                  pr,
		ExpectedBase:        "main",
		ExpectedHead:        testHead1,
		Phase:               eval.PhaseMerge,
		Worktree:            "/tmp/worktrees/widget",
		Workstream:          "ws-item-1",
		HeadFirstSeenAtUnix: 1700000000,
		LastVerifiedAtUnix:  1700000200,
		StageBState: eval.StageBState{
			Settled:               true,
			AllGreenSinceUnix:     &allGreen,
			GreenObservationCount: 2,
			ExpectedHead:          testHead1,
			PolicyDigest:          "sha256:abcd",
			SnapshotFingerprint:   "sha256:ef01",
			LastWallUnix:          1700000200,
		},
		StateEdgeSeq:          1,
		LastSettledOutcomeKey: "ready_to_merge",
		SavedPositive: &SavedPositiveRecord{
			OutcomeKey:          "ready_to_merge",
			EventID:             ComputeEventID(uid, testHead1, "merge", 1, externalwire.KindReadyToMerge),
			ExpiresAtUnix:       1700021800,
			PolicyDigest:        "sha256:abcd",
			SnapshotFingerprint: "sha256:ef01",
			Notified:            false,
		},
		ActiveNotice: &ActiveNoticeRecord{
			EventID:       ComputeEventID(uid, testHead1, "merge", 1, externalwire.KindReadyToMerge),
			Kind:          externalwire.KindReadyToMerge,
			Urgency:       externalwire.UrgencyAttention,
			Title:         "PR #42 · ready to merge",
			Detail:        "Checks green",
			Worktree:      "/tmp/worktrees/widget",
			URL:           "https://github.com/acme/widget/pull/42",
			ExpiresAtUnix: 1700021800,
			Notified:      false,
		},
	}
}

func TestIdentifiersAndValidators(t *testing.T) {
	t.Run("wire_id_and_event_id_deterministic", func(t *testing.T) {
		highID := uint64(math.MaxInt64) + 7
		if got, want := WireID(highID, 42), "gh:repo:9223372036854775814:pr:42"; got != want {
			t.Fatalf("WireID = %q, want %q", got, want)
		}
		e1 := ComputeEventID(testUID1, testHead1, "merge", 3, externalwire.KindReadyToMerge)
		e2 := ComputeEventID(testUID1, testHead1, "merge", 3, externalwire.KindReadyToMerge)
		e3 := ComputeEventID(testUID1, testHead1, "merge", 4, externalwire.KindReadyToMerge)
		if e1 != e2 {
			t.Fatalf("ComputeEventID not deterministic: %q != %q", e1, e2)
		}
		if e1 == e3 {
			t.Fatalf("ComputeEventID should change with state_edge_seq")
		}
		if !strings.HasPrefix(e1, "dm:") || len(e1) != 35 {
			t.Fatalf("unexpected ComputeEventID shape: %q", e1)
		}
	})

	t.Run("watch_uid_generation_and_validation", func(t *testing.T) {
		u1, err := NewWatchUID()
		if err != nil {
			t.Fatalf("NewWatchUID: %v", err)
		}
		u2, err := NewWatchUID()
		if err != nil {
			t.Fatalf("NewWatchUID: %v", err)
		}
		if u1 == u2 {
			t.Fatalf("expected distinct UUIDs, got %q", u1)
		}
		norm, err := ValidateWatchUID(strings.ToUpper(u1))
		if err != nil || norm != u1 {
			t.Fatalf("ValidateWatchUID(%q) = %q, %v; want %q", strings.ToUpper(u1), norm, err, u1)
		}
		for _, bad := range []string{"", "not-a-uuid", "12345678-1234-4123-8123-123456789abz", "12345678_1234_4123_8123_123456789abc"} {
			if _, err := ValidateWatchUID(bad); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("ValidateWatchUID(%q) err = %v, want ErrInvalidArgument", bad, err)
			}
		}
	})

	t.Run("worktree_validation", func(t *testing.T) {
		for _, okPath := range []string{"", "/tmp/a", "/" + strings.Repeat("a", MaxWorktreeBytes-1)} {
			if err := ValidateWorktree(okPath); err != nil {
				t.Errorf("ValidateWorktree(%q) unexpected err: %v", okPath, err)
			}
		}
		for _, badPath := range []string{
			"relative/path",
			"/" + strings.Repeat("a", MaxWorktreeBytes),
			"/tmp/bad\x00path",
			"/tmp/bad\npath",
			"/tmp/bad\x7fpath",
			"/tmp/bad\u2028path",
			"/tmp/bad\u2029path",
			string([]byte{'/', 0xff, 0xfe}),
		} {
			if err := ValidateWorktree(badPath); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("ValidateWorktree(%q) err = %v, want ErrInvalidArgument", badPath, err)
			}
		}
	})

	t.Run("workstream_validation", func(t *testing.T) {
		for _, okID := range []string{"", "item-1", "item_1.2-rc1", strings.Repeat("a", MaxWorkstreamLength)} {
			if err := ValidateWorkstream(okID); err != nil {
				t.Errorf("ValidateWorkstream(%q) unexpected err: %v", okID, err)
			}
		}
		for _, badID := range []string{"bad/id", "bad id", strings.Repeat("a", MaxWorkstreamLength+1), "bad\nid"} {
			if err := ValidateWorkstream(badID); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("ValidateWorkstream(%q) err = %v, want ErrInvalidArgument", badID, err)
			}
		}
	})
}

func TestStoreAtomicRoundTripAndPermissions(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if !strings.HasPrefix(store.SupportDir(), filepath.Join(home, "Library", "Application Support", "doorman")) {
		t.Fatalf("unexpected SupportDir: %q", store.SupportDir())
	}

	// Absent registry loads as empty v1 without creating files.
	empty, err := store.Load()
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if empty.Schema != SchemaVersion || len(empty.Watches) != 0 || len(empty.RecentTerminals) != 0 {
		t.Fatalf("unexpected empty registry: %+v", empty)
	}

	highRepoID := uint64(math.MaxInt64) + 123
	wireID := WireID(highRepoID, 42)
	err = store.Update(func(reg *Registry) error {
		reg.Watches[wireID] = sampleWatch(highRepoID, 42, testUID1)
		reg.UpsertRecentTerminal(&RecentTerminalRecord{
			WireID:         WireID(99, 7),
			EventID:        ComputeEventID(testUID2, testHead2, "merge", 1, externalwire.KindMerged),
			Kind:           externalwire.KindMerged,
			Urgency:        externalwire.UrgencyDone,
			Title:          "PR #7 · merged",
			Detail:         "Merged into main",
			URL:            "https://github.com/acme/widget/pull/7",
			ExpiresAtUnix:  1700007200,
			Notified:       true,
			RecordedAtUnix: 1700000050,
		})
		reg.CommentHighWater[wireID] = map[string]eval.CommentHighWater{
			"review-bot": {
				ExpectedHead:                testHead1,
				MaxSeenCommentCreatedAtUnix: 1700000150,
				MaxSeenFullDatabaseID:       uint64(math.MaxInt64) + 999,
			},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	info, err := os.Stat(store.RegistryPath())
	if err != nil {
		t.Fatalf("Stat registry.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("registry.json mode = %04o, want 0600", perm)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load persisted: %v", err)
	}
	w, ok := loaded.Watches[wireID]
	if !ok {
		t.Fatalf("missing watch %q after reload", wireID)
	}
	if w.RepoID != highRepoID || w.WatchUID != testUID1 || !w.StageBState.Settled || w.SavedPositive == nil || w.ActiveNotice == nil {
		t.Fatalf("reloaded watch mismatch: %+v", w)
	}
	if w.StageBState.AllGreenSinceUnix == nil || *w.StageBState.AllGreenSinceUnix != 1700000100 {
		t.Fatalf("StageBState.AllGreenSinceUnix not preserved: %+v", w.StageBState)
	}
	if len(loaded.RecentTerminals) != 1 || loaded.RecentTerminals[0].WireID != WireID(99, 7) || !loaded.RecentTerminals[0].Notified {
		t.Fatalf("reloaded recent_terminals mismatch: %+v", loaded.RecentTerminals)
	}
	hw := loaded.CommentHighWater[wireID]["review-bot"]
	if hw.MaxSeenFullDatabaseID != uint64(math.MaxInt64)+999 || hw.MaxSeenCommentCreatedAtUnix != 1700000150 {
		t.Fatalf("reloaded comment_high_water mismatch: %+v", hw)
	}
}

func TestStoreCapacityAndConcurrentUpdates(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Fill up to MaxConcurrentWatches concurrently across goroutines.
	var wg sync.WaitGroup
	errs := make(chan error, MaxConcurrentWatches)
	for i := 1; i <= MaxConcurrentWatches; i++ {
		pr := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			uid, err := NewWatchUID()
			if err != nil {
				errs <- err
				return
			}
			errs <- store.Update(func(reg *Registry) error {
				wid := WireID(100, pr)
				reg.Watches[wid] = sampleWatch(100, pr, uid)
				return nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent update failed: %v", e)
		}
	}

	// 11th watch fails with ErrWatchCapacityFull and preserves existing 10.
	err = store.Update(func(reg *Registry) error {
		uid, _ := NewWatchUID()
		reg.Watches[WireID(100, 11)] = sampleWatch(100, 11, uid)
		return nil
	})
	if !errors.Is(err, ErrWatchCapacityFull) {
		t.Fatalf("11th watch err = %v, want ErrWatchCapacityFull", err)
	}
	reg, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(reg.Watches) != MaxConcurrentWatches {
		t.Fatalf("len(Watches) = %d, want %d", len(reg.Watches), MaxConcurrentWatches)
	}
}

func TestSweepLockNonBlockingAndProbe(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	held, err := store.IsSweepLockHeld()
	if err != nil || held {
		t.Fatalf("IsSweepLockHeld (absent) = %v, %v; want false, nil", held, err)
	}
	if _, statErr := os.Stat(store.SweepLockPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("IsSweepLockHeld should not create sweep.lock, stat err = %v", statErr)
	}

	lock, err := store.TryAcquireSweepLock()
	if err != nil {
		t.Fatalf("TryAcquireSweepLock: %v", err)
	}

	held, err = store.IsSweepLockHeld()
	if err != nil || !held {
		t.Fatalf("IsSweepLockHeld (held) = %v, %v; want true, nil", held, err)
	}

	if _, err := store.TryAcquireSweepLock(); !errors.Is(err, ErrSweepLockHeld) {
		t.Fatalf("second TryAcquireSweepLock err = %v, want ErrSweepLockHeld", err)
	}

	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	held, err = store.IsSweepLockHeld()
	if err != nil || held {
		t.Fatalf("IsSweepLockHeld (released) = %v, %v; want false, nil", held, err)
	}

	lock2, err := store.TryAcquireSweepLock()
	if err != nil {
		t.Fatalf("re-acquire sweep.lock: %v", err)
	}
	_ = lock2.Release()
}

func TestSymlinkRejection(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	decoy := filepath.Join(t.TempDir(), "decoy")
	if err := os.WriteFile(decoy, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}

	t.Run("registry_json_symlink", func(t *testing.T) {
		if err := os.Symlink(decoy, store.RegistryPath()); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(store.RegistryPath()) })
		if _, err := store.Load(); !errors.Is(err, strictjson.ErrSymlink) {
			t.Fatalf("Load symlink err = %v, want ErrSymlink", err)
		}
	})

	t.Run("sweep_lock_symlink", func(t *testing.T) {
		if err := os.Symlink(decoy, store.SweepLockPath()); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(store.SweepLockPath()) })
		if _, err := store.TryAcquireSweepLock(); !errors.Is(err, strictjson.ErrSymlink) {
			t.Fatalf("TryAcquireSweepLock symlink err = %v, want ErrSymlink", err)
		}
	})

	t.Run("heartbeat_json_symlink", func(t *testing.T) {
		if err := os.Symlink(decoy, store.HeartbeatPath()); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(store.HeartbeatPath()) })
		if _, _, err := store.ReadHeartbeat(); !errors.Is(err, strictjson.ErrSymlink) || !errors.Is(err, ErrInvalidHeartbeat) {
			t.Fatalf("ReadHeartbeat symlink err = %v, want ErrInvalidHeartbeat+ErrSymlink", err)
		}
		if err := store.WriteHeartbeat(Heartbeat{Status: "ok"}); !errors.Is(err, strictjson.ErrSymlink) || !errors.Is(err, ErrInvalidHeartbeat) {
			t.Fatalf("WriteHeartbeat symlink err = %v, want ErrInvalidHeartbeat+ErrSymlink", err)
		}
	})
}

func TestParseRegistryRejections(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown_top_key", `{"schema":"doorman.registry.v1","extra":1}`},
		{"wrong_schema", `{"schema":"doorman.registry.v2"}`},
		{"non_object", `[]`},
		{"duplicate_key", `{"schema":"doorman.registry.v1","schema":"doorman.registry.v1"}`},
		{"bad_wire_id_match", `{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:99":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge"}}}`},
		{"illegal_active_notice_pair", `{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","active_notice":{"event_id":"dm:1","kind":"closed","urgency":"error","title":"x","expires_at_unix":100}}}}`},
		{"unknown_watch_field", `{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","bogus":true}}}`},
		{"duplicate_terminal_wire_id", `{"schema":"doorman.registry.v1","recent_terminals":[{"wire_id":"gh:repo:1:pr:2","event_id":"dm:1","kind":"merged","urgency":"done","title":"a","expires_at_unix":100},{"wire_id":"gh:repo:1:pr:2","event_id":"dm:2","kind":"merged","urgency":"done","title":"b","expires_at_unix":100}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseRegistry([]byte(tc.raw)); !errors.Is(err, ErrInvalidRegistry) {
				t.Fatalf("ParseRegistry(%s) err = %v, want ErrInvalidRegistry", tc.name, err)
			}
		})
	}
}

func TestPruneExpiredAndUpsertRecentTerminal(t *testing.T) {
	reg := NewEmpty()
	w1 := WireID(1, 1)
	reg.Watches[w1] = sampleWatch(1, 1, testUID1)
	reg.Watches[w1].ActiveNotice.ExpiresAtUnix = 2000
	reg.Watches[w1].SavedPositive.ExpiresAtUnix = 2000

	for i := 1; i <= 12; i++ {
		reg.UpsertRecentTerminal(&RecentTerminalRecord{
			WireID:         WireID(2, i),
			EventID:        ComputeEventID(testUID2, testHead2, "merge", uint64(i), externalwire.KindMerged),
			Kind:           externalwire.KindMerged,
			Urgency:        externalwire.UrgencyDone,
			Title:          "PR merged",
			ExpiresAtUnix:  int64(1500 + i*100),
			RecordedAtUnix: int64(1000 + i*10),
		})
	}
	if len(reg.RecentTerminals) != MaxRecentTerminals {
		t.Fatalf("len(RecentTerminals) = %d, want %d", len(reg.RecentTerminals), MaxRecentTerminals)
	}
	// Newest terminal (i=12) must be first.
	if reg.RecentTerminals[0].WireID != WireID(2, 12) {
		t.Fatalf("newest terminal = %q, want %q", reg.RecentTerminals[0].WireID, WireID(2, 12))
	}

	// Add a colliding terminal on live watch w1; PruneExpired must drop it and expired entries.
	reg.UpsertRecentTerminal(&RecentTerminalRecord{
		WireID:         w1,
		EventID:        "dm:old",
		Kind:           externalwire.KindClosed,
		Urgency:        externalwire.UrgencyDone,
		Title:          "PR closed",
		ExpiresAtUnix:  9999,
		RecordedAtUnix: 5000,
	})
	reg.PruneExpired(2000)
	if reg.Watches[w1].ActiveNotice != nil || reg.Watches[w1].SavedPositive != nil {
		t.Fatalf("expected expired ActiveNotice and SavedPositive to be pruned")
	}
	for _, rt := range reg.RecentTerminals {
		if rt.WireID == w1 {
			t.Fatalf("live watch %q did not supersede matching recent terminal", w1)
		}
		if rt.ExpiresAtUnix <= 2000 {
			t.Fatalf("expired terminal %q was not pruned", rt.WireID)
		}
	}
}

func TestHeartbeatRoundTripAndValidation(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	hb, exists, err := store.ReadHeartbeat()
	if err != nil || exists || hb != nil {
		t.Fatalf("ReadHeartbeat absent = (%v, %v, %v), want (nil, false, nil)", hb, exists, err)
	}

	want := Heartbeat{
		Status:           "degraded",
		UpdatedAtUnix:    1700001000,
		PID:              4242,
		StuckGHPIDs:      []int{9001},
		OverdueWatches:   []string{WireID(1, 2)},
		ActiveWatches:    3,
		LastBellhopError: "dial unix: connection refused",
	}
	if err := store.WriteHeartbeat(want); err != nil {
		t.Fatalf("WriteHeartbeat: %v", err)
	}
	info, err := os.Stat(store.HeartbeatPath())
	if err != nil {
		t.Fatalf("Stat heartbeat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("heartbeat.json mode = %04o, want 0600", info.Mode().Perm())
	}

	got, exists, err := store.ReadHeartbeat()
	if err != nil || !exists || got == nil {
		t.Fatalf("ReadHeartbeat = (%v, %v, %v)", got, exists, err)
	}
	if got.Schema != HeartbeatSchemaVersion || got.Status != want.Status || got.PID != want.PID ||
		len(got.StuckGHPIDs) != 1 || got.StuckGHPIDs[0] != 9001 ||
		len(got.OverdueWatches) != 1 || got.OverdueWatches[0] != WireID(1, 2) ||
		got.ActiveWatches != 3 || got.LastBellhopError != want.LastBellhopError {
		t.Fatalf("ReadHeartbeat mismatch: got %+v, want %+v", got, want)
	}

	for _, bad := range []string{
		`[]`,
		`{"schema":"bad"}`,
		`{"schema":"doorman.heartbeat.v1","unknown":1}`,
		`{"schema":"doorman.heartbeat.v1","status":""}`,
		`{"schema":"doorman.heartbeat.v1","updated_at_unix":"nope"}`,
		`{"schema":"doorman.heartbeat.v1","pid":-5}`,
		`{"schema":"doorman.heartbeat.v1","active_watches":-1}`,
		`{"schema":"doorman.heartbeat.v1","last_bellhop_error":123}`,
		`{"schema":"doorman.heartbeat.v1","stuck_gh_pids":"nope"}`,
		`{"schema":"doorman.heartbeat.v1","stuck_gh_pids":[-1]}`,
		`{"schema":"doorman.heartbeat.v1","overdue_watches":"nope"}`,
		`{"schema":"doorman.heartbeat.v1","overdue_watches":[123]}`,
	} {
		if _, err := ParseHeartbeat([]byte(bad)); !errors.Is(err, ErrInvalidHeartbeat) {
			t.Errorf("ParseHeartbeat(%s) err = %v, want ErrInvalidHeartbeat", bad, err)
		}
	}
}

func TestStoreEdgeErrorsAndStrictParsers(t *testing.T) {
	t.Run("new_store_rejects_relative_home", func(t *testing.T) {
		if _, err := NewStore("relative/home"); err == nil {
			t.Fatal("expected error for relative home dir")
		}
	})

	t.Run("release_nil_and_double_release", func(t *testing.T) {
		var nilLock *SweepLock
		if err := nilLock.Release(); err != nil {
			t.Fatalf("nil Release: %v", err)
		}
		store, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		lock, err := store.TryAcquireSweepLock()
		if err != nil {
			t.Fatalf("TryAcquireSweepLock: %v", err)
		}
		if err := lock.Release(); err != nil {
			t.Fatalf("first Release: %v", err)
		}
		if err := lock.Release(); err != nil {
			t.Fatalf("second Release: %v", err)
		}
	})

	t.Run("update_error_paths", func(t *testing.T) {
		store, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		sentinel := errors.New("abort update")
		if err := store.Update(func(reg *Registry) error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("Update callback err = %v, want sentinel", err)
		}

		// Invalid watch fields fail validation before writing.
		if err := store.Update(func(reg *Registry) error {
			bad := sampleWatch(10, 1, testUID1)
			bad.Host = "evil.example"
			reg.Watches[WireID(10, 1)] = bad
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid host update err = %v, want ErrInvalidRegistry", err)
		}

		if err := store.Update(func(reg *Registry) error {
			bad := sampleWatch(10, 2, testUID1)
			bad.Phase = "bogus"
			reg.Watches[WireID(10, 2)] = bad
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid phase update err = %v, want ErrInvalidRegistry", err)
		}

		if err := store.Update(func(reg *Registry) error {
			bad := sampleWatch(10, 3, testUID1)
			bad.Worktree = "relative"
			reg.Watches[WireID(10, 3)] = bad
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid worktree update err = %v, want ErrInvalidRegistry", err)
		}

		if err := store.Update(func(reg *Registry) error {
			bad := sampleWatch(10, 4, testUID1)
			bad.Workstream = "bad/stream"
			reg.Watches[WireID(10, 4)] = bad
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid workstream update err = %v, want ErrInvalidRegistry", err)
		}

		if err := store.Update(func(reg *Registry) error {
			bad := sampleWatch(10, 5, testUID1)
			bad.SavedPositive.ExpiresAtUnix = 0
			reg.Watches[WireID(10, 5)] = bad
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid saved_positive update err = %v, want ErrInvalidRegistry", err)
		}

		if err := store.Update(func(reg *Registry) error {
			reg.RecentTerminals = []*RecentTerminalRecord{{
				WireID:        WireID(10, 6),
				EventID:       "dm:1",
				Kind:          externalwire.KindMerged,
				Urgency:       externalwire.UrgencyDone,
				Title:         "t",
				Worktree:      "relative",
				ExpiresAtUnix: 100,
			}}
			return nil
		}); !errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("invalid terminal worktree err = %v, want ErrInvalidRegistry", err)
		}

		// Symlinked registry.lock fails closed.
		lockPath := filepath.Join(store.SupportDir(), "registry.lock")
		_ = os.Remove(lockPath)
		decoy := filepath.Join(t.TempDir(), "decoy")
		_ = os.WriteFile(decoy, nil, 0o600)
		if err := os.Symlink(decoy, lockPath); err != nil {
			t.Fatalf("symlink registry.lock: %v", err)
		}
		if err := store.Update(func(reg *Registry) error { return nil }); !errors.Is(err, strictjson.ErrSymlink) {
			t.Fatalf("Update with symlink registry.lock err = %v, want ErrSymlink", err)
		}
	})

	t.Run("strict_nested_parse_rejections", func(t *testing.T) {
		badPayloads := []string{
			`{"schema":"doorman.registry.v1","watches":[]}`,
			`{"schema":"doorman.registry.v1","recent_terminals":{}}`,
			`{"schema":"doorman.registry.v1","comment_high_water":[]}`,
			`{"schema":"doorman.registry.v1","comment_high_water":{"gh:repo:1:pr:1":[]}}`,
			`{"schema":"doorman.registry.v1","comment_high_water":{"gh:repo:1:pr:1":{"bot":{"expected_head":"bad","max_seen_full_database_id":1}}}}`,
			`{"schema":"doorman.registry.v1","comment_high_water":{"gh:repo:1:pr:1":{"bot":{"expected_head":"1111111111111111111111111111111111111111","max_seen_full_database_id":-1}}}}`,
			`{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","stage_b_state":{"all_green_since":"bad"}}}}`,
			`{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","stage_b_state":{"unknown":1}}}}`,
			`{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","saved_positive":{"outcome_key":"k","event_id":"dm:1","expires_at_unix":0,"policy_digest":"p","snapshot_fingerprint":"f"}}}}`,
			`{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","saved_positive":{"unknown":1}}}}`,
			`{"schema":"doorman.registry.v1","watches":{"gh:repo:1:pr:2":{"watch_uid":"12345678-1234-4123-8123-123456789abc","host":"github.com","repo_id":1,"canonical_repo":"a/b","pr":2,"expected_base":"main","expected_head":"1111111111111111111111111111111111111111","phase":"merge","active_notice":{"unknown":1}}}}`,
			`{"schema":"doorman.registry.v1","recent_terminals":[{"unknown":1}]}`,
			`{"schema":"doorman.registry.v1","recent_terminals":[{"wire_id":"gh:repo:1:pr:2","event_id":"dm:1","kind":"merged","urgency":"done","title":"t","expires_at_unix":0}]}`,
		}
		for i, raw := range badPayloads {
			if _, err := ParseRegistry([]byte(raw)); !errors.Is(err, ErrInvalidRegistry) {
				t.Errorf("case %d: ParseRegistry err = %v, want ErrInvalidRegistry", i, err)
			}
		}
	})

	t.Run("symmetric_write_and_read_validation_and_pruning", func(t *testing.T) {
		store, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}

		// Invalid CanonicalRepo, bad EventID, bad WireID, invalid CommentHighWater, and out-of-range ints rejected on write.
		badMutators := []struct {
			name string
			fn   func(*Registry)
		}{
			{"invalid_canonical_repo", func(r *Registry) {
				w := sampleWatch(20, 1, testUID1)
				w.CanonicalRepo = "../bad"
				r.Watches[WireID(20, 1)] = w
			}},
			{"bad_active_event_id", func(r *Registry) {
				w := sampleWatch(20, 2, testUID1)
				w.ActiveNotice.EventID = "bad event id!"
				r.Watches[WireID(20, 2)] = w
			}},
			{"bad_saved_event_id", func(r *Registry) {
				w := sampleWatch(20, 3, testUID1)
				w.SavedPositive.EventID = "bad/event"
				r.Watches[WireID(20, 3)] = w
			}},
			{"bad_terminal_wire_id", func(r *Registry) {
				r.RecentTerminals = []*RecentTerminalRecord{{
					WireID: "bad wire id!", EventID: "dm:1", Kind: externalwire.KindMerged,
					Urgency: externalwire.UrgencyDone, Title: "t", ExpiresAtUnix: 100,
				}}
			}},
			{"bad_comment_hw_head", func(r *Registry) {
				r.CommentHighWater[WireID(20, 4)] = map[string]eval.CommentHighWater{
					"bot": {ExpectedHead: "not-hex", MaxSeenFullDatabaseID: 1},
				}
			}},
			{"negative_green_obs", func(r *Registry) {
				w := sampleWatch(20, 5, testUID1)
				w.StageBState.GreenObservationCount = -1
				r.Watches[WireID(20, 5)] = w
			}},
		}
		for _, bm := range badMutators {
			if err := store.Update(func(r *Registry) error {
				bm.fn(r)
				return nil
			}); !errors.Is(err, ErrInvalidRegistry) {
				t.Errorf("%s: Update err = %v, want ErrInvalidRegistry", bm.name, err)
			}
		}

		// Invalid Heartbeat writes rejected before disk touch.
		for _, badHB := range []Heartbeat{
			{Schema: "wrong"},
			{PID: -1},
			{ActiveWatches: -1},
			{StuckGHPIDs: []int{0}},
		} {
			if err := store.WriteHeartbeat(badHB); !errors.Is(err, ErrInvalidHeartbeat) {
				t.Errorf("WriteHeartbeat(%+v) err = %v, want ErrInvalidHeartbeat", badHB, err)
			}
		}

		// Symlinked heartbeat.json fails with ErrInvalidHeartbeat and NOT ErrInvalidRegistry.
		hbStore, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore(hbStore): %v", err)
		}
		hbDecoy := filepath.Join(t.TempDir(), "hb-decoy")
		_ = os.WriteFile(hbDecoy, nil, 0o600)
		if err := os.Symlink(hbDecoy, hbStore.HeartbeatPath()); err != nil {
			t.Fatalf("symlink heartbeat.json: %v", err)
		}
		if err := hbStore.WriteHeartbeat(Heartbeat{Status: "ok", PID: 1}); !errors.Is(err, ErrInvalidHeartbeat) || !errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, ErrInvalidRegistry) {
			t.Fatalf("WriteHeartbeat symlink err = %v, want ErrInvalidHeartbeat+ErrSymlink without ErrInvalidRegistry", err)
		}

		// Symlink swap at registry.json during Update fails closed with ErrInvalidRegistry+ErrSymlink.
		swapStore, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore(swapStore): %v", err)
		}
		if err := swapStore.Update(func(_ *Registry) error {
			return os.Symlink(hbDecoy, swapStore.RegistryPath())
		}); !errors.Is(err, ErrInvalidRegistry) || !errors.Is(err, strictjson.ErrSymlink) {
			t.Fatalf("Update symlink swap err = %v, want ErrInvalidRegistry+ErrSymlink", err)
		}

		// PruneExpired drops orphaned and mismatched-head CommentHighWater entries.
		reg := NewEmpty()
		w1 := WireID(30, 1)
		reg.Watches[w1] = sampleWatch(30, 1, testUID1)
		reg.CommentHighWater[w1] = map[string]eval.CommentHighWater{
			"current": {ExpectedHead: testHead1, MaxSeenFullDatabaseID: 10},
			"stale":   {ExpectedHead: testHead2, MaxSeenFullDatabaseID: 9},
		}
		reg.CommentHighWater[WireID(30, 99)] = map[string]eval.CommentHighWater{
			"orphan": {ExpectedHead: testHead1, MaxSeenFullDatabaseID: 8},
		}
		reg.PruneExpired(100)
		if _, ok := reg.CommentHighWater[WireID(30, 99)]; ok {
			t.Fatal("orphaned CommentHighWater not pruned")
		}
		if _, ok := reg.CommentHighWater[w1]["stale"]; ok {
			t.Fatal("stale-head CommentHighWater not pruned")
		}
		if _, ok := reg.CommentHighWater[w1]["current"]; !ok {
			t.Fatal("matching-head CommentHighWater should be retained")
		}

		// Concurrent read-only IsSweepLockHeld probes never contend with each other.
		lock, err := store.TryAcquireSweepLock()
		if err != nil {
			t.Fatalf("TryAcquireSweepLock: %v", err)
		}
		_ = lock.Release()
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if held, err := store.IsSweepLockHeld(); err != nil || held {
					t.Errorf("concurrent IsSweepLockHeld = (%v, %v), want (false, nil)", held, err)
				}
			}()
		}
		wg.Wait()
	})
}
