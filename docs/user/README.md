# TIDED User Documentation

Read in this order:

1. [Quickstart](quickstart.md) — build from source, sync a local module, inspect status and bounded read envelopes, and attach an MCP client.
2. [Core Concepts](concepts.md) — modules, projects, shapes, read envelopes, binary handling, fetch isolation, and budget ceilings.
3. [Kept Sources](kept-sources.md) — the date a source gives its content, sources with opening hours, CSV, JSON and documents, version history and removals, and what an agent is given.
4. [Extending the Crawler Core](extending.md) — adding modules, timers, parser lenses, capture modes, opt-in tools (including the basic redirect follower), external drivers, agent skills, and formula policy gates ([examples/crawler-core-template/](../../examples/crawler-core-template/)).
5. [Grounding Small Local Models](grounded-small-models.md) — beating the stale-memory trap and making a small or local model reliable through bounded reads, deterministic freshness envelopes, formula policy gates, and the sourced-facts rule.
6. [Limitations](limitations.md) — known ceilings, unimplemented follow-ups, and pre-0.1 boundaries.

For architecture and contracts, see [docs/DESIGN.md](../DESIGN.md) and [docs/REQUIREMENTS.md](../REQUIREMENTS.md).
For milestone status and proving gates, see [docs/PHASES.md](../PHASES.md).
