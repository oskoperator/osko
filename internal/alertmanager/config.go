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

// SLORoute sends an SLO's alerts to a receiver.
type SLORoute struct {
	Namespace string
	SLO       string
	Receiver  *Receiver
	// Severities limits the route to these severity labels. Empty means all.
	Severities []string
}

// Input is everything a tenant's configuration is generated from.
type Input struct {
	// Root supplies the root route, which receives whatever no SLO route takes.
	Root   *Config
	Routes []SLORoute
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
	Receiver       string         `json:"receiver" yaml:"receiver,omitempty"`
	MatcherList    []labelMatcher `json:"matchers" yaml:"-"`
	Matchers       []string       `json:"-" yaml:"matchers,omitempty"`
	GroupBy        []string       `json:"groupBy" yaml:"group_by,omitempty"`
	GroupWait      string         `json:"groupWait" yaml:"group_wait,omitempty"`
	GroupInterval  string         `json:"groupInterval" yaml:"group_interval,omitempty"`
	RepeatInterval string         `json:"repeatInterval" yaml:"repeat_interval,omitempty"`
	Continue       bool           `json:"continue" yaml:"continue,omitempty"`
	Routes         []*route       `json:"routes" yaml:"routes,omitempty"`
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
	Regex     bool   `json:"regex"`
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

	for _, r := range in.Routes {
		receivers[r.Receiver.Name] = r.Receiver
	}
	severity := pagerDutySeverity(in.Severities)
	for _, name := range slices.Sorted(maps.Keys(receivers)) {
		cfg.Receivers = append(cfg.Receivers, withPagerDutyDefaults(*receivers[name], severity))
	}

	cfg.Route.Routes = append(sloRoutes(in.Routes), cfg.Route.Routes...)
	cfg.InhibitRules = append(cfg.InhibitRules, inhibitRules(in.Severities, in.GroupLabels)...)

	if err := check(cfg); err != nil {
		return nil, invalidf("%s: %v", in.Root.Prefix, err)
	}
	return yaml.Marshal(cfg)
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
	for i := range cfg.InhibitRules {
		rule := &cfg.InhibitRules[i]
		rule.Source, rule.Target = convertMatchers(rule.SourceList), convertMatchers(rule.TargetList)
	}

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

func (c *Config) convertRoute(r *route) {
	if r.Receiver != "" {
		r.Receiver = c.receiverName(r.Receiver)
	}
	r.Matchers = convertMatchers(r.MatcherList)
	for _, child := range r.Routes {
		c.convertRoute(child)
	}
}

// sloRoutes returns one route per SLO that takes exactly the severities its
// policies cover. Without that outer route, an alert would also continue into the
// user's own routes and notify twice.
func sloRoutes(routes []SLORoute) []*route {
	type slo struct{ namespace, name string }
	// The severities per receiver. A nil set means all of them.
	receivers := map[slo]map[string]map[string]bool{}
	for _, r := range routes {
		key := slo{r.Namespace, r.SLO}
		if receivers[key] == nil {
			receivers[key] = map[string]map[string]bool{}
		}
		known, seen := receivers[key][r.Receiver.Name]
		if len(r.Severities) == 0 || (seen && known == nil) {
			receivers[key][r.Receiver.Name] = nil
			continue
		}
		if known == nil {
			known = map[string]bool{}
			receivers[key][r.Receiver.Name] = known
		}
		for _, severity := range r.Severities {
			known[severity] = true
		}
	}

	var out []*route
	for key, byReceiver := range receivers {
		outer := &route{
			Matchers: []string{matcher("slo_namespace", "=", key.namespace), matcher("slo_name", "=", key.name)},
			GroupBy:  sloGroupBy,
		}
		covered, all := map[string]bool{}, false
		for _, name := range slices.Sorted(maps.Keys(byReceiver)) {
			inner := &route{Receiver: name, Continue: true}
			if severities := byReceiver[name]; severities == nil {
				all = true
			} else {
				inner.Matchers = severityMatcher(severities)
				maps.Copy(covered, severities)
			}
			outer.Routes = append(outer.Routes, inner)
		}
		if !all {
			outer.Matchers = append(outer.Matchers, severityMatcher(covered)...)
		}
		out = append(out, outer)
	}
	slices.SortFunc(out, func(a, b *route) int { return slices.Compare(a.Matchers, b.Matchers) })
	return out
}

func severityMatcher(severities map[string]bool) []string {
	return []string{matcher("severity", "=~", anyOf(slices.Sorted(maps.Keys(severities))))}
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
