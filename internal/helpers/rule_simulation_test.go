package helpers

import (
	"context"
	"testing"
	"time"

	"github.com/go-kit/log"
	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/rules"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	totalMetric = "http_requests_total"
	goodMetric  = "http_requests_success_total"
	badMetric   = "http_requests_error_total"
)

// traffic returns how many events each source counter gains in one minute. A
// counter that is not mentioned gets no sample, so its series does not exist.
type traffic func(minute int) map[string]float64

type simulation struct {
	t      *testing.T
	store  *teststorage.TestStorage
	engine *promql.Engine
	end    time.Time
}

// simulate runs the generated rule groups through Prometheus's rule engine, one
// step per minute, honouring each group's own interval.
func simulate(t *testing.T, groups []monitoringv1.RuleGroup, minutes int, events traffic) *simulation {
	t.Helper()
	ctx := context.Background()
	s := &simulation{
		t:      t,
		store:  teststorage.New(t),
		engine: promql.NewEngine(promql.EngineOpts{MaxSamples: 1_000_000, Timeout: time.Minute}),
	}
	t.Cleanup(func() { _ = s.store.Close() })

	opts := &rules.ManagerOptions{
		Context:    ctx,
		Appendable: s.store,
		Queryable:  s.store,
		QueryFunc:  rules.EngineQueryFunc(s.engine, s.store),
		NotifyFunc: func(context.Context, string, ...*rules.Alert) {},
		Logger:     log.NewNopLogger(),
	}
	type scheduled struct {
		group *rules.Group
		every int
	}
	var schedule []scheduled
	for _, g := range groups {
		every := time.Minute
		if g.Interval != nil {
			every = parseDuration(t, *g.Interval)
		}
		schedule = append(schedule, scheduled{
			group: rules.NewGroup(rules.GroupOptions{Name: g.Name, Interval: every, Rules: compile(t, g.Rules), Opts: opts}),
			every: int(every / time.Minute),
		})
	}

	counters := map[string]float64{}
	for minute := 0; minute <= minutes; minute++ {
		s.end = time.Unix(int64(minute)*60, 0)
		app := s.store.Appender(ctx)
		for metric, gained := range events(minute) {
			counters[metric] += gained
			_, err := app.Append(0, labels.FromStrings(labels.MetricName, metric), s.end.UnixMilli(), counters[metric])
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
		for _, g := range schedule {
			if minute%g.every == 0 {
				g.group.Eval(ctx, s.end)
			}
		}
	}

	for _, g := range schedule {
		for _, r := range g.group.Rules() {
			require.NoError(t, r.LastError(), r.Name())
		}
	}
	return s
}

func compile(t *testing.T, generated []monitoringv1.Rule) []rules.Rule {
	t.Helper()
	compiled := make([]rules.Rule, 0, len(generated))
	for _, r := range generated {
		expr, err := parser.ParseExpr(r.Expr.String())
		require.NoError(t, err)
		if r.Record != "" {
			compiled = append(compiled, rules.NewRecordingRule(r.Record, expr, labels.FromMap(r.Labels)))
			continue
		}
		compiled = append(compiled, rules.NewAlertingRule(r.Alert, expr, parseDuration(t, *r.For), 0,
			labels.FromMap(r.Labels), labels.EmptyLabels(), labels.EmptyLabels(), "", true, log.NewNopLogger()))
	}
	return compiled
}

func parseDuration(t *testing.T, d monitoringv1.Duration) time.Duration {
	t.Helper()
	parsed, err := model.ParseDuration(string(d))
	require.NoError(t, err)
	return time.Duration(parsed)
}

func (s *simulation) query(expr string) promql.Vector {
	s.t.Helper()
	q, err := s.engine.NewInstantQuery(context.Background(), s.store, nil, expr, s.end)
	require.NoError(s.t, err)
	defer q.Close()
	result, err := q.Exec(context.Background()).Vector()
	require.NoError(s.t, err)
	return result
}

func (s *simulation) value(expr string) float64 {
	s.t.Helper()
	result := s.query(expr)
	require.Len(s.t, result, 1, expr)
	return result[0].F
}

func (s *simulation) firing() []string {
	s.t.Helper()
	var alerts []string
	for _, sample := range s.query(`ALERTS{alertstate="firing"}`) {
		alerts = append(alerts, sample.Metric.Get("alertname"))
	}
	return alerts
}

func TestSimulation_LongWindowsAreWeightedByTraffic(t *testing.T) {
	quietThenBusy := func(minute int) map[string]float64 {
		if minute <= 60 {
			return map[string]float64{totalMetric: 600, goodMetric: 300}
		}
		return map[string]float64{totalMetric: 60_000, goodMetric: 60_000}
	}

	for _, strategy := range []string{"derived", "raw"} {
		t.Run(strategy, func(t *testing.T) {
			slo := createTestSLOWithAlerting("0.999")
			slo.Annotations["osko.dev/longWindowStrategy"] = strategy
			s := simulate(t, setupRules(t, slo, createTestSLI(), "5m"), 24*60, quietThenBusy)

			truth := s.value("(1 - sum(rate(" + goodMetric + "[24h])) / sum(rate(" + totalMetric + "[24h]))) / 0.001")
			require.InDelta(t, 0.217, truth, 0.001)
			for _, window := range []string{"24h", "3d", "28d"} {
				assert.InEpsilon(t, truth, s.value(`osko_error_budget_burn_rate{window="`+window+`"}`), 0.1, window)
			}
			assert.Empty(t, s.firing())
		})
	}
}

func TestSimulation_IdlePeriodDoesNotSilenceTicketAlerts(t *testing.T) {
	s := simulate(t, setupRules(t, createTestSLOWithAlerting("0.999"), createTestSLI(), "5m"), 20*60,
		func(minute int) map[string]float64 {
			switch {
			case minute <= 60:
				return map[string]float64{totalMetric: 600, goodMetric: 600}
			case minute <= 90:
				return map[string]float64{totalMetric: 0, goodMetric: 0}
			default:
				return map[string]float64{totalMetric: 600, goodMetric: 0}
			}
		})

	truth := s.value("(1 - sum(rate(" + goodMetric + "[24h])) / sum(rate(" + totalMetric + "[24h]))) / 0.001")
	assert.InEpsilon(t, truth, s.value(`osko_error_budget_burn_rate{window="24h"}`), 0.02)
	assert.ElementsMatch(t, []string{
		"test-slo_alert_page_critical", "test-slo_alert_page_high",
		"test-slo_alert_ticket_high", "test-slo_alert_ticket_medium",
	}, s.firing())
}

func TestSimulation_NoTrafficRecordsNoMeasurement(t *testing.T) {
	s := simulate(t, setupRules(t, createTestSLOWithAlerting("0.999"), createTestSLI(), "5m"), 30,
		func(int) map[string]float64 { return map[string]float64{totalMetric: 0, goodMetric: 0} })

	assert.Empty(t, s.query("osko_sli_measurement"))
	assert.Empty(t, s.firing())
}

func TestSimulation_MissingSeriesCountAsZeroEvents(t *testing.T) {
	onlyTotal := func(int) map[string]float64 { return map[string]float64{totalMetric: 600} }

	tests := []struct {
		name       string
		sli        *openslov1.SLI
		want       float64
		wantFiring bool
	}{
		{name: "no good series is a total outage", sli: createTestSLI(), want: 0, wantFiring: true},
		{name: "no bad series is a healthy service", sli: createTestSLIWithBad(), want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := simulate(t, setupRules(t, createTestSLOWithAlerting("0.999"), tt.sli, "5m"), 60, onlyTotal)
			for _, window := range []string{"5m", "1h", "28d"} {
				assert.Equal(t, tt.want, s.value(`osko_sli_measurement{window="`+window+`"}`), window)
			}
			assert.Equal(t, tt.wantFiring, len(s.firing()) > 0)
		})
	}
}

func TestSimulation_BadMetricMatchesGoodMetric(t *testing.T) {
	events := func(int) map[string]float64 {
		return map[string]float64{totalMetric: 1000, goodMetric: 980, badMetric: 20}
	}
	for _, sli := range []*openslov1.SLI{createTestSLI(), createTestSLIWithBad()} {
		s := simulate(t, setupRules(t, createTestSLOWithAlerting("0.999"), sli, "5m"), 120, events)
		for _, window := range []string{"5m", "2h", "3d"} {
			assert.InDelta(t, 20, s.value(`osko_error_budget_burn_rate{window="`+window+`"}`), 0.001, window)
		}
	}
}
