package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/gitcache"
)

const (
	testBaseOID      = "1111111111111111111111111111111111111111"
	testHeadOID      = "2222222222222222222222222222222222222222"
	testOtherHeadOID = "3333333333333333333333333333333333333333"
	testMergeBaseOID = "4444444444444444444444444444444444444444"
	testMergeOID     = "5555555555555555555555555555555555555555"
	testPMCOID       = "6666666666666666666666666666666666666666"
)

type fakeGHCall struct {
	args []string
}

type fakeGHRunner struct {
	mu      sync.Mutex
	calls   []fakeGHCall
	handler func(args []string) (ghexec.Result, error)
}

func (f *fakeGHRunner) Run(_ context.Context, args []string) (ghexec.Result, error) {
	f.mu.Lock()
	cp := append([]string(nil), args...)
	f.calls = append(f.calls, fakeGHCall{args: cp})
	f.mu.Unlock()
	return f.handler(cp)
}

func (f *fakeGHRunner) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func httpInclude(status int, headers map[string]string, body string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/2 %d\r\n", status)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	return []byte(b.String())
}

func parseArgs(args []string) (isGraphQL bool, opName string, fStr map[string]string, fInt map[string]string, endpoint string) {
	fStr = make(map[string]string)
	fInt = make(map[string]string)
	if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
		isGraphQL = true
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f":
			if i+1 < len(args) {
				k, v, ok := strings.Cut(args[i+1], "=")
				if ok {
					fStr[k] = v
				}
				i++
			}
		case "-F":
			if i+1 < len(args) {
				k, v, ok := strings.Cut(args[i+1], "=")
				if ok {
					fInt[k] = v
				}
				i++
			}
		case "--hostname", "-H", "--jq":
			i++
		case "api", "graphql", "--include":
		default:
			if !strings.HasPrefix(args[i], "-") && endpoint == "" {
				endpoint = args[i]
			}
		}
	}
	if q, ok := fStr["query"]; ok {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(q), "\n")
		fields := strings.Fields(firstLine)
		if len(fields) >= 2 && fields[0] == "query" {
			opName, _, _ = strings.Cut(fields[1], "(")
			opName, _, _ = strings.Cut(opName, "{")
		}
	}
	return isGraphQL, opName, fStr, fInt, endpoint
}

func defaultReq(t *testing.T) FetchRequest {
	t.Helper()
	uc := config.DefaultUserConfig()
	sum := sha256.Sum256([]byte("user-config"))
	return FetchRequest{
		Host:             config.DefaultHost,
		Owner:            "owner",
		Repo:             "repo",
		PR:               42,
		ExpectedRepoID:   100000001,
		ExpectedBase:     "main",
		ExpectedHead:     testHeadOID,
		Phase:            eval.PhaseReview,
		HeadSource:       eval.HeadSourcePinnedFlag,
		UserConfig:       uc,
		UserConfigSHA256: hex.EncodeToString(sum[:]),
	}
}

func makeOpenSinglePRJSON(overrides map[string]any) string {
	pr := map[string]any{
		"state":            "OPEN",
		"isDraft":          false,
		"updatedAt":        "2026-12-17T18:00:00Z",
		"baseRefName":      "main",
		"baseRefOid":       testBaseOID,
		"headRefOid":       testHeadOID,
		"mergeable":        "MERGEABLE",
		"mergeStateStatus": "CLEAN",
		"reviewDecision":   "APPROVED",
		"mergeCommit":      nil,
		"isInMergeQueue":   false,
		"mergeQueueEntry":  nil,
		"autoMergeRequest": nil,
		"author": map[string]any{
			"__typename": "User",
			"login":      "octocat",
			"databaseId": 1001,
		},
		"potentialMergeCommit": nil,
		"baseRef": map[string]any{
			"branchProtectionRule": map[string]any{
				"requiresStatusChecks":        false,
				"requiredStatusChecks":        []any{},
				"requiredStatusCheckContexts": []any{},
			},
			"rules": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
				"nodes":    []any{},
			},
		},
		"reviews": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes":    []any{},
		},
		"latestOpinionatedReviews": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes":    []any{},
		},
		"reviewThreads": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes":    []any{},
		},
		"labels": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes":    []any{},
		},
		"timelineItems": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes":    []any{},
		},
	}

	headObj := map[string]any{
		"__typename":    "Commit",
		"oid":           testHeadOID,
		"committedDate": "2026-12-17T17:55:00Z",
		"checkSuites": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
			"nodes": []any{
				map[string]any{
					"id":         "CS_1",
					"status":     "COMPLETED",
					"conclusion": "SUCCESS",
					"createdAt":  "2026-12-17T17:56:00Z",
					"updatedAt":  "2026-12-17T17:57:00Z",
					"app":        map[string]any{"slug": "github-actions", "databaseId": 15368},
					"workflowRun": map[string]any{
						"id":         "WFR_1",
						"runNumber":  10,
						"runAttempt": 1,
						"event":      "pull_request",
						"workflow":   map[string]any{"databaseId": 500, "name": "CI", "resourcePath": "/owner/repo/actions/workflows/ci.yml"},
					},
				},
			},
		},
		"statusCheckRollup": map[string]any{
			"state": "SUCCESS",
			"contexts": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
				"nodes": []any{
					map[string]any{
						"__typename":  "CheckRun",
						"id":          "CR_1",
						"name":        "CI / test",
						"status":      "COMPLETED",
						"conclusion":  "SUCCESS",
						"startedAt":   "2026-12-17T17:56:00Z",
						"completedAt": "2026-12-17T17:57:00Z",
						"detailsUrl":  "https://github.com/owner/repo/actions/runs/1",
						"isRequired":  false,
						"checkSuite": map[string]any{
							"id":         "CS_1",
							"status":     "COMPLETED",
							"conclusion": "SUCCESS",
							"app":        map[string]any{"slug": "github-actions", "databaseId": 15368},
							"workflowRun": map[string]any{
								"id":         "WFR_1",
								"runNumber":  10,
								"runAttempt": 1,
								"event":      "pull_request",
								"workflow":   map[string]any{"databaseId": 500, "name": "CI"},
							},
						},
					},
				},
			},
		},
	}

	repo := map[string]any{
		"fullDatabaseId":   "100000001",
		"nameWithOwner":    "owner/repo",
		"isArchived":       false,
		"viewerPermission": "ADMIN",
		"headObj":          headObj,
		"pullRequest":      pr,
	}

	for k, v := range overrides {
		switch k {
		case "fullDatabaseId", "nameWithOwner", "isArchived", "viewerPermission", "headObj":
			repo[k] = v
		default:
			pr[k] = v
		}
	}

	payload := map[string]any{
		"data": map[string]any{
			"rateLimit": map[string]any{
				"cost":      1,
				"remaining": 4900,
				"resetAt":   "2026-12-17T19:00:00Z",
			},
			"repository": repo,
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func makeCommitEntriesJSON(entries []map[string]any) string {
	payload := map[string]any{
		"data": map[string]any{
			"rateLimit": map[string]any{"cost": 1, "remaining": 4899, "resetAt": "2026-12-17T19:00:00Z"},
			"repository": map[string]any{
				"object": map[string]any{
					"__typename": "Commit",
					"tree":       map[string]any{"entries": entries},
				},
			},
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func TestParseGHIncludeResponse(t *testing.T) {
	t.Parallel()

	t.Run("parses HTTP/2 response", func(t *testing.T) {
		t.Parallel()
		raw := []byte("HTTP/2 200\r\nX-RateLimit-Remaining: 4999\r\nContent-Type: application/json\r\n\r\n{\"ok\":true}")
		resp, err := ParseGHIncludeResponse(raw)
		if err != nil {
			t.Fatalf("ParseGHIncludeResponse: %v", err)
		}
		if resp.StatusCode != 200 || resp.Headers.Get("X-RateLimit-Remaining") != "4999" || string(resp.Body) != `{"ok":true}` {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("skips 100 Continue and proxy tunnel headers", func(t *testing.T) {
		t.Parallel()
		raw := []byte("HTTP/1.1 200 Connection established\r\n\r\nHTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 403 Forbidden\nRetry-After: 30\n\n{\"message\":\"secondary rate limit\"}")
		resp, err := ParseGHIncludeResponse(raw)
		if err != nil {
			t.Fatalf("ParseGHIncludeResponse: %v", err)
		}
		if resp.StatusCode != 403 || resp.Headers.Get("Retry-After") != "30" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("rejects malformed responses", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"not-http", "BAD 200\r\n\r\n{}", "HTTP/1.1 abc\r\n\r\n{}"} {
			if _, err := ParseGHIncludeResponse([]byte(bad)); err == nil {
				t.Errorf("expected error for %q", bad)
			}
		}
	})
}

type fakeFileInfo struct {
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return "git" }
func (f fakeFileInfo) Size() int64        { return 1 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestGitRemoteResolutionAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("parses valid github.com remotes", func(t *testing.T) {
		t.Parallel()
		for _, u := range []string{
			"https://github.com/owner/repo.git",
			"https://github.com/owner/repo",
			"git@github.com:owner/repo.git",
			"ssh://git@github.com/owner/repo.git",
		} {
			host, owner, repo, err := ParseGitRemoteURL(u)
			if err != nil || host != "github.com" || owner != "owner" || repo != "repo" {
				t.Errorf("ParseGitRemoteURL(%q) = (%q,%q,%q,%v)", u, host, owner, repo, err)
			}
		}
	})

	t.Run("rejects non-github hosts ports and strips userinfo from errors", func(t *testing.T) {
		t.Parallel()
		badURL := "https://secretuser:supersecretpass@ghe.example.com:8443/owner/repo.git"
		_, _, _, err := ParseGitRemoteURL(badURL)
		if !errors.Is(err, ErrInvalidRepo) {
			t.Fatalf("got %v, want ErrInvalidRepo", err)
		}
		if strings.Contains(err.Error(), "supersecretpass") || strings.Contains(err.Error(), "secretuser") {
			t.Fatalf("error leaked URL userinfo: %v", err)
		}

		for _, bad := range []string{
			"",
			"http://github.com/owner/repo.git",
			"https://github.com:8443/owner/repo.git",
			"git@gitlab.com:owner/repo.git",
			"https://github.com/-bad/repo.git",
			"https://github.com/owner/../repo.git",
			"not-a-url",
		} {
			if _, _, _, err := ParseGitRemoteURL(bad); !errors.Is(err, ErrInvalidRepo) {
				t.Errorf("bad URL %q: got %v, want ErrInvalidRepo", bad, err)
			}
		}
	})

	t.Run("ResolveOriginRepo passes hardened git environment", func(t *testing.T) {
		t.Parallel()
		stat := func(p string) (os.FileInfo, error) {
			if p == "/opt/homebrew/bin/git" {
				return fakeFileInfo{mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		}
		var capturedEnv []string
		var capturedBin string
		var capturedArgs []string
		runner := func(_ context.Context, bin string, env []string, args ...string) ([]byte, error) {
			capturedBin = bin
			capturedEnv = env
			capturedArgs = args
			return []byte("git@github.com:acme/widget.git\n"), nil
		}
		host, owner, repo, err := ResolveOriginRepo(context.Background(), "/tmp/repo", stat, runner)
		if err != nil || host != "github.com" || owner != "acme" || repo != "widget" {
			t.Fatalf("got (%q,%q,%q,%v)", host, owner, repo, err)
		}
		if capturedBin != "/opt/homebrew/bin/git" {
			t.Errorf("bin = %q", capturedBin)
		}
		envJoined := strings.Join(capturedEnv, "\n")
		for _, want := range []string{
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
		} {
			if !strings.Contains(envJoined, want) {
				t.Errorf("missing hardened git env %q in %v", want, capturedEnv)
			}
		}
		if len(capturedArgs) != 5 || capturedArgs[0] != "-C" || capturedArgs[1] != "/tmp/repo" {
			t.Errorf("unexpected git args: %v", capturedArgs)
		}
	})
}

func TestPreflightShortCircuitsWithoutGitFetches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		overrides map[string]any
		wantErr   error
		wantState string
	}{
		{
			name:      "repo_id_mismatch_exits_20_without_git_calls",
			overrides: map[string]any{"fullDatabaseId": "999999999"},
			wantErr:   ErrRepoIDMismatch,
		},
		{
			name: "merged_with_deleted_head_skips_git_calls",
			overrides: map[string]any{
				"state":       "MERGED",
				"headObj":     nil,
				"mergeCommit": map[string]any{"oid": testMergeOID},
			},
			wantState: "MERGED",
		},
		{
			name: "closed_skips_git_calls",
			overrides: map[string]any{
				"state": "CLOSED",
			},
			wantState: "CLOSED",
		},
		{
			name: "stale_head_skips_git_calls",
			overrides: map[string]any{
				"state":      "OPEN",
				"headRefOid": testOtherHeadOID,
			},
			wantState: "OPEN",
		},
		{
			name: "unauthorized_base_branch_exits_20_without_git_calls",
			overrides: map[string]any{
				"baseRefName": "release/v2",
			},
			wantErr: ErrUnauthorizedBaseBranch,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeGHRunner{
				handler: func(args []string) (ghexec.Result, error) {
					isGQL, op, _, fInt, _ := parseArgs(args)
					if !isGQL || op != "SinglePR" {
						t.Fatalf("unexpected non-SinglePR call %v (Git evidence fetch must not run)", args)
					}
					if fInt["pr"] != "42" || fInt["pageSize"] != "100" {
						t.Errorf("expected typed -F int args for pr/pageSize, got %v", fInt)
					}
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(tc.overrides))}, nil
				},
			}
			client := NewClient(ClientOptions{Runner: runner})
			res, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want %v", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if res.Snapshot.State != tc.wantState {
					t.Fatalf("state = %q, want %q", res.Snapshot.State, tc.wantState)
				}
			}
			if runner.CallCount() != 1 {
				t.Fatalf("expected exactly 1 call, got %d", runner.CallCount())
			}
		})
	}
}

func TestPolicyBlobCompareAndCache(t *testing.T) {
	t.Parallel()

	repoPolicyJSON := []byte(`{"schema":"doorman.config.v1","threads":{"outdated_policy":"block"}}`)
	repoPolicyOID := gitcache.GitBlobOID(repoPolicyJSON)
	repoPolicyB64 := base64.StdEncoding.EncodeToString(repoPolicyJSON)

	t.Run("fetches verifies caches blob and skips compare when head equals base", func(t *testing.T) {
		t.Parallel()
		blobFetches := 0
		treeFetches := 0
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				isGQL, op, fStr, _, endpoint := parseArgs(args)
				if isGQL && op == "SinglePR" {
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
				}
				if isGQL && op == "CommitPolicyEntry" {
					treeFetches++
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
						{"name": ".doorman.json", "oid": repoPolicyOID, "mode": gitcache.ModeRegular, "type": "blob"},
					}))}, nil
				}
				if !isGQL && endpoint == "repos/owner/repo/git/blobs/"+repoPolicyOID {
					blobFetches++
					body, _ := json.Marshal(map[string]any{"encoding": "base64", "content": repoPolicyB64})
					return ghexec.Result{Stdout: httpInclude(200, nil, string(body))}, nil
				}
				t.Fatalf("unexpected gh call: isGQL=%v op=%q fStr=%v endpoint=%q", isGQL, op, fStr, endpoint)
				return ghexec.Result{}, nil
			},
		}

		client := NewClient(ClientOptions{Runner: runner})
		req := defaultReq(t)
		res1, err := client.FetchPRSnapshot(context.Background(), req)
		if err != nil {
			t.Fatalf("first fetch: %v", err)
		}
		if !res1.Policy.RepoConfigPresent {
			t.Fatalf("expected RepoConfigPresent=true")
		}
		if treeFetches != 2 || blobFetches != 1 {
			t.Fatalf("first fetch counts tree=%d blob=%d, want 2/1", treeFetches, blobFetches)
		}

		// Second fetch hits immutable cache -> zero additional tree/blob calls!
		if _, err := client.FetchPRSnapshot(context.Background(), req); err != nil {
			t.Fatalf("second fetch: %v", err)
		}
		if treeFetches != 2 || blobFetches != 1 {
			t.Fatalf("cache miss on second fetch: tree=%d blob=%d", treeFetches, blobFetches)
		}
	})

	t.Run("rejects symlink and submodule policy entries with exit 20 sentinel", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []int{gitcache.ModeSymlink, gitcache.ModeSubmodule} {
			mode := mode
			runner := &fakeGHRunner{
				handler: func(args []string) (ghexec.Result, error) {
					_, op, _, _, _ := parseArgs(args)
					if op == "SinglePR" {
						return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
					}
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
						{"name": ".doorman.json", "oid": repoPolicyOID, "mode": mode, "type": "blob"},
					}))}, nil
				},
			}
			client := NewClient(ClientOptions{Runner: runner})
			if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrUnsupportedPolicyMode) {
				t.Errorf("mode 0%o: got %v, want ErrUnsupportedPolicyMode", mode, err)
			}
		}
	})

	t.Run("blob SHA1 mismatch fails closed with ErrPolicyBlobOIDMismatch", func(t *testing.T) {
		t.Parallel()
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				isGQL, op, _, _, endpoint := parseArgs(args)
				if isGQL && op == "SinglePR" {
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
				}
				if isGQL && op == "CommitPolicyEntry" {
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
						{"name": ".doorman.json", "oid": repoPolicyOID, "mode": gitcache.ModeRegular, "type": "blob"},
					}))}, nil
				}
				if !isGQL && strings.Contains(endpoint, "git/blobs/") {
					tampered := base64.StdEncoding.EncodeToString([]byte(`{"schema":"doorman.config.v1","threads":{"outdated_policy":"ignore"}}`))
					body, _ := json.Marshal(map[string]any{"encoding": "base64", "content": tampered})
					return ghexec.Result{Stdout: httpInclude(200, nil, string(body))}, nil
				}
				t.Fatalf("unexpected call %v", args)
				return ghexec.Result{}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrPolicyBlobOIDMismatch) {
			t.Fatalf("got %v, want ErrPolicyBlobOIDMismatch", err)
		}
	})

	t.Run("compare detects PR head modified config vs moved base and preserves 403 secondary rate limit", func(t *testing.T) {
		t.Parallel()
		headPolicyOID := gitcache.GitBlobOID([]byte(`{"schema":"doorman.config.v1"}`))

		makeCompareRunner := func(compareStatus int, compareBody string, mergeBaseHasBaseOID bool) *fakeGHRunner {
			return &fakeGHRunner{
				handler: func(args []string) (ghexec.Result, error) {
					isGQL, op, fStr, _, endpoint := parseArgs(args)
					if isGQL && op == "SinglePR" {
						return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
					}
					if isGQL && op == "CommitPolicyEntry" {
						switch fStr["oid"] {
						case testBaseOID:
							return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
								{"name": ".doorman.json", "oid": repoPolicyOID, "mode": gitcache.ModeRegular, "type": "blob"},
							}))}, nil
						case testHeadOID:
							return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
								{"name": ".doorman.json", "oid": headPolicyOID, "mode": gitcache.ModeRegular, "type": "blob"},
							}))}, nil
						case testMergeBaseOID:
							oid := repoPolicyOID
							if !mergeBaseHasBaseOID {
								oid = headPolicyOID
							}
							return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{
								{"name": ".doorman.json", "oid": oid, "mode": gitcache.ModeRegular, "type": "blob"},
							}))}, nil
						}
					}
					if !isGQL && strings.Contains(endpoint, "git/blobs/") {
						body, _ := json.Marshal(map[string]any{"encoding": "base64", "content": repoPolicyB64})
						return ghexec.Result{Stdout: httpInclude(200, nil, string(body))}, nil
					}
					if !isGQL && strings.Contains(endpoint, "compare/") {
						if compareStatus >= 400 {
							return ghexec.Result{Stdout: httpInclude(compareStatus, nil, compareBody), ExitCode: 1}, &ghexec.ExitError{ExitCode: 1}
						}
						return ghexec.Result{Stdout: httpInclude(compareStatus, nil, compareBody)}, nil
					}
					t.Fatalf("unexpected call %v", args)
					return ghexec.Result{}, nil
				},
			}
		}

		// PR head modified .doorman.json -> ErrHeadModifiedConfig (exit 20).
		cMod := NewClient(ClientOptions{Runner: makeCompareRunner(200, `{"merge_base_sha":"`+testMergeBaseOID+`","message":null,"documentation_url":null}`, true)})
		if _, err := cMod.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrHeadModifiedConfig) {
			t.Fatalf("head modified got %v, want ErrHeadModifiedConfig", err)
		}

		// With allow_head_config_diff: true -> succeeds using base config.
		reqAllow := defaultReq(t)
		reqAllow.UserConfig.Policy.AllowHeadConfigDiff = true
		cAllow := NewClient(ClientOptions{Runner: makeCompareRunner(200, `{"merge_base_sha":"`+testMergeBaseOID+`","message":null,"documentation_url":null}`, true)})
		if _, err := cAllow.FetchPRSnapshot(context.Background(), reqAllow); err != nil {
			t.Fatalf("allow_head_config_diff failed: %v", err)
		}

		// Base branch moved forward (headEntry == mergeBaseEntry) -> succeeds even without override.
		cMoved := NewClient(ClientOptions{Runner: makeCompareRunner(200, `{"merge_base_sha":"`+testMergeBaseOID+`","message":null,"documentation_url":null}`, false)})
		if _, err := cMoved.FetchPRSnapshot(context.Background(), defaultReq(t)); err != nil {
			t.Fatalf("base moved forward should succeed: %v", err)
		}

		// HTTP 403 secondary rate limit .message preserved without Retry-After!
		bStore, err := budget.NewStore(t.TempDir(), config.DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		fixedNow := time.Unix(1700000000, 0).UTC()
		c403 := NewClient(ClientOptions{
			Runner: makeCompareRunner(403, `{"merge_base_sha":null,"message":"You have exceeded a secondary rate limit.","documentation_url":"https://docs.github.com"}`, true),
			Budget: bStore,
			Now:    func() time.Time { return fixedNow },
		})
		if _, err := c403.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, budget.ErrRateLimited) {
			t.Fatalf("403 secondary rate limit got %v, want ErrRateLimited", err)
		}
		if next, active, err := bStore.CheckCooldown(fixedNow.Unix()); err != nil || !active || next < fixedNow.Unix()+60 {
			t.Fatalf("expected persisted cooldown, got (%d, %v, %v)", next, active, err)
		}

		// HTTP 429 rate limited.
		c429 := NewClient(ClientOptions{
			Runner: makeCompareRunner(429, `{"merge_base_sha":null,"message":"Too many requests"}`, true),
		})
		if _, err := c429.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, budget.ErrRateLimited) {
			t.Fatalf("429 got %v, want ErrRateLimited", err)
		}

		// Malformed merge_base_sha on HTTP 200 fails closed.
		cBadSHA := NewClient(ClientOptions{
			Runner: makeCompareRunner(200, `{"merge_base_sha":"not-a-sha","message":null}`, true),
		})
		if _, err := cBadSHA.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrPermanentIncomplete) {
			t.Fatalf("malformed merge_base_sha got %v, want ErrPermanentIncomplete", err)
		}
	})
}

func TestPaginationOversizeAnchorChurnAndMultiPageConfirm(t *testing.T) {
	t.Parallel()

	t.Run("oversize steps pageSize 100 -> 25 -> 10 and fails closed when 10 overflows", func(t *testing.T) {
		t.Parallel()
		var seenSizes []string
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, fInt, _ := parseArgs(args)
				if op == "SinglePR" {
					seenSizes = append(seenSizes, fInt["pageSize"])
					if fInt["pageSize"] != "10" {
						return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
					}
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
				}
				return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); err != nil {
			t.Fatalf("expected recovery at pageSize=10, got %v", err)
		}
		if strings.Join(seenSizes, ",") != "100,25,10" {
			t.Fatalf("pageSize progression = %v, want [100 25 10]", seenSizes)
		}

		// Always oversize -> fails closed permanent 19.
		alwaysBig := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
			},
		}
		cFail := NewClient(ClientOptions{Runner: alwaysBig})
		if _, err := cFail.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrPermanentIncomplete) {
			t.Fatalf("all-oversize got %v, want ErrPermanentIncomplete", err)
		}
	})

	t.Run("multi-page green requires 2 matching passes and fetches issue comments only when configured", func(t *testing.T) {
		t.Parallel()
		singlePRCalls := 0
		labelPageCalls := 0
		commentCalls := 0

		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					singlePRCalls++
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":    []any{map[string]any{"name": "ci"}},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateLabels":
					labelPageCalls++
					body := `{"data":{"rateLimit":{"cost":1,"remaining":4890,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":"c2"},"nodes":[{"name":"ready"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				case "IssueComments":
					commentCalls++
					body := `{"data":{"rateLimit":{"cost":1,"remaining":4889,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[{"id":"IC_1","fullDatabaseId":"777","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":null,"author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":null,"body":"sha=` + testHeadOID + ` score=95"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				default:
					t.Fatalf("unexpected op %q", op)
					return ghexec.Result{}, nil
				}
			},
		}

		req := defaultReq(t)
		hp := req.UserConfig.Hosts[config.DefaultHost]
		hp.Reviewers = []config.ReviewerRule{{
			Name:            "score-bot",
			Mode:            config.ReviewerModeCommentScore,
			ActorType:       config.ActorTypeBot,
			DatabaseID:      999,
			ScoreBlockRegex: `sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)`,
			MinScore:        85,
		}}
		req.UserConfig.Hosts[config.DefaultHost] = hp

		client := NewClient(ClientOptions{Runner: runner})
		res, err := client.FetchPRSnapshot(context.Background(), req)
		if err != nil {
			t.Fatalf("multi-page green fetch failed: %v", err)
		}
		if !res.MultiPage || res.ConfirmPasses != 2 {
			t.Fatalf("MultiPage=%v ConfirmPasses=%d, want true/2", res.MultiPage, res.ConfirmPasses)
		}
		if singlePRCalls != 2 || labelPageCalls != 2 || commentCalls != 2 {
			t.Fatalf("calls singlePR=%d labels=%d comments=%d, want 2/2/2", singlePRCalls, labelPageCalls, commentCalls)
		}
		if len(res.Snapshot.Labels) != 2 || len(res.Snapshot.IssueComments) != 1 {
			t.Fatalf("labels=%v comments=%d", res.Snapshot.Labels, len(res.Snapshot.IssueComments))
		}
	})

	t.Run("anchor shift mid-pagination retries and fails transient after 3 passes", func(t *testing.T) {
		t.Parallel()
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":    []any{map[string]any{"name": "ci"}},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateLabels":
					// Return shifted baseRefOid on every follow-up page.
					body := `{"data":{"rateLimit":{"cost":1,"remaining":4890,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testOtherHeadOID + `","headRefOid":"` + testHeadOID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":"c2"},"nodes":[]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		_, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
		if !errors.Is(err, ErrTransient) {
			t.Fatalf("anchor churn got %v, want ErrTransient", err)
		}
	})

	t.Run("HTTP 200 GraphQL data with secondary rate limit text NEVER triggers cooldown", func(t *testing.T) {
		t.Parallel()
		bStore, err := budget.NewStore(t.TempDir(), config.DefaultHost)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				if op == "SinglePR" {
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{map[string]any{"name": "You have exceeded a secondary rate limit"}},
						},
					}))}, nil
				}
				return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner, Budget: bStore})
		if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if next, active, err := bStore.CheckCooldown(1700000000); err != nil || active || next != 0 {
			t.Fatalf("data payload must never trigger cooldown: next=%d active=%v err=%v", next, active, err)
		}
	})

	t.Run("GraphQL FORBIDDEN and NOT_FOUND return ErrAuthOrNotFound immediately", func(t *testing.T) {
		t.Parallel()
		for _, errType := range []string{"FORBIDDEN", "INSUFFICIENT_SCOPES", "NOT_FOUND"} {
			errType := errType
			runner := &fakeGHRunner{
				handler: func(args []string) (ghexec.Result, error) {
					body := fmt.Sprintf(`{"data":null,"errors":[{"type":"%s","message":"denied"}]}`, errType)
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				},
			}
			client := NewClient(ClientOptions{Runner: runner})
			if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, budget.ErrAuthOrNotFound) {
				t.Errorf("%s: got %v, want ErrAuthOrNotFound", errType, err)
			}
		}
	})

	t.Run("numeric non-string BigInt fullDatabaseId fails closed", func(t *testing.T) {
		t.Parallel()
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
					"fullDatabaseId": 100000001, // JSON number instead of string
				}))}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		if _, err := client.FetchPRSnapshot(context.Background(), defaultReq(t)); !errors.Is(err, ErrPermanentIncomplete) {
			t.Fatalf("numeric BigInt got %v, want ErrPermanentIncomplete", err)
		}
	})
}

func TestViewerIdentityTipBootstrapAndDoctorProbe(t *testing.T) {
	t.Parallel()

	runner := &fakeGHRunner{
		handler: func(args []string) (ghexec.Result, error) {
			_, op, _, _, _ := parseArgs(args)
			switch op {
			case "ViewerProbe":
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"rateLimit":{"cost":1,"remaining":4999,"resetAt":"2026-12-17T19:00:00Z"},"viewer":{"login":"octocat"}}}`)}, nil
			case "ResolveRepoIdentity":
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"rateLimit":{"cost":1,"remaining":4998,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false}}}`)}, nil
			case "TipBootstrap":
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"rateLimit":{"cost":1,"remaining":4997,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false,"pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"`+testBaseOID+`","headRefOid":"`+testHeadOID+`","mergeCommit":null}}}}`)}, nil
			case "SinglePR":
				// Non-ADMIN with null branchProtectionRule triggers Ruleset baseline guidance!
				return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
					"viewerPermission": "WRITE",
					"baseRef": map[string]any{
						"branchProtectionRule": nil,
						"rules": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{},
						},
					},
				}))}, nil
			case "CommitPolicyEntry":
				return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
			default:
				t.Fatalf("unexpected op %q", op)
				return ghexec.Result{}, nil
			}
		},
	}

	client := NewClient(ClientOptions{Runner: runner})

	vp, err := client.ProbeViewer(context.Background(), config.DefaultHost)
	if err != nil || vp.Login != "octocat" || vp.RateLimitRemaining != 4999 {
		t.Fatalf("ProbeViewer = (%+v, %v)", vp, err)
	}

	id, err := client.ResolveRepoIdentity(context.Background(), config.DefaultHost, "owner", "repo")
	if err != nil || id.RepoID != 100000001 || id.NameWithOwner != "owner/repo" {
		t.Fatalf("ResolveRepoIdentity = (%+v, %v)", id, err)
	}

	boot, err := client.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 42)
	if err != nil || boot.HeadRefOID != testHeadOID || boot.BaseRefName != "main" {
		t.Fatalf("TipBootstrap = (%+v, %v)", boot, err)
	}

	req := defaultReq(t)
	docRes, err := client.DoctorProbeRepo(context.Background(), DoctorProbeRequest{
		Host:             config.DefaultHost,
		Owner:            "owner",
		Repo:             "repo",
		PR:               42,
		ExpectedBase:     "main",
		UserConfig:       req.UserConfig,
		UserConfigSHA256: req.UserConfigSHA256,
	})
	if err != nil {
		t.Fatalf("DoctorProbeRepo: %v", err)
	}
	if !docRes.PRProbed || docRes.BranchProtectionReadable || !docRes.NeedsRulesetBaselineGuidance {
		t.Fatalf("expected Ruleset baseline guidance, got %+v", docRes)
	}
}

func TestAllPaginationConnectionsAndMultiPageChurn(t *testing.T) {
	t.Parallel()

	t.Run("paginates rules checkSuites checks reviews latestReviews threads labels timeline and pmc", func(t *testing.T) {
		t.Parallel()
		opsSeen := make(map[string]int)
		var mu sync.Mutex

		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, fStr, _, _ := parseArgs(args)
				mu.Lock()
				opsSeen[op]++
				mu.Unlock()
				anchor := `"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `"`
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"headObj": map[string]any{
							"__typename":    "Commit",
							"oid":           testHeadOID,
							"committedDate": "2026-12-17T17:55:00Z",
							"checkSuites": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "hs1"},
								"nodes":    []any{},
							},
							"statusCheckRollup": map[string]any{
								"state": "SUCCESS",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "hc1"},
									"nodes":    []any{},
								},
							},
						},
						"potentialMergeCommit": map[string]any{
							"oid":           testPMCOID,
							"committedDate": "2026-12-17T17:56:00Z",
							"checkSuites": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "ps1"},
								"nodes":    []any{},
							},
							"statusCheckRollup": map[string]any{
								"state": "SUCCESS",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "pc1"},
									"nodes":    []any{},
								},
							},
						},
						"baseRef": map[string]any{
							"branchProtectionRule": map[string]any{
								"requiresStatusChecks": true,
								"requiredStatusChecks": []any{
									map[string]any{"context": "CI / test", "app": map[string]any{"slug": "github-actions", "databaseId": 15368}},
								},
								"requiredStatusCheckContexts": []any{"CI / test"},
							},
							"rules": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "r1"},
								"nodes": []any{
									map[string]any{"type": "PULL_REQUEST", "parameters": map[string]any{"__typename": "PullRequestParameters"}},
								},
							},
						},
						"reviews": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rv1"},
							"nodes":    []any{},
						},
						"latestOpinionatedReviews": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "lr1"},
							"nodes":    []any{},
						},
						"reviewThreads": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "th1"},
							"nodes":    []any{},
						},
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "lb1"},
							"nodes":    []any{},
						},
						"timelineItems": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "tl1"},
							"nodes":    []any{},
						},
					}))}, nil

				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil

				case "PaginateRules":
					body := `{"data":{"repository":{` + anchor + `,"baseRef":{"rules":{"pageInfo":{"hasNextPage":false,"endCursor":"r2"},"nodes":[{"type":"REQUIRED_STATUS_CHECKS","parameters":{"__typename":"RequiredStatusChecksParameters","strictRequiredStatusChecksPolicy":true,"requiredStatusChecks":[{"context":"CI / test","integrationId":15368}]}}]}}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateCheckSuites":
					cid := fStr["commitOid"]
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","targetCommit":{"__typename":"Commit","oid":"` + cid + `","checkSuites":{"pageInfo":{"hasNextPage":false,"endCursor":"s2"},"nodes":[{"id":"CS_` + cid[:4] + `","status":"COMPLETED","conclusion":"SUCCESS","createdAt":"2026-12-17T17:56:00Z","updatedAt":"2026-12-17T17:57:00Z","app":{"slug":"github-actions","databaseId":15368},"workflowRun":{"id":"WFR_1","runNumber":1,"runAttempt":1,"event":"pull_request","workflow":{"databaseId":500,"name":"CI","resourcePath":"/owner/repo/actions/workflows/ci.yml"}}}]}},"pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `"}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateChecks":
					cid := fStr["commitOid"]
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","targetCommit":{"__typename":"Commit","oid":"` + cid + `","statusCheckRollup":{"state":"SUCCESS","contexts":{"pageInfo":{"hasNextPage":false,"endCursor":"c2"},"nodes":[{"__typename":"CheckRun","id":"CR_` + cid[:4] + `","name":"CI / test","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-17T17:56:00Z","completedAt":"2026-12-17T17:57:00Z","detailsUrl":"https://github.com/owner/repo/actions/runs/1","isRequired":true,"checkSuite":{"id":"CS_` + cid[:4] + `","status":"COMPLETED","conclusion":"SUCCESS","app":{"slug":"github-actions","databaseId":15368},"workflowRun":{"id":"WFR_1","runNumber":1,"runAttempt":1,"event":"pull_request","workflow":{"databaseId":500,"name":"CI"}}}},{"__typename":"StatusContext","id":"SC_1","context":"lint","state":"SUCCESS","createdAt":"2026-12-17T17:56:00Z","updatedAt":"2026-12-17T17:57:00Z","targetUrl":"https://ci.example.test/1","isRequired":false}]}}},"pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `"}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateReviews":
					body := `{"data":{"repository":{` + anchor + `,"reviews":{"pageInfo":{"hasNextPage":false,"endCursor":"rv2"},"nodes":[{"id":"PRR_1","fullDatabaseId":"101","state":"APPROVED","submittedAt":"2026-12-17T17:58:00Z","authorAssociation":"MEMBER","commit":{"oid":"` + testHeadOID + `"},"author":{"__typename":"User","login":"reviewer","databaseId":2002}}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateLatestReviews":
					body := `{"data":{"repository":{` + anchor + `,"latestOpinionatedReviews":{"pageInfo":{"hasNextPage":false,"endCursor":"lr2"},"nodes":[{"id":"PRR_1","fullDatabaseId":"101","state":"APPROVED","submittedAt":"2026-12-17T17:58:00Z","authorAssociation":"MEMBER","commit":{"oid":"` + testHeadOID + `"},"author":{"__typename":"User","login":"reviewer","databaseId":2002}}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateThreads":
					body := `{"data":{"repository":{` + anchor + `,"reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":"th2"},"nodes":[{"id":"PRRT_1","isResolved":true,"isOutdated":false,"path":"a.go","line":10,"firstComment":{"nodes":[{"fullDatabaseId":"501","authorAssociation":"MEMBER","author":{"__typename":"User","login":"reviewer","databaseId":2002}}]},"lastComment":{"nodes":[{"fullDatabaseId":"502"}]}}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateLabels":
					body := `{"data":{"repository":{` + anchor + `,"labels":{"pageInfo":{"hasNextPage":false,"endCursor":"lb2"},"nodes":[{"name":"ready"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil

				case "PaginateTimeline":
					body := `{"data":{"repository":{` + anchor + `,"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":"tl2"},"nodes":[{"__typename":"CommentDeletedEvent","id":"CDE_1","createdAt":"2026-12-17T17:50:00Z","actor":{"__typename":"User","login":"octocat","databaseId":1001},"deletedCommentAuthor":{"__typename":"User","login":"octocat","databaseId":1001}},{"__typename":"LabeledEvent","id":"LE_1","createdAt":"2026-12-17T17:58:00Z","label":{"name":"ready"},"actor":{"__typename":"User","login":"reviewer","databaseId":2002}},{"__typename":"ReviewDismissedEvent","id":"RDE_1","createdAt":"2026-12-17T17:51:00Z","previousReviewState":"APPROVED","review":{"id":"PRR_0","fullDatabaseId":"90","state":"DISMISSED","submittedAt":"2026-12-17T17:40:00Z","commit":{"oid":"` + testBaseOID + `"},"author":{"__typename":"User","login":"other","databaseId":3003}}}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				t.Fatalf("unexpected op %q", op)
				return ghexec.Result{}, nil
			},
		}

		client := NewClient(ClientOptions{Runner: runner})
		res, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
		if err != nil {
			t.Fatalf("full pagination fetch failed: %v", err)
		}
		if !res.MultiPage || res.ConfirmPasses != 2 {
			t.Fatalf("MultiPage=%v ConfirmPasses=%d, want true/2", res.MultiPage, res.ConfirmPasses)
		}
		if len(res.Snapshot.BaseRef.Rules) != 2 || !res.Snapshot.BaseRef.RulesComplete {
			t.Errorf("rules = %+v complete=%v", res.Snapshot.BaseRef.Rules, res.Snapshot.BaseRef.RulesComplete)
		}
		if len(res.Snapshot.Reviews) != 1 || len(res.Snapshot.LatestOpinionatedReviews) != 1 {
			t.Errorf("reviews=%d latest=%d", len(res.Snapshot.Reviews), len(res.Snapshot.LatestOpinionatedReviews))
		}
		if len(res.Snapshot.ReviewThreads) != 1 || len(res.Snapshot.Labels) != 1 {
			t.Errorf("threads=%d labels=%d", len(res.Snapshot.ReviewThreads), len(res.Snapshot.Labels))
		}
		if len(res.Snapshot.CommentDeletions) != 1 || len(res.Snapshot.LabelEvents) != 1 || len(res.Snapshot.ReviewDismissals) != 1 {
			t.Errorf("timeline dels=%d labels=%d dismissals=%d", len(res.Snapshot.CommentDeletions), len(res.Snapshot.LabelEvents), len(res.Snapshot.ReviewDismissals))
		}
	})

	t.Run("multi-page green fingerprint churn fails transient after 3 attempts", func(t *testing.T) {
		t.Parallel()
		passNum := 0
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					passNum++
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":    []any{map[string]any{"name": fmt.Sprintf("label-%d", passNum)}},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateLabels":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":"c2"},"nodes":[]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		_, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
		if !errors.Is(err, ErrTransient) {
			t.Fatalf("multi-page churn got %v, want ErrTransient", err)
		}
	})

	t.Run("pagination cap hit marks snapshot permanently incomplete", func(t *testing.T) {
		t.Parallel()
		pageNum := 0
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":    []any{map[string]any{"name": "l0"}},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateLabels":
					pageNum++
					body := fmt.Sprintf(`{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"%s","headRefOid":"%s","labels":{"pageInfo":{"hasNextPage":true,"endCursor":"c%d"},"nodes":[{"name":"l%d"}]}}}}}`, testBaseOID, testHeadOID, pageNum+1, pageNum)
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		client := NewClient(ClientOptions{Runner: runner})
		res, err := client.FetchPRSnapshot(context.Background(), defaultReq(t))
		if err != nil {
			t.Fatalf("expected snapshot marked incomplete rather than transport error, got %v", err)
		}
		if res.Snapshot.Complete || !res.Snapshot.IncompletePermanent {
			t.Fatalf("expected permanent incomplete snapshot, got complete=%v perm=%v reasons=%v",
				res.Snapshot.Complete, res.Snapshot.IncompletePermanent, res.Snapshot.IncompleteReasons)
		}
	})

	t.Run("runner error classification and error type methods", func(t *testing.T) {
		t.Parallel()
		rlErr := &RateLimitedError{NextAllowedAtUnix: 1700000100, Reason: "http_429"}
		if !errors.Is(rlErr, budget.ErrRateLimited) || !strings.Contains(rlErr.Error(), "1700000100") {
			t.Errorf("RateLimitedError = %q", rlErr.Error())
		}
		incPerm := &IncompleteError{Permanent: true, Reason: "cap", Err: errors.New("boom")}
		if !errors.Is(incPerm, ErrPermanentIncomplete) || !strings.Contains(incPerm.Error(), "boom") {
			t.Errorf("IncompleteError perm = %q", incPerm.Error())
		}
		incTrans := &IncompleteError{Permanent: false, Reason: "timeout"}
		if !errors.Is(incTrans, ErrTransient) || incTrans.Error() != "timeout" {
			t.Errorf("IncompleteError trans = %q", incTrans.Error())
		}

		for _, tc := range []struct {
			name    string
			runErr  error
			res     ghexec.Result
			wantErr error
		}{
			{"invalid_env", ghexec.ErrInvalidEnv, ghexec.Result{}, ghexec.ErrInvalidEnv},
			{"gh_not_found", ghexec.ErrGHNotFound, ghexec.Result{}, ghexec.ErrGHNotFound},
			{"canceled", context.Canceled, ghexec.Result{}, context.Canceled},
			{"timed_out", ghexec.ErrTimedOut, ghexec.Result{}, ErrTransient},
			{"slots_full", ghexec.ErrSlotsExhausted, ghexec.Result{}, ErrTransient},
			{"auth_stderr", &ghexec.ExitError{ExitCode: 1, Stderr: []byte("not logged into any hosts")}, ghexec.Result{Stderr: []byte("not logged into any hosts")}, budget.ErrAuthOrNotFound},
			{"plain_exit", &ghexec.ExitError{ExitCode: 1}, ghexec.Result{Stderr: []byte("network glitch")}, ErrTransient},
		} {
			got := classifyRunnerError(tc.runErr, tc.res)
			if !errors.Is(got, tc.wantErr) {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.wantErr)
			}
		}
	})

	t.Run("negative validation paths for ProbeViewer Identity TipBootstrap DoctorProbe LoadQuery and GitRemote", func(t *testing.T) {
		t.Parallel()
		// LoadQuery missing file
		if _, err := LoadQuery("does_not_exist.graphql"); err == nil {
			t.Error("expected error for missing query file")
		}

		// ResolveGitBinary not found and default os.Stat
		if _, err := ResolveGitBinary(func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }); !errors.Is(err, ErrGitNotFound) {
			t.Errorf("ResolveGitBinary not found got %v", err)
		}
		if _, err := ResolveGitBinary(nil); err != nil && !errors.Is(err, ErrGitNotFound) {
			t.Errorf("ResolveGitBinary(nil) unexpected error: %v", err)
		}

		// ResolveOriginRepo error paths
		if _, _, _, err := ResolveOriginRepo(context.Background(), "/tmp/bad\x00dir", nil, nil); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("NUL workdir got %v", err)
		}
		if _, _, _, err := ResolveOriginRepo(context.Background(), "", func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }, nil); !errors.Is(err, ErrGitNotFound) {
			t.Errorf("missing git got %v", err)
		}
		okStat := func(p string) (os.FileInfo, error) {
			if p == "/usr/bin/git" {
				return fakeFileInfo{mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		}
		if _, _, _, err := ResolveOriginRepo(context.Background(), "", okStat, func(context.Context, string, []string, ...string) ([]byte, error) {
			return nil, errors.New("not a git repository")
		}); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("runner error got %v", err)
		}

		// ProbeViewer / ResolveRepoIdentity / TipBootstrap / DoctorProbeRepo error cases
		nullRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "ViewerProbe":
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"viewer":null}}`)}, nil
				case "ResolveRepoIdentity":
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":null}}`)}, nil
				case "TipBootstrap":
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","pullRequest":null}}}`)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		cNull := NewClient(ClientOptions{Runner: nullRunner})
		if _, err := cNull.ProbeViewer(context.Background(), "ghe.example.com"); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ProbeViewer bad host got %v", err)
		}
		if _, err := cNull.ProbeViewer(context.Background(), config.DefaultHost); !errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Errorf("ProbeViewer null viewer got %v", err)
		}
		if _, err := cNull.ResolveRepoIdentity(context.Background(), "ghe.example.com", "owner", "repo"); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ResolveRepoIdentity bad host got %v", err)
		}
		if _, err := cNull.ResolveRepoIdentity(context.Background(), config.DefaultHost, "-bad", "repo"); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("ResolveRepoIdentity bad slug got %v", err)
		}
		if _, err := cNull.ResolveRepoIdentity(context.Background(), config.DefaultHost, "owner", "repo"); !errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Errorf("ResolveRepoIdentity null repo got %v", err)
		}
		if _, err := cNull.TipBootstrap(context.Background(), "ghe.example.com", "owner", "repo", 1); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("TipBootstrap bad host got %v", err)
		}
		if _, err := cNull.TipBootstrap(context.Background(), config.DefaultHost, "-bad", "repo", 1); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("TipBootstrap bad slug got %v", err)
		}
		if _, err := cNull.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 0); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("TipBootstrap pr=0 got %v", err)
		}
		if _, err := cNull.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 1); !errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Errorf("TipBootstrap null pr got %v", err)
		}

		// DoctorProbeRepo repo-only (PR == 0) and error propagation.
		repoOnlyRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				if op == "ResolveRepoIdentity" {
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false}}}`)}, nil
				}
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","pullRequest":null}}}`)}, nil
			},
		}
		cRepoOnly := NewClient(ClientOptions{Runner: repoOnlyRunner})
		docOnly, err := cRepoOnly.DoctorProbeRepo(context.Background(), DoctorProbeRequest{
			Host: config.DefaultHost, Owner: "owner", Repo: "repo", PR: 0,
		})
		if err != nil || docOnly.PRProbed || docOnly.Identity.RepoID != 100000001 {
			t.Errorf("DoctorProbeRepo repo-only got (%+v, %v)", docOnly, err)
		}
		if _, err := cRepoOnly.DoctorProbeRepo(context.Background(), DoctorProbeRequest{
			Host: config.DefaultHost, Owner: "owner", Repo: "repo", PR: 42,
		}); !errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Errorf("DoctorProbeRepo missing PR got %v", err)
		}
		if _, err := cNull.DoctorProbeRepo(context.Background(), DoctorProbeRequest{
			Host: config.DefaultHost, Owner: "owner", Repo: "repo", PR: 0,
		}); !errors.Is(err, budget.ErrAuthOrNotFound) {
			t.Errorf("DoctorProbeRepo missing repo got %v", err)
		}

		// TipBootstrap with mergeCommit populated and malformed BigInt
		bootMergeRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false,"pullRequest":{"state":"MERGED","baseRefName":"main","baseRefOid":"`+testBaseOID+`","headRefOid":"`+testHeadOID+`","mergeCommit":{"oid":"`+testMergeOID+`"}}}}}`)}, nil
			},
		}
		bootRes, err := NewClient(ClientOptions{Runner: bootMergeRunner}).TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 42)
		if err != nil || bootRes.MergeCommitOID != testMergeOID {
			t.Errorf("TipBootstrap merged got (%+v, %v)", bootRes, err)
		}
		badIDRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":0,"nameWithOwner":"owner/repo","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"`+testBaseOID+`","headRefOid":"`+testHeadOID+`"}}}}`)}, nil
			},
		}
		cBadID := NewClient(ClientOptions{Runner: badIDRunner})
		if _, err := cBadID.ResolveRepoIdentity(context.Background(), config.DefaultHost, "owner", "repo"); !errors.Is(err, ErrPermanentIncomplete) {
			t.Errorf("bad BigInt ResolveRepoIdentity got %v", err)
		}
		if _, err := cBadID.TipBootstrap(context.Background(), config.DefaultHost, "owner", "repo", 42); !errors.Is(err, ErrPermanentIncomplete) {
			t.Errorf("bad BigInt TipBootstrap got %v", err)
		}
	})

	t.Run("single-page comment_score triggers 2-pass confirmation and non-paged oversize fails immediately", func(t *testing.T) {
		t.Parallel()
		singlePRCalls := 0
		commentCalls := 0
		runner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					singlePRCalls++
					// Zero paginated connections on SinglePR, only 1-page IssueComments.
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "IssueComments":
					commentCalls++
					body := `{"data":{"rateLimit":{"cost":1,"remaining":4889,"resetAt":"2026-12-17T19:00:00Z"},"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[{"id":"IC_1","fullDatabaseId":"777","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":null,"author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":null,"body":"sha=` + testHeadOID + ` score=95"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				t.Fatalf("unexpected op %q", op)
				return ghexec.Result{}, nil
			},
		}
		req := defaultReq(t)
		hp := req.UserConfig.Hosts[config.DefaultHost]
		hp.Reviewers = []config.ReviewerRule{{
			Name:            "score-bot",
			Mode:            config.ReviewerModeCommentScore,
			ActorType:       config.ActorTypeBot,
			DatabaseID:      999,
			ScoreBlockRegex: `sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)`,
			MinScore:        85,
		}}
		req.UserConfig.Hosts[config.DefaultHost] = hp

		res, err := NewClient(ClientOptions{Runner: runner}).FetchPRSnapshot(context.Background(), req)
		if err != nil {
			t.Fatalf("single-page comment_score fetch failed: %v", err)
		}
		if !res.MultiPage || res.ConfirmPasses != 2 || !res.IssueCommentsFetched || !res.Step2Ran {
			t.Fatalf("got MultiPage=%v ConfirmPasses=%d Comments=%v Step2=%v, want true/2/true/true",
				res.MultiPage, res.ConfirmPasses, res.IssueCommentsFetched, res.Step2Ran)
		}
		if singlePRCalls != 2 || commentCalls != 2 {
			t.Fatalf("calls singlePR=%d comments=%d, want 2/2", singlePRCalls, commentCalls)
		}

		// Non-paged CommitPolicyEntry oversize must NOT retry the 100 -> 25 -> 10 pageSize ladder.
		singlePRCalls2 := 0
		oversizeTreeRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				if op == "SinglePR" {
					singlePRCalls2++
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(nil))}, nil
				}
				return ghexec.Result{Oversize: true}, ghexec.ErrResponseOversize
			},
		}
		_, err = NewClient(ClientOptions{Runner: oversizeTreeRunner}).FetchPRSnapshot(context.Background(), defaultReq(t))
		var inc *IncompleteError
		if !errors.As(err, &inc) || !inc.Permanent || inc.Reason != "git_evidence_oversize" {
			t.Fatalf("non-paged oversize got %v, want permanent git_evidence_oversize", err)
		}
		if singlePRCalls2 != 1 {
			t.Fatalf("non-paged oversize looped SinglePR %d times, want 1", singlePRCalls2)
		}
	})

	t.Run("fail-closed malformed lastEditedAt unknown nodes missing follow-up connection and remote query/fragment", func(t *testing.T) {
		t.Parallel()
		// Malformed lastEditedAt + unknown context & timeline nodes.
		badNodesRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"headObj": map[string]any{
							"__typename":    "Commit",
							"oid":           testHeadOID,
							"committedDate": "2026-12-17T17:55:00Z",
							"checkSuites":   map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}, "nodes": []any{}},
							"statusCheckRollup": map[string]any{
								"state": "SUCCESS",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
									"nodes":    []any{nil, map[string]any{"__typename": "UnexpectedType"}},
								},
							},
						},
						"timelineItems": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{map[string]any{"__typename": "UnknownEvent"}},
						},
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":    []any{},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateLabels":
					// Follow-up page omits labels connection -> follow_up_page_missing:labels
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","labels":null}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				case "IssueComments":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[{"id":"IC_1","fullDatabaseId":"777","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":"not-rfc3339","author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":null,"body":"x"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		req := defaultReq(t)
		hp := req.UserConfig.Hosts[config.DefaultHost]
		hp.Reviewers = []config.ReviewerRule{{
			Name:            "score-bot",
			Mode:            config.ReviewerModeCommentScore,
			ActorType:       config.ActorTypeBot,
			DatabaseID:      999,
			ScoreBlockRegex: `sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)`,
			MinScore:        85,
		}}
		req.UserConfig.Hosts[config.DefaultHost] = hp

		res, err := NewClient(ClientOptions{Runner: badNodesRunner}).FetchPRSnapshot(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected transport error: %v", err)
		}
		if res.Snapshot.Complete || !res.Snapshot.IncompletePermanent {
			t.Fatalf("expected permanent incomplete snapshot, got complete=%v perm=%v", res.Snapshot.Complete, res.Snapshot.IncompletePermanent)
		}
		joined := strings.Join(res.Snapshot.IncompleteReasons, ",")
		for _, want := range []string{
			"unknown_status_check_context_node",
			"unknown_timeline_item_node",
			"follow_up_page_missing:labels",
			"invalid_comment_last_edited_at",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("IncompleteReasons %q missing %q", joined, want)
			}
		}

		// Remote query/fragment rejection and multi-@ userinfo redaction in git stderr.
		for _, bad := range []string{
			"https://github.com/owner/repo?foo=bar",
			"https://github.com/owner/repo#frag",
			"https://user:p@ssword@ghe.example.com/owner/repo.git",
		} {
			_, _, _, err := ParseGitRemoteURL(bad)
			if !errors.Is(err, ErrInvalidRepo) {
				t.Errorf("ParseGitRemoteURL(%q) got %v, want ErrInvalidRepo", bad, err)
			}
			if strings.Contains(err.Error(), "p@ssword") || strings.Contains(err.Error(), "user:") {
				t.Errorf("ParseGitRemoteURL leaked password with @: %v", err)
			}
		}
		redacted := sanitizeRemoteForError("fatal: could not read from https://alice:s@cret@github.com/owner/repo.git or git@github.com:owner/repo.git")
		if strings.Contains(redacted, "alice") || strings.Contains(redacted, "s@cret") || strings.Contains(redacted, "git@") {
			t.Errorf("sanitizeRemoteForError leaked credentials: %q", redacted)
		}

		// DoctorProbeRepo on closed PR reports Step2Ran=false, CommentScoreProbed=false, NeedsRulesetBaselineGuidance=false.
		closedDocRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "ResolveRepoIdentity":
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false}}}`)}, nil
				case "TipBootstrap":
					return ghexec.Result{Stdout: httpInclude(200, nil, `{"data":{"repository":{"fullDatabaseId":"100000001","nameWithOwner":"owner/repo","isArchived":false,"pullRequest":{"state":"CLOSED","baseRefName":"main","baseRefOid":"`+testBaseOID+`","headRefOid":"`+testHeadOID+`","mergeCommit":null}}}}`)}, nil
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{"state": "CLOSED", "viewerPermission": "WRITE", "baseRef": map[string]any{"branchProtectionRule": nil, "rules": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}}}}))}, nil
				}
				t.Fatalf("unexpected op %q on closed PR doctor probe", op)
				return ghexec.Result{}, nil
			},
		}
		docRes, err := NewClient(ClientOptions{Runner: closedDocRunner}).DoctorProbeRepo(context.Background(), DoctorProbeRequest{
			Host: config.DefaultHost, Owner: "owner", Repo: "repo", PR: 42,
			UserConfig: req.UserConfig, UserConfigSHA256: req.UserConfigSHA256,
		})
		if err != nil {
			t.Fatalf("DoctorProbeRepo closed PR: %v", err)
		}
		if docRes.Step2Ran || docRes.CommentScoreProbed || docRes.NeedsRulesetBaselineGuidance {
			t.Fatalf("closed PR DoctorProbeRepo unexpected flags: %+v", docRes)
		}
	})

	t.Run("fail-closed on null list elements across GraphQL node slices and comment edit edge cases", func(t *testing.T) {
		t.Parallel()

		// Null elements in checkSuites, rules, reviews, latestOpinionatedReviews, reviewThreads, labels, and issueComments.
		nullNodesRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"headObj": map[string]any{
							"__typename":    "Commit",
							"oid":           testHeadOID,
							"committedDate": "2026-12-17T17:55:00Z",
							"checkSuites": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
								"nodes":    []any{nil},
							},
							"statusCheckRollup": map[string]any{
								"state": "SUCCESS",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
									"nodes":    []any{},
								},
							},
						},
						"baseRef": map[string]any{
							"branchProtectionRule": map[string]any{
								"requiresStatusChecks":        true,
								"requiredStatusChecks":        []any{nil},
								"requiredStatusCheckContexts": []any{},
							},
							"rules": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
								"nodes":    []any{nil},
							},
						},
						"reviews": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{nil},
						},
						"latestOpinionatedReviews": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{nil},
						},
						"reviewThreads": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes": []any{
								nil,
								map[string]any{
									"id":           "PRRT_NULL_CHILD",
									"isResolved":   false,
									"isOutdated":   false,
									"path":         "a.go",
									"firstComment": map[string]any{"nodes": []any{nil}},
									"lastComment":  map[string]any{"nodes": []any{nil}},
								},
							},
						},
						"labels": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
							"nodes":    []any{nil},
						},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "IssueComments":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[null,{"id":"IC_EMPTY","fullDatabaseId":"778","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":"","author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":null,"body":"x"}]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}

		req := defaultReq(t)
		hp := req.UserConfig.Hosts[config.DefaultHost]
		hp.Reviewers = []config.ReviewerRule{{
			Name:            "score-bot",
			Mode:            config.ReviewerModeCommentScore,
			ActorType:       config.ActorTypeBot,
			DatabaseID:      999,
			ScoreBlockRegex: `sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9]+)`,
			MinScore:        85,
		}}
		req.UserConfig.Hosts[config.DefaultHost] = hp

		res, err := NewClient(ClientOptions{Runner: nullNodesRunner}).FetchPRSnapshot(context.Background(), req)
		if err != nil {
			t.Fatalf("null nodes transport error: %v", err)
		}
		if res.Snapshot.Complete || !res.Snapshot.IncompletePermanent {
			t.Fatalf("expected permanent incomplete snapshot on null nodes, got complete=%v perm=%v", res.Snapshot.Complete, res.Snapshot.IncompletePermanent)
		}
		joined := strings.Join(res.Snapshot.IncompleteReasons, ",")
		for _, want := range []string{
			"null_node:head_check_suites",
			"null_node:branch_protection_required_checks",
			"null_node:rules",
			"null_node:reviews",
			"null_node:latest_opinionated_reviews",
			"null_node:review_threads",
			"null_node:review_thread_comments",
			"null_node:labels",
			"null_node:issue_comments",
			"invalid_comment_last_edited_at",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("IncompleteReasons %q missing %q", joined, want)
			}
		}

		// IssueComment with editor != nil and lastEditedAt == null must fail closed.
		editorWithoutTimestamp := `{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[{"id":"IC_ED","fullDatabaseId":"779","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":null,"author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":{"__typename":"User","login":"someone","databaseId":42},"body":"x"}]}}}}`
		_, _, _, badReasons, parseErr := parseIssueCommentsPage([]byte(editorWithoutTimestamp))
		if parseErr != nil {
			t.Fatalf("parseIssueCommentsPage: %v", parseErr)
		}
		if !containsString(badReasons, "invalid_comment_last_edited_at") {
			t.Fatalf("expected invalid_comment_last_edited_at when editor!=nil and lastEditedAt==null, got %v", badReasons)
		}

		// Positive: lastEditedAt == null and editor == null is valid unedited comment.
		cleanComment := `{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","comments":{"pageInfo":{"hasNextPage":false,"endCursor":"ic1"},"nodes":[{"id":"IC_OK","fullDatabaseId":"780","createdAt":"2026-12-17T17:58:00Z","lastEditedAt":null,"author":{"__typename":"Bot","login":"score-bot","databaseId":999},"editor":null,"body":"x"}]}}}}`
		_, _, comments, badClean, parseErr := parseIssueCommentsPage([]byte(cleanComment))
		if parseErr != nil || len(badClean) != 0 || len(comments) != 1 || comments[0].LastEditedAtUnix != nil {
			t.Fatalf("clean unedited comment got (len=%d, bad=%v, err=%v)", len(comments), badClean, parseErr)
		}

		// Follow-up pagination page containing null checkSuite/rule/label nodes fails closed.
		nullPaginateRunner := &fakeGHRunner{
			handler: func(args []string) (ghexec.Result, error) {
				_, op, _, _, _ := parseArgs(args)
				switch op {
				case "SinglePR":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeOpenSinglePRJSON(map[string]any{
						"headObj": map[string]any{
							"__typename":    "Commit",
							"oid":           testHeadOID,
							"committedDate": "2026-12-17T17:55:00Z",
							"checkSuites":   map[string]any{"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "cs1"}, "nodes": []any{}},
							"statusCheckRollup": map[string]any{
								"state": "SUCCESS",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
									"nodes":    []any{},
								},
							},
						},
						"baseRef": map[string]any{
							"branchProtectionRule": map[string]any{
								"requiresStatusChecks":        false,
								"requiredStatusChecks":        []any{},
								"requiredStatusCheckContexts": []any{},
							},
							"rules": map[string]any{"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "r1"}, "nodes": []any{}},
						},
						"labels": map[string]any{"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "l1"}, "nodes": []any{}},
					}))}, nil
				case "CommitPolicyEntry":
					return ghexec.Result{Stdout: httpInclude(200, nil, makeCommitEntriesJSON([]map[string]any{}))}, nil
				case "PaginateRules":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","baseRef":{"rules":{"pageInfo":{"hasNextPage":false,"endCursor":"r2"},"nodes":[null]}}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				case "PaginateCheckSuites":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","targetCommit":{"__typename":"Commit","oid":"` + testHeadOID + `","checkSuites":{"pageInfo":{"hasNextPage":false,"endCursor":"cs2"},"nodes":[null]}},"pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `"}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				case "PaginateLabels":
					body := `{"data":{"repository":{"fullDatabaseId":"100000001","pullRequest":{"state":"OPEN","baseRefName":"main","baseRefOid":"` + testBaseOID + `","headRefOid":"` + testHeadOID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":"l2"},"nodes":[null]}}}}}`
					return ghexec.Result{Stdout: httpInclude(200, nil, body)}, nil
				}
				return ghexec.Result{}, nil
			},
		}
		resPag, err := NewClient(ClientOptions{Runner: nullPaginateRunner}).FetchPRSnapshot(context.Background(), defaultReq(t))
		if err != nil {
			t.Fatalf("null paginate transport error: %v", err)
		}
		pagJoined := strings.Join(resPag.Snapshot.IncompleteReasons, ",")
		for _, want := range []string{"null_node:rules", "null_node:head_check_suites", "null_node:labels"} {
			if !strings.Contains(pagJoined, want) {
				t.Errorf("paginated IncompleteReasons %q missing %q", pagJoined, want)
			}
		}

		// Non-scheme SCP remotes with colon passwords or multi-@ userinfo must never leak credentials.
		for _, tc := range []struct {
			raw    string
			secret string
		}{
			{"user:secret_pass@ghe.example.com:owner/repo", "secret_pass"},
			{"alice@corp@ghe.example.com:owner/repo", "alice"},
			{"alice@corp@ghe.example.com:owner/repo", "corp"},
			{"user:secret_pass@github.com:owner/repo", "secret_pass"},
		} {
			_, _, _, err := ParseGitRemoteURL(tc.raw)
			if !errors.Is(err, ErrInvalidRepo) {
				t.Errorf("ParseGitRemoteURL(%q) got %v, want ErrInvalidRepo", tc.raw, err)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Errorf("ParseGitRemoteURL(%q) leaked %q in error: %v", tc.raw, tc.secret, err)
			}
		}
		redactedSCP := sanitizeRemoteForError("fatal: could not read from 'user:secret_pass@ghe.example.com:owner/repo' or alice@corp@ghe.example.com:owner/repo")
		for _, secret := range []string{"secret_pass", "user:", "alice", "corp"} {
			if strings.Contains(redactedSCP, secret) {
				t.Errorf("sanitizeRemoteForError leaked %q: %q", secret, redactedSCP)
			}
		}
		if !strings.Contains(redactedSCP, "ghe.example.com:owner/repo") {
			t.Errorf("sanitizeRemoteForError stripped host/path unexpectedly: %q", redactedSCP)
		}
	})
}
