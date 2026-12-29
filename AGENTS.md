# AGENTS.md

Rules for anyone, human or agent, changing this repository.

## Architecture & Boundaries

- **100% pure Go standard library (`CGO_ENABLED=0` compatible):** keep `go.mod` free of third-party dependencies and keep production builds strictly `CGO_ENABLED=0 go build ./...`.
- **GitHub access:** Read-only toward GitHub, with one exception: `gh event listen` may create pull request event subscriptions on the user's account as a wake-up signal. Doorman never deletes or edits them and never changes a pull request or repository. Never add other flags or code paths that merge, approve, label, comment, or mutate GitHub state.
- **Zero credential file reads:** never read `~/.config/gh/hosts.yml`, macOS Keychain, or PAT files. Invoke the user's `gh` binary through the bounded subprocess supervisor, forwarding only a trimmed non-empty `GH_TOKEN` when present (omitting `GH_TOKEN` when unset or whitespace-only).
- **Home-directory isolation:** always resolve user paths via `os.UserHomeDir()` or an injectable root directory — never `os/user.Current()`, which ignores `$HOME` in macOS tests.
- **Body-free verdicts:** never persist or emit raw GitHub review or comment bodies to stdout, logs, or registry files.
- **Wire contract parity:** `testdata/external-v1/` mirrors Bellhop's canonical `bellhop.external.v1` fixture corpus and `SHA256SUMS`. Never diverge from Bellhop's canonical corpus.

## Workflow & Hygiene

- Work on a `feat/`, `fix/`, `docs/`, `test/`, or `chore/` branch, never directly on `main`.
- Conventional commits with a scope (`feat(config): ...`), first line under 72 characters, signed and signed off (`git commit -S --signoff`).
- Sync with `main` by merge, never by rebase.
- Agents merge here: the host session squash-merges its own scored PR with `gh pr merge <n> --squash --match-head-commit <scored sha>`, under the merge conditions in the `HMetcalfeW/agentic-workflows` playbook. `main` has no required check, so the CI job `format, vet, build, test, fuzz, corpus` must be green on the scored head. Tags and releases stay with the maintainer. This is about agents working on this repository, not about Doorman itself, which stays read-only toward GitHub.
- Zero AI attribution (`Co-Authored-By`, "Generated with", session links) in commits, PRs, or files.
- Zero secrets, real host paths (`/Users/...`), or private account data in committed code, tests, or fixtures.
- Comments explain a non-obvious *why* only — no plan, finding, review, or PR IDs and no history ("used to", "now").
- Internal plans and review notes stay outside the repository.

## Gates

Run before opening or updating a pull request:

```sh
gofmt -l .
go vet ./...
CGO_ENABLED=0 go build ./...
go test -race -cover ./...
```

- Every behaviour change ships with positive and negative tests.
- Overall test coverage stays at or above 85.0%.
- Tests use `t.TempDir()` / `/tmp/dm-XXXXXX/` cleaned via `t.Cleanup()` and injectable clocks/seams — no wall-clock sleeps and no access to real `$HOME` or live GitHub in unit tests.
