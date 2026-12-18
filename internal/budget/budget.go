// Package budget persists monotonic GitHub rate-limit cooldown state and
// classifies HTTP and GraphQL responses without scanning GraphQL data payloads.
package budget

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	// SchemaVersion identifies the persisted budget file format.
	SchemaVersion = "doorman.budget.v1"
	// DefaultHost is the sole supported GitHub host.
	DefaultHost = "github.com"
	// DefaultSecondaryCooldownSeconds is used when a secondary rate limit carries no Retry-After.
	DefaultSecondaryCooldownSeconds = int64(60)
	// MaxPrimaryCooldownSeconds bounds primary rate-limit cooldown windows to 1 hour.
	MaxPrimaryCooldownSeconds = int64(3600)
	// MaxSecondaryCooldownSeconds bounds secondary/burst cooldown windows to 15 minutes.
	MaxSecondaryCooldownSeconds = int64(900)
	// MaxBudgetFileBytes bounds budget file reads.
	MaxBudgetFileBytes = 8192
	// MaxReasonLength caps persisted cooldown reason tokens.
	MaxReasonLength = 64
)

var (
	// ErrAuthOrNotFound indicates authentication, permission, or mandatory resource-not-found failure.
	ErrAuthOrNotFound = errors.New("github auth, permission, or resource not found")
	// ErrRateLimited indicates GitHub primary or secondary rate limiting.
	ErrRateLimited = errors.New("github rate limit active")
	// ErrTransient indicates a retryable transport or server error.
	ErrTransient = errors.New("github transient transport error")
	// ErrInvalidBudget indicates malformed or invalid budget store input or state.
	ErrInvalidBudget = errors.New("invalid budget state")
)

// Kind categorizes the outcome of classifying a fresh GitHub response.
type Kind int

const (
	KindOK Kind = iota
	KindRateLimited
	KindAuthOrNotFound
	KindTransient
)

// GraphQLError models one entry from a GraphQL response's top-level errors array.
type GraphQLError struct {
	Type    string
	Message string
	Path    []any
}

// ResponseSignal carries only transport metadata, REST error message (on HTTP >= 400),
// GraphQL top-level errors, and GraphQL rateLimit counters. GraphQL data payloads
// are never passed to or scanned by this package.
type ResponseSignal struct {
	StatusCode           int
	Headers              http.Header
	RESTMessage          string
	GraphQLErrors        []GraphQLError
	RateLimitRemaining   *int
	RateLimitResetAtUnix *int64
}

// Classification describes how a fresh GitHub response should be handled.
type Classification struct {
	Kind              Kind
	Reason            string
	NextAllowedAtUnix int64
	ProactiveCooldown bool
}

type persistedBudget struct {
	Schema            string `json:"schema"`
	Host              string `json:"host"`
	NextAllowedAtUnix int64  `json:"next_allowed_at_unix"`
	Reason            string `json:"reason"`
	UpdatedAtUnix     int64  `json:"updated_at_unix"`
}

var allowedBudgetKeys = map[string]struct{}{
	"schema":               {},
	"host":                 {},
	"next_allowed_at_unix": {},
	"reason":               {},
	"updated_at_unix":      {},
}

// ClassifyResponse classifies one fresh GitHub HTTP/GraphQL response strictly
// from HTTP status codes, rate-limit headers, REST error messages (HTTP >= 400),
// GraphQL top-level errors[], and explicit rateLimit counters.
func ClassifyResponse(sig ResponseSignal, nowUnix int64) Classification {
	switch {
	case sig.StatusCode == http.StatusUnauthorized:
		return Classification{Kind: KindAuthOrNotFound, Reason: "http_401_unauthorized"}

	case sig.StatusCode == http.StatusNotFound:
		return Classification{Kind: KindAuthOrNotFound, Reason: "http_404_not_found"}

	case sig.StatusCode == http.StatusTooManyRequests:
		return Classification{
			Kind:              KindRateLimited,
			Reason:            "http_429_secondary_rate_limit",
			NextAllowedAtUnix: computeCooldown(sig, nowUnix),
		}

	case sig.StatusCode == http.StatusForbidden:
		if isRemainingZero(sig) {
			return Classification{
				Kind:              KindRateLimited,
				Reason:            "http_403_primary_rate_limit",
				NextAllowedAtUnix: computePrimaryReset(sig, nowUnix),
			}
		}
		if next, ok := parseRetryAfter(sig.Headers, nowUnix, MaxSecondaryCooldownSeconds); ok {
			return Classification{
				Kind:              KindRateLimited,
				Reason:            "http_403_retry_after",
				NextAllowedAtUnix: next,
			}
		}
		if isRateLimitMessage(sig.RESTMessage) || hasGraphQLRateLimitError(sig.GraphQLErrors) {
			return Classification{
				Kind:              KindRateLimited,
				Reason:            "http_403_secondary_rate_limit",
				NextAllowedAtUnix: computeCooldown(sig, nowUnix),
			}
		}
		return Classification{Kind: KindAuthOrNotFound, Reason: "http_403_forbidden"}

	case sig.StatusCode >= 500 && sig.StatusCode <= 599:
		return Classification{Kind: KindTransient, Reason: fmt.Sprintf("http_%d", sig.StatusCode)}

	case sig.StatusCode >= 200 && sig.StatusCode <= 299:
		if hasExplicitGraphQLRateLimitType(sig.GraphQLErrors) {
			return Classification{
				Kind:              KindRateLimited,
				Reason:            "graphql_rate_limited",
				NextAllowedAtUnix: computeCooldown(sig, nowUnix),
			}
		}
		if authReason, ok := graphQLAuthOrNotFoundReason(sig.GraphQLErrors); ok {
			return Classification{Kind: KindAuthOrNotFound, Reason: authReason}
		}
		if hasUntypedGraphQLRateLimitMessage(sig.GraphQLErrors) {
			return Classification{
				Kind:              KindRateLimited,
				Reason:            "graphql_rate_limited",
				NextAllowedAtUnix: computeCooldown(sig, nowUnix),
			}
		}
		if len(sig.GraphQLErrors) > 0 {
			return Classification{Kind: KindTransient, Reason: "graphql_error"}
		}
		if isRemainingZero(sig) {
			return Classification{
				Kind:              KindOK,
				Reason:            "proactive_rate_limit_exhausted",
				NextAllowedAtUnix: computePrimaryReset(sig, nowUnix),
				ProactiveCooldown: true,
			}
		}
		return Classification{Kind: KindOK}

	default:
		return Classification{Kind: KindTransient, Reason: fmt.Sprintf("http_%d", sig.StatusCode)}
	}
}

// Store manages atomic, flock-serialized persistence of budget-github.com.json.
type Store struct {
	supportDir string
	host       string
	budgetPath string
	lockPath   string
}

// NewStore creates a Store targeting <supportDir>/budget-<host>.json.
func NewStore(supportDir, host string) (*Store, error) {
	if host != DefaultHost {
		return nil, fmt.Errorf("%w: unsupported host %q", ErrInvalidBudget, host)
	}
	if supportDir == "" || strings.ContainsRune(supportDir, 0) || !filepath.IsAbs(supportDir) {
		return nil, fmt.Errorf("%w: support directory must be an absolute path", ErrInvalidBudget)
	}
	clean := filepath.Clean(supportDir)
	return &Store{
		supportDir: clean,
		host:       host,
		budgetPath: filepath.Join(clean, "budget-"+host+".json"),
		lockPath:   filepath.Join(clean, "budget-"+host+".lock"),
	}, nil
}

// BudgetPath returns the absolute path of the persisted budget JSON file.
func (s *Store) BudgetPath() string { return s.budgetPath }

// CheckCooldown performs a strictly read-only check against the persisted budget
// file without creating or mutating any files on disk, clamping any stale far-future
// timestamp to nowUnix + MaxPrimaryCooldownSeconds. Corrupted JSON content is
// treated as inactive without mutating disk so the next RecordCooldown can heal it,
// while symlinks and non-regular files still fail closed.
func (s *Store) CheckCooldown(nowUnix int64) (nextAllowedAtUnix int64, active bool, err error) {
	state, exists, err := s.readBudgetFile()
	if err != nil {
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) {
			return 0, false, err
		}
		if errors.Is(err, ErrInvalidBudget) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if !exists {
		return 0, false, nil
	}
	next := state.NextAllowedAtUnix
	maxAllowed := saturatingAddSeconds(nowUnix, MaxPrimaryCooldownSeconds, MaxPrimaryCooldownSeconds)
	if next > maxAllowed {
		next = maxAllowed
	}
	return next, nowUnix < next, nil
}

// RecordResponse classifies a fresh GitHub response and, when rate-limited or
// proactively exhausted, monotonically persists next_allowed_at_unix under flock.
func (s *Store) RecordResponse(sig ResponseSignal, nowUnix int64) (Classification, error) {
	cls := ClassifyResponse(sig, nowUnix)
	if cls.NextAllowedAtUnix <= 0 {
		return cls, nil
	}
	merged, err := s.RecordCooldown(cls.NextAllowedAtUnix, cls.Reason, nowUnix)
	if err != nil {
		return cls, err
	}
	cls.NextAllowedAtUnix = merged
	return cls, nil
}

// RecordCooldown acquires an exclusive flock on budget-github.com.lock (opened
// with O_NOFOLLOW) and atomically writes bounded max(existing, computedUnix) to
// budget-github.com.json (0600). Corrupted existing JSON is overwritten cleanly.
func (s *Store) RecordCooldown(computedUnix int64, reason string, nowUnix int64) (int64, error) {
	if computedUnix <= 0 {
		return 0, fmt.Errorf("%w: computed cooldown timestamp must be positive", ErrInvalidBudget)
	}
	cleanReason := normalizeReason(reason)

	lockFile, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open budget lock: %w", err)
	}
	defer lockFile.Close()
	if info, statErr := lockFile.Stat(); statErr != nil || !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: budget lock is not a regular file", ErrInvalidBudget)
	}

	if err := flockExclusive(int(lockFile.Fd())); err != nil {
		return 0, fmt.Errorf("lock budget: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	existing, exists, err := s.readBudgetFile()
	if err != nil {
		// Refuse symlinks, non-regular targets, and I/O errors; self-heal corrupted JSON on overwrite.
		if errors.Is(err, strictjson.ErrNotRegularFile) || errors.Is(err, strictjson.ErrSymlink) || !errors.Is(err, ErrInvalidBudget) {
			return 0, err
		}
		exists = false
	}

	maxAllowed := saturatingAddSeconds(nowUnix, MaxPrimaryCooldownSeconds, MaxPrimaryCooldownSeconds)
	merged := computedUnix
	if merged > maxAllowed {
		merged = maxAllowed
	}
	finalReason := cleanReason
	if exists {
		existingBounded := existing.NextAllowedAtUnix
		if existingBounded > maxAllowed {
			existingBounded = maxAllowed
		}
		if existingBounded > merged {
			merged = existingBounded
			finalReason = normalizeReason(existing.Reason)
		}
	}

	state := persistedBudget{
		Schema:            SchemaVersion,
		Host:              s.host,
		NextAllowedAtUnix: merged,
		Reason:            finalReason,
		UpdatedAtUnix:     nowUnix,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(state); err != nil {
		return 0, err
	}

	if err := atomicWriteFile(s.supportDir, s.budgetPath, buf.Bytes(), 0o600); err != nil {
		return 0, err
	}
	return merged, nil
}

func (s *Store) readBudgetFile() (persistedBudget, bool, error) {
	raw, err := strictjson.ReadRegularFileBounded(s.budgetPath, MaxBudgetFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return persistedBudget{}, false, nil
		}
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) || errors.Is(err, strictjson.ErrFileTooLarge) {
			return persistedBudget{}, false, fmt.Errorf("%w: %w", ErrInvalidBudget, err)
		}
		return persistedBudget{}, false, fmt.Errorf("read budget file: %w", err)
	}
	val, err := strictjson.Parse(raw)
	if err != nil {
		return persistedBudget{}, false, fmt.Errorf("%w: %w", ErrInvalidBudget, err)
	}
	obj, ok := val.Object()
	if !ok {
		return persistedBudget{}, false, fmt.Errorf("%w: root must be a JSON object", ErrInvalidBudget)
	}
	for k := range obj {
		if _, allowed := allowedBudgetKeys[k]; !allowed {
			return persistedBudget{}, false, fmt.Errorf("%w: unknown field %q", ErrInvalidBudget, k)
		}
	}
	schema, ok := obj["schema"].String()
	if !ok || schema != SchemaVersion {
		return persistedBudget{}, false, fmt.Errorf("%w: invalid schema", ErrInvalidBudget)
	}
	host, ok := obj["host"].String()
	if !ok || host != s.host {
		return persistedBudget{}, false, fmt.Errorf("%w: mismatched host %q", ErrInvalidBudget, host)
	}
	nextAllowed, ok := obj["next_allowed_at_unix"].Int64()
	if !ok || nextAllowed < 0 {
		return persistedBudget{}, false, fmt.Errorf("%w: invalid next_allowed_at_unix", ErrInvalidBudget)
	}
	reason, ok := obj["reason"].String()
	if !ok {
		return persistedBudget{}, false, fmt.Errorf("%w: invalid reason", ErrInvalidBudget)
	}
	updatedAt, ok := obj["updated_at_unix"].Int64()
	if !ok {
		return persistedBudget{}, false, fmt.Errorf("%w: invalid updated_at_unix", ErrInvalidBudget)
	}
	return persistedBudget{
		Schema:            schema,
		Host:              host,
		NextAllowedAtUnix: nextAllowed,
		Reason:            reason,
		UpdatedAtUnix:     updatedAt,
	}, true, nil
}

func normalizeReason(reason string) string {
	if len(reason) == 0 || len(reason) > MaxReasonLength {
		return "rate_limited"
	}
	for i := 0; i < len(reason); i++ {
		b := reason[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_') {
			return "rate_limited"
		}
	}
	return reason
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

func atomicWriteFile(dir, target string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(dir, ".budget-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp budget file: %w", err)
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
		return fmt.Errorf("chmod temp budget file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp budget file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp budget file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp budget file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename budget file: %w", err)
	}
	cleanup = false

	d, err := os.Open(dir)
	if err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func isRemainingZero(sig ResponseSignal) bool {
	return (sig.RateLimitRemaining != nil && *sig.RateLimitRemaining <= 0) ||
		headerRateLimitRemainingZero(sig.Headers)
}

func headerRateLimitRemainingZero(h http.Header) bool {
	if h == nil {
		return false
	}
	raw := strings.TrimSpace(h.Get("X-RateLimit-Remaining"))
	if raw == "" {
		return false
	}
	v, err := strconv.Atoi(raw)
	return err == nil && v <= 0
}

func parseHeaderReset(h http.Header) (int64, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get("X-RateLimit-Reset"))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func saturatingAddSeconds(nowUnix, delta, maxDelta int64) int64 {
	if delta <= 0 {
		delta = DefaultSecondaryCooldownSeconds
	}
	if delta > maxDelta {
		delta = maxDelta
	}
	if nowUnix > math.MaxInt64-delta {
		return math.MaxInt64
	}
	return nowUnix + delta
}

func clampCooldown(targetUnix, nowUnix, maxDelta int64) int64 {
	if targetUnix <= nowUnix {
		return saturatingAddSeconds(nowUnix, DefaultSecondaryCooldownSeconds, maxDelta)
	}
	maxAllowed := saturatingAddSeconds(nowUnix, maxDelta, maxDelta)
	if targetUnix > maxAllowed {
		return maxAllowed
	}
	return targetUnix
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseRetryAfter(h http.Header, nowUnix, maxDelta int64) (int64, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return saturatingAddSeconds(nowUnix, secs, maxDelta), true
	} else if errors.Is(err, strconv.ErrRange) && isAllASCIIDigits(raw) {
		return saturatingAddSeconds(nowUnix, maxDelta, maxDelta), true
	}
	if ts, err := http.ParseTime(raw); err == nil {
		return clampCooldown(ts.UTC().Unix(), nowUnix, maxDelta), true
	}
	return saturatingAddSeconds(nowUnix, DefaultSecondaryCooldownSeconds, maxDelta), true
}

func computePrimaryReset(sig ResponseSignal, nowUnix int64) int64 {
	if sig.RateLimitResetAtUnix != nil && *sig.RateLimitResetAtUnix > nowUnix {
		return clampCooldown(*sig.RateLimitResetAtUnix, nowUnix, MaxPrimaryCooldownSeconds)
	}
	if resetUnix, ok := parseHeaderReset(sig.Headers); ok && resetUnix > nowUnix {
		return clampCooldown(resetUnix, nowUnix, MaxPrimaryCooldownSeconds)
	}
	return saturatingAddSeconds(nowUnix, DefaultSecondaryCooldownSeconds, MaxPrimaryCooldownSeconds)
}

func computeCooldown(sig ResponseSignal, nowUnix int64) int64 {
	if next, ok := parseRetryAfter(sig.Headers, nowUnix, MaxSecondaryCooldownSeconds); ok {
		return next
	}
	if isRemainingZero(sig) {
		return computePrimaryReset(sig, nowUnix)
	}
	return saturatingAddSeconds(nowUnix, DefaultSecondaryCooldownSeconds, MaxSecondaryCooldownSeconds)
}

func hasExplicitGraphQLRateLimitType(errs []GraphQLError) bool {
	for _, e := range errs {
		if strings.EqualFold(strings.TrimSpace(e.Type), "RATE_LIMITED") {
			return true
		}
	}
	return false
}

func hasUntypedGraphQLRateLimitMessage(errs []GraphQLError) bool {
	for _, e := range errs {
		t := strings.ToUpper(strings.TrimSpace(e.Type))
		switch t {
		case "FORBIDDEN", "INSUFFICIENT_SCOPES", "NOT_FOUND":
			continue
		}
		if isRateLimitMessage(e.Message) {
			return true
		}
	}
	return false
}

func hasGraphQLRateLimitError(errs []GraphQLError) bool {
	return hasExplicitGraphQLRateLimitType(errs) || hasUntypedGraphQLRateLimitMessage(errs)
}

func graphQLAuthOrNotFoundReason(errs []GraphQLError) (string, bool) {
	for _, e := range errs {
		switch strings.ToUpper(strings.TrimSpace(e.Type)) {
		case "FORBIDDEN":
			return "graphql_forbidden", true
		case "INSUFFICIENT_SCOPES":
			return "graphql_insufficient_scopes", true
		case "NOT_FOUND":
			return "graphql_not_found", true
		}
	}
	return "", false
}

func isRateLimitMessage(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"secondary rate limit",
		"api rate limit exceeded",
		"rate limit exceeded",
		"abuse detection",
		"too many requests",
		"submitted too quickly",
		"wait a few minutes before you try again",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// ParseResetTimestamp parses an RFC3339 GraphQL rateLimit.resetAt string.
func ParseResetTimestamp(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0, false
	}
	return ts.UTC().Unix(), true
}
