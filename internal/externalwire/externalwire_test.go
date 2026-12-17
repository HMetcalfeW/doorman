package externalwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

func fixtureRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "testdata", "external-v1")
}

func readFixture(t *testing.T, rel string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtureRoot(t), rel))
	if err != nil {
		t.Fatalf("read fixture %s: %v", rel, err)
	}
	return raw
}

func decodeFixtureJSON[T any](t *testing.T, rel string) T {
	t.Helper()
	var dst T
	if err := json.Unmarshal(readFixture(t, rel), &dst); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", rel, err)
	}
	return dst
}

func TestCorpusSHA256SUMSIntegrity(t *testing.T) {
	t.Parallel()

	root := fixtureRoot(t)
	raw := readFixture(t, "SHA256SUMS")
	text := string(raw)
	if !strings.HasSuffix(text, "\n") {
		t.Fatalf("SHA256SUMS must end with newline")
	}

	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	listed := make([]string, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))

	for _, line := range lines {
		parts := strings.Split(line, "  ")
		if len(parts) != 2 {
			t.Fatalf("malformed SHA256SUMS line: %q", line)
		}
		wantDigest, relPath := parts[0], parts[1]
		if len(wantDigest) != 64 {
			t.Fatalf("unexpected digest length for %s: %q", relPath, wantDigest)
		}
		if _, dup := seen[relPath]; dup {
			t.Fatalf("duplicate SHA256SUMS entry: %s", relPath)
		}
		seen[relPath] = struct{}{}
		listed = append(listed, relPath)

		sum := sha256.Sum256(readFixture(t, relPath))
		gotDigest := hex.EncodeToString(sum[:])
		if gotDigest != wantDigest {
			t.Errorf("SHA-256 mismatch for %s: got %s, want %s", relPath, gotDigest, wantDigest)
		}
	}

	sortedListed := append([]string(nil), listed...)
	sort.Strings(sortedListed)
	if !reflect.DeepEqual(listed, sortedListed) {
		t.Errorf("SHA256SUMS entries are not sorted")
	}

	// Walk testdata/external-v1 to guarantee zero unlisted files exist.
	actual := make(map[string]struct{})
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "SHA256SUMS" {
			return nil
		}
		actual[rel] = struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("walk fixture corpus: %v", err)
	}
	if !reflect.DeepEqual(actual, seen) {
		t.Fatalf("corpus files mismatch SHA256SUMS: actual=%d listed=%d", len(actual), len(seen))
	}
	if len(actual) == 0 {
		t.Fatalf("corpus must not be empty")
	}
}

func TestUnicode151AllowlistParity(t *testing.T) {
	t.Parallel()

	type allowlistFixture struct {
		Version          string   `json:"version"`
		Categories       []string `json:"categories"`
		Extra            []rune   `json:"extra"`
		ExcludedProperty string   `json:"excluded_property"`
		ScalarCount      int      `json:"scalar_count"`
		Ranges           [][]rune `json:"ranges"`
	}

	fx := decodeFixtureJSON[allowlistFixture](t, "unicode-allowlist.json")
	if UnicodeVersion != "15.1.0" || fx.Version != UnicodeVersion {
		t.Fatalf("unicode version mismatch: const=%q fixture=%q", UnicodeVersion, fx.Version)
	}
	if !reflect.DeepEqual(fx.Categories, []string{"L", "M", "N", "P", "S"}) {
		t.Fatalf("unexpected categories: %v", fx.Categories)
	}
	if !reflect.DeepEqual(fx.Extra, []rune{0x20}) {
		t.Fatalf("unexpected extra: %v", fx.Extra)
	}
	if fx.ExcludedProperty != "Variation_Selector" {
		t.Fatalf("unexpected excluded property: %q", fx.ExcludedProperty)
	}
	if fx.ScalarCount != UnicodeScalarCount || UnicodeScalarCount != 149365 {
		t.Fatalf("scalar count mismatch: fixture=%d const=%d", fx.ScalarCount, UnicodeScalarCount)
	}

	gotRanges := AllowedRanges()
	if len(fx.Ranges) != 712 || len(gotRanges) != len(fx.Ranges) {
		t.Fatalf("range count mismatch: got=%d fixture=%d", len(gotRanges), len(fx.Ranges))
	}

	total := 0
	var prevEnd rune
	for i, pair := range fx.Ranges {
		if len(pair) != 2 {
			t.Fatalf("range %d invalid length %d", i, len(pair))
		}
		got := gotRanges[i]
		if got[0] != pair[0] || got[1] != pair[1] {
			t.Fatalf("range %d mismatch: got [%#x,%#x], want [%#x,%#x]", i, got[0], got[1], pair[0], pair[1])
		}
		if got[0] > got[1] {
			t.Fatalf("range %d inverted", i)
		}
		if i > 0 && got[0] <= prevEnd+1 {
			t.Fatalf("range %d not strictly sorted/coalesced", i)
		}
		prevEnd = got[1]
		total += int(got[1]-got[0]) + 1
	}
	if total != UnicodeScalarCount {
		t.Fatalf("computed scalar total = %d, want %d", total, UnicodeScalarCount)
	}

	// Verify boundary and disallowed scalars.
	allowed := []rune{0x0020, 0x007E, 0x00A1, 0x323AF}
	for _, r := range allowed {
		if !IsAllowed(r) {
			t.Errorf("expected U+%04X to be allowed", r)
		}
	}
	disallowed := []rune{
		-1, 0x0000, 0x0009, 0x000A, 0x000D, 0x001F, 0x007F, 0x0085, 0x00A0, 0x00AD,
		0x180B, 0x180D, 0x180F,
		0x200B, 0x200D, 0x200E, 0x2028, 0x2029, 0x202E, 0x2066, 0x2069,
		0xE000, 0xF8FF, 0xFE00, 0xFE0F,
		0x1C89, 0x1FA89, // Unassigned in Unicode 15.1.0, assigned in 16.0.
		0x323B0,
		0xE0001, 0xE0061, 0xE007F,
		0xE0100, 0xE01EF,
	}
	for _, r := range disallowed {
		if IsAllowed(r) {
			t.Errorf("expected U+%04X to be disallowed", r)
		}
	}
}

func TestSanitizerVectorsAndEdgeCases(t *testing.T) {
	t.Parallel()

	type filterVec struct {
		Name     string `json:"name"`
		Input    string `json:"input"`
		Expected string `json:"expected"`
	}
	type truncateVec struct {
		Name       string `json:"name"`
		Input      string `json:"input"`
		MaxScalars int    `json:"max_scalars"`
		Expected   string `json:"expected"`
	}
	type vectorsFixture struct {
		UnicodeVersion  string        `json:"unicode_version"`
		FilterVectors   []filterVec   `json:"filter_vectors"`
		TruncateVectors []truncateVec `json:"truncate_vectors"`
	}

	fx := decodeFixtureJSON[vectorsFixture](t, "sanitizer-vectors.json")
	if fx.UnicodeVersion != UnicodeVersion {
		t.Fatalf("unicode version mismatch: %q", fx.UnicodeVersion)
	}
	if len(fx.FilterVectors) == 0 || len(fx.TruncateVectors) == 0 {
		t.Fatalf("expected non-empty sanitizer vectors")
	}

	for _, vec := range fx.FilterVectors {
		got := Filter(vec.Input)
		if !reflect.DeepEqual([]rune(got), []rune(vec.Expected)) {
			t.Errorf("filter vector %q: got %q (%x), want %q (%x)", vec.Name, got, []rune(got), vec.Expected, []rune(vec.Expected))
		}
	}

	for _, vec := range fx.TruncateVectors {
		got := Truncate(vec.Input, vec.MaxScalars)
		if !reflect.DeepEqual([]rune(got), []rune(vec.Expected)) {
			t.Errorf("truncate vector %q: got %q, want %q", vec.Name, got, vec.Expected)
		}
	}

	// Incomplete escape prefixes remain intact in StripANSI; complete trailing escapes still strip.
	stripCases := []struct {
		in   string
		want string
	}{
		{"\x1b", "\x1b"},
		{"\x1b[", "\x1b["},
		{"\x1b]", "\x1b]"},
		{"\u009b31", "\u009b31"},
		{"\u009d0;unterminated", "\u009d0;unterminated"},
		{"\x1b]0;broken\x1b[31mred\x1b[0m", "\x1b]0;brokenred"},
		{"\u009d0;broken\u009b31mred\u009b0m", "\u009d0;brokenred"},
	}
	for _, tc := range stripCases {
		if got := StripANSI(tc.in); got != tc.want {
			t.Errorf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := Filter("\x1b]0;broken\x1b[31mred\x1b[0m"); got != "]0;brokenred" {
		t.Errorf("Filter broken ESC OSC = %q", got)
	}
	if got := Filter("\u009d0;broken\u009b31mred\u009b0m"); got != "0;brokenred" {
		t.Errorf("Filter broken C1 OSC = %q", got)
	}

	// Filter never truncates long inputs and drops invalid UTF-8 bytes.
	longInput := strings.Repeat("a", 500)
	if got := utf8.RuneCountInString(Filter(longInput)); got != 500 {
		t.Errorf("Filter truncated long input: got %d runes", got)
	}
	invalidUTF8 := string([]byte{'o', 'k', 0xFF, 0x80, '!'})
	if got := Filter(invalidUTF8); got != "ok!" {
		t.Errorf("Filter invalid UTF-8 = %q, want %q", got, "ok!")
	}
}

func TestWirePairsMetadataParity(t *testing.T) {
	t.Parallel()

	type limits struct {
		MaxFrameBytes          int   `json:"max_frame_bytes"`
		MaxAckBytes            int   `json:"max_ack_bytes"`
		MaxNoticesPerSnapshot  int   `json:"max_notices_per_snapshot"`
		MaxSources             int   `json:"max_sources"`
		MaxActiveNoticesGlobal int   `json:"max_active_notices_global"`
		MaxDismissedPerSource  int   `json:"max_dismissed_per_source"`
		MaxAlertedPerSource    int   `json:"max_alerted_per_source"`
		MaxTTLSeconds          int64 `json:"max_ttl_seconds"`
		MaxTitleScalars        int   `json:"max_title_scalars"`
		MaxDetailScalars       int   `json:"max_detail_scalars"`
		MaxWorktreeBytes       int   `json:"max_worktree_bytes"`
		MaxSourceLength        int   `json:"max_source_length"`
		MaxIDLength            int   `json:"max_id_length"`
		MaxEventIDLength       int   `json:"max_event_id_length"`
	}
	type legalPair struct {
		Kind                     string  `json:"kind"`
		Urgency                  string  `json:"urgency"`
		AlertEligible            bool    `json:"alert_eligible"`
		GentleChime              bool    `json:"gentle_chime"`
		ShowsNoticeMark          bool    `json:"shows_notice_mark"`
		NtfyMessage              *string `json:"ntfy_message"`
		NonActionableForEviction bool    `json:"non_actionable_for_eviction"`
	}
	type wirePairsFixture struct {
		Schema     string      `json:"schema"`
		Limits     limits      `json:"limits"`
		ErrorCodes []string    `json:"error_codes"`
		Kinds      []string    `json:"kinds"`
		Urgencies  []string    `json:"urgencies"`
		LegalPairs []legalPair `json:"legal_pairs"`
	}

	fx := decodeFixtureJSON[wirePairsFixture](t, "wire-pairs.json")
	if fx.Schema != SchemaVersion {
		t.Fatalf("schema mismatch: %q", fx.Schema)
	}
	if fx.Limits.MaxFrameBytes != MaxFrameBytes ||
		fx.Limits.MaxAckBytes != MaxAckBytes ||
		fx.Limits.MaxNoticesPerSnapshot != MaxNoticesPerSnapshot ||
		fx.Limits.MaxSources != MaxSources ||
		fx.Limits.MaxActiveNoticesGlobal != MaxActiveNoticesGlobal ||
		fx.Limits.MaxDismissedPerSource != MaxDismissedPerSource ||
		fx.Limits.MaxAlertedPerSource != MaxAlertedPerSource ||
		fx.Limits.MaxTTLSeconds != MaxTTLSeconds ||
		fx.Limits.MaxTitleScalars != MaxTitleScalars ||
		fx.Limits.MaxDetailScalars != MaxDetailScalars ||
		fx.Limits.MaxWorktreeBytes != MaxWorktreeBytes ||
		fx.Limits.MaxSourceLength != MaxSourceLength ||
		fx.Limits.MaxIDLength != MaxIDLength ||
		fx.Limits.MaxEventIDLength != MaxEventIDLength {
		t.Fatalf("limits mismatch against wire-pairs.json")
	}

	gotCodes := make([]string, len(AllErrorCodes()))
	for i, c := range AllErrorCodes() {
		gotCodes[i] = c.Error()
	}
	if !reflect.DeepEqual(gotCodes, fx.ErrorCodes) || len(gotCodes) != 13 {
		t.Fatalf("error codes mismatch: got %v, want %v", gotCodes, fx.ErrorCodes)
	}

	gotKinds := make([]string, len(AllKinds()))
	for i, k := range AllKinds() {
		gotKinds[i] = string(k)
	}
	if !reflect.DeepEqual(gotKinds, fx.Kinds) || len(gotKinds) != 13 {
		t.Fatalf("kinds mismatch: got %v, want %v", gotKinds, fx.Kinds)
	}

	gotUrgencies := make([]string, len(AllUrgencies()))
	for i, u := range AllUrgencies() {
		gotUrgencies[i] = string(u)
	}
	if !reflect.DeepEqual(gotUrgencies, fx.Urgencies) || len(gotUrgencies) != 3 {
		t.Fatalf("urgencies mismatch: got %v, want %v", gotUrgencies, fx.Urgencies)
	}

	pairs := LegalPairs()
	if len(fx.LegalPairs) != 15 || len(pairs) != 15 {
		t.Fatalf("legal pair count mismatch: got=%d fixture=%d", len(pairs), len(fx.LegalPairs))
	}

	legalSet := make(map[Pair]struct{}, 15)
	var nonActionable []string
	for i, item := range fx.LegalPairs {
		k := Kind(item.Kind)
		u := Urgency(item.Urgency)
		if pairs[i] != (Pair{Kind: k, Urgency: u}) {
			t.Fatalf("pair %d mismatch: got %v, want %s/%s", i, pairs[i], k, u)
		}
		b, ok := BehaviorFor(k, u)
		if !ok {
			t.Fatalf("missing behavior for %s/%s", k, u)
		}
		wantNtfy := ""
		if item.NtfyMessage != nil {
			wantNtfy = *item.NtfyMessage
		}
		if b.Kind != k || b.Urgency != u ||
			b.AlertEligible != item.AlertEligible ||
			b.GentleChime != item.GentleChime ||
			b.ShowsNoticeMark != item.ShowsNoticeMark ||
			b.NtfyMessage != wantNtfy ||
			b.IsNonActionableForEviction() != item.NonActionableForEviction {
			t.Errorf("behavior mismatch for %s/%s: got %+v", k, u, b)
		}

		notice := Notice{
			ID:            "id:1",
			EventID:       "evt_1",
			Kind:          k,
			Urgency:       u,
			Title:         "Notice",
			ExpiresAtUnix: 1766003600,
		}
		nb, ok := notice.Behavior()
		if !ok || nb != b || notice.IsNonActionableForEviction() != item.NonActionableForEviction {
			t.Errorf("Notice behavior helper mismatch for %s/%s", k, u)
		}
		if b.IsNonActionableForEviction() {
			nonActionable = append(nonActionable, string(k)+"/"+string(u))
		}
		legalSet[Pair{Kind: k, Urgency: u}] = struct{}{}
	}

	wantNonActionable := []string{"closed/done", "stale_head/done", "info/done"}
	if !reflect.DeepEqual(nonActionable, wantNonActionable) {
		t.Errorf("non-actionable pairs = %v, want %v", nonActionable, wantNonActionable)
	}

	// Verify all 24 illegal (kind, urgency) pairs are rejected.
	illegalCount := 0
	for _, k := range AllKinds() {
		for _, u := range AllUrgencies() {
			if _, ok := legalSet[Pair{Kind: k, Urgency: u}]; ok {
				continue
			}
			if _, ok := BehaviorFor(k, u); ok {
				t.Errorf("illegal pair %s/%s unexpectedly accepted", k, u)
			}
			illegalCount++
		}
	}
	if illegalCount != 24 {
		t.Fatalf("expected 24 illegal pairs, counted %d", illegalCount)
	}
}

func TestValidFramesDecodeAndRoundTrip(t *testing.T) {
	t.Parallel()

	type rootManifest struct {
		Schema           string   `json:"schema"`
		EffectiveNowUnix int64    `json:"effective_now_unix"`
		ValidFrames      []string `json:"valid_frames"`
		Acks             string   `json:"acks"`
		InvalidManifest  string   `json:"invalid_manifest"`
	}

	manifest := decodeFixtureJSON[rootManifest](t, "manifest.json")
	if manifest.Schema != SchemaVersion || manifest.EffectiveNowUnix != 1766000000 {
		t.Fatalf("unexpected manifest header: %+v", manifest)
	}
	if len(manifest.ValidFrames) != 7 {
		t.Fatalf("expected 7 valid frames, got %d", len(manifest.ValidFrames))
	}

	// Confirm no valid frame file in valid/ is omitted from manifest.json.
	entries, err := os.ReadDir(filepath.Join(fixtureRoot(t), "valid"))
	if err != nil {
		t.Fatalf("read valid/: %v", err)
	}
	var dirFiles []string
	for _, e := range entries {
		if e.Name() == "acks.json" {
			continue
		}
		dirFiles = append(dirFiles, "valid/"+e.Name())
	}
	sort.Strings(dirFiles)
	wantFiles := append([]string(nil), manifest.ValidFrames...)
	sort.Strings(wantFiles)
	if !reflect.DeepEqual(dirFiles, wantFiles) {
		t.Fatalf("valid/ files mismatch manifest: dir=%v manifest=%v", dirFiles, wantFiles)
	}

	observedPairs := make(map[Pair]struct{})
	for _, rel := range manifest.ValidFrames {
		raw := readFixture(t, rel)
		frame, err := DecodeFrame(raw, manifest.EffectiveNowUnix)
		if err != nil {
			t.Fatalf("DecodeFrame(%s) failed: %v", rel, err)
		}

		encoded, err := EncodeFrame(frame)
		if err != nil {
			t.Fatalf("EncodeFrame(%s) failed: %v", rel, err)
		}
		if len(encoded) > MaxFrameBytes {
			t.Errorf("EncodeFrame(%s) exceeded MaxFrameBytes: %d", rel, len(encoded))
		}
		if bytes.Contains(encoded, []byte(`\/`)) {
			t.Errorf("EncodeFrame(%s) escaped forward slash", rel)
		}
		roundTripped, err := DecodeFrame(encoded, manifest.EffectiveNowUnix)
		if err != nil {
			t.Fatalf("round-trip DecodeFrame(%s) failed: %v", rel, err)
		}
		if !reflect.DeepEqual(roundTripped, frame) {
			t.Errorf("round-trip mismatch for %s:\ngot:  %+v\nwant: %+v", rel, roundTripped, frame)
		}

		for _, n := range frame.Notices {
			observedPairs[Pair{Kind: n.Kind, Urgency: n.Urgency}] = struct{}{}
		}
	}
	if len(observedPairs) != 15 {
		t.Errorf("expected all 15 legal pairs exercised, got %d", len(observedPairs))
	}

	// Spot-check specific valid fixture semantics.
	now := manifest.EffectiveNowUnix
	ping, err := DecodeFrame(readFixture(t, "valid/ping.json"), now)
	if err != nil || ping.Kind != FrameKindPing || ping.Source != "gh_watch" {
		t.Fatalf("ping decode mismatch: %+v, err=%v", ping, err)
	}
	full, err := DecodeFrame(readFixture(t, "valid/snapshot-full.json"), now)
	if err != nil || len(full.Notices) != 3 {
		t.Fatalf("snapshot-full decode mismatch: %+v, err=%v", full, err)
	}
	if full.Notices[0].Title != "PR #42 ready to merge" ||
		full.Notices[0].Detail != "Line1 Line2" ||
		full.Notices[0].Worktree != "/work/app" ||
		full.Notices[0].URL != "https://github.com/owner/repo/pull/42" ||
		!full.Notices[0].Reconcile {
		t.Errorf("snapshot-full notice[0] mismatch: %+v", full.Notices[0])
	}
	if full.Notices[2].ExpiresAtUnix != now-1000 {
		t.Errorf("already-expired notice mismatch: %+v", full.Notices[2])
	}

	// Verify EncodeFrame unescaped HTML characters and negative EncodeFrame checks.
	htmlFrame := Frame{
		Kind:   FrameKindSnapshot,
		Source: "doorman",
		Notices: []Notice{{
			ID:            "n1",
			EventID:       "e1",
			Kind:          KindInfo,
			Urgency:       UrgencyDone,
			Title:         "A < B & C > D",
			URL:           "https://github.com/owner/repo/pull/1",
			ExpiresAtUnix: now + 60,
		}},
	}
	htmlEnc, err := EncodeFrame(htmlFrame)
	if err != nil {
		t.Fatalf("EncodeFrame HTML chars failed: %v", err)
	}
	if !bytes.Contains(htmlEnc, []byte("A < B & C > D")) {
		t.Errorf("EncodeFrame escaped HTML characters: %s", htmlEnc)
	}

	if _, err := EncodeFrame(Frame{Kind: FrameKindPing, Source: "BAD"}); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for bad source, got %v", err)
	}
	if _, err := EncodeFrame(Frame{Kind: FrameKindPing, Source: "ok", Notices: []Notice{{ID: "n"}}}); !errors.Is(err, ErrUnknownField) {
		t.Errorf("expected ErrUnknownField for ping with notices, got %v", err)
	}
	if _, err := EncodeFrame(Frame{Kind: FrameKind("other"), Source: "ok"}); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for unknown frame kind, got %v", err)
	}
	tooMany := make([]Notice, MaxNoticesPerSnapshot+1)
	if _, err := EncodeFrame(Frame{Kind: FrameKindSnapshot, Source: "ok", Notices: tooMany}); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for too many notices, got %v", err)
	}
	oversizeNotices := make([]Notice, 2)
	oversizeNotices[0] = Notice{ID: "n1", EventID: "e1", Kind: KindInfo, Urgency: UrgencyDone, Title: strings.Repeat("a", 10000), ExpiresAtUnix: now}
	oversizeNotices[1] = Notice{ID: "n2", EventID: "e2", Kind: KindInfo, Urgency: UrgencyDone, Title: strings.Repeat("b", 10000), ExpiresAtUnix: now}
	if _, err := EncodeFrame(Frame{Kind: FrameKindSnapshot, Source: "ok", Notices: oversizeNotices}); !errors.Is(err, ErrOversize) {
		t.Errorf("expected ErrOversize for oversize frame encode, got %v", err)
	}
}

func TestInvalidFramesExactErrorCodeAndCompleteness(t *testing.T) {
	t.Parallel()

	type invalidCase struct {
		File          string `json:"file"`
		ExpectedError string `json:"expected_error"`
	}
	type invalidManifest struct {
		EffectiveNowUnix int64         `json:"effective_now_unix"`
		Cases            []invalidCase `json:"cases"`
	}

	manifest := decodeFixtureJSON[invalidManifest](t, "invalid-manifest.json")
	if manifest.EffectiveNowUnix != 1766000000 {
		t.Fatalf("unexpected effective_now_unix: %d", manifest.EffectiveNowUnix)
	}
	if len(manifest.Cases) < 44 {
		t.Fatalf("unexpectedly small invalid manifest: %d", len(manifest.Cases))
	}

	entries, err := os.ReadDir(filepath.Join(fixtureRoot(t), "invalid"))
	if err != nil {
		t.Fatalf("read invalid/: %v", err)
	}
	var actualFiles []string
	for _, e := range entries {
		actualFiles = append(actualFiles, e.Name())
	}
	sort.Strings(actualFiles)

	listedFiles := make([]string, len(manifest.Cases))
	for i, c := range manifest.Cases {
		listedFiles[i] = c.File
	}
	sort.Strings(listedFiles)
	if !reflect.DeepEqual(actualFiles, listedFiles) {
		t.Fatalf("invalid/ files do not match invalid-manifest.json:\nactual=%v\nlisted=%v", actualFiles, listedFiles)
	}

	for _, c := range manifest.Cases {
		t.Run(c.File, func(t *testing.T) {
			t.Parallel()
			wantCode, ok := ParseErrorCode(c.ExpectedError)
			if !ok {
				t.Fatalf("unknown expected_error %q", c.ExpectedError)
			}
			raw := readFixture(t, filepath.Join("invalid", c.File))
			_, err := DecodeFrame(raw, manifest.EffectiveNowUnix)
			if !errors.Is(err, wantCode) {
				t.Errorf("invalid/%s: got err=%v, want %s", c.File, err, wantCode)
			}
		})
	}
}

func TestDecodeFrameEdgeCasesAndOverflowSafety(t *testing.T) {
	t.Parallel()

	const now int64 = 1766000000

	cases := []struct {
		name string
		raw  string
		now  int64
		want ErrorCode
	}{
		{"exponent_expiry", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","expires_at_unix":1e9}]}`, now, ErrInvalidSchema},
		{"overflow_expiry", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","expires_at_unix":99999999999999999999}]}`, now, ErrInvalidSchema},
		{"slash_event_id", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e/1","kind":"info","urgency":"done","title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"hash_event_id", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e#1","kind":"info","urgency":"done","title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"non_object_notice", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[123]}`, now, ErrInvalidSchema},
		{"non_string_kind", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":123,"urgency":"done","title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"non_string_urgency", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":true,"title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"missing_kind", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","urgency":"done","title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"worktree_non_string", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","worktree":1,"expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"url_non_string", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","url":1,"expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"ping_bad_source", `{"schema":"bellhop.external.v1","kind":"ping","source":"BAD"}`, now, ErrInvalidSchema},
		{"invalid_id_char", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"bad id","event_id":"e1","kind":"info","urgency":"done","title":"t","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"del_in_worktree", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","worktree":"/work/\u007f","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"c1_in_worktree", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","worktree":"/work/\u0085","expires_at_unix":1766003600}]}`, now, ErrInvalidSchema},
		{"negative_now_exceeds_ttl", `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"t","expires_at_unix":1}]}`, -100000, ErrInvalidExpiry},
		{"distinct_canon_equiv_unknown_keys", `{"schema":"bellhop.external.v1","kind":"ping","source":"gh_watch","e\u0301":1,"\u00e9":2}`, now, ErrUnknownField},
		{"kelvin_distinct_unknown_keys", `{"schema":"bellhop.external.v1","kind":"ping","source":"gh_watch","K":1,"\u212A":2}`, now, ErrUnknownField},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeFrame([]byte(tc.raw), tc.now)
			if !errors.Is(err, tc.want) {
				t.Errorf("got err=%v, want %s", err, tc.want)
			}
		})
	}

	// Overflow-safe TTL check near math.MaxInt64.
	nearMax := `{"schema":"bellhop.external.v1","kind":"snapshot","source":"a","notices":[{"id":"n1","event_id":"e1","kind":"info","urgency":"done","title":"ok \uD83D\uDE80","expires_at_unix":9223372036854775807}]}`
	decoded, err := DecodeFrame([]byte(nearMax), math.MaxInt64-10)
	if err != nil {
		t.Fatalf("near-MaxInt64 TTL failed: %v", err)
	}
	if len(decoded.Notices) != 1 || decoded.Notices[0].ExpiresAtUnix != math.MaxInt64 || decoded.Notices[0].Title != "ok 🚀" {
		t.Fatalf("unexpected decoded near-MaxInt64 notice: %+v", decoded.Notices)
	}
}

func TestFrameBufferChunkedAndOversize(t *testing.T) {
	t.Parallel()

	const now int64 = 1766000000
	fullRaw := readFixture(t, "valid/snapshot-full.json")
	wantFull, err := DecodeFrame(fullRaw, now)
	if err != nil {
		t.Fatalf("decode snapshot-full: %v", err)
	}

	var oneByte FrameBuffer
	for i := range fullRaw {
		if err := oneByte.Append(fullRaw[i : i+1]); err != nil {
			t.Fatalf("append byte %d: %v", i, err)
		}
	}
	if oneByte.ByteCount() != len(fullRaw) {
		t.Fatalf("ByteCount = %d, want %d", oneByte.ByteCount(), len(fullRaw))
	}
	gotFull, err := oneByte.Finish(now)
	if err != nil || !reflect.DeepEqual(gotFull, wantFull) {
		t.Fatalf("1-byte chunk decode mismatch: %v", err)
	}

	// Exact 16,384-byte frame delivered in irregular chunks, then byte 16,385 rejected.
	maxRaw := readFixture(t, "valid/snapshot-max-frame-bytes.json")
	if len(maxRaw) != MaxFrameBytes {
		t.Fatalf("max frame fixture length = %d", len(maxRaw))
	}
	var chunked FrameBuffer
	sizes := []int{1, 7, 256, 1023, 4096}
	for offset, step := 0, 0; offset < len(maxRaw); step++ {
		sz := sizes[step%len(sizes)]
		if offset+sz > len(maxRaw) {
			sz = len(maxRaw) - offset
		}
		if err := chunked.Append(maxRaw[offset : offset+sz]); err != nil {
			t.Fatalf("append chunk: %v", err)
		}
		offset += sz
	}
	if chunked.ByteCount() != MaxFrameBytes {
		t.Fatalf("ByteCount = %d, want %d", chunked.ByteCount(), MaxFrameBytes)
	}
	if err := chunked.Append([]byte{' '}); !errors.Is(err, ErrOversize) {
		t.Fatalf("expected ErrOversize on byte 16385, got %v", err)
	}
	if chunked.ByteCount() != MaxFrameBytes {
		t.Fatalf("buffer mutated after oversize error: %d", chunked.ByteCount())
	}
	if _, err := chunked.Finish(now); err != nil {
		t.Fatalf("finish after rejected oversize chunk failed: %v", err)
	}

	// Single oversize chunk leaves empty buffer untouched.
	var empty FrameBuffer
	if err := empty.Append(readFixture(t, "invalid/oversize.json")); !errors.Is(err, ErrOversize) {
		t.Fatalf("expected ErrOversize on oversize chunk, got %v", err)
	}
	if empty.ByteCount() != 0 {
		t.Fatalf("empty buffer mutated: %d", empty.ByteCount())
	}
	if _, err := empty.Finish(now); !errors.Is(err, ErrMalformedJSON) {
		t.Fatalf("expected ErrMalformedJSON on empty buffer finish, got %v", err)
	}
}

func TestAcksFixtureAndNegativeCases(t *testing.T) {
	t.Parallel()

	type ackEntry struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Accepted *int   `json:"accepted"`
		Error    string `json:"error"`
		WireLine string `json:"wire_line"`
	}
	type acksFixture struct {
		Acks []ackEntry `json:"acks"`
	}

	fx := decodeFixtureJSON[acksFixture](t, "valid/acks.json")
	if len(fx.Acks) < 3+len(AllErrorCodes()) {
		t.Fatalf("unexpected ack count: %d", len(fx.Acks))
	}

	for _, e := range fx.Acks {
		var want Ack
		switch e.Kind {
		case "ping_ok":
			want = PingOKAck()
		case "snapshot_ok":
			if e.Accepted == nil {
				t.Fatalf("missing accepted for %s", e.Name)
			}
			want = SnapshotOKAck(*e.Accepted)
		case "rejected":
			code, ok := ParseErrorCode(e.Error)
			if !ok {
				t.Fatalf("unknown ack error %q", e.Error)
			}
			want = RejectedAck(code)
		default:
			t.Fatalf("unknown ack kind %q", e.Kind)
		}

		wire := []byte(e.WireLine)
		got, err := DecodeAckLine(wire)
		if err != nil {
			t.Fatalf("DecodeAckLine(%s) failed: %v", e.Name, err)
		}
		if got != want {
			t.Errorf("DecodeAckLine(%s) = %+v, want %+v", e.Name, got, want)
		}
		encoded, err := got.EncodeLine()
		if err != nil || !bytes.Equal(encoded, wire) {
			t.Errorf("EncodeLine(%s) = %q (err=%v), want %q", e.Name, encoded, err, wire)
		}
	}

	// Negative DecodeAckLine cases.
	oversize := append([]byte(`{"ok":true}`+strings.Repeat(" ", 245)), '\n')
	if len(oversize) != MaxAckBytes+1 {
		t.Fatalf("bad oversize test length %d", len(oversize))
	}
	if _, err := DecodeAckLine(oversize); !errors.Is(err, ErrOversize) {
		t.Errorf("expected ErrOversize for 257-byte ack, got %v", err)
	}

	malformed := [][]byte{
		{},
		[]byte(`{"ok":true}`),
		[]byte("{\"ok\":\ntrue}\n"),
		[]byte("{\"ok\":true}\r\n"),
		[]byte("{\"ok\":\rtrue}\n"),
		[]byte("{\"ok\":true}\n\n"),
		[]byte("{\"ok\":true,\"ok\":true}\n"),
		[]byte("{\"ok\":true,\"\\u006fk\":true}\n"),
		append([]byte{0xEF, 0xBB, 0xBF}, []byte("{\"ok\":true}\n")...),
	}
	for _, line := range malformed {
		if _, err := DecodeAckLine(line); !errors.Is(err, ErrMalformedJSON) {
			t.Errorf("expected ErrMalformedJSON for %q, got %v", line, err)
		}
	}

	unknownField := []string{
		"{\"ok\":true,\"extra\":1}\n",
		"{\"ok\":true,\"error\":\"timeout\"}\n",
		"{\"ok\":false,\"error\":\"timeout\",\"accepted\":0}\n",
		"{\"ok\":true,\"e\\u0301\":1,\"\\u00e9\":2}\n",
		"{\"ok\":true,\"K\":1,\"\\u212A\":2}\n",
	}
	for _, line := range unknownField {
		if _, err := DecodeAckLine([]byte(line)); !errors.Is(err, ErrUnknownField) {
			t.Errorf("expected ErrUnknownField for %q, got %v", line, err)
		}
	}

	invalidSchema := []string{
		"[]\n",
		"{}\n",
		"{\"ok\":1}\n",
		"{\"ok\":true,\"accepted\":-1}\n",
		"{\"ok\":true,\"accepted\":13}\n",
		"{\"ok\":true,\"accepted\":1.0}\n",
		"{\"ok\":true,\"accepted\":true}\n",
		"{\"ok\":false}\n",
		"{\"ok\":false,\"error\":\"not_a_code\"}\n",
		"{\"ok\":false,\"error\":123}\n",
	}
	for _, line := range invalidSchema {
		if _, err := DecodeAckLine([]byte(line)); !errors.Is(err, ErrInvalidSchema) {
			t.Errorf("expected ErrInvalidSchema for %q, got %v", line, err)
		}
	}

	// Negative Ack.EncodeLine cases.
	if _, err := SnapshotOKAck(-1).EncodeLine(); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for negative accepted, got %v", err)
	}
	if _, err := SnapshotOKAck(MaxNoticesPerSnapshot + 1).EncodeLine(); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for accepted > MaxNoticesPerSnapshot, got %v", err)
	}
	if _, err := RejectedAck(ErrorCode("bogus")).EncodeLine(); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for bogus error code, got %v", err)
	}
	if _, err := (Ack{Kind: AckKind(99)}).EncodeLine(); !errors.Is(err, ErrInvalidSchema) {
		t.Errorf("expected ErrInvalidSchema for unknown AckKind, got %v", err)
	}
}

func TestValidatePublicPullOrIssue(t *testing.T) {
	t.Parallel()

	valid := []string{
		"https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/issues/42",
		"https://github.com/A/b/pull/999999999999999999",
		"https://github.com/owner.name_1-2/repo.name_3-4/issues/100",
		"https://github.com/" + strings.Repeat("a", 100) + "/" + strings.Repeat("b", 100) + "/pull/7",
	}
	for _, u := range valid {
		if !ValidatePublicPullOrIssue(u) {
			t.Errorf("expected valid URL %q", u)
		}
	}

	invalid := []string{
		"",
		"http://github.com/owner/repo/pull/1",
		"HTTPS://github.com/owner/repo/pull/1",
		"https://GitHub.com/owner/repo/pull/1",
		"https://api.github.com/owner/repo/pull/1",
		"https://github.com.evil.example/owner/repo/pull/1",
		"https://github.com:443/owner/repo/pull/1",
		"https://user@github.com/owner/repo/pull/1",
		"https://user:pass@github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/1/",
		"https://github.com/owner/repo/pull/1/files",
		"https://github.com/owner/repo/pull",
		"https://github.com//repo/pull/1",
		"https://github.com/owner//pull/1",
		"https://github.com/./repo/pull/1",
		"https://github.com/../repo/pull/1",
		"https://github.com/owner/../pull/1",
		"https://github.com/.owner/repo/pull/1",
		"https://github.com/owner/-repo/pull/1",
		"https://github.com/owner/repo/pull/0",
		"https://github.com/owner/repo/pull/01",
		"https://github.com/owner/repo/pull/1000000000000000000",
		"https://github.com/owner/repo/pull/-1",
		"https://github.com/owner/repo/pull/1a",
		"https://github.com/owner/repo/issue/1",
		"https://github.com/owner/repo/pulls/1",
		"https://github.com/owner/repo/commit/1",
		"https://github.com/owner/repo/PULL/1",
		"https://github.com/owner/repo/pull/1?w=1",
		"https://github.com/owner/repo/pull/1?",
		"https://github.com/owner/repo/pull/1#discussion_r1",
		"https://github.com/owner/repo/pull/1#",
		`https://github.com/owner\repo/pull/1`,
		"https://github.com/owner/repo/pull/%31",
		"https://github.com/%6fwner/repo/pull/1",
		" https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/1 ",
		"https://github.com/owner/repo/pull/1\n",
		"https://github.com/owner/repo/pull/1\x00",
		"https://github.com/" + strings.Repeat("a", 101) + "/repo/pull/1",
		"https://github.com/owner/" + strings.Repeat("b", 101) + "/pull/1",
		"https://github.com/\u043ewner/repo/pull/1",
	}
	for _, u := range invalid {
		if ValidatePublicPullOrIssue(u) {
			t.Errorf("expected invalid URL %q to be rejected", u)
		}
	}
}

func FuzzSanitizer(f *testing.F) {
	seeds := []string{
		"",
		"PR #42 ready to merge",
		"\x1b[31mCI failed\x1b[0m on main",
		"\x1b]8;;https://github.com/owner/repo/pull/1\x07PR #1\x1b]8;;\x07",
		"\x1b]0;Window Title\x1b\\PR ready",
		"\u009b1;31mRed\u009b0m",
		"\u009d0;hidden\u009cOK",
		"\u009d0;broken\u009b31mred\u009b0m",
		"a\u202eb\u2066c\u200bd\uFE0Fe\U000E0001f",
		"line1\r\nline2\tend",
		"確認 e\u0301 ✅",
		string([]byte{0xFF, 0x1B, '[', '3', '1', 0x80, 'm'}),
	}
	for _, s := range seeds {
		f.Add(s, 16)
	}

	f.Fuzz(func(t *testing.T, input string, maxScalars int) {
		filtered := Filter(input)
		if !utf8.ValidString(filtered) {
			t.Fatalf("Filter returned invalid UTF-8 for input %x", input)
		}
		for _, r := range filtered {
			if !IsAllowed(r) {
				t.Fatalf("Filter emitted disallowed scalar U+%04X", r)
			}
		}
		if Filter(filtered) != filtered {
			t.Fatalf("Filter is not idempotent for %q", filtered)
		}
		if StripANSI(filtered) != filtered {
			t.Fatalf("StripANSI modified already-filtered output %q", filtered)
		}

		truncated := Truncate(input, maxScalars)
		if !utf8.ValidString(truncated) {
			t.Fatalf("Truncate returned invalid UTF-8")
		}
		limit := maxScalars
		if limit < 0 {
			limit = 0
		}
		if got := utf8.RuneCountInString(truncated); got > limit {
			t.Fatalf("Truncate exceeded maxScalars: %d > %d", got, limit)
		}
		for _, r := range truncated {
			if !IsAllowed(r) {
				t.Fatalf("Truncate emitted disallowed scalar U+%04X", r)
			}
		}
	})
}
