# Contributing to TIDED

TIDED is an open-source project licensed under [Apache-2.0](LICENSE) and maintained by `@veronaimars`. Scope and licence terms are set in `docs/decisions/DR-003-open-source-scope-and-contracts.md`.

## Local proof gate (`hack/ci.sh`)

Hosted GitHub Actions workflows are intentionally absent. Run the single local commit gate before opening or updating any pull request:

```sh
sh hack/ci.sh
```

`hack/ci.sh` verifies:
1. No `.github/workflows/` directory exists.
2. `sh hack/check.sh` passes (private-term scrub and `hack/brand.py` naming rule).
3. `gofmt -l cmd internal` produces zero diffs.
4. `go vet ./...` passes cleanly.
5. `CGO_ENABLED=0` builds succeed for `darwin/arm64`, `linux/amd64`, and `windows/amd64` (DR-002 / R-26).
6. `go test -race ./...` passes across all packages.
7. Every completed non-manual gate in `hack/acceptance/phases.json` exits `0`, non-manual skeletons stay honestly red (`TIDED-SKELETON`), and manual lab gates are reported `pending lab` unless `TIDED_LAB=1`.
8. The statutory-source fixture gate (`hack/acceptance/statutory_sources.sh`) passes.
9. Every commit added on the branch carries a DCO `Signed-off-by:` trailer.

## Commits and pull requests

1. **Conventional Commits:** `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, or `chore`; scope = package or directory changed; imperative lowercase subject ≤ 72 characters; one logical change per commit.
2. **Sign-off and staging:** Stage by explicit path only. Sign every commit with `git commit -s` per the [DCO](DCO). Do not add co-author or attribution trailers. See [GOVERNANCE.md](GOVERNANCE.md), [MAINTAINERS.md](MAINTAINERS.md), and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) for participation and decision rules.
3. **Pull request body:** Use [.github/PULL_REQUEST_TEMPLATE.md](.github/PULL_REQUEST_TEMPLATE.md) with sections in order: Summary, Gate, Merge preconditions, Review, Ledger, Checklist. Record exact commands run and report anything skipped as `Not run (why)`.
4. **Design first:** Significant subsystems add a specification under `docs/design/` before implementation merges and update `docs/PHASES.md` and `hack/acceptance/phases.json` when a gate completes.
5. **Clean-room rule (DR-001):** Public sources with URLs or TIDED's own fetches only. No partner, sponsor, or employer names; refer to collaborators by handle only.
6. **Brand rule:** Write **TIDED** in prose; use lowercase `tided` only for commands, file names, module paths, repository slugs, and `tided.io`.
