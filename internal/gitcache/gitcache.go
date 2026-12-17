// Package gitcache provides an immutable, concurrency-safe cache for raw Git
// tree entries, SHA-1-verified blobs, and merge-base OIDs.
package gitcache

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

const (
	// ModeRegular is the Git tree mode for a non-executable regular file (0100644).
	ModeRegular = 0o100644
	// ModeExecutable is the Git tree mode for an executable regular file (0100755).
	ModeExecutable = 0o100755
	// ModeSymlink is the Git tree mode for a symbolic link (0120000).
	ModeSymlink = 0o120000
	// ModeSubmodule is the Git tree mode for a gitlink/submodule entry (0160000).
	ModeSubmodule = 0o160000

	// DefaultMaxBlobBytes is the maximum permitted size of a decoded repository policy blob.
	DefaultMaxBlobBytes = 65536
)

var (
	// ErrUnsupportedPolicyEntryMode indicates a policy path had a non-regular Git tree mode.
	ErrUnsupportedPolicyEntryMode = errors.New("unsupported policy tree entry mode")
	// ErrPolicyBlobOIDMismatch indicates a decoded Git blob's SHA-1 did not match the expected OID.
	ErrPolicyBlobOIDMismatch = errors.New("git blob OID mismatch")
	// ErrInvalidOID indicates a malformed 40-character lowercase hex Git object ID.
	ErrInvalidOID = errors.New("invalid git OID")
	// ErrInvalidBlobEncoding indicates an unsupported blob content encoding.
	ErrInvalidBlobEncoding = errors.New("unsupported git blob encoding")
	// ErrBlobTooLarge indicates a Git blob exceeded the maximum byte limit.
	ErrBlobTooLarge = errors.New("git blob exceeds size limit")
	// ErrImmutableCacheConflict indicates an attempt to overwrite an immutable entry with a different value.
	ErrImmutableCacheConflict = errors.New("immutable git cache conflict")
	// ErrInvalidCacheKey indicates a cache key with missing host, repo ID, or invalid OID.
	ErrInvalidCacheKey = errors.New("invalid git cache key")
)

// TreeKey identifies the raw policy tree lookup for one commit in one repository.
type TreeKey struct {
	Host      string
	RepoID    uint64
	CommitOID string
}

// TreeEntryState records whether a policy file is present in a commit tree and
// its raw Git OID and entry mode when present.
type TreeEntryState struct {
	Present bool
	OID     string
	Mode    int
}

// BlobKey identifies one immutable Git blob in one repository.
type BlobKey struct {
	Host    string
	RepoID  uint64
	BlobOID string
}

// MergeBaseKey identifies the Git merge-base OID between a base commit and PR head.
type MergeBaseKey struct {
	Host         string
	RepoID       uint64
	BaseRefOID   string
	ExpectedHead string
}

// IsValidOID reports whether oid is a 40-character lowercase hexadecimal SHA-1 OID.
func IsValidOID(oid string) bool {
	if len(oid) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		b := oid[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

// ValidatePolicyEntryMode accepts only regular file modes (0100644 and 0100755)
// and rejects symlinks, submodules, and all other tree entry modes.
func ValidatePolicyEntryMode(mode int) error {
	if mode == ModeRegular || mode == ModeExecutable {
		return nil
	}
	return fmt.Errorf("%w: 0%o (%d)", ErrUnsupportedPolicyEntryMode, mode, mode)
}

// GitBlobOID computes the standard Git SHA-1 blob OID over raw bytes.
func GitBlobOID(raw []byte) string {
	h := sha1.New()
	h.Write([]byte("blob "))
	h.Write([]byte(strconv.Itoa(len(raw))))
	h.Write([]byte{0})
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// DecodeAndVerifyGitBlob decodes a GitHub base64 blob payload bounded to maxBytes
// and verifies that its Git blob SHA-1 matches expectedOID.
func DecodeAndVerifyGitBlob(expectedOID, encoding, b64Content string, maxBytes int) ([]byte, error) {
	if !IsValidOID(expectedOID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidOID, expectedOID)
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("negative maxBytes %d", maxBytes)
	}
	if encoding != "base64" {
		return nil, fmt.Errorf("%w: %q", ErrInvalidBlobEncoding, encoding)
	}

	maxEncoded := boundedEncodedLen(maxBytes)
	cleaned, err := stripCRLFBounded(b64Content, maxEncoded)
	if err != nil {
		return nil, err
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("decode base64 git blob: %w", err)
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrBlobTooLarge, len(raw), maxBytes)
	}
	actualOID := GitBlobOID(raw)
	if actualOID != expectedOID {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrPolicyBlobOIDMismatch, expectedOID, actualOID)
	}
	return raw, nil
}

func boundedEncodedLen(maxBytes int) int {
	const maxRawWithoutOverflow = (math.MaxInt/4)*3 - 2
	if maxBytes > maxRawWithoutOverflow {
		return math.MaxInt
	}
	return base64.StdEncoding.EncodedLen(maxBytes)
}

func stripCRLFBounded(s string, maxEncoded int) (string, error) {
	if !strings.ContainsAny(s, "\r\n") {
		if len(s) > maxEncoded {
			return "", fmt.Errorf("%w: encoded payload exceeds %d bytes", ErrBlobTooLarge, maxEncoded)
		}
		return s, nil
	}

	allocCap := len(s)
	if allocCap > maxEncoded {
		allocCap = maxEncoded
	}
	var b strings.Builder
	b.Grow(allocCap)
	for i := 0; i < len(s); i++ {
		if s[i] == '\r' || s[i] == '\n' {
			continue
		}
		if b.Len() >= maxEncoded {
			return "", fmt.Errorf("%w: encoded payload exceeds %d bytes", ErrBlobTooLarge, maxEncoded)
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

// HeadModifiedConfig reports whether the PR head modified the repository policy
// file relative to both the current base branch tip and the merge-base commit.
func HeadModifiedConfig(baseEntry, headEntry, mergeBaseEntry TreeEntryState) bool {
	return headEntry != baseEntry && headEntry != mergeBaseEntry
}

// Cache is a concurrency-safe store of immutable raw Git tree, blob, and
// merge-base evidence.
type Cache struct {
	mu         sync.RWMutex
	trees      map[TreeKey]TreeEntryState
	blobs      map[BlobKey][]byte
	mergeBases map[MergeBaseKey]string
}

// New constructs an empty Cache.
func New() *Cache {
	return &Cache{
		trees:      make(map[TreeKey]TreeEntryState),
		blobs:      make(map[BlobKey][]byte),
		mergeBases: make(map[MergeBaseKey]string),
	}
}

// GetTree looks up a cached tree entry state by TreeKey.
func (c *Cache) GetTree(k TreeKey) (TreeEntryState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.trees[k]
	return v, ok
}

// PutTree records an immutable tree entry state for k.
func (c *Cache) PutTree(k TreeKey, state TreeEntryState) error {
	if k.Host == "" || k.RepoID == 0 || !IsValidOID(k.CommitOID) {
		return ErrInvalidCacheKey
	}
	if state.Present {
		if !IsValidOID(state.OID) {
			return ErrInvalidOID
		}
	} else if state.OID != "" || state.Mode != 0 {
		return fmt.Errorf("%w: absent tree entry must have empty OID and zero mode", ErrInvalidCacheKey)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.trees[k]; exists {
		if existing != state {
			return ErrImmutableCacheConflict
		}
		return nil
	}
	c.trees[k] = state
	return nil
}

// GetBlob returns a defensive copy of the cached verified blob bytes for k.
func (c *Cache) GetBlob(k BlobKey) ([]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	raw, ok := c.blobs[k]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return cp, true
}

// PutBlob verifies that raw matches k.BlobOID and caches an immutable copy.
func (c *Cache) PutBlob(k BlobKey, raw []byte) error {
	if k.Host == "" || k.RepoID == 0 || !IsValidOID(k.BlobOID) {
		return ErrInvalidCacheKey
	}
	if GitBlobOID(raw) != k.BlobOID {
		return ErrPolicyBlobOIDMismatch
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.blobs[k]; exists {
		if !bytes.Equal(existing, raw) {
			return ErrImmutableCacheConflict
		}
		return nil
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	c.blobs[k] = cp
	return nil
}

// GetMergeBase looks up a cached merge-base commit OID for k.
func (c *Cache) GetMergeBase(k MergeBaseKey) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.mergeBases[k]
	return v, ok
}

// PutMergeBase validates and caches an immutable merge-base commit OID for k.
func (c *Cache) PutMergeBase(k MergeBaseKey, mergeBaseOID string) error {
	if k.Host == "" || k.RepoID == 0 || !IsValidOID(k.BaseRefOID) || !IsValidOID(k.ExpectedHead) {
		return ErrInvalidCacheKey
	}
	if !IsValidOID(mergeBaseOID) {
		return ErrInvalidOID
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.mergeBases[k]; exists {
		if existing != mergeBaseOID {
			return ErrImmutableCacheConflict
		}
		return nil
	}
	c.mergeBases[k] = mergeBaseOID
	return nil
}
