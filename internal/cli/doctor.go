package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/events"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	minGHMajor        = 2
	minGHMinor        = 106
	maxHeartbeatBytes = 32768
	// Above gh's default page of 30, so that the count says something.
	eventListLimit = 100
)

var ghVersionRegex = regexp.MustCompile(`gh version (\d+)\.(\d+)\.(\d+)`)

// DoctorCheck describes one diagnostic check executed by `doorman doctor`.
type DoctorCheck struct {
	Name     string `json:"name"`
	Status   string `json:"status"` // "pass", "warn", "fail", "skip"
	Detail   string `json:"detail"`
	Guidance string `json:"guidance,omitempty"`
}

// DoctorReport is the body-free, credential-free structured output of `doorman doctor`.
type DoctorReport struct {
	Schema string        `json:"schema"`
	Host   string        `json:"host"`
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

func runDoctor(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	hostFlag := fs.String("host", config.DefaultHost, "GitHub host; only github.com is supported")
	repoFlag := fs.String("repo", "", "Repository to probe as OWNER/REPO (optional)")
	prFlag := fs.String("pr", "", "Open pull request to probe (optional; requires --repo)")
	configFlag := fs.String("config", "", "Absolute path to a config file inside ~/.config/doorman/; empty loads config.json there")
	jsonFlag := fs.Bool("json", false, "Emit a JSON report")
	requireBellhopFlag := fs.Bool("require-bellhop", false, "Fail if Bellhop's external.sock is unreachable")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman doctor: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}
	if err := validateHostFlag(*hostFlag); err != nil {
		fmt.Fprintf(stderr, "doorman doctor: %v\n", err)
		return ExitPolicyError
	}

	var owner, repo string
	if *repoFlag != "" {
		var err error
		owner, repo, err = github.ValidateRepoSlug(*repoFlag)
		if err != nil {
			fmt.Fprintf(stderr, "doorman doctor: %v\n", err)
			return ExitPolicyError
		}
	} else if *prFlag != "" {
		fmt.Fprintln(stderr, "doorman doctor: --pr requires --repo")
		return ExitPolicyError
	}
	prNum, err := parsePRFlag(*prFlag, false)
	if err != nil {
		fmt.Fprintf(stderr, "doorman doctor: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	report := DoctorReport{
		Schema: "doorman.doctor.v1",
		Host:   *hostFlag,
		OK:     true,
		Checks: make([]DoctorCheck, 0, 9),
	}
	addCheck := func(c DoctorCheck) {
		if c.Status == "fail" {
			report.OK = false
		}
		report.Checks = append(report.Checks, c)
	}

	// 1. Resolve home directory and support directory.
	homeDir, err := deps.HomeDir()
	if err != nil {
		addCheck(DoctorCheck{Name: "support_dir", Status: "fail", Detail: fmt.Sprintf("resolve home dir: %v", err)})
		return emitDoctorReport(stdout, report, *jsonFlag)
	}
	supportDir, err := ghexec.EnsureSupportDir(homeDir)
	if err != nil {
		addCheck(DoctorCheck{
			Name:     "support_dir",
			Status:   "fail",
			Detail:   err.Error(),
			Guidance: "Ensure ~/Library/Application Support/doorman is a 0700 directory owned by your user and not a symlink.",
		})
	} else {
		addCheck(DoctorCheck{Name: "support_dir", Status: "pass", Detail: "verified 0700 support directory"})
	}

	// 2. Validate user config.json.
	userCfg, userSHA, cfgErr := config.LoadUserConfig(homeDir, *configFlag)
	if cfgErr != nil {
		addCheck(DoctorCheck{
			Name:     "user_config",
			Status:   "fail",
			Detail:   cfgErr.Error(),
			Guidance: "Fix ~/.config/doorman/config.json schema or pass a valid path inside ~/.config/doorman/.",
		})
	} else {
		addCheck(DoctorCheck{Name: "user_config", Status: "pass", Detail: "valid doorman.config.v1"})
	}

	// 3. Verify gh binary and minimum version >= 2.106.0.
	var ghRunner ghexec.Runner
	var closeGH func()
	if supportDir != "" {
		var ghBin string
		ghRunner, ghBin, closeGH, err = deps.GHRunnerFactory(homeDir, supportDir)
		if err != nil {
			addCheck(DoctorCheck{
				Name:     "gh_version",
				Status:   "fail",
				Detail:   err.Error(),
				Guidance: "Install GitHub CLI gh >= 2.106.0 in /opt/homebrew/bin, /usr/local/bin, or an absolute PATH directory.",
			})
		} else {
			if closeGH != nil {
				defer closeGH()
			}
			verRes, verErr := ghRunner.Run(ctx, []string{"--version"})
			if code := sigExitCode(); code != 0 {
				return code
			}
			if verErr != nil {
				addCheck(DoctorCheck{Name: "gh_version", Status: "fail", Detail: fmt.Sprintf("gh --version failed: %v", verErr)})
			} else if verStr, ok := checkMinGHVersion(string(verRes.Stdout)); !ok {
				addCheck(DoctorCheck{
					Name:     "gh_version",
					Status:   "fail",
					Detail:   fmt.Sprintf("unsupported gh version %q (binary: %s)", verStr, ghBin),
					Guidance: "Upgrade gh to version 2.106.0 or newer.",
				})
			} else {
				addCheck(DoctorCheck{Name: "gh_version", Status: "pass", Detail: fmt.Sprintf("gh %s (%s)", verStr, ghBin)})
			}
		}
	}

	// 4. Verify credential provenance without printing tokens.
	if ghRunner != nil {
		authRes, authErr := ghRunner.Run(ctx, []string{"auth", "status", "--hostname", *hostFlag, "--active", "--no-refresh"})
		if code := sigExitCode(); code != 0 {
			return code
		}
		provenance := detectAuthProvenance(deps.AmbientEnv())
		if authErr != nil {
			addCheck(DoctorCheck{
				Name:     "gh_auth",
				Status:   "fail",
				Detail:   fmt.Sprintf("gh auth status failed (%s)", provenance),
				Guidance: "Authenticate with `gh auth login --hostname github.com` or provide a valid GH_TOKEN.",
			})
		} else {
			_ = authRes
			addCheck(DoctorCheck{Name: "gh_auth", Status: "pass", Detail: fmt.Sprintf("authenticated via %s", provenance)})
		}
	}

	// 5. Inspect heartbeat.json for stuck gh PIDs when present.
	if supportDir != "" {
		addCheck(checkHeartbeatFile(filepath.Join(supportDir, "heartbeat.json")))
	}

	// 6. Probe GraphQL auth and optional repository/PR diagnostics.
	if supportDir != "" && cfgErr == nil {
		budgetStore, bErr := budget.NewStore(supportDir, *hostFlag)
		if bErr != nil {
			addCheck(DoctorCheck{Name: "graphql_auth", Status: "fail", Detail: bErr.Error()})
		} else {
			fetcher, closeFetcher, fErr := deps.FetcherFactory(FetcherOptions{
				HomeDir:    homeDir,
				SupportDir: supportDir,
				Budget:     budgetStore,
				Now:        deps.Clock.Now,
			})
			if fErr != nil {
				addCheck(DoctorCheck{Name: "graphql_auth", Status: "fail", Detail: fErr.Error()})
			} else {
				if closeFetcher != nil {
					defer closeFetcher()
				}
				vp, vpErr := fetcher.ProbeViewer(ctx, *hostFlag)
				if code := sigExitCode(); code != 0 {
					return code
				}
				if vpErr != nil {
					addCheck(DoctorCheck{
						Name:     "graphql_auth",
						Status:   "fail",
						Detail:   vpErr.Error(),
						Guidance: "Verify GitHub token scopes include repository read access for GraphQL.",
					})
				} else {
					addCheck(DoctorCheck{
						Name:   "graphql_auth",
						Status: "pass",
						Detail: fmt.Sprintf("viewer=%s rate_limit_remaining=%d", vp.Login, vp.RateLimitRemaining),
					})
				}

				if owner != "" && repo != "" {
					probeRes, pErr := fetcher.DoctorProbeRepo(ctx, github.DoctorProbeRequest{
						Host:             *hostFlag,
						Owner:            owner,
						Repo:             repo,
						PR:               prNum,
						UserConfig:       userCfg,
						UserConfigSHA256: userSHA,
					})
					if code := sigExitCode(); code != 0 {
						return code
					}
					if pErr != nil {
						addCheck(DoctorCheck{
							Name:     "repo_probe",
							Status:   "fail",
							Detail:   fmt.Sprintf("%s/%s: %v", owner, repo, pErr),
							Guidance: "Verify repository access, base branch allowlist, and .doorman.json validity on the base branch.",
						})
					} else {
						detail := fmt.Sprintf("repo_id=%d name=%s", probeRes.Identity.RepoID, probeRes.Identity.NameWithOwner)
						if probeRes.PRProbed {
							detail += fmt.Sprintf(" pr=#%d step2_ran=%v repo_config=%v comment_score_probed=%v inventory=%s",
								prNum, probeRes.Step2Ran, probeRes.RepoConfigPresent, probeRes.CommentScoreProbed, probeRes.RequiredInventorySource)
						}
						if len(probeRes.IncompleteReasons) > 0 {
							detail += fmt.Sprintf(" incomplete_reasons=[%s]", strings.Join(probeRes.IncompleteReasons, ","))
						}
						guidance := ""
						status := "pass"
						switch {
						case len(probeRes.IncompleteReasons) > 0:
							status = "fail"
							if probeRes.NeedsRulesetBaselineGuidance {
								guidance = "Classic branchProtectionRule is unreadable for non-ADMIN viewer; if this repo uses Rulesets-only or unreadable protection, configure user checks.required_checks and set checks.trust_configured_required_baseline: true in ~/.config/doorman/config.json."
							} else {
								guidance = "Resolve the reported incomplete snapshot reasons before gating this repository."
							}
						case probeRes.PRProbed && !probeRes.Step2Ran:
							status = "warn"
							guidance = "PR is not open on a matching head, so cold-cache .doorman.json blob and comment_score probes were skipped; pass an open PR to exercise full policy and comment checks."
						}
						addCheck(DoctorCheck{
							Name:     "repo_probe",
							Status:   status,
							Detail:   detail,
							Guidance: guidance,
						})
					}
				}
			}
		}
	}

	// 7. Report whether the account has the events that wake `wait`.
	if cfgErr == nil {
		if !userCfg.Events.Enabled {
			addCheck(DoctorCheck{Name: "event_subscriptions", Status: "skip", Detail: "events.enabled is false"})
		} else if ghRunner != nil {
			check := checkEventSubscriptions(ctx, ghRunner)
			if code := sigExitCode(); code != 0 {
				return code
			}
			addCheck(check)
		}
	}

	// 8. Ping Bellhop external.sock (informational unless --require-bellhop).
	sockPath := ""
	if cfgErr == nil && userCfg.Notify.ExternalSocket != "" {
		sockPath = userCfg.Notify.ExternalSocket
	} else {
		sockPath = DefaultBellhopSocketPath(homeDir)
	}
	if pingErr := deps.SocketPinger(ctx, sockPath); pingErr != nil {
		if code := sigExitCode(); code != 0 {
			return code
		}
		status := "warn"
		if *requireBellhopFlag {
			status = "fail"
		}
		addCheck(DoctorCheck{
			Name:     "bellhop_socket",
			Status:   status,
			Detail:   fmt.Sprintf("external.sock unreachable: %v", pingErr),
			Guidance: "Enable Settings -> General -> Show external signals in Bellhop to receive sweep notices.",
		})
	} else {
		addCheck(DoctorCheck{Name: "bellhop_socket", Status: "pass", Detail: "bellhop external.sock ping ok"})
	}

	return emitDoctorReport(stdout, report, *jsonFlag)
}

// checkEventSubscriptions never fails the report, as events are optional.
func checkEventSubscriptions(ctx context.Context, runner ghexec.Runner) DoctorCheck {
	res, err := runner.Run(ctx, []string{
		"event", "subscription", "list", "--limit", strconv.Itoa(eventListLimit), "--json", "id",
	})
	// Entries stay undecoded, as no id may reach the report.
	var listed []json.RawMessage
	if err == nil {
		err = json.Unmarshal(res.Stdout, &listed)
	}
	if err != nil {
		return eventsUnavailable(err)
	}
	count := strconv.Itoa(len(listed))
	if len(listed) >= eventListLimit {
		count = fmt.Sprintf("%d or more", eventListLimit)
	}
	return DoctorCheck{Name: "event_subscriptions", Status: "pass", Detail: fmt.Sprintf("available, %s listed", count)}
}

// eventsUnavailable names the failure by its fallback word alone, so that no gh
// text reaches the report.
func eventsUnavailable(err error) DoctorCheck {
	status, stderr := -1, []byte(nil)
	var exitErr *ghexec.ExitError
	if errors.As(err, &exitErr) {
		status, stderr = exitErr.ExitCode, exitErr.Stderr
	}
	word := events.FallbackWord(status, stderr)
	// The catch-all word speaks of a stream, and listing opens none.
	if word == events.WordStreamDied {
		word = "list_failed"
	}
	check := DoctorCheck{Name: "event_subscriptions", Status: "warn", Detail: fmt.Sprintf("unavailable (%s)", word)}
	if word == events.WordNotEnabled {
		check.Guidance = "This account does not have the event subscriptions preview. Set events.enabled to false in ~/.config/doorman/config.json to silence wait's events message; wait polls either way."
	}
	return check
}

const maxVersionSnippetBytes = 80

func checkMinGHVersion(raw string) (string, bool) {
	m := ghVersionRegex.FindStringSubmatch(raw)
	if len(m) != 4 {
		return truncateSingleLine(raw, maxVersionSnippetBytes), false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return truncateSingleLine(raw, maxVersionSnippetBytes), false
	}
	ver := fmt.Sprintf("%d.%d.%d", maj, min, pat)
	if maj > minGHMajor || (maj == minGHMajor && min >= minGHMinor) {
		return ver, true
	}
	return ver, false
}

func truncateSingleLine(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if nl := strings.IndexAny(trimmed, "\r\n"); nl >= 0 {
		trimmed = strings.TrimSpace(trimmed[:nl])
	}
	if len(trimmed) > maxBytes {
		return trimmed[:maxBytes] + "..."
	}
	return trimmed
}

func detectAuthProvenance(ambient map[string]string) string {
	if strings.TrimSpace(ambient["GH_TOKEN"]) != "" {
		return "GH_TOKEN environment"
	}
	return "stored gh auth"
}

func checkHeartbeatFile(path string) DoctorCheck {
	raw, err := strictjson.ReadRegularFileBounded(path, maxHeartbeatBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DoctorCheck{Name: "heartbeat", Status: "skip", Detail: "no sweep heartbeat.json present"}
		}
		return DoctorCheck{Name: "heartbeat", Status: "warn", Detail: fmt.Sprintf("unreadable heartbeat.json: %v", err)}
	}
	val, err := strictjson.Parse(raw)
	if err != nil {
		return DoctorCheck{Name: "heartbeat", Status: "warn", Detail: fmt.Sprintf("malformed heartbeat.json: %v", err)}
	}
	obj, ok := val.Object()
	if !ok {
		return DoctorCheck{Name: "heartbeat", Status: "warn", Detail: "heartbeat.json root is not an object"}
	}
	if stuckVal, exists := obj["stuck_gh_pids"]; exists {
		if arr, ok := stuckVal.Array(); ok && len(arr) > 0 {
			pids := make([]string, 0, len(arr))
			for _, elem := range arr {
				if iv, ok := elem.Int64(); ok {
					pids = append(pids, strconv.FormatInt(iv, 10))
				}
			}
			return DoctorCheck{
				Name:     "heartbeat",
				Status:   "warn",
				Detail:   fmt.Sprintf("stuck gh PIDs reported: %s", strings.Join(pids, ",")),
				Guidance: "Inspect hung gh processes or restart doorman sweep; re-run `gh auth login` if an OAuth refresh was interrupted.",
			}
		}
	}
	statusStr := "ok"
	if sVal, exists := obj["status"]; exists {
		if s, ok := sVal.String(); ok && s != "" {
			statusStr = s
		}
	}
	return DoctorCheck{Name: "heartbeat", Status: "pass", Detail: fmt.Sprintf("sweep heartbeat status=%s stuck_gh_pids=0", statusStr)}
}

func emitDoctorReport(w io.Writer, report DoctorReport, asJSON bool) int {
	if asJSON {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(report)
		_, _ = w.Write(buf.Bytes())
	} else {
		for _, c := range report.Checks {
			fmt.Fprintf(w, "[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
			if c.Guidance != "" {
				fmt.Fprintf(w, "       guidance: %s\n", c.Guidance)
			}
		}
	}
	if !report.OK {
		return ExitPolicyError
	}
	return ExitOK
}
