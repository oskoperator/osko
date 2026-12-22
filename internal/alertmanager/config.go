// Package alertmanager generates the Alertmanager configuration of a tenant.
package alertmanager

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/oskoperator/osko/internal/config"
)

const defaultReceiver = "osko-default"

// Receiver is a place alerts can be sent to.
type Receiver struct {
	Name                string
	PagerDutyRoutingKey string
}

// Route sends an SLO's alerts to a receiver.
type Route struct {
	Namespace string
	SLO       string
	Receiver  string
	// Severities limits the route to these severity labels. Empty means all.
	Severities []string
}

// Input is everything a tenant's configuration is generated from.
type Input struct {
	// Default receives the alerts no route takes. At least one is required.
	Default   []Receiver
	Receivers []Receiver
	Routes    []Route
	// Severities are the severity labels in use, one map per alerting tool.
	Severities []config.AlertToolSeverityMap
	// GroupLabels are the labels that split an SLO into separate series.
	GroupLabels []string
}

type amConfig struct {
	Route        amRoute       `yaml:"route"`
	Receivers    []amReceiver  `yaml:"receivers"`
	InhibitRules []inhibitRule `yaml:"inhibit_rules,omitempty"`
}

type amRoute struct {
	Receiver       string    `yaml:"receiver"`
	Matchers       []string  `yaml:"matchers,omitempty"`
	GroupBy        []string  `yaml:"group_by,omitempty"`
	GroupWait      string    `yaml:"group_wait,omitempty"`
	GroupInterval  string    `yaml:"group_interval,omitempty"`
	RepeatInterval string    `yaml:"repeat_interval,omitempty"`
	Continue       bool      `yaml:"continue,omitempty"`
	Routes         []amRoute `yaml:"routes,omitempty"`
}

type amReceiver struct {
	Name      string            `yaml:"name"`
	PagerDuty []pagerDutyConfig `yaml:"pagerduty_configs,omitempty"`
}

type pagerDutyConfig struct {
	RoutingKey   string            `yaml:"routing_key"`
	SendResolved bool              `yaml:"send_resolved"`
	Client       string            `yaml:"client"`
	Description  string            `yaml:"description"`
	Severity     string            `yaml:"severity"`
	Details      map[string]string `yaml:"details"`
}

type inhibitRule struct {
	Source []string `yaml:"source_matchers"`
	Target []string `yaml:"target_matchers"`
	Equal  []string `yaml:"equal"`
}

// tiers lists the alert tiers from the most to the least severe.
var tiers = []config.SREAlertSeverity{config.PageCritical, config.PageHigh, config.TicketHigh, config.TicketMedium}

// Build renders the configuration. The same input always gives the same bytes.
func Build(in Input) ([]byte, error) {
	if len(in.Default) == 0 {
		return nil, fmt.Errorf("a default receiver is required")
	}

	severity := pagerDutySeverity(in.Severities)
	catchAll := amReceiver{Name: defaultReceiver}
	for _, receiver := range in.Default {
		catchAll.PagerDuty = append(catchAll.PagerDuty, newPagerDutyConfig(receiver, severity))
	}

	cfg := amConfig{
		Route: amRoute{
			Receiver:       defaultReceiver,
			GroupBy:        []string{"alertname", "slo_namespace", "slo_name", "severity"},
			GroupWait:      "30s",
			GroupInterval:  "5m",
			RepeatInterval: "4h",
		},
		Receivers:    []amReceiver{catchAll},
		InhibitRules: inhibitRules(in.Severities, in.GroupLabels),
	}

	receivers := slices.Clone(in.Receivers)
	slices.SortFunc(receivers, func(a, b Receiver) int { return strings.Compare(a.Name, b.Name) })
	for _, receiver := range slices.Compact(receivers) {
		cfg.Receivers = append(cfg.Receivers, amReceiver{
			Name:      receiver.Name,
			PagerDuty: []pagerDutyConfig{newPagerDutyConfig(receiver, severity)},
		})
	}

	for _, route := range mergeRoutes(in.Routes) {
		matchers := []string{matcher("slo_namespace", "=", route.Namespace), matcher("slo_name", "=", route.SLO)}
		if len(route.Severities) > 0 {
			matchers = append(matchers, matcher("severity", "=~", anyOf(route.Severities)))
		}
		// An SLO can have several routes, and each of them has to be tried.
		cfg.Route.Routes = append(cfg.Route.Routes, amRoute{Receiver: route.Receiver, Matchers: matchers, Continue: true})
	}

	return yaml.Marshal(cfg)
}

// mergeRoutes combines the routes that lead from one SLO to one receiver, which
// would otherwise notify it twice.
func mergeRoutes(routes []Route) []Route {
	type key struct{ namespace, slo, receiver string }
	merged := map[key]Route{}
	for _, route := range routes {
		k := key{route.Namespace, route.SLO, route.Receiver}
		if known, ok := merged[k]; ok {
			if len(known.Severities) == 0 || len(route.Severities) == 0 {
				route.Severities = nil
			} else {
				route.Severities = slices.Concat(known.Severities, route.Severities)
			}
		}
		route.Severities = slices.Compact(slices.Sorted(slices.Values(route.Severities)))
		merged[k] = route
	}

	out := make([]Route, 0, len(merged))
	for _, route := range merged {
		out = append(out, route)
	}
	slices.SortFunc(out, func(a, b Route) int {
		return slices.Compare([]string{a.Namespace, a.SLO, a.Receiver}, []string{b.Namespace, b.SLO, b.Receiver})
	})
	return out
}

// inhibitRules lets each tier silence the quieter ones of the same SLO. The
// matcher on slo_name matters: Alertmanager treats a label missing on both sides
// as equal, so without it unrelated alerts would silence each other.
func inhibitRules(severities []config.AlertToolSeverityMap, groupLabels []string) []inhibitRule {
	equal := append([]string{"slo_namespace", "slo_name"}, slices.Sorted(slices.Values(groupLabels))...)
	equal = slices.Compact(equal)
	fromSLO := matcher("slo_name", "!=", "")

	var rules []inhibitRule
	seen := map[string]bool{}
	for _, severity := range severities {
		for i, tier := range tiers[:len(tiers)-1] {
			source := severity[tier]
			var quieter []string
			for _, other := range tiers[i+1:] {
				if severity[other] != source {
					quieter = append(quieter, severity[other])
				}
			}
			if len(quieter) == 0 || seen[source+"/"+anyOf(quieter)] {
				continue
			}
			seen[source+"/"+anyOf(quieter)] = true
			rules = append(rules, inhibitRule{
				Source: []string{fromSLO, matcher("severity", "=", source)},
				Target: []string{fromSLO, matcher("severity", "=~", anyOf(quieter))},
				Equal:  equal,
			})
		}
	}
	slices.SortStableFunc(rules, func(a, b inhibitRule) int { return slices.Compare(a.Source, b.Source) })
	return rules
}

func newPagerDutyConfig(receiver Receiver, severity string) pagerDutyConfig {
	return pagerDutyConfig{
		RoutingKey:   receiver.PagerDutyRoutingKey,
		SendResolved: true,
		Client:       "osko",
		Description:  `{{ if .CommonLabels.slo_name }}{{ .CommonLabels.slo_name }} is burning its error budget ({{ .CommonLabels.severity }}){{ else }}{{ .CommonLabels.alertname }}{{ with .CommonAnnotations.summary }}: {{ . }}{{ end }}{{ end }}`,
		Severity:     severity,
		Details: map[string]string{
			"labels":      `{{ range .CommonLabels.SortedPairs }}{{ .Name }}={{ .Value }} {{ end }}`,
			"description": `{{ .CommonAnnotations.description }}`,
			"firing":      `{{ .Alerts.Firing | len }}`,
		},
	}
}

// pagerDutySeverity maps the severity label to the four values PagerDuty accepts.
func pagerDutySeverity(severities []config.AlertToolSeverityMap) string {
	accepted := []string{"critical", "error", "warning", "info"}
	var out strings.Builder
	for i, tier := range tiers {
		labels := []string{accepted[i]}
		for _, severity := range severities {
			if !slices.Contains(accepted, severity[tier]) {
				labels = append(labels, severity[tier])
			}
		}
		slices.Sort(labels)
		keyword := "else if"
		if i == 0 {
			keyword = "if"
		}
		fmt.Fprintf(&out, "{{ %s eq .CommonLabels.severity", keyword)
		for _, label := range slices.Compact(labels) {
			fmt.Fprintf(&out, " %q", label)
		}
		fmt.Fprintf(&out, " }}%s", accepted[i])
	}
	out.WriteString("{{ else }}error{{ end }}")
	return out.String()
}

func matcher(label, op, value string) string {
	return fmt.Sprintf("%s%s%q", label, op, value)
}

func anyOf(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = regexp.QuoteMeta(value)
	}
	return strings.Join(quoted, "|")
}
