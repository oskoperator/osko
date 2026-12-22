package osko

import (
	"context"
	"fmt"
	"time"

	"github.com/oskoperator/osko/internal/errors"
	"github.com/oskoperator/osko/internal/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/oskoperator/osko/internal/helpers"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AlertManagerConfigReconciler reconciles a AlertManagerConfig object
type AlertManagerConfigReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

const (
	errGetAMC = "Failed to get AlertmanagerConfig"

	// alertmanagerConfigFinalizer marks an object that has pushed to its tenant.
	alertmanagerConfigFinalizer = "alertmanagerconfig.osko.dev/pushed"
	// legacyAlertmanagerConfigFinalizer was set by releases up to 0.0.22 on every
	// object, pushed or not, so it says nothing about the tenant.
	legacyAlertmanagerConfigFinalizer = "alertmanagerconfig.osko.dev/finalizer"

	// RetiredAnnotation marks an object that is about to be deleted without
	// touching the configuration it once pushed.
	RetiredAnnotation = "osko.dev/retired"
)

// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the AlertManagerConfig object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.18.2/pkg/reconcile
func (r *AlertManagerConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	amc := &oskov1alpha1.AlertManagerConfig{}
	ds := &openslov1.Datasource{}
	secret := &corev1.Secret{}

	err := r.Get(ctx, req.NamespacedName, amc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("MimirAlertManager resource not found. Object must have been deleted.")
			return ctrl.Result{}, nil
		}
		log.Error(err, errGetAMC)
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if controllerutil.RemoveFinalizer(amc, legacyAlertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			log.Error(err, "Failed to remove the legacy finalizer")
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}

	if amc.Annotations[RetiredAnnotation] == "true" {
		return ctrl.Result{}, nil
	}

	if !amc.GetDeletionTimestamp().IsZero() {
		return r.reconcileDelete(ctx, amc)
	}

	log.V(1).Info("Getting datasourceRef", "datasourceRef", amc.ObjectMeta.Annotations["osko.dev/datasourceRef"])

	err = r.Get(ctx, client.ObjectKey{Name: amc.ObjectMeta.Annotations["osko.dev/datasourceRef"], Namespace: amc.Namespace}, ds)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info(fmt.Sprintf("datasourceRef: %v", "errGetDS"))
			r.Recorder.Event(amc, "Warning", "datasourceRef", "errDatasourceRef")
			if err := r.Status().Update(ctx, amc); err != nil {
				log.Error(err, "Failed to update amc ready status")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
			return ctrl.Result{}, errors.DependencyNotReady(err)
		}
		log.Error(err, "errGetDS")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	owner, err := tenantOwner(ctx, r.Client, &ds.Spec.ConnectionDetails)
	if err != nil {
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}
	if owner != nil {
		return ctrl.Result{}, r.standDown(ctx, amc, fmt.Sprintf(
			"the tenant's Alertmanager configuration is managed by Datasource %s/%s", owner.Namespace, owner.Name))
	}

	// OSKO can read Secrets cluster-wide and sends this one to an address the
	// user controls, so following a reference into another namespace would hand
	// out Secrets the author of the AlertManagerConfig cannot read.
	if ns := amc.Spec.SecretRef.Namespace; ns != "" && ns != amc.Namespace {
		message := fmt.Sprintf("secretRef.namespace %q must be the AlertManagerConfig's own namespace", ns)
		r.Recorder.Event(amc, "Warning", "CrossNamespaceSecretRef", message)
		if err := utils.UpdateStatus(ctx, amc, r.Client, "Ready", metav1.ConditionFalse, message); err != nil {
			log.Error(err, "Failed to update amc status")
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
		return ctrl.Result{}, nil
	}

	err = r.Get(ctx, client.ObjectKey{Namespace: amc.Namespace, Name: amc.Spec.SecretRef.Name}, secret)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if err = utils.UpdateStatus(ctx, amc, r.Client, "Ready", metav1.ConditionFalse, "Secret from secretRef not found"); err != nil {
				log.Error(err, "Failed to update amc status")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
			r.Recorder.Event(amc, "Warning", "SecretNotFound", "Secret from secretRef not found")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get secret")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	yamlData, ok := secret.Data["alertmanager.yaml"]
	if !ok {
		if err = utils.UpdateStatus(ctx, amc, r.Client, "Ready", metav1.ConditionFalse, "alertmanager.yaml key not found in secret"); err != nil {
			log.Error(err, "Failed to update amc status")
			return ctrl.Result{}, err
		}
		r.Recorder.Event(amc, "Warning", "KeyNotFound", "alertmanager.yaml key not found in secret")
		return ctrl.Result{}, nil
	}

	writers, err := r.inTenant(ctx, amc, &ds.Spec.ConnectionDetails, true)
	if err != nil {
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}
	for i := range writers {
		if !controllerutil.ContainsFinalizer(amc, alertmanagerConfigFinalizer) || olderThan(&writers[i], amc) {
			return ctrl.Result{}, r.standDown(ctx, amc, fmt.Sprintf(
				"AlertManagerConfig %s/%s already writes this tenant's configuration", writers[i].Namespace, writers[i].Name))
		}
	}

	mClient := helpers.MimirClientConfig{
		Address:  ds.Spec.ConnectionDetails.Address,
		TenantId: ds.Spec.ConnectionDetails.TargetTenant,
	}

	mimirClient, err := mClient.NewMimirClient()
	if err != nil {
		log.Error(err, "Failed to create MimirClient")
		return ctrl.Result{}, err
	}

	// The finalizer means "this object has written to the tenant": one that never
	// pushed must not delete a configuration it does not own.
	if controllerutil.AddFinalizer(amc, alertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			log.Error(err, "Failed to update AlertmanagerConfig finalizer")
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}

	err = mimirClient.CreateAlertmanagerConfig(ctx, string(yamlData), nil)
	if err != nil {
		return ctrl.Result{}, err
	}

	r.Recorder.Event(amc, "Normal", "AlertManagerConfigCreated", "AlertManagerConfig created successfully")
	if err = utils.UpdateStatus(ctx, amc, r.Client, "Ready", metav1.ConditionTrue, "PrometheusRule created"); err != nil {
		log.V(1).Error(err, "Failed to update SLO status")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// findObjectsForSecret searches by secretRef, not by name: the SLO controller
// names the Secret "<slo>-alerting-config" but the AlertManagerConfig
// "<slo>-alerting", so a name-keyed lookup matches nothing.
func (r *AlertManagerConfigReconciler) findObjectsForSecret() func(ctx context.Context, a client.Object) []reconcile.Request {
	return func(ctx context.Context, a client.Object) []reconcile.Request {
		log := ctrllog.FromContext(ctx)

		amcList := &oskov1alpha1.AlertManagerConfigList{}
		if err := r.List(ctx, amcList); err != nil {
			log.Error(err, errGetAMC)
			return nil
		}

		var requests []reconcile.Request
		for _, amc := range amcList.Items {
			secretNamespace := amc.Spec.SecretRef.Namespace
			if secretNamespace == "" {
				secretNamespace = amc.Namespace
			}
			if amc.Spec.SecretRef.Name != a.GetName() || secretNamespace != a.GetNamespace() {
				continue
			}
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      amc.Name,
					Namespace: amc.Namespace,
				},
			})
		}

		return requests
	}
}

// reconcileDelete removes the tenant's Alertmanager configuration, unless it has
// another writer by now.
func (r *AlertManagerConfigReconciler) reconcileDelete(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(amc, alertmanagerConfigFinalizer) {
		return ctrl.Result{}, nil
	}

	target, err := r.connectionDetails(ctx, amc)
	switch {
	case apierrors.IsNotFound(err):
		log.Info("Datasource not found, leaving the tenant's Alertmanager configuration in place")
		r.Recorder.Event(amc, "Warning", "AlertmanagerConfigNotDeleted",
			"Datasource not found, the Alertmanager configuration was left in Mimir")
	case err != nil:
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	default:
		owner, err := tenantOwner(ctx, r.Client, target)
		if err != nil {
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
		writers, err := r.inTenant(ctx, amc, target, true)
		if err != nil {
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
		if owner != nil || len(writers) > 0 {
			log.Info("The tenant's Alertmanager configuration has another writer, leaving it in place")
			break
		}
		if err := deleteAlertmanagerConfigAPI(ctx, target); err != nil {
			log.Error(err, "Failed to delete AlertmanagerConfig from Mimir API")
			r.Recorder.Event(amc, "Warning", "AlertmanagerConfigDeleteFailed", err.Error())
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}

	controllerutil.RemoveFinalizer(amc, alertmanagerConfigFinalizer)
	if err := r.Update(ctx, amc); err != nil {
		log.Error(err, "Failed to update AlertmanagerConfig finalizer")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}
	return ctrl.Result{}, nil
}

func (r *AlertManagerConfigReconciler) connectionDetails(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig) (*oskov1alpha1.ConnectionDetails, error) {
	ds := &openslov1.Datasource{}
	key := client.ObjectKey{Name: amc.Annotations["osko.dev/datasourceRef"], Namespace: amc.Namespace}
	if err := r.Get(ctx, key, ds); err != nil {
		return nil, err
	}
	return &ds.Spec.ConnectionDetails, nil
}

// standDown leaves a tenant's configuration to another writer.
func (r *AlertManagerConfigReconciler) standDown(ctx context.Context, amc *oskov1alpha1.AlertManagerConfig, message string) error {
	if controllerutil.RemoveFinalizer(amc, alertmanagerConfigFinalizer) {
		if err := r.Update(ctx, amc); err != nil {
			return errors.Transient(err, 5*time.Second)
		}
	}
	r.Recorder.Event(amc, "Warning", "NotTheTenantsWriter", message)
	return utils.UpdateStatus(ctx, amc, r.Client, "Ready", metav1.ConditionFalse, message)
}

// inTenant returns the other live AlertManagerConfigs of a tenant, optionally
// only those that have written its configuration.
func (r *AlertManagerConfigReconciler) inTenant(
	ctx context.Context,
	amc *oskov1alpha1.AlertManagerConfig,
	target *oskov1alpha1.ConnectionDetails,
	onlyWriters bool,
) ([]oskov1alpha1.AlertManagerConfig, error) {
	amcList := &oskov1alpha1.AlertManagerConfigList{}
	if err := r.List(ctx, amcList); err != nil {
		return nil, err
	}

	var others []oskov1alpha1.AlertManagerConfig
	for i := range amcList.Items {
		other := &amcList.Items[i]
		if client.ObjectKeyFromObject(other) == client.ObjectKeyFromObject(amc) ||
			!other.GetDeletionTimestamp().IsZero() ||
			(onlyWriters && !controllerutil.ContainsFinalizer(other, alertmanagerConfigFinalizer)) {
			continue
		}
		details, err := r.connectionDetails(ctx, other)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sameTenant(details, target) {
			others = append(others, *other)
		}
	}
	return others, nil
}

// findSurvivors wakes the remaining AlertManagerConfigs of a tenant once one is
// gone, so that the next one can take over.
func (r *AlertManagerConfigReconciler) findSurvivors(ctx context.Context, obj client.Object) []reconcile.Request {
	amc, ok := obj.(*oskov1alpha1.AlertManagerConfig)
	if !ok {
		return nil
	}
	target, err := r.connectionDetails(ctx, amc)
	if err != nil {
		ctrllog.FromContext(ctx).V(1).Info("Cannot resolve the tenant of a deleted AlertManagerConfig", "error", err.Error())
		return nil
	}
	return r.requestsInTenant(ctx, amc, target)
}

// findObjectsForDatasource also wakes AlertManagerConfigs that use another
// Datasource of the same tenant, because this one may have become its owner.
func (r *AlertManagerConfigReconciler) findObjectsForDatasource(ctx context.Context, obj client.Object) []reconcile.Request {
	ds, ok := obj.(*openslov1.Datasource)
	if !ok {
		return nil
	}
	return r.requestsInTenant(ctx, &oskov1alpha1.AlertManagerConfig{}, &ds.Spec.ConnectionDetails)
}

func (r *AlertManagerConfigReconciler) requestsInTenant(ctx context.Context, except *oskov1alpha1.AlertManagerConfig, target *oskov1alpha1.ConnectionDetails) []reconcile.Request {
	others, err := r.inTenant(ctx, except, target, false)
	if err != nil {
		ctrllog.FromContext(ctx).Error(err, errGetAMC)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(others))
	for i := range others {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&others[i])})
	}
	return requests
}

func deleteAlertmanagerConfigAPI(ctx context.Context, target *oskov1alpha1.ConnectionDetails) error {
	mClient := helpers.MimirClientConfig{Address: target.Address, TenantId: target.TargetTenant}
	mimirClient, err := mClient.NewMimirClient()
	if err != nil {
		return err
	}
	return ignoreMimirNotFound(mimirClient.DeleteAlermanagerConfig(ctx))
}

// SetupWithManager sets up the controller with the Manager.
func (r *AlertManagerConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&oskov1alpha1.AlertManagerConfig{}).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findObjectsForSecret()),
		).
		Watches(
			&oskov1alpha1.AlertManagerConfig{},
			handler.EnqueueRequestsFromMapFunc(r.findSurvivors),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				UpdateFunc:  func(event.UpdateEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		).
		Watches(
			&openslov1.Datasource{},
			handler.EnqueueRequestsFromMapFunc(r.findObjectsForDatasource),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		// One at a time: several objects can write or delete the same tenant's
		// configuration, and deciding whether it is still used must not race.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
