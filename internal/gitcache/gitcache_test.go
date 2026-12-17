package gitcache

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
)

const (
	oidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oidB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oidC = "cccccccccccccccccccccccccccccccccccccccc"
)

func TestValidatePolicyEntryMode(t *testing.T) {
	t.Parallel()

	if err := ValidatePolicyEntryMode(ModeRegular); err != nil {
		t.Errorf("ModeRegular rejected: %v", err)
	}
	if err := ValidatePolicyEntryMode(ModeExecutable); err != nil {
		t.Errorf("ModeExecutable rejected: %v", err)
	}
	if ModeRegular != 33188 || ModeExecutable != 33261 || ModeSymlink != 40960 || ModeSubmodule != 57344 {
		t.Fatalf("unexpected mode constants")
	}

	for _, bad := range []int{0, ModeSymlink, ModeSubmodule, 0o040000, 0o100600} {
		if err := ValidatePolicyEntryMode(bad); !errors.Is(err, ErrUnsupportedPolicyEntryMode) {
			t.Errorf("mode 0%o: expected ErrUnsupportedPolicyEntryMode, got %v", bad, err)
		}
	}
}

func TestDecodeAndVerifyGitBlob(t *testing.T) {
	t.Parallel()

	// Empty blob has well-known Git SHA-1 e69de29bb2d1d6434b8b29ae775ad8c2e48c5391.
	const emptyBlobOID = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	if got := GitBlobOID(nil); got != emptyBlobOID {
		t.Fatalf("empty blob OID = %s, want %s", got, emptyBlobOID)
	}
	if raw, err := DecodeAndVerifyGitBlob(emptyBlobOID, "base64", "", DefaultMaxBlobBytes); err != nil || len(raw) != 0 {
		t.Fatalf("empty blob decode failed: len=%d err=%v", len(raw), err)
	}

	// Standard payload wrapped with CRLF and LF newlines as returned by GitHub REST API.
	payload := []byte(`{"schema":"doorman.config.v1","threads":{"outdated_policy":"block"}}`)
	expectedOID := GitBlobOID(payload)
	encoded := base64.StdEncoding.EncodeToString(payload)
	wrapped := encoded[:12] + "\r\n" + encoded[12:24] + "\n" + encoded[24:] + "\n"

	got, err := DecodeAndVerifyGitBlob(expectedOID, "base64", wrapped, len(payload))
	if err != nil {
		t.Fatalf("DecodeAndVerifyGitBlob valid failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decoded payload mismatch")
	}

	// Negative cases.
	if _, err := DecodeAndVerifyGitBlob("not-an-oid", "base64", encoded, 1024); !errors.Is(err, ErrInvalidOID) {
		t.Errorf("expected ErrInvalidOID, got %v", err)
	}
	if _, err := DecodeAndVerifyGitBlob(strings.ToUpper(expectedOID), "base64", encoded, 1024); !errors.Is(err, ErrInvalidOID) {
		t.Errorf("expected ErrInvalidOID for uppercase hex, got %v", err)
	}
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "base64", encoded, -1); err == nil {
		t.Errorf("expected error for negative maxBytes")
	}
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "utf-8", encoded, 1024); !errors.Is(err, ErrInvalidBlobEncoding) {
		t.Errorf("expected ErrInvalidBlobEncoding, got %v", err)
	}
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "base64", "!!!invalid!!!", 1024); err == nil {
		t.Errorf("expected error for malformed base64")
	}
	// Pre-decode bound and exact post-decode bound both reject oversize blobs.
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "base64", encoded, 1); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("expected ErrBlobTooLarge (pre-decode), got %v", err)
	}
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "base64", encoded, len(payload)-1); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("expected ErrBlobTooLarge (post-decode), got %v", err)
	}
	// Oversized CRLF-wrapped payload rejects immediately once non-CRLF bytes exceed maxEncoded.
	oversizeRaw := bytes.Repeat([]byte("a"), 256)
	oversizeEnc := base64.StdEncoding.EncodeToString(oversizeRaw)
	oversizeWrapped := oversizeEnc[:60] + "\r\n" + oversizeEnc[60:120] + "\n" + oversizeEnc[120:] + "\r\n"
	if _, err := DecodeAndVerifyGitBlob(GitBlobOID(oversizeRaw), "base64", oversizeWrapped, 64); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("expected ErrBlobTooLarge for oversized CRLF-wrapped payload, got %v", err)
	}
	// Newline-heavy input wrapping a valid small payload succeeds without over-allocating,
	// while newline-heavy input wrapping an oversized payload fails closed with ErrBlobTooLarge.
	newlinePad := strings.Repeat("\r\n", 1<<18)
	if raw, err := DecodeAndVerifyGitBlob(expectedOID, "base64", newlinePad+encoded+newlinePad, len(payload)); err != nil || !bytes.Equal(raw, payload) {
		t.Errorf("newline-heavy valid payload failed: len=%d err=%v", len(raw), err)
	}
	if _, err := DecodeAndVerifyGitBlob(expectedOID, "base64", newlinePad+encoded+newlinePad, 1); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("expected ErrBlobTooLarge for newline-heavy oversized payload, got %v", err)
	}
	// Zero-byte limit accepts CRLF-only empty blob and rejects any non-CRLF character.
	if raw, err := DecodeAndVerifyGitBlob(emptyBlobOID, "base64", "\r\n\n", 0); err != nil || len(raw) != 0 {
		t.Errorf("CRLF-only empty blob at maxBytes=0 failed: len=%d err=%v", len(raw), err)
	}
	if _, err := DecodeAndVerifyGitBlob(emptyBlobOID, "base64", "\nA\n", 0); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("expected ErrBlobTooLarge for non-empty payload at maxBytes=0, got %v", err)
	}
	if got := boundedEncodedLen(math.MaxInt); got != math.MaxInt {
		t.Errorf("boundedEncodedLen(math.MaxInt) = %d, want math.MaxInt", got)
	}
	if _, err := DecodeAndVerifyGitBlob(oidA, "base64", encoded, 1024); !errors.Is(err, ErrPolicyBlobOIDMismatch) {
		t.Errorf("expected ErrPolicyBlobOIDMismatch, got %v", err)
	}
}

func TestHeadModifiedConfig(t *testing.T) {
	t.Parallel()

	absent := TreeEntryState{}
	v1 := TreeEntryState{Present: true, OID: oidA, Mode: ModeRegular}
	v2 := TreeEntryState{Present: true, OID: oidB, Mode: ModeRegular}
	v3 := TreeEntryState{Present: true, OID: oidC, Mode: ModeRegular}

	cases := []struct {
		name      string
		base      TreeEntryState
		head      TreeEntryState
		mergeBase TreeEntryState
		want      bool
	}{
		{"unchanged_absent", absent, absent, absent, false},
		{"unchanged_present", v1, v1, v1, false},
		{"base_updated_only", v2, v1, v1, false},
		{"base_added_only", v1, absent, absent, false},
		{"head_updated_same_as_base", v2, v2, v1, false},
		{"head_modified_blob", v1, v2, v1, true},
		{"head_added_config", absent, v1, absent, true},
		{"head_deleted_config", v1, absent, v1, true},
		{"both_diverged_differently", v2, v3, v1, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := HeadModifiedConfig(tc.base, tc.head, tc.mergeBase); got != tc.want {
				t.Errorf("HeadModifiedConfig = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCacheOperationsImmutabilityAndConcurrency(t *testing.T) {
	t.Parallel()

	c := New()

	// Tree entries.
	tk := TreeKey{Host: "github.com", RepoID: 42, CommitOID: oidA}
	if _, ok := c.GetTree(tk); ok {
		t.Fatalf("expected cache miss on empty tree cache")
	}
	st := TreeEntryState{Present: true, OID: oidB, Mode: ModeRegular}
	if err := c.PutTree(tk, st); err != nil {
		t.Fatalf("PutTree failed: %v", err)
	}
	if err := c.PutTree(tk, st); err != nil {
		t.Fatalf("idempotent PutTree failed: %v", err)
	}
	if err := c.PutTree(tk, TreeEntryState{Present: false}); !errors.Is(err, ErrImmutableCacheConflict) {
		t.Errorf("expected ErrImmutableCacheConflict on tree overwrite, got %v", err)
	}
	if got, ok := c.GetTree(tk); !ok || got != st {
		t.Fatalf("GetTree = %+v (%v), want %+v", got, ok, st)
	}
	if err := c.PutTree(TreeKey{Host: "", RepoID: 42, CommitOID: oidA}, st); !errors.Is(err, ErrInvalidCacheKey) {
		t.Errorf("expected ErrInvalidCacheKey for empty host")
	}
	if err := c.PutTree(tk, TreeEntryState{Present: true, OID: "bad"}); !errors.Is(err, ErrInvalidOID) {
		t.Errorf("expected ErrInvalidOID for bad tree entry OID")
	}
	if err := c.PutTree(TreeKey{Host: "github.com", RepoID: 42, CommitOID: oidB}, TreeEntryState{Present: false, OID: oidA}); !errors.Is(err, ErrInvalidCacheKey) {
		t.Errorf("expected ErrInvalidCacheKey for absent entry with OID")
	}

	// Blobs with defensive copying.
	raw := []byte("hello world")
	blobOID := GitBlobOID(raw)
	bk := BlobKey{Host: "github.com", RepoID: 42, BlobOID: blobOID}
	if _, ok := c.GetBlob(bk); ok {
		t.Fatalf("expected cache miss on empty blob cache")
	}
	if err := c.PutBlob(bk, raw); err != nil {
		t.Fatalf("PutBlob failed: %v", err)
	}
	raw[0] = 'X' // Mutate caller buffer after PutBlob.
	gotBlob, ok := c.GetBlob(bk)
	if !ok || string(gotBlob) != "hello world" {
		t.Fatalf("cache was mutated by caller buffer: %q", gotBlob)
	}
	gotBlob[0] = 'Y' // Mutate returned buffer.
	gotBlob2, _ := c.GetBlob(bk)
	if string(gotBlob2) != "hello world" {
		t.Fatalf("cache was mutated via returned slice: %q", gotBlob2)
	}
	if err := c.PutBlob(bk, []byte("hello world")); err != nil {
		t.Fatalf("idempotent PutBlob failed: %v", err)
	}
	if err := c.PutBlob(bk, []byte("different")); !errors.Is(err, ErrPolicyBlobOIDMismatch) {
		t.Errorf("expected ErrPolicyBlobOIDMismatch, got %v", err)
	}
	if err := c.PutBlob(BlobKey{Host: "github.com", RepoID: 0, BlobOID: blobOID}, []byte("hello world")); !errors.Is(err, ErrInvalidCacheKey) {
		t.Errorf("expected ErrInvalidCacheKey for zero RepoID")
	}

	// Merge-base entries.
	mk := MergeBaseKey{Host: "github.com", RepoID: 42, BaseRefOID: oidA, ExpectedHead: oidB}
	if _, ok := c.GetMergeBase(mk); ok {
		t.Fatalf("expected cache miss on empty merge-base cache")
	}
	if err := c.PutMergeBase(mk, oidC); err != nil {
		t.Fatalf("PutMergeBase failed: %v", err)
	}
	if err := c.PutMergeBase(mk, oidC); err != nil {
		t.Fatalf("idempotent PutMergeBase failed: %v", err)
	}
	if err := c.PutMergeBase(mk, oidA); !errors.Is(err, ErrImmutableCacheConflict) {
		t.Errorf("expected ErrImmutableCacheConflict on merge-base overwrite, got %v", err)
	}
	if got, ok := c.GetMergeBase(mk); !ok || got != oidC {
		t.Fatalf("GetMergeBase = %q (%v), want %q", got, ok, oidC)
	}
	if err := c.PutMergeBase(MergeBaseKey{Host: "github.com", RepoID: 42, BaseRefOID: "bad", ExpectedHead: oidB}, oidC); !errors.Is(err, ErrInvalidCacheKey) {
		t.Errorf("expected ErrInvalidCacheKey for bad BaseRefOID")
	}
	if err := c.PutMergeBase(mk, "bad"); !errors.Is(err, ErrInvalidOID) {
		t.Errorf("expected ErrInvalidOID for bad mergeBaseOID")
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.PutTree(tk, st)
			_, _ = c.GetTree(tk)
			_ = c.PutBlob(bk, []byte("hello world"))
			_, _ = c.GetBlob(bk)
			_ = c.PutMergeBase(mk, oidC)
			_, _ = c.GetMergeBase(mk)
		}()
	}
	wg.Wait()
}
