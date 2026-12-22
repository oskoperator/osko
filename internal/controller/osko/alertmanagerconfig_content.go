package osko

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/alertmanager"
	"github.com/oskoperator/osko/internal/config"
	"github.com/oskoperator/osko/internal/helpers"
)

const (
	datasourceRefAnnotation = "osko.dev/datasourceRef"
	// receiverRefAnnotation connects an AlertNotificationTarget to the receiver
	// that implements it, as <AlertmanagerConfig>/<receiver>. It is an annotation
	// because OpenSLO keeps such details out of its own fields.
	receiverRefAnnotation = "osko.dev/receiverRef"
)

type generatedConfig struct {
	content []byte
	// problems are routes left out because of a mistake in the user's objects.
	problems []string
	// ignored are valid OpenSLO settings that OSKO does not act on.
	ignored []string
}

func (r *AlertManagerConfigReconciler) content(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, location oskov1alpha1.AlertmanagerLocation) (generatedConfig, error) {
	if ref := amc.Spec.AlertmanagerConfigRef; ref != nil {
		return r.generate(ctx, amc.Namespace, ref.Name, location)
	}
	ref := amc.Spec.SecretRef
	if ref == nil {
		return generatedConfig{}, alertmanager.InvalidError("neither secretRef nor alertmanagerConfigRef is set")
	}
	// OSKO can read Secrets cluster-wide and sends this one to an address the
	// user controls, so following a reference into another namespace would hand
	// out Secrets the author of the AlertManagerConfig cannot read.
	if ref.Namespace != "" && ref.Namespace != amc.Namespace {
		return generatedConfig{}, alertmanager.InvalidError(fmt.Sprintf(
			"secretRef.namespace %q must be the AlertManagerConfig's own namespace", ref.Namespace))
	}
	content, err := r.secretValue(ctx, amc.Namespace, ref.Name, "alertmanager.yaml")
	return generatedConfig{content: []byte(content)}, err
}

func (r *AlertManagerConfigReconciler) secretValue(ctx context.Context, namespace, name, key string) (string, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		return "", missing(err, "Secret", name)
	}
	value := strings.TrimSpace(string(secret.Data[key]))
	if value == "" {
		return "", alertmanager.InvalidError(fmt.Sprintf("Secret %q has no key %q", name, key))
	}
	return value, nil
}

// missing turns a NotFound error into a mistake of the user.
func missing(err error, kind, name string) error {
	if apierrors.IsNotFound(err) {
		return alertmanager.InvalidError(fmt.Sprintf("%s %q not found", kind, name))
	}
	return err
}

// generation gathers the routing of one tenant.
type generation struct {
	*AlertManagerConfigReconciler
	generatedConfig
	input   alertmanager.Input
	configs map[client.ObjectKey]*alertmanager.Config
}

// problem records a mistake of the user, so that it does not hold up the other
// SLOs, and returns any other error.
func (g *generation) problem(err error, slo *openslov1.SLO) error {
	var invalid alertmanager.InvalidError
	if stderrors.As(err, &invalid) {
		g.problems = append(g.problems, fmt.Sprintf("SLO %s/%s: %s", slo.Namespace, slo.Name, invalid))
		return nil
	}
	return err
}

// generate builds the configuration from the AlertmanagerConfig at the root and
// from every SLO of the tenant, whatever namespace it is in.
func (r *AlertManagerConfigReconciler) generate(ctx context.Context, namespace, root string, location oskov1alpha1.AlertmanagerLocation) (generatedConfig, error) {
	g := &generation{AlertManagerConfigReconciler: r, configs: map[client.ObjectKey]*alertmanager.Config{}}
	var err error
	if g.input.Root, err = g.config(ctx, namespace, root); err != nil {
		return g.generatedConfig, err
	}

	datasources := &openslov1.DatasourceList{}
	if err := r.List(ctx, datasources); err != nil {
		return g.generatedConfig, err
	}
	inTenant := map[client.ObjectKey]bool{}
	for i := range datasources.Items {
		if locationOf(&datasources.Items[i].Spec.ConnectionDetails) == location {
			inTenant[client.ObjectKeyFromObject(&datasources.Items[i])] = true
		}
	}

	slos := &openslov1.SLOList{}
	if err := r.List(ctx, slos); err != nil {
		return g.generatedConfig, err
	}
	slices.SortFunc(slos.Items, func(a, b openslov1.SLO) int {
		return slices.Compare([]string{a.Namespace, a.Name}, []string{b.Namespace, b.Name})
	})
	for i := range slos.Items {
		slo := &slos.Items[i]
		if slo.Annotations["osko.dev/magicAlerting"] != "true" || !slo.DeletionTimestamp.IsZero() ||
			!inTenant[client.ObjectKey{Namespace: slo.Namespace, Name: slo.Annotations[datasourceRefAnnotation]}] {
			continue
		}
		g.input.Severities = append(g.input.Severities, helpers.AlertSeverities(slo))
		g.input.GroupLabels = append(g.input.GroupLabels, helpers.GroupByLabels(slo)...)
		for j := range slo.Spec.AlertPolicies {
			if err := g.problem(g.addPolicy(ctx, slo, &slo.Spec.AlertPolicies[j]), slo); err != nil {
				return g.generatedConfig, err
			}
		}
	}

	g.generatedConfig.content, err = alertmanager.Build(g.input)
	return g.generatedConfig, err
}

func (g *generation) addPolicy(ctx context.Context, slo *openslov1.SLO, entry *openslov1.SLOAlertPolicy) error {
	spec, name := entry.Spec, entry.Metadata.Name
	if ref := entry.AlertPolicyRef; ref != nil {
		policy := &openslov1.AlertPolicy{}
		if err := g.Get(ctx, client.ObjectKey{Namespace: slo.Namespace, Name: *ref}, policy); err != nil {
			return missing(err, "AlertPolicy", *ref)
		}
		spec, name = &policy.Spec, *ref
	}
	if spec == nil {
		return nil
	}
	ignore := func(setting string) {
		g.ignored = append(g.ignored, fmt.Sprintf("SLO %s/%s, policy %q: %s", slo.Namespace, slo.Name, name, setting))
	}
	if spec.AlertWhenNoData {
		ignore("alertWhenNoData")
	}

	severities, err := g.severities(ctx, slo, spec, ignore)
	if err != nil {
		return err
	}
	for i := range spec.NotificationTargets {
		receiver, err := g.target(ctx, slo.Namespace, &spec.NotificationTargets[i])
		if err != nil {
			if err := g.problem(err, slo); err != nil {
				return err
			}
			continue
		}
		g.input.Routes = append(g.input.Routes, alertmanager.SLORoute{
			Namespace: slo.Namespace, SLO: slo.Name, Receiver: receiver, Severities: severities,
		})
	}
	return nil
}

// severities resolves the conditions of a policy to severity labels. "page" and
// "ticket" select two tiers each; anything else is taken as the label itself. A
// policy without conditions applies to every severity.
func (g *generation) severities(ctx context.Context, slo *openslov1.SLO, spec *openslov1.AlertPolicySpec, ignore func(string)) ([]string, error) {
	labels := helpers.AlertSeverities(slo)
	var out []string
	for i := range spec.Conditions {
		condition := spec.Conditions[i].Spec
		if ref := spec.Conditions[i].ConditionRef; ref != nil {
			object := &openslov1.AlertCondition{}
			if err := g.Get(ctx, client.ObjectKey{Namespace: slo.Namespace, Name: *ref}, object); err != nil {
				return nil, missing(err, "AlertCondition", *ref)
			}
			condition = &object.Spec
		}
		if condition == nil {
			return nil, nil
		}
		if condition.Condition != (openslov1.ConditionSpec{}) {
			ignore("the threshold and windows of its condition")
		}
		switch strings.ToLower(condition.Severity) {
		case "":
			return nil, nil
		case "page":
			out = append(out, labels[config.PageCritical], labels[config.PageHigh])
		case "ticket":
			out = append(out, labels[config.TicketHigh], labels[config.TicketMedium])
		default:
			out = append(out, condition.Severity)
		}
	}
	return out, nil
}

// target finds the receiver of a notification target. Everything is looked up in
// the namespace of the SLO, so that nobody can use credentials of another one.
func (g *generation) target(ctx context.Context, namespace string, entry *openslov1.AlertPolicyNotificationTarget) (*alertmanager.Receiver, error) {
	annotations, name := entry.Metadata.Annotations, entry.Metadata.Name
	if ref := entry.TargetRef; ref != nil {
		target := &openslov1.AlertNotificationTarget{}
		if err := g.Get(ctx, client.ObjectKey{Namespace: namespace, Name: *ref}, target); err != nil {
			return nil, missing(err, "AlertNotificationTarget", *ref)
		}
		annotations, name = target.Annotations, *ref
	}
	configName, receiverName, ok := strings.Cut(annotations[receiverRefAnnotation], "/")
	if !ok {
		return nil, alertmanager.InvalidError(fmt.Sprintf(
			"AlertNotificationTarget %q needs a %s annotation, as <AlertmanagerConfig>/<receiver>", name, receiverRefAnnotation))
	}
	cfg, err := g.config(ctx, namespace, configName)
	if err != nil {
		return nil, err
	}
	return cfg.Receiver(receiverName)
}

func prometheusAlertmanagerConfig() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig"})
	return u
}

func (g *generation) config(ctx context.Context, namespace, name string) (*alertmanager.Config, error) {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	if cfg, ok := g.configs[key]; ok {
		return cfg, nil
	}
	object := prometheusAlertmanagerConfig()
	if err := g.Get(ctx, key, object); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, alertmanager.InvalidError("the AlertmanagerConfig CRD of Prometheus Operator is not installed")
		}
		return nil, missing(err, "AlertmanagerConfig", name)
	}
	spec, _, err := unstructured.NestedMap(object.Object, "spec")
	if err != nil {
		return nil, err
	}
	cfg, err := alertmanager.ParseConfig(spec, namespace+"/"+name, func(secret, key string) (string, error) {
		return g.secretValue(ctx, namespace, secret, key)
	})
	if err != nil {
		return nil, err
	}
	g.configs[key] = cfg
	return cfg, nil
}
