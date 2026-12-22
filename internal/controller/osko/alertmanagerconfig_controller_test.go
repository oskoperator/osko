package osko

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
)

func amcTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, oskov1alpha1.AddToScheme(s))
	return s
}

func amc(name, namespace, secretName, secretNamespace string) *oskov1alpha1.AlertManagerConfig {
	return &oskov1alpha1.AlertManagerConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: oskov1alpha1.AlertManagerConfigSpec{
			SecretRef: oskov1alpha1.SecretRef{Name: secretName, Namespace: secretNamespace},
		},
	}
}

func secretNamed(name, namespace string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
}

// TestFindObjectsForSecret covers the mapping that makes the Secret watch work.
// The SLO controller names the Secret "<slo>-alerting-config" while the
// AlertManagerConfig it creates is "<slo>-alerting", so a mapping keyed on the
// Secret's own name never matches: the AlertManagerConfig stays NotReady until
// something else happens to trigger a reconcile.
func TestFindObjectsForSecret(t *testing.T) {
	tests := []struct {
		name    string
		objects []*oskov1alpha1.AlertManagerConfig
		secret  *corev1.Secret
		want    []string
	}{
		{
			name: "osko naming: secret name differs from the AlertManagerConfig name",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("my-slo-alerting", "default", "my-slo-alerting-config", "default"),
			},
			secret: secretNamed("my-slo-alerting-config", "default"),
			want:   []string{"my-slo-alerting"},
		},
		{
			name: "secretRef with an empty namespace defaults to the AlertManagerConfig's own",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("my-slo-alerting", "default", "my-slo-alerting-config", ""),
			},
			secret: secretNamed("my-slo-alerting-config", "default"),
			want:   []string{"my-slo-alerting"},
		},
		{
			name: "only the referencing AlertManagerConfig is enqueued",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("a-alerting", "default", "a-alerting-config", "default"),
				amc("b-alerting", "default", "b-alerting-config", "default"),
			},
			secret: secretNamed("b-alerting-config", "default"),
			want:   []string{"b-alerting"},
		},
		{
			name: "several AlertManagerConfigs may share one Secret",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("a-alerting", "default", "shared-config", "default"),
				amc("b-alerting", "default", "shared-config", "default"),
			},
			secret: secretNamed("shared-config", "default"),
			want:   []string{"a-alerting", "b-alerting"},
		},
		{
			name: "a Secret nothing references enqueues nothing",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("a-alerting", "default", "a-alerting-config", "default"),
			},
			secret: secretNamed("unrelated", "default"),
			want:   nil,
		},
		{
			name: "same Secret name in another namespace does not match",
			objects: []*oskov1alpha1.AlertManagerConfig{
				amc("a-alerting", "default", "a-alerting-config", "default"),
			},
			secret: secretNamed("a-alerting-config", "other"),
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(amcTestScheme(t))
			for _, o := range tt.objects {
				builder = builder.WithObjects(o)
			}
			r := &AlertManagerConfigReconciler{Client: builder.Build()}

			got := r.findObjectsForSecret()(context.Background(), tt.secret)

			names := make([]string, 0, len(got))
			for _, req := range got {
				assert.Equal(t, "default", req.Namespace,
					"the request must be keyed by the AlertManagerConfig, not the Secret")
				names = append(names, req.Name)
			}
			assert.ElementsMatch(t, tt.want, names)
		})
	}
}

func tenantAMC(namespace, secretNamespace string) *oskov1alpha1.AlertManagerConfig {
	config := amc("alerting", namespace, "config", secretNamespace)
	config.Annotations = map[string]string{"osko.dev/datasourceRef": "ds"}
	return config
}

func tenantObjects(namespace, address, tenant string) []client.Object {
	secret := secretNamed("config", namespace)
	secret.Data = map[string][]byte{"alertmanager.yaml": []byte("route: {receiver: " + namespace + "}")}
	return []client.Object{
		tenantAMC(namespace, ""),
		secret,
		&openslov1.Datasource{
			ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: namespace},
			Spec: openslov1.DatasourceSpec{Type: "mimir", ConnectionDetails: oskov1alpha1.ConnectionDetails{
				Address: address, TargetTenant: tenant,
			}},
		},
	}
}

func newAMCReconciler(t *testing.T, objs ...client.Object) (*AlertManagerConfigReconciler, func(namespace string) error) {
	c := mimirTestClient(t, objs...)
	r := &AlertManagerConfigReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
	return r, func(namespace string) error {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "alerting"}})
		return err
	}
}

func TestAlertManagerConfigDeletesOnlyItsOwnTenant(t *testing.T) {
	mimir := newFakeMimir(t)
	r, reconcile := newAMCReconciler(t, append(tenantObjects("a", mimir.URL, "tenant-a"), tenantObjects("b", mimir.URL, "tenant-b")...)...)
	require.NoError(t, reconcile("a"))
	require.NoError(t, reconcile("b"))

	require.NoError(t, r.Delete(context.Background(), tenantAMC("a", "")))
	require.NoError(t, reconcile("a"))
	assert.Equal(t, []string{"tenant-b"}, mimir.tenantsWithAlertmanager())
}

func TestAlertManagerConfigHasOneWriterPerTenant(t *testing.T) {
	mimir := newFakeMimir(t)
	r, reconcile := newAMCReconciler(t, append(tenantObjects("a", mimir.URL, "shared"), tenantObjects("b", mimir.URL+"/", "shared")...)...)
	require.NoError(t, reconcile("a"))
	require.NoError(t, reconcile("b"))
	require.NoError(t, reconcile("a"))
	assert.Contains(t, mimir.alertmanager["shared"], "receiver: a")
	second := &oskov1alpha1.AlertManagerConfig{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: "b", Name: "alerting"}, second))
	assert.Equal(t, "False", second.Status.Ready)

	require.NoError(t, r.Delete(context.Background(), second))
	require.NoError(t, reconcile("b"))
	assert.Contains(t, mimir.alertmanager["shared"], "receiver: a", "an object that is not the writer must not delete anything")

	require.NoError(t, r.Create(context.Background(), tenantAMC("b", "")))
	require.NoError(t, r.Delete(context.Background(), tenantAMC("a", "")))
	require.NoError(t, reconcile("a"))
	survivors := r.findSurvivors(context.Background(), tenantAMC("a", ""))
	require.Len(t, survivors, 1)
	require.NoError(t, reconcile(survivors[0].Namespace))
	assert.Contains(t, mimir.alertmanager["shared"], "receiver: b")
}

func TestAlertManagerConfigThatNeverPushedDeletesNothing(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.alertmanager["tenant-a"] = "managed elsewhere"
	objects := tenantObjects("a", mimir.URL, "tenant-a")
	r, reconcile := newAMCReconciler(t, objects[0], objects[2])
	require.NoError(t, reconcile("a"))

	require.NoError(t, r.Delete(context.Background(), tenantAMC("a", "")))
	require.NoError(t, reconcile("a"))
	assert.Equal(t, []string{"tenant-a"}, mimir.tenantsWithAlertmanager())
}

func TestAlertManagerConfigRejectsCrossNamespaceSecret(t *testing.T) {
	mimir := newFakeMimir(t)
	victim := tenantObjects("victim", mimir.URL, "victim")
	attacker := tenantObjects("a", mimir.URL, "tenant-a")
	r, reconcile := newAMCReconciler(t, tenantAMC("a", "victim"), attacker[2], victim[1])
	require.NoError(t, reconcile("a"))

	assert.Empty(t, mimir.tenantsWithAlertmanager())
	got := &oskov1alpha1.AlertManagerConfig{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "alerting"}, got))
	assert.Equal(t, "False", got.Status.Ready)
}

// Releases up to 0.0.22 put their finalizer on every object before its first
// push, so it does not prove that OSKO wrote the tenant's configuration.
func TestAlertManagerConfigIgnoresTheLegacyFinalizer(t *testing.T) {
	mimir := newFakeMimir(t)
	mimir.alertmanager["tenant-a"] = "managed elsewhere"
	objects := tenantObjects("a", mimir.URL, "tenant-a")
	objects[0].SetFinalizers([]string{"alertmanagerconfig.osko.dev/finalizer"})
	r, reconcile := newAMCReconciler(t, objects[0], objects[2])

	require.NoError(t, r.Delete(context.Background(), tenantAMC("a", "")))
	require.NoError(t, reconcile("a"))

	assert.Equal(t, []string{"tenant-a"}, mimir.tenantsWithAlertmanager())
	err := r.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "alerting"}, &oskov1alpha1.AlertManagerConfig{})
	assert.True(t, apierrors.IsNotFound(err), "the object must not be stuck on the legacy finalizer")
}

func TestAlertManagerConfigReplacesTheLegacyFinalizerOnPush(t *testing.T) {
	mimir := newFakeMimir(t)
	objects := tenantObjects("a", mimir.URL, "tenant-a")
	objects[0].SetFinalizers([]string{"alertmanagerconfig.osko.dev/finalizer"})
	r, reconcile := newAMCReconciler(t, objects...)
	require.NoError(t, reconcile("a"))

	got := &oskov1alpha1.AlertManagerConfig{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: "a", Name: "alerting"}, got))
	assert.Equal(t, []string{alertmanagerConfigFinalizer}, got.Finalizers)

	require.NoError(t, r.Delete(context.Background(), got))
	require.NoError(t, reconcile("a"))
	assert.Empty(t, mimir.tenantsWithAlertmanager())
}
