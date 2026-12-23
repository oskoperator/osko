package alertmanager

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/oskoperator/osko/internal/config"
)

// Target is an AlertNotificationTarget that names its credentials itself.
type Target struct {
	Name string
	// Kind is the target of the OpenSLO object, such as pagerduty.
	Kind       string
	SecretName string
	SecretKey  string
	// Channel is only used by Slack.
	Channel string
}

// Receiver returns the target as a receiver of an AlertmanagerConfig.
func (t Target) Receiver(severities config.AlertToolSeverityMap) (map[string]any, error) {
	secret := map[string]any{"name": t.SecretName, "key": t.SecretKey}
	var field string
	var settings map[string]any
	switch t.Kind {
	case "pagerduty":
		field = "pagerdutyConfigs"
		settings = map[string]any{
			"routingKey":  secret,
			"severity":    pagerDutySeverity([]config.AlertToolSeverityMap{severities}),
			"description": pagerDutyDescription,
		}
	case "slack":
		field, settings = "slackConfigs", map[string]any{"apiURL": secret}
		if t.Channel != "" {
			settings["channel"] = t.Channel
		}
	case "webhook":
		field, settings = "webhookConfigs", map[string]any{"urlSecret": secret}
	default:
		return nil, invalidf("AlertNotificationTarget %q: OSKO can create receivers for pagerduty, slack and webhook, not for %q", t.Name, t.Kind)
	}
	return map[string]any{"name": t.Name, field: []any{settings}}, nil
}

// SLOReceiver sends alerts of an SLO to a receiver of an AlertmanagerConfig.
type SLOReceiver struct {
	Receiver map[string]any
	// Severities limits it to these severity labels. Empty means all.
	Severities []string
}

// SLO is what the AlertmanagerConfig of one SLO is generated from.
type SLO struct {
	Namespace   string
	Name        string
	Receivers   []SLOReceiver
	Severities  config.AlertToolSeverityMap
	GroupLabels []string
}

// Spec returns the spec of the AlertmanagerConfig. Its route takes exactly the
// severities the policies cover, so that all others stay with whatever routes the
// rest of the alerts.
func (s SLO) Spec() (map[string]any, error) {
	receivers := map[string]map[string]any{}
	// The severities per receiver. A nil set means all of them.
	covered := map[string]map[string]bool{}
	for _, r := range s.Receivers {
		name := r.Receiver["name"].(string)
		known, seen := covered[name]
		receivers[name] = r.Receiver
		if len(r.Severities) == 0 || (seen && known == nil) {
			covered[name] = nil
			continue
		}
		if known == nil {
			known = map[string]bool{}
			covered[name] = known
		}
		for _, severity := range r.Severities {
			known[severity] = true
		}
	}

	scope := []labelMatcher{
		{Name: "slo_namespace", Value: s.Namespace, MatchType: "="},
		{Name: "slo_name", Value: s.Name, MatchType: "="},
	}
	names := slices.Sorted(maps.Keys(receivers))
	// Every alert the route takes also matches one of its children, so its own
	// receiver is never used. Prometheus Operator requires one nevertheless.
	outer := &route{Receiver: names[0], MatcherList: slices.Clone(scope), GroupBy: sloGroupBy}
	union, all := map[string]bool{}, false
	list := make([]map[string]any, 0, len(names))
	for _, name := range names {
		inner := &route{Receiver: name, Continue: true}
		if severities := covered[name]; severities == nil {
			all = true
		} else {
			inner.MatcherList = severityMatcher(severities)
			maps.Copy(union, severities)
		}
		outer.Routes = append(outer.Routes, inner)
		list = append(list, receivers[name])
	}
	if !all {
		outer.MatcherList = append(outer.MatcherList, severityMatcher(union)...)
	}

	raw, err := json.Marshal(map[string]any{
		"route":        outer,
		"receivers":    list,
		"inhibitRules": inhibitRules([]config.AlertToolSeverityMap{s.Severities}, s.GroupLabels, scope...),
	})
	if err != nil {
		return nil, err
	}
	var spec map[string]any
	err = json.Unmarshal(raw, &spec)
	return spec, err
}

func severityMatcher(severities map[string]bool) []labelMatcher {
	return []labelMatcher{{Name: "severity", Value: anyOf(slices.Sorted(maps.Keys(severities))), MatchType: "=~"}}
}
