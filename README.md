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
- **GitHub access:** Read-only toward GitHub, with one exception: `gh event listen` may create pull request event subscriptions on the user's account as a wake-up signal. Doorman never deletes or edits them and never changes a pull request or repository. It never merges, approves, labels, or posts comments. See [Event wake-ups](#event-wake-ups).
- **Zero credential storage:** delegates authentication to the user's already-authenticated `gh` CLI (`>= 2.106.0`) or an explicitly supplied `GH_TOKEN`.
- **Body-free verdicts:** emits structured `doorman.verdict.v1` JSON metadata without persisting or printing raw comment or review prose.

## Install

No release is published yet, so the `brew` and download commands below work from v0.1.0; until then, [build from source](#build-from-source).

```sh
brew install --cask HMetcalfeW/tap/doorman
```

Homebrew also installs `gh`. To watch pull requests in the background on macOS, run `doorman sweep install`.

### Upgrade

```sh
brew upgrade --cask HMetcalfeW/tap/doorman
doorman sweep install
```

The second command restarts the background watcher on the new version. Pass the same `--interval` again if you set one.

### Uninstall

```sh
doorman sweep uninstall
brew uninstall --cask HMetcalfeW/tap/doorman
```

Add `--zap` to the `brew` command to also remove doorman's configuration, state and logs.

### Download a release

Archives for macOS and Linux are on the [releases page](https://github.com/HMetcalfeW/doorman/releases). Each release signs `checksums.txt` with [cosign](https://github.com/sigstore/cosign) as this repository's release workflow. To check a download with cosign 3, put `checksums.txt`, `checksums.txt.sigstore.json` and your archive in one folder and run this in it:

```sh
id='^https://github\.com/HMetcalfeW/doorman/\.github/workflows/release\.yml@refs/(tags/v[^/]+|heads/main)$'
issuer=https://token.actions.githubusercontent.com

cosign verify-blob --certificate-identity-regexp "$id" --certificate-oidc-issuer "$issuer" \
  --bundle checksums.txt.sigstore.json checksums.txt &&
  shasum -a 256 --ignore-missing -c checksums.txt
```

On a Linux system without `shasum`, use `sha256sum --ignore-missing -c checksums.txt` as the last command.

You need `gh` installed too. Move the binary to where it will stay before running `doorman sweep install`, which records its path. The macOS binary has no Apple signature; if macOS blocks it, run `xattr -d com.apple.quarantine doorman` after checking it.

### Build from source

```sh
CGO_ENABLED=0 go build -o doorman ./cmd/doorman
```

## Commands

Run `doorman <command> [<subcommand>] --help` (or `-h`), or `doorman help <command> [<subcommand>]`, to list a command's flags and their defaults.

### `doorman status`

Evaluate a pull request once at a point in time and print a body-free `doorman.verdict.v1` JSON document to stdout.

```sh
doorman status --repo OWNER/REPO --pr 42 [--head <40-hex-sha>] [--base main] [--phase review|merge] \
  [--repo-id <uint64>] [--host github.com] [--config <path>]
```

`status`, `wait` and `track add` take `--workdir <dir>` instead of `--repo` to resolve `origin` on `github.com`; with neither, they use the current directory. `--host` accepts only `github.com`, the default. For `--config`, see [Configuration](#configuration).

### `doorman wait`

Poll a pinned pull-request head quietly until it settles green, hits an actionable blocker, reaches a terminal state, or times out.

```sh
doorman wait --repo OWNER/REPO --pr 42 --head <40-hex-sha> --phase review|merge \
  [--base main] [--repo-id <uint64>] [--timeout 8m] [--exit-on-human-gate] \
  [--host github.com] [--config <path>]
```

> **With no reviewers configured, a pass checks no review.** A `review_passed` or `ready_to_merge` verdict with `"reviewers": []` means that no reviewer or score was checked. See [Reviewers](#reviewers).

#### Event wake-ups

While it has something to wait for, `wait` also listens for pull request events with `gh event listen` and reads the PR again soon after one arrives. It can then end earlier on `merged`, `merged_different_head`, `closed`, `stale_head`, `conflict`, `changes_requested`, `needs_update`, `awaiting_human` or a failed check (`ci_failed`). A pass (`review_passed` or `ready_to_merge`) still comes only from the scheduled polls, and polling never stops, with one exception: an event read that hits a rate limit starts the shared cool-down, which holds the scheduled polls too. The extra reads, at most 20 per `wait`, add to your API use. A policy with a `comment_score` reviewer starts no listener and only polls.

This uses GitHub Event Streams, a public preview that needs a recent `gh`. Listening creates an event subscription on your account. Subscriptions expire after 24 hours, an account has a limited number of them, and doorman never deletes one.

With stored `gh` auth (no `GH_TOKEN`), a `gh event listen` process can stay running for up to about two minutes after `wait` exits. This is on purpose: doorman does not signal it, as it may be refreshing the token.

If events fail, `wait` prints one line to stderr, `doorman wait: events unavailable (<word>); polling`, and only polls until it ends; the next `wait` tries again. The word is `not_enabled`, `auth`, `limit`, `deleted` or `stream_died`. On an account without the preview, every pending `wait` that starts a listener prints that line. Set [`events.enabled`](#top-level-keys) to `false` to turn all of this off.

### `doorman doctor`

Verify the local environment read-only: support directory permissions, `~/.config/doorman/config.json`, `gh` binary and version, auth provenance (without printing tokens), `heartbeat.json`, GraphQL viewer access, optional repository/PR policy probes, and Bellhop `external.sock` ping.

```sh
doorman doctor [--repo OWNER/REPO [--pr 42]] [--require-bellhop] [--json] [--host github.com] [--config <path>]
```

The `event_subscriptions` check lists your account's event subscriptions (up to 100) to report whether [event wake-ups](#event-wake-ups) are available. It warns when the account does not have the preview and is skipped when `events.enabled` is `false`.

### `doorman track`

Manage persistent tracked pull requests stored crash-atomically in `~/Library/Application Support/doorman/registry.json` (up to 10 concurrent watches, always using the canonical `~/.config/doorman/config.json`):

```sh
doorman track add --repo OWNER/REPO --pr 42 --head <40-hex-sha> \
  [--base main] [--phase merge|review] [--worktree /abs/path] [--workstream <id>] [--host github.com]

doorman track remove --watch-uid <uuid>
doorman track remove --repo-id <uint64> --pr 42
doorman track remove --repo OWNER/REPO --pr 42 [--host github.com]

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

## Configuration

Doorman reads your policy from `~/.config/doorman/config.json`. The file is optional.

- `status`, `wait` and `doctor` accept `--config <path>` to read another file. The path must be absolute, inside `~/.config/doorman/`, and the file must exist. `track` and `sweep` always use `config.json`; the sweep reloads it on every tick.
- `~/.config/doorman` must be a real directory and the file a regular file, neither a symlink, and the file at most 64 KiB.
- Parsing is strict. Unknown or duplicate keys, trailing data, a byte-order mark, nesting deeper than 16 and a fraction where an integer is expected are all errors.

### Without a config file

- The only allowed base branch is `main`. `--base` defaults to `main`, and any other value is refused with exit `20`.
- **No reviewer or score is checked**, unless the base branch's [`.doorman.json`](#repository-file-doormanjson) adds a reviewer.
- No merge signal is required, the grace period is 45 seconds and the settle window is 15 seconds.
- [Event wake-ups](#event-wake-ups) are on.

A pass still needs no unresolved review thread and no change request from a maintainer on the current head, as well as the checks and, in the `merge` phase, GitHub's own merge requirements.

**A push does not clear a change request.** When the latest approving or change-requesting review from a maintainer, a configured reviewer or an allowed actor is a change request on an earlier commit, neither phase passes: a verdict that would have passed is `pending`, with `changes_requested_earlier_commit:LOGIN` in `blocked_by`. It clears when that account approves afterwards, or when that account's latest approval or change request is dismissed, which also clears its older requests on earlier commits; a later comment does not clear it. The PR author is excluded as for a change request on the head, and other outcomes are unaffected.

### Top-level keys

An omitted key takes its default.

| Key | Type | Default | Meaning |
|---|---|---|---|
| `schema` | string | required | Must be `doorman.config.v1`. |
| `grace_after_push_seconds` | integer, 0 to 600 | `45` | `wait` and `sweep` hold a pass until this long after they first saw the head. |
| `settle_window_seconds` | integer, 0 to 300 | `15` | `wait` and `sweep` hold a pass until it has stayed green this long. Unless this and the grace period are both `0`, they need two green observations. |
| `poll.min_interval_seconds` | integer, 15 to 300 | `30` | `wait`'s normal polling interval, jittered by up to 20%. |
| `poll.backoff_after_unchanged` | integer, 1 to 50 | `5` | Unchanged polls before `wait` slows down. |
| `poll.backoff_interval_seconds` | integer, 30 to 600 | `60` | The slower interval. |
| `poll.max_interval_seconds` | integer, 30 to 600 | `90` | Longest polling interval. Green progress also restarts after a gap between observations longer than three times this, or 300 seconds if that is more. |
| `poll.max_consecutive_errors` | integer, 1 to 20 | `6` | `wait` exits `19` after this many incomplete or failed reads in a row. |
| `policy.allow_head_config_diff` | boolean | `false` | When `false`, a PR that changes `.doorman.json` is refused with exit `20`. |
| `notify.external_socket` | string | `""` | Bellhop's socket. Empty means `~/Library/Application Support/Bellhop/external.sock`; otherwise an absolute path of at most 103 bytes. |
| `events.enabled` | boolean | `true` | `false` turns off [event wake-ups](#event-wake-ups) and the `doctor` check for them. Older versions of doorman reject a file with an `events` key, so remove it before downgrading. |
| `hosts` | object | `github.com` defaults | Per-host rules. If present it must be non-empty, and `github.com` is its only allowed key. |

The three poll intervals must satisfy `min_interval_seconds` <= `backoff_interval_seconds` <= `max_interval_seconds`.

### Host keys

These go under `hosts."github.com"`.

| Key | Type | Default | Meaning |
|---|---|---|---|
| `allowed_base_branches` | array of strings | `["main"]` | Base branches a PR may target. Replaces the default. Must be non-empty and unique; names use `A-Za-z0-9._/-`, up to 128 characters. |
| `allow_pr_workflow_reviewer` | boolean | `false` | Allow a reviewer that runs in GitHub Actions, whose workflow the PR itself may be able to change. |
| `checks.allow_empty` | boolean | `false` | Pass when there are no required checks and none have run. Otherwise that stays pending. |
| `checks.required_only` | boolean | `false` | Only pending required checks hold a pass. Needs `allow_non_required_fail`. |
| `checks.allow_non_required_fail` | boolean | `false` | A failed check that is not required does not fail the PR, and GitHub's `UNSTABLE` merge state is accepted. |
| `checks.fail_fast_review` | boolean | `false` | In `review` phase, `wait` and `sweep` report `ci_failed` at the first failure instead of after the other checks finish. |
| `checks.fail_fast_merge` | boolean | `true` | The same for `merge` phase. |
| `checks.trust_configured_required_baseline` | boolean | `false` | Rely on `required_checks` when GitHub's list of required checks cannot be read. Needs a non-empty `required_checks`. |
| `checks.required_checks` | array of objects | `[]` | Checks to require in addition to GitHub's. A missing one is pending. Entries must be unique. |
| `threads.outdated_policy` | `"block"` or `"ignore"` | `"block"` | Whether an unresolved outdated thread blocks. An unresolved current thread always does. |
| `reviewers` | array of objects | `[]` | [Reviewers](#reviewers) that must all pass. |
| `merge_signal` | object | `{"mode": "none"}` | [Extra authorization](#merge-signal) for `ready_to_merge`. |

A `required_checks` entry has these keys:

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string | required | Check name or status context. |
| `type` | `"any"`, `"check_run"` or `"status_context"` | `"any"` | Which kind of check satisfies it. |
| `app_database_id` | integer | `0` | Require this GitHub App. `0` accepts any; `status_context` cannot set it. |
| `workflow_database_id` | integer | `0` | Require this Actions workflow. `0` accepts any; otherwise `app_database_id` must be `15368` (GitHub Actions). |

### Reviewers

With `"reviewers": []`, a `review_passed` or `ready_to_merge` verdict means that no reviewer or score was checked.

Each reviewer has a unique `name` and a `mode`. Every configured reviewer must pass on the current head. A key that belongs to another mode is an error. Accounts and apps are identified by numeric ID: `actor_type` is `"User"` or `"Bot"`, and `database_id` and `app_database_id` are positive integers. `gh api users/LOGIN --jq .id` prints an account's ID (write a bot's login as `NAME%5Bbot%5D`), and `gh api repos/OWNER/REPO/commits/SHA/check-runs --jq '.check_runs[].app | {id, slug}'` lists the apps behind a commit's check runs.

A reviewer whose `app_database_id` is `15368`, or whose account is the `github-actions[bot]` (ID `41898282`), needs `allow_pr_workflow_reviewer`.

#### `formal_review`

Keys: `actor_type`, `database_id`.

Satisfied by a live GitHub **Approve** review from that account on the current head. An approval of an earlier commit does not count, and a dismissal or a later change request cancels it. A change request on the head gives `changes_requested`; one still outstanding on an earlier commit stays pending.

#### `check_run`

Keys: `app_database_id`, `check_name`, and optionally `workflow_database_id` (only with app `15368`).

Satisfied when at least one check run with that name from that app exists and every such run completed with `success`. Doorman reads GitHub's potential merge commit when it carries the PR's checks, and the head commit otherwise. A failed, cancelled, timed-out or action-required run gives `changes_requested`; a skipped, neutral, stale or missing one stays pending.

#### `comment_score`

Keys:

| Key | Type | Default | Meaning |
|---|---|---|---|
| `actor_type`, `database_id` | | required | The one account whose comments count. |
| `score_block_regex` | string | required | [Go regular expression](https://pkg.go.dev/regexp/syntax) with the named groups `sha` and `score`, each exactly once. |
| `min_score` | number | required | Lowest passing score. |
| `pending_block_regex` | string | none | Expression with one `sha` group that marks a review as still running. |

Satisfied when that account's **latest** PR conversation comment contains exactly one `score_block_regex` match whose `sha` is the **full 40-character lowercase head SHA**, with a `score` of at least `min_score`.

- Only the latest comment counts, by creation time. Any later comment from the account without a matching block, even a short reply, makes the reviewer pending again. Review bodies and inline thread comments are not read.
- **The PR author is not excluded.** If the configured account opened the PR, its own comment can satisfy the reviewer.
- `score` must be a plain decimal such as `92` or `92.5`.
- A `pending_block_regex` match for the head keeps the reviewer pending, even if the comment also has a score.
- A low or malformed score, two score blocks for the head, a comment edited by another account, an edited comment left without any score block, or a comment from the account deleted after its latest one was posted all give `changes_requested`. A newer score comment clears a deletion.

### Merge signal

The signal is required only in the `merge` phase. A change request on the current head from an account in `allowed_actors`, other than the PR author, blocks both phases; one still outstanding on an earlier commit holds both at `pending`.

| Key | Type | Default | Meaning |
|---|---|---|---|
| `mode` | `"none"`, `"approval"` or `"label"` | `"none"` | `approval` needs a current approval of the head from any one allowed actor other than the PR author. `label` needs a listed label on the PR that an allowed actor added last; a label is not tied to a commit. |
| `allowed_actors` | array of `{actor_type, database_id}` | `[]` | Required by `approval` and `label`. Cannot include `github-actions[bot]`. |
| `labels` | array of strings | `[]` | Required by `label`. |
| `allow_advisory_label` | boolean | `false` | Must be `true` to use `label`. |

### Repository file `.doorman.json`

A repository can tighten your policy with a `.doorman.json` at its root, read from the PR's **base** commit. It accepts only `schema` (`doorman.config.v1`, required), `checks.required_checks`, `threads.outdated_policy` and `reviewers`. It cannot loosen a required check you pinned or reuse one of your reviewer names, its Actions reviewers need your `allow_pr_workflow_reviewer`, and `"block"` wins over `"ignore"`.

### Example

This example sets every top-level and host key and uses all three reviewer modes. The IDs (`9000000001` to `9000000003`), check names and patterns are placeholders. Replace them with yours, and remove any reviewer, required check or merge signal you do not use: one that nothing satisfies keeps a PR from passing.

<!-- config-example -->
```json
{
  "schema": "doorman.config.v1",
  "grace_after_push_seconds": 45,
  "settle_window_seconds": 15,
  "poll": {
    "min_interval_seconds": 30,
    "backoff_after_unchanged": 5,
    "backoff_interval_seconds": 60,
    "max_interval_seconds": 90,
    "max_consecutive_errors": 6
  },
  "policy": { "allow_head_config_diff": false },
  "notify": { "external_socket": "" },
  "events": { "enabled": true },
  "hosts": {
    "github.com": {
      "allowed_base_branches": ["main"],
      "allow_pr_workflow_reviewer": false,
      "checks": {
        "allow_empty": false,
        "required_only": false,
        "allow_non_required_fail": false,
        "fail_fast_review": false,
        "fail_fast_merge": true,
        "trust_configured_required_baseline": false,
        "required_checks": [
          { "name": "test", "type": "check_run", "app_database_id": 15368 }
        ]
      },
      "threads": { "outdated_policy": "block" },
      "reviewers": [
        {
          "name": "maintainer",
          "mode": "formal_review",
          "actor_type": "User",
          "database_id": 9000000001
        },
        {
          "name": "scanner",
          "mode": "check_run",
          "app_database_id": 9000000002,
          "check_name": "code-scan"
        },
        {
          "name": "score-bot",
          "mode": "comment_score",
          "actor_type": "Bot",
          "database_id": 9000000003,
          "score_block_regex": "Head: (?P<sha>[0-9a-f]{40})\\s+Score: (?P<score>[0-9]+(?:\\.[0-9]+)?)/100",
          "min_score": 85,
          "pending_block_regex": "Review in progress: (?P<sha>[0-9a-f]{40})"
        }
      ],
      "merge_signal": {
        "mode": "approval",
        "allowed_actors": [{ "actor_type": "User", "database_id": 9000000001 }]
      }
    }
  }
}
```

With this `score-bot` pattern, a passing comment reads:

```text
Head: 0123456789abcdef0123456789abcdef01234567
Score: 92/100
```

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

The outcome codes `10` to `18` and `124` come from `wait`. `status` is a point-in-time read that exits `0` for any complete verdict, including one that is not ready, so read `outcome` instead of chaining on its exit code.

Exit `0` with `"reviewers": []` in a `review_passed` or `ready_to_merge` verdict means that no reviewer or score was checked. See [Reviewers](#reviewers).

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
