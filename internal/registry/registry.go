// Package registry provides crash-atomic persistence and flock serialization
// for tracked pull-request watches, recent terminal notices, comment high-water
// marks, and daemon heartbeat state.
package registry

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	// SchemaVersion identifies the persisted registry.json schema.
	SchemaVersion = "doorman.registry.v1"
	// MaxConcurrentWatches bounds active tracked pull requests.
	MaxConcurrentWatches = 10
	// MaxRecentTerminals bounds retained terminal PR notices.
	MaxRecentTerminals = 10
	// MaxRegistryBytes caps registry.json reads.
	MaxRegistryBytes = 512 * 1024
	// MaxWorktreeBytes caps local worktree path length in UTF-8 bytes.
	MaxWorktreeBytes = externalwire.MaxWorktreeBytes
	// MaxWorkstreamLength caps local workstream identifier length.
	MaxWorkstreamLength = 64
)

var (
	// ErrInvalidRegistry indicates malformed or schema-violating registry state.
	ErrInvalidRegistry = errors.New("invalid registry")
	// ErrWatchCapacityFull indicates all concurrent watch slots are occupied.
	ErrWatchCapacityFull = errors.New("watch_capacity_full")
	// ErrSweepLockHeld indicates another sweep daemon holds sweep.lock.
	ErrSweepLockHeld = errors.New("sweep lock already held")
	// ErrInvalidArgument indicates an invalid watch field or identifier.
	ErrInvalidArgument = errors.New("invalid watch argument")
)

// Registry is the persisted state stored atomically in registry.json.
type Registry struct {
	Schema           string                                      `json:"schema"`
	Watches          map[string]*WatchRecord                     `json:"watches"`
	RecentTerminals  []*RecentTerminalRecord                     `json:"recent_terminals"`
	CommentHighWater map[string]map[string]eval.CommentHighWater `json:"-"`
}

// WatchRecord tracks one active pull-request watch keyed by canonical wire_id.
type WatchRecord struct {
	WatchUID                   string               `json:"watch_uid"`
	Host                       string               `json:"host"`
	RepoID                     uint64               `json:"repo_id"`
	CanonicalRepo              string               `json:"canonical_repo"`
	PR                         int                  `json:"pr"`
	ExpectedBase               string               `json:"expected_base"`
	ExpectedHead               string               `json:"expected_head"`
	Phase                      eval.Phase           `json:"phase"`
	Worktree                   string               `json:"worktree,omitempty"`
	Workstream                 string               `json:"workstream,omitempty"`
	HeadFirstSeenAtUnix        int64                `json:"head_first_seen_at"`
	LastVerifiedAtUnix         int64                `json:"last_verified_at_unix"`
	ConsecutiveTransientErrors int                  `json:"consecutive_transient_errors"`
	StageBState                eval.StageBState     `json:"stage_b_state"`
	StateEdgeSeq               uint64               `json:"state_edge_seq"`
	LastSettledOutcomeKey      string               `json:"last_settled_outcome_key,omitempty"`
	SavedPositive              *SavedPositiveRecord `json:"saved_positive,omitempty"`
	ActiveNotice               *ActiveNoticeRecord  `json:"active_notice,omitempty"`
}

// SavedPositiveRecord preserves a settled green notice across transient outages
// so unchanged recoveries restore the original event_id, expiry, and notified state.
type SavedPositiveRecord struct {
	OutcomeKey          string `json:"outcome_key"`
	EventID             string `json:"event_id"`
	ExpiresAtUnix       int64  `json:"expires_at_unix"`
	PolicyDigest        string `json:"policy_digest"`
	SnapshotFingerprint string `json:"snapshot_fingerprint"`
	Notified            bool   `json:"notified"`
}

// ActiveNoticeRecord holds the live Bellhop notice currently projected for a watch.
type ActiveNoticeRecord struct {
	EventID       string               `json:"event_id"`
	Kind          externalwire.Kind    `json:"kind"`
	Urgency       externalwire.Urgency `json:"urgency"`
	Title         string               `json:"title"`
	Detail        string               `json:"detail,omitempty"`
	Worktree      string               `json:"worktree,omitempty"`
	URL           string               `json:"url,omitempty"`
	ExpiresAtUnix int64                `json:"expires_at_unix"`
	Notified      bool                 `json:"notified"`
}

// RecentTerminalRecord holds a retired terminal PR notice awaiting delivery or expiry.
type RecentTerminalRecord struct {
	WireID         string               `json:"wire_id"`
	EventID        string               `json:"event_id"`
	Kind           externalwire.Kind    `json:"kind"`
	Urgency        externalwire.Urgency `json:"urgency"`
	Title          string               `json:"title"`
	Detail         string               `json:"detail,omitempty"`
	Worktree       string               `json:"worktree,omitempty"`
	URL            string               `json:"url,omitempty"`
	ExpiresAtUnix  int64                `json:"expires_at_unix"`
	Notified       bool                 `json:"notified"`
	RecordedAtUnix int64                `json:"recorded_at_unix,omitempty"`
}

type persistedCommentHighWater struct {
	ExpectedHead                string `json:"expected_head"`
	MaxSeenCommentCreatedAtUnix int64  `json:"max_seen_comment_created_at"`
	MaxSeenFullDatabaseID       uint64 `json:"max_seen_full_database_id"`
}

type persistedRegistry struct {
	Schema           string                                          `json:"schema"`
	Watches          map[string]*WatchRecord                         `json:"watches"`
	RecentTerminals  []*RecentTerminalRecord                         `json:"recent_terminals"`
	CommentHighWater map[string]map[string]persistedCommentHighWater `json:"comment_high_water"`
}

// NewEmpty returns an initialized empty v1 Registry.
func NewEmpty() *Registry {
	return &Registry{
		Schema:           SchemaVersion,
		Watches:          make(map[string]*WatchRecord),
		RecentTerminals:  make([]*RecentTerminalRecord, 0),
		CommentHighWater: make(map[string]map[string]eval.CommentHighWater),
	}
}

// WireID formats the canonical rename-immune wire identifier for a PR.
func WireID(repoID uint64, pr int) string {
	return "gh:repo:" + strconv.FormatUint(repoID, 10) + ":pr:" + strconv.Itoa(pr)
}

// ComputeEventID deterministically hashes a watch state edge into a bounded wire event_id.
func ComputeEventID(watchUID, expectedHead, phase string, stateEdgeSeq uint64, wireKind externalwire.Kind) string {
	raw := watchUID + "|" + expectedHead + "|" + phase + "|" + strconv.FormatUint(stateEdgeSeq, 10) + "|" + string(wireKind)
	sum := sha256.Sum256([]byte(raw))
	return "dm:" + hex.EncodeToString(sum[:])[:32]
}

// NewWatchUID generates a random RFC 4122 version-4 UUID string.
func NewWatchUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate watch_uid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ValidateWatchUID validates a canonical hyphenated UUID and returns its lowercase form.
func ValidateWatchUID(raw string) (string, error) {
	if len(raw) != 36 {
		return "", fmt.Errorf("%w: invalid watch_uid %q", ErrInvalidArgument, raw)
	}
	var out [36]byte
	for i := 0; i < 36; i++ {
		c := raw[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return "", fmt.Errorf("%w: invalid watch_uid %q", ErrInvalidArgument, raw)
			}
			out[i] = '-'
			continue
		}
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			out[i] = c
		case c >= 'A' && c <= 'F':
			out[i] = c + ('a' - 'A')
		default:
			return "", fmt.Errorf("%w: invalid watch_uid %q", ErrInvalidArgument, raw)
		}
	}
	return string(out[:]), nil
}

// ValidateWorktree validates an optional absolute local worktree path.
func ValidateWorktree(s string) error {
	if s == "" {
		return nil
	}
	if len(s) > MaxWorktreeBytes {
		return fmt.Errorf("%w: worktree exceeds %d UTF-8 bytes", ErrInvalidArgument, MaxWorktreeBytes)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: worktree contains invalid UTF-8", ErrInvalidArgument)
	}
	if s[0] != '/' {
		return fmt.Errorf("%w: worktree must be empty or start with '/'", ErrInvalidArgument)
	}
	for _, r := range s {
		if r <= 0x001F || (r >= 0x007F && r <= 0x009F) || r == 0x2028 || r == 0x2029 {
			return fmt.Errorf("%w: worktree contains forbidden control or line-separator character", ErrInvalidArgument)
		}
	}
	return nil
}

// ValidateWorkstream validates an optional local workstream identifier.
func ValidateWorkstream(s string) error {
	if s == "" {
		return nil
	}
	if len(s) > MaxWorkstreamLength {
		return fmt.Errorf("%w: workstream exceeds %d characters", ErrInvalidArgument, MaxWorkstreamLength)
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		alnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !alnum && b != '.' && b != '_' && b != '-' {
			return fmt.Errorf("%w: invalid workstream %q", ErrInvalidArgument, s)
		}
	}
	return nil
}

// PruneExpired clears expired active notices, saved positives, expired recent
// terminals, recent terminals superseded by an active watch on the same wire_id,
// and stale or orphaned comment high-water entries.
func (r *Registry) PruneExpired(nowUnix int64) {
	for _, w := range r.Watches {
		if w == nil {
			continue
		}
		if w.ActiveNotice != nil && nowUnix >= w.ActiveNotice.ExpiresAtUnix {
			w.ActiveNotice = nil
		}
		if w.SavedPositive != nil && nowUnix >= w.SavedPositive.ExpiresAtUnix {
			w.SavedPositive = nil
		}
	}

	for wireID, perRev := range r.CommentHighWater {
		w, live := r.Watches[wireID]
		if !live || w == nil || len(perRev) == 0 {
			delete(r.CommentHighWater, wireID)
			continue
		}
		for revName, mark := range perRev {
			if mark.ExpectedHead != w.ExpectedHead {
				delete(perRev, revName)
			}
		}
		if len(perRev) == 0 {
			delete(r.CommentHighWater, wireID)
		}
	}

	if len(r.RecentTerminals) == 0 {
		return
	}
	kept := make([]*RecentTerminalRecord, 0, len(r.RecentTerminals))
	for _, rt := range r.RecentTerminals {
		if rt == nil {
			continue
		}
		if _, live := r.Watches[rt.WireID]; live {
			continue
		}
		if nowUnix >= rt.ExpiresAtUnix {
			continue
		}
		kept = append(kept, rt)
	}
	r.RecentTerminals = kept
}

// DeleteRecentTerminal removes any retained terminal notice matching wireID.
func (r *Registry) DeleteRecentTerminal(wireID string) {
	if len(r.RecentTerminals) == 0 {
		return
	}
	kept := make([]*RecentTerminalRecord, 0, len(r.RecentTerminals))
	for _, rt := range r.RecentTerminals {
		if rt != nil && rt.WireID != wireID {
			kept = append(kept, rt)
		}
	}
	r.RecentTerminals = kept
}

// UpsertRecentTerminal inserts or replaces a terminal record keyed by wire_id,
// ordering entries newest first and capping total entries to MaxRecentTerminals.
func (r *Registry) UpsertRecentTerminal(rec *RecentTerminalRecord) {
	if rec == nil {
		return
	}
	r.DeleteRecentTerminal(rec.WireID)
	next := make([]*RecentTerminalRecord, 0, len(r.RecentTerminals)+1)
	next = append(next, rec)
	next = append(next, r.RecentTerminals...)
	sort.SliceStable(next, func(i, j int) bool {
		return next[i].RecordedAtUnix > next[j].RecordedAtUnix
	})
	if len(next) > MaxRecentTerminals {
		next = next[:MaxRecentTerminals]
	}
	r.RecentTerminals = next
}

// Store manages crash-atomic persistence and lock files inside doorman's verified
// 0700 support directory.
type Store struct {
	supportDir    string
	registryPath  string
	regLockPath   string
	sweepLockPath string
	heartbeatPath string
}

// NewStore verifies <homeDir>/Library/Application Support/doorman (0700, owned
// by current UID, not a symlink) and returns a Store targeting that directory.
func NewStore(homeDir string) (*Store, error) {
	supportDir, err := ghexec.EnsureSupportDir(homeDir)
	if err != nil {
		return nil, err
	}
	return &Store{
		supportDir:    supportDir,
		registryPath:  filepath.Join(supportDir, "registry.json"),
		regLockPath:   filepath.Join(supportDir, "registry.lock"),
		sweepLockPath: filepath.Join(supportDir, "sweep.lock"),
		heartbeatPath: filepath.Join(supportDir, "heartbeat.json"),
	}, nil
}

// SupportDir returns the verified 0700 doorman support directory.
func (s *Store) SupportDir() string { return s.supportDir }

// RegistryPath returns the absolute path of registry.json.
func (s *Store) RegistryPath() string { return s.registryPath }

// SweepLockPath returns the absolute path of sweep.lock.
func (s *Store) SweepLockPath() string { return s.sweepLockPath }

// HeartbeatPath returns the absolute path of heartbeat.json.
func (s *Store) HeartbeatPath() string { return s.heartbeatPath }

// SweepLock represents an exclusive non-blocking flock held on sweep.lock.
type SweepLock struct {
	file *os.File
}

// Release unlocks and closes sweep.lock.
func (l *SweepLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// TryAcquireSweepLock attempts a non-blocking exclusive flock on sweep.lock
// opened with O_NOFOLLOW. It returns ErrSweepLockHeld when another holder owns it.
func (s *Store) TryAcquireSweepLock() (*SweepLock, error) {
	f, err := openLockFile(s.sweepLockPath, true)
	if err != nil {
		return nil, err
	}
	if err := flockNonBlocking(int(f.Fd())); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrSweepLockHeld
		}
		return nil, fmt.Errorf("lock sweep.lock: %w", err)
	}
	// Record PID for diagnostic visibility; liveness is determined solely by flock.
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	return &SweepLock{file: f}, nil
}

// IsSweepLockHeld reports whether another open file description holds an
// exclusive lock on sweep.lock. It opens read-only without creating sweep.lock
// and probes with a shared non-blocking flock so concurrent status probes never
// contend with one another.
func (s *Store) IsSweepLockHeld() (bool, error) {
	f, err := openLockFileReadOnly(s.sweepLockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()

	if err := flockSharedNonBlocking(int(f.Fd())); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, fmt.Errorf("probe sweep.lock: %w", err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, nil
}

// Load reads and strictly parses registry.json, returning an empty v1 Registry
// when the file does not yet exist.
func (s *Store) Load() (*Registry, error) {
	return s.readRegistryFile()
}

// Update acquires the short-lived exclusive registry.lock, loads registry.json
// (initializing empty v1 if absent), executes fn, validates invariants, and
// atomically writes registry.json (0600, fsync file, rename, fsync dir).
func (s *Store) Update(fn func(*Registry) error) error {
	lockFile, err := openLockFile(s.regLockPath, true)
	if err != nil {
		return err
	}
	defer lockFile.Close()

	if err := flockExclusive(int(lockFile.Fd())); err != nil {
		return fmt.Errorf("lock registry.lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	reg, err := s.readRegistryFile()
	if err != nil {
		return err
	}
	if err := fn(reg); err != nil {
		return err
	}
	if err := validateRegistryForWrite(reg); err != nil {
		return err
	}
	raw, err := marshalRegistry(reg)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(s.supportDir, ".registry-*.tmp", s.registryPath, raw, 0o600); err != nil {
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) {
			return fmt.Errorf("%w: %w", ErrInvalidRegistry, err)
		}
		return err
	}
	return nil
}

func (s *Store) readRegistryFile() (*Registry, error) {
	raw, err := strictjson.ReadRegularFileBounded(s.registryPath, MaxRegistryBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewEmpty(), nil
		}
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) || errors.Is(err, strictjson.ErrFileTooLarge) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRegistry, err)
		}
		return nil, fmt.Errorf("read registry.json: %w", err)
	}
	return ParseRegistry(raw)
}

func marshalRegistry(reg *Registry) ([]byte, error) {
	reg.Schema = SchemaVersion
	if reg.Watches == nil {
		reg.Watches = make(map[string]*WatchRecord)
	}
	if reg.RecentTerminals == nil {
		reg.RecentTerminals = make([]*RecentTerminalRecord, 0)
	}
	chw := make(map[string]map[string]persistedCommentHighWater, len(reg.CommentHighWater))
	for wireID, perReviewer := range reg.CommentHighWater {
		if len(perReviewer) == 0 {
			continue
		}
		inner := make(map[string]persistedCommentHighWater, len(perReviewer))
		for name, mark := range perReviewer {
			inner[name] = persistedCommentHighWater{
				ExpectedHead:                mark.ExpectedHead,
				MaxSeenCommentCreatedAtUnix: mark.MaxSeenCommentCreatedAtUnix,
				MaxSeenFullDatabaseID:       mark.MaxSeenFullDatabaseID,
			}
		}
		chw[wireID] = inner
	}
	wire := persistedRegistry{
		Schema:           SchemaVersion,
		Watches:          reg.Watches,
		RecentTerminals:  reg.RecentTerminals,
		CommentHighWater: chw,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(wire); err != nil {
		return nil, fmt.Errorf("encode registry.json: %w", err)
	}
	return buf.Bytes(), nil
}

func validateRegistryForWrite(reg *Registry) error {
	if reg == nil {
		return fmt.Errorf("%w: nil registry", ErrInvalidRegistry)
	}
	if len(reg.Watches) > MaxConcurrentWatches {
		return ErrWatchCapacityFull
	}
	if len(reg.RecentTerminals) > MaxRecentTerminals {
		return fmt.Errorf("%w: recent_terminals exceeds %d", ErrInvalidRegistry, MaxRecentTerminals)
	}
	for wireID, w := range reg.Watches {
		if w == nil {
			return fmt.Errorf("%w: nil watch entry %q", ErrInvalidRegistry, wireID)
		}
		if err := validateWatchRecord(wireID, w); err != nil {
			return err
		}
	}
	seenTerm := make(map[string]struct{}, len(reg.RecentTerminals))
	for _, rt := range reg.RecentTerminals {
		if rt == nil {
			return fmt.Errorf("%w: nil recent terminal entry", ErrInvalidRegistry)
		}
		if err := validateRecentTerminal(rt); err != nil {
			return err
		}
		if _, dup := seenTerm[rt.WireID]; dup {
			return fmt.Errorf("%w: duplicate recent terminal wire_id %q", ErrInvalidRegistry, rt.WireID)
		}
		seenTerm[rt.WireID] = struct{}{}
	}
	for wireID, perRev := range reg.CommentHighWater {
		if len(perRev) == 0 {
			continue
		}
		if !isValidWireID(wireID) {
			return fmt.Errorf("%w: invalid comment_high_water wire_id %q", ErrInvalidRegistry, wireID)
		}
		for revName, mark := range perRev {
			if revName == "" {
				return fmt.Errorf("%w: empty reviewer name in comment_high_water[%q]", ErrInvalidRegistry, wireID)
			}
			if !isLowerHex40(mark.ExpectedHead) {
				return fmt.Errorf("%w: invalid comment_high_water expected_head on %q/%q", ErrInvalidRegistry, wireID, revName)
			}
		}
	}
	return nil
}

func validateWatchRecord(wireID string, w *WatchRecord) error {
	if _, err := ValidateWatchUID(w.WatchUID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	if w.Host != config.DefaultHost {
		return fmt.Errorf("%w: unsupported host %q", ErrInvalidRegistry, w.Host)
	}
	if w.RepoID == 0 || w.PR <= 0 || w.PR > math.MaxInt32 {
		return fmt.Errorf("%w: invalid repo_id or pr on %q", ErrInvalidRegistry, wireID)
	}
	if !isValidCanonicalRepo(w.CanonicalRepo) {
		return fmt.Errorf("%w: invalid canonical_repo %q on %q", ErrInvalidRegistry, w.CanonicalRepo, wireID)
	}
	if expected := WireID(w.RepoID, w.PR); wireID != expected {
		return fmt.Errorf("%w: wire_id key %q does not match %q", ErrInvalidRegistry, wireID, expected)
	}
	if !isLowerHex40(w.ExpectedHead) {
		return fmt.Errorf("%w: invalid expected_head on %q", ErrInvalidRegistry, wireID)
	}
	if w.ExpectedBase == "" {
		return fmt.Errorf("%w: empty expected_base on %q", ErrInvalidRegistry, wireID)
	}
	if w.Phase != eval.PhaseMerge && w.Phase != eval.PhaseReview {
		return fmt.Errorf("%w: invalid phase %q on %q", ErrInvalidRegistry, w.Phase, wireID)
	}
	if err := ValidateWorktree(w.Worktree); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	if err := ValidateWorkstream(w.Workstream); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	if w.ConsecutiveTransientErrors < 0 || w.ConsecutiveTransientErrors > math.MaxInt32 {
		return fmt.Errorf("%w: invalid consecutive_transient_errors on %q", ErrInvalidRegistry, wireID)
	}
	if w.StageBState.GreenObservationCount < 0 || w.StageBState.GreenObservationCount > math.MaxInt32 {
		return fmt.Errorf("%w: invalid green_observation_count on %q", ErrInvalidRegistry, wireID)
	}
	if w.ActiveNotice != nil {
		if err := validateActiveNotice(w.ActiveNotice); err != nil {
			return err
		}
	}
	if w.SavedPositive != nil {
		if w.SavedPositive.OutcomeKey == "" || !isValidEventID(w.SavedPositive.EventID) || w.SavedPositive.ExpiresAtUnix <= 0 {
			return fmt.Errorf("%w: invalid saved_positive on %q", ErrInvalidRegistry, wireID)
		}
	}
	return nil
}

func validateActiveNotice(n *ActiveNoticeRecord) error {
	if !isValidEventID(n.EventID) || n.Title == "" || n.ExpiresAtUnix <= 0 {
		return fmt.Errorf("%w: active_notice missing or invalid required fields", ErrInvalidRegistry)
	}
	if _, ok := externalwire.BehaviorFor(n.Kind, n.Urgency); !ok {
		return fmt.Errorf("%w: illegal active_notice pair (%q, %q)", ErrInvalidRegistry, n.Kind, n.Urgency)
	}
	if err := ValidateWorktree(n.Worktree); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	return nil
}

func validateRecentTerminal(rt *RecentTerminalRecord) error {
	if !isValidWireID(rt.WireID) || !isValidEventID(rt.EventID) || rt.Title == "" || rt.ExpiresAtUnix <= 0 {
		return fmt.Errorf("%w: recent_terminal missing or invalid required fields", ErrInvalidRegistry)
	}
	if _, ok := externalwire.BehaviorFor(rt.Kind, rt.Urgency); !ok {
		return fmt.Errorf("%w: illegal recent_terminal pair (%q, %q)", ErrInvalidRegistry, rt.Kind, rt.Urgency)
	}
	if err := ValidateWorktree(rt.Worktree); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	return nil
}

var (
	registryTopKeys = keySet("schema", "watches", "recent_terminals", "comment_high_water")
	watchKeys       = keySet(
		"watch_uid", "host", "repo_id", "canonical_repo", "pr",
		"expected_base", "expected_head", "phase", "worktree", "workstream",
		"head_first_seen_at", "last_verified_at_unix", "consecutive_transient_errors",
		"stage_b_state", "state_edge_seq", "last_settled_outcome_key",
		"saved_positive", "active_notice",
	)
	stageBKeys = keySet(
		"settled", "all_green_since", "green_observation_count",
		"expected_head", "policy_digest", "snapshot_fingerprint", "last_wall_unix",
	)
	savedPositiveKeys = keySet(
		"outcome_key", "event_id", "expires_at_unix",
		"policy_digest", "snapshot_fingerprint", "notified",
	)
	activeNoticeKeys = keySet(
		"event_id", "kind", "urgency", "title", "detail",
		"worktree", "url", "expires_at_unix", "notified",
	)
	recentTerminalKeys = keySet(
		"wire_id", "event_id", "kind", "urgency", "title", "detail",
		"worktree", "url", "expires_at_unix", "notified", "recorded_at_unix",
	)
	commentHWKeys = keySet(
		"expected_head", "max_seen_comment_created_at", "max_seen_full_database_id",
	)
)

// ParseRegistry strictly parses and validates a registry.json payload.
func ParseRegistry(data []byte) (*Registry, error) {
	root, err := strictjson.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRegistry, err)
	}
	obj, ok := root.Object()
	if !ok {
		return nil, fmt.Errorf("%w: root must be a JSON object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, registryTopKeys, "registry"); err != nil {
		return nil, err
	}
	schema, ok := obj["schema"].String()
	if !ok || schema != SchemaVersion {
		return nil, fmt.Errorf("%w: unsupported schema %q", ErrInvalidRegistry, schema)
	}

	reg := NewEmpty()
	if rawWatches, exists := obj["watches"]; exists && !rawWatches.IsNull() {
		wObj, ok := rawWatches.Object()
		if !ok {
			return nil, fmt.Errorf("%w: watches must be an object", ErrInvalidRegistry)
		}
		if len(wObj) > MaxConcurrentWatches {
			return nil, fmt.Errorf("%w: watches count %d exceeds %d", ErrInvalidRegistry, len(wObj), MaxConcurrentWatches)
		}
		for wireID, wVal := range wObj {
			rec, err := parseWatchRecord(wireID, wVal)
			if err != nil {
				return nil, err
			}
			reg.Watches[wireID] = rec
		}
	}

	if rawTerms, exists := obj["recent_terminals"]; exists && !rawTerms.IsNull() {
		arr, ok := rawTerms.Array()
		if !ok {
			return nil, fmt.Errorf("%w: recent_terminals must be an array", ErrInvalidRegistry)
		}
		if len(arr) > MaxRecentTerminals {
			return nil, fmt.Errorf("%w: recent_terminals count %d exceeds %d", ErrInvalidRegistry, len(arr), MaxRecentTerminals)
		}
		seen := make(map[string]struct{}, len(arr))
		for _, elem := range arr {
			rt, err := parseRecentTerminal(elem)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[rt.WireID]; dup {
				return nil, fmt.Errorf("%w: duplicate recent_terminal wire_id %q", ErrInvalidRegistry, rt.WireID)
			}
			seen[rt.WireID] = struct{}{}
			reg.RecentTerminals = append(reg.RecentTerminals, rt)
		}
	}

	if rawHW, exists := obj["comment_high_water"]; exists && !rawHW.IsNull() {
		hwObj, ok := rawHW.Object()
		if !ok {
			return nil, fmt.Errorf("%w: comment_high_water must be an object", ErrInvalidRegistry)
		}
		for wireID, perRevVal := range hwObj {
			if !isValidWireID(wireID) {
				return nil, fmt.Errorf("%w: invalid comment_high_water wire_id %q", ErrInvalidRegistry, wireID)
			}
			perRevObj, ok := perRevVal.Object()
			if !ok {
				return nil, fmt.Errorf("%w: comment_high_water[%q] must be an object", ErrInvalidRegistry, wireID)
			}
			inner := make(map[string]eval.CommentHighWater, len(perRevObj))
			for revName, markVal := range perRevObj {
				if revName == "" {
					return nil, fmt.Errorf("%w: empty reviewer name in comment_high_water[%q]", ErrInvalidRegistry, wireID)
				}
				mark, err := parseCommentHighWater(markVal)
				if err != nil {
					return nil, err
				}
				inner[revName] = mark
			}
			reg.CommentHighWater[wireID] = inner
		}
	}

	return reg, nil
}

func parseWatchRecord(wireID string, val strictjson.Value) (*WatchRecord, error) {
	obj, ok := val.Object()
	if !ok {
		return nil, fmt.Errorf("%w: watch %q must be an object", ErrInvalidRegistry, wireID)
	}
	if err := checkAllowedKeys(obj, watchKeys, "watch"); err != nil {
		return nil, err
	}

	uid, ok := obj["watch_uid"].String()
	if !ok {
		return nil, fmt.Errorf("%w: watch %q missing watch_uid", ErrInvalidRegistry, wireID)
	}
	uid, err := ValidateWatchUID(uid)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	host, ok := obj["host"].String()
	if !ok || host != config.DefaultHost {
		return nil, fmt.Errorf("%w: watch %q invalid host", ErrInvalidRegistry, wireID)
	}
	repoID, ok := parseJSONUint64(obj["repo_id"])
	if !ok || repoID == 0 {
		return nil, fmt.Errorf("%w: watch %q invalid repo_id", ErrInvalidRegistry, wireID)
	}
	canonicalRepo, ok := obj["canonical_repo"].String()
	if !ok || canonicalRepo == "" {
		return nil, fmt.Errorf("%w: watch %q missing canonical_repo", ErrInvalidRegistry, wireID)
	}
	pr64, ok := obj["pr"].Int64()
	if !ok || pr64 <= 0 || pr64 > math.MaxInt32 {
		return nil, fmt.Errorf("%w: watch %q invalid pr", ErrInvalidRegistry, wireID)
	}
	expectedBase, ok := obj["expected_base"].String()
	if !ok || expectedBase == "" {
		return nil, fmt.Errorf("%w: watch %q missing expected_base", ErrInvalidRegistry, wireID)
	}
	expectedHead, ok := obj["expected_head"].String()
	if !ok || !isLowerHex40(expectedHead) {
		return nil, fmt.Errorf("%w: watch %q invalid expected_head", ErrInvalidRegistry, wireID)
	}
	rawPhase, ok := obj["phase"].String()
	if !ok {
		return nil, fmt.Errorf("%w: watch %q missing phase", ErrInvalidRegistry, wireID)
	}
	worktree, err := optionalString(obj, "worktree")
	if err != nil {
		return nil, err
	}
	workstream, err := optionalString(obj, "workstream")
	if err != nil {
		return nil, err
	}
	headFirstSeen, err := optionalInt64(obj, "head_first_seen_at")
	if err != nil {
		return nil, err
	}
	lastVerified, err := optionalInt64(obj, "last_verified_at_unix")
	if err != nil {
		return nil, err
	}
	consecErrs, err := optionalInt64(obj, "consecutive_transient_errors")
	if err != nil || consecErrs < 0 || consecErrs > math.MaxInt32 {
		return nil, fmt.Errorf("%w: watch %q invalid consecutive_transient_errors", ErrInvalidRegistry, wireID)
	}
	var edgeSeq uint64
	if v, exists := obj["state_edge_seq"]; exists {
		seq, ok := parseJSONUint64(v)
		if !ok {
			return nil, fmt.Errorf("%w: watch %q invalid state_edge_seq", ErrInvalidRegistry, wireID)
		}
		edgeSeq = seq
	}
	lastKey, err := optionalString(obj, "last_settled_outcome_key")
	if err != nil {
		return nil, err
	}

	var stageB eval.StageBState
	if v, exists := obj["stage_b_state"]; exists && !v.IsNull() {
		stageB, err = parseStageBState(v)
		if err != nil {
			return nil, err
		}
	}

	var savedPos *SavedPositiveRecord
	if v, exists := obj["saved_positive"]; exists && !v.IsNull() {
		savedPos, err = parseSavedPositive(v)
		if err != nil {
			return nil, err
		}
	}

	var activeNotice *ActiveNoticeRecord
	if v, exists := obj["active_notice"]; exists && !v.IsNull() {
		activeNotice, err = parseActiveNotice(v)
		if err != nil {
			return nil, err
		}
	}

	rec := &WatchRecord{
		WatchUID:                   uid,
		Host:                       host,
		RepoID:                     repoID,
		CanonicalRepo:              canonicalRepo,
		PR:                         int(pr64),
		ExpectedBase:               expectedBase,
		ExpectedHead:               expectedHead,
		Phase:                      eval.Phase(rawPhase),
		Worktree:                   worktree,
		Workstream:                 workstream,
		HeadFirstSeenAtUnix:        headFirstSeen,
		LastVerifiedAtUnix:         lastVerified,
		ConsecutiveTransientErrors: int(consecErrs),
		StageBState:                stageB,
		StateEdgeSeq:               edgeSeq,
		LastSettledOutcomeKey:      lastKey,
		SavedPositive:              savedPos,
		ActiveNotice:               activeNotice,
	}
	if err := validateWatchRecord(wireID, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func parseStageBState(val strictjson.Value) (eval.StageBState, error) {
	obj, ok := val.Object()
	if !ok {
		return eval.StageBState{}, fmt.Errorf("%w: stage_b_state must be an object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, stageBKeys, "stage_b_state"); err != nil {
		return eval.StageBState{}, err
	}
	settled, err := optionalBool(obj, "settled")
	if err != nil {
		return eval.StageBState{}, err
	}
	var allGreenSince *int64
	if v, exists := obj["all_green_since"]; exists && !v.IsNull() {
		iv, ok := v.Int64()
		if !ok {
			return eval.StageBState{}, fmt.Errorf("%w: stage_b_state.all_green_since must be int64", ErrInvalidRegistry)
		}
		allGreenSince = &iv
	}
	obsCount, err := optionalInt64(obj, "green_observation_count")
	if err != nil || obsCount < 0 || obsCount > math.MaxInt32 {
		return eval.StageBState{}, fmt.Errorf("%w: invalid green_observation_count", ErrInvalidRegistry)
	}
	expectedHead, err := optionalString(obj, "expected_head")
	if err != nil {
		return eval.StageBState{}, err
	}
	policyDigest, err := optionalString(obj, "policy_digest")
	if err != nil {
		return eval.StageBState{}, err
	}
	fingerprint, err := optionalString(obj, "snapshot_fingerprint")
	if err != nil {
		return eval.StageBState{}, err
	}
	lastWall, err := optionalInt64(obj, "last_wall_unix")
	if err != nil {
		return eval.StageBState{}, err
	}
	return eval.StageBState{
		Settled:               settled,
		AllGreenSinceUnix:     allGreenSince,
		GreenObservationCount: int(obsCount),
		ExpectedHead:          expectedHead,
		PolicyDigest:          policyDigest,
		SnapshotFingerprint:   fingerprint,
		LastWallUnix:          lastWall,
	}, nil
}

func parseSavedPositive(val strictjson.Value) (*SavedPositiveRecord, error) {
	obj, ok := val.Object()
	if !ok {
		return nil, fmt.Errorf("%w: saved_positive must be an object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, savedPositiveKeys, "saved_positive"); err != nil {
		return nil, err
	}
	outcomeKey, ok := obj["outcome_key"].String()
	if !ok || outcomeKey == "" {
		return nil, fmt.Errorf("%w: saved_positive missing outcome_key", ErrInvalidRegistry)
	}
	eventID, ok := obj["event_id"].String()
	if !ok || !isValidEventID(eventID) {
		return nil, fmt.Errorf("%w: saved_positive invalid event_id", ErrInvalidRegistry)
	}
	expiresAt, ok := obj["expires_at_unix"].Int64()
	if !ok || expiresAt <= 0 {
		return nil, fmt.Errorf("%w: saved_positive invalid expires_at_unix", ErrInvalidRegistry)
	}
	policyDigest, ok := obj["policy_digest"].String()
	if !ok {
		return nil, fmt.Errorf("%w: saved_positive missing policy_digest", ErrInvalidRegistry)
	}
	fingerprint, ok := obj["snapshot_fingerprint"].String()
	if !ok {
		return nil, fmt.Errorf("%w: saved_positive missing snapshot_fingerprint", ErrInvalidRegistry)
	}
	notified, err := optionalBool(obj, "notified")
	if err != nil {
		return nil, err
	}
	return &SavedPositiveRecord{
		OutcomeKey:          outcomeKey,
		EventID:             eventID,
		ExpiresAtUnix:       expiresAt,
		PolicyDigest:        policyDigest,
		SnapshotFingerprint: fingerprint,
		Notified:            notified,
	}, nil
}

func parseActiveNotice(val strictjson.Value) (*ActiveNoticeRecord, error) {
	obj, ok := val.Object()
	if !ok {
		return nil, fmt.Errorf("%w: active_notice must be an object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, activeNoticeKeys, "active_notice"); err != nil {
		return nil, err
	}
	eventID, ok := obj["event_id"].String()
	if !ok || eventID == "" {
		return nil, fmt.Errorf("%w: active_notice missing event_id", ErrInvalidRegistry)
	}
	rawKind, ok := obj["kind"].String()
	if !ok {
		return nil, fmt.Errorf("%w: active_notice missing kind", ErrInvalidRegistry)
	}
	rawUrgency, ok := obj["urgency"].String()
	if !ok {
		return nil, fmt.Errorf("%w: active_notice missing urgency", ErrInvalidRegistry)
	}
	title, ok := obj["title"].String()
	if !ok || title == "" {
		return nil, fmt.Errorf("%w: active_notice missing title", ErrInvalidRegistry)
	}
	detail, err := optionalString(obj, "detail")
	if err != nil {
		return nil, err
	}
	worktree, err := optionalString(obj, "worktree")
	if err != nil {
		return nil, err
	}
	rawURL, err := optionalString(obj, "url")
	if err != nil {
		return nil, err
	}
	expiresAt, ok := obj["expires_at_unix"].Int64()
	if !ok || expiresAt <= 0 {
		return nil, fmt.Errorf("%w: active_notice invalid expires_at_unix", ErrInvalidRegistry)
	}
	notified, err := optionalBool(obj, "notified")
	if err != nil {
		return nil, err
	}
	rec := &ActiveNoticeRecord{
		EventID:       eventID,
		Kind:          externalwire.Kind(rawKind),
		Urgency:       externalwire.Urgency(rawUrgency),
		Title:         title,
		Detail:        detail,
		Worktree:      worktree,
		URL:           rawURL,
		ExpiresAtUnix: expiresAt,
		Notified:      notified,
	}
	if err := validateActiveNotice(rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func parseRecentTerminal(val strictjson.Value) (*RecentTerminalRecord, error) {
	obj, ok := val.Object()
	if !ok {
		return nil, fmt.Errorf("%w: recent_terminal must be an object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, recentTerminalKeys, "recent_terminal"); err != nil {
		return nil, err
	}
	wireID, ok := obj["wire_id"].String()
	if !ok || wireID == "" {
		return nil, fmt.Errorf("%w: recent_terminal missing wire_id", ErrInvalidRegistry)
	}
	eventID, ok := obj["event_id"].String()
	if !ok || eventID == "" {
		return nil, fmt.Errorf("%w: recent_terminal missing event_id", ErrInvalidRegistry)
	}
	rawKind, ok := obj["kind"].String()
	if !ok {
		return nil, fmt.Errorf("%w: recent_terminal missing kind", ErrInvalidRegistry)
	}
	rawUrgency, ok := obj["urgency"].String()
	if !ok {
		return nil, fmt.Errorf("%w: recent_terminal missing urgency", ErrInvalidRegistry)
	}
	title, ok := obj["title"].String()
	if !ok || title == "" {
		return nil, fmt.Errorf("%w: recent_terminal missing title", ErrInvalidRegistry)
	}
	detail, err := optionalString(obj, "detail")
	if err != nil {
		return nil, err
	}
	worktree, err := optionalString(obj, "worktree")
	if err != nil {
		return nil, err
	}
	rawURL, err := optionalString(obj, "url")
	if err != nil {
		return nil, err
	}
	expiresAt, ok := obj["expires_at_unix"].Int64()
	if !ok || expiresAt <= 0 {
		return nil, fmt.Errorf("%w: recent_terminal invalid expires_at_unix", ErrInvalidRegistry)
	}
	notified, err := optionalBool(obj, "notified")
	if err != nil {
		return nil, err
	}
	recordedAt, err := optionalInt64(obj, "recorded_at_unix")
	if err != nil {
		return nil, err
	}
	rec := &RecentTerminalRecord{
		WireID:         wireID,
		EventID:        eventID,
		Kind:           externalwire.Kind(rawKind),
		Urgency:        externalwire.Urgency(rawUrgency),
		Title:          title,
		Detail:         detail,
		Worktree:       worktree,
		URL:            rawURL,
		ExpiresAtUnix:  expiresAt,
		Notified:       notified,
		RecordedAtUnix: recordedAt,
	}
	if err := validateRecentTerminal(rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func parseCommentHighWater(val strictjson.Value) (eval.CommentHighWater, error) {
	obj, ok := val.Object()
	if !ok {
		return eval.CommentHighWater{}, fmt.Errorf("%w: comment_high_water entry must be an object", ErrInvalidRegistry)
	}
	if err := checkAllowedKeys(obj, commentHWKeys, "comment_high_water"); err != nil {
		return eval.CommentHighWater{}, err
	}
	head, ok := obj["expected_head"].String()
	if !ok || !isLowerHex40(head) {
		return eval.CommentHighWater{}, fmt.Errorf("%w: invalid comment_high_water expected_head", ErrInvalidRegistry)
	}
	createdAt, err := optionalInt64(obj, "max_seen_comment_created_at")
	if err != nil {
		return eval.CommentHighWater{}, err
	}
	maxID, ok := parseJSONUint64(obj["max_seen_full_database_id"])
	if !ok {
		return eval.CommentHighWater{}, fmt.Errorf("%w: invalid max_seen_full_database_id", ErrInvalidRegistry)
	}
	return eval.CommentHighWater{
		ExpectedHead:                head,
		MaxSeenCommentCreatedAtUnix: createdAt,
		MaxSeenFullDatabaseID:       maxID,
	}, nil
}

func openLockFile(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %w: %s", ErrInvalidRegistry, strictjson.ErrSymlink, filepath.Base(path))
		}
		return nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %w: %s", ErrInvalidRegistry, strictjson.ErrNotRegularFile, filepath.Base(path))
	}
	return f, nil
}

func openLockFileReadOnly(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %w: %s", ErrInvalidRegistry, strictjson.ErrSymlink, filepath.Base(path))
		}
		return nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %w: %s", ErrInvalidRegistry, strictjson.ErrNotRegularFile, filepath.Base(path))
	}
	return f, nil
}

func flockExclusive(fd int) error {
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func flockNonBlocking(fd int) error {
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func flockSharedNonBlocking(fd int) error {
	for {
		err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func atomicWriteFile(dir, pattern, target string, data []byte, perm os.FileMode) error {
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return strictjson.ErrSymlink
		}
		if !info.Mode().IsRegular() {
			return strictjson.ErrNotRegularFile
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false

	dirFD, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open directory for fsync: %w", err)
	}
	d := os.NewFile(uintptr(dirFD), dir)
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTSUP) {
		return fmt.Errorf("fsync directory: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close synced directory: %w", closeErr)
	}
	return nil
}

func isValidCanonicalRepo(slug string) bool {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 {
		return false
	}
	return isValidRepoPart(parts[0]) && isValidRepoPart(parts[1])
}

func isValidRepoPart(seg string) bool {
	if len(seg) < 1 || len(seg) > 100 || seg == "." || seg == ".." {
		return false
	}
	if !isASCIIAlnum(seg[0]) {
		return false
	}
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if !isASCIIAlnum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isValidWireID(s string) bool {
	if len(s) < 1 || len(s) > externalwire.MaxIDLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !isASCIIAlnum(b) && b != '.' && b != '_' && b != ':' && b != '/' && b != '#' && b != '-' {
			return false
		}
	}
	return true
}

func isValidEventID(s string) bool {
	if len(s) < 1 || len(s) > externalwire.MaxEventIDLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !isASCIIAlnum(b) && b != '.' && b != '_' && b != ':' && b != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func keySet(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func checkAllowedKeys(obj map[string]strictjson.Value, allowed map[string]struct{}, section string) error {
	for k := range obj {
		if _, ok := allowed[k]; !ok {
			return fmt.Errorf("%w: unknown field %q in %s", ErrInvalidRegistry, k, section)
		}
	}
	return nil
}

func optionalString(obj map[string]strictjson.Value, key string) (string, error) {
	v, exists := obj[key]
	if !exists {
		return "", nil
	}
	s, ok := v.String()
	if !ok {
		return "", fmt.Errorf("%w: field %q must be a string", ErrInvalidRegistry, key)
	}
	return s, nil
}

func optionalBool(obj map[string]strictjson.Value, key string) (bool, error) {
	v, exists := obj[key]
	if !exists {
		return false, nil
	}
	b, ok := v.Bool()
	if !ok {
		return false, fmt.Errorf("%w: field %q must be a boolean", ErrInvalidRegistry, key)
	}
	return b, nil
}

func optionalInt64(obj map[string]strictjson.Value, key string) (int64, error) {
	v, exists := obj[key]
	if !exists {
		return 0, nil
	}
	iv, ok := v.Int64()
	if !ok {
		return 0, fmt.Errorf("%w: field %q must be an integer", ErrInvalidRegistry, key)
	}
	return iv, nil
}

func parseJSONUint64(v strictjson.Value) (uint64, bool) {
	raw, ok := v.RawNumber()
	if !ok || raw == "" || strings.ContainsAny(raw, "-.eE") {
		return 0, false
	}
	u, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return u, true
}

func isLowerHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}
