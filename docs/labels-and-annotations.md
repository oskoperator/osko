# Labels and annotations

OSKO resources often use labels and annotations for configuring different behaviors for different
OpenSLO types. This is the documentation of the available labels and annotations that you can use
and what they are used for.

## Labels

### `label.osko.dev/<key>`

Enables labeling of Prometheus recording and alerting rules, for example for alert routing purposes.

```yaml
label.osko.dev/team: "infrastructure"
```

## Annotations

### `osko.dev/datasourceRef`

Configures which Datasource to use in an SLO definition.

Accepts a name of the Datasource as string.

```yaml
osko.dev/datasourceRef: "mimir-infra-ds"
```

### `osko.dev/baseWindow`

Configures the base window for an individual SLO (instead of the default of "5m" specified in the config).

Accepts a string in the [time.Duration](https://pkg.go.dev/time#Duration) format.

```yaml
osko.dev/baseWindow: "30m"
```

### `osko.dev/longWindowStrategy`

How windows longer than the base window are computed.

| Value | Behaviour |
| --- | --- |
| `derived` (default) | From the recorded `osko_sli_good_rate` and `osko_sli_total_rate`. The raw series are only read at the base window. |
| `raw` | Straight from the raw series for every window. Slightly more exact and works from existing history, but far more expensive: a 28d window scans 28 days of raw samples. |

### `osko.dev/magicAlerting`

Configures whether OSKO creates multiwindow, multi-burn-rate alerts for the SLO, automagically.

Accepts the string "true" as the only valid input.

```yaml
osko.dev/magicAlerting: "true"
```

The alerts are generated for every type of Datasource. The annotation alone does not
configure any routing: the SLO's alert policies do that, see
[Alertmanager configs](alertmanager-configs.md#sending-an-slos-alerts-somewhere-else).

### `osko.dev/secretRef`

Set on an `AlertNotificationTarget`, also an inline one. Names the credentials of the
target, as `<Secret>/<key>`, in the namespace of the SLO. See
[Alertmanager configs](alertmanager-configs.md#sending-an-slos-alerts-somewhere-else).

```yaml
osko.dev/secretRef: pagerduty/routing-key
```

### `osko.dev/channel`

Set next to `osko.dev/secretRef` on a target of type `slack`. Without it, Slack uses the
channel of the webhook.

```yaml
osko.dev/channel: "#checkout-alerts"
```

### `osko.dev/receiverRef`

Set on an `AlertNotificationTarget` instead of `osko.dev/secretRef`, for receivers that
need more than a Secret. Names the receiver that implements it, as `<AlertmanagerConfig>/<receiver>`, both in the same namespace. See
[Alertmanager configs](alertmanager-configs.md#sending-an-slos-alerts-somewhere-else).

```yaml
osko.dev/receiverRef: team/pager
```

### `osko.dev/alertingTool`

Chooses the vocabulary of the `severity` label OSKO stamps on the generated burn-rate
alerts. It changes nothing else.

```yaml
osko.dev/alertingTool: pagerduty
```

| Value | `severity` becomes |
| --- | --- |
| `opsgenie` (default) | `P1`, `P2`, `P3`, `P4` |
| `pagerduty` | `SEV_1`, `SEV_2`, `SEV_3`, `SEV_4` |
| `custom` | `OSKO_ALERTING_SEVERITY_CRITICAL` / `_HIGH` / `_MEDIUM` / `_LOW`, defaulting to `critical`, `high`, `medium`, `low` |

An unrecognised value falls back to `custom` rather than failing, so a typo yields the
custom defaults instead of an error.

Set the default for every SLO with `OSKO_ALERTING_TOOL` on the operator; the annotation
overrides it per SLO.

These are Alertmanager **routing labels**, not the target tool's own severity values.
`SEV_1` in particular is not a valid PagerDuty severity — PagerDuty accepts only
`critical`, `error`, `warning` and `info`, so each receiver must state one itself. See
[routing to PagerDuty](alertmanager-configs.md#example-routing-to-pagerduty-by-hand).

## Labels applied by OSKO

Generated `PrometheusRule` objects, and the `MimirRule` objects derived from them, carry:

| Label | Value | Purpose |
| --- | --- | --- |
| `app.kubernetes.io/managed-by` | `osko` | Stable selector for `ThanosRuler.ruleSelector` and `Prometheus.ruleSelector` |
| `osko.dev/slo` | The SLO's name | Traceability back to the owning SLO |

Labels on the SLO are inherited by the generated `PrometheusRule`. The two labels above are
applied on top and win on conflict.
