package controller

import (
	"context"
	"fmt"
	"reflect"
	"time"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/backend"
	"github.com/oskoperator/osko/internal/errors"
	"github.com/oskoperator/osko/internal/helpers"
	"github.com/oskoperator/osko/internal/utils"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	indicatorRef  = ".spec.indicatorRef"
	datasourceRef = ".metadata.annotations.datasourceRef"

	datasourceRefAnnotation = "osko.dev/datasourceRef"

	errGetSLO          = "could not get SLO Object"
	errDatasourceRef   = "Unable to get Datasource. Check if the referenced datasource exists."
	mimirRuleFinalizer = "finalizer.mimir.osko.dev"
	sloFinalizer       = "finalizer.slo.osko.dev"

	cleanupRecheckPeriod = 10 * time.Second
)

// SLOReconciler reconciles a SLO object
type SLOReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

//+kubebuilder:rbac:groups=openslo.com,resources=slos,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=openslo.com,resources=slos/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=openslo.com,resources=slos/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheusrules,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=osko.dev,resources=alertmanagerconfigs/status,verbs=get;update;patch

func (r *SLOReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	sli := &openslov1.SLI{}
	slo := &openslov1.SLO{}
	ds := &openslov1.Datasource{}
	err := r.Get(ctx, req.NamespacedName, slo)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("SLO resource not found. Object must have been deleted.")
			return ctrl.Result{}, nil
		}
		log.Error(err, errGetSLO)
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	// Handle deletion
	if slo.DeletionTimestamp != nil {
		if controllerutil.ContainsFinalizer(slo, sloFinalizer) {
			pending, err := r.cleanupSLOResources(ctx, slo)
			if err != nil {
				log.Error(err, "Failed to cleanup SLO resources")
				return ctrl.Result{}, err
			}
			if pending {
				log.Info("Waiting for the SLO's rules to be removed from Mimir")
				return ctrl.Result{RequeueAfter: cleanupRecheckPeriod}, nil
			}
			controllerutil.RemoveFinalizer(slo, sloFinalizer)
			if err := r.Update(ctx, slo); err != nil {
				log.Error(err, "Failed to remove finalizer")
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(slo, sloFinalizer) {
		controllerutil.AddFinalizer(slo, sloFinalizer)
		if err := r.Update(ctx, slo); err != nil {
			log.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	// Get DS from SLO's ref
	err = r.Get(ctx, client.ObjectKey{Name: slo.ObjectMeta.Annotations["osko.dev/datasourceRef"], Namespace: slo.Namespace}, ds)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info(fmt.Sprintf("datasourceRef: %v", errGetDS))
			slo.Status.Ready = "False"
			if r.Recorder != nil {
				r.Recorder.Event(slo, "Warning", "datasourceRef", errDatasourceRef)
			}
			if err := r.Status().Update(ctx, slo); err != nil {
				log.Error(err, "Failed to update SLO ready status")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
			return ctrl.Result{}, errors.DependencyNotReady(err)
		}
		log.Error(err, errGetDS)
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	backendType, err := backend.Parse(ds.Spec.Type)
	if err != nil {
		log.Error(err, "unsupported datasource type", "type", ds.Spec.Type)
		if r.Recorder != nil {
			r.Recorder.Event(slo, "Warning", "UnsupportedDatasourceType", err.Error())
		}
		if statusErr := utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, err.Error()); statusErr != nil {
			log.Error(statusErr, "Failed to update SLO status")
			return ctrl.Result{}, errors.Transient(statusErr, 5*time.Second)
		}
		return ctrl.Result{}, errors.Permanent(err)
	}

	// Handle SLI - either reference existing or create inline SLI
	if slo.Spec.IndicatorRef != nil {
		err = r.Get(ctx, client.ObjectKey{Name: *slo.Spec.IndicatorRef, Namespace: slo.Namespace}, sli)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Error(err, "could not get SLI Object")
				err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "SLI Object not found")
				if err != nil {
					log.Error(err, "Failed to update SLO status")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				return ctrl.Result{}, errors.DependencyNotReady(err)
			}
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	} else if slo.Spec.Indicator != nil {
		log.V(1).Info("SLO has an inline SLI, creating owned SLI resource")
		sli, err = r.createOrUpdateInlineSLI(ctx, slo)
		if err != nil {
			log.Error(err, "Failed to create inline SLI")
			err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "Failed to create inline SLI")
			if err != nil {
				log.Error(err, "Failed to update SLO status")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	} else {
		err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "SLI Object not found")
		if err != nil {
			log.Error(err, "Failed to update SLO status")
			r.Recorder.Event(slo, "Warning", "SLIObjectNotFound", "SLI Object not found")
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
		log.Error(err, "SLO has no SLI reference")
		return ctrl.Result{}, errors.Permanent(fmt.Errorf("SLO has no SLI reference"))
	}

	prometheusRule := &monitoringv1.PrometheusRule{}
	err = r.Get(ctx, types.NamespacedName{
		Name:      slo.Name,
		Namespace: slo.Namespace,
	}, prometheusRule)

	if apierrors.IsNotFound(err) {
		log.V(1).Info("PrometheusRule not found. Let's make one.")
		prometheusRule, err = helpers.CreatePrometheusRule(slo, sli)
		if err != nil {
			r.Recorder.Event(slo, "Warning", "FailedToCreatePrometheusRule", "Failed to create Prometheus Rule")
			errUpdateStatus := utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, fmt.Sprintf("Failed to create new Prometheus Rule: %v", err))
			if errUpdateStatus != nil {
				log.Error(errUpdateStatus, "Failed to update SLO status")
				return ctrl.Result{}, errors.Transient(errUpdateStatus, 5*time.Second)
			}
			log.V(3).Info(fmt.Sprintf("Failed to create new Prometheus Rule: %v", err))
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
		if err := r.Create(ctx, prometheusRule); err != nil {
			if r.Recorder != nil {
				r.Recorder.Event(slo, "Warning", "FailedToCreatePrometheusRule", "Failed to create Prometheus Rule")
			}
			if err := r.Status().Update(ctx, prometheusRule); err != nil {
				log.Error(err, "Failed to update SLO status")
				if err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "Failed to create Prometheus Rule"); err != nil {
					log.Error(err, "Failed to update SLO ready status")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		} else {
			log.V(1).Info("PrometheusRule created successfully")
			if r.Recorder != nil {
				r.Recorder.Event(slo, "Normal", "PrometheusRuleCreated", "PrometheusRule created successfully")
			}

			// Set owner reference for PrometheusRule
			if err := controllerutil.SetOwnerReference(slo, prometheusRule, r.Scheme); err != nil {
				log.Error(err, "Failed to set owner reference for PrometheusRule")
				return ctrl.Result{}, err
			}
			if err := r.Update(ctx, prometheusRule); err != nil {
				log.Error(err, "Failed to update PrometheusRule with owner reference")
				return ctrl.Result{}, err
			}

			slo.Status.Ready = "True"
			if err := r.Status().Update(ctx, slo); err != nil {
				log.Error(err, "Failed to update SLO ready status")
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	log.V(1).Info("PrometheusRule found", "Name", prometheusRule.Name, "Namespace", prometheusRule.Namespace)

	if backendType.NeedsRemoteRulePush() {
		mimirRule := &oskov1alpha1.MimirRule{}
		err = r.Get(ctx, types.NamespacedName{
			Name:      slo.Name,
			Namespace: slo.Namespace,
		}, mimirRule)

		if apierrors.IsNotFound(err) {
			log.V(1).Info("MimirRule not found. Let's make one.")
			mimirRule, err = helpers.NewMimirRule(slo, prometheusRule, &ds.Spec.ConnectionDetails)
			if err != nil {
				if err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "Failed to create Mimir Rule Object"); err != nil {
					log.Error(err, "Failed to update SLO status")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}

			if err = r.Create(ctx, mimirRule); err != nil {
				if r.Recorder != nil {
					r.Recorder.Event(slo, "Warning", "FailedToCreateMimirRule", "Failed to create Mimir Rule")
				}
				log.Error(err, "Failed to create MimirRule")
				createErr := err
				if statusErr := r.Status().Update(ctx, slo); statusErr != nil {
					log.Error(statusErr, "Failed to update SLO status")
					if statusErr = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "Failed to create Mimir Rule"); statusErr != nil {
						log.Error(statusErr, "Failed to update SLO ready status")
					}
				}
				return ctrl.Result{}, errors.Transient(createErr, 5*time.Second)
			} else {
				log.V(1).Info("MimirRule created successfully")
				if r.Recorder != nil {
					r.Recorder.Event(slo, "Normal", "MimirRuleCreated", "MimirRule created successfully")
					r.Recorder.Event(mimirRule, "Normal", "MimirRuleCreated", "MimirRule created successfully")
				}

				if err := controllerutil.SetOwnerReference(slo, mimirRule, r.Scheme); err != nil {
					log.Error(err, "Failed to set owner reference for MimirRule")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				if err := r.Update(ctx, mimirRule); err != nil {
					log.Error(err, "Failed to update MimirRule with owner reference")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				slo.Status.Ready = "True"
				if err := r.Status().Update(ctx, slo); err != nil {
					log.Error(err, "Failed to update SLO ready status")
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}
				return ctrl.Result{}, nil
			}
		}

		log.V(1).Info("MimirRule found", "Name", mimirRule.Name, "Namespace", mimirRule.Namespace)
		if !reflect.DeepEqual(mimirRule.Spec.ConnectionDetails, ds.Spec.ConnectionDetails) {
			mimirRule.Spec.ConnectionDetails = ds.Spec.ConnectionDetails
			if err := r.Update(ctx, mimirRule); err != nil {
				log.Error(err, "Failed to point the MimirRule at the changed Datasource")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
		}
	} else if err := r.deleteUnjustifiedResource(ctx, slo, &oskov1alpha1.MimirRule{}, types.NamespacedName{
		Name:      slo.Name,
		Namespace: slo.Namespace,
	}, "MimirRuleDeleted", fmt.Sprintf(
		"deleted MimirRule because %q datasources have no rule-write API", ds.Spec.Type),
	); err != nil {
		log.Error(err, "Failed to delete MimirRule the backend no longer justifies")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	// Create AlertManagerConfig if magic alerting is enabled and the backend
	// exposes an Alertmanager configuration API to write it to.
	if slo.ObjectMeta.Annotations["osko.dev/magicAlerting"] == "true" {
		if !backendType.SupportsMagicAlerting() {
			log.V(1).Info("magicAlerting is not supported for this datasource type",
				"type", ds.Spec.Type)
			if r.Recorder != nil {
				r.Recorder.Event(slo, "Warning", "MagicAlertingUnsupported", fmt.Sprintf(
					"magicAlerting is not supported for %q datasources; route the generated burn-rate alerts at your ruler instead, see docs/labels-and-annotations.md",
					ds.Spec.Type))
			}
			if err := r.deleteUnjustifiedResource(ctx, slo, &oskov1alpha1.AlertManagerConfig{}, types.NamespacedName{
				Name:      fmt.Sprintf("%s-alerting", slo.Name),
				Namespace: slo.Namespace,
			}, "AlertManagerConfigDeleted", fmt.Sprintf(
				"deleted AlertManagerConfig because %q datasources have no Alertmanager configuration API", ds.Spec.Type),
			); err != nil {
				log.Error(err, "Failed to delete AlertManagerConfig the backend no longer justifies")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			}
		} else {
			alertManagerConfig := &oskov1alpha1.AlertManagerConfig{}
			err = r.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-alerting", slo.Name),
				Namespace: slo.Namespace,
			}, alertManagerConfig)

			if apierrors.IsNotFound(err) {
				log.V(1).Info("AlertManagerConfig not found. Creating one for magic alerting.")
				alertManagerConfig, err = r.createAlertManagerConfig(ctx, slo, ds)
				if err != nil {
					log.Error(err, "Failed to create AlertManagerConfig")
					if err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionFalse, "Failed to create AlertManagerConfig"); err != nil {
						log.Error(err, "Failed to update SLO status")
						return ctrl.Result{}, errors.Transient(err, 5*time.Second)
					}
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}

				if err := r.Create(ctx, alertManagerConfig); err != nil {
					log.Error(err, "Failed to create AlertManagerConfig")
					if r.Recorder != nil {
						r.Recorder.Event(slo, "Warning", "FailedToCreateAlertManagerConfig", "Failed to create AlertManagerConfig")
					}
					return ctrl.Result{}, errors.Transient(err, 5*time.Second)
				}

				log.V(1).Info("AlertManagerConfig created successfully")
				if r.Recorder != nil {
					r.Recorder.Event(slo, "Normal", "AlertManagerConfigCreated", "AlertManagerConfig created successfully")
				}
			} else if err != nil {
				log.Error(err, "Failed to get AlertManagerConfig")
				return ctrl.Result{}, errors.Transient(err, 5*time.Second)
			} else {
				log.V(1).Info("AlertManagerConfig found", "Name", alertManagerConfig.Name, "Namespace", alertManagerConfig.Namespace)
				if ref := slo.Annotations[datasourceRefAnnotation]; isOwnedBySLO(alertManagerConfig, slo) &&
					alertManagerConfig.Annotations[datasourceRefAnnotation] != ref {
					metav1.SetMetaDataAnnotation(&alertManagerConfig.ObjectMeta, datasourceRefAnnotation, ref)
					if err := r.Update(ctx, alertManagerConfig); err != nil {
						log.Error(err, "Failed to point the AlertManagerConfig at the changed Datasource")
						return ctrl.Result{}, errors.Transient(err, 5*time.Second)
					}
				}
			}
		}
	}

	if err = utils.UpdateStatus(ctx, slo, r.Client, "Ready", metav1.ConditionTrue, "PrometheusRule created"); err != nil {
		log.V(1).Error(err, "Failed to update SLO status")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	log.V(1).Info("Reconciliation completed")

	return ctrl.Result{}, nil
}

// deleteUnjustifiedResource removes an owned object whose backend capability has
// gone away. Owner references do not cover this: they fire on SLO deletion, and
// here the SLO is still alive, just repointed. IsNotFound is success, since most
// SLOs never had one. An object not owned by this SLO is left alone.
func (r *SLOReconciler) deleteUnjustifiedResource(
	ctx context.Context,
	slo *openslov1.SLO,
	obj client.Object,
	key types.NamespacedName,
	eventReason string,
	eventMessage string,
) error {
	log := ctrllog.FromContext(ctx)

	found, err := r.deleteOwned(ctx, slo, obj, key)
	if err != nil || !found {
		return err
	}

	log.V(1).Info("Deleted resource the backend no longer justifies",
		"name", key.Name, "namespace", key.Namespace, "reason", eventReason)
	if r.Recorder != nil {
		r.Recorder.Event(slo, "Normal", eventReason, eventMessage)
	}
	return nil
}

// deleteOwned deletes an object this SLO owns and reports whether it was still
// there. An object owned by something else counts as absent.
func (r *SLOReconciler) deleteOwned(ctx context.Context, slo *openslov1.SLO, obj client.Object, key types.NamespacedName) (bool, error) {
	if err := r.Get(ctx, key, obj); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !isOwnedBySLO(obj, slo) {
		ctrllog.FromContext(ctx).V(1).Info("Not deleting resource this SLO does not own",
			"name", key.Name, "namespace", key.Namespace)
		return false, nil
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return true, nil
	}
	return true, client.IgnoreNotFound(r.Delete(ctx, obj))
}

// isOwnedBySLO matches on kind and name rather than UID because the SLO
// controller uses SetOwnerReference, which does not mark a controller.
//
// Releases up to 0.0.22 could lose the owner reference of a generated
// AlertManagerConfig to a write conflict, so an object without any owner is
// recognised by the labels OSKO gave it.
func isOwnedBySLO(obj client.Object, slo *openslov1.SLO) bool {
	if len(obj.GetOwnerReferences()) == 0 {
		labels := obj.GetLabels()
		return labels["app.kubernetes.io/managed-by"] == "osko-controller" && labels["osko.dev/slo"] == slo.Name
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "SLO" && ref.Name == slo.Name {
			return true
		}
	}
	return false
}

func (r *SLOReconciler) createIndices(mgr ctrl.Manager) error {
	for field, value := range sloIndices {
		if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &openslov1.SLO{}, field, value); err != nil {
			return err
		}
	}
	return nil
}

// sloIndices are the references from an SLO to objects it does not own.
var sloIndices = map[string]client.IndexerFunc{
	indicatorRef: func(obj client.Object) []string {
		slo := obj.(*openslov1.SLO)
		if slo.Spec.IndicatorRef == nil {
			return nil
		}
		return []string{*slo.Spec.IndicatorRef}
	},
	datasourceRef: func(obj client.Object) []string {
		name := obj.GetAnnotations()[datasourceRefAnnotation]
		if name == "" {
			return nil
		}
		return []string{name}
	},
}

// SLOsForSLI maps an SLI to the SLOs that reference it.
func SLOsForSLI(c client.Client) handler.MapFunc {
	return slosReferencing(c, indicatorRef)
}

// slosReferencing maps an object to the SLOs in its namespace whose indexed
// field holds its name.
func slosReferencing(c client.Client, field string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		slos := &openslov1.SLOList{}
		if err := c.List(ctx, slos, client.InNamespace(obj.GetNamespace()), client.MatchingFields{field: obj.GetName()}); err != nil {
			ctrllog.FromContext(ctx).Error(err, "Failed to list the SLOs referencing an object",
				"field", field, "name", obj.GetName(), "namespace", obj.GetNamespace())
			return nil
		}

		requests := make([]reconcile.Request, 0, len(slos.Items))
		for i := range slos.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&slos.Items[i])})
		}
		return requests
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SLOReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.createIndices(mgr); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&openslov1.SLO{}).
		Owns(&monitoringv1.PrometheusRule{}).
		Owns(&oskov1alpha1.MimirRule{}, builder.MatchEveryOwner).
		Owns(&openslov1.SLI{}).                                            // Own inline SLIs
		Owns(&oskov1alpha1.AlertManagerConfig{}, builder.MatchEveryOwner). // Own AlertManagerConfigs
		Watches(
			&openslov1.SLI{},
			handler.EnqueueRequestsFromMapFunc(SLOsForSLI(r.Client)),
		).
		Watches(
			&openslov1.Datasource{},
			handler.EnqueueRequestsFromMapFunc(slosReferencing(r.Client, datasourceRef)),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Complete(r)
}

// createOrUpdateInlineSLI creates or updates an inline SLI resource owned by the SLO
func (r *SLOReconciler) createOrUpdateInlineSLI(ctx context.Context, slo *openslov1.SLO) (*openslov1.SLI, error) {
	log := ctrllog.FromContext(ctx)

	// Generate SLI name based on SLO
	sliName := fmt.Sprintf("%s-sli", slo.Name)
	if slo.Spec.Indicator.Metadata.Name != "" {
		sliName = slo.Spec.Indicator.Metadata.Name
	}

	sli := &openslov1.SLI{}
	err := r.Get(ctx, types.NamespacedName{Name: sliName, Namespace: slo.Namespace}, sli)

	if apierrors.IsNotFound(err) {
		// Create new SLI
		sli = &openslov1.SLI{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sliName,
				Namespace: slo.Namespace,
			},
			Spec: openslov1.SLISpec{
				Description:     slo.Spec.Indicator.Spec.Description,
				RatioMetric:     slo.Spec.Indicator.Spec.RatioMetric,
				ThresholdMetric: slo.Spec.Indicator.Spec.ThresholdMetric,
			},
		}

		// Set owner reference
		if err := controllerutil.SetOwnerReference(slo, sli, r.Scheme); err != nil {
			return nil, fmt.Errorf("failed to set owner reference: %w", err)
		}

		if err := r.Create(ctx, sli); err != nil {
			return nil, fmt.Errorf("failed to create SLI: %w", err)
		}

		log.Info("Created inline SLI", "sli", sliName)
		if r.Recorder != nil {
			r.Recorder.Event(slo, "Normal", "SLICreated", fmt.Sprintf("Created inline SLI: %s", sliName))
		}

	} else if err != nil {
		return nil, fmt.Errorf("failed to get SLI: %w", err)
	} else {
		// Update existing SLI if needed
		updated := false
		if sli.Spec.Description != slo.Spec.Indicator.Spec.Description {
			sli.Spec.Description = slo.Spec.Indicator.Spec.Description
			updated = true
		}
		if !reflect.DeepEqual(sli.Spec.RatioMetric, slo.Spec.Indicator.Spec.RatioMetric) {
			sli.Spec.RatioMetric = slo.Spec.Indicator.Spec.RatioMetric
			updated = true
		}
		if !reflect.DeepEqual(sli.Spec.ThresholdMetric, slo.Spec.Indicator.Spec.ThresholdMetric) {
			sli.Spec.ThresholdMetric = slo.Spec.Indicator.Spec.ThresholdMetric
			updated = true
		}

		if updated {
			if err := r.Update(ctx, sli); err != nil {
				return nil, fmt.Errorf("failed to update SLI: %w", err)
			}
			log.Info("Updated inline SLI", "sli", sliName)
		}
	}

	return sli, nil
}

// cleanupSLOResources deletes the owned objects that hold state in Mimir and
// reports whether any still exists. Their finalizers do the Mimir cleanup, so
// the SLO stays until its rules have stopped evaluating. The remaining owned
// objects are left to garbage collection.
func (r *SLOReconciler) cleanupSLOResources(ctx context.Context, slo *openslov1.SLO) (pending bool, err error) {
	owned := []struct {
		obj  client.Object
		name string
	}{
		{&oskov1alpha1.MimirRule{}, slo.Name},
		{&oskov1alpha1.AlertManagerConfig{}, fmt.Sprintf("%s-alerting", slo.Name)},
	}
	for _, o := range owned {
		found, err := r.deleteOwned(ctx, slo, o.obj, types.NamespacedName{Name: o.name, Namespace: slo.Namespace})
		if err != nil {
			return false, err
		}
		pending = pending || found
	}
	return pending, nil
}

// createAlertManagerConfig creates an AlertManagerConfig for SLO with magic alerting
func (r *SLOReconciler) createAlertManagerConfig(ctx context.Context, slo *openslov1.SLO, ds *openslov1.Datasource) (*oskov1alpha1.AlertManagerConfig, error) {
	alertManagerConfig := &oskov1alpha1.AlertManagerConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-alerting", slo.Name),
			Namespace: slo.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "osko",
				"app.kubernetes.io/managed-by": "osko-controller",
				"osko.dev/slo":                 slo.Name,
			},
			Annotations: map[string]string{
				"osko.dev/datasourceRef": slo.ObjectMeta.Annotations["osko.dev/datasourceRef"],
			},
		},
		Spec: oskov1alpha1.AlertManagerConfigSpec{
			SecretRef: oskov1alpha1.SecretRef{
				Name:      fmt.Sprintf("%s-alerting-config", slo.Name),
				Namespace: slo.Namespace,
			},
		},
	}

	if err := controllerutil.SetOwnerReference(slo, alertManagerConfig, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set owner reference: %w", err)
	}

	return alertManagerConfig, nil
}
