# Alertmanager configs

Mimir holds **one Alertmanager configuration per tenant**, and every write replaces
all of it. OSKO therefore lets exactly one object write it: an `AlertManagerConfig`
of `osko.dev`. It leads to the tenant through the Datasource in its
`osko.dev/datasourceRef` annotation, and takes the configuration from one of:

- `spec.alertmanagerConfigRef`: OSKO generates the configuration from a Prometheus
  Operator `AlertmanagerConfig` and the alert policies of the tenant's SLOs.
- `spec.secretRef`: OSKO pushes a complete configuration you wrote, unchanged.

Without such an object OSKO never touches the tenant's configuration. The burn-rate
alerts still fire; routing them is up to whoever manages that configuration.

> **Creating one replaces the tenant's whole configuration.** Save the current one
> first: `curl -s -H "X-Scope-OrgID: <tenant>" http://<mimir>/api/v1/alerts`

Mind the names: `AlertManagerConfig` (`osko.dev`) is the writer, `AlertmanagerConfig`
(`monitoring.coreos.com`) describes receivers and routes.

## Generating the configuration

```yaml
apiVersion: osko.dev/v1alpha1
kind: AlertManagerConfig
metadata:
  name: infra
  namespace: monitoring
  annotations:
    osko.dev/datasourceRef: mimir
spec:
  alertmanagerConfigRef:
    name: routing
---
apiVersion: monitoring.coreos.com/v1alpha1
kind: AlertmanagerConfig
metadata:
  name: routing
  namespace: monitoring
spec:
  receivers:
    - name: pagerduty
      pagerdutyConfigs:
        - routingKey: {name: pagerduty, key: routing-key}
  route:
    receiver: pagerduty
    routes:
      - receiver: pagerduty
        matchers: [{name: category, value: backup, matchType: "="}]
        groupBy: [alertname, namespace]
        repeatInterval: 12h
```

This is enough to route every alert of the tenant. The route is the root of the
tenant's configuration, so unlike in Prometheus Operator it is not limited to alerts
from its own namespace, and its first level cannot have matchers.

OSKO adds to it:

- the inhibition rules described under [escalation](#escalation-one-problem-one-page),
- `groupBy: [alertname, slo_namespace, slo_name, severity]`, if the root route has none,
- a PagerDuty `severity` that matches the `severity` label, and a `description`, for
  receivers that do not set them.

If Prometheus Operator runs in the same cluster and selects this object, it uses it
for its own Alertmanager as well.

## Sending an SLO's alerts somewhere else

Use the alert policies of OpenSLO. OSKO turns them into a Prometheus Operator
`AlertmanagerConfig` with the name and namespace of the SLO, which belongs to the SLO and
is deleted with it:

- **Mimir**: OSKO merges it into the tenant's configuration, if an `AlertManagerConfig`
  [generates](#generating-the-configuration) that one.
- **Prometheus and Thanos**: Prometheus Operator picks it up, see
  [below](#with-prometheus-operators-alertmanager).

OpenSLO leaves the details of a notification target to the implementation, so an
annotation names the credentials, as `<Secret>/<key>`:

```yaml
apiVersion: openslo.com/v1
kind: AlertNotificationTarget
metadata:
  name: on-call
  annotations:
    osko.dev/secretRef: pagerduty/routing-key
spec:
  target: pagerduty
---
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: checkout
  annotations:
    osko.dev/datasourceRef: mimir
    osko.dev/magicAlerting: "true"
spec:
  alertPolicies:
    - kind: AlertPolicy
      metadata:
        name: page-the-team
      spec:
        alertWhenBreaching: true
        conditions:
          - conditionRef: page
        notificationTargets:
          - targetRef: on-call
  # ...
```

| `spec.target` | The key holds | |
| --- | --- | --- |
| `pagerduty` | an Events API v2 integration key | |
| `slack` | the webhook URL | `osko.dev/channel` sets the channel |
| `webhook` | the URL | |

For anything else, write the receiver yourself in an `AlertmanagerConfig` and name it with
`osko.dev/receiverRef: <AlertmanagerConfig>/<receiver>` instead. Only that receiver is
used, not the routes next to it.

- Policies, conditions, targets, `AlertmanagerConfig` objects and Secrets are looked up in
  the namespace of the SLO. For Mimir the SLO can be in any namespace, as long as its
  Datasource has the same address and tenant as the one of the `AlertManagerConfig`.
- The `severity` of a condition is `page` (the two fast tiers), `ticket` (the two slow
  ones) or a severity label such as `P1`. A policy without conditions covers all.
- Alerts that a policy covers go only to its targets. All others follow the root route.

The `AlertPoliciesApplied` condition of the SLO says whether this worked:

| Reason | Meaning |
| --- | --- |
| `Applied` | The alerts follow the policies. |
| `Incomplete` | The listed targets are broken. Their alerts go to the other targets of the policy, or follow the root route if there are none. |
| `SettingsIgnored` | It works, but OSKO does not act on the listed settings. |
| `NoAlerts` | The SLO has policies but no `osko.dev/magicAlerting`, so there are no alerts to route. |

### With Prometheus Operator's Alertmanager

The `Alertmanager` object has to select the generated objects. They carry the labels of the
SLO and these:

```yaml
kind: Alertmanager
spec:
  alertmanagerConfigSelector:
    matchLabels:
      app.kubernetes.io/managed-by: osko
  alertmanagerConfigNamespaceSelector: {}
```

- By default Prometheus Operator applies an object only to alerts whose `namespace` label is
  the namespace of the object. The alerts of OSKO carry it, except where `osko.dev/groupBy`
  contains `namespace`. Those SLOs need `alertmanagerConfigMatcherStrategy: {type: None}`.
- Prometheus Operator lets an alert continue to the routes after the one it matched, so
  alerts can reach the receivers of other objects as well.
- An Alertmanager that selects the objects of SLOs on Mimir only uses them if it receives
  the alerts of those SLOs too.

### What is not supported

- For Mimir, receivers other than PagerDuty, Slack and webhook, their `httpConfig`, and time
  intervals. An object that uses them is rejected with the name of the field, not
  applied in part. Use `spec.secretRef` if you need them. Prometheus Operator supports
  all of its own receivers.
- The `op`, `threshold`, `lookbackWindow` and `alertAfter` of a condition, because OSKO
  generates its own burn-rate alerts, and `alertWhenNoData`.
- `alertWhenBreaching` and `alertWhenResolved` have no effect. The `sendResolved` of the
  receiver decides whether a resolved alert is sent.

## Writing the configuration yourself

The `alertmanager.yaml` key of the Secret holds a complete Alertmanager configuration:

```bash
kubectl create secret generic alertmanager-routing \
  --from-file=alertmanager.yaml=./alertmanager.yaml
```

```yaml
apiVersion: osko.dev/v1alpha1
kind: AlertManagerConfig
metadata:
  name: infra
  annotations:
    osko.dev/datasourceRef: mimir
spec:
  secretRef:
    name: alertmanager-routing
```

A `spec.secretRef.namespace` that names any other namespace is rejected: OSKO can read
Secrets cluster-wide, so following it would expose Secrets the author cannot read.

## Checking the result

The `Ready` condition of the `AlertManagerConfig` says what happened:

| Reason | Meaning |
| --- | --- |
| `Pushed` | The configuration is in Mimir. |
| `Incomplete` | It is in Mimir, but without the routes of the listed SLOs, for example because a Secret is gone. Their alerts follow the root route. |
| `InvalidConfiguration` | Nothing was written. The message says what to fix. |
| `AlreadyManaged` | Another `AlertManagerConfig` writes this tenant. It takes over if that one goes away. |
| `PushFailed` | Mimir could not be reached or rejected the configuration. OSKO retries. |
| `DatasourceNotFound` | The `osko.dev/datasourceRef` annotation names no Datasource in this namespace. |
| `Unsupported` | The Datasource type has no Alertmanager configuration API. |

Deleting the object deletes the tenant's configuration, unless another one takes over.

## Upgrading from 0.0.24 or older

OSKO used to create an `AlertManagerConfig` named `<slo>-alerting` for each SLO with
magic alerting. It now deletes those objects and **leaves the configuration they
pushed in Mimir**, so alerts keep being delivered. The `<slo>-alerting-config` Secrets
are yours and stay, but nothing reads them any more. To manage the configuration
again, choose one of the two ways above.

## Labels available for routing

Every burn-rate alert OSKO generates carries:

| Label | Example | Notes |
| --- | --- | --- |
| `slo_name` | `mimir-api-latency` | |
| `slo_namespace` | `monitoring` | the namespace of the SLO |
| `sli_name` | `mimir-api-latency-5ms` | |
| `service` | `mimir-api` | from `spec.service` |
| `severity` | `P1` | mapped from the SRE tier via the alerting tool |
| `short_window` | `5m` | the fast leg of the burn-rate pair |
| `long_window` | `1h` | the slow leg |
| `alertname` | `mimir-api-latency_alert_page_critical` | |

Any label you add to the SLO as `label.osko.dev/team: infra` appears on the alert
as `team: infra`, so arbitrary routing keys are available.

## Escalation: one problem, one page

A burning SLO trips **several tiers at once**. That is not a bug — it is what
multi-window multi-burn-rate is for. The fast tier catches a sharp burn quickly,
the slow tiers confirm a sustained one, and a genuinely broken service satisfies
all four conditions simultaneously.

Without inhibition that means four notifications for one problem. On ntfy that is
merely noisy. On PagerDuty it is four incidents and four pages at 03:00.

`inhibit_rules` fixes it. Each tier suppresses every quieter tier for the **same
`slo_name`**:

```yaml
inhibit_rules:
  - source_matchers: ['severity="P1"']
    target_matchers: ['severity=~"P2|P3|P4"']
    equal: ['slo_name']
  - source_matchers: ['severity="P2"']
    target_matchers: ['severity=~"P3|P4"']
    equal: ['slo_name']
  - source_matchers: ['severity="P3"']
    target_matchers: ['severity="P4"']
    equal: ['slo_name']
```

`equal: ['slo_name']` is what keeps this safe. A P1 on one SLO must never silence
a P4 on a different one.

The configuration OSKO generates and the shipped examples already include these rules.

### What escalation looks like

A slow burn trips P4 first and you get one low-priority notification. If the burn
accelerates, P1 starts firing, P4 is immediately suppressed, and you get one page
at the highest severity. As the incident recovers the tiers drop away in reverse.
At every moment exactly one notification stream is live per SLO.

You can watch the suppression directly:

```bash
curl -s -H "X-Scope-OrgID: <tenant>" \
  '<mimir>/alertmanager/api/v2/alerts?filter=slo_name%3D"my-slo"' \
  | jq -r '.[] | "\(.labels.severity) \(.status.state) \(.status.inhibitedBy)"'
```

```
P1   active      []
P3   suppressed  ["8a71efff422051f9"]
```

The fingerprint in `inhibitedBy` is the alert doing the suppressing.

### A caveat if you page PagerDuty

Alertmanager's `pagerduty_config` has no `dedup_key` field — PagerDuty dedupes on
the Alertmanager **group key**. Because `group_by` includes `severity`, each tier
is a separate group and therefore a separate PagerDuty incident.

So an escalation from P3 to P1 resolves the P3 incident and opens a new P1 one,
rather than raising the urgency of a single incident in place. One incident is
open at a time either way, which is usually what you want. If you would rather
have a single long-lived incident, drop `severity` from `group_by` — but then one
receiver serves every tier and the PagerDuty severity can no longer be a constant
per receiver.

## Example: routing to ntfy.sh

`devel/mimir/alertmanager-default-config.yaml` ships a working configuration that
routes each severity to [ntfy.sh](https://ntfy.sh) with a distinct priority. Copy
it, replace `NTFY_TOPIC`, and load it into the Secret of your `AlertManagerConfig`.

> An ntfy topic is effectively a password. Anyone who knows it can read your
> alerts and publish to them. Pick something unguessable and do not commit it.

```bash
sed 's/NTFY_TOPIC/your-unguessable-topic/' \
  <(kubectl get cm mimir-alertmanager-config -o jsonpath='{.data.alertmanager-fallback-config\.yaml}') \
  > /tmp/alertmanager.yaml

kubectl create secret generic alertmanager-routing \
  --from-file=alertmanager.yaml=/tmp/alertmanager.yaml
```

### Why the message needs templating on ntfy's side

Alertmanager's webhook payload is a fixed JSON document and is **not**
templatable. Point a webhook receiver straight at ntfy and the notification body
is the raw JSON — receiver, status, every label, the full `generatorURL`.

ntfy can render it instead. Setting `X-Template: 1` makes ntfy treat `X-Title` and
`X-Message` as templates evaluated against the incoming JSON, and `\n` in
`X-Message` becomes a real newline. Alertmanager sends `http_headers` values
verbatim, so the `{{ }}` passes through untouched.

```yaml
http_headers:
  X-Template:
    values: ['1']
  X-Title:
    values: ['{{if eq .status "firing"}}🔥{{else}}✅{{end}} {{(first .alerts).labels.severity}} · {{(first .alerts).labels.slo_name}}']
```

Note the shape: `http_headers` values are objects with a `values` list, not plain
strings. `Tags: bell` is rejected with
`cannot unmarshal !!str 'bell' into config.Header`.

ntfy also ships a built-in template that needs no configuration —
`https://ntfy.sh/<topic>?template=alertmanager`. It is a reasonable starting
point, but it renders `Instance: <no value>` for OSKO alerts, which carry no
`instance` label, and it has no access to the SLO-specific labels above.

## Example: routing to PagerDuty by hand

Select the tool on the SLO, which changes the `severity` label OSKO stamps on the
generated alerts:

```yaml
metadata:
  annotations:
    osko.dev/magicAlerting: "true"
    osko.dev/alertingTool: pagerduty
```

With `pagerduty` the four tiers become `SEV_1`, `SEV_2`, `SEV_3`, `SEV_4`
(`opsgenie`, the default, produces `P1`–`P4`). Set it globally instead with
`OSKO_ALERTING_TOOL=pagerduty` on the operator.

> **`SEV_1` is not a PagerDuty severity.** PagerDuty's Events API v2 accepts only
> `critical`, `error`, `warning` and `info`. `SEV_*` is an Alertmanager *routing*
> label; passing it through as `severity: '{{ .CommonLabels.severity }}'` makes
> PagerDuty reject the event. Each receiver must state a valid severity itself.

```yaml
route:
  group_by: ['slo_name', 'severity']
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h
  receiver: pd-low
  routes:
    - matchers: ['severity="SEV_1"']
      receiver: pd-critical
    - matchers: ['severity="SEV_2"']
      receiver: pd-error
    - matchers: ['severity="SEV_3"']
      receiver: pd-warning
    - matchers: ['severity="SEV_4"']
      receiver: pd-low

inhibit_rules:
  - source_matchers: ['severity="SEV_1"']
    target_matchers: ['severity=~"SEV_2|SEV_3|SEV_4"']
    equal: ['slo_name']
  - source_matchers: ['severity="SEV_2"']
    target_matchers: ['severity=~"SEV_3|SEV_4"']
    equal: ['slo_name']
  - source_matchers: ['severity="SEV_3"']
    target_matchers: ['severity="SEV_4"']
    equal: ['slo_name']

receivers:
  - name: pd-critical
    pagerduty_configs:
      - &pd
        routing_key: PAGERDUTY_INTEGRATION_KEY
        send_resolved: true
        description: '{{ .CommonLabels.slo_name }} burning error budget ({{ .CommonLabels.severity }})'
        client: osko
        details:
          slo: '{{ .CommonLabels.slo_name }}'
          sli: '{{ .CommonLabels.sli_name }}'
          service: '{{ .CommonLabels.service }}'
          windows: '{{ .CommonLabels.short_window }} and {{ .CommonLabels.long_window }}'
          firing: '{{ .Alerts.Firing | len }}'
        severity: critical
  - name: pd-error
    pagerduty_configs:
      - <<: *pd
        severity: error
  - name: pd-warning
    pagerduty_configs:
      - <<: *pd
        severity: warning
  - name: pd-low
    pagerduty_configs:
      - <<: *pd
        severity: info
```

`routing_key` is an **Events API v2** integration key, created on the PagerDuty
service under *Integrations → Add integration → Events API v2*. The whole document
lives in a Secret, so the key is not in plain sight — but it is not encrypted
either, so treat the Secret accordingly.

Unlike the ntfy webhook payload, `pagerduty_config` fields **are** templatable,
so no receiver-side rendering is needed.

## Troubleshooting

Note that `kubectl get alertmanagerconfig` is ambiguous when prometheus-operator
is installed — it resolves to `alertmanagerconfigs.monitoring.coreos.com`. Always
spell out `alertmanagerconfigs.osko.dev`.

**`Ready=True` but nothing arrives.** The config reached Mimir but the ruler
cannot reach Alertmanager. Check the ruler's own metrics:

```bash
curl -s -H "X-Scope-OrgID: <tenant>" http://<mimir>/metrics \
  | grep -E 'ruler_notifications_(sent|errors|dropped)_total'
```

`errors_total` climbing in step with `dropped_total` while `sent_total` stays at
zero means `ruler.alertmanager_url` points somewhere that does not resolve.

**Check what Mimir actually holds** for a tenant:

```bash
curl -s -H "X-Scope-OrgID: <tenant>" http://<mimir>/api/v1/alerts
```

**Send a test alert** without waiting for a real burn, which also bypasses
`repeat_interval` because the fingerprint is new:

```bash
curl -X POST -H "X-Scope-OrgID: <tenant>" -H "Content-Type: application/json" \
  -d '[{"labels":{"alertname":"test","severity":"P1","slo_name":"test-slo"}}]' \
  http://<mimir>/alertmanager/api/v2/alerts
```
