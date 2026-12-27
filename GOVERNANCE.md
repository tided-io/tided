# Governance

> **Status: bootstrapping.** TIDED is public and in pre-launch development with a single
> founding maintainer. This document records the intended governance model the project is growing
> into; multi-maintainer voting thresholds become operative as additional maintainers are added.
> [MAINTAINERS.md](MAINTAINERS.md) reflects the current maintainer list.

## Roles

- **Contributor** — anyone who submits code, documentation, issues, or reviews. Every commit
  carries a [DCO](DCO) `Signed-off-by:` trailer.
- **Reviewer** — a collaborator or contributor who reviews pull requests. Reviews are
  advisory until a maintainer merges.
- **Maintainer** — holds merge and release authority, listed in [MAINTAINERS.md](MAINTAINERS.md).

## Decision making

- **Routine changes** land via focused pull requests with `sh hack/ci.sh` green locally and
  maintainer review before merge.
- **Architectural and boundary changes** add a design spec under `docs/design/` or a numbered
  decision record under `docs/decisions/` before implementation merges. Decision records are
  numbered once and never renumbered.
- **Governance changes** require maintainer approval (and a two-thirds supermajority once multiple
  maintainers exist).

## Code of Conduct

All participation is governed by [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).
