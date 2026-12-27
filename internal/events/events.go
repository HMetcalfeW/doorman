// Package events turns a `gh event listen` child into a wake-up signal for a
// wait: how to start it, which of its lines wake, when a new one may start and
// why they stopped. It never carries event data.
package events

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/ghexec"
)

// Source starts a listener. *ghexec.Supervisor implements it.
type Source interface {
	Start(ctx context.Context, args []string) (ghexec.Stream, error)
}

var _ Source = (*ghexec.Supervisor)(nil)

// Waits on one pull request share a subscription only while they ask for the
// same set of types.
var eventTypes = []string{
	"com.github.pull_request.check_suite.status.changed.v1",
	"com.github.pull_request.head.changed.v1",
	"com.github.pull_request.merge_conflict.v1",
	"com.github.pull_request.review.submitted.v1",
	"com.github.pull_request.state.changed.v1",
}

// ListenArgs returns the gh arguments of one listener for the pull request.
func ListenArgs(prURL string) []string {
	return []string{
		"event", "listen",
		"--resource", prURL,
		"--event", strings.Join(eventTypes, ","),
		"--follow",
		"--timeout", "120s",
	}
}

// Wakes reports whether a stdout line is a JSON object with a known type.
func Wakes(line []byte) bool {
	// A map, because struct decoding would match the key in any letter case.
	var object map[string]json.RawMessage
	if json.Unmarshal(line, &object) != nil {
		return false
	}
	var kind string
	if json.Unmarshal(object["type"], &kind) != nil {
		return false
	}
	return slices.Contains(eventTypes, kind)
}
