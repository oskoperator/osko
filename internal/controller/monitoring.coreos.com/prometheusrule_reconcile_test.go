package monitoringcoreoscom

import (
	"context"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
)

func TestReconcileUnownedPrometheusRule(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, monitoringv1.AddToScheme(s))
	require.NoError(t, openslov1.AddToScheme(s))
	rule := &monitoringv1.PrometheusRule{ObjectMeta: metav1.ObjectMeta{
		Name: "rule", Namespace: "default",
		Labels:     map[string]string{"osko.dev/manage": "true"},
		Finalizers: []string{legacyFinalizer, "example.com/other"},
	}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(rule).Build()
	r := &PrometheusRuleReconciler{Client: c, Scheme: s}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rule)})
	require.NoError(t, err)
	got := &monitoringv1.PrometheusRule{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(rule), got))
	assert.Equal(t, []string{"example.com/other"}, got.Finalizers)
}

func TestReconcilePrometheusRuleOfADeletedSLO(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, monitoringv1.AddToScheme(s))
	require.NoError(t, openslov1.AddToScheme(s))
	rule := &monitoringv1.PrometheusRule{ObjectMeta: metav1.ObjectMeta{
		Name: "rule", Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "openslo.com/v1", Kind: "SLO", Name: "gone", UID: "uid"}},
	}}
	r := &PrometheusRuleReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(rule).Build(), Scheme: s}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rule)})
	require.NoError(t, err)
}
