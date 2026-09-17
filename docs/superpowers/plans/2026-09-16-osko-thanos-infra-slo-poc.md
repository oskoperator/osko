# Thanos Infrastructure SLO PoC Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Stand up four OSKO SLOs over Thanos Query and Prometheus in the `dev-v2` cluster, proving the `thanos` Datasource backend end to end including burn-rate alert delivery.

**Architecture:** No OSKO source changes. Replace the Bitnami Thanos ruler with an operator-managed `ThanosRuler` that discovers `PrometheusRule` objects, add that ruler to Thanos Query's store fanout so OSKO's layered recording rules can read themselves back, then apply one `thanos` Datasource, one shared `SLI`, and four `SLO`s in the `monitoring` namespace.

**Tech Stack:** OSKO 0.0.22, prometheus-operator v0.81.0, Thanos 0.34.0 (ruler image v0.37.2), kube-prometheus-stack, GKE `dev-v2`.

**Design spec:** `docs/superpowers/specs/2026-09-16-osko-thanos-infra-slo-poc-design.md`

## Global Constraints

- All resources live in namespace `monitoring`. The SLO controller resolves `osko.dev/datasourceRef` against the SLO's own namespace, so Datasource and SLOs cannot be split apart.
- kubectl context is `gke_devops-309909_europe-west3_dev-v2`. Pass `--context` explicitly on every command — the default context is `colima`.
- **The human operator runs all cluster mutations.** The agent authoring this plan has no kubectl access. Every step below is either a file edit in this repo or a command for the operator to run and report back.
- Every SLI query is a **bare single-metric selector**. OSKO injects it verbatim into `sum(<aggregation>(<query>[<window>]))`. No wrapping functions, no `{__name__=~"a|b"}`.
- Every SLO carries `osko.dev/magicAlerting: "true"` and `osko.dev/datasourceRef: thanos-infra-ds`.
- Datasource type is exactly `thanos` (lowercase). SLI `metricSource.type` is exactly `Thanos`.
- Recurring `MagicAlertingUnsupported` warning events are **expected and accepted**, not a failure.
- Do not set `targetTenant`, `sourceTenants`, or `syncPrometheusRules` on the Datasource.

---

## File Structure

New directory `examples/thanos/` — the repository currently has no Thanos examples, and these are reusable beyond dev-v2.

| File | Responsibility |
| --- | --- |
| `examples/thanos/00-metamonitoring-prometheusrule.yaml` | Re-homed `PrometheusDown` alert, evaluated by Prometheus |
| `examples/thanos/01-thanos-ruler.yaml` | `ThanosRuler` CR + its `query.yaml` Secret |
| `examples/thanos/02-datasource.yaml` | `thanos` Datasource |
| `examples/thanos/03-sli-prometheus-rule-evaluation.yaml` | Shared referenced SLI |
| `examples/thanos/04-slo-thanos-query-availability.yaml` | SLO 1, inline SLI, healthy control |
| `examples/thanos/05-slo-thanos-query-latency.yaml` | SLO 2, inline SLI, burns at 10.55x |
| `examples/thanos/06-slo-prometheus-rule-evaluation.yaml` | SLO 3, referenced SLI |
| `examples/thanos/07-slo-prometheus-rule-group-scheduling.yaml` | SLO 4, inline SLI |
| `examples/thanos/README.md` | Apply order, the fanout prerequisite, and why the latency SLO is unrealistic |

Numeric prefixes encode apply order, which matters: the ruler must exist before the fanout endpoint resolves, and the Datasource must exist before any SLO referencing it.

---

### Task 1: Re-home the metamonitoring alert to Prometheus

The Bitnami ruler is about to be deleted. Its only rule group is a `PrometheusDown` alert whose
selector never matches, so it fires permanently. `absent()` needs no historical data, so this
alert belongs in Prometheus, not a Thanos ruler. Moving it first means the ThanosRuler's
`ruleSelector` stays a clean single-label match on `app.kubernetes.io/managed-by: osko`.

**Files:**
- Create: `examples/thanos/00-metamonitoring-prometheusrule.yaml`

**Interfaces:**
- Consumes: nothing.
- Produces: a `PrometheusRule` named `thanos-metamonitoring` labelled `release: kube-prometheus-stack`, matched by the existing Prometheus `ruleSelector`.

- [ ] **Step 1: Create the PrometheusRule manifest**

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: thanos-metamonitoring
  namespace: monitoring
  labels:
    # Matches the existing Prometheus ruleSelector:
    #   matchLabels: {release: kube-prometheus-stack}
    release: kube-prometheus-stack
spec:
  groups:
    - name: metamonitoring
      rules:
        - alert: PrometheusDown
          # The original Bitnami rule used up{prometheus="monitoring/prometheus-operator"}.
          # The Prometheus CR has no externalLabels, so a "prometheus" label is not
          # guaranteed to exist at all -- which is likely why that alert fired forever.
          # job="kube-prometheus-stack-prometheus" is verified present on this cluster.
          expr: absent(up{job="kube-prometheus-stack-prometheus"})
          for: 5m
          labels:
            severity: critical
          annotations:
            summary: Prometheus is not being scraped
            description: >-
              No up series exists for job="kube-prometheus-stack-prometheus",
              meaning Prometheus is down or its self-scrape target has vanished.
```

- [ ] **Step 2: Operator applies it**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 \
  apply -f examples/thanos/00-metamonitoring-prometheusrule.yaml
```
Expected: `prometheusrule.monitoring.coreos.com/thanos-metamonitoring created`

- [ ] **Step 3: Confirm Prometheus loaded the group and the alert is NOT firing**

Port-forward Prometheus, then query its rules API:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  port-forward svc/kube-prometheus-stack-prometheus 19092:9090
```
```bash
curl -s http://127.0.0.1:19092/api/v1/rules \
  | python3 -c 'import sys,json;[print(g["name"], [(r["name"], r.get("state")) for r in g["rules"]]) for g in json.load(sys.stdin)["data"]["groups"] if g["name"]=="metamonitoring"]'
```
Expected: `metamonitoring [('PrometheusDown', 'inactive')]`

`inactive` is the pass condition. `firing` means the selector still matches nothing — stop and
re-check the `job` label value before continuing.

- [ ] **Step 4: Commit**

```bash
git add examples/thanos/00-metamonitoring-prometheusrule.yaml
git commit -m "feat(examples): add thanos metamonitoring prometheusrule"
```

---

### Task 2: Replace the Bitnami ruler with an operator-managed ThanosRuler

Only the `monitoring.coreos.com/v1 ThanosRuler` CRD discovers `PrometheusRule` objects, which is
how OSKO delivers rules to Thanos. The Bitnami ruler mounts a static ConfigMap and cannot see
them.

**Files:**
- Create: `examples/thanos/01-thanos-ruler.yaml`

**Interfaces:**
- Consumes: existing Secret `monitoring/thanos-objstore-secret`, key `objstore.yml`.
- Produces: a `ThanosRuler` named `thanos-ruler`, and — created by prometheus-operator — a headless Service `thanos-ruler-operated` with ports `web`/10902 and `grpc`/10901. Task 3 depends on that Service existing.

- [ ] **Step 1: Create the ThanosRuler manifest**

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ThanosRuler
metadata:
  name: thanos-ruler
  namespace: monitoring
spec:
  image: quay.io/thanos/thanos:v0.37.2
  # A null ruleSelector matches NO objects. This field must be set.
  ruleSelector:
    matchLabels:
      app.kubernetes.io/managed-by: osko
  # When unspecified, discovery is limited to this ThanosRuler's own namespace.
  # Set to {} so SLOs added in other namespaces later are picked up without edits.
  ruleNamespaceSelector: {}
  queryConfig:
    name: thanos-ruler-query-config
    key: query.yaml
  alertmanagersUrl:
    - http://kube-prometheus-stack-alertmanager.monitoring.svc.cluster.local:9093
  # Required, not optional: recording rules must ship to object storage or the
  # long-window reads have nothing behind them.
  objectStorageConfig:
    name: thanos-objstore-secret
    key: objstore.yml
  evaluationInterval: 1m
---
apiVersion: v1
kind: Secret
metadata:
  # Must live in the same namespace as the ThanosRuler above.
  name: thanos-ruler-query-config
  namespace: monitoring
stringData:
  query.yaml: |-
    - static_configs:
        - dnssrv+_http._tcp.thanos-query.monitoring.svc.cluster.local
      scheme: http
```

- [ ] **Step 2: Disable the Bitnami ruler**

In the `thanos` Helm release values, set:
```yaml
ruler:
  enabled: false
```
Then upgrade the release. Expected: StatefulSet `monitoring/thanos-ruler` and ConfigMap
`thanos-ruler-configmap` are removed.

Confirm:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring get sts thanos-ruler
```
Expected: `Error from server (NotFound): statefulsets.apps "thanos-ruler" not found`

- [ ] **Step 3: Apply the ThanosRuler**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 \
  apply -f examples/thanos/01-thanos-ruler.yaml
```
Expected:
```
thanosruler.monitoring.coreos.com/thanos-ruler created
secret/thanos-ruler-query-config created
```

- [ ] **Step 4: Confirm the ruler is running and the governing Service exists**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get sts,pods | grep thanos-ruler
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get svc thanos-ruler-operated -o wide
```
Expected: StatefulSet `thanos-ruler-thanos-ruler` with `1/1` ready, pod
`thanos-ruler-thanos-ruler-0` in `Running`, and a Service with `CLUSTER-IP  None` exposing
`10902/TCP,10901/TCP`.

The operator names the StatefulSet `thanos-ruler-<CR name>`, so the CR named `thanos-ruler`
produces `thanos-ruler-thanos-ruler`. That is not a typo, and it does not collide with the
Bitnami StatefulSet removed in Step 2.

If the pod crash-loops, check the query config — the operator does not validate the Secret's
contents, and a malformed `query.yaml` surfaces only as a crashing pod:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  logs thanos-ruler-thanos-ruler-0 --tail=40
```

- [ ] **Step 5: Commit**

```bash
git add examples/thanos/01-thanos-ruler.yaml
git commit -m "feat(examples): add operator-managed thanos ruler for osko rule discovery"
```

---

### Task 3: Add the ruler to Thanos Query's store fanout

This is the blocker identified as B1 in the spec. OSKO's rules are layered: the reporting-window
rule reads back `osko_sli_measurement`, and `osko_error_budget_burn_rate` reads that. The ruler
evaluates against Thanos Query, which today sees only the Prometheus sidecars and the store
gateway. Without this change every dependent rule returns empty for hours and no alert fires.

**Files:** none in this repo — this is a change to the `thanos` Helm release values.

**Interfaces:**
- Consumes: Service `thanos-ruler-operated` from Task 2. **Task 2 must be complete first**, or the DNS name will not resolve.
- Produces: Thanos Query able to read series recorded by the ruler.

- [ ] **Step 1: Add the endpoint to the Helm values**

In the `thanos` Helm release, add to `query.extraFlags`:
```yaml
query:
  extraFlags:
    - --endpoint=dnssrv+_grpc._tcp.thanos-ruler-operated.monitoring.svc.cluster.local
```

This must be *added to* the existing endpoints, not replace them. After the upgrade
`thanos-query` should carry three `--endpoint` flags in total.

- [ ] **Step 2: Confirm all three endpoints are present**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get deploy thanos-query -o jsonpath='{.spec.template.spec.containers[0].args}' \
  | tr ',' '\n' | grep endpoint
```
Expected exactly three lines:
```
--endpoint=dnssrv+_grpc._tcp.kube-prometheus-stack-thanos-discovery.monitoring.svc.cluster.local
--endpoint=dnssrv+_grpc._tcp.thanos-storegateway.monitoring.svc.cluster.local
--endpoint=dnssrv+_grpc._tcp.thanos-ruler-operated.monitoring.svc.cluster.local
```

- [ ] **Step 3: Confirm Thanos Query registered the ruler as a store**

Port-forward **`thanos-query`**, not query-frontend — `/api/v1/stores` is served by Query
itself, and query-frontend only proxies the query endpoints:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  port-forward svc/thanos-query 19094:9090
```
```bash
curl -s http://127.0.0.1:19094/api/v1/stores \
  | python3 -c 'import sys,json;d=json.load(sys.stdin)["data"];[print(k, [s["name"] for s in v]) for k,v in d.items()]'
```
Expected: a `rule` entry listing the `thanos-ruler-operated` endpoint, alongside `sidecar` and
`store` entries.

If the rule store is missing, DNS has not resolved yet. Thanos re-resolves periodically; wait
one minute and retry before investigating.

---

### Task 4: Apply the Datasource

**Files:**
- Create: `examples/thanos/02-datasource.yaml`

**Interfaces:**
- Consumes: nothing.
- Produces: Datasource `thanos-infra-ds` in `monitoring`. Every SLO in Tasks 5-6 references it by name via the `osko.dev/datasourceRef` annotation.

- [ ] **Step 1: Create the Datasource manifest**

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
    # Flat osko/v1alpha1 shape. Deliberately no targetTenant (this Thanos has no
    # tenancy enforcement) and no sourceTenants (emits SourceTenantsIgnored on thanos).
    address: http://thanos-query-frontend.monitoring.svc.cluster.local:9090
```

- [ ] **Step 2: Apply it**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 \
  apply -f examples/thanos/02-datasource.yaml
```
Expected: `datasource.openslo.com/thanos-infra-ds created`

- [ ] **Step 3: Verification gate V2 — Datasource reports Ready**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get datasource thanos-infra-ds
```
Expected columns: `TYPE` is `thanos`, `READY` is `True`.

The readiness probe is an instant `up` query against the address with no `/prometheus` suffix.
If `READY` is `False`, check the events:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get events --field-selector involvedObject.name=thanos-infra-ds
```
A `DatasourceConnectionFailed` event names the address it tried.

Note: the `DatasourceConnected` success event embeds the entire `up` result vector — roughly
19,000 characters on this cluster. That is upstream finding F2 in the spec, not a failure here.

- [ ] **Step 4: Commit**

```bash
git add examples/thanos/02-datasource.yaml
git commit -m "feat(examples): add thanos datasource example"
```

---

### Task 5: Apply the shared SLI and both Thanos Query SLOs

**Files:**
- Create: `examples/thanos/03-sli-prometheus-rule-evaluation.yaml`
- Create: `examples/thanos/04-slo-thanos-query-availability.yaml`
- Create: `examples/thanos/05-slo-thanos-query-latency.yaml`

**Interfaces:**
- Consumes: Datasource `thanos-infra-ds` from Task 4.
- Produces: SLI `prometheus-rule-evaluation-success` (consumed by Task 6's SLO 3 via `indicatorRef`), and `PrometheusRule` objects `thanos-query-availability` and `thanos-query-latency`.

- [ ] **Step 1: Create the shared SLI**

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

The `job` scope is future-proofing: Thanos Ruler also exports `prometheus_rule_*` metrics, and
once the Task 2 ruler is scraped an unscoped query would fold OSKO's own rule evaluations into
the SLI that measures them.

- [ ] **Step 2: Create SLO 1, Thanos Query availability**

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

- [ ] **Step 3: Create SLO 2, Thanos Query latency — the burning SLO**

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
    P2/P3/P4 alert tiers. Live SLI at authoring time was 0.8945.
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

`le="0.01"` is an exact bucket boundary. The full verified set is `0.001`, `0.01`, `0.1`, `0.3`,
`0.6`, `1.0`, `3.0`, `6.0`, `20.0`, `30.0`, `60.0`, `120.0`, `240.0`, `360.0`, `+Inf`. A
mismatched `le` string silently selects nothing.

- [ ] **Step 4: Apply all three**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 apply \
  -f examples/thanos/03-sli-prometheus-rule-evaluation.yaml \
  -f examples/thanos/04-slo-thanos-query-availability.yaml \
  -f examples/thanos/05-slo-thanos-query-latency.yaml
```
Expected:
```
sli.openslo.com/prometheus-rule-evaluation-success created
slo.openslo.com/thanos-query-availability created
slo.openslo.com/thanos-query-latency created
```

- [ ] **Step 5: Confirm both SLOs are Ready**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring get slo
```
Expected: both SLOs show `READY` = `True` and `WINDOW` = `28d`.

`Ready=True` despite magic alerting being unsupported is the correct outcome — the backend
refuses only the `AlertManagerConfig`, not the SLO.

- [ ] **Step 6: Commit**

```bash
git add examples/thanos/03-sli-prometheus-rule-evaluation.yaml \
        examples/thanos/04-slo-thanos-query-availability.yaml \
        examples/thanos/05-slo-thanos-query-latency.yaml
git commit -m "feat(examples): add thanos query availability and latency SLOs"
```

---

### Task 6: Apply both Prometheus SLOs

**Files:**
- Create: `examples/thanos/06-slo-prometheus-rule-evaluation.yaml`
- Create: `examples/thanos/07-slo-prometheus-rule-group-scheduling.yaml`

**Interfaces:**
- Consumes: SLI `prometheus-rule-evaluation-success` from Task 5, Datasource from Task 4.
- Produces: `PrometheusRule` objects `prometheus-rule-evaluation` and `prometheus-rule-group-scheduling`, completing the set of four.

- [ ] **Step 1: Create SLO 3, referencing the shared SLI**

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
  # Referenced, not inline: this SLI is shared and survives deletion of this SLO.
  indicatorRef: prometheus-rule-evaluation-success
  objectives:
    - target: "0.999"
      displayName: 99.9% of rule evaluations succeed
  timeWindow:
    - duration: 28d
      isRolling: true
```

- [ ] **Step 2: Create SLO 4, inline SLI on the bad/total path**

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

- [ ] **Step 3: Apply both**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 apply \
  -f examples/thanos/06-slo-prometheus-rule-evaluation.yaml \
  -f examples/thanos/07-slo-prometheus-rule-group-scheduling.yaml
```
Expected:
```
slo.openslo.com/prometheus-rule-evaluation created
slo.openslo.com/prometheus-rule-group-scheduling created
```

- [ ] **Step 4: Verification gate V3 — four PrometheusRules, zero MimirRules**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get prometheusrule -l app.kubernetes.io/managed-by=osko
kubectl --context gke_devops-309909_europe-west3_dev-v2 -A get mimirrule
```
Expected: exactly four PrometheusRules — `thanos-query-availability`, `thanos-query-latency`,
`prometheus-rule-evaluation`, `prometheus-rule-group-scheduling` — and
`No resources found` for MimirRule.

**Zero MimirRules is the core assertion of this PoC.** It proves the thanos branch was taken.

Confirm the inherited labels landed too:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get prometheusrule thanos-query-latency -o jsonpath='{.metadata.labels}'
```
Expected: the four `label.osko.dev/*` labels from the SLO, plus
`app.kubernetes.io/managed-by: osko` and `osko.dev/slo: thanos-query-latency`.

- [ ] **Step 5: Verification gate V4 — magic alerting refused, SLOs still Ready**

Run:
```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get events --field-selector reason=MagicAlertingUnsupported
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring get alertmanagerconfigs.osko.dev
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring get slo
```
Expected: warning events naming all four SLOs; `No resources found` for AlertManagerConfig; all
four SLOs `READY` = `True`.

- [ ] **Step 6: Commit**

```bash
git add examples/thanos/06-slo-prometheus-rule-evaluation.yaml \
        examples/thanos/07-slo-prometheus-rule-group-scheduling.yaml
git commit -m "feat(examples): add prometheus rule engine SLOs"
```

---

### Task 7: Verify rule delivery, self-readback, and alert firing

This task adds no manifests. It confirms the pipeline actually works end to end.

**Files:** none.

**Interfaces:**
- Consumes: everything from Tasks 2-6.
- Produces: pass/fail evidence for gates V5, V6, V7.

- [ ] **Step 1: Verification gate V5 — the ruler discovered all eight rule groups**

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  port-forward svc/thanos-ruler-operated 19091:10902
```
```bash
curl -s http://127.0.0.1:19091/api/v1/rules \
  | python3 -c 'import sys,json;print(sorted(g["name"] for g in json.load(sys.stdin)["data"]["groups"]))'
```
Expected exactly:
```
['prometheus-rule-evaluation_alert', 'prometheus-rule-evaluation_recording',
 'prometheus-rule-group-scheduling_alert', 'prometheus-rule-group-scheduling_recording',
 'thanos-query-availability_alert', 'thanos-query-availability_recording',
 'thanos-query-latency_alert', 'thanos-query-latency_recording']
```

Two groups per SLO confirms `magicAlerting: "true"` split the burn-rate rules into an alert
group even though the backend refused the AlertManagerConfig.

If only `_recording` groups appear, the annotation was dropped. If nothing appears, the
`ruleSelector` did not match — re-check the `app.kubernetes.io/managed-by: osko` label.

- [ ] **Step 2: Verification gate V6 — Thanos Query can read the ruler's own output**

This is the assertion that the Task 3 fanout fix worked. Wait at least 5 minutes after Step 1
so the recording rules have evaluated.

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  port-forward svc/thanos-query-frontend 19090:9090
```
```bash
curl -sG --data-urlencode 'query=count by (__name__) ({__name__=~"osko_sli_.*|osko_error_budget_.*"})' \
  http://127.0.0.1:19090/api/v1/query \
  | python3 -c 'import sys,json;r=json.load(sys.stdin)["data"]["result"];print("EMPTY -- FANOUT FIX DID NOT WORK" if not r else "\n".join("%s => %s"%(x["metric"]["__name__"],x["value"][1]) for x in r))'
```
Expected: non-empty, listing `osko_sli_total`, `osko_sli_measurement`, and
`osko_error_budget_burn_rate`.

`EMPTY` means Thanos Query cannot see the ruler. Return to Task 3.

- [ ] **Step 3: Confirm the latency SLI is burning and the others are not**

```bash
curl -sG --data-urlencode 'query=osko_sli_measurement' http://127.0.0.1:19090/api/v1/query \
  | python3 -c 'import sys,json;[print("%-34s %-6s %s"%(x["metric"].get("slo"),x["metric"].get("window"),x["value"][1])) for x in json.load(sys.stdin)["data"]["result"]]'
```
Expected: `thanos-query-latency` rows near `0.89`; the other three near `1.0`.

- [ ] **Step 4: Verification gate V7 — burn-rate alerts reach Alertmanager**

Alerts appear progressively: each tier is gated by its *long* window, so P2 (6h) needs several
hours of measurement and P4 (3d) longer still. A 10.55x burn does not reach the 14.4x tier, so
**no P1 should ever fire**.

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  port-forward svc/kube-prometheus-stack-alertmanager 19093:9093
```
```bash
curl -s http://127.0.0.1:19093/api/v2/alerts \
  | python3 -c 'import sys,json;[print(a["labels"].get("alertname"), a["labels"].get("severity"), a["status"]["state"]) for a in json.load(sys.stdin)]'
```
Expected over time: `thanos-query-latency_alert_*` entries appear. No alerts referencing the
other three SLOs.

Confirm delivery reached the Google Chat bridge by checking the channel fed by
`alertmanager-2-gchat-calert`.

---

### Task 8: Verify the ownership model, then restore

Gate V8. This deliberately deletes resources, so it runs last.

**Files:** none.

**Interfaces:**
- Consumes: the four SLOs and the shared SLI.
- Produces: evidence that inline SLIs cascade and referenced SLIs do not.

- [ ] **Step 1: Delete an inline-SLI SLO and confirm cascade**

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  delete slo thanos-query-availability
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get sli,prometheusrule | grep thanos-query-availability
```
Expected: no matches. Both the inline SLI and the PrometheusRule are garbage collected via
owner references.

- [ ] **Step 2: Delete the referenced-SLI SLO and confirm the SLI survives**

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  delete slo prometheus-rule-evaluation
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  get sli prometheus-rule-evaluation-success
```
Expected: the SLI still exists. It is referenced, not owned.

- [ ] **Step 3: Restore both SLOs**

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 apply \
  -f examples/thanos/04-slo-thanos-query-availability.yaml \
  -f examples/thanos/06-slo-prometheus-rule-evaluation.yaml
```
Expected: both recreated and `READY` = `True` within one reconcile.

---

### Task 9: Document the example set

**Files:**
- Create: `examples/thanos/README.md`

**Interfaces:**
- Consumes: all manifests from Tasks 1-6.
- Produces: the entry point for anyone reusing these examples.

- [ ] **Step 1: Write the README**

```markdown
# Thanos backend examples

A working OSKO SLO set against a Thanos stack, exercised on a live cluster.

## Prerequisites

Thanos Ruler has no rule-write API, so OSKO delivers rules as `PrometheusRule` objects
discovered by a prometheus-operator `ThanosRuler`. Two things must be true before any SLO here
will produce data:

1. A `ThanosRuler` exists with `ruleSelector` matching `app.kubernetes.io/managed-by: osko`.
   See `01-thanos-ruler.yaml`.
2. **Thanos Query must include the ruler in its store fanout.** OSKO's rules are layered —
   the error-budget rule reads back `osko_sli_measurement`, which the ruler itself records. If
   Thanos Query cannot see the ruler, every dependent rule returns empty until blocks ship to
   object storage hours later.

   ```
   --endpoint=dnssrv+_grpc._tcp.thanos-ruler-operated.<namespace>.svc.cluster.local
   ```

   Add this *after* the `ThanosRuler` exists — the Service is created by the operator.

## Apply order

Files are numbered in dependency order. The Datasource must exist before any SLO that
references it.

## Magic alerting

`osko.dev/magicAlerting: "true"` is set on every SLO here. On a Thanos backend this does **not**
create an `AlertManagerConfig` — Thanos has no Alertmanager configuration API — and OSKO emits a
`MagicAlertingUnsupported` warning event per reconcile. The annotation still splits the
generated rules into `<slo>_recording` and `<slo>_alert` groups containing real alerting rules,
which is what you want: route them with the ruler's `--alertmanagers.url`.

## The latency SLO is deliberately unrealistic

`05-slo-thanos-query-latency.yaml` targets 99% of range queries under 10ms. Real Thanos Query
latency on the reference cluster puts that SLI at ~0.8945, burning error budget at ~10.55x and
tripping the P2/P3/P4 alert tiers. It exists to prove the alerting path works. The other three
SLOs sit at 1.0 and prove healthy SLOs do not page.

Retarget it before copying into anything you actually rely on.

## No gauge SLI here

OSKO injects each query into `sum(<aggregation>(<query>[<window>]))`. A "fraction of healthy
instances" objective needs a `count()` denominator, which that wrapper cannot express, so
`counter: false` is unused in this set.
```

- [ ] **Step 2: Commit**

```bash
git add examples/thanos/README.md
git commit -m "docs(examples): document thanos example set and its prerequisites"
```

---

## Rollback

If the PoC needs to be removed:

```bash
kubectl --context gke_devops-309909_europe-west3_dev-v2 -n monitoring \
  delete -f examples/thanos/ --ignore-not-found
```

SLO deletion cascades to inline SLIs, PrometheusRules, and AlertManagerConfigs. The shared SLI
and the Datasource are deleted explicitly by the same command since they are in the directory.

Reverting the Helm changes is separate: re-enable `thanos.ruler.enabled` and drop the added
`--endpoint` flag from `query.extraFlags`.
