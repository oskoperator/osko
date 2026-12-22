package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	"github.com/oskoperator/osko/internal/config"
)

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
