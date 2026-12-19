<p align="center">
  <img src="docs/doorman.png" width="128" alt="Gopher doorman tipping his cap and holding a door open">
</p>
<h1 align="center">doorman</h1>

<p align="center">
  <strong>A quiet, read-only GitHub pull request watcher for Bellhop.</strong>
</p>

The `doorman` CLI lets coding agents wait for CI, reviews, and merge readiness without spending turns polling GitHub. The background watcher sends updates to Bellhop's local `external.sock` when a PR needs attention or finishes.

## Design Boundaries

- **100% pure Go standard library (`CGO_ENABLED=0` compatible):** zero third-party Go modules.
- **100% read-only toward GitHub:** never merges, approves, labels, or posts comments.
- **Zero credential storage:** delegates authentication to the user's already-authenticated `gh` CLI (`>= 2.106.0`) or an explicitly supplied `GH_TOKEN`.
- **Body-free verdicts:** emits structured `doorman.verdict.v1` JSON metadata without persisting or printing raw comment or review prose.

## Build

```sh
CGO_ENABLED=0 go build -o doorman ./cmd/doorman
```

## Commands

### `doorman status`

Evaluate a pull request once at a point in time and print a body-free `doorman.verdict.v1` JSON document to stdout.

```sh
doorman status --repo OWNER/REPO --pr 42 [--head <40-hex-sha>] [--base main] [--phase review|merge] [--repo-id <uint64>]
```

Use `--workdir <dir>` instead of `--repo` to resolve `origin` on `github.com`.

### `doorman wait`

Poll a pinned pull-request head quietly until it settles green, hits an actionable blocker, reaches a terminal state, or times out.

```sh
doorman wait --repo OWNER/REPO --pr 42 --head <40-hex-sha> --phase review|merge \
  [--base main] [--repo-id <uint64>] [--timeout 8m] [--exit-on-human-gate]
```

### `doorman doctor`

Verify the local environment read-only: support directory permissions, `~/.config/doorman/config.json`, `gh` binary and version, auth provenance (without printing tokens), `heartbeat.json`, GraphQL viewer access, optional repository/PR policy probes, and Bellhop `external.sock` ping.

```sh
doorman doctor [--repo OWNER/REPO [--pr 42]] [--require-bellhop] [--json]
```

### `doorman track`

Manage persistent tracked pull requests stored crash-atomically in `~/Library/Application Support/doorman/registry.json` (up to 10 concurrent watches, always using the canonical `~/.config/doorman/config.json`):

```sh
doorman track add --repo OWNER/REPO --pr 42 --head <40-hex-sha> \
  [--base main] [--phase merge|review] [--worktree /abs/path] [--workstream <id>]

doorman track remove --watch-uid <uuid>
doorman track remove --repo-id <uint64> --pr 42
doorman track remove --repo OWNER/REPO --pr 42

doorman track list [--json]
```

- `track add` resolves the immutable 64-bit repository `repo_id` online and prints a JSON receipt containing `repo_id`, `wire_id`, and `watch_uid`.
- `track remove --watch-uid` and `track remove --repo-id --pr` operate completely offline and are idempotent (exiting `0` even if already retired).

### `doorman sweep`

Run, inspect, or manage the background batched GraphQL sweep daemon:

```sh
doorman sweep run [--interval 60s] [--once] [--idle-exit] [--log-file /abs/path/to/sweep.log]
doorman sweep status [--json]
doorman sweep install [--interval 60s] [--bin /abs/path/to/doorman] [--json]
doorman sweep uninstall [--json]
```

- **LaunchAgent supervision (`sweep install` / `sweep uninstall`):** Installs `dev.doorman.sweep` at `~/Library/LaunchAgents/dev.doorman.sweep.plist` (`KeepAlive: { SuccessfulExit: false }`, `RunAtLoad: true`, `ThrottleInterval: 30`, `ProcessType: Background`, clean `HOME`/`PATH`-only environment), configures rotating logs at `~/Library/Logs/doorman/sweep.log` (1 MiB × 3 files, `0700` dir / `0600` files), and loads/unloads via `launchctl bootstrap` / `bootout` in `gui/<uid>`. `sweep uninstall` is idempotent.
- **On-demand draining (`sweep run --idle-exit`):** Exits `0` once zero active watches remain and every unexpired recent terminal notice has been acknowledged by Bellhop.
- **Health reporting (`sweep status`):** Reports daemon lock liveness (`sweep.lock`), active watch count, stuck `gh` child PIDs, overdue watches, and last Bellhop delivery error from `heartbeat.json`.

### `doorman version` & `doorman help`

Print the binary version or command summary.

## Exit Codes

Exit code `2` is intentionally unused so Go runtime panic exits cannot be confused with CLI errors.

| Exit Code | Meaning |
|---:|---|
| `0` | Success (`review_passed`, `ready_to_merge`, or successful subcommand) |
| `10` | `changes_requested` (review feedback or unresolved threads) |
| `11` | `ci_failed` (active-scope check failure) |
| `12` | `conflict` (merge conflict) |
| `13` | `stale_head` (PR head moved away from pinned `--head`) |
| `14` | `merged` (expected head merged into expected base with non-null `merge_commit_oid`) |
| `15` | `merged_different_head` (merged under a different head, wrong base, or missing merge commit) |
| `16` | `closed` (PR closed without merging) |
| `17` | `needs_update` (PR branch behind base in merge phase) |
| `18` | `awaiting_human` (human gate encountered with `--exit-on-human-gate`) |
| `19` | `incomplete_snapshot` (incomplete, unreadable, or transient-exhausted snapshot evidence) |
| `20` | Policy, usage, configuration, auth, or `repo_id_mismatch` error |
| `124` | `wait` deadline elapsed while still pending |
| `130` | Interrupted by `SIGINT` |
| `143` | Terminated by `SIGTERM` |

## Bellhop `external.sock` Integration

`doorman sweep` transmits level-triggered `bellhop.external.v1` JSON snapshots over `~/Library/Application Support/Bellhop/external.sock` (one EOF-delimited request per Unix socket connection, bounded to at most 12 notices and 16 KiB UTF-8 JSON):

- Enable **Settings → General → Show external signals** in Bellhop to activate the listener.
- Withdrawing a notice requires no delete RPC: omitting a PR from the next snapshot clears its card immediately.
- Already-acknowledged active notices carry `"reconcile": true` on subsequent ticks so Bellhop restarts restore live cards silently without re-chiming.
- If Bellhop is offline, `doorman sweep` keeps running cleanly, records the delivery error in `heartbeat.json`, and delivers current live state on the next tick after Bellhop reconnects.

## Local Paths

- `~/.config/doorman/config.json` — canonical user policy configuration (`doorman.config.v1`).
- `~/Library/Application Support/doorman/` — `0700` state directory holding `registry.json`, `registry.lock`, `sweep.lock`, `heartbeat.json`, and rate-limit cooldown state.
- `~/Library/Logs/doorman/sweep.log` — `0700` log directory and `0600` size-rotating sweep logs (`.1`, `.2`).
- `~/Library/LaunchAgents/dev.doorman.sweep.plist` — `0600` macOS LaunchAgent property list installed by `doorman sweep install`.

## Agent Workflow Skill

See [`skills/pr-wait/SKILL.md`](skills/pr-wait/SKILL.md) for the agent workflow covering the hot review loop, runner-loss classification on exit `11`, `ws` parking with immutable handover tuples, unexpected PR close handling, cold `--repo-id` merge verification, and post-merge local install receipts.

## Verification

```sh
test -z "$(gofmt -l .)"
go vet ./...
CGO_ENABLED=0 go build ./...
go test -count=1 -race -cover ./...
(cd testdata/external-v1 && shasum -a 256 -c SHA256SUMS)
```

## License

MIT — see [LICENSE](LICENSE).
