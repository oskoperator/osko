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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/alertmanager"
	"github.com/oskoperator/osko/internal/helpers"
)

const (
	datasourceRefAnnotation = "osko.dev/datasourceRef"
	magicAlertingAnnotation = "osko.dev/magicAlerting"
)

type generatedConfig struct {
	content []byte
	// problems are SLOs left out because of a mistake in the user's objects.
	problems []string
	// pending says that an SLO still waits for its AlertmanagerConfig.
	pending bool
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
	content, err := secretValue(ctx, r.Client, amc.Namespace, ref.Name, "alertmanager.yaml")
	return generatedConfig{content: []byte(content)}, err
}

func secretValue(ctx context.Context, c client.Client, namespace, name, key string) (string, error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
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

// generate builds the configuration from the AlertmanagerConfig at the root and
// from every SLO of the tenant, whatever namespace it is in.
func (r *AlertManagerConfigReconciler) generate(ctx context.Context, namespace, root string, location oskov1alpha1.AlertmanagerLocation) (generatedConfig, error) {
	generated := generatedConfig{}
	object := prometheusAlertmanagerConfig()
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: root}, object); err != nil {
		if meta.IsNoMatchError(err) {
			return generated, errNoAlertmanagerConfigCRD
		}
		return generated, missing(err, "AlertmanagerConfig", root)
	}
	rootConfig, err := parseConfig(ctx, r.Client, object)
	if err != nil {
		return generated, err
	}
	input := alertmanager.Input{Root: rootConfig}

	datasources := &openslov1.DatasourceList{}
	if err := r.List(ctx, datasources); err != nil {
		return generated, err
	}
	inTenant := map[client.ObjectKey]bool{}
	for i := range datasources.Items {
		if locationOf(&datasources.Items[i].Spec.ConnectionDetails) == location {
			inTenant[client.ObjectKeyFromObject(&datasources.Items[i])] = true
		}
	}

	slos := &openslov1.SLOList{}
	if err := r.List(ctx, slos); err != nil {
		return generated, err
	}
	slices.SortFunc(slos.Items, func(a, b openslov1.SLO) int {
		return slices.Compare([]string{a.Namespace, a.Name}, []string{b.Namespace, b.Name})
	})
	for i := range slos.Items {
		slo := &slos.Items[i]
		if slo.Annotations[magicAlertingAnnotation] != "true" || !slo.DeletionTimestamp.IsZero() ||
			!inTenant[client.ObjectKey{Namespace: slo.Namespace, Name: slo.Annotations[datasourceRefAnnotation]}] {
			continue
		}
		input.Severities = append(input.Severities, helpers.AlertSeverities(slo))
		input.GroupLabels = append(input.GroupLabels, helpers.GroupByLabels(slo)...)
		if len(slo.Spec.AlertPolicies) == 0 {
			continue
		}
		if meta.FindStatusCondition(slo.Status.Conditions, policiesAppliedCondition) == nil {
			generated.pending = true
			return generated, nil
		}
		config, err := r.sloConfig(ctx, slo)
		var invalid alertmanager.InvalidError
		if stderrors.As(err, &invalid) {
			generated.problems = append(generated.problems, fmt.Sprintf("SLO %s/%s: %s", slo.Namespace, slo.Name, invalid))
			continue
		}
		if err != nil {
			return generated, err
		}
		if config != nil {
			input.SLOs = append(input.SLOs, config)
		}
	}

	generated.content, err = alertmanager.Build(input)
	return generated, err
}

// sloConfig returns the configuration generated for an SLO, or nil if it has none.
func (r *AlertManagerConfigReconciler) sloConfig(ctx context.Context, slo *openslov1.SLO) (*alertmanager.Config, error) {
	object := prometheusAlertmanagerConfig()
	if err := r.Get(ctx, client.ObjectKeyFromObject(slo), object); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(object, slo) {
		return nil, nil
	}
	config, err := parseConfig(ctx, r.Client, object)
	if err != nil {
		return nil, err
	}
	return config, config.Check()
}

func prometheusAlertmanagerConfig() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig"})
	return u
}

// errNoAlertmanagerConfigCRD counts as a mistake of the user: retrying cannot fix it.
const errNoAlertmanagerConfigCRD = alertmanager.InvalidError("the AlertmanagerConfig CRD of Prometheus Operator is not installed")

// parseConfig reads an AlertmanagerConfig with the Secrets of its own namespace.
func parseConfig(ctx context.Context, c client.Client, object *unstructured.Unstructured) (*alertmanager.Config, error) {
	spec, _, err := unstructured.NestedMap(object.Object, "spec")
	if err != nil {
		return nil, err
	}
	return alertmanager.ParseConfig(spec, object.GetNamespace()+"/"+object.GetName(), func(name, key string) (string, error) {
		return secretValue(ctx, c, object.GetNamespace(), name, key)
	})
}
