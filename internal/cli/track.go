package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/github"
	"github.com/HMetcalfeW/doorman/internal/registry"
	"github.com/HMetcalfeW/doorman/internal/sweep"
)

// TrackAddReceipt is the JSON receipt emitted by `doorman track add`.
type TrackAddReceipt struct {
	Schema        string     `json:"schema"`
	Action        string     `json:"action"`
	Host          string     `json:"host"`
	RepoID        uint64     `json:"repo_id"`
	CanonicalRepo string     `json:"canonical_repo"`
	PR            int        `json:"pr"`
	WireID        string     `json:"wire_id"`
	WatchUID      string     `json:"watch_uid"`
	ExpectedBase  string     `json:"expected_base"`
	ExpectedHead  string     `json:"expected_head"`
	Phase         eval.Phase `json:"phase"`
	Worktree      string     `json:"worktree,omitempty"`
	Workstream    string     `json:"workstream,omitempty"`
}

// TrackRemoveReceipt is the JSON receipt emitted by `doorman track remove`.
type TrackRemoveReceipt struct {
	Schema         string `json:"schema"`
	Action         string `json:"action"`
	Removed        bool   `json:"removed"`
	WireID         string `json:"wire_id,omitempty"`
	WatchUID       string `json:"watch_uid,omitempty"`
	SnapshotPushed bool   `json:"snapshot_pushed"`
}

// TrackListReport is the JSON output of `doorman track list --json`.
type TrackListReport struct {
	Schema          string                           `json:"schema"`
	Watches         []*registry.WatchRecord          `json:"watches"`
	RecentTerminals []*registry.RecentTerminalRecord `json:"recent_terminals"`
	Heartbeat       *registry.Heartbeat              `json:"heartbeat,omitempty"`
}

func runTrack(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) == 0 {
		printTrackUsage(stderr)
		return ExitPolicyError
	}
	if isHelpArg(args[0]) {
		printCommandHelp(stdout, "track", nil)
		return ExitOK
	}
	switch args[0] {
	case "add":
		return runTrackAdd(args[1:], stdout, stderr, deps)
	case "remove":
		return runTrackRemove(args[1:], stdout, stderr, deps)
	case "list":
		return runTrackList(args[1:], stdout, stderr, deps)
	default:
		fmt.Fprintf(stderr, "doorman track: unknown subcommand %q\n", args[0])
		printTrackUsage(stderr)
		return ExitPolicyError
	}
}

func printTrackUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: doorman track <add|remove|list> [flags]")
}

func runTrackAdd(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("track add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	hostFlag := fs.String("host", config.DefaultHost, "GitHub host; only github.com is supported")
	repoFlag := fs.String("repo", "", "Repository as OWNER/REPO; mutually exclusive with --workdir")
	workdirFlag := fs.String("workdir", "", "Git checkout whose origin names the repository when --repo is omitted; empty means the current directory")
	prFlag := fs.String("pr", "", "Pull request number (required)")
	headFlag := fs.String("head", "", "Pinned head commit SHA, 40 lowercase hex (required)")
	baseFlag := fs.String("base", "main", "Expected base branch; must be listed in allowed_base_branches")
	worktreeFlag := fs.String("worktree", "", "Absolute local worktree path recorded with the watch (optional)")
	workstreamFlag := fs.String("workstream", "", "Local workstream ID recorded with the watch (optional)")
	phaseFlag := fs.String("phase", string(eval.PhaseMerge), "Evaluation phase (merge|review)")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman track add: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}
	if err := validateHostFlag(*hostFlag); err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	prNum, err := parsePRFlag(*prFlag, true)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	if !isValidHeadSHA(*headFlag) {
		fmt.Fprintf(stderr, "doorman track add: --head is required and must be 40 lowercase hex chars\n")
		return ExitPolicyError
	}
	phase, err := parsePhaseFlag(*phaseFlag, true)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	if err := registry.ValidateWorktree(*worktreeFlag); err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	if err := registry.ValidateWorkstream(*workstreamFlag); err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	// Persistent watches always load exclusively the canonical user config.
	userCfg, _, err := config.LoadUserConfig(homeDir, "")
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	hostPolicy, ok := userCfg.Hosts[*hostFlag]
	if !ok {
		fmt.Fprintf(stderr, "doorman track add: missing host policy for %q\n", *hostFlag)
		return ExitPolicyError
	}
	if err := validateBaseFlag(*baseFlag, hostPolicy.AllowedBaseBranches); err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	owner, repo, err := resolveRepoTarget(ctx, *repoFlag, *workdirFlag, deps)
	if err != nil {
		if code := sigExitCode(); code != 0 {
			return code
		}
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}

	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	budgetStore, err := budget.NewStore(regStore.SupportDir(), *hostFlag)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	if nextAllowed, active, bErr := budgetStore.CheckCooldown(deps.Clock.Now().UTC().Unix()); bErr != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", bErr)
		return ExitPolicyError
	} else if active {
		fmt.Fprintf(stderr, "doorman track add: github rate limit cooldown active until %d\n", nextAllowed)
		return ExitPolicyError
	}
	fetcher, closeFetcher, err := deps.FetcherFactory(FetcherOptions{
		HomeDir:    homeDir,
		SupportDir: regStore.SupportDir(),
		Budget:     budgetStore,
		Now:        deps.Clock.Now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	if closeFetcher != nil {
		defer closeFetcher()
	}

	// Online identity lookup resolves the immutable 64-bit repository fullDatabaseId.
	ident, err := fetcher.ResolveRepoIdentity(ctx, *hostFlag, owner, repo)
	if code := sigExitCode(); code != 0 {
		return code
	}
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: resolve repository identity: %v\n", err)
		return ExitPolicyError
	}
	if ident.RepoID == 0 {
		fmt.Fprintf(stderr, "doorman track add: repository identity missing fullDatabaseId\n")
		return ExitPolicyError
	}
	canonicalRepo := ident.NameWithOwner
	if canonicalRepo == "" {
		canonicalRepo = owner + "/" + repo
	} else if _, _, slugErr := github.ValidateRepoSlug(canonicalRepo); slugErr != nil {
		fmt.Fprintf(stderr, "doorman track add: invalid repository name %q: %v\n", externalwire.Filter(canonicalRepo), slugErr)
		return ExitPolicyError
	}

	wireID := registry.WireID(ident.RepoID, prNum)
	freshUID, err := registry.NewWatchUID()
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}
	nowUnix := deps.Clock.Now().UTC().Unix()

	var finalUID string
	err = regStore.Update(func(reg *registry.Registry) error {
		existing, exists := reg.Watches[wireID]
		if !exists && len(reg.Watches) >= registry.MaxConcurrentWatches {
			return registry.ErrWatchCapacityFull
		}

		if exists && existing != nil &&
			existing.ExpectedHead == *headFlag &&
			existing.ExpectedBase == *baseFlag &&
			existing.Phase == phase {
			existing.CanonicalRepo = canonicalRepo
			existing.Worktree = *worktreeFlag
			existing.Workstream = *workstreamFlag
			if existing.ActiveNotice != nil {
				existing.ActiveNotice.Worktree = *worktreeFlag
			}
			finalUID = existing.WatchUID
		} else {
			if exists && existing != nil && existing.ExpectedHead != *headFlag {
				delete(reg.CommentHighWater, wireID)
			}
			finalUID = freshUID
			reg.Watches[wireID] = &registry.WatchRecord{
				WatchUID:            freshUID,
				Host:                *hostFlag,
				RepoID:              ident.RepoID,
				CanonicalRepo:       canonicalRepo,
				PR:                  prNum,
				ExpectedBase:        *baseFlag,
				ExpectedHead:        *headFlag,
				Phase:               phase,
				Worktree:            *worktreeFlag,
				Workstream:          *workstreamFlag,
				HeadFirstSeenAtUnix: nowUnix,
			}
		}
		// Immediately supersede any retained terminal notice on the same wire_id.
		reg.DeleteRecentTerminal(wireID)
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman track add: %v\n", err)
		return ExitPolicyError
	}

	receipt := TrackAddReceipt{
		Schema:        "doorman.track.v1",
		Action:        "added",
		Host:          *hostFlag,
		RepoID:        ident.RepoID,
		CanonicalRepo: canonicalRepo,
		PR:            prNum,
		WireID:        wireID,
		WatchUID:      finalUID,
		ExpectedBase:  *baseFlag,
		ExpectedHead:  *headFlag,
		Phase:         phase,
		Worktree:      *worktreeFlag,
		Workstream:    *workstreamFlag,
	}
	if err := writeJSONLine(stdout, receipt); err != nil {
		fmt.Fprintf(stderr, "doorman track add: write output: %v\n", err)
		return ExitPolicyError
	}
	return ExitOK
}

func runTrackRemove(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("track remove", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	hostFlag := fs.String("host", config.DefaultHost, "GitHub host; only github.com is supported")
	repoFlag := fs.String("repo", "", "Repository as OWNER/REPO, resolved to its ID on GitHub; use with --pr")
	repoIDFlag := fs.String("repo-id", "", "Repository fullDatabaseId; needs no GitHub call; use with --pr")
	prFlag := fs.String("pr", "", "Pull request number; use with --repo or --repo-id")
	watchUIDFlag := fs.String("watch-uid", "", "Watch UUID; needs no GitHub call and is idempotent; excludes --repo, --repo-id and --pr")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman track remove: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}
	if err := validateHostFlag(*hostFlag); err != nil {
		fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
		return ExitPolicyError
	}

	var (
		byWatchUID  bool
		watchUID    string
		targetWire  string
		owner, repo string
		prNum       int
		err         error
	)

	if *watchUIDFlag != "" {
		if *repoFlag != "" || *repoIDFlag != "" || *prFlag != "" {
			fmt.Fprintln(stderr, "doorman track remove: --watch-uid cannot be combined with --repo, --repo-id, or --pr")
			return ExitPolicyError
		}
		watchUID, err = registry.ValidateWatchUID(*watchUIDFlag)
		if err != nil {
			fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
			return ExitPolicyError
		}
		byWatchUID = true
	} else {
		if (*repoFlag == "" && *repoIDFlag == "") || (*repoFlag != "" && *repoIDFlag != "") {
			fmt.Fprintln(stderr, "doorman track remove: specify either --watch-uid or exactly one of --repo or --repo-id with --pr")
			return ExitPolicyError
		}
		prNum, err = parsePRFlag(*prFlag, true)
		if err != nil {
			fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
			return ExitPolicyError
		}
		if *repoIDFlag != "" {
			repoID, idErr := parseRepoIDFlag(*repoIDFlag)
			if idErr != nil {
				fmt.Fprintf(stderr, "doorman track remove: %v\n", idErr)
				return ExitPolicyError
			}
			targetWire = registry.WireID(repoID, prNum)
		} else {
			owner, repo, err = github.ValidateRepoSlug(*repoFlag)
			if err != nil {
				fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
				return ExitPolicyError
			}
		}
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman track remove: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
		return ExitPolicyError
	}

	ctx, cleanupSig, sigExitCode := setupSignalContext(deps)
	defer cleanupSig()

	if !byWatchUID && *repoFlag != "" {
		budgetStore, bErr := budget.NewStore(regStore.SupportDir(), *hostFlag)
		if bErr != nil {
			fmt.Fprintf(stderr, "doorman track remove: %v\n", bErr)
			return ExitPolicyError
		}
		if nextAllowed, active, cErr := budgetStore.CheckCooldown(deps.Clock.Now().UTC().Unix()); cErr != nil {
			fmt.Fprintf(stderr, "doorman track remove: %v\n", cErr)
			return ExitPolicyError
		} else if active {
			fmt.Fprintf(stderr, "doorman track remove: github rate limit cooldown active until %d\n", nextAllowed)
			return ExitPolicyError
		}
		fetcher, closeFetcher, fErr := deps.FetcherFactory(FetcherOptions{
			HomeDir:    homeDir,
			SupportDir: regStore.SupportDir(),
			Budget:     budgetStore,
			Now:        deps.Clock.Now,
		})
		if fErr != nil {
			fmt.Fprintf(stderr, "doorman track remove: %v\n", fErr)
			return ExitPolicyError
		}
		if closeFetcher != nil {
			defer closeFetcher()
		}
		ident, idErr := fetcher.ResolveRepoIdentity(ctx, *hostFlag, owner, repo)
		if code := sigExitCode(); code != 0 {
			return code
		}
		if idErr != nil {
			fmt.Fprintf(stderr, "doorman track remove: resolve repository identity: %v\n", idErr)
			return ExitPolicyError
		}
		if ident.RepoID == 0 {
			fmt.Fprintf(stderr, "doorman track remove: repository identity missing fullDatabaseId\n")
			return ExitPolicyError
		}
		targetWire = registry.WireID(ident.RepoID, prNum)
	}

	if code := sigExitCode(); code != 0 {
		return code
	}

	var removed bool
	var removedWire, removedUID string

	err = regStore.Update(func(reg *registry.Registry) error {
		if byWatchUID {
			for wid, w := range reg.Watches {
				if w != nil && w.WatchUID == watchUID {
					delete(reg.Watches, wid)
					delete(reg.CommentHighWater, wid)
					removed = true
					removedWire = wid
					removedUID = watchUID
					break
				}
			}
			return nil
		}
		if w, ok := reg.Watches[targetWire]; ok {
			delete(reg.Watches, targetWire)
			delete(reg.CommentHighWater, targetWire)
			removed = true
			removedWire = targetWire
			if w != nil {
				removedUID = w.WatchUID
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doorman track remove: %v\n", err)
		return ExitPolicyError
	}

	// Preserve the single-writer external.sock invariant: push an immediate
	// snapshot ONLY when sweep.lock can be acquired non-blocking (sweep stopped).
	snapshotPushed := false
	if removed {
		lock, lockErr := regStore.TryAcquireSweepLock()
		if lockErr == nil {
			defer lock.Release()
			pushed, pushErr := sweep.PushCurrentSnapshot(ctx, homeDir, regStore, deps.ExternalSender, deps.Clock.Now().UTC().Unix())
			if code := sigExitCode(); code != 0 {
				return code
			}
			if pushErr == nil && pushed {
				snapshotPushed = true
			}
		} else if !errors.Is(lockErr, registry.ErrSweepLockHeld) {
			fmt.Fprintf(stderr, "doorman track remove: acquire sweep lock: %v\n", lockErr)
			return ExitPolicyError
		}
	}

	receipt := TrackRemoveReceipt{
		Schema:         "doorman.track.v1",
		Action:         "removed",
		Removed:        removed,
		WireID:         removedWire,
		WatchUID:       removedUID,
		SnapshotPushed: snapshotPushed,
	}
	if !removed && byWatchUID {
		receipt.WatchUID = watchUID
	} else if !removed && targetWire != "" {
		receipt.WireID = targetWire
	}
	if err := writeJSONLine(stdout, receipt); err != nil {
		fmt.Fprintf(stderr, "doorman track remove: write output: %v\n", err)
		return ExitPolicyError
	}
	return ExitOK
}

func runTrackList(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("track list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	jsonFlag := fs.Bool("json", false, "Emit a JSON report")

	if code, done := parseFlags(fs, args, stdout, stderr); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "doorman track list: unexpected positional arguments: %v\n", fs.Args())
		return ExitPolicyError
	}

	homeDir, err := deps.HomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doorman track list: resolve home directory: %v\n", err)
		return ExitPolicyError
	}
	regStore, err := registry.NewStore(homeDir)
	if err != nil {
		fmt.Fprintf(stderr, "doorman track list: %v\n", err)
		return ExitPolicyError
	}
	reg, err := regStore.Load()
	if err != nil {
		fmt.Fprintf(stderr, "doorman track list: %v\n", err)
		return ExitPolicyError
	}
	hb, hbExists, hbErr := regStore.ReadHeartbeat()
	if hbErr != nil {
		fmt.Fprintf(stderr, "doorman track list: %v\n", hbErr)
		return ExitPolicyError
	}

	wireIDs := make([]string, 0, len(reg.Watches))
	for wid := range reg.Watches {
		wireIDs = append(wireIDs, wid)
	}
	sort.Strings(wireIDs)

	watches := make([]*registry.WatchRecord, 0, len(wireIDs))
	for _, wid := range wireIDs {
		if w := reg.Watches[wid]; w != nil {
			watches = append(watches, w)
		}
	}
	terminals := reg.RecentTerminals
	if terminals == nil {
		terminals = []*registry.RecentTerminalRecord{}
	}

	if *jsonFlag {
		rep := TrackListReport{
			Schema:          "doorman.track.list.v1",
			Watches:         watches,
			RecentTerminals: terminals,
		}
		if hbExists {
			rep.Heartbeat = hb
		}
		if err := writeJSONLine(stdout, rep); err != nil {
			fmt.Fprintf(stderr, "doorman track list: write output: %v\n", err)
			return ExitPolicyError
		}
		return ExitOK
	}

	fmt.Fprintf(stdout, "Active watches (%d/%d):\n", len(watches), registry.MaxConcurrentWatches)
	for _, w := range watches {
		noticeKind := "none"
		if w.ActiveNotice != nil {
			noticeKind = externalwire.Filter(string(w.ActiveNotice.Kind))
		}
		fmt.Fprintf(stdout, "  %s  %s#%d  phase=%s  head=%s  uid=%s  notice=%s\n",
			externalwire.Filter(registry.WireID(w.RepoID, w.PR)),
			externalwire.Filter(w.CanonicalRepo),
			w.PR,
			externalwire.Filter(string(w.Phase)),
			externalwire.Filter(shortSHA(w.ExpectedHead)),
			externalwire.Filter(w.WatchUID),
			noticeKind)
	}
	fmt.Fprintf(stdout, "Recent terminals (%d):\n", len(terminals))
	for _, rt := range terminals {
		fmt.Fprintf(stdout, "  %s  kind=%s  notified=%v\n",
			externalwire.Filter(rt.WireID),
			externalwire.Filter(string(rt.Kind)),
			rt.Notified)
	}
	if hbExists && hb != nil {
		fmt.Fprintf(stdout, "Heartbeat: status=%s stuck_gh_pids=%s overdue_watches=%d",
			externalwire.Filter(hb.Status), formatIntList(hb.StuckGHPIDs), len(hb.OverdueWatches))
		if hb.LastBellhopError != "" {
			fmt.Fprintf(stdout, " last_bellhop_error=%q", externalwire.Filter(hb.LastBellhopError))
		}
		fmt.Fprintln(stdout)
	} else {
		fmt.Fprintln(stdout, "Heartbeat: none")
	}
	return ExitOK
}

func writeJSONLine(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func formatIntList(vals []int) string {
	if len(vals) == 0 {
		return "none"
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}
