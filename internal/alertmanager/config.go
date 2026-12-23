// Package alertmanager generates the Alertmanager configuration of a tenant.
package alertmanager

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/oskoperator/osko/internal/config"
)

// Input is everything a tenant's configuration is generated from.
type Input struct {
	// Root supplies the root route, which receives whatever no SLO route takes.
	Root *Config
	// SLOs are the configurations SLOSpec generated for the tenant's SLOs.
	SLOs []*Config
	// Severities are the severity labels in use, one map per alerting tool.
	Severities []config.AlertToolSeverityMap
	// GroupLabels are the labels that split an SLO into separate series.
	GroupLabels []string
}

type amConfig struct {
	Route        *route        `yaml:"route"`
	Receivers    []Receiver    `yaml:"receivers"`
	InhibitRules []inhibitRule `yaml:"inhibit_rules,omitempty"`
}

type route struct {
	Receiver       string         `json:"receiver,omitempty" yaml:"receiver,omitempty"`
	MatcherList    []labelMatcher `json:"matchers,omitempty" yaml:"-"`
	Matchers       []string       `json:"-" yaml:"matchers,omitempty"`
	GroupBy        []string       `json:"groupBy,omitempty" yaml:"group_by,omitempty"`
	GroupWait      string         `json:"groupWait,omitempty" yaml:"group_wait,omitempty"`
	GroupInterval  string         `json:"groupInterval,omitempty" yaml:"group_interval,omitempty"`
	RepeatInterval string         `json:"repeatInterval,omitempty" yaml:"repeat_interval,omitempty"`
	Continue       bool           `json:"continue,omitempty" yaml:"continue,omitempty"`
	Routes         []*route       `json:"routes,omitempty" yaml:"routes,omitempty"`
}

type inhibitRule struct {
	SourceList []labelMatcher `json:"sourceMatch" yaml:"-"`
	Source     []string       `json:"-" yaml:"source_matchers"`
	TargetList []labelMatcher `json:"targetMatch" yaml:"-"`
	Target     []string       `json:"-" yaml:"target_matchers"`
	Equal      []string       `json:"equal" yaml:"equal,omitempty"`
}

type labelMatcher struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	MatchType string `json:"matchType"`
	Regex     bool   `json:"regex,omitempty"`
}

func convertMatchers(list []labelMatcher) []string {
	var out []string
	for _, m := range list {
		op := m.MatchType
		if op == "" {
			op = "="
			if m.Regex {
				op = "=~"
			}
		}
		out = append(out, matcher(m.Name, op, m.Value))
	}
	return out
}

// tiers lists the alert tiers from the most to the least severe.
var tiers = []config.SREAlertSeverity{config.PageCritical, config.PageHigh, config.TicketHigh, config.TicketMedium}

// sloGroupBy gives every tier of every SLO its own notification.
var sloGroupBy = []string{"alertname", "slo_namespace", "slo_name", "severity"}

// Build renders the configuration. The same input always gives the same bytes.
func Build(in Input) ([]byte, error) {
	cfg, receivers, err := in.Root.convert()
	if err != nil {
		return nil, err
	}
	if len(cfg.Route.GroupBy) == 0 {
		cfg.Route.GroupBy = sloGroupBy
	}

	var sloRoutes []*route
	for _, slo := range slices.SortedFunc(slices.Values(in.SLOs), func(a, b *Config) int { return strings.Compare(a.Prefix, b.Prefix) }) {
		part, partReceivers, err := slo.convert()
		if err != nil {
			return nil, err
		}
		maps.Copy(receivers, partReceivers)
		sloRoutes = append(sloRoutes, part.Route)
	}
	severity := pagerDutySeverity(in.Severities)
	for _, name := range slices.Sorted(maps.Keys(receivers)) {
		cfg.Receivers = append(cfg.Receivers, withPagerDutyDefaults(*receivers[name], severity))
	}

	cfg.Route.Routes = append(sloRoutes, cfg.Route.Routes...)
	cfg.InhibitRules = append(cfg.InhibitRules, converted(inhibitRules(in.Severities, in.GroupLabels, labelMatcher{Name: "slo_name", MatchType: "!="}))...)

	if err := check(cfg); err != nil {
		return nil, invalidf("%s: %v", in.Root.Prefix, err)
	}
	return yaml.Marshal(cfg)
}

// Check reports whether Build can use the configuration of an SLO.
func (c *Config) Check() error {
	cfg, receivers, err := c.convert()
	if err != nil {
		return err
	}
	cfg.Route = &route{Receiver: cfg.Route.Receiver, Routes: []*route{cfg.Route}}
	for _, receiver := range receivers {
		cfg.Receivers = append(cfg.Receivers, *receiver)
	}
	if err := check(cfg); err != nil {
		return invalidf("%s: %v", c.Prefix, err)
	}
	return nil
}

// convert turns a whole AlertmanagerConfig into Alertmanager's format.
func (c *Config) convert() (amConfig, map[string]*Receiver, error) {
	cfg := amConfig{Route: &route{}}
	if len(c.unsupported) > 0 {
		slices.Sort(c.unsupported)
		return cfg, nil, invalidf("%s: OSKO does not support %s", c.Prefix, strings.Join(c.unsupported, ", "))
	}
	if len(c.route) == 0 {
		return cfg, nil, invalidf("%s has no route", c.Prefix)
	}
	if err := decodeStrict(c.route, cfg.Route); err != nil {
		return cfg, nil, invalidf("%s: route: %v", c.Prefix, err)
	}
	c.convertRoute(cfg.Route)

	if len(c.inhibitRules) > 0 {
		if err := decodeStrict(c.inhibitRules, &cfg.InhibitRules); err != nil {
			return cfg, nil, invalidf("%s: inhibitRules: %v", c.Prefix, err)
		}
	}
	cfg.InhibitRules = converted(cfg.InhibitRules)

	receivers := map[string]*Receiver{}
	for name := range c.receivers {
		receiver, err := c.Receiver(name)
		if err != nil {
			return cfg, nil, err
		}
		receivers[receiver.Name] = receiver
	}
	return cfg, receivers, nil
}

func converted(rules []inhibitRule) []inhibitRule {
	for i := range rules {
		rules[i].Source, rules[i].Target = convertMatchers(rules[i].SourceList), convertMatchers(rules[i].TargetList)
	}
	return rules
}

func (c *Config) convertRoute(r *route) {
	if r.Receiver != "" {
		r.Receiver = c.receiverName(r.Receiver)
	}
	r.Matchers = convertMatchers(r.MatcherList)
	for _, child := range r.Routes {
		c.convertRoute(child)
	}
}

// inhibitRules lets each tier silence the quieter ones of the same SLO. The
// scope has to match on slo_name: Alertmanager treats a label missing on both sides
// as equal, so without it unrelated alerts would silence each other.
func inhibitRules(severities []config.AlertToolSeverityMap, groupLabels []string, scope ...labelMatcher) []inhibitRule {
	equal := append([]string{"slo_namespace", "slo_name"}, slices.Sorted(slices.Values(groupLabels))...)
	equal = slices.Compact(equal)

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
				SourceList: append(slices.Clone(scope), labelMatcher{Name: "severity", Value: source, MatchType: "="}),
				TargetList: append(slices.Clone(scope), labelMatcher{Name: "severity", Value: anyOf(quieter), MatchType: "=~"}),
				Equal:      equal,
			})
		}
	}
	slices.SortStableFunc(rules, func(a, b inhibitRule) int {
		return strings.Compare(a.SourceList[len(scope)].Value, b.SourceList[len(scope)].Value)
	})
	return rules
}

// withPagerDutyDefaults fills in what the user left open. PagerDuty accepts only
// four severities, and none of them is a severity label OSKO uses by default.
func withPagerDutyDefaults(receiver Receiver, severity string) Receiver {
	receiver.PagerDuty = slices.Clone(receiver.PagerDuty)
	for i := range receiver.PagerDuty {
		pd := &receiver.PagerDuty[i]
		if pd.Severity == "" {
			pd.Severity = severity
		}
		if pd.Description == "" {
			pd.Description = pagerDutyDescription
		}
	}
	return receiver
}

const pagerDutyDescription = `{{ if .CommonLabels.slo_name }}{{ .CommonLabels.slo_name }} is burning its error budget ({{ .CommonLabels.severity }}){{ else }}{{ .CommonLabels.alertname }}{{ with .CommonLabels.namespace }} in {{ . }}{{ end }}{{ with .CommonAnnotations.summary }}: {{ . }}{{ end }}{{ end }}`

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
