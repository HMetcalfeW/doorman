package sweep

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/registry"
)

const (
	// PositiveFreshnessMaxAgeSeconds bounds how long a settled positive notice
	// may remain projected without fresh GitHub verification.
	PositiveFreshnessMaxAgeSeconds = int64(600)

	TTLReadyToMerge        = int64(6 * 3600)
	TTLReviewPassed        = int64(4 * 3600)
	TTLChangesRequested    = int64(6 * 3600)
	TTLCIFailed            = int64(6 * 3600)
	TTLConflict            = int64(6 * 3600)
	TTLNeedsUpdate         = int64(4 * 3600)
	TTLMerged              = int64(2 * 3600)
	TTLMergedDifferentHead = int64(4 * 3600)
	TTLClosed              = int64(1 * 3600)
	TTLStaleHead           = int64(4 * 3600)
	TTLIncompleteSnapshot  = int64(2 * 3600)
	TTLPolicyBlocked       = int64(4 * 3600)
	TTLQueuedForMerge      = int64(2 * 3600)
	TTLBlockedHumanGate    = int64(4 * 3600)
	TTLAwaitingMergeSignal = int64(4 * 3600)
)

// TransmittedNotice identifies one notice included in a projected snapshot so
// ACK commit updates only the exact (wire_id, event_id) pairs sent on the wire.
type TransmittedNotice struct {
	WireID     string
	EventID    string
	IsTerminal bool
}

// ProjectedSnapshot holds the wire-bounded bellhop.external.v1 snapshot frame,
// its encoded UTF-8 JSON bytes, transmitted identities, and any recent terminals
// retired due to snapshot capacity, expiry, or live-watch supersession.
type ProjectedSnapshot struct {
	Frame            externalwire.Frame
	Encoded          []byte
	Transmitted      []TransmittedNotice
	RetiredTerminals []string
}

type projectionItem struct {
	wireID     string
	eventID    string
	isTerminal bool
	priority   int
	recordedAt int64
	notice     externalwire.Notice
}

// IsPositiveKind reports whether kind represents a settled green outcome gated
// by Stage-B settlement and verification freshness.
func IsPositiveKind(kind externalwire.Kind) bool {
	return kind == externalwire.KindReadyToMerge || kind == externalwire.KindReviewPassed
}

// BuildSnapshot deterministically projects reg into a bellhop.external.v1
// snapshot strictly bounded to <= 12 notices and <= 16,384 UTF-8 bytes.
func BuildSnapshot(reg *registry.Registry, nowUnix int64) (ProjectedSnapshot, error) {
	if reg == nil {
		reg = &registry.Registry{}
	}

	liveWireIDs := make(map[string]struct{}, len(reg.Watches))
	liveItems := make([]projectionItem, 0, len(reg.Watches))
	for wireID, w := range reg.Watches {
		if w == nil {
			continue
		}
		liveWireIDs[wireID] = struct{}{}
		if !isWatchNoticeEligible(w, nowUnix) {
			continue
		}
		an := w.ActiveNotice
		notice := sanitizeNotice(wireID, an.EventID, an.Kind, an.Urgency, an.Title, an.Detail, an.Worktree, an.URL, an.ExpiresAtUnix, an.Notified, nowUnix, fmt.Sprintf("PR #%d update", w.PR))
		liveItems = append(liveItems, projectionItem{
			wireID:     wireID,
			eventID:    an.EventID,
			isTerminal: false,
			priority:   noticePriorityRank(an.Kind, an.Urgency),
			notice:     notice,
		})
	}

	sort.Slice(liveItems, func(i, j int) bool {
		if liveItems[i].priority != liveItems[j].priority {
			return liveItems[i].priority < liveItems[j].priority
		}
		return liveItems[i].wireID < liveItems[j].wireID
	})

	if len(liveItems) > externalwire.MaxNoticesPerSnapshot {
		liveItems = liveItems[:externalwire.MaxNoticesPerSnapshot]
	}

	var retired []string
	termCandidates := make([]projectionItem, 0, len(reg.RecentTerminals))
	for _, rt := range reg.RecentTerminals {
		if rt == nil {
			continue
		}
		// A live watch always supersedes any retained terminal on the same wire_id.
		if _, live := liveWireIDs[rt.WireID]; live {
			retired = append(retired, rt.WireID)
			continue
		}
		if nowUnix >= rt.ExpiresAtUnix {
			retired = append(retired, rt.WireID)
			continue
		}
		notice := sanitizeNotice(rt.WireID, rt.EventID, rt.Kind, rt.Urgency, rt.Title, rt.Detail, rt.Worktree, rt.URL, rt.ExpiresAtUnix, rt.Notified, nowUnix, "PR update")
		termCandidates = append(termCandidates, projectionItem{
			wireID:     rt.WireID,
			eventID:    rt.EventID,
			isTerminal: true,
			recordedAt: rt.RecordedAtUnix,
			notice:     notice,
		})
	}

	// Fill remaining slots up to 12 from unexpired recent terminals, newest first.
	sort.SliceStable(termCandidates, func(i, j int) bool {
		if termCandidates[i].recordedAt != termCandidates[j].recordedAt {
			return termCandidates[i].recordedAt > termCandidates[j].recordedAt
		}
		if termCandidates[i].notice.ExpiresAtUnix != termCandidates[j].notice.ExpiresAtUnix {
			return termCandidates[i].notice.ExpiresAtUnix > termCandidates[j].notice.ExpiresAtUnix
		}
		return termCandidates[i].wireID < termCandidates[j].wireID
	})

	slotsLeft := externalwire.MaxNoticesPerSnapshot - len(liveItems)
	if slotsLeft < 0 {
		slotsLeft = 0
	}
	keptTerms := termCandidates
	if len(termCandidates) > slotsLeft {
		keptTerms = termCandidates[:slotsLeft]
		for _, dropped := range termCandidates[slotsLeft:] {
			retired = append(retired, dropped.wireID)
		}
	}

	items := make([]projectionItem, 0, len(liveItems)+len(keptTerms))
	items = append(items, liveItems...)
	items = append(items, keptTerms...)

	items, retired, err := fitFrameByteBudget(items, retired, externalwire.MaxFrameBytes)
	if err != nil {
		return ProjectedSnapshot{}, err
	}

	notices := make([]externalwire.Notice, len(items))
	transmitted := make([]TransmittedNotice, len(items))
	for i, it := range items {
		notices[i] = it.notice
		transmitted[i] = TransmittedNotice{
			WireID:     it.wireID,
			EventID:    it.eventID,
			IsTerminal: it.isTerminal,
		}
	}

	frame := externalwire.Frame{
		Kind:    externalwire.FrameKindSnapshot,
		Source:  SourceName,
		Notices: notices,
	}
	encoded, err := externalwire.EncodeFrame(frame)
	if err != nil {
		return ProjectedSnapshot{}, fmt.Errorf("encode snapshot frame: %w", err)
	}

	return ProjectedSnapshot{
		Frame:            frame,
		Encoded:          encoded,
		Transmitted:      transmitted,
		RetiredTerminals: dedupeStrings(retired),
	}, nil
}

// RetireTerminals removes any RecentTerminals entries matching retiredWireIDs.
func RetireTerminals(reg *registry.Registry, retiredWireIDs []string) {
	if reg == nil || len(retiredWireIDs) == 0 || len(reg.RecentTerminals) == 0 {
		return
	}
	drop := make(map[string]struct{}, len(retiredWireIDs))
	for _, id := range retiredWireIDs {
		drop[id] = struct{}{}
	}
	kept := make([]*registry.RecentTerminalRecord, 0, len(reg.RecentTerminals))
	for _, rt := range reg.RecentTerminals {
		if rt == nil {
			continue
		}
		if _, remove := drop[rt.WireID]; remove {
			continue
		}
		kept = append(kept, rt)
	}
	reg.RecentTerminals = kept
}

func isWatchNoticeEligible(w *registry.WatchRecord, nowUnix int64) bool {
	if w.ActiveNotice == nil {
		return false
	}
	if nowUnix >= w.ActiveNotice.ExpiresAtUnix {
		return false
	}
	if IsPositiveKind(w.ActiveNotice.Kind) {
		if !w.StageBState.Settled {
			return false
		}
		if w.LastVerifiedAtUnix <= 0 || nowUnix < w.LastVerifiedAtUnix {
			return false
		}
		if nowUnix-w.LastVerifiedAtUnix > PositiveFreshnessMaxAgeSeconds {
			return false
		}
	}
	return true
}

func sanitizeNotice(
	wireID, eventID string,
	kind externalwire.Kind,
	urgency externalwire.Urgency,
	title, detail, worktree, rawURL string,
	expiresAtUnix int64,
	reconcile bool,
	nowUnix int64,
	fallbackTitle string,
) externalwire.Notice {
	cleanTitle := externalwire.Truncate(title, externalwire.MaxTitleScalars)
	if cleanTitle == "" {
		cleanTitle = externalwire.Truncate(fallbackTitle, externalwire.MaxTitleScalars)
	}
	if cleanTitle == "" {
		cleanTitle = "PR update"
	}
	cleanDetail := externalwire.Truncate(detail, externalwire.MaxDetailScalars)
	cleanWorktree := ""
	if worktree != "" && registry.ValidateWorktree(worktree) == nil {
		cleanWorktree = worktree
	}
	cleanURL := ""
	if rawURL != "" && externalwire.ValidatePublicPullOrIssue(rawURL) {
		cleanURL = rawURL
	}
	clampedExpiry := expiresAtUnix
	if clampedExpiry <= 0 {
		clampedExpiry = nowUnix + 60
	}
	if maxExpiry := nowUnix + externalwire.MaxTTLSeconds; clampedExpiry > maxExpiry {
		clampedExpiry = maxExpiry
	}

	return externalwire.Notice{
		ID:            wireID,
		EventID:       eventID,
		Kind:          kind,
		Urgency:       urgency,
		Title:         cleanTitle,
		Detail:        cleanDetail,
		Worktree:      cleanWorktree,
		URL:           cleanURL,
		ExpiresAtUnix: clampedExpiry,
		Reconcile:     reconcile,
	}
}

func fitFrameByteBudget(items []projectionItem, retired []string, maxBytes int) ([]projectionItem, []string, error) {
	size, err := measureSnapshotBytes(items)
	if err != nil {
		return nil, retired, err
	}
	if size <= maxBytes {
		return items, retired, nil
	}

	// Trim optional detail fields first, starting from lower-priority items.
	for i := len(items) - 1; i >= 0 && size > maxBytes; i-- {
		if items[i].notice.Detail == "" {
			continue
		}
		items[i].notice.Detail = ""
		if size, err = measureSnapshotBytes(items); err != nil {
			return nil, retired, err
		}
	}

	// Next trim optional worktree fields on lower-priority items.
	for i := len(items) - 1; i >= 0 && size > maxBytes; i-- {
		if items[i].notice.Worktree == "" {
			continue
		}
		items[i].notice.Worktree = ""
		if size, err = measureSnapshotBytes(items); err != nil {
			return nil, retired, err
		}
	}

	// Finally drop oldest excess recent terminals and retire them.
	for len(items) > 0 && size > maxBytes && items[len(items)-1].isTerminal {
		dropped := items[len(items)-1]
		items = items[:len(items)-1]
		retired = append(retired, dropped.wireID)
		if size, err = measureSnapshotBytes(items); err != nil {
			return nil, retired, err
		}
	}

	return items, retired, nil
}

type rawSnapshotFrame struct {
	Kind    externalwire.FrameKind `json:"kind"`
	Notices []rawWireNotice        `json:"notices"`
	Schema  string                 `json:"schema"`
	Source  string                 `json:"source"`
}

type rawWireNotice struct {
	Detail        string               `json:"detail,omitempty"`
	EventID       string               `json:"event_id"`
	ExpiresAtUnix int64                `json:"expires_at_unix"`
	ID            string               `json:"id"`
	Kind          externalwire.Kind    `json:"kind"`
	Reconcile     bool                 `json:"reconcile,omitempty"`
	Title         string               `json:"title"`
	Urgency       externalwire.Urgency `json:"urgency"`
	URL           string               `json:"url,omitempty"`
	Worktree      string               `json:"worktree,omitempty"`
}

func measureSnapshotBytes(items []projectionItem) (int, error) {
	notices := make([]rawWireNotice, len(items))
	for i, it := range items {
		n := it.notice
		notices[i] = rawWireNotice{
			Detail:        n.Detail,
			EventID:       n.EventID,
			ExpiresAtUnix: n.ExpiresAtUnix,
			ID:            n.ID,
			Kind:          n.Kind,
			Reconcile:     n.Reconcile,
			Title:         n.Title,
			Urgency:       n.Urgency,
			URL:           n.URL,
			Worktree:      n.Worktree,
		}
	}
	payload := rawSnapshotFrame{
		Kind:    externalwire.FrameKindSnapshot,
		Notices: notices,
		Schema:  externalwire.SchemaVersion,
		Source:  SourceName,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return 0, err
	}
	return len(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})), nil
}

func noticePriorityRank(kind externalwire.Kind, urgency externalwire.Urgency) int {
	b, ok := externalwire.BehaviorFor(kind, urgency)
	if !ok {
		return 99
	}
	switch {
	case b.AlertEligible && urgency == externalwire.UrgencyError:
		return 0
	case b.AlertEligible && urgency == externalwire.UrgencyAttention:
		return 1
	case b.AlertEligible && urgency == externalwire.UrgencyDone:
		return 2
	case urgency == externalwire.UrgencyError:
		return 3
	case urgency == externalwire.UrgencyAttention:
		return 4
	default:
		return 5
	}
}

// CanonicalPRURL constructs a validated github.com PR URL locally from canonical fields.
func CanonicalPRURL(host, canonicalRepo string, pr int) string {
	if host != config.DefaultHost || pr <= 0 {
		return ""
	}
	candidate := "https://github.com/" + canonicalRepo + "/pull/" + strconv.Itoa(pr)
	if !externalwire.ValidatePublicPullOrIssue(candidate) {
		return ""
	}
	return candidate
}

// BuildNoticeTitle formats a concise, sanitized title for a PR notice.
func BuildNoticeTitle(pr int, kind externalwire.Kind, semantic eval.SemanticState) string {
	label := string(kind)
	switch kind {
	case externalwire.KindReadyToMerge:
		label = "ready to merge"
	case externalwire.KindReviewPassed:
		label = "review passed"
	case externalwire.KindChangesRequested:
		label = "changes requested"
	case externalwire.KindCIFailed:
		label = "checks failed"
	case externalwire.KindConflict:
		label = "merge conflict"
	case externalwire.KindNeedsUpdate:
		label = "branch behind"
	case externalwire.KindMerged:
		label = "merged"
	case externalwire.KindMergedDifferentHead:
		label = "merged (check head)"
	case externalwire.KindClosed:
		label = "closed"
	case externalwire.KindStaleHead:
		label = "head updated"
	case externalwire.KindIncompleteSnapshot:
		label = "incomplete snapshot"
	case externalwire.KindPolicyBlocked:
		label = "policy blocked"
	case externalwire.KindInfo:
		switch semantic {
		case eval.SemanticQueuedForMerge:
			label = "queued for merge"
		case eval.SemanticBlockedHumanGate:
			label = "awaiting review"
		case eval.SemanticAwaitingMergeSignal:
			label = "awaiting merge signal"
		default:
			label = "update"
		}
	}
	return externalwire.Truncate(fmt.Sprintf("PR #%d · %s", pr, label), externalwire.MaxTitleScalars)
}

// BuildNoticeDetail formats a body-free, sanitized detail line for a PR notice.
func BuildNoticeDetail(canonicalRepo string, stageA eval.StageAResult, reason string) string {
	parts := make([]string, 0, 3)
	if canonicalRepo != "" {
		parts = append(parts, canonicalRepo)
	}
	isTerminalSemantic := stageA.SemanticState == eval.SemanticMerged ||
		stageA.SemanticState == eval.SemanticMergedDifferentHead ||
		stageA.SemanticState == eval.SemanticClosed
	if reason != "" {
		parts = append(parts, reason)
	} else if len(stageA.BlockedBy) > 0 {
		parts = append(parts, stageA.BlockedBy[0])
	} else if stageA.Checks.Complete && !isTerminalSemantic {
		parts = append(parts, fmt.Sprintf("%d checks green · %d threads", stageA.Checks.Passed, stageA.UnresolvedThreads.Total))
	}
	return externalwire.Truncate(strings.Join(parts, " · "), externalwire.MaxDetailScalars)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
