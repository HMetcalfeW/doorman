package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/HMetcalfeW/doorman/internal/config"
)

const (
	maxRepoSegmentLen = 100
	gitRemoteTimeout  = 5 * time.Second
)

var (
	// ErrInvalidRepo indicates a malformed OWNER/REPO identifier or unsupported host.
	ErrInvalidRepo = errors.New("invalid repository")
	// ErrGitNotFound indicates neither /usr/bin/git nor /opt/homebrew/bin/git is executable.
	ErrGitNotFound = errors.New("git binary not found")
)

// GitCommandRunner runs a git command with a hardened environment.
type GitCommandRunner func(ctx context.Context, gitBin string, env []string, args ...string) ([]byte, error)

// ValidateRepoSlug validates OWNER/REPO strictly against GitHub owner/repo grammar
// without leading dashes, traversal segments, or control characters.
func ValidateRepoSlug(slug string) (owner, repo string, err error) {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: expected OWNER/REPO", ErrInvalidRepo)
	}
	owner, repo = parts[0], parts[1]
	if !isValidRepoSegment(owner) || !isValidRepoSegment(repo) {
		return "", "", fmt.Errorf("%w: invalid OWNER/REPO syntax", ErrInvalidRepo)
	}
	return owner, repo, nil
}

func isValidRepoSegment(seg string) bool {
	if len(seg) < 1 || len(seg) > maxRepoSegmentLen {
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

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isLowerHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

// ResolveGitBinary locates an executable git binary exclusively at /usr/bin/git
// or /opt/homebrew/bin/git.
func ResolveGitBinary(stat func(string) (os.FileInfo, error)) (string, error) {
	if stat == nil {
		stat = os.Stat
	}
	for _, candidate := range []string{"/usr/bin/git", "/opt/homebrew/bin/git"} {
		info, err := stat(candidate)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", ErrGitNotFound
}

// ResolveOriginRepo resolves the origin remote of workdir via hardened git
// invocation (disabling global/system git config and terminal prompts), strips
// any URL userinfo before error reporting, and enforces github.com + OWNER/REPO.
func ResolveOriginRepo(
	ctx context.Context,
	workdir string,
	stat func(string) (os.FileInfo, error),
	runner GitCommandRunner,
) (host, owner, repo string, err error) {
	if workdir == "" {
		workdir = "."
	}
	if strings.ContainsRune(workdir, 0) {
		return "", "", "", fmt.Errorf("%w: workdir contains NUL", ErrInvalidRepo)
	}
	gitBin, err := ResolveGitBinary(stat)
	if err != nil {
		return "", "", "", err
	}
	if runner == nil {
		runner = defaultGitCommandRunner
	}

	hardenedEnv := []string{
		"PATH=/usr/bin:/bin:/opt/homebrew/bin",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}

	out, err := runner(ctx, gitBin, hardenedEnv, "-C", workdir, "remote", "get-url", "origin")
	if err != nil {
		return "", "", "", fmt.Errorf("%w: resolve git origin: %v", ErrInvalidRepo, err)
	}
	rawURL := strings.TrimSpace(string(out))
	return ParseGitRemoteURL(rawURL)
}

func defaultGitCommandRunner(ctx context.Context, gitBin string, env []string, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, gitRemoteTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, gitBin, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%s", sanitizeRemoteForError(msg))
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// ParseGitRemoteURL parses HTTPS, SSH, or SCP-style git remote URLs, enforces
// host == github.com, validates OWNER/REPO, and strips userinfo from any error.
func ParseGitRemoteURL(raw string) (host, owner, repo string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", "", "", fmt.Errorf("%w: empty or invalid remote URL", ErrInvalidRepo)
	}

	var parsedHost, rawPath string
	if strings.Contains(trimmed, "://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil {
			return "", "", "", fmt.Errorf("%w: invalid remote URL %q", ErrInvalidRepo, sanitizeRemoteForError(trimmed))
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "ssh":
		default:
			return "", "", "", fmt.Errorf("%w: unsupported remote scheme %q in %q", ErrInvalidRepo, u.Scheme, sanitizeRemoteForError(trimmed))
		}
		if u.Port() != "" {
			return "", "", "", fmt.Errorf("%w: non-standard port in remote URL %q", ErrInvalidRepo, sanitizeRemoteForError(trimmed))
		}
		if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", "", "", fmt.Errorf("%w: query or fragment not permitted in remote URL %q", ErrInvalidRepo, sanitizeRemoteForError(trimmed))
		}
		parsedHost = strings.ToLower(u.Hostname())
		rawPath = strings.TrimPrefix(u.Path, "/")
	} else {
		// SCP-like syntax: [user@]host:owner/repo[.git]
		// Locate the last ':' before the first '/' so colons in userinfo never
		// split credentials into parsedHost.
		prefix := trimmed
		if slashIdx := strings.IndexByte(trimmed, '/'); slashIdx >= 0 {
			prefix = trimmed[:slashIdx]
		}
		colonIdx := strings.LastIndexByte(prefix, ':')
		if colonIdx <= 0 {
			return "", "", "", fmt.Errorf("%w: unrecognized remote URL %q", ErrInvalidRepo, sanitizeRemoteForError(trimmed))
		}
		hostPart := trimmed[:colonIdx]
		if atIdx := strings.LastIndexByte(hostPart, '@'); atIdx >= 0 {
			userinfo := hostPart[:atIdx]
			hostPart = hostPart[atIdx+1:]
			if strings.ContainsRune(userinfo, ':') {
				return "", "", "", fmt.Errorf("%w: invalid SCP remote userinfo in %q", ErrInvalidRepo, sanitizeRemoteForError(trimmed))
			}
		}
		parsedHost = strings.ToLower(strings.TrimSpace(hostPart))
		rawPath = strings.TrimPrefix(trimmed[colonIdx+1:], "/")
	}

	if parsedHost != config.DefaultHost {
		return "", "", "", fmt.Errorf("%w: unsupported remote host %q in %q", ErrInvalidRepo, parsedHost, sanitizeRemoteForError(trimmed))
	}

	rawPath = strings.TrimSuffix(rawPath, ".git")
	owner, repo, err = ValidateRepoSlug(rawPath)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: remote %q: %v", ErrInvalidRepo, sanitizeRemoteForError(trimmed), err)
	}
	return config.DefaultHost, owner, repo, nil
}

var (
	schemeUserinfoRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^\s/]+)`)
	scpUserinfoRE    = regexp.MustCompile(`(^|[\s'"(])[^\s/'"]+@([A-Za-z0-9.-]+:)`)
)

// sanitizeRemoteForError strips credentials/userinfo from remote URLs and raw
// git stderr lines, stripping up to the last '@' before any host token.
func sanitizeRemoteForError(raw string) string {
	redacted := schemeUserinfoRE.ReplaceAllStringFunc(raw, func(match string) string {
		idx := strings.Index(match, "://")
		if idx < 0 {
			return match
		}
		scheme := match[:idx+3]
		authority := match[idx+3:]
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			return scheme + authority[at+1:]
		}
		return match
	})
	redacted = scpUserinfoRE.ReplaceAllString(redacted, "${1}${2}")
	return redacted
}
