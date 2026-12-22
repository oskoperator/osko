package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/config"
)

func TestSLODeletionWaitsForMimirCleanup(t *testing.T) {
	const cleanupFinalizer = "test/mimir-cleanup"
	ctx := context.Background()
	owner := []metav1.OwnerReference{{APIVersion: "openslo.com/v1", Kind: "SLO", Name: "test-slo", UID: "uid"}}
	slo := gatingSLO("mimir", true)
	slo.Finalizers = []string{sloFinalizer}
	rule := &oskov1alpha1.MimirRule{ObjectMeta: metav1.ObjectMeta{
		Name: "test-slo", Namespace: "default", OwnerReferences: owner, Finalizers: []string{cleanupFinalizer},
	}}
	unowned := &oskov1alpha1.AlertManagerConfig{ObjectMeta: metav1.ObjectMeta{Name: "test-slo-alerting", Namespace: "default"}}

	s := gatingTestScheme(t)
	c := gatingClient(s, slo, rule, unowned)
	r := &SLOReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(50)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(slo)}

	require.NoError(t, c.Delete(ctx, slo))
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	require.NoError(t, c.Get(ctx, req.NamespacedName, &openslov1.SLO{}), "the SLO must outlive its rules in Mimir")

	require.NoError(t, c.Get(ctx, req.NamespacedName, rule))
	require.NotNil(t, rule.DeletionTimestamp)
	rule.Finalizers = nil
	require.NoError(t, c.Update(ctx, rule))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, req.NamespacedName, &openslov1.SLO{})))
	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(unowned), unowned), "an object the SLO does not own must survive")
}

func TestSLOWithoutObjectivesIsReportedNotReady(t *testing.T) {
	config.NewConfig()
	ctx := context.Background()
	slo := gatingSLO("mimir", false)
	slo.Finalizers = []string{sloFinalizer}
	slo.Spec.Objectives = nil

	s := gatingTestScheme(t)
	c := gatingClient(s, slo, gatingDatasource("mimir"))
	r := &SLOReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(50)}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(slo)})
	require.Error(t, err)
	got := &openslov1.SLO{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(slo), got))
	assert.Equal(t, "False", got.Status.Ready)
}

func TestPerSLOAlertManagerConfigIsRetired(t *testing.T) {
	config.NewConfig()
	ctx := context.Background()
	slo := gatingSLO("mimir", true)
	slo.Finalizers = []string{sloFinalizer}
	generated := &oskov1alpha1.AlertManagerConfig{ObjectMeta: metav1.ObjectMeta{
		Name: "test-slo-alerting", Namespace: "default", Finalizers: []string{"alertmanagerconfig.osko.dev/pushed"},
		Labels: map[string]string{"app.kubernetes.io/managed-by": "osko-controller", "osko.dev/slo": "test-slo"},
	}}

	s := gatingTestScheme(t)
	c := gatingClient(s, slo, generated, gatingDatasource("mimir"))
	r := &SLOReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(50)}
	for range 4 {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(slo)})
		require.NoError(t, err)
	}
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(generated), generated)),
		"it must be gone at once, without waiting for a controller that would clean up Mimir")
}

func TestIsOwnedBySLORecognisesUnownedGeneratedObjects(t *testing.T) {
	slo := gatingSLO("mimir", true)
	generated := &oskov1alpha1.AlertManagerConfig{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		"app.kubernetes.io/managed-by": "osko-controller", "osko.dev/slo": "test-slo",
	}}}
	assert.True(t, isOwnedBySLO(generated, slo))

	generated.OwnerReferences = []metav1.OwnerReference{{Kind: "SLO", Name: "another-slo"}}
	assert.False(t, isOwnedBySLO(generated, slo))
}
