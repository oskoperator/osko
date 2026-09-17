# Thanos backend examples

A working OSKO SLO set against a Thanos stack, exercised on a live cluster.

## Prerequisites

Thanos Ruler has no rule-write API, so OSKO delivers rules as `PrometheusRule` objects
discovered by a prometheus-operator `ThanosRuler`. Two things must be true before any SLO here
will produce data:

1. A `ThanosRuler` exists with `ruleSelector` matching `app.kubernetes.io/managed-by: osko`.
   See `01-thanos-ruler.yaml`.

2. **Thanos Query must include the ruler in its store fanout.** OSKO's rules are layered — the
   error-budget rule reads back `osko_sli_measurement`, which the ruler itself records. If
   Thanos Query cannot see the ruler, every dependent rule returns empty until blocks ship to
   object storage hours later, and no burn-rate alert ever fires.

   ```
   --endpoint=dnssrv+_grpc._tcp.thanos-ruler-operated.<namespace>.svc.cluster.local
   ```

   Add this **after** the `ThanosRuler` exists — the `thanos-ruler-operated` Service is created
   by the operator in response to the CR, so the name does not resolve before then.

Verify the ruler registered as a store against Thanos Query itself, not query-frontend
(`/api/v1/stores` is not proxied):

```bash
curl -s http://<thanos-query>:9090/api/v1/stores | jq '.data | keys'
```

## Apply order

Files are numbered in dependency order. The Datasource must exist before any SLO that
references it, and the referenced SLI must exist before the SLO that points at it.

```bash
kubectl apply -f examples/thanos/
```

| File | Purpose |
| --- | --- |
| `00-metamonitoring-prometheusrule.yaml` | `PrometheusDown` alert, evaluated by Prometheus |
| `01-thanos-ruler.yaml` | `ThanosRuler` + its query-config Secret |
| `02-datasource.yaml` | `thanos` Datasource |
| `03-sli-prometheus-rule-evaluation.yaml` | Shared, referenced SLI |
| `04-slo-thanos-query-availability.yaml` | Inline SLI, `good`/`total`, healthy control |
| `05-slo-thanos-query-latency.yaml` | Inline SLI, histogram, **burns and pages** |
| `06-slo-prometheus-rule-evaluation.yaml` | Referenced SLI, `bad`/`total` |
| `07-slo-prometheus-rule-group-scheduling.yaml` | Inline SLI, `bad`/`total` |

## Magic alerting

`osko.dev/magicAlerting: "true"` is set on every SLO here. On a Thanos backend this does **not**
create an `AlertManagerConfig` — Thanos has no Alertmanager configuration API — and OSKO emits a
`MagicAlertingUnsupported` warning event per SLO per reconcile. Those warnings are expected.

The annotation is still worth setting: it splits the generated rules into `<slo>_recording` and
`<slo>_alert` groups, and the alert group contains real alerting rules. Route them with the
ruler's `--alertmanagers.url`.

The SLO stays `Ready`. Only the Alertmanager routing is skipped.

## The latency SLO is deliberately unrealistic

`05-slo-thanos-query-latency.yaml` targets 99% of range queries under 10ms. Real Thanos Query
latency on the reference cluster puts that SLI at ~0.8945, burning error budget at ~10.55× and
tripping the P2/P3/P4 tiers. It exists to prove the alerting path works end to end.

The other three SLOs sit at 1.0. They are not filler — they prove healthy SLOs do **not** page,
which is the other half of a credible alerting test.

Retarget the latency SLO before copying it into anything you actually rely on.

## Query shape

Every query is a bare, single-metric selector. OSKO injects it verbatim into:

```
sum(<aggregation>(<query>[<window>]))
```

So no wrapping functions, and no multi-metric selectors like `{__name__=~"a|b"}`.

`counter: true` selects `rate()`; `counter: false` selects `avg_over_time()` for gauges. Using
`avg_over_time()` on a counter yields its lifetime average and silently stops fast-burn alerts
from firing.

## No gauge SLI here

A "fraction of healthy instances" objective needs a `count()` denominator — `sum(up) / count(up)`
— and the wrapper above can only ever emit `sum(...)`. `avg_over_time((up >= 0)[5m])` is a parse
error, because range selectors apply to selectors rather than expressions. So `counter: false`
is unused in this set.
