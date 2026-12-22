package alertmanager

import (
	"slices"
	"testing"
	"time"

	amconfig "github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/dispatch"
	"github.com/prometheus/alertmanager/template"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/oskoperator/osko/internal/config"
)

func build(t *testing.T, in Input) *amconfig.Config {
	t.Helper()
	out, err := Build(in)
	require.NoError(t, err)
	cfg, err := amconfig.Load(string(out))
	require.NoError(t, err, "Alertmanager must accept the configuration:\n%s", out)
	return cfg
}

func parse(t *testing.T, prefix, spec string) *Config {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(spec), &decoded))
	cfg, err := ParseConfig(decoded, prefix, func(name, key string) (string, error) {
		switch name {
		case "slack":
			return "https://hooks.slack.com/" + key, nil
		case "mistyped":
			return "https://example.com/%zz-token", nil
		}
		return "secret-" + name + "-" + key, nil
	})
	require.NoError(t, err)
	return cfg
}

func receiver(t *testing.T, cfg *Config, name string) *Receiver {
	t.Helper()
	r, err := cfg.Receiver(name)
	require.NoError(t, err)
	return r
}

const rootSpec = `
receivers:
  - name: ops
    pagerdutyConfigs:
      - routingKey: {name: pd, key: ops}
  - name: tickets
    slackConfigs:
      - apiURL: {name: slack, key: url}
        channel: "#tickets"
  - name: nobody
route:
  receiver: ops
  routes:
    - receiver: ops
      matchers: [{name: category, value: backup, matchType: "="}]
      groupBy: [alertname, namespace]
      repeatInterval: 12h
    - receiver: tickets
      matchers: [{name: severity, value: "P3|P4", regex: true}]
inhibitRules:
  - sourceMatch: [{name: alertname, value: NodeDown}]
    targetMatch: [{name: severity, value: "P.", matchType: "=~"}]
    equal: [node]
`

const teamSpec = `
receivers:
  - name: pager
    pagerdutyConfigs:
      - routingKey: {name: pd, key: team}
        severity: critical
        details: [{key: runbook, value: wiki}]
  - name: hook
    webhookConfigs:
      - url: https://example.com/hook
  - name: mail
    emailConfigs:
      - to: team@example.com
route:
  receiver: mail
`

func input(t *testing.T) Input {
	team := parse(t, "a/team", teamSpec)
	pager, hook := receiver(t, team, "pager"), receiver(t, team, "hook")
	return Input{
		Root: parse(t, "ops/routing", rootSpec),
		Routes: []SLORoute{
			{Namespace: "a", SLO: "api", Receiver: hook, Severities: []string{"P2"}},
			{Namespace: "a", SLO: "api", Receiver: pager, Severities: []string{"P1"}},
			{Namespace: "a", SLO: "api", Receiver: pager, Severities: []string{"P2"}},
			{Namespace: "a", SLO: "web", Receiver: hook, Severities: []string{"P1"}},
			{Namespace: "a", SLO: "web", Receiver: hook},
		},
		Severities:  []config.AlertToolSeverityMap{config.AlertSeveritiesByTool("opsgenie"), config.AlertSeveritiesByTool("pagerduty")},
		GroupLabels: []string{"region"},
	}
}

func TestAlertsReachTheirReceivers(t *testing.T) {
	root := dispatch.NewRoute(build(t, input(t)).Route, nil)

	tests := []struct {
		name   string
		labels model.LabelSet
		want   []string
	}{
		{"one receiver", model.LabelSet{"slo_namespace": "a", "slo_name": "api", "severity": "P1"}, []string{"a/team/pager"}},
		{"two receivers", model.LabelSet{"slo_namespace": "a", "slo_name": "api", "severity": "P2"}, []string{"a/team/hook", "a/team/pager"}},
		{"severity no policy covers", model.LabelSet{"slo_namespace": "a", "slo_name": "api", "severity": "P3"}, []string{"ops/routing/tickets"}},
		{"covered severity skips the root's own routes", model.LabelSet{"slo_namespace": "a", "slo_name": "web", "severity": "P4"}, []string{"a/team/hook"}},
		{"same SLO name in another namespace", model.LabelSet{"slo_namespace": "b", "slo_name": "api", "severity": "P1"}, []string{"ops/routing/ops"}},
		{"not from an SLO", model.LabelSet{"alertname": "NodeDown", "severity": "critical"}, []string{"ops/routing/ops"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, r := range root.Match(tt.labels) {
				got = append(got, r.RouteOpts.Receiver)
			}
			assert.Equal(t, tt.want, got)
		})
	}

	backup := root.Match(model.LabelSet{"alertname": "BackupStale", "category": "backup"})
	require.Len(t, backup, 1)
	assert.Equal(t, 12*time.Hour, backup[0].RouteOpts.RepeatInterval)
	assert.Equal(t, map[model.LabelName]struct{}{"alertname": {}, "namespace": {}}, backup[0].RouteOpts.GroupBy)
}

func TestReceiversAreConverted(t *testing.T) {
	cfg := build(t, input(t))
	byName := map[string]amconfig.Receiver{}
	for _, r := range cfg.Receivers {
		byName[r.Name] = r
	}
	assert.Len(t, byName, 5, "the root's receivers and the two the SLOs use")
	assert.Equal(t, "secret-pd-team", string(byName["a/team/pager"].PagerdutyConfigs[0].RoutingKey))
	assert.Equal(t, "critical", byName["a/team/pager"].PagerdutyConfigs[0].Severity, "what the user set is kept")
	assert.Equal(t, "wiki", byName["a/team/pager"].PagerdutyConfigs[0].Details["runbook"])
	assert.Equal(t, "#tickets", byName["ops/routing/tickets"].SlackConfigs[0].Channel)
	assert.Equal(t, "https://example.com/hook", byName["a/team/hook"].WebhookConfigs[0].URL.String())
}

func TestUnsupportedPartsAreRejected(t *testing.T) {
	team := parse(t, "a/team", teamSpec)
	_, err := team.Receiver("mail")
	assert.ErrorContains(t, err, "emailConfigs")
	assert.ErrorAs(t, err, new(InvalidError))
	_, err = team.Receiver("missing")
	assert.ErrorAs(t, err, new(InvalidError))
	_, err = Build(Input{Root: team})
	assert.ErrorContains(t, err, "emailConfigs", "the root needs all of its receivers")

	for name, spec := range map[string]string{
		"muteTimeIntervals": "{route: {receiver: x}, receivers: [{name: x}], muteTimeIntervals: [{name: night}]}",
		"httpConfig":        "{route: {receiver: x}, receivers: [{name: x, webhookConfigs: [{url: 'http://x', httpConfig: {}}]}]}",
		"undefined":         "{route: {receiver: other}, receivers: [{name: x}]}",
		"has no route":      "{receivers: [{name: x}]}",
	} {
		_, err := Build(Input{Root: parse(t, "a/b", spec)})
		assert.ErrorContains(t, err, name)
		assert.ErrorAs(t, err, new(InvalidError), name)
	}
}

func TestErrorsDoNotRevealSecrets(t *testing.T) {
	cfg := parse(t, "a/b", "{receivers: [{name: x, webhookConfigs: [{urlSecret: {name: mistyped, key: url}}]}]}")
	_, err := cfg.Receiver("x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "<secret>")
	assert.NotContains(t, err.Error(), "token")
}

func TestOnlyAlertsOfTheSameSLOInhibitEachOther(t *testing.T) {
	inhibited := func(source, target model.LabelSet) bool {
		return slices.ContainsFunc(build(t, input(t)).InhibitRules, func(rule amconfig.InhibitRule) bool {
			for _, m := range rule.SourceMatchers {
				if !m.Matches(string(source[model.LabelName(m.Name)])) {
					return false
				}
			}
			for _, m := range rule.TargetMatchers {
				if !m.Matches(string(target[model.LabelName(m.Name)])) {
					return false
				}
			}
			for _, label := range rule.Equal {
				if source[label] != target[label] {
					return false
				}
			}
			return true
		})
	}
	alert := func(slo, region, severity string) model.LabelSet {
		return model.LabelSet{"slo_namespace": "a", "slo_name": model.LabelValue(slo), "region": model.LabelValue(region), "severity": model.LabelValue(severity)}
	}

	assert.True(t, inhibited(alert("api", "", "P1"), alert("api", "", "P4")))
	assert.True(t, inhibited(alert("api", "", "SEV_2"), alert("api", "", "SEV_3")))
	assert.False(t, inhibited(alert("api", "", "P4"), alert("api", "", "P1")))
	assert.False(t, inhibited(alert("api", "", "P1"), alert("web", "", "P4")))
	assert.False(t, inhibited(alert("api", "eu", "P1"), alert("api", "us", "P4")), "series split by groupBy are independent")
	assert.False(t, inhibited(model.LabelSet{"severity": "P1"}, model.LabelSet{"severity": "P4"}), "alerts that are not from an SLO")
}

func TestPagerDutySeverityIsAlwaysAccepted(t *testing.T) {
	tmpl, err := template.New()
	require.NoError(t, err)
	var expr string
	for _, r := range build(t, input(t)).Receivers {
		if r.Name == "ops/routing/ops" {
			expr = r.PagerdutyConfigs[0].Severity
		}
	}
	for label, want := range map[string]string{"P1": "critical", "SEV_2": "error", "P3": "warning", "SEV_4": "info", "warning": "warning", "unknown": "error", "": "error"} {
		got, err := tmpl.ExecuteTextString(expr, template.Data{CommonLabels: template.KV{"severity": label}})
		require.NoError(t, err)
		assert.Equal(t, want, got, label)
	}
}

func TestBuildIsDeterministic(t *testing.T) {
	first, err := Build(input(t))
	require.NoError(t, err)
	reordered := input(t)
	slices.Reverse(reordered.Routes)
	slices.Reverse(reordered.Severities)
	second, err := Build(reordered)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))
}
