# OpenSLO v2alpha and Alerting from OpenSLO Objects

* Status: accepted
* Date: 2026-12-23

## Context and Problem Statement

OSKO should be driven by OpenSLO objects alone, without fields OpenSLO does not know and
without kinds of its own where a standard one exists. Two things stand in the way.

**OpenSLO v1 does not fit Kubernetes.** `apiVersion: openslo/v1`, `metadata.displayName` and
lists as label values are impossible there. v2alpha fixes all three, but upstream calls it
unstable: its proposal says `service` where its Go SDK says `serviceRef`. OSKO's own v1 types
add gaps: numbers are only accepted as strings, `burnrate` only as `Burnrate`, and the kind is
`Datasource` instead of `DataSource`.

**Alerting is only partly driven by OpenSLO.** Since 0.0.25 the routes come from `AlertPolicy`,
but receivers are written by hand, only the severity of an `AlertCondition` counts, and a tenant
needs an `AlertManagerConfig` of our own. OpenSLO leaves the details of a notification target to
the implementation, so it has no field for a key or a channel, in v2alpha either.

## Decision 1: Prometheus Operator's AlertmanagerConfig is the only output

For each SLO with alert policies OSKO creates one `monitoring.coreos.com/v1alpha1`
`AlertmanagerConfig`, owned by the SLO, with its routes, receivers and inhibition rules.
Credentials stay references to Secrets.

```
SLO -> AlertPolicy -> AlertCondition           -> PrometheusRule       (alerts)
                   -> AlertNotificationTarget  -> AlertmanagerConfig   (routes, receivers)
                                                     |-> Prometheus Operator picks it up
                                                     `-> OSKO merges it and pushes it to Mimir
```

Both kinds of backend then use the same objects, and Thanos and Prometheus setups get routing,
which they do not have today.

A notification target names its Secret in an annotation. OpenSLO reserves annotations for
details of the implementation:

```yaml
apiVersion: openslo.com/v2alpha
kind: AlertNotificationTarget
metadata:
  name: on-call
  annotations:
    osko.dev/secretRef: pagerduty/routing-key   # <Secret>/<key>
spec:
  target: pagerduty                             # or slack, webhook
```

Slack can also set `osko.dev/channel`. `osko.dev/receiverRef` stays, for receivers that need more
than this. A target with neither is reported and does not hold up the others.

**Limit:** by default Prometheus Operator only routes alerts whose `namespace` label is the
namespace of the `AlertmanagerConfig`. OSKO sets that label to the namespace of the SLO, except
where `osko.dev/groupBy` uses it. Such SLOs need `alertmanagerConfigMatcherStrategy: None`.

## Decision 2: OSKO's AlertManagerConfig goes away

Mimir holds one configuration per tenant, so something has to say who owns it and where alerts
go that no policy covers. That moves to the DataSource. OpenSLO allows any content in
`connectionDetails`, so this adds no field to its schema:

```yaml
kind: DataSource
spec:
  type: mimir
  connectionDetails:
    address: http://mimir.monitoring.svc
    targetTenant: infra
    alertmanagerConfigRef: routing   # the root route of the tenant
```

The rules of 0.0.25 stay: without the reference OSKO never touches the tenant, a second owner is
refused, nothing is written if the root is broken, and the configuration moves with the tenant.

`AlertManagerConfig` is deprecated for one release and then removed. Its `secretRef` is the only
way to use receivers OSKO cannot convert, so removal waits for decision 5.

## Decision 3: An AlertCondition creates its own alert

| Condition | Alert |
| --- | --- |
| With `threshold` and `lookbackWindow` | One alert: burn rate over `lookbackWindow`, compared by `op` with `threshold`, for `alertAfter` |
| With only a `severity` | Routes the four built-in burn-rate alerts by severity, as today |

- `osko.dev/magicAlerting` keeps creating the four built-in alerts. They follow the Google SRE
  workbook and stay the recommendation: one window alone either reacts late or keeps firing long
  after recovery.
- The alert carries the name of its condition, and the policy routes only that alert. This changes
  what 0.0.25 does with a condition that sets both a severity and a threshold.
- `alertWhenNoData` adds an alert for a missing burn rate. `alertWhenResolved` sets `sendResolved`.
- `alertWhenBreaching: false` creates no alert for the breach. Kubernetes cannot tell `false` from
  a missing field once the types drop it, so the field has to become optional in our types.

## Decision 4: v2alpha next to v1, without a conversion webhook

`openslo.com/v2alpha` is served next to `v1` for every kind. Because fields are renamed, Kubernetes
would normally need a conversion webhook, and that a certificate and an operator that is always
reachable. Instead both versions share one schema that knows the fields of both, and OSKO
translates them into one internal model when it reads an object.

| v1 | v2alpha |
| --- | --- |
| `indicator`, `indicatorRef` | `sli`, `sliRef` |
| `metricSource.metricSourceRef` | `dataSourceRef` |
| `metricSource.type`, `.spec` | `dataSourceSpec`, `spec` |
| `service` | `service` or `serviceRef`, until upstream settles |
| `M`, `Q`, `Y` durations | not allowed |

- Validation rules reject an object that mixes the names of both versions.
- Numbers are accepted as numbers and as strings in both versions, and `burnrate` in any case. That
  closes the v1 gaps as well.
- v1 stays the stored and the default version, so existing objects and tools see no change.
- The price: `kubectl explain` shows the fields of both versions, and an SLO written as v2alpha
  still has its v2alpha field names when read as v1.

`DataSource` becomes a kind of its own with the plural `openslodatasources`, because Kubernetes
names a CRD after its plural and `datasources` is taken. `Datasource` keeps working and is
deprecated. If both exist under one name, the `DataSource` wins and the status says so.

The types stay ours. The ones of the OpenSLO Go SDK lack the DeepCopy code Kubernetes needs
(OpenSLO/OpenSLO#292 was closed unmerged). Tests run the SDK's examples and validators against our
schema, so that we notice when upstream changes.

### Verified

On a local API server (1.27): an SLO created as v2alpha keeps its fields and its numbers when read
as v1 without conversion, and `DataSource` and `Datasource` exist side by side with different
plurals. Not yet verified: the mixed-name rules, and the Go SDK in our build.

## Decision 5: Replace the Mimir library

OSKO uses a few HTTP calls of a 2023 Mimir module that pins an old Prometheus. That keeps
Prometheus Operator's own converter, public since v0.83.0, from building. A small HTTP client of our
own removes the pin, and the converter then replaces ours and supports all of its receivers.

## Order of Work

Each step is a pull request that can be released alone.

1. Receivers from notification targets and the generated `AlertmanagerConfig`. Then, separately because
   it changes who may write and delete the configuration of a tenant,
   `connectionDetails.alertmanagerConfigRef`. Deprecate `AlertManagerConfig`.
2. Alerts from `AlertCondition`.
3. The internal model and v2alpha for all kinds, including `DataSource`.
4. The HTTP client and the operator's converter. Then remove `AlertManagerConfig`.

Alerting comes first because it is what users miss, and because v2alpha does not change the alerting
kinds apart from numbers and metadata. Step 3 is developed in parallel on its own branch, starting with
the types and the schema, and is rebased onto steps 1 and 2 before it touches the controllers.

## Considered Options

* **Conversion webhook**: the standard way and a clean view per version. Rejected for its certificate
  and because a stopped operator would make every SLO unreadable.
* **v2alpha only**: least code, but breaks every existing object for a version upstream calls unstable.
* **OSKO fields on OpenSLO kinds**: rejected, the objects would no longer be OpenSLO.
* **Waiting for upstream CRDs** (OpenSLO/OpenSLO#284): open since 2024 without a schedule.
