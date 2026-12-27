package events

import (
	"bytes"
	"strings"
)

// Word names why events are unavailable. It is diagnostic only.
type Word string

const (
	WordNotEnabled Word = "not_enabled"
	WordAuth       Word = "auth"
	WordLimit      Word = "limit"
	WordDeleted    Word = "deleted"
	WordStreamDied Word = "stream_died"
)

// gh's exit status when it has no login at all.
const authStatus = 4

// FallbackWord classifies a failed gh event command by its exit status and
// stderr, on a best-effort reading of gh's text.
func FallbackWord(status int, stderr []byte) Word {
	text := string(bytes.ToLower(stderr))
	switch {
	case strings.Contains(text, "not enabled for this account"):
		return WordNotEnabled
	case strings.Contains(text, "subscription limit may have been reached"):
		return WordLimit
	case strings.Contains(text, "was deleted"):
		return WordDeleted
	case status == authStatus || strings.Contains(text, "http 401"):
		return WordAuth
	default:
		return WordStreamDied
	}
}
