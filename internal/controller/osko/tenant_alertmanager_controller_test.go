package osko

import (
	"context"
	"testing"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/config"
)

type tenantHarness struct {
	t *testing.T
	client.Client
	r *TenantAlertmanagerReconciler
}

func newTenantHarness(t *testing.T, objs ...client.Object) *tenantHarness {
	t.Helper()
	config.NewConfig()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, openslov1.AddToScheme(s))
	require.NoError(t, oskov1alpha1.AddToScheme(s))
	require.NoError(t, monitoringv1.AddToScheme(s))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&openslov1.Datasource{}, &oskov1alpha1.AlertManagerConfig{}).Build()
	return &tenantHarness{t: t, Client: c, r: &TenantAlertmanagerReconciler{
		Client: c, Recorder: record.NewFakeRecorder(100), ResyncPeriod: time.Hour,
	}}
}

func (h *tenantHarness) reconcile(namespace string) {
	h.t.Helper()
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "ds"}})
	require.NoError(h.t, err)
}

func (h *tenantHarness) datasource(namespace string) *openslov1.Datasource {
	h.t.Helper()
	ds := &openslov1.Datasource{}
	require.NoError(h.t, h.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "ds"}, ds))
	return ds
}

func (h *tenantHarness) condition(namespace string) metav1.Condition {
	h.t.Helper()
	condition := meta.FindStatusCondition(h.datasource(namespace).Status.Conditions, alertmanagerCondition)
	require.NotNil(h.t, condition)
	return *condition
}

func datasource(namespace, address, tenant string, managed bool) *openslov1.Datasource {
	ds := &openslov1.Datasource{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "ds"},
		Spec: openslov1.DatasourceSpec{Type: "mimir", ConnectionDetails: oskov1alpha1.ConnectionDetails{
			Address: address, TargetTenant: tenant,
		}},
	}
	if managed {
		ds.Spec.Alerting = &openslov1.DatasourceAlerting{Managed: true, DefaultTargetRefs: []string{"pager"}}
	}
	return ds
}

// target returns an AlertNotificationTarget and the Secret with its key.
func target(namespace, name string) []client.Object {
	return []client.Object{
		&openslov1.AlertNotificationTarget{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: openslov1.AlertNotificationTargetSpec{PagerDuty: &openslov1.PagerDutyTarget{
				RoutingKeySecretRef: openslov1.SecretKeyRef{Name: name, Key: "key"},
			}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Data:       map[string][]byte{"key": []byte("key-of-" + namespace + "-" + name + "\n")},
		},
	}
}

func alertingSLO(namespace, name, targetRef string) *openslov1.SLO {
	return &openslov1.SLO{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{
			"osko.dev/datasourceRef": "ds", "osko.dev/magicAlerting": "true",
		}},
		Spec: openslov1.SLOSpec{AlertPolicies: []openslov1.SLOAlertPolicy{{Spec: &openslov1.AlertPolicySpec{
			NotificationTargets: []openslov1.AlertPolicyNotificationTarget{{TargetRef: &targetRef}},
		}}}},
	}
}

func objects(groups ...[]client.Object) []client.Object {
	var out []client.Object
	for _, group := range groups {
		out = append(out, group...)
	}
	return out
}

func TestTenantConfigCoversEveryNamespaceOfTheTenant(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newTenantHarness(t, objects(
		[]client.Object{
			datasource("ops", mimir.URL, "shared", true), datasource("a", mimir.URL+"/", "shared", false), datasource("b", mimir.URL, "other", false),
			alertingSLO("a", "api", "team"), alertingSLO("b", "elsewhere", "team"),
		},
		target("ops", "pager"), target("a", "team"), target("b", "team"))...)
	h.reconcile("ops")

	got := mimir.alertmanager["shared"]
	assert.Contains(t, got, "key-of-ops-pager")
	assert.Contains(t, got, "key-of-a-team")
	assert.Contains(t, got, "api")
	assert.NotContains(t, got, "key-of-b-team", "another tenant's credentials must stay out")
	assert.NotContains(t, mimir.alertmanager, "other", "a tenant without an owner is never written")
	assert.Equal(t, metav1.ConditionTrue, h.condition("ops").Status)
}

func TestTenantConfigIsLeftAloneWithoutAnOwner(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.alertmanager["shared"] = "managed elsewhere"
	h := newTenantHarness(t, objects([]client.Object{datasource("a", mimir.URL, "shared", false), alertingSLO("a", "api", "team")}, target("a", "team"))...)
	h.reconcile("a")
	require.NoError(t, h.Delete(context.Background(), h.datasource("a")))
	h.reconcile("a")
	assert.Equal(t, "managed elsewhere", mimir.alertmanager["shared"])
}

func TestTenantConfigIsNotReplacedWithoutAWorkingDefault(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.alertmanager["shared"] = "managed elsewhere"
	h := newTenantHarness(t, objects([]client.Object{datasource("ops", mimir.URL, "shared", true)}, target("ops", "pager")[:1])...)
	h.reconcile("ops")
	assert.Equal(t, "managed elsewhere", mimir.alertmanager["shared"])
	assert.Equal(t, "NoDefaultTarget", h.condition("ops").Reason)

	require.NoError(t, h.Delete(context.Background(), h.datasource("ops")))
	assert.Equal(t, "managed elsewhere", mimir.alertmanager["shared"], "a Datasource that never wrote must not delete")
}

func TestOneBrokenPolicyDoesNotHoldUpTheOthers(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newTenantHarness(t, objects(
		[]client.Object{datasource("ops", mimir.URL, "shared", true), alertingSLO("ops", "good", "team"), alertingSLO("ops", "broken", "missing")},
		target("ops", "pager"), target("ops", "team"))...)
	h.reconcile("ops")
	assert.Contains(t, mimir.alertmanager["shared"], "key-of-ops-team")
	assert.Equal(t, "Incomplete", h.condition("ops").Reason)
	assert.Contains(t, h.condition("ops").Message, `SLO ops/broken: AlertNotificationTarget "missing" not found`)
}

func TestTenantHasOneOwner(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newTenantHarness(t, objects(
		[]client.Object{datasource("a", mimir.URL, "shared", true), datasource("b", mimir.URL, "shared", true)},
		target("a", "pager"), target("b", "pager"))...)
	h.reconcile("b")
	h.reconcile("a")
	h.reconcile("b")
	assert.Contains(t, mimir.alertmanager["shared"], "key-of-a-pager")
	assert.Equal(t, "AlreadyManaged", h.condition("b").Reason)

	require.NoError(t, h.Delete(context.Background(), h.datasource("a")))
	h.reconcile("a")
	assert.Contains(t, mimir.alertmanager, "shared", "the next owner takes over without a gap")
	h.reconcile("b")
	assert.Contains(t, mimir.alertmanager["shared"], "key-of-b-pager")

	require.NoError(t, h.Delete(context.Background(), h.datasource("b")))
	h.reconcile("b")
	assert.Empty(t, mimir.tenantsWithAlertmanager())
}

func TestTenantConfigFollowsItsOwner(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newTenantHarness(t, objects([]client.Object{datasource("ops", mimir.URL, "old", true)}, target("ops", "pager"))...)
	h.reconcile("ops")

	ds := h.datasource("ops")
	ds.Spec.ConnectionDetails.TargetTenant = "new"
	require.NoError(t, h.Update(context.Background(), ds))
	h.reconcile("ops")
	assert.Equal(t, []string{"new"}, mimir.tenantsWithAlertmanager())

	ds = h.datasource("ops")
	ds.Spec.ConnectionDetails.Address = "http://localhost:" + mimir.URL[len("http://127.0.0.1:"):]
	require.NoError(t, h.Update(context.Background(), ds))
	h.reconcile("ops")
	assert.Equal(t, []string{"new"}, mimir.tenantsWithAlertmanager(), "both addresses lead to the same Mimir")

	ds = h.datasource("ops")
	ds.Spec.Alerting.Managed = false
	require.NoError(t, h.Update(context.Background(), ds))
	h.reconcile("ops")
	assert.Equal(t, []string{"new"}, mimir.tenantsWithAlertmanager(), "turning management off must not silence alerts")
	assert.Empty(t, h.datasource("ops").Finalizers)
}

func TestHandWrittenConfigYieldsToTheOwner(t *testing.T) {
	mimir := newFakeMimir(t)
	objs := tenantObjects("a", mimir.URL, "shared")
	h := newTenantHarness(t, objects(objs, []client.Object{datasource("ops", mimir.URL, "shared", true)}, target("ops", "pager"))...)
	amcReconciler := &AlertManagerConfigReconciler{Client: h.Client, Recorder: record.NewFakeRecorder(100)}
	reconcileAMC := func() {
		_, err := amcReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "a", Name: "alerting"}})
		require.NoError(t, err)
	}
	h.reconcile("ops")
	reconcileAMC()
	require.NoError(t, h.Delete(context.Background(), tenantAMC("a", "")))
	reconcileAMC()
	assert.Contains(t, mimir.alertmanager["shared"], "key-of-ops-pager")
}
