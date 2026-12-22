package alertmanager

import (
	"slices"
	"testing"

	amconfig "github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/dispatch"
	"github.com/prometheus/alertmanager/template"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func input() Input {
	return Input{
		Default: []Receiver{{Name: "ops/fallback", PagerDutyRoutingKey: "fallback"}},
		Receivers: []Receiver{
			{Name: "a/team", PagerDutyRoutingKey: "team"},
			{Name: "a/pager", PagerDutyRoutingKey: "pager"},
			{Name: "a/team", PagerDutyRoutingKey: "team"},
		},
		Routes: []Route{
			{Namespace: "a", SLO: "api", Receiver: "a/team", Severities: []string{"P3", "P4"}},
			{Namespace: "a", SLO: "api", Receiver: "a/pager", Severities: []string{"P1"}},
			{Namespace: "a", SLO: "api", Receiver: "a/pager", Severities: []string{"P2"}},
			{Namespace: "a", SLO: "web", Receiver: "a/team"},
		},
		Severities:  []config.AlertToolSeverityMap{config.AlertSeveritiesByTool("opsgenie"), config.AlertSeveritiesByTool("pagerduty")},
		GroupLabels: []string{"region"},
	}
}

func TestAlertsReachTheirReceivers(t *testing.T) {
	route := dispatch.NewRoute(build(t, input()).Route, nil)

	tests := []struct {
		name   string
		labels model.LabelSet
		want   []string
	}{
		{"page", model.LabelSet{"slo_namespace": "a", "slo_name": "api", "severity": "P2"}, []string{"a/pager"}},
		{"ticket", model.LabelSet{"slo_namespace": "a", "slo_name": "api", "severity": "P4"}, []string{"a/team"}},
		{"every severity", model.LabelSet{"slo_namespace": "a", "slo_name": "web", "severity": "P1"}, []string{"a/team"}},
		{"same SLO name in another namespace", model.LabelSet{"slo_namespace": "b", "slo_name": "api", "severity": "P1"}, []string{"osko-default"}},
		{"not from an SLO", model.LabelSet{"alertname": "BackupStale", "severity": "critical"}, []string{"osko-default"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, r := range route.Match(tt.labels) {
				got = append(got, r.RouteOpts.Receiver)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOnlyAlertsOfTheSameSLOInhibitEachOther(t *testing.T) {
	inhibited := func(source, target model.LabelSet) bool {
		return slices.ContainsFunc(build(t, input()).InhibitRules, func(rule amconfig.InhibitRule) bool {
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
	expr := build(t, input()).Receivers[0].PagerdutyConfigs[0].Severity
	for label, want := range map[string]string{"P1": "critical", "SEV_2": "error", "P3": "warning", "SEV_4": "info", "warning": "warning", "unknown": "error", "": "error"} {
		got, err := tmpl.ExecuteTextString(expr, template.Data{CommonLabels: template.KV{"severity": label}})
		require.NoError(t, err)
		assert.Equal(t, want, got, label)
	}
}

func TestBuildIsDeterministicAndNeedsADefault(t *testing.T) {
	first, err := Build(input())
	require.NoError(t, err)
	reordered := input()
	slices.Reverse(reordered.Receivers)
	slices.Reverse(reordered.Routes)
	slices.Reverse(reordered.Severities)
	second, err := Build(reordered)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))

	_, err = Build(Input{})
	assert.Error(t, err)
}
