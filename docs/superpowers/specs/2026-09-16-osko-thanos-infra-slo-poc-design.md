# Thanos infrastructure SLO PoC on dev-v2

- **Date:** 2026-09-16
- **Status:** Approved, not yet applied
- **Affects:** `dev-v2` cluster, `monitoring` namespace. No OSKO source changes.

## Problem

OSKO 0.0.22 is deployed to `dev-v2` with zero custom resources. The Thanos backend
(`spec.type: thanos`) shipped recently and has never run against a real Thanos stack. We want
a small set of SLOs over genuine in-cluster infrastructure that exercises the Thanos code path
end to end and proves burn-rate alerts reach Alertmanager.

Two applications, chosen because both are real, both carry live traffic, and dogfooding the
observability stack keeps the blast radius inside the monitoring namespace:

- **Thanos Query** — the component OSKO itself queries through
- **Prometheus** — the component that feeds Thanos

## Environment

Verified against the cluster at the time of writing.

| Component | Detail |
| --- | --- |
| OSKO | `ghcr.io/oskoperator/osko:0.0.22`, namespace `osko-system`, no env overrides |
| Existing OSKO CRs | none — `Datasource`, `SLO`, `SLI` all empty |
| prometheus-operator | `v0.81.0`, no namespace restriction, ThanosRuler support active |
| Prometheus | `kube-prometheus-stack-prometheus`, 2 replicas, **retention 1d**, Thanos sidecar shipping 2h blocks to GCS |
| Prometheus `ruleSelector` | `matchLabels: {release: kube-prometheus-stack}` |
| Thanos | 0.34.0 — query ×2, query-frontend ×2, storegateway ×2, compactor |
| Alertmanager | `kube-prometheus-stack-alertmanager`, plus `alertmanager-2-gchat-calert` Google Chat bridge |

### The existing Thanos Ruler is incompatible with OSKO

A Bitnami-chart `thanos-ruler` StatefulSet runs in `monitoring`. Its query, Alertmanager and
objstore wiring are all correct, but rule **discovery** is not: it mounts a static ConfigMap
via `--rule-file=/conf/rules/*.yml` and nothing watches `PrometheusRule` objects. It is not a
`monitoring.coreos.com/v1 ThanosRuler` — `kubectl get thanosrulers -A` returns nothing.

It also has **no Service**, so it was never reachable by Thanos Query.

Its only rule group is stale:

```yaml
- alert: "PrometheusDown"
  expr: absent(up{prometheus="monitoring/prometheus-operator"})
```

The real label value is `monitoring/kube-prometheus-stack-prometheus`, so this alert is
permanently firing and means nothing.

## Blockers discovered before applying anything

### B1: Thanos Query does not fan out to any ruler

`thanos-query` is configured with exactly two endpoints:

```
--endpoint=dnssrv+_grpc._tcp.kube-prometheus-stack-thanos-discovery.monitoring.svc.cluster.local
--endpoint=dnssrv+_grpc._tcp.thanos-storegateway.monitoring.svc.cluster.local
```

This breaks OSKO on this cluster. OSKO's rules are **layered** — the reporting-window rule
reads back `osko_sli_measurement`, and `osko_error_budget_burn_rate` reads that in turn
(`internal/helpers/prometheus_helper.go:307`). The ruler evaluates against Thanos Query, which
cannot see the ruler's own freshly recorded series until a 2h block ships to object storage and
storegateway picks it up. Every dependent rule returns empty for hours and no burn-rate alert
ever fires.

The fix is to add the ruler's StoreAPI to the query fanout. See D6.

### B2: every candidate SLI sits at exactly 1.0

Measured over 30m:

| Signal | Value |
| --- | --- |
| `http_requests_total{job="thanos-query"}` good/total delta | **0** (only `code=200` exists over 24h) |
| `prometheus_rule_evaluation_failures_total` | 0 |
| `prometheus_rule_group_iterations_missed_total` | 0 |
| `http_request_duration_seconds_bucket` at `le="1.0"` | 0.99975 |
| `http_request_duration_seconds_bucket` at `le="0.01"` | **0.8945** |

With a realistic latency threshold the entire SLO set would read 100% forever: rules generated
and evaluated, but the alerting path — the whole point of Thanos support — completely
unproven. Only the `le="0.01"` bucket produces a burning SLI. See D4.

## Decisions

### D1: one `thanos` Datasource, shared by both applications

The SLO controller resolves `osko.dev/datasourceRef` against the SLO's own namespace
(`internal/controller/openslo/slo_controller.go:97`), so the Datasource and every SLO live in
`monitoring`.

`connectionDetails` is the flat `osko/v1alpha1` shape — `address`, `targetTenant`,
`sourceTenants`, `syncPrometheusRules` — not the nested `mimir:`/`cortex:` struct in
`openslo/v1`. Only `address` is set:

- `targetTenant` would emit a `THANOS-TENANT` header this cluster does not use
- `sourceTenants` triggers a `SourceTenantsIgnored` warning on the thanos path
- `syncPrometheusRules` is **dead** — declared in the type, read nowhere in the codebase

The address points at `thanos-query-frontend`. The Datasource readiness probe is an instant
`up` query at `QueryURL(address)`, which adds no `/prometheus` suffix for thanos
(`internal/controller/openslo/datasource_controller.go:144`). Query-frontend answers instant
queries with `HTTP 200`, confirmed by direct request.

### D2: four SLOs — two per application

| SLO | Application | Ratio path | SLI |
| --- | --- | --- | --- |
| `thanos-query-availability` | Thanos Query | `good`/`total` | inline |
| `thanos-query-latency` | Thanos Query | `good`/`total`, histogram | inline |
| `prometheus-rule-evaluation` | Prometheus | `bad`/`total` | **referenced** |
| `prometheus-rule-group-scheduling` | Prometheus | `bad`/`total` | inline |

Between them this covers both ratio paths, histogram buckets, and both SLI ownership modes.
Deleting an inline-SLI SLO cascades to its SLI; deleting `prometheus-rule-evaluation` leaves
its shared SLI in place.

Both Prometheus SLOs measure the rule engine because that is genuinely all this Prometheus
does — `prometheus_http_requests_total` for the query handlers is flat zero. An availability
SLO there would measure nothing.

### D3: every query is a bare selector

`rangeExpr` injects the query verbatim into `sum(<aggregation>(<query>[<window>]))`
(`internal/helpers/prometheus_helper.go:237`). Queries must therefore be plain selectors with
no surrounding function, and must select a single metric name — a `{__name__=~"a|b"}` style
selector would produce an invalid rule.

### D4: the latency SLO is deliberately targeted to burn

`thanos-query-latency` uses `le="0.01"` against a 0.99 target. Burn rate is
`(1 - SLI) / (1 - target)`, and the SRE Workbook tiers fire at 14.4× / 6× / 3× / 1×:

| SLO | Live SLI | Target | Burn | Tiers fired |
| --- | --- | --- | --- | --- |
| `thanos-query-latency` | 0.8945 | 0.99 | **10.55×** | P2, P3, P4 |
| `thanos-query-availability` | 1.0 | 0.995 | 0× | none |
| `prometheus-rule-evaluation` | 1.0 | 0.999 | 0× | none |
| `prometheus-rule-group-scheduling` | 1.0 | 0.999 | 0× | none |

"99% of `query_range` requests under 10ms" is not a realistic objective. It is chosen so the
budget burns at a known rate, following the convention already established in
`examples/demo-burning-slos.yaml`.

The three flat SLOs are not filler. They prove that healthy SLOs do **not** page, which is the
other half of a credible alerting test.

P2 alerts reach the real `alertmanager-2-gchat-calert` Google Chat bridge. A 0.999 target would
have pushed burn to 105× and added a P1; 0.95 would have dropped it to 2.11× and fired P4 only.

### D5: `magicAlerting: "true"` on all four, accepting the warnings

On a thanos backend this annotation is **not** a no-op. The capability check gates only the
`AlertManagerConfig` (`slo_controller.go:298`), while rule generation reads the raw annotation
(`prometheus_helper.go:541`). Setting it therefore still produces the split
`<slo>_recording` + `<slo>_alert` groups containing real alerting rules — exactly what is
wanted on Thanos, where the ruler's `--alertmanagers.url` does the routing.

Cost: a `MagicAlertingUnsupported` warning event per SLO per reconcile. Accepted. This is the
live confirmation of decision D2 in `2026-09-10-thanos-support-design.md`.

### D6: replace the Bitnami ruler with an operator-managed `ThanosRuler`

Only the `monitoring.coreos.com/v1 ThanosRuler` CRD discovers `PrometheusRule` objects, which
is how OSKO delivers rules to Thanos. Disable the chart's ruler
(`thanos.ruler.enabled=false`) and create the CR.

`objectStorageConfig` is **required**, not optional: the recording rules must ship to object
storage or the long-window reads have nothing behind them.

Applying the CR causes prometheus-operator to create a headless governing service named
`thanos-ruler-operated` with ports `web`/10902 and `grpc`/10901
(`pkg/thanos/statefulset.go`, `governingServiceName`). That service does not exist until the CR
does — which is why the fanout endpoint in B1 must be added **after** the ruler, not before.
`dnssrv+` tolerates an unresolvable name and retries, so the reverse order self-heals, but
ordering avoids a noisy window.

The governing service is shared by every `ThanosRuler` in the namespace. `spec.serviceName`
exists if a future ruler needs isolation from the query path.

### D7: re-home the metamonitoring alert to Prometheus

`PrometheusDown` uses `absent()`, which needs no history, so it does not belong on a Thanos
ruler at all. It becomes a plain `PrometheusRule` labelled `release: kube-prometheus-stack` and
is evaluated by Prometheus. This keeps the ThanosRuler's `ruleSelector` a clean single-label
match on `app.kubernetes.io/managed-by: osko`. Its selector is corrected to
`monitoring/kube-prometheus-stack-prometheus` at the same time.

### D8: no gauge SLI in this PoC

`counter: false` cannot be expressed here. The natural gauge signal is scrape-target health,
which needs `sum(up) / count(up)` — but D3's wrapper only ever emits `sum(...)`, and a
`count()` denominator has no expression. `avg_over_time((up >= 0)[5m])` is a parse error
because range selectors apply to selectors, not expressions. Recorded as a finding (F1) rather
than worked around.

## Manifests

All resources live in namespace `monitoring`.

### Datasource

```yaml
apiVersion: openslo.com/v1
kind: Datasource
metadata:
  name: thanos-infra-ds
  namespace: monitoring
spec:
  type: thanos
  description: Thanos Query Frontend backing dev-v2 infrastructure SLOs
  connectionDetails:
    address: http://thanos-query-frontend.monitoring.svc.cluster.local:9090
```

### Referenced SLI (shared, survives its SLO)

```yaml
apiVersion: openslo.com/v1
kind: SLI
metadata:
  name: prometheus-rule-evaluation-success
  namespace: monitoring
spec:
  description: Share of Prometheus rule evaluations completing without error
  ratioMetric:
    counter: true
    bad:
      metricSource:
        type: Thanos
        metricSourceRef: thanos-infra-ds
        spec:
          query: prometheus_rule_evaluation_failures_total{job="kube-prometheus-stack-prometheus"}
    total:
      metricSource:
        type: Thanos
        metricSourceRef: thanos-infra-ds
        spec:
          query: prometheus_rule_evaluations_total{job="kube-prometheus-stack-prometheus"}
```

The `job` scope matters: Thanos Ruler also exports `prometheus_rule_*` metrics. Today all 74
series carry `job="kube-prometheus-stack-prometheus"` and nothing else exports the metric
(verified, V1). That changes the moment the D6 ruler is scraped — an unscoped query would then
fold OSKO's own rule evaluations into the SLI and make it self-referential. The scope is
therefore future-proofing, not a correction of present behaviour.

### SLO 1 — Thanos Query availability (inline SLI, good/total, healthy control)

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: thanos-query-availability
  namespace: monitoring
  labels:
    label.osko.dev/domain: observability
    label.osko.dev/system: monitoring
    label.osko.dev/team: platform
    label.osko.dev/service: thanos-query
  annotations:
    osko.dev/datasourceRef: thanos-infra-ds
    osko.dev/magicAlerting: "true"
spec:
  description: 99.5% of Thanos Query API requests do not return a server error
  service: thanos-query
  budgetingMethod: Occurrences
  indicator:
    metadata:
      name: thanos-query-availability
    spec:
      ratioMetric:
        counter: true
        good:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: http_requests_total{job="thanos-query",handler=~"query|query_range",code!~"5.."}
        total:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: http_requests_total{job="thanos-query",handler=~"query|query_range"}
  objectives:
    - target: "0.995"
      displayName: 99.5% of queries served without a 5xx
  timeWindow:
    - duration: 28d
      isRolling: true
```

### SLO 2 — Thanos Query latency (inline SLI, histogram, burns at 10.55×)

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: thanos-query-latency
  namespace: monitoring
  labels:
    label.osko.dev/domain: observability
    label.osko.dev/system: monitoring
    label.osko.dev/team: platform
    label.osko.dev/service: thanos-query
  annotations:
    osko.dev/datasourceRef: thanos-infra-ds
    osko.dev/magicAlerting: "true"
spec:
  description: >-
    99% of Thanos Query range queries complete in under 10ms. Deliberately
    unrealistic: chosen so the error budget burns at ~10.55x and exercises the
    P2/P3/P4 alert tiers.
  service: thanos-query
  budgetingMethod: Occurrences
  indicator:
    metadata:
      name: thanos-query-latency
    spec:
      ratioMetric:
        counter: true
        good:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: http_request_duration_seconds_bucket{job="thanos-query",handler="query_range",le="0.01"}
        total:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: http_request_duration_seconds_count{job="thanos-query",handler="query_range"}
  objectives:
    - target: "0.99"
      displayName: 99% of range queries under 10ms
  timeWindow:
    - duration: 28d
      isRolling: true
```

`le="0.01"` is an exact bucket boundary on this histogram. The full set is `0.001`, `0.01`,
`0.1`, `0.3`, `0.6`, `1.0`, `3.0`, `6.0`, `20.0`, `30.0`, `60.0`, `120.0`, `240.0`, `360.0`,
`+Inf` — string formatting confirmed, since a mismatched `le` silently selects nothing.

### SLO 3 — Prometheus rule evaluation (referenced SLI, bad/total, healthy control)

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: prometheus-rule-evaluation
  namespace: monitoring
  labels:
    label.osko.dev/domain: observability
    label.osko.dev/system: monitoring
    label.osko.dev/team: platform
    label.osko.dev/service: prometheus
  annotations:
    osko.dev/datasourceRef: thanos-infra-ds
    osko.dev/magicAlerting: "true"
spec:
  description: 99.9% of Prometheus rule evaluations complete without error
  service: prometheus
  budgetingMethod: Occurrences
  indicatorRef: prometheus-rule-evaluation-success
  objectives:
    - target: "0.999"
      displayName: 99.9% of rule evaluations succeed
  timeWindow:
    - duration: 28d
      isRolling: true
```

### SLO 4 — Prometheus rule group scheduling (inline SLI, bad/total, healthy control)

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: prometheus-rule-group-scheduling
  namespace: monitoring
  labels:
    label.osko.dev/domain: observability
    label.osko.dev/system: monitoring
    label.osko.dev/team: platform
    label.osko.dev/service: prometheus
  annotations:
    osko.dev/datasourceRef: thanos-infra-ds
    osko.dev/magicAlerting: "true"
spec:
  description: 99.9% of Prometheus rule group iterations run on schedule
  service: prometheus
  budgetingMethod: Occurrences
  indicator:
    metadata:
      name: prometheus-rule-group-scheduling
    spec:
      ratioMetric:
        counter: true
        bad:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: prometheus_rule_group_iterations_missed_total{job="kube-prometheus-stack-prometheus"}
        total:
          metricSource:
            type: Thanos
            metricSourceRef: thanos-infra-ds
            spec:
              query: prometheus_rule_group_iterations_total{job="kube-prometheus-stack-prometheus"}
  objectives:
    - target: "0.999"
      displayName: 99.9% of rule group iterations on schedule
  timeWindow:
    - duration: 28d
      isRolling: true
```

### ThanosRuler

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ThanosRuler
metadata:
  name: thanos-ruler
  namespace: monitoring
spec:
  image: quay.io/thanos/thanos:v0.37.2
  ruleSelector:
    matchLabels:
      app.kubernetes.io/managed-by: osko
  ruleNamespaceSelector: {}
  queryConfig:
    name: thanos-ruler-query-config
    key: query.yaml
  alertmanagersUrl:
    - http://kube-prometheus-stack-alertmanager.monitoring.svc.cluster.local:9093
  objectStorageConfig:
    name: thanos-objstore-secret
    key: objstore.yml
  evaluationInterval: 1m
---
apiVersion: v1
kind: Secret
metadata:
  name: thanos-ruler-query-config
  namespace: monitoring
stringData:
  query.yaml: |-
    - static_configs:
        - dnssrv+_http._tcp.thanos-query.monitoring.svc.cluster.local
      scheme: http
```

A null `ruleSelector` matches **no objects at all**, so it must be set — this is the field that
must not be omitted. `ruleNamespaceSelector` behaves differently: when unspecified it restricts
discovery to the ThanosRuler's own namespace. Since every SLO here lives in `monitoring`
alongside the ruler, `{}` is not strictly required, but it is set so that SLOs added in another
namespace later are picked up without editing the ruler.

The `thanos-objstore-secret` key `objstore.yml` is reused from the existing ruler.

### Thanos Query fanout

Add to the `thanos.query.extraFlags` of the `thanos` Helm release, **after** the ThanosRuler
exists:

```
--endpoint=dnssrv+_grpc._tcp.thanos-ruler-operated.monitoring.svc.cluster.local
```

## Verification

Ordered. Each step gates the next.

- **V1 (pre-apply) — done.** The `job` label on `prometheus_rule_evaluations_total` is
  `kube-prometheus-stack-prometheus`, carrying all 74 series
  (`count by (job) (prometheus_rule_evaluations_total)` against Thanos 0.34.0). No other job
  exports the metric today, so the scoping in both Prometheus SLIs is correct as written.
- **V2** — `Datasource` reports `Ready`, printer column `Type=thanos`.
- **V3** — four `PrometheusRule` objects exist, each labelled
  `app.kubernetes.io/managed-by: osko` and `osko.dev/slo: <name>`, inheriting the SLO's
  `label.osko.dev/*` labels. **Zero `MimirRule` objects** — this is the core assertion that the
  thanos branch is taken.
- **V4** — exactly four `MagicAlertingUnsupported` warning events; no `AlertManagerConfig`
  objects; all four SLOs still report `Ready`.
- **V5** — ThanosRuler `/api/v1/rules` lists eight groups: `<slo>_recording` and `<slo>_alert`
  for each of the four SLOs.
- **V6** — Thanos Query returns non-empty `osko_sli_measurement`. This is the assertion that
  the B1 fanout fix worked; it fails if the endpoint was not added.
- **V7** — `thanos-query-latency` burn-rate alerts reach Alertmanager and the Google Chat
  bridge. Expect these to appear progressively, not at once: each tier is gated by its *long*
  window, so the P2 tier (6h) can only fire once several hours of measurement exist, and P4
  (3d) later still. A 10.55× burn does not reach the 14.4× tier, so no P1. The other three
  SLOs produce no alerts at any point — that is the control.
- **V8** — delete `thanos-query-availability`: its inline SLI and PrometheusRule are garbage
  collected. Delete `prometheus-rule-evaluation`: the shared SLI
  `prometheus-rule-evaluation-success` survives.

Short windows (5m, 30m, 1h) are meaningful immediately. The 28d reporting window only becomes
meaningful as history accumulates, so V6 and V7 are judged on short windows on day one.

## Results

Applied to dev-v2 on 2026-09-17. Gates V2-V7 all pass; V8 not yet run.

| Gate | Result |
| --- | --- |
| V2 Datasource | `Ready=True`, `Type=thanos` |
| V3 rule delivery | 4 PrometheusRules with the expected labels, **0 MimirRules** |
| V4 magic alerting | 4 `MagicAlertingUnsupported` warnings, 0 AlertManagerConfigs, all SLOs `Ready` |
| V5 discovery | 8 rule groups — `_recording` (11 rules) and `_alert` (8 recording + 4 alerting) per SLO |
| V6 self-readback | `osko_sli_measurement`, `osko_sli_total`, `osko_error_budget_burn_rate`, `osko_slo_target` all readable through Thanos Query |
| V7 alerting | `thanos-query-latency_alert_page_high` (P2) fired and reached Alertmanager; P1 correctly stayed inactive |
| V8 ownership | Verified statically via `ownerReferences` — see below |

V8 was confirmed without deleting anything. `kubectl delete` is blocked by local policy, but the
cascade outcome follows deterministically from owner references and Kubernetes garbage
collection, so inspecting them proves the same property:

| Object | `ownerReferences` | Behaviour on SLO deletion |
| --- | --- | --- |
| SLI `thanos-query-availability` | its SLO | collected |
| SLI `thanos-query-latency` | its SLO | collected |
| SLI `prometheus-rule-group-scheduling` | its SLO | collected |
| SLI `prometheus-rule-evaluation-success` | **none** | **survives** |
| All 4 generated PrometheusRules | their SLO | collected |

The three inline indicators became owned SLI objects; the hand-written shared SLI has no owner.
That is the inline-versus-referenced distinction working as documented in
`docs/OWNERSHIP-MODEL.md`.

The three healthy controls sat at exactly `1.000` across every window with `0.000` burn, and
produced no alerts — the intended negative result.

### Correction: the predicted burn rate was wrong

D4 predicted an SLI of 0.8945 and a burn of 10.55x. Measured steady state is **0.91-0.98**
depending on window, with burn around 2-3x.

The original figure was measured while this analysis was itself issuing heavy survey queries
against Thanos Query — hundreds of label and series lookups across 2091 metric names. That load
inflated `query_range` latency, and the SLO measures exactly that. The measurement perturbed the
thing being measured.

Two consequences worth keeping in mind:

- This SLO is **partly self-referential**. The ruler's own evaluation queries are
  `thanos-query` traffic, so the SLI moves in response to the SLO infrastructure itself. That is
  inherent to dogfooding the observability stack, not a defect, but it makes the signal noisy.
- The alert outcome matched the design anyway (P2/P3/P4, no P1), because short-window burn
  spikes above the steady-state average. Had it not, raising the target to `0.998` would restore
  roughly 11x burn against the measured SLI.

### Observed label mapping

`label.osko.dev/<key>` on the SLO becomes a bare `<key>` label on the generated series — so
`label.osko.dev/team: platform` surfaces as `team="platform"`. Generated series also carry
`slo_name`, `sli_name`, `namespace`, `window`, and `thanos_ruler_replica`. There is no `slo`
label; queries must use `slo_name`.

## Findings for upstream OSKO

Discovered while designing this, independent of whether the PoC is applied.

- **F1 — gauge SLIs are not expressible.** `rangeExpr` always emits `sum(...)`, so any SLI
  whose denominator is a series *count* rather than a series *sum* cannot be written. See D8.
  Affects any "fraction of healthy instances" style objective.
- **F2 — the Datasource readiness probe echoes its payload into a Kubernetes event.**
  `datasource_controller.go:149` formats the full `up` result vector into the
  `DatasourceConnected` event message. On dev-v2 that is 53 series, roughly 19,000 characters,
  on every reconcile. The probe should assert that the query succeeded rather than reproduce
  its result.
- **F3 — `syncPrometheusRules` is dead.** Declared in
  `api/osko/v1alpha1/connection_details.go:8`, read nowhere. Either wire it up or remove it;
  as-is it invites operators to set a field that does nothing.

## Out of scope

- Changing OSKO source. F1–F3 are recorded here and belong in their own issues.
- Any application outside `monitoring`. Ingress, Kong and cert-manager were all surveyed and
  carry effectively zero traffic; CoreDNS exports no metrics at all despite having a
  ServiceMonitor.
- Multi-tenancy. This Thanos has no tenancy enforcement, so `targetTenant` and `sourceTenants`
  stay unset.
- Mimir or Cortex backends.
