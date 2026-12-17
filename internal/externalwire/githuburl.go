package externalwire

import (
	"net/url"
	"strings"
)

const (
	githubPrefix     = "https://github.com/"
	maxURLSegmentLen = 100
	maxURLNumberLen  = 18
)

// ValidatePublicPullOrIssue reports whether raw strictly matches
// https://github.com/<owner>/<repo>/(pull|issues)/<number> with canonical
// ASCII segments, no userinfo, port, query, fragment, percent-encoding,
// control characters, whitespace, backslash, or trailing slash.
func ValidatePublicPullOrIssue(raw string) bool {
	if !strings.HasPrefix(raw, githubPrefix) {
		return false
	}
	rest := raw[len(githubPrefix):]
	segments := strings.Split(rest, "/")
	if len(segments) != 4 {
		return false
	}

	owner, repo, kind, number := segments[0], segments[1], segments[2], segments[3]
	if !isValidOwnerOrRepo(owner) || !isValidOwnerOrRepo(repo) {
		return false
	}
	if kind != "pull" && kind != "issues" {
		return false
	}
	if !isValidPositiveNumber(number) {
		return false
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" &&
		parsed.Host == "github.com" &&
		parsed.User == nil &&
		parsed.RawQuery == "" &&
		!parsed.ForceQuery &&
		parsed.Fragment == "" &&
		parsed.String() == raw
}

func isValidOwnerOrRepo(seg string) bool {
	if len(seg) < 1 || len(seg) > maxURLSegmentLen {
		return false
	}
	if seg == "." || seg == ".." {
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

func isValidPositiveNumber(seg string) bool {
	if len(seg) < 1 || len(seg) > maxURLNumberLen {
		return false
	}
	if seg[0] < '1' || seg[0] > '9' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
