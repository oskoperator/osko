package helpers

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/go-logr/logr"
	mimirclient "github.com/grafana/mimir/pkg/mimirtool/client"
	"github.com/grafana/mimir/pkg/mimirtool/rules/rwrulefmt"
	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	mimirRuleNamespace = "osko"

	// BackendRequestTimeout bounds every request to a metrics backend, so one that
	// hangs cannot occupy a reconcile worker forever.
	BackendRequestTimeout = 30 * time.Second
)

type MimirClientConfig struct {
	Address  string
	TenantId string
}

func (m *MimirClientConfig) NewMimirClient() (*mimirclient.MimirClient, error) {
	mimirClient, err := mimirclient.New(
		mimirclient.Config{
			Address: m.Address,
			ID:      m.TenantId,
		},
	)
	if err != nil {
		return nil, err
	}
	mimirClient.Client.Timeout = BackendRequestTimeout
	return mimirClient, nil
}

func NewMimirRule(slo *openslov1.SLO, rule *monitoringv1.PrometheusRule, connectionDetails *oskov1alpha1.ConnectionDetails) (mimirRule *oskov1alpha1.MimirRule, err error) {
	ownerRef := []metav1.OwnerReference{
		*metav1.NewControllerRef(
			slo,
			openslov1.GroupVersion.WithKind("SLO"),
		),
	}

	objectMeta := metav1.ObjectMeta{
		Name:            rule.Name,
		Namespace:       rule.Namespace,
		Labels:          rule.Labels,
		Annotations:     rule.Annotations,
		OwnerReferences: ownerRef,
	}

	ruleGroups, err := NewMimirRuleGroups(rule, connectionDetails)
	if err != nil {
		return nil, err
	}

	mimirRule = &oskov1alpha1.MimirRule{
		ObjectMeta: objectMeta,
		Spec: oskov1alpha1.MimirRuleSpec{
			ConnectionDetails: *connectionDetails,
			Groups:            ruleGroups},
	}
	return mimirRule, nil
}

// MimirRuleGroupName qualifies a rule group with its Kubernetes namespace, so
// SLOs with the same name in different namespaces can share a Mimir tenant.
// Kubernetes names cannot contain "_", which keeps the result unambiguous.
func MimirRuleGroupName(namespace, group string) string {
	return fmt.Sprintf("%s_%s", namespace, group)
}

func NewMimirRuleGroups(rule *monitoringv1.PrometheusRule, connectionDetails *oskov1alpha1.ConnectionDetails) ([]oskov1alpha1.RuleGroup, error) {
	var ruleGroups []oskov1alpha1.RuleGroup
	for _, group := range rule.Spec.Groups {
		var mimirRules []oskov1alpha1.Rule
		rg := oskov1alpha1.RuleGroup{
			Name:          MimirRuleGroupName(rule.Namespace, group.Name),
			SourceTenants: connectionDetails.SourceTenants,
		}
		if group.Interval != nil {
			rg.Interval = *group.Interval
		}
		mimirRuleNode := oskov1alpha1.Rule{}

		for _, r := range group.Rules {
			if r.Record == "" && r.Alert != "" {
				mimirRuleNode = oskov1alpha1.Rule{
					Alert:  r.Alert,
					Expr:   r.Expr.String(),
					For:    r.For,
					Labels: r.Labels,
				}
			} else {
				mimirRuleNode = oskov1alpha1.Rule{
					Record: r.Record,
					Expr:   r.Expr.String(),
					Labels: r.Labels,
				}
			}
			mimirRules = append(mimirRules, mimirRuleNode)
		}
		rg.Rules = mimirRules
		ruleGroups = append(ruleGroups, rg)
	}
	return ruleGroups, nil
}

func GetMimirRuleGroup(log logr.Logger, mimirClient *mimirclient.MimirClient, rule *monitoringv1.PrometheusRule) *rwrulefmt.RuleGroup {
	mimirRuleGroup, err := mimirClient.GetRuleGroup(context.Background(), mimirRuleNamespace, rule.Name)
	if err != nil {
		log.Error(err, "Failed to get rule group")
		return nil
	}

	return mimirRuleGroup
}

func UpdateMimirRuleGroup(log logr.Logger, mimirClient *mimirclient.MimirClient, existingGroup *rwrulefmt.RuleGroup, desiredGroup *rwrulefmt.RuleGroup) error {
	log.V(1).Info("Updating Mimir rule group")
	if reflect.DeepEqual(existingGroup, desiredGroup) {
		log.V(1).Info("Mimir rule group is already up to date")
		return nil
	}
	err := DeleteMimirRuleGroup(log, mimirClient, existingGroup)
	if err != nil {
		return err
	}
	return nil
}

func DeleteMimirRuleGroup(log logr.Logger, mimirClient *mimirclient.MimirClient, ruleGroup *rwrulefmt.RuleGroup) error {
	if err := mimirClient.DeleteRuleGroup(context.Background(), mimirRuleNamespace, ruleGroup.Name); err != nil {
		log.Error(err, "Failed to delete rule group")
		return err
	}

	return nil
}
