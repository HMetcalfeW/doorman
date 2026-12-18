package eval

import (
	"math"
	"regexp"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

func FuzzScoreBlockRegex(f *testing.F) {
	const headA = "418b132d1615f29eb6a0815a33bafee212fccbe5"
	const headB = "0123456789abcdef0123456789abcdef01234567"
	const defaultScorePattern = `(?m)^score:\s*(?P<score>\S+)\s+sha:\s*(?P<sha>[0-9a-fA-F]+)\s*$`
	const defaultPendingPattern = `(?m)^pending:\s*(?P<sha>[0-9a-fA-F]+)\s*$`

	f.Add("score: 92.5 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 78 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headB, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headA[:7], headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: 418B132D1615F29EB6A0815A33BAFEE212FCCBE5", headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: NaN sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: Inf sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: -Inf sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: +Inf sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 1_00 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 0x1p8 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headA+"\nscore: 70 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headA+"\nscore: 95 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("pending: "+headA+"\nscore: 95 sha: "+headA, headA, defaultScorePattern, defaultPendingPattern, 85.0, true)
	f.Add("unrelated prose without block", headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("unrelated prose after self edit", headA, defaultScorePattern, defaultPendingPattern, 85.0, true)
	f.Add("score: 92 sha: "+headB, headA, defaultScorePattern, defaultPendingPattern, 85.0, true)
	f.Add("pending: "+headB, headA, defaultScorePattern, defaultPendingPattern, 85.0, true)
	f.Add("score: 95 sha: "+headA+" ^@", headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headA+" ^[31m", headA, defaultScorePattern, defaultPendingPattern, 85.0, false)
	f.Add("score: 95 sha: "+headA, "short-sha", defaultScorePattern, "", 85.0, false)
	f.Add("score: 95 sha: "+headA, headA, "(?P<sha>[a-f0-9]+)", "", 85.0, false)
	f.Add("score: 95 sha: "+headA, headA, "[invalid-regex", "", 85.0, false)
	f.Add("score: 0 sha: "+headA, headA, defaultScorePattern, "", -0.0, false)

	f.Fuzz(func(t *testing.T, body, expectedHead, scorePattern, pendingPattern string, minScore float64, selfEdited bool) {
		if len(body) > 4096 || len(scorePattern) > 256 || len(pendingPattern) > 256 {
			return
		}

		scoreRe, err := regexp.Compile(scorePattern)
		if err != nil {
			scoreRe = nil
		}
		var pendingRe *regexp.Regexp
		if pendingPattern != "" {
			if re, pErr := regexp.Compile(pendingPattern); pErr == nil {
				pendingRe = re
			}
		}

		res := EvaluateCommentScoreBody(body, expectedHead, scoreRe, pendingRe, minScore, selfEdited)

		if transportguard.HasCaretControlAmbiguity(body) {
			if !res.CaretAmbiguity {
				t.Fatalf("body with caret control ambiguity was not flagged: %q", body)
			}
			if res.Status == ReviewerStatusPassed {
				t.Fatalf("caret-ambiguous body must never pass")
			}
			return
		}

		if res.Status != ReviewerStatusPassed {
			return
		}

		// Security invariants that MUST hold whenever EvaluateCommentScoreBody passes.
		if !isValid40Hex(expectedHead) {
			t.Fatalf("passed with non-40-hex expectedHead %q", expectedHead)
		}
		if res.Score == nil {
			t.Fatalf("passed with nil score")
		}
		if math.IsNaN(*res.Score) || math.IsInf(*res.Score, 0) {
			t.Fatalf("passed with non-finite score %v", *res.Score)
		}
		if math.IsNaN(minScore) || math.IsInf(minScore, 0) {
			t.Fatalf("passed with non-finite minScore %v", minScore)
		}
		if *res.Score < minScore {
			t.Fatalf("passed with score %v < minScore %v", *res.Score, minScore)
		}
		if scoreRe == nil {
			t.Fatalf("passed with nil scoreRe")
		}

		// Verify pendingRe did not match expectedHead.
		if pendingRe != nil {
			if pIdx, ok := uniqueNamedGroup(pendingRe, "sha"); ok {
				for _, sub := range pendingRe.FindAllStringSubmatch(body, -1) {
					if pIdx < len(sub) && sub[pIdx] == expectedHead {
						t.Fatalf("passed despite pending_block_regex matching expectedHead")
					}
				}
			}
		}

		// Verify scoreRe had strictly one match bound to exact 40-hex expectedHead.
		shaIdx, scoreIdx, ok := uniqueScoreRegexGroups(scoreRe)
		if !ok {
			t.Fatalf("passed without unique sha/score capture groups")
		}
		matchCount := 0
		for _, sub := range scoreRe.FindAllStringSubmatch(body, -1) {
			if shaIdx < len(sub) && scoreIdx < len(sub) && sub[shaIdx] == expectedHead {
				matchCount++
			}
		}
		if matchCount != 1 {
			t.Fatalf("passed with %d expectedHead matches, want strictly 1", matchCount)
		}
	})
}
