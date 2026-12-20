# Policy Gate Example (`tided features` + `tided gate`)

Clean-room synthetic reference example pairing TIDED's deterministic JSONL feature exporter
(`tided features`) with a `graphula/v1` formula policy graph
([escalation.graphula.json](escalation.graphula.json)). See
[docs/design/formula-policy-gates.md](../../docs/design/formula-policy-gates.md) and
[DR-006](../../docs/decisions/DR-006-structural-capture-and-policy-export.md).

## What this policy demonstrates

`escalation.graphula.json` evaluates stored TIDED modules without hard-coded heuristics or verdicts
inside TIDED, preserving 3-valued epistemic boundaries:

| Module capture state | `decision` status | Output / reason |
|---|---|---|
| Rich HTML (`components_emitted >= 12`, fresh, `http_html`) | `determined` | `stay_http` |
| Thin JS shell (`http_html`, `scripts_count >= 1`, `components_emitted < 12`) | `determined` | `escalate_render` |
| Rendered DOM (`representation = "rendered_dom"`, fresh) | `determined` | `keep_rendered` |
| Budget-truncated HTML (`coverage_status = "partial"`) | `determined` | `hold_partial` |
| Stale or errored module (`stale = "true"` or `has_errors = "true"`) | `determined` | `hold_stale` |
| Filtered parser lens (`parsers = ["text", "tables"]` → `scripts_count: null`) | `unresolved` | `missing: "scripts_count"` |
| Non-HTML or unparsed capture (`coverage_status = "unsupported"` / `"unparsed"`) | `outside_scope` | `"non-HTML or unparsed capture"` |

## Commands

Export full canonical JSONL rows (zero external tools required):

```sh
tided features -project myproj
```

Project exported rows strictly to `escalation.graphula.json`'s declared inputs:

```sh
tided features -project myproj -graph examples/policy-gate/escalation.graphula.json
```

Evaluate directly through an operator-installed `graphula` binary (`$TIDED_GRAPHULA_BIN` or
`graphula` on `PATH`; fails closed with `errored: graphula binary not installed` when absent):

```sh
tided gate -project myproj \
  -graph examples/policy-gate/escalation.graphula.json \
  -output decision
```

## Discovery escalation policy (`discovery-escalation.graphula.json`)

For stateless, pre-adoption routing during source discovery (before adding anything to `tided.toml`),
pipe atomic `-mode probe -features` rows directly into `tided gate -input -`:

```sh
tided discover -mode probe -features https://www.govinfo.gov/app/collection/USCODE \
  | tided gate -input - \
      -graph examples/policy-gate/discovery-escalation.graphula.json \
      -output action
```

`discovery-escalation.graphula.json` routes each probed URL deterministically across
`stop_robots_disallow`, `inspect_robots_block` (WAF/HTML challenge or HTTP error on `/robots.txt`),
`run_relocate` (`404`/`410`), `backoff_retry` (`429`/`5xx`), `adopt_feed`, `run_surface`
(thin SPA with sitemaps), `escalate_xhr_driver`, `escalate_browser_driver`, `inspect_frames`,
`adopt_links_or_dig`, `adopt_non_html`, and `adopt_page`.

## Freshness policy (`freshness-policy.graphula.json` and `freshness-rules.csv`)

For time-based and event-based freshness routing over stored modules configured with
`[module.freshness]`, evaluate `tided features` directly against `freshness-policy.graphula.json`:

```sh
tided gate -project myproj \
  -graph examples/policy-gate/freshness-policy.graphula.json \
  -output verdict
```

`freshness-policy.graphula.json` separates `first_catchup`, `run_relocate` (`404`/`410`),
`refresh_event`, `hold_errored`, `warn_silent`, `trust_off_hours`, `refresh_time`, `hold_stale`,
honest `unresolved` (`source_age_s` or `active_age_s` unobserved), `trust_with_age_caveat`, and
`trust`.

For optional 2D exact-rational regime compilation and uncertainty box queries with an
operator-installed `graphula-lookup` binary, `freshness-rules.csv` maps `active_age_s` (0..10800)
and `error_count` (0..10) over the same `tided features` key names.
