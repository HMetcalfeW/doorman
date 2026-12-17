# doorman

Quiet, read-only GitHub PR-wait CLI and background watcher for Bellhop.

`doorman` lets coding agents wait on GitHub pull-request CI, review gates, and merge readiness without burning LLM polling turns, and pushes level-triggered attention snapshots to Bellhop's local `external.sock` when a PR needs action or finishes.

## Design Boundaries

- **100% pure Go standard library (`CGO_ENABLED=0` compatible):** zero third-party Go modules.
- **100% read-only toward GitHub:** never merges, approves, labels, or posts comments.
- **Zero credential storage:** delegates authentication to the user's already-authenticated `gh` CLI (or an explicitly supplied `GH_TOKEN`).
- **Body-free verdicts:** emits structured JSON metadata without persisting or printing raw comment or review prose.

## License

MIT — see [LICENSE](LICENSE).
