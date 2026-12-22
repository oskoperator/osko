package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/config"
)

func TestOwnedObjectsFollowTheDatasource(t *testing.T) {
	config.NewConfig()
	ctx := context.Background()
	slo := gatingSLO("mimir", true)
	other := gatingDatasource("mimir")
	other.Name = "other-ds"
	other.Spec.ConnectionDetails.TargetTenant = "other-tenant"

	s := gatingTestScheme(t)
	c := gatingClient(s, slo, gatingDatasource("mimir"), other)
	r := &SLOReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(50)}
	reconcile := func() (*oskov1alpha1.MimirRule, *oskov1alpha1.AlertManagerConfig) {
		t.Helper()
		for range 4 {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(slo)})
			require.NoError(t, err)
		}
		rule, amc := &oskov1alpha1.MimirRule{}, &oskov1alpha1.AlertManagerConfig{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(slo), rule))
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-slo-alerting"}, amc))
		return rule, amc
	}
	rule, _ := reconcile()
	require.Equal(t, "test-tenant", rule.Spec.ConnectionDetails.TargetTenant)

	ds := gatingDatasource("mimir")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ds), ds))
	ds.Spec.ConnectionDetails.TargetTenant = "edited-tenant"
	require.NoError(t, c.Update(ctx, ds))
	rule, _ = reconcile()
	assert.Equal(t, "edited-tenant", rule.Spec.ConnectionDetails.TargetTenant)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(slo), slo))
	slo.Annotations[datasourceRefAnnotation] = "other-ds"
	require.NoError(t, c.Update(ctx, slo))
	rule, amc := reconcile()
	assert.Equal(t, "other-tenant", rule.Spec.ConnectionDetails.TargetTenant)
	assert.Equal(t, "other-ds", amc.Annotations[datasourceRefAnnotation])
}

func TestSLOsAreFoundByTheirReferences(t *testing.T) {
	sli, unrelated := "shared-sli", "unrelated"
	referencing, inline, elsewhere := gatingSLO("mimir", false), gatingSLO("mimir", false), gatingSLO("mimir", false)
	referencing.Name, referencing.Spec.Indicator, referencing.Spec.IndicatorRef = "referencing", nil, &sli
	inline.Name, inline.Annotations = "inline", map[string]string{datasourceRefAnnotation: unrelated}
	elsewhere.Name, elsewhere.Namespace, elsewhere.Spec.IndicatorRef = "elsewhere", "other", &sli

	builder := fake.NewClientBuilder().WithScheme(gatingTestScheme(t)).WithObjects(referencing, inline, elsewhere)
	for field, value := range sloIndices {
		builder = builder.WithIndex(&openslov1.SLO{}, field, value)
	}
	c := builder.Build()
	want := []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(referencing)}}

	changed := &openslov1.SLI{}
	changed.Name, changed.Namespace = sli, "default"
	assert.Equal(t, want, SLOsForSLI(c)(context.Background(), changed))
	assert.Equal(t, want, slosReferencing(c, datasourceRef)(context.Background(), gatingDatasource("mimir")))
}
