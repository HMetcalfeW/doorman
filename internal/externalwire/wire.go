package externalwire

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	SchemaVersion          = "bellhop.external.v1"
	MaxFrameBytes          = 16384
	MaxAckBytes            = 256
	MaxNoticesPerSnapshot  = 12
	MaxSources             = 8
	MaxActiveNoticesGlobal = 24
	MaxDismissedPerSource  = 256
	MaxAlertedPerSource    = 512
	MaxTTLSeconds          = int64(86400)
	MaxTitleScalars        = 64
	MaxDetailScalars       = 120
	MaxWorktreeBytes       = 1024
	MaxSourceLength        = 24
	MaxIDLength            = 200
	MaxEventIDLength       = 64
)

// Kind identifies the semantic kind of a bellhop.external.v1 notice.
type Kind string

const (
	KindReadyToMerge        Kind = "ready_to_merge"
	KindReviewPassed        Kind = "review_passed"
	KindChangesRequested    Kind = "changes_requested"
	KindCIFailed            Kind = "ci_failed"
	KindConflict            Kind = "conflict"
	KindNeedsUpdate         Kind = "needs_update"
	KindMerged              Kind = "merged"
	KindMergedDifferentHead Kind = "merged_different_head"
	KindClosed              Kind = "closed"
	KindStaleHead           Kind = "stale_head"
	KindIncompleteSnapshot  Kind = "incomplete_snapshot"
	KindPolicyBlocked       Kind = "policy_blocked"
	KindInfo                Kind = "info"
)

var allKinds = []Kind{
	KindReadyToMerge,
	KindReviewPassed,
	KindChangesRequested,
	KindCIFailed,
	KindConflict,
	KindNeedsUpdate,
	KindMerged,
	KindMergedDifferentHead,
	KindClosed,
	KindStaleHead,
	KindIncompleteSnapshot,
	KindPolicyBlocked,
	KindInfo,
}

// AllKinds returns a copy of all 13 wire notice kinds in canonical order.
func AllKinds() []Kind {
	out := make([]Kind, len(allKinds))
	copy(out, allKinds)
	return out
}

// Urgency identifies the urgency level of a bellhop.external.v1 notice.
type Urgency string

const (
	UrgencyDone      Urgency = "done"
	UrgencyAttention Urgency = "attention"
	UrgencyError     Urgency = "error"
)

var allUrgencies = []Urgency{
	UrgencyDone,
	UrgencyAttention,
	UrgencyError,
}

// AllUrgencies returns a copy of all 3 wire urgency levels in canonical order.
func AllUrgencies() []Urgency {
	out := make([]Urgency, len(allUrgencies))
	copy(out, allUrgencies)
	return out
}

// Pair is a (Kind, Urgency) tuple.
type Pair struct {
	Kind    Kind
	Urgency Urgency
}

// Behavior holds the frozen behavioral metadata for a legal (Kind, Urgency) pair.
type Behavior struct {
	Kind            Kind
	Urgency         Urgency
	AlertEligible   bool
	GentleChime     bool
	ShowsNoticeMark bool
	NtfyMessage     string
}

// IsNonActionableForEviction reports whether this pair may be evicted ahead of
// actionable notices when the global notice cap is reached.
func (b Behavior) IsNonActionableForEviction() bool {
	return b.Urgency == UrgencyDone && !b.AlertEligible
}

var legalBehaviors = []Behavior{
	{
		Kind:            KindReadyToMerge,
		Urgency:         UrgencyAttention,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · ready to merge",
	},
	{
		Kind:            KindReviewPassed,
		Urgency:         UrgencyDone,
		AlertEligible:   true,
		GentleChime:     true,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · review passed",
	},
	{
		Kind:            KindChangesRequested,
		Urgency:         UrgencyAttention,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · review feedback",
	},
	{
		Kind:            KindCIFailed,
		Urgency:         UrgencyError,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · checks failed",
	},
	{
		Kind:            KindConflict,
		Urgency:         UrgencyError,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · merge conflict",
	},
	{
		Kind:            KindNeedsUpdate,
		Urgency:         UrgencyAttention,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
	{
		Kind:            KindMerged,
		Urgency:         UrgencyDone,
		AlertEligible:   true,
		GentleChime:     true,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · merged",
	},
	{
		Kind:            KindMergedDifferentHead,
		Urgency:         UrgencyAttention,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "Local PR signal · merge needs review",
	},
	{
		Kind:            KindClosed,
		Urgency:         UrgencyDone,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: false,
		NtfyMessage:     "",
	},
	{
		Kind:            KindStaleHead,
		Urgency:         UrgencyDone,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
	{
		Kind:            KindIncompleteSnapshot,
		Urgency:         UrgencyError,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
	{
		Kind:            KindPolicyBlocked,
		Urgency:         UrgencyError,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
	{
		Kind:            KindInfo,
		Urgency:         UrgencyDone,
		AlertEligible:   false,
		GentleChime:     false,
		ShowsNoticeMark: false,
		NtfyMessage:     "",
	},
	{
		Kind:            KindInfo,
		Urgency:         UrgencyAttention,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
	{
		Kind:            KindInfo,
		Urgency:         UrgencyError,
		AlertEligible:   true,
		GentleChime:     false,
		ShowsNoticeMark: true,
		NtfyMessage:     "",
	},
}

var behaviorByPair = func() map[Pair]Behavior {
	m := make(map[Pair]Behavior, len(legalBehaviors))
	for _, b := range legalBehaviors {
		m[Pair{Kind: b.Kind, Urgency: b.Urgency}] = b
	}
	return m
}()

// LegalPairs returns the 15 legal (Kind, Urgency) pairs in canonical order.
func LegalPairs() []Pair {
	out := make([]Pair, len(legalBehaviors))
	for i, b := range legalBehaviors {
		out[i] = Pair{Kind: b.Kind, Urgency: b.Urgency}
	}
	return out
}

// BehaviorFor returns the frozen Behavior for (kind, urgency), or false if illegal.
func BehaviorFor(kind Kind, urgency Urgency) (Behavior, bool) {
	b, ok := behaviorByPair[Pair{Kind: kind, Urgency: urgency}]
	return b, ok
}

// ErrorCode is one of the 13 frozen ok:false error codes on the external wire.
type ErrorCode string

const (
	ErrRateLimited      ErrorCode = "rate_limited"
	ErrTimeout          ErrorCode = "timeout"
	ErrSourceLimit      ErrorCode = "source_limit"
	ErrStoreFull        ErrorCode = "store_full"
	ErrEventHistoryFull ErrorCode = "event_history_full"
	ErrDisabled         ErrorCode = "disabled"
	ErrUnknownField     ErrorCode = "unknown_field"
	ErrInvalidSchema    ErrorCode = "invalid_schema"
	ErrInvalidPair      ErrorCode = "invalid_pair"
	ErrInvalidURL       ErrorCode = "invalid_url"
	ErrInvalidExpiry    ErrorCode = "invalid_expiry"
	ErrOversize         ErrorCode = "oversize"
	ErrMalformedJSON    ErrorCode = "malformed_json"
)

// Error implements the error interface.
func (e ErrorCode) Error() string { return string(e) }

var allErrorCodes = []ErrorCode{
	ErrRateLimited,
	ErrTimeout,
	ErrSourceLimit,
	ErrStoreFull,
	ErrEventHistoryFull,
	ErrDisabled,
	ErrUnknownField,
	ErrInvalidSchema,
	ErrInvalidPair,
	ErrInvalidURL,
	ErrInvalidExpiry,
	ErrOversize,
	ErrMalformedJSON,
}

var validErrorCodeSet = func() map[ErrorCode]struct{} {
	m := make(map[ErrorCode]struct{}, len(allErrorCodes))
	for _, c := range allErrorCodes {
		m[c] = struct{}{}
	}
	return m
}()

// AllErrorCodes returns all 13 wire error codes in canonical order.
func AllErrorCodes() []ErrorCode {
	out := make([]ErrorCode, len(allErrorCodes))
	copy(out, allErrorCodes)
	return out
}

// ParseErrorCode parses a raw wire error code string.
func ParseErrorCode(raw string) (ErrorCode, bool) {
	c := ErrorCode(raw)
	_, ok := validErrorCodeSet[c]
	return c, ok
}

// Notice is a validated, sanitized notice item carried in a snapshot frame.
type Notice struct {
	ID            string
	EventID       string
	Kind          Kind
	Urgency       Urgency
	Title         string
	Detail        string
	Worktree      string
	URL           string
	ExpiresAtUnix int64
	Reconcile     bool
}

// Behavior returns the notice's frozen Behavior metadata, if legal.
func (n Notice) Behavior() (Behavior, bool) {
	return BehaviorFor(n.Kind, n.Urgency)
}

// IsNonActionableForEviction reports whether the notice is passive for eviction.
func (n Notice) IsNonActionableForEviction() bool {
	b, ok := n.Behavior()
	return ok && b.IsNonActionableForEviction()
}

// FrameKind identifies a bellhop.external.v1 request frame type.
type FrameKind string

const (
	FrameKindPing     FrameKind = "ping"
	FrameKindSnapshot FrameKind = "snapshot"
)

// Frame is a decoded bellhop.external.v1 request frame.
type Frame struct {
	Kind    FrameKind
	Source  string
	Notices []Notice
}

var allowedTopKeys = map[string]struct{}{
	"schema":  {},
	"kind":    {},
	"source":  {},
	"notices": {},
}

var allowedNoticeKeys = map[string]struct{}{
	"id":              {},
	"event_id":        {},
	"kind":            {},
	"urgency":         {},
	"title":           {},
	"detail":          {},
	"worktree":        {},
	"url":             {},
	"expires_at_unix": {},
	"reconcile":       {},
}

// DecodeFrame strictly decodes and validates a single bellhop.external.v1 frame
// with deterministic error precedence.
func DecodeFrame(data []byte, effectiveNowUnix int64) (Frame, error) {
	if len(data) > MaxFrameBytes {
		return Frame{}, ErrOversize
	}

	root, err := strictjson.Parse(data)
	if err != nil {
		return Frame{}, ErrMalformedJSON
	}
	top, ok := root.Object()
	if !ok {
		return Frame{}, ErrInvalidSchema
	}

	for key := range top {
		if _, allowed := allowedTopKeys[key]; !allowed {
			return Frame{}, ErrUnknownField
		}
	}

	schema, ok := top["schema"].String()
	if !ok || schema != SchemaVersion {
		return Frame{}, ErrInvalidSchema
	}
	rawKind, ok := top["kind"].String()
	if !ok || (rawKind != string(FrameKindPing) && rawKind != string(FrameKindSnapshot)) {
		return Frame{}, ErrInvalidSchema
	}

	if rawKind == string(FrameKindPing) {
		if _, hasNotices := top["notices"]; hasNotices {
			return Frame{}, ErrUnknownField
		}
		source, ok := top["source"].String()
		if !ok || !isValidSource(source) {
			return Frame{}, ErrInvalidSchema
		}
		return Frame{Kind: FrameKindPing, Source: source}, nil
	}

	source, ok := top["source"].String()
	if !ok || !isValidSource(source) {
		return Frame{}, ErrInvalidSchema
	}
	rawNotices, ok := top["notices"].Array()
	if !ok || len(rawNotices) > MaxNoticesPerSnapshot {
		return Frame{}, ErrInvalidSchema
	}

	seenIDs := make(map[string]struct{}, len(rawNotices))
	notices := make([]Notice, 0, len(rawNotices))
	for _, elem := range rawNotices {
		notice, err := decodeNotice(elem, effectiveNowUnix, seenIDs)
		if err != nil {
			return Frame{}, err
		}
		notices = append(notices, notice)
	}
	return Frame{Kind: FrameKindSnapshot, Source: source, Notices: notices}, nil
}

func decodeNotice(val strictjson.Value, effectiveNowUnix int64, seenIDs map[string]struct{}) (Notice, error) {
	obj, ok := val.Object()
	if !ok {
		return Notice{}, ErrInvalidSchema
	}
	for key := range obj {
		if _, allowed := allowedNoticeKeys[key]; !allowed {
			return Notice{}, ErrUnknownField
		}
	}

	id, okID := obj["id"].String()
	eventID, okEventID := obj["event_id"].String()
	rawKind, okKind := obj["kind"].String()
	rawUrgency, okUrgency := obj["urgency"].String()
	rawTitle, okTitle := obj["title"].String()
	expiresAtUnix, okExpiry := obj["expires_at_unix"].Int64()
	if !okID || !okEventID || !okKind || !okUrgency || !okTitle || !okExpiry {
		return Notice{}, ErrInvalidSchema
	}

	rawDetail, ok := optionalStringField(obj, "detail")
	if !ok {
		return Notice{}, ErrInvalidSchema
	}
	worktree, ok := optionalStringField(obj, "worktree")
	if !ok {
		return Notice{}, ErrInvalidSchema
	}
	rawURL, ok := optionalStringField(obj, "url")
	if !ok {
		return Notice{}, ErrInvalidSchema
	}
	reconcile, ok := optionalBoolField(obj, "reconcile")
	if !ok {
		return Notice{}, ErrInvalidSchema
	}

	if !isValidID(id) {
		return Notice{}, ErrInvalidSchema
	}
	if _, dup := seenIDs[id]; dup {
		return Notice{}, ErrInvalidSchema
	}
	seenIDs[id] = struct{}{}

	if !isValidEventID(eventID) {
		return Notice{}, ErrInvalidSchema
	}

	kind := Kind(rawKind)
	urgency := Urgency(rawUrgency)
	if _, legal := BehaviorFor(kind, urgency); !legal {
		return Notice{}, ErrInvalidPair
	}

	cleanTitle := Filter(rawTitle)
	titleScalars := utf8.RuneCountInString(cleanTitle)
	if titleScalars < 1 || titleScalars > MaxTitleScalars {
		return Notice{}, ErrInvalidSchema
	}

	cleanDetail := Filter(rawDetail)
	if utf8.RuneCountInString(cleanDetail) > MaxDetailScalars {
		return Notice{}, ErrInvalidSchema
	}

	if worktree != "" && !isValidWorktree(worktree) {
		return Notice{}, ErrInvalidSchema
	}

	if rawURL != "" && !ValidatePublicPullOrIssue(rawURL) {
		return Notice{}, ErrInvalidURL
	}

	if expiresAtUnix <= 0 {
		return Notice{}, ErrInvalidExpiry
	}
	if effectiveNowUnix <= math.MaxInt64-MaxTTLSeconds && expiresAtUnix > effectiveNowUnix+MaxTTLSeconds {
		return Notice{}, ErrInvalidExpiry
	}

	return Notice{
		ID:            id,
		EventID:       eventID,
		Kind:          kind,
		Urgency:       urgency,
		Title:         cleanTitle,
		Detail:        cleanDetail,
		Worktree:      worktree,
		URL:           rawURL,
		ExpiresAtUnix: expiresAtUnix,
		Reconcile:     reconcile,
	}, nil
}

func optionalStringField(obj map[string]strictjson.Value, key string) (string, bool) {
	v, exists := obj[key]
	if !exists {
		return "", true
	}
	return v.String()
}

func optionalBoolField(obj map[string]strictjson.Value, key string) (bool, bool) {
	v, exists := obj[key]
	if !exists {
		return false, true
	}
	return v.Bool()
}

type wirePingFrame struct {
	Kind   FrameKind `json:"kind"`
	Schema string    `json:"schema"`
	Source string    `json:"source"`
}

type wireSnapshotFrame struct {
	Kind    FrameKind    `json:"kind"`
	Notices []wireNotice `json:"notices"`
	Schema  string       `json:"schema"`
	Source  string       `json:"source"`
}

type wireNotice struct {
	Detail        string  `json:"detail,omitempty"`
	EventID       string  `json:"event_id"`
	ExpiresAtUnix int64   `json:"expires_at_unix"`
	ID            string  `json:"id"`
	Kind          Kind    `json:"kind"`
	Reconcile     bool    `json:"reconcile,omitempty"`
	Title         string  `json:"title"`
	Urgency       Urgency `json:"urgency"`
	URL           string  `json:"url,omitempty"`
	Worktree      string  `json:"worktree,omitempty"`
}

// EncodeFrame deterministically encodes frame as compact UTF-8 JSON with sorted
// keys, unescaped slashes and HTML characters, and omitted default optionals.
func EncodeFrame(frame Frame) ([]byte, error) {
	if !isValidSource(frame.Source) {
		return nil, ErrInvalidSchema
	}

	var payload any
	switch frame.Kind {
	case FrameKindPing:
		if len(frame.Notices) > 0 {
			return nil, ErrUnknownField
		}
		payload = wirePingFrame{
			Kind:   FrameKindPing,
			Schema: SchemaVersion,
			Source: frame.Source,
		}
	case FrameKindSnapshot:
		if len(frame.Notices) > MaxNoticesPerSnapshot {
			return nil, ErrInvalidSchema
		}
		notices := make([]wireNotice, len(frame.Notices))
		for i, n := range frame.Notices {
			notices[i] = wireNotice{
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
		payload = wireSnapshotFrame{
			Kind:    FrameKindSnapshot,
			Notices: notices,
			Schema:  SchemaVersion,
			Source:  frame.Source,
		}
	default:
		return nil, ErrInvalidSchema
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(raw) > MaxFrameBytes {
		return nil, ErrOversize
	}
	return raw, nil
}

// FrameBuffer accumulates chunks for one EOF-delimited bellhop.external.v1 frame.
type FrameBuffer struct {
	data []byte
}

// ByteCount returns the number of bytes currently buffered.
func (b *FrameBuffer) ByteCount() int {
	return len(b.data)
}

// Append appends chunk, returning ErrOversize without mutating state if the
// resulting length would exceed MaxFrameBytes.
func (b *FrameBuffer) Append(chunk []byte) error {
	if len(chunk) > MaxFrameBytes-len(b.data) {
		return ErrOversize
	}
	b.data = append(b.data, chunk...)
	return nil
}

// Finish decodes the buffered bytes as a bellhop.external.v1 frame.
func (b *FrameBuffer) Finish(effectiveNowUnix int64) (Frame, error) {
	return DecodeFrame(b.data, effectiveNowUnix)
}

// AckKind identifies the three bellhop.external.v1 ACK shapes.
type AckKind int

const (
	AckPingOK AckKind = iota
	AckSnapshotOK
	AckRejected
)

// Ack represents a compact newline-terminated reply on the external wire.
type Ack struct {
	Kind     AckKind
	Accepted int
	Error    ErrorCode
}

// PingOKAck constructs a ping success ACK.
func PingOKAck() Ack { return Ack{Kind: AckPingOK} }

// SnapshotOKAck constructs a snapshot success ACK.
func SnapshotOKAck(accepted int) Ack { return Ack{Kind: AckSnapshotOK, Accepted: accepted} }

// RejectedAck constructs a rejection ACK.
func RejectedAck(code ErrorCode) Ack { return Ack{Kind: AckRejected, Error: code} }

// EncodeLine encodes a single compact UTF-8 JSON ACK terminated with '\n'.
func (a Ack) EncodeLine() ([]byte, error) {
	switch a.Kind {
	case AckPingOK:
		return []byte("{\"ok\":true}\n"), nil
	case AckSnapshotOK:
		if a.Accepted < 0 || a.Accepted > MaxNoticesPerSnapshot {
			return nil, ErrInvalidSchema
		}
		return []byte("{\"ok\":true,\"accepted\":" + strconv.Itoa(a.Accepted) + "}\n"), nil
	case AckRejected:
		if _, ok := validErrorCodeSet[a.Error]; !ok {
			return nil, ErrInvalidSchema
		}
		return []byte("{\"ok\":false,\"error\":\"" + string(a.Error) + "\"}\n"), nil
	default:
		return nil, ErrInvalidSchema
	}
}

// DecodeAckLine strictly decodes a single '\n'-terminated ACK line.
func DecodeAckLine(data []byte) (Ack, error) {
	if len(data) > MaxAckBytes {
		return Ack{}, ErrOversize
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return Ack{}, ErrMalformedJSON
	}
	body := data[:len(data)-1]
	if bytes.IndexByte(body, '\n') >= 0 || bytes.IndexByte(body, '\r') >= 0 {
		return Ack{}, ErrMalformedJSON
	}

	val, err := strictjson.Parse(body)
	if err != nil {
		return Ack{}, ErrMalformedJSON
	}
	obj, ok := val.Object()
	if !ok {
		return Ack{}, ErrInvalidSchema
	}

	for key := range obj {
		if key != "ok" && key != "accepted" && key != "error" {
			return Ack{}, ErrUnknownField
		}
	}

	okVal, ok := obj["ok"].Bool()
	if !ok {
		return Ack{}, ErrInvalidSchema
	}

	if okVal {
		if _, hasErr := obj["error"]; hasErr {
			return Ack{}, ErrUnknownField
		}
		acceptedVal, hasAccepted := obj["accepted"]
		if !hasAccepted {
			return PingOKAck(), nil
		}
		count, ok := acceptedVal.Int64()
		if !ok || count < 0 || count > MaxNoticesPerSnapshot {
			return Ack{}, ErrInvalidSchema
		}
		return SnapshotOKAck(int(count)), nil
	}

	if _, hasAccepted := obj["accepted"]; hasAccepted {
		return Ack{}, ErrUnknownField
	}
	rawErr, ok := obj["error"].String()
	if !ok {
		return Ack{}, ErrInvalidSchema
	}
	code, ok := ParseErrorCode(rawErr)
	if !ok {
		return Ack{}, ErrInvalidSchema
	}
	return RejectedAck(code), nil
}

func isValidSource(s string) bool {
	if len(s) < 1 || len(s) > MaxSourceLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

func isValidID(s string) bool {
	if len(s) < 1 || len(s) > MaxIDLength {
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
	if len(s) < 1 || len(s) > MaxEventIDLength {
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

func isValidWorktree(s string) bool {
	if len(s) == 0 || len(s) > MaxWorktreeBytes || s[0] != '/' {
		return false
	}
	for _, r := range s {
		if r <= 0x001F || (r >= 0x007F && r <= 0x009F) || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}
