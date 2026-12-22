package osko

import (
	"context"
	"testing"
	"time"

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
	"sigs.k8s.io/yaml"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/config"
)

type routingHarness struct {
	t *testing.T
	client.Client
	r *AlertManagerConfigReconciler
}

func newRoutingHarness(t *testing.T, groups ...[]client.Object) *routingHarness {
	t.Helper()
	config.NewConfig()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, openslov1.AddToScheme(s))
	require.NoError(t, oskov1alpha1.AddToScheme(s))
	b := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&oskov1alpha1.AlertManagerConfig{})
	for _, group := range groups {
		b = b.WithObjects(group...)
	}
	c := b.Build()
	return &routingHarness{t: t, Client: c, r: &AlertManagerConfigReconciler{
		Client: c, Recorder: record.NewFakeRecorder(100), ResyncPeriod: time.Hour,
	}}
}

func (h *routingHarness) reconcile(namespace string) {
	h.t.Helper()
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "alerting"}})
	require.NoError(h.t, err)
}

func (h *routingHarness) condition(namespace, conditionType string) metav1.Condition {
	h.t.Helper()
	amc := &oskov1alpha1.AlertManagerConfig{}
	require.NoError(h.t, h.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "alerting"}, amc))
	condition := meta.FindStatusCondition(amc.Status.Conditions, conditionType)
	require.NotNil(h.t, condition, conditionType)
	return *condition
}

func (h *routingHarness) setTenant(namespace, address, tenant string) {
	h.t.Helper()
	ds := &openslov1.Datasource{}
	require.NoError(h.t, h.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "ds"}, ds))
	ds.Spec.ConnectionDetails = oskov1alpha1.ConnectionDetails{Address: address, TargetTenant: tenant}
	require.NoError(h.t, h.Update(context.Background(), ds))
}

func tenantDatasource(namespace, address, tenant string) *openslov1.Datasource {
	return &openslov1.Datasource{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "ds"},
		Spec: openslov1.DatasourceSpec{Type: "mimir", ConnectionDetails: oskov1alpha1.ConnectionDetails{
			Address: address, TargetTenant: tenant,
		}},
	}
}

// receivers returns an AlertmanagerConfig with one PagerDuty receiver, its Secret
// and an AlertNotificationTarget that points at it.
func receivers(t *testing.T, namespace string) []client.Object {
	t.Helper()
	cfg := prometheusAlertmanagerConfig()
	spec := map[string]any{}
	require.NoError(t, yaml.Unmarshal([]byte(`
route: {receiver: pager}
receivers: [{name: pager, pagerdutyConfigs: [{routingKey: {name: pagerduty, key: key}}]}]
`), &spec))
	cfg.Object["spec"] = spec
	cfg.SetNamespace(namespace)
	cfg.SetName("routing")
	return []client.Object{
		cfg,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "pagerduty"},
			Data:       map[string][]byte{"key": []byte("key-of-" + namespace + "\n")},
		},
		&openslov1.AlertNotificationTarget{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "team", Annotations: map[string]string{
				receiverRefAnnotation: "routing/pager",
			}},
			Spec: openslov1.AlertNotificationTargetSpec{Target: "pagerduty"},
		},
	}
}

// writer returns everything needed to generate a tenant's configuration.
func writer(t *testing.T, namespace, address, tenant string) []client.Object {
	return append(receivers(t, namespace), tenantDatasource(namespace, address, tenant), &oskov1alpha1.AlertManagerConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "alerting", Annotations: map[string]string{datasourceRefAnnotation: "ds"}},
		Spec:       oskov1alpha1.AlertManagerConfigSpec{AlertmanagerConfigRef: &oskov1alpha1.AlertmanagerConfigRef{Name: "routing"}},
	})
}

func alertingSLO(namespace, name, targetRef string, conditions ...openslov1.AlertPolicyCondition) *openslov1.SLO {
	return &openslov1.SLO{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{
			datasourceRefAnnotation: "ds", "osko.dev/magicAlerting": "true",
		}},
		Spec: openslov1.SLOSpec{AlertPolicies: []openslov1.SLOAlertPolicy{{
			Metadata: metav1.ObjectMeta{Name: "policy"},
			Spec: &openslov1.AlertPolicySpec{
				Conditions:          conditions,
				NotificationTargets: []openslov1.AlertPolicyNotificationTarget{{TargetRef: &targetRef}},
			},
		}}},
	}
}

func TestGeneratedConfigCoversEveryNamespaceOfTheTenant(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newRoutingHarness(t, writer(t, "ops", mimir.URL, "shared"), receivers(t, "a"), receivers(t, "b"), []client.Object{
		tenantDatasource("a", mimir.URL+"/", "shared"), alertingSLO("a", "api", "team"),
		tenantDatasource("b", mimir.URL, "other"), alertingSLO("b", "elsewhere", "team"),
	})
	h.reconcile("ops")

	got := mimir.alertmanager["shared"]
	assert.Contains(t, got, "key-of-ops")
	assert.Contains(t, got, "a/routing/pager")
	assert.Contains(t, got, "key-of-a")
	assert.NotContains(t, got, "key-of-b", "another tenant's credentials must stay out")
	assert.NotContains(t, mimir.alertmanager, "other", "a tenant without a writer is never touched")
	assert.Equal(t, metav1.ConditionTrue, h.condition("ops", readyCondition).Status)
}

func TestOneBrokenPolicyDoesNotHoldUpTheOthers(t *testing.T) {
	mimir := newFakeMimir(t)
	unconnected := &openslov1.AlertNotificationTarget{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "unconnected"}}
	h := newRoutingHarness(t, writer(t, "ops", mimir.URL, "shared"), receivers(t, "a"), []client.Object{
		tenantDatasource("a", mimir.URL, "shared"), unconnected,
		alertingSLO("a", "good", "team"), alertingSLO("a", "broken", "missing"), alertingSLO("a", "plain", "unconnected"),
	})
	h.reconcile("ops")

	assert.Contains(t, mimir.alertmanager["shared"], "key-of-a")
	condition := h.condition("ops", readyCondition)
	assert.Equal(t, "Incomplete", condition.Reason)
	assert.Contains(t, condition.Message, `SLO a/broken: AlertNotificationTarget "missing" not found`)
	assert.Contains(t, condition.Message, `SLO a/plain: AlertNotificationTarget "unconnected" needs a osko.dev/receiverRef annotation`)
}

func TestNothingIsWrittenWithoutAWorkingRoot(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.alertmanager["shared"] = "managed elsewhere"
	h := newRoutingHarness(t, writer(t, "ops", mimir.URL, "shared"))
	require.NoError(t, h.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "pagerduty"}}))
	h.reconcile("ops")
	assert.Equal(t, "InvalidConfiguration", h.condition("ops", readyCondition).Reason)

	require.NoError(t, h.Delete(context.Background(), &oskov1alpha1.AlertManagerConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "alerting"}}))
	h.reconcile("ops")
	assert.Equal(t, "managed elsewhere", mimir.alertmanager["shared"])
}

func TestIgnoredOpenSLOSettingsAreReported(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newRoutingHarness(t, writer(t, "ops", mimir.URL, "shared"), []client.Object{
		alertingSLO("ops", "api", "team", openslov1.AlertPolicyCondition{Spec: &openslov1.AlertConditionSpec{
			Severity: "page", Condition: openslov1.ConditionSpec{Kind: "Burnrate", Op: "gt", Threshold: "2"},
		}}),
	})
	h.reconcile("ops")

	assert.Equal(t, metav1.ConditionTrue, h.condition("ops", readyCondition).Status)
	assert.Contains(t, h.condition("ops", policiesAppliedCondition).Message, `SLO ops/api, policy "policy": the threshold and windows`)
	assert.Contains(t, mimir.alertmanager["shared"], `severity=~"P1|P2"`, "the severity itself is used")
}

func TestConfigFollowsItsDatasource(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newRoutingHarness(t, writer(t, "ops", mimir.URL, "old"))
	h.reconcile("ops")
	h.setTenant("ops", mimir.URL, "new")
	h.reconcile("ops")
	assert.Equal(t, []string{"new"}, mimir.tenantsWithAlertmanager())

	h.setTenant("ops", "http://localhost:"+mimir.URL[len("http://127.0.0.1:"):], "new")
	h.reconcile("ops")
	assert.Equal(t, []string{"new"}, mimir.tenantsWithAlertmanager(), "both addresses lead to the same Mimir")

	require.NoError(t, h.Delete(context.Background(), tenantDatasource("ops", "", "")))
	require.NoError(t, h.Delete(context.Background(), &oskov1alpha1.AlertManagerConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "alerting"}}))
	h.reconcile("ops")
	assert.Empty(t, mimir.tenantsWithAlertmanager(), "cleanup must not need the Datasource")
}

func TestMovingIntoAManagedTenantCleansUpTheOldOne(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newRoutingHarness(t, writer(t, "a", mimir.URL, "one"), writer(t, "b", mimir.URL, "two"))
	h.reconcile("a")
	h.reconcile("b")
	h.setTenant("b", mimir.URL, "one")
	h.reconcile("b")
	assert.Equal(t, []string{"one"}, mimir.tenantsWithAlertmanager())
	assert.Contains(t, mimir.alertmanager["one"], "key-of-a")
	assert.Equal(t, "AlreadyManaged", h.condition("b", readyCondition).Reason)
}
