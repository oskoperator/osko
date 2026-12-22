package osko

import (
	"context"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/alertmanager"
	"github.com/oskoperator/osko/internal/backend"
	"github.com/oskoperator/osko/internal/errors"
	"github.com/oskoperator/osko/internal/helpers"
)

const (
	// alertmanagerConfigFinalizer marks an object that has pushed to its tenant.
	alertmanagerConfigFinalizer = "alertmanagerconfig.osko.dev/pushed"
	// legacyAlertmanagerConfigFinalizer was set by releases up to 0.0.22 on every
	// object, pushed or not, so it says nothing about the tenant.
	legacyAlertmanagerConfigFinalizer = "alertmanagerconfig.osko.dev/finalizer"

	// RetiredAnnotation marks an object that is about to be deleted without
	// touching the configuration it once pushed.
	RetiredAnnotation = "osko.dev/retired"

	readyCondition           = "Ready"
	policiesAppliedCondition = "AlertPoliciesApplied"
)

// AlertManagerConfigReconciler writes the Alertmanager configuration of a tenant.
// Mimir holds one configuration per tenant, so each tenant has one writer.
type AlertManagerConfigReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// ResyncPeriod is how often an unchanged configuration is written again.
	ResyncPeriod time.Duration

	// pushes holds the last push per object. It needs no lock, because this
	// controller reconciles one object at a time.
	pushes map[client.ObjectKey]alertmanagerPush
}

type alertmanagerPush struct {
	location    oskov1alpha1.AlertmanagerLocation
	fingerprint string
	at          time.Time
}

// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=alertmanagerconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch

func (r *AlertManagerConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	amc := &oskov1alpha1.AlertManagerConfig{}
	if err := r.Get(ctx, req.NamespacedName, amc); err != nil {
		delete(r.pushes, req.NamespacedName)
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if controllerutil.RemoveFinalizer(amc, legacyAlertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}
	if amc.Annotations[RetiredAnnotation] == "true" {
		return ctrl.Result{}, nil
	}
	if !amc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, amc)
	}

	details, dsType, err := r.datasource(ctx, amc)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.report(ctx, amc, metav1.ConditionFalse, "DatasourceNotFound",
			fmt.Sprintf("Datasource %q from the %s annotation not found", amc.Annotations[datasourceRefAnnotation], datasourceRefAnnotation))
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if backendType, err := backend.Parse(dsType); err != nil || !backendType.SupportsMagicAlerting() {
		return ctrl.Result{}, r.report(ctx, amc, metav1.ConditionFalse, "Unsupported",
			fmt.Sprintf("%q datasources have no Alertmanager configuration API", dsType))
	}
	location := locationOf(details)

	writers, err := r.writers(ctx, amc, location)
	if err != nil {
		return ctrl.Result{}, err
	}
	for i := range writers {
		if !controllerutil.ContainsFinalizer(amc, alertmanagerConfigFinalizer) || olderThan(&writers[i], amc) {
			return ctrl.Result{}, r.standDown(ctx, amc, location, &writers[i])
		}
	}

	generated, err := r.content(ctx, amc, location)
	var invalid alertmanager.InvalidError
	if stderrors.As(err, &invalid) {
		return ctrl.Result{}, r.report(ctx, amc, metav1.ConditionFalse, "InvalidConfiguration", "nothing was written: "+invalid.Error())
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	next, err := r.push(ctx, amc, location, generated.content)
	if err != nil {
		if reportErr := r.report(ctx, amc, metav1.ConditionFalse, "PushFailed", err.Error()); reportErr != nil {
			ctrllog.FromContext(ctx).Error(reportErr, "Failed to update the AlertManagerConfig status")
		}
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if err := r.reportIgnored(ctx, amc, generated.ignored); err != nil {
		return ctrl.Result{}, err
	}
	if len(generated.problems) > 0 {
		return ctrl.Result{RequeueAfter: next}, r.report(ctx, amc, metav1.ConditionFalse, "Incomplete",
			"the configuration was written without these routes: "+strings.Join(generated.problems, "; "))
	}
	return ctrl.Result{RequeueAfter: next}, r.report(ctx, amc, metav1.ConditionTrue, "Pushed", "the configuration is in the Alertmanager")
}

// push writes the configuration if it changed or is due, and moves it when the
// object points at another tenant.
func (r *AlertManagerConfigReconciler) push(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, location oskov1alpha1.AlertmanagerLocation, content []byte) (time.Duration, error) {
	key := client.ObjectKeyFromObject(amc)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(content))
	last := r.pushes[key]
	if last.location == location && last.fingerprint == fingerprint {
		if remaining := r.ResyncPeriod - time.Since(last.at); remaining > 0 {
			return remaining, nil
		}
	}

	// The finalizer means "this object has written to the tenant": one that never
	// pushed must not delete a configuration it does not own.
	if controllerutil.AddFinalizer(amc, alertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			return 0, err
		}
	}
	mimirClient, err := (&helpers.MimirClientConfig{Address: location.Address, TenantId: location.TargetTenant}).NewMimirClient()
	if err != nil {
		return 0, err
	}
	if err := mimirClient.CreateAlertmanagerConfig(ctx, string(content), nil); err != nil {
		return 0, err
	}

	if previous := amc.Status.PushedTo; previous != nil && *previous != location {
		if err := r.remove(ctx, amc, *previous); err != nil {
			return 0, fmt.Errorf("the configuration was written to the new tenant, but not removed from the old one: %w", err)
		}
		// Both addresses may lead to the same Mimir, in which case the removal took
		// the new configuration with it.
		if err := mimirClient.CreateAlertmanagerConfig(ctx, string(content), nil); err != nil {
			return 0, err
		}
	}
	if err := r.updateStatus(ctx, amc, func(status *oskov1alpha1.AlertManagerConfigStatus) {
		status.PushedTo = &location
	}); err != nil {
		return 0, err
	}

	if r.pushes == nil {
		r.pushes = map[client.ObjectKey]alertmanagerPush{}
	}
	r.pushes[key] = alertmanagerPush{location: location, fingerprint: fingerprint, at: time.Now()}
	if last.fingerprint != fingerprint {
		r.Recorder.Event(amc, "Normal", "AlertmanagerConfigPushed", "Wrote the tenant's Alertmanager configuration")
	}
	return r.ResyncPeriod, nil
}

// release removes the configuration of a deleted object.
func (r *AlertManagerConfigReconciler) release(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig) error {
	delete(r.pushes, client.ObjectKeyFromObject(amc))
	if !controllerutil.ContainsFinalizer(amc, alertmanagerConfigFinalizer) {
		return nil
	}

	location := amc.Status.PushedTo
	if location == nil {
		// Releases up to 0.0.24 did not record where they pushed.
		details, _, err := r.datasource(ctx, amc)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil {
			current := locationOf(details)
			location = &current
		}
	}
	if location == nil {
		r.Recorder.Event(amc, "Warning", "AlertmanagerConfigNotDeleted",
			"Datasource not found, the Alertmanager configuration was left in Mimir")
	} else if err := r.remove(ctx, amc, *location); err != nil {
		r.Recorder.Event(amc, "Warning", "AlertmanagerConfigDeleteFailed", err.Error())
		return errors.Transient(err, 5*time.Second)
	}

	controllerutil.RemoveFinalizer(amc, alertmanagerConfigFinalizer)
	return r.Update(ctx, amc)
}

// remove deletes a tenant's configuration unless it has another writer.
func (r *AlertManagerConfigReconciler) remove(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, location oskov1alpha1.AlertmanagerLocation) error {
	writers, err := r.writers(ctx, amc, location)
	if err != nil || len(writers) > 0 {
		return err
	}
	return deleteAlertmanagerConfigAPI(ctx, &oskov1alpha1.ConnectionDetails{Address: location.Address, TargetTenant: location.TargetTenant})
}

// standDown leaves the tenant's configuration to its current writer.
func (r *AlertManagerConfigReconciler) standDown(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, location oskov1alpha1.AlertmanagerLocation, writer client.Object) error {
	delete(r.pushes, client.ObjectKeyFromObject(amc))
	if previous := amc.Status.PushedTo; previous != nil && *previous != location {
		if err := r.remove(ctx, amc, *previous); err != nil {
			return errors.Transient(err, 5*time.Second)
		}
	}
	if controllerutil.RemoveFinalizer(amc, alertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			return errors.Transient(err, 5*time.Second)
		}
	}
	if err := r.updateStatus(ctx, amc, func(status *oskov1alpha1.AlertManagerConfigStatus) { status.PushedTo = nil }); err != nil {
		return err
	}
	return r.report(ctx, amc, metav1.ConditionFalse, "AlreadyManaged", fmt.Sprintf(
		"AlertManagerConfig %s/%s already writes this tenant's configuration", writer.GetNamespace(), writer.GetName()))
}

// writers returns the other live objects that have written a tenant's configuration.
func (r *AlertManagerConfigReconciler) writers(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, location oskov1alpha1.AlertmanagerLocation) ([]oskov1alpha1.AlertManagerConfig, error) {
	list := &oskov1alpha1.AlertManagerConfigList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	var others []oskov1alpha1.AlertManagerConfig
	for i := range list.Items {
		other := &list.Items[i]
		if client.ObjectKeyFromObject(other) == client.ObjectKeyFromObject(amc) || !other.DeletionTimestamp.IsZero() ||
			!controllerutil.ContainsFinalizer(other, alertmanagerConfigFinalizer) {
			continue
		}
		details, _, err := r.datasource(ctx, other)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if locationOf(details) == location {
			others = append(others, *other)
		}
	}
	return others, nil
}

func (r *AlertManagerConfigReconciler) datasource(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig) (*oskov1alpha1.ConnectionDetails, string, error) {
	ds := &openslov1.Datasource{}
	if err := r.Get(ctx, client.ObjectKey{Name: amc.Annotations[datasourceRefAnnotation], Namespace: amc.Namespace}, ds); err != nil {
		return nil, "", err
	}
	return &ds.Spec.ConnectionDetails, ds.Spec.Type, nil
}

func (r *AlertManagerConfigReconciler) report(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, status metav1.ConditionStatus, reason, message string) error {
	message = truncate(message)
	known := meta.FindStatusCondition(amc.Status.Conditions, readyCondition)
	if status == metav1.ConditionFalse && (known == nil || known.Reason != reason || known.Message != message) {
		r.Recorder.Event(amc, "Warning", reason, message)
	}
	return r.updateStatus(ctx, amc, func(s *oskov1alpha1.AlertManagerConfigStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{Type: readyCondition, Status: status, Reason: reason, Message: message})
		s.Ready = string(status)
	})
}

// reportIgnored names the valid OpenSLO settings that OSKO does not act on.
func (r *AlertManagerConfigReconciler) reportIgnored(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, ignored []string) error {
	return r.updateStatus(ctx, amc, func(s *oskov1alpha1.AlertManagerConfigStatus) {
		if len(ignored) == 0 {
			meta.RemoveStatusCondition(&s.Conditions, policiesAppliedCondition)
			return
		}
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: policiesAppliedCondition, Status: metav1.ConditionFalse, Reason: "SettingsIgnored",
			Message: truncate("OSKO does not act on these settings: " + strings.Join(ignored, "; ")),
		})
	})
}

func (r *AlertManagerConfigReconciler) updateStatus(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, mutate func(*oskov1alpha1.AlertManagerConfigStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &oskov1alpha1.AlertManagerConfig{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(amc), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := current.Status.DeepCopy()
		mutate(&current.Status)
		if equality.Semantic.DeepEqual(before, &current.Status) {
			return nil
		}
		return r.Status().Update(ctx, current)
	})
}

func truncate(message string) string {
	if len(message) > 1024 {
		return message[:1021] + "..."
	}
	return message
}

func locationOf(details *oskov1alpha1.ConnectionDetails) oskov1alpha1.AlertmanagerLocation {
	return oskov1alpha1.AlertmanagerLocation{Address: strings.TrimRight(details.Address, "/"), TargetTenant: details.TargetTenant}
}

func olderThan(a, b client.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	return a.GetNamespace()+"/"+a.GetName() < b.GetNamespace()+"/"+b.GetName()
}

func deleteAlertmanagerConfigAPI(ctx context.Context, target *oskov1alpha1.ConnectionDetails) error {
	mClient := helpers.MimirClientConfig{Address: target.Address, TenantId: target.TargetTenant}
	mimirClient, err := mClient.NewMimirClient()
	if err != nil {
		return err
	}
	return ignoreMimirNotFound(mimirClient.DeleteAlermanagerConfig(ctx))
}

// requests returns the objects that match. There are few of them, and an
// unchanged configuration is not written again.
func (r *AlertManagerConfigReconciler) requests(match func(*oskov1alpha1.AlertManagerConfig, client.Object) bool) handler.MapFunc {
	return func(ctx context.Context, changed client.Object) []reconcile.Request {
		list := &oskov1alpha1.AlertManagerConfigList{}
		if err := r.List(ctx, list); err != nil {
			ctrllog.FromContext(ctx).Error(err, "Failed to list AlertManagerConfigs")
			return nil
		}
		var requests []reconcile.Request
		for i := range list.Items {
			if match(&list.Items[i], changed) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
		return requests
	}
}

func generatesConfig(amc *oskov1alpha1.AlertManagerConfig, _ client.Object) bool {
	return amc.Spec.AlertmanagerConfigRef != nil
}

func usesSecret(amc *oskov1alpha1.AlertManagerConfig, secret client.Object) bool {
	return amc.Spec.AlertmanagerConfigRef != nil ||
		(amc.Spec.SecretRef != nil && amc.Spec.SecretRef.Name == secret.GetName() && amc.Namespace == secret.GetNamespace())
}

// otherThan wakes the remaining objects once one is gone or points elsewhere, so
// that the next one can take over the tenant.
func otherThan(amc *oskov1alpha1.AlertManagerConfig, changed client.Object) bool {
	return client.ObjectKeyFromObject(amc) != client.ObjectKeyFromObject(changed)
}

// SetupWithManager sets up the controller with the Manager.
func (r *AlertManagerConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	changed := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	specOrAnnotations := builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))
	generating := handler.EnqueueRequestsFromMapFunc(r.requests(generatesConfig))

	b := ctrl.NewControllerManagedBy(mgr).
		For(&oskov1alpha1.AlertManagerConfig{}, specOrAnnotations).
		Watches(&oskov1alpha1.AlertManagerConfig{}, handler.EnqueueRequestsFromMapFunc(r.requests(otherThan)),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				UpdateFunc:  predicate.AnnotationChangedPredicate{}.Update,
				GenericFunc: func(event.GenericEvent) bool { return false },
			})).
		Watches(&openslov1.Datasource{}, handler.EnqueueRequestsFromMapFunc(r.requests(
			func(*oskov1alpha1.AlertManagerConfig, client.Object) bool { return true })), changed).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requests(usesSecret)),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&openslov1.SLO{}, generating, specOrAnnotations).
		Watches(&openslov1.AlertPolicy{}, generating, changed).
		Watches(&openslov1.AlertCondition{}, generating, changed).
		Watches(&openslov1.AlertNotificationTarget{}, generating, specOrAnnotations)

	// Watching a kind that is not installed would stop the whole operator.
	gvk := prometheusAlertmanagerConfig().GroupVersionKind()
	switch _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); {
	case meta.IsNoMatchError(err):
		mgr.GetLogger().Info("The AlertmanagerConfig CRD of Prometheus Operator is not installed, so OSKO will not notice changes to such objects until it restarts")
	case err != nil:
		return err
	default:
		b = b.Watches(prometheusAlertmanagerConfig(), generating, changed)
	}

	// One at a time: several objects can write or delete the same tenant's
	// configuration, and deciding whether it is still used must not race.
	return b.WithOptions(controller.Options{MaxConcurrentReconciles: 1}).Complete(r)
}
