# SLO dashboards: fleet overview and per-SLO detail

- **Date:** 2026-09-17
- **Status:** Approved, not yet implemented
- **Affects:** `devel/dashboards/`, `Makefile`, `devel/dashboards/README.md`
- **Source material:** [sreschool.com/blog/slo-dashboard](https://sreschool.com/blog/slo-dashboard/)

## Problem

OSKO generates a rich set of SLO recording and alerting rules, but the dashboards that
consume them are weak in three ways:

1. **There is no fleet view.** Both existing dashboards are single-SLO views. Answering
   "which of my SLOs is in trouble right now" means paging through a variable dropdown.
   The nearest thing is a collapsed "Multi-SLO Comparison" row that shows one row per
   *(SLO, window)* pair rather than one row per SLO.
2. **Numbers are wrong.** The error budget formula is only valid at the reporting window,
   the burn-rate thresholds are invented rather than OSKO's own, an "events" panel plots a
   per-second rate, and the SLI trend clips its y-axis at 90%.
3. **They are grafonnet in name only.** `slo-performance-dashboard-improved.jsonnet` imports
   the archived `grafonnet-lib` but uses it for `dashboard.new` and `template.new` only —
   all nine panels are hand-written raw JSON dicts, so nothing is schema-checked.

We want a fleet overview and a corrected detail view, both filterable, sharing one
vocabulary.

## Background: what OSKO actually records

Everything below depends on this inventory, taken from
`internal/helpers/prometheus_helper.go` (`SetupRules`).

| Metric | Windows recorded |
| --- | --- |
| `osko_slo_target` | **reporting window only** — one series per SLO |
| `osko_sli_total` | base window, plus reporting window when it differs |
| `osko_sli_measurement` | every window |
| `osko_error_budget_burn_rate` | every window |

"Every window" is the base window, the reporting window, and the seven fixed alerting
windows `5m, 30m, 1h, 2h, 6h, 24h, 3d`. The base window defaults to `5m`
(`DEFAULT_BASE_WINDOW`, overridable per SLO with `osko.dev/baseWindow`); the reporting
window comes from `spec.timeWindow[0].duration` and defaults to `28d`.

Every rule carries `namespace`, `service`, `sli_name`, `slo_name`, `window`, plus any
`label.osko.dev/*` labels from the SLO, minus any label named in `osko.dev/groupBy`.

**The reporting window is per-SLO.** A dashboard must not hardcode `28d`.

### Burn-rate tiers

`internal/config/config.go` and `alertTiers()` define four tiers. These are the thresholds
the generated alerts actually use, and therefore the only thresholds a dashboard should draw:

| Tier | Short | Long | Burn rate | Env override |
| --- | --- | --- | --- | --- |
| `page_critical` | 5m | 1h | 14.4 | `ABR_PAGE_CRITICAL_BURN_RATE` |
| `page_high` | 30m | 6h | 6 | `ABR_PAGE_HIGH_BURN_RATE` |
| `ticket_high` | 2h | 24h | 3 | `ABR_TICKET_HIGH_BURN_RATE` |
| `ticket_medium` | 6h | 3d | 1 | `ABR_TICKET_MEDIUM_BURN_RATE` |

The current dashboard draws 14.4x and 2x. The 2x line corresponds to no tier that exists.

### The label convention is real

Every SLO in `examples/` sets `label.osko.dev/{domain,system,team,service}`. The cascading
filter chain in the existing dashboard is therefore well grounded and is kept.

## Decisions taken

| Question | Decision |
| --- | --- |
| Which grafonnet? | Modern `grafana/grafonnet`; nothing stays on the archived `grafonnet-lib` |
| Where do dashboards live? | `devel/dashboards/` as today, plus a `make dashboards` target so generation is reproducible |
| Baseline correctness bugs? | Fixed in the new dashboards |
| Structure? | Two dashboards over a shared `lib/slo.libsonnet` |

## Design

### File layout

```
devel/dashboards/
  jsonnetfile.json          # grafonnet-lib -> grafonnet/gen/grafonnet-latest
  jsonnetfile.lock.json     # re-locked
  lib/slo.libsonnet         # NEW - shared vocabulary
  slo-overview.jsonnet      # NEW - uid: osko-slo-overview
  slo-detail.jsonnet        # NEW - uid: osko-slo-detail
  slo-overview.json         # generated, committed
  slo-detail.json           # generated, committed
```

Verified against Grafonnet's own documentation:

```console
jb install github.com/grafana/grafonnet/gen/grafonnet-latest@main
jsonnet -J vendor slo-overview.jsonnet
```

```jsonnet
local g = import 'github.com/grafana/grafonnet/gen/grafonnet-latest/main.libsonnet';
```

Grafonnet requires go-jsonnet, which matches the `go install` approach below.

### Build

`jsonnet` (`github.com/google/go-jsonnet/cmd/jsonnet`) and `jb`
(`github.com/jsonnet-bundler/jsonnet-bundler/cmd/jb`) are both Go tools, so they install
into `bin/` through the Makefile's existing `LOCALBIN` pattern alongside `controller-gen`
and `setup-envtest`.

- `make dashboards` — `jb install`, then render every `*.jsonnet` to its `.json`.
- `make dashboards-check` — render to a temp dir and `diff` against committed JSON, so
  drift between source and generated output fails instead of rotting.

`devel/grafana/dashboards-provider.yaml` needs no change; it provisions by directory.

### `lib/slo.libsonnet`

Holds everything the two dashboards must agree on.

**Filter chain** — `domain → system → team → namespace → service → slo_name`, each
multi-select with `includeAll`, `allValue='.*'`, each variable's query scoped by every
variable above it. Interpolation is `${var:regex}`, which is mandatory with multi-select:
plain `$var` renders a bare comma-joined list and stops matching on the second value.

This maps directly onto Grafonnet's idiom — the library's own documentation example builds a
cascading `cluster → namespace → job` chain the same way:

```jsonnet
var.query.new('service')
+ var.query.withDatasourceFromVariable(self.datasource)
+ var.query.queryTypes.withLabelValues('service', 'osko_slo_target{%s}' % namespaceSel)
+ var.query.selectionOptions.withMulti()
+ var.query.selectionOptions.withIncludeAll(true, '.*')
```

**The four tiers** from the table above, as data.

**Query builders.** The load-bearing one is headline selection. Because `osko_slo_target`
exists only at each SLO's reporting window, intersecting against it on `window` selects that
SLO's headline number without hardcoding a duration:

```
headlineSli(sel) =
  max without(window, sli_name) (
    osko_sli_measurement{<sel>}
      and on(namespace, service, slo_name, window) osko_slo_target{<sel>}
  )

budgetRemaining(sel) =
  1 - max without(window, sli_name) (
    osko_error_budget_burn_rate{<sel>}
      and on(namespace, service, slo_name, window) osko_slo_target{<sel>}
  )

burnAt(sel, w) =
  max without(window, sli_name) (osko_error_budget_burn_rate{<sel>, window="<w>"})
```

`and on(...)` keeps left-hand series whose values for the listed labels match some
right-hand series; including `window` in that list is what performs the reporting-window
filter. The `max without(window, sli_name)` wrapper strips the labels that differ between
queries so Grafana can align the frames into one table row — doing this in PromQL is more
reliable than stripping fields in transformations.

**Thresholds.** Colour is driven by budget remaining and burn-rate-vs-tier, never by
absolute SLI percentage. See correction 4.

### `slo-overview.jsonnet`

Filter chain, and deliberately **no `window` variable** — the overview pins a window per
column, which is what makes one row per SLO possible.

**Fleet summary strip** (four stats) — the article's executive panels, folded in rather than
given their own dashboard:

- SLOs in scope — `count(osko_slo_target{sel})`
- SLOs breaching — reporting-window burn rate `> 1`, i.e. budget already spent
- SLOs paging — `1h` burn rate `> 14.4`
- Worst budget remaining across the selection

**The SLO table** (`h=16, w=24`), one row per SLO, six instant queries joined on the filter
labels:

| SLO | Service | Team | Target | SLI | Budget left | 1h | 6h | 24h | Status |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |

Budget left renders as a coloured gauge cell. Burn columns colour against their tier
thresholds. Status resolves to the highest tier whose burn rate is exceeded on both of its
windows — `PAGE`, `TICKET` or `OK` — mirroring the `and` condition in the generated alert
rules so the column cannot disagree with what actually pages. Default sort is budget
remaining ascending, so the SLO in most trouble is the first row. The SLO cell carries a
data link into `osko-slo-detail`, preserving variables and time range.

**Fleet trend** — budget remaining over time, one series per SLO in scope. This is the
article's "SLO compliance trend over 30/90 days", and it is the panel that reveals a slow
leak that an instantaneous table cannot.

### `slo-detail.jsonnet`

Filter chain plus a `window` variable. The critical rule, and the main departure from the
baseline, is **which panels obey `$window`**:

- Headline status panels are **pinned to the reporting window**, never `$window`, so the
  variable cannot corrupt the error budget number.
- `$window` scopes exactly two panels: the SLI trend and the burn-rate-by-window timeline.
- The multiwindow burn-rate panel is pinned to the four tier long windows, and the
  throughput panel to the base and reporting windows. Neither obeys `$window`, because both
  derive their meaning from a fixed set of windows rather than a chosen one.

Any throughput panel must restrict itself to the base and reporting windows, because
`osko_sli_total` is not recorded at the other seven. The baseline ignores this and renders
empty for `5m`/`2h`/`3d` selections.

**Row 1 — SLO status** (reporting-window pinned): compliance PASSING/FAILING · current SLI ·
target · error budget remaining gauge · **projected exhaustion**
(`budget_remaining / burn_rate_1h` as a duration, blank when burn ≤ 0). The last is the
article's key on-call number and has no equivalent today.

**Row 2 — Trends**: SLI vs target with an auto-scaling y-axis and the target as a dashed
reference line · error budget burndown on the corrected formula.

**Row 3 — Burn rate analysis**: multiwindow burn rate — four series for the tier long
windows (1h, 6h, 24h, 3d) against four colour-matched threshold lines at 14.4 / 6 / 3 / 1,
so the panel and the alerts finally agree · a state timeline of which tier is breached over
time, answering "was this paging or ticketing?" at a glance.

**Row 4 — Throughput and alerts**: request rate from `osko_sli_total`, restricted to
base/reporting windows and labelled as a per-second rate · firing alerts for this SLO from
`ALERTS{alertname=~".*_alert_.*", alertstate="firing"}`.

Alert annotations carry over from the baseline unchanged — that part was already correct.

## Corrections to the baseline

1. **Error budget remaining.** Baseline computes `(1 - osko_error_budget_burn_rate) * 100`.
   Burn rate is recorded per window as `(1 - sli_measurement{window}) / (1 - target)`, so
   this equals remaining budget *only* when the selected window is the reporting window.
   With a multi-select `$window` it silently reports nonsense for `5m`/`30m`/`1h`. Fixed by
   pinning to the reporting window via the `and on(...) osko_slo_target` intersection, and
   exposing short windows only as burn-rate columns.

2. **"Good vs Bad Events."** Baseline multiplies `osko_sli_total` — which is
   `sum(rate(...))`, a per-second rate — by the SLI ratio and labels the result as event
   counts. Relabelled as a rate, and restricted to the windows where the metric exists.

3. **SLI trend y-axis.** Baseline hardcodes `min: 90`, so an SLO at 80% renders as a flat
   line clipped off the bottom of the panel. Auto-scaled, with the target as the reference.

4. **SLI colour thresholds.** Baseline colours SLI with absolute steps at 95/99, so a 99.9%
   SLO sitting at 99.5% shows green while burning budget at 5x. Colour is driven by budget
   remaining and burn-rate-vs-tier, which is target-relative and correct for any objective.

   This fourth correction was found while writing the design, after the first three were
   agreed. It is included because it shares a root cause with them — thresholds asserted
   independently of the SLO's own target — and fixing three of four would leave the
   dashboards still able to show green while paging.

## Verification

Each step produces evidence; none is "it looks right".

1. `make dashboards` exits 0 and regenerates both JSON files.
2. `make dashboards-check` is clean, proving committed JSON matches source.
3. `make deploydev` brings up Grafana and Mimir; apply `examples/demo-burning-slos.yaml`
   so real `osko_*` series exist.
4. **Verify the PromQL against Mimir with `curl` before trusting any panel** — particularly
   the `and on(...) osko_slo_target` intersection, confirming it returns exactly one series
   per SLO at that SLO's own reporting window.
5. Drive the provisioned Grafana in a real browser (Playwright): overview shows one row per
   SLO; changing a filter changes the row set; clicking an SLO opens the detail dashboard
   with variables and time range carried through; no panel shows "No data" or an error.
   Screenshot both.

`examples/demo-burning-slos.yaml` makes step 4 unusually strong: it documents expected
values per SLO, so the overview table can be asserted against known numbers rather than
merely rendering.

| SLO | SLI | Target | Expected burn | Tiers firing |
| --- | --- | --- | --- | --- |
| `mimir-api-latency` | 0.9759 | 0.999 | 24.1x | all four |
| `mimir-tenant-latency` | 0.9907 | 0.999 | 9.3x | page_high and below |
| `mimir-querystream-latency` | 0.99731 | 0.999 | 2.7x | ticket_medium |
| `mimir-request-errors` | 0.99983 | 0.9999 | 1.7x | ticket_medium |
| `mimir-ring-health` | 1.0 | 0.99 | 0x | none |

## Open risks

- **`joinByLabels` semantics are unconfirmed.** The overview table folds six instant queries
  into one row per SLO using Grafana's join-by-labels transformation. Grafonnet's
  `withTransformations` accepts a raw object, so the library will not type-check it either.
  This is the one part of the design proven only at step 5. Fallback: build the row in
  PromQL with `label_join` and a single query per row-group.
- **Cardinality.** The overview issues six instant queries across the full selection. With
  `All` selected on every variable and a large SLO population this may be slow. Mitigation
  if it bites: cap the table with `topk` on budget remaining.
- **`osko.dev/groupBy`.** An SLO that groups by a label produces multiple series per SLO,
  which would yield more than one overview row. The `max without(...)` wrapper collapses
  them; whether that is the desired presentation for grouped SLOs is unresolved and
  deliberately out of scope here.

## Superseded dashboards

`slo-performance-dashboard.{jsonnet,json}` and
`slo-performance-dashboard-improved.{jsonnet,json}` are deleted.

`slo-detail.jsonnet` is the corrected successor to the improved dashboard, and the original
is a strict subset of it. Migrating both to modern Grafonnet while knowingly preserving
their wrong budget formulas would leave four dashboards, two libraries and three different
error-budget formulas in one directory. Deleting them leaves exactly two correct dashboards
on one library.

**The improved dashboard carried 153 lines of uncommitted work** — the cascading
multi-select filter chain, which is precisely the part of the baseline this design reuses.
It existed nowhere in git history, so it was committed first as `c017efc` ahead of the
deletion. The filter chain and its rationale therefore remain recoverable as reference while
being ported to `lib/slo.libsonnet`, and the deletion is a clean revertable change rather
than an unrecoverable one.

A stray 0-byte `slo-performance-dashboard-improved.json` also exists in the repository root.
It is untracked, so `git rm` cannot remove it; it needs deleting by hand.

## Out of scope

- Shipping dashboards to users through the Helm chart. Considered and deferred; it needs
  chart templates, values toggles and a datasource-UID story for real clusters.
- A third "debug" dashboard per the article's exec/on-call/debug split. The filter chain
  already separates audiences, and the executive panels fold into the overview's summary
  strip.
- Any change to rule generation. This is a dashboard-only change; no Go code is touched.
