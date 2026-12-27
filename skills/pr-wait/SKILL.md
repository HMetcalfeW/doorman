---
name: pr-wait
description: "Wait quietly on GitHub pull request CI, automated review, and merge readiness with doorman, coordinate workstream parking and handover with ws, classify runner-loss failures before pushing commits, and verify merged close-out and local installs."
---

# PR Wait

Use `doorman` to block quietly on GitHub pull request gates without spending agent turns on manual polling loops, and pair it with `.workstreams/` (`ws`) and Bellhop's local `external.sock` bus for durable background tracking across sessions.

## Preconditions

- Run `doorman doctor --repo OWNER/REPO` whenever `gh` authentication, repository policy, or Bellhop socket health is uncertain.
- Pin the full 40-character lowercase commit SHA (`git rev-parse HEAD`) on every `doorman wait` and `doorman track add` call.
- When coordinating through a repository's `.workstreams/` queue, read the queue's `README.md` (`ws where`) and pass `--as <session-name>` on every mutating `ws` command.
- Read-only toward GitHub, with one exception: `gh event listen` may create pull request event subscriptions on the user's account as a wake-up signal. Doorman never deletes or edits them and never changes a pull request or repository. Keep every other GitHub mutation out of `doorman`; it emits body-free JSON verdicts on stdout.

## Phase 1: Hot Automated-Review Loop

1. Claim the workstream item (`ws claim <id> --as <name>`), open a draft PR, and record the review state with the exact head SHA:

```sh
ws state <id> review -m "PR #<N> (<full-40-hex-sha>)" --as <name>
```

2. Wait for automated review and CI checks on the pinned head:

```sh
doorman wait --repo OWNER/REPO --pr <N> --head <full-40-hex-sha> --base <expected_base> --phase review
```

3. Act strictly on the exit code and structured stdout verdict (`doorman.verdict.v1`):

- **Exit `0` (`review_passed`)**: Proceed to Phase 2 (parking).
- **Exit `11` (`ci_failed`)**: Inspect `checks.failures` in stdout JSON and **classify the failure cause before editing code or pushing commits**.
  - If the failure matches runner acquisition loss (covered by `.github/workflows/rerun-runner-loss.yml`), wait for the automatic same-SHA rerun to settle — or escalate if automatic retries are exhausted — rather than pushing needless commits.
  - If the failure is a real code or test defect, treat it with the defect loop below.
- **Exit `10` (`changes_requested`), real `11` (`ci_failed`), or `12` (`conflict`)**:
  - Check branch currency against `origin/main` (or `origin/<expected_base>`) and sync by **merge** (`git merge origin/main`), never by rebase.
  - Fix the defect in the warm session, push the new commit, log the round, and re-run `doorman wait` with the new full 40-hex `HEAD`:

```sh
ws log <id> "R2: addressed X; kept Y" --as <name>
doorman wait --repo OWNER/REPO --pr <N> --head <new-40-hex-sha> --base <expected_base> --phase review
```

  - A push does not clear a change request from a review. While `blocked_by` holds `changes_requested_earlier_commit:<login>`, `wait` cannot pass and may exit `124`. It clears only when that account approves, or when that account's latest approval or change request is dismissed, which also clears its older requests on earlier commits, so ask for a re-review instead of pushing more commits.

- **Exit `13` (`stale_head`)**: The PR branch head moved away from the pinned SHA. Inspect what changed before re-pinning.
- **Exit `16` (`closed`)**: Follow [Unexpected PR Close](#unexpected-pr-close-exit-16).
- **Exit `19` (`incomplete_snapshot`), `20` (`policy_error`), or `124` (`timeout`)**: Inspect `blocked_by` or stderr, run `doorman doctor --repo OWNER/REPO --pr <N>` if needed, and resolve the blocker before retrying.

## Phase 2: Parking After `review_passed` (Exit `0`)

Once `--phase review` exits `0`, move the PR to durable background tracking and park the workstream item in `staged`:

1. Register the persistent merge-phase watch (prints immutable `repo_id` and `watch_uid`):

```sh
doorman track add \
  --repo OWNER/REPO \
  --pr <N> \
  --head <full-40-hex-sha> \
  --base <expected_base> \
  --worktree <abs-worktree-path> \
  --workstream <id> \
  --phase merge
```

2. Record the complete immutable handover tuple (`repo_id`, `pr`, `base`, `head`, `watch_uid`, `session`) in the workstream log:

```sh
ws log <id> "Automated review passed; repo_id=<repo_id> pr=<N> base=<expected_base> head=<full-40-hex-sha> watch_uid=<watch_uid> session=<session_id>" --as <name>
```

3. Park in `staged` via `ws handover` (or retain your claim in `staged`; do not run unattended `ws release` on a parked PR):

```sh
ws handover <id> --to <grader> --state staged \
  -m "PR #<N> (<url>) repo_id=<repo_id> base=<expected_base> head=<full-40-hex-sha> watch_uid=<watch_uid> ready for grade" \
  --next "Grade, mark ready, merge on green CI, verify with --repo-id, install" \
  --as <name>
```

4. Ensure background sweeping is active (`doorman sweep status`; install once via `doorman sweep install` for LaunchAgent supervision or run `doorman sweep run --idle-exit` on demand).
5. If a new commit is pushed later (including branch updates), the watch surfaces `stale_head`. Re-grade on the exact new head, re-run `doorman track add --head <new-sha> ...`, and log the updated handover tuple with the new `watch_uid`.

## Unexpected PR Close (Exit `16`)

If a tracked or waited PR closes without merging:

```sh
ws state <id> blocked -m "PR #<N> closed without merging" --as <name>
doorman track remove --watch-uid <watch_uid>
ws release <id> -m "PR #<N> closed without merging" --as <name>
```

`doorman track remove --watch-uid` is offline and idempotent (exits `0` even if the watch was already retired or replaced by a reopened PR).

## Merged Close-Out (Exit `14`)

On a cold `sweep` `"merged"` wakeup, verify repository identity, commit ancestry, and local install receipts before closing the workstream item:

1. Read the logged handover tuple (`repo_id`, `pr`, `base`, `head`, `watch_uid`) from `ws show <id>`.
2. Run a cold verification pinned to the immutable `repo_id`, expected head, and expected base:

```sh
doorman wait \
  --repo OWNER/REPO \
  --repo-id <repo_id> \
  --pr <N> \
  --head <full-40-hex-sha> \
  --base <expected_base> \
  --phase merge
```

- **Stop for manual inspection** if exit is **`20`** (`repo_id_mismatch`, indicating repository rename and old-name reuse) or **`15`** (`merged_different_head`, indicating wrong head, wrong base, or missing `merge_commit_oid`).
- Confirm exit **`14`** (`merged`) and capture the non-null 40-hex `merge_commit_oid` from the verdict JSON.

3. Record the merge in `ws` and remove the watch idempotently:

```sh
ws state <id> merged -m "PR #<N> (<merge_commit_oid>)" --as <name>
doorman track remove --watch-uid <watch_uid>
```

4. Complete cleanup and final state based on whether a local app install is required:

- **App install needed** (runtime sources, resources, or package manifest changed):

```sh
scripts/install-main.sh --require-ancestor <merge_commit_oid>
```

Capture the full 40-hex `installed_sha=<sha>` receipt printed by the installer, run worktree cleanup dry run then apply, and mark `installed`:

```sh
scripts/worktree.sh clean <name>
scripts/worktree.sh clean <name> --apply
ws state <id> installed -m "installed <installed_sha> (includes PR #<N> <merge_commit_oid>)" --as <name>
```

- **No app install needed** (docs or tests only):

```sh
git fetch origin <expected_base>
git merge-base --is-ancestor <merge_commit_oid> origin/<expected_base>
scripts/worktree.sh clean <name>
scripts/worktree.sh clean <name> --apply
ws state <id> done -m "PR #<N> (<merge_commit_oid> on <expected_base>)" --as <name>
```

## Opt-In Drydock Pre-PR Review Disclosure

Before invoking an opt-in pre-push Drydock review (`kagent/review`), obtain explicit operator approval of the gateway origin, provider route, criteria file, and actual selected diff contents. Keep `receipt.json` outside the git checkout and verify its recorded `head` SHA matches `git rev-parse HEAD` before acting on any findings.
