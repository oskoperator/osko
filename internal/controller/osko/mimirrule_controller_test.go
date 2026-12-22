package osko

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
)

const (
	rulesPath        = "/prometheus/config/v1/rules/osko"
	alertmanagerPath = "/api/v1/alerts"
)

// fakeMimir keeps rule groups and Alertmanager configurations per tenant and
// answers 404 for a group it does not hold, as Mimir does.
type fakeMimir struct {
	*httptest.Server
	mu           sync.Mutex
	groups       map[string]bool
	intervals    map[string]string
	posts        []string
	alertmanager map[string]string
	reject       func(method, target string) bool
}

func newFakeMimir(t *testing.T) *fakeMimir {
	t.Helper()
	m := &fakeMimir{groups: map[string]bool{}, intervals: map[string]string{}, alertmanager: map[string]string{}}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *fakeMimir) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	tenant := r.Header.Get("X-Scope-OrgID")
	body, _ := io.ReadAll(r.Body)
	target := strings.TrimPrefix(r.URL.Path, rulesPath+"/")
	if r.Method == http.MethodPost && r.URL.Path == rulesPath {
		var group struct{ Name, Interval string }
		if err := yaml.Unmarshal(body, &group); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		target = group.Name
		m.intervals[target] = group.Interval
		m.posts = append(m.posts, target)
	}
	if m.reject != nil && m.reject(r.Method, target) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	key := tenant + "/" + target
	switch {
	case r.URL.Path == alertmanagerPath && r.Method == http.MethodPost:
		m.alertmanager[tenant] = string(body)
	case r.URL.Path == alertmanagerPath && r.Method == http.MethodDelete:
		delete(m.alertmanager, tenant)
	case r.Method == http.MethodPost:
		m.groups[key] = true
	case r.Method == http.MethodDelete && m.groups[key]:
		delete(m.groups, key)
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (m *fakeMimir) held() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	held := []string{}
	for group := range m.groups {
		held = append(held, group)
	}
	return held
}

func (m *fakeMimir) tenantsWithAlertmanager() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	tenants := []string{}
	for tenant := range m.alertmanager {
		tenants = append(tenants, tenant)
	}
	return tenants
}

func mimirTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, openslov1.AddToScheme(s))
	require.NoError(t, oskov1alpha1.AddToScheme(s))
	require.NoError(t, monitoringv1.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&oskov1alpha1.MimirRule{}, &oskov1alpha1.AlertManagerConfig{}).Build()
}

func promRule(namespace, name string, groups ...string) *monitoringv1.PrometheusRule {
	rule := &monitoringv1.PrometheusRule{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	for _, group := range groups {
		rule.Spec.Groups = append(rule.Spec.Groups, monitoringv1.RuleGroup{
			Name:  group,
			Rules: []monitoringv1.Rule{{Record: "osko_test", Expr: intstr.FromString("vector(1)")}},
		})
	}
	return rule
}

func mimirRule(namespace, name, address string, specGroups ...string) *oskov1alpha1.MimirRule {
	rule := &oskov1alpha1.MimirRule{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: oskov1alpha1.MimirRuleSpec{
			ConnectionDetails: oskov1alpha1.ConnectionDetails{Address: address, TargetTenant: "t1"},
		},
	}
	for _, group := range specGroups {
		rule.Spec.Groups = append(rule.Spec.Groups, oskov1alpha1.RuleGroup{Name: group})
	}
	return rule
}

type mimirRuleHarness struct {
	t *testing.T
	client.Client
	r *MimirRuleReconciler
}

func newMimirRuleHarness(t *testing.T, objs ...client.Object) *mimirRuleHarness {
	c := mimirTestClient(t, objs...)
	return &mimirRuleHarness{t: t, Client: c, r: &MimirRuleReconciler{
		Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100), RequeueAfterPeriod: time.Minute,
	}}
}

func (h *mimirRuleHarness) reconcile(namespace string) error {
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "x"}})
	return err
}

func (h *mimirRuleHarness) delete(namespace string) {
	h.t.Helper()
	require.NoError(h.t, h.Delete(context.Background(), mimirRule(namespace, "x", "")))
}

func (h *mimirRuleHarness) assertGone(namespace string) {
	h.t.Helper()
	err := h.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "x"}, &oskov1alpha1.MimirRule{})
	assert.NoError(h.t, client.IgnoreNotFound(err))
	assert.Error(h.t, err, "the MimirRule must not be stuck on its finalizer")
}

func TestMimirRuleDeletionDoesNotNeedThePrometheusRule(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording", "x_alert"), mimirRule("a", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))
	require.ElementsMatch(t, []string{"t1/a_x_recording", "t1/a_x_alert"}, mimir.held())

	require.NoError(t, h.Delete(context.Background(), promRule("a", "x")))
	h.delete("a")
	require.NoError(t, h.reconcile("a"))

	assert.Empty(t, mimir.held())
	h.assertGone("a")
}

func TestMimirRuleDeletionResumesAfterPartialFailure(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording", "x_alert"), mimirRule("a", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))

	mimir.reject = func(method, target string) bool { return method == http.MethodDelete && target == "a_x_alert" }
	h.delete("a")
	require.Error(t, h.reconcile("a"))
	require.Equal(t, []string{"t1/a_x_alert"}, mimir.held())

	mimir.reject = nil
	require.NoError(t, h.reconcile("a"), "a group that is already gone must not block the rest")
	assert.Empty(t, mimir.held())
	h.assertGone("a")
}

func TestMimirRulePartialPushIsCleanedUp(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.reject = func(method, target string) bool { return method == http.MethodPost && target == "a_x_alert" }
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording", "x_alert"), mimirRule("a", "x", mimir.URL))
	require.Error(t, h.reconcile("a"))
	require.Equal(t, []string{"t1/a_x_recording"}, mimir.held())

	h.delete("a")
	require.NoError(t, h.reconcile("a"))
	assert.Empty(t, mimir.held())
	h.assertGone("a")
}

func TestMimirRuleRemovesGroupsNoLongerGenerated(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording", "x_alert"), mimirRule("a", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))

	rule := &monitoringv1.PrometheusRule{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "x"}, rule))
	rule.Spec.Groups = rule.Spec.Groups[:1]
	require.NoError(t, h.Update(context.Background(), rule))
	require.NoError(t, h.reconcile("a"))

	assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
}

func TestMimirRuleSameNameInTwoNamespaces(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t,
		promRule("a", "x", "x_recording"), mimirRule("a", "x", mimir.URL),
		promRule("b", "x", "x_recording"), mimirRule("b", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))
	require.NoError(t, h.reconcile("b"))

	h.delete("a")
	require.NoError(t, h.reconcile("a"))
	assert.Equal(t, []string{"t1/b_x_recording"}, mimir.held())
}

func TestMimirRuleMigratesUnqualifiedGroups(t *testing.T) {
	legacyState := func(mimir *fakeMimir) {
		mimir.groups["t1/x_recording"] = true
		mimir.groups["t1/x_alert"] = true
	}

	t.Run("live object, including an orphaned alert group", func(t *testing.T) {
		mimir := newFakeMimir(t)
		legacyState(mimir)
		h := newMimirRuleHarness(t, promRule("a", "x", "x_recording"), mimirRule("a", "x", mimir.URL, "x_recording"))
		require.NoError(t, h.reconcile("a"))
		assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
	})

	t.Run("object already stuck in deletion", func(t *testing.T) {
		mimir := newFakeMimir(t)
		legacyState(mimir)
		stuck := mimirRule("a", "x", mimir.URL, "x_recording", "x_alert")
		stuck.Finalizers = []string{mimirRuleFinalizer}
		h := newMimirRuleHarness(t, stuck)
		h.delete("a")
		require.NoError(t, h.reconcile("a"))
		assert.Empty(t, mimir.held())
		h.assertGone("a")
	})
}

func TestMimirRulePushesTheGroupInterval(t *testing.T) {
	mimir := newFakeMimir(t)
	rule := promRule("a", "x", "x_recording", "x_recording_long")
	interval := monitoringv1.Duration("4m")
	rule.Spec.Groups[1].Interval = &interval
	h := newMimirRuleHarness(t, rule, mimirRule("a", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))

	assert.Equal(t, map[string]string{"a_x_recording": "", "a_x_recording_long": "4m"}, mimir.intervals)
}

func TestMimirRulePushesOnlyWhatChanged(t *testing.T) {
	ctx := context.Background()
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording", "x_alert"), mimirRule("a", "x", mimir.URL))
	pushes := func() []string {
		t.Helper()
		mimir.posts = nil
		require.NoError(t, h.reconcile("a"))
		return mimir.posts
	}

	assert.Equal(t, []string{"a_x_recording", "a_x_alert"}, pushes(), "everything is pushed once")
	assert.Empty(t, pushes(), "unchanged groups are left alone")

	rule := &monitoringv1.PrometheusRule{}
	require.NoError(t, h.Get(ctx, client.ObjectKey{Namespace: "a", Name: "x"}, rule))
	rule.Spec.Groups[1].Rules[0].Expr = intstr.FromString("vector(2)")
	require.NoError(t, h.Update(ctx, rule))
	assert.Equal(t, []string{"a_x_alert"}, pushes(), "only the changed group is pushed")

	h.r.RequeueAfterPeriod = 0
	assert.Equal(t, []string{"a_x_recording", "a_x_alert"}, pushes(), "everything is rewritten once the period is over")
}

func TestMimirRuleRetriesAFailedPush(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording"), mimirRule("a", "x", mimir.URL))
	mimir.reject = func(method, _ string) bool { return method == http.MethodPost }
	require.Error(t, h.reconcile("a"))

	mimir.reject = nil
	require.NoError(t, h.reconcile("a"))
	assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
}

func TestMimirRuleIsPushedAgainAfterRecreation(t *testing.T) {
	mimir := newFakeMimir(t)
	h := newMimirRuleHarness(t, promRule("a", "x", "x_recording"), mimirRule("a", "x", mimir.URL))
	require.NoError(t, h.reconcile("a"))
	h.delete("a")
	require.NoError(t, h.reconcile("a"))
	require.Empty(t, mimir.held())

	require.NoError(t, h.Create(context.Background(), mimirRule("a", "x", mimir.URL)))
	require.NoError(t, h.reconcile("a"))
	assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
}

func (h *mimirRuleHarness) pointAt(address, tenant string) {
	h.t.Helper()
	rule := &oskov1alpha1.MimirRule{}
	require.NoError(h.t, h.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "x"}, rule))
	rule.Spec.ConnectionDetails = oskov1alpha1.ConnectionDetails{Address: address, TargetTenant: tenant}
	require.NoError(h.t, h.Update(context.Background(), rule))
}

func TestMimirRuleFollowsItsConnection(t *testing.T) {
	setup := func(t *testing.T) (*fakeMimir, *mimirRuleHarness) {
		mimir := newFakeMimir(t)
		h := newMimirRuleHarness(t, promRule("a", "x", "x_recording"), mimirRule("a", "x", mimir.URL))
		require.NoError(t, h.reconcile("a"))
		require.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
		return mimir, h
	}

	t.Run("to another tenant", func(t *testing.T) {
		mimir, h := setup(t)
		h.pointAt(mimir.URL, "t2")
		require.NoError(t, h.reconcile("a"))
		assert.Equal(t, []string{"t2/a_x_recording"}, mimir.held())
	})

	t.Run("to another address of the same Mimir", func(t *testing.T) {
		mimir, h := setup(t)
		h.pointAt(strings.Replace(mimir.URL, "127.0.0.1", "localhost", 1), "t1")
		require.NoError(t, h.reconcile("a"))
		assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
	})

	t.Run("to an address that does not work", func(t *testing.T) {
		mimir, h := setup(t)
		h.pointAt("http://127.0.0.1:1", "t1")
		require.Error(t, h.reconcile("a"))
		assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held(), "the working rules must stay")

		h.pointAt(mimir.URL, "t1")
		require.NoError(t, h.reconcile("a"))
		assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())
	})

	t.Run("away from an address that no longer works", func(t *testing.T) {
		old, h := setup(t)
		old.Close()
		mimir := newFakeMimir(t)
		h.pointAt(mimir.URL, "t1")
		require.NoError(t, h.reconcile("a"))
		assert.Equal(t, []string{"t1/a_x_recording"}, mimir.held())

		rule := &oskov1alpha1.MimirRule{}
		require.NoError(t, h.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "x"}, rule))
		assert.Equal(t, "True", rule.Status.Ready)
		assert.Len(t, rule.Status.PushedGroups, 2, "the unreachable group stays recorded for cleanup")
	})
}
