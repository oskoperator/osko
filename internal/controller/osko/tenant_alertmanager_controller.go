package osko

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"github.com/oskoperator/osko/internal/alertmanager"
	"github.com/oskoperator/osko/internal/backend"
	"github.com/oskoperator/osko/internal/config"
	"github.com/oskoperator/osko/internal/errors"
	"github.com/oskoperator/osko/internal/helpers"
)

const (
	tenantAlertmanagerFinalizer = "osko.dev/tenant-alertmanager"
	alertmanagerCondition       = "AlertmanagerManaged"
)

// TenantAlertmanagerReconciler generates the Alertmanager configuration of a
// tenant from the alert policies of its SLOs. The Datasource with
// spec.alerting.managed owns the configuration and is its only writer.
type TenantAlertmanagerReconciler struct {
	client.Client
	Recorder record.EventRecorder
	// ResyncPeriod is how often an unchanged configuration is written again.
	ResyncPeriod time.Duration

	// pushes holds the last push per Datasource. It needs no lock, because this
	// controller reconciles one object at a time.
	pushes map[client.ObjectKey]alertmanagerPush
}

type alertmanagerPush struct {
	location    openslov1.AlertmanagerLocation
	fingerprint string
	at          time.Time
}

// +kubebuilder:rbac:groups=openslo.com,resources=datasources,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=openslo.com,resources=datasources/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=openslo.com,resources=slos;alertpolicies;alertconditions;alertnotificationtargets,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch

func (r *TenantAlertmanagerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ds := &openslov1.Datasource{}
	if err := r.Get(ctx, req.NamespacedName, ds); err != nil {
		delete(r.pushes, req.NamespacedName)
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ds.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, ds)
	}
	if !managesAlertmanager(ds) {
		return ctrl.Result{}, r.stopManaging(ctx, ds)
	}

	backendType, err := backend.Parse(ds.Spec.Type)
	if err != nil || !backendType.SupportsMagicAlerting() {
		return ctrl.Result{}, r.report(ctx, ds, metav1.ConditionFalse, "Unsupported",
			fmt.Sprintf("%q datasources have no Alertmanager configuration API", ds.Spec.Type))
	}

	owner, err := tenantOwner(ctx, r.Client, &ds.Spec.ConnectionDetails)
	if err != nil {
		return ctrl.Result{}, err
	}
	if owner != nil && client.ObjectKeyFromObject(owner) != req.NamespacedName {
		return ctrl.Result{}, r.report(ctx, ds, metav1.ConditionFalse, "AlreadyManaged",
			fmt.Sprintf("the tenant's Alertmanager configuration is managed by Datasource %s/%s", owner.Namespace, owner.Name))
	}

	input, problems, err := r.collect(ctx, ds)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Every alert without a working route ends up at the default targets, so
	// without them it is safer to leave the tenant's configuration alone.
	if len(input.Default) == 0 {
		return ctrl.Result{}, r.report(ctx, ds, metav1.ConditionFalse, "NoDefaultTarget",
			"nothing was written, because no default target works: "+strings.Join(problems, "; "))
	}

	next, err := r.push(ctx, ds, input)
	if err != nil {
		if reportErr := r.report(ctx, ds, metav1.ConditionFalse, "PushFailed", err.Error()); reportErr != nil {
			ctrllog.FromContext(ctx).Error(reportErr, "Failed to update the Datasource status")
		}
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if len(problems) > 0 {
		return ctrl.Result{RequeueAfter: next}, r.report(ctx, ds, metav1.ConditionFalse, "Incomplete",
			"alerts of these use the default targets: "+strings.Join(problems, "; "))
	}
	return ctrl.Result{RequeueAfter: next}, r.report(ctx, ds, metav1.ConditionTrue, "Pushed",
		fmt.Sprintf("the configuration routes %d SLOs", countSLOs(input.Routes)))
}

// push writes the configuration if it changed or is due, and moves it when the
// Datasource points at another tenant.
func (r *TenantAlertmanagerReconciler) push(ctx context.Context, ds *openslov1.Datasource, input alertmanager.Input) (time.Duration, error) {
	content, err := alertmanager.Build(input)
	if err != nil {
		return 0, err
	}

	key := client.ObjectKeyFromObject(ds)
	location := alertmanagerLocation(&ds.Spec.ConnectionDetails)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(content))
	last := r.pushes[key]
	if last.location == location && last.fingerprint == fingerprint {
		if remaining := r.ResyncPeriod - time.Since(last.at); remaining > 0 {
			return remaining, nil
		}
	}

	if controllerutil.AddFinalizer(ds, tenantAlertmanagerFinalizer) {
		if err := r.Update(ctx, ds); err != nil {
			return 0, err
		}
	}
	mimirClient, err := newMimirClient(location.Address, location.TargetTenant)
	if err != nil {
		return 0, err
	}
	if err := mimirClient.CreateAlertmanagerConfig(ctx, string(content), nil); err != nil {
		return 0, err
	}
	if r.pushes == nil {
		r.pushes = map[client.ObjectKey]alertmanagerPush{}
	}
	r.pushes[key] = alertmanagerPush{location: location, fingerprint: fingerprint, at: time.Now()}
	if last.fingerprint != fingerprint {
		r.Recorder.Event(ds, "Normal", "AlertmanagerConfigPushed", "Wrote the tenant's Alertmanager configuration")
	}

	if previous := ds.Status.Alertmanager; previous != nil && *previous != location {
		if err := r.remove(ctx, *previous); err != nil {
			return 0, fmt.Errorf("the configuration was written to the new tenant, but not removed from the old one: %w", err)
		}
		// Both addresses may lead to the same Mimir, in which case the removal took
		// the new configuration with it.
		if err := mimirClient.CreateAlertmanagerConfig(ctx, string(content), nil); err != nil {
			return 0, err
		}
	}
	return r.ResyncPeriod, r.updateStatus(ctx, ds, func(status *openslov1.DatasourceStatus) {
		status.Alertmanager = &location
	})
}

// release removes the configuration of a deleted Datasource. If another one
// manages the tenant by now, the configuration is no longer ours to remove.
func (r *TenantAlertmanagerReconciler) release(ctx context.Context, ds *openslov1.Datasource) error {
	delete(r.pushes, client.ObjectKeyFromObject(ds))
	if !controllerutil.ContainsFinalizer(ds, tenantAlertmanagerFinalizer) {
		return nil
	}
	if location := ds.Status.Alertmanager; location != nil {
		if err := r.remove(ctx, *location); err != nil {
			r.Recorder.Event(ds, "Warning", "AlertmanagerConfigDeleteFailed", err.Error())
			return errors.Transient(err, 5*time.Second)
		}
	}
	controllerutil.RemoveFinalizer(ds, tenantAlertmanagerFinalizer)
	return r.Update(ctx, ds)
}

// stopManaging leaves the configuration in Mimir: whoever turned management off
// is about to take over, and an empty configuration would drop every alert.
func (r *TenantAlertmanagerReconciler) stopManaging(ctx context.Context, ds *openslov1.Datasource) error {
	delete(r.pushes, client.ObjectKeyFromObject(ds))
	if controllerutil.RemoveFinalizer(ds, tenantAlertmanagerFinalizer) {
		if err := r.Update(ctx, ds); err != nil {
			return err
		}
	}
	return r.updateStatus(ctx, ds, func(status *openslov1.DatasourceStatus) {
		status.Alertmanager = nil
		meta.RemoveStatusCondition(&status.Conditions, alertmanagerCondition)
	})
}

func (r *TenantAlertmanagerReconciler) remove(ctx context.Context, location openslov1.AlertmanagerLocation) error {
	details := &oskov1alpha1.ConnectionDetails{Address: location.Address, TargetTenant: location.TargetTenant}
	owner, err := tenantOwner(ctx, r.Client, details)
	if err != nil || owner != nil {
		return err
	}
	return deleteAlertmanagerConfigAPI(ctx, details)
}

func (r *TenantAlertmanagerReconciler) report(ctx context.Context, ds *openslov1.Datasource, status metav1.ConditionStatus, reason, message string) error {
	if len(message) > 1024 {
		message = message[:1021] + "..."
	}
	known := meta.FindStatusCondition(ds.Status.Conditions, alertmanagerCondition)
	if status == metav1.ConditionFalse && (known == nil || known.Reason != reason || known.Message != message) {
		r.Recorder.Event(ds, "Warning", reason, message)
	}
	return r.updateStatus(ctx, ds, func(s *openslov1.DatasourceStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{Type: alertmanagerCondition, Status: status, Reason: reason, Message: message})
	})
}

func (r *TenantAlertmanagerReconciler) updateStatus(ctx context.Context, ds *openslov1.Datasource, mutate func(*openslov1.DatasourceStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &openslov1.Datasource{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(ds), current); err != nil {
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

// collect gathers the routing of every SLO in the tenant. What cannot be resolved
// is returned as a problem instead of an error, so that one broken policy does
// not hold up the others.
func (r *TenantAlertmanagerReconciler) collect(ctx context.Context, ds *openslov1.Datasource) (alertmanager.Input, []string, error) {
	input := alertmanager.Input{}
	var problems []string

	for _, name := range ds.Spec.Alerting.DefaultTargetRefs {
		receiver, err := r.referencedTarget(ctx, ds.Namespace, name)
		if err := sortProblem(err, &problems, "default target"); err != nil {
			return input, nil, err
		}
		if err == nil {
			input.Default = append(input.Default, *receiver)
		}
	}

	datasources := &openslov1.DatasourceList{}
	if err := r.List(ctx, datasources); err != nil {
		return input, nil, err
	}
	inTenant := map[client.ObjectKey]bool{}
	for i := range datasources.Items {
		if sameTenant(&datasources.Items[i].Spec.ConnectionDetails, &ds.Spec.ConnectionDetails) {
			inTenant[client.ObjectKeyFromObject(&datasources.Items[i])] = true
		}
	}

	slos := &openslov1.SLOList{}
	if err := r.List(ctx, slos); err != nil {
		return input, nil, err
	}
	slices.SortFunc(slos.Items, func(a, b openslov1.SLO) int {
		return slices.Compare([]string{a.Namespace, a.Name}, []string{b.Namespace, b.Name})
	})
	for i := range slos.Items {
		slo := &slos.Items[i]
		if slo.Annotations["osko.dev/magicAlerting"] != "true" || !slo.DeletionTimestamp.IsZero() ||
			!inTenant[client.ObjectKey{Namespace: slo.Namespace, Name: slo.Annotations["osko.dev/datasourceRef"]}] {
			continue
		}
		input.Severities = append(input.Severities, helpers.AlertSeverities(slo))
		input.GroupLabels = append(input.GroupLabels, helpers.GroupByLabels(slo)...)
		for j := range slo.Spec.AlertPolicies {
			if err := r.addPolicy(ctx, slo, j, &input, &problems); err != nil {
				return input, nil, err
			}
		}
	}
	return input, problems, nil
}

func (r *TenantAlertmanagerReconciler) addPolicy(ctx context.Context, slo *openslov1.SLO, index int, input *alertmanager.Input, problems *[]string) error {
	entry := &slo.Spec.AlertPolicies[index]
	where := fmt.Sprintf("SLO %s/%s", slo.Namespace, slo.Name)
	spec, name := entry.Spec, fmt.Sprintf("%s.%d", slo.Name, index)
	if entry.AlertPolicyRef != nil {
		policy := &openslov1.AlertPolicy{}
		err := r.Get(ctx, client.ObjectKey{Namespace: slo.Namespace, Name: *entry.AlertPolicyRef}, policy)
		if missing := missingObject(err, "AlertPolicy", *entry.AlertPolicyRef); missing != nil || err != nil {
			return sortProblem(firstError(missing, err), problems, where)
		}
		spec, name = &policy.Spec, policy.Name
	}
	if spec == nil {
		return nil
	}

	severities, err := r.severities(ctx, slo, spec)
	if err != nil {
		return sortProblem(err, problems, where)
	}
	for i := range spec.NotificationTargets {
		target := &spec.NotificationTargets[i]
		var receiver *alertmanager.Receiver
		if target.TargetRef != nil {
			receiver, err = r.referencedTarget(ctx, slo.Namespace, *target.TargetRef)
		} else {
			receiver, err = r.receiver(ctx, slo.Namespace, fmt.Sprintf("inline.%s.%d", name, i), target.Spec)
		}
		if err != nil {
			if err := sortProblem(err, problems, where); err != nil {
				return err
			}
			continue
		}
		input.Receivers = append(input.Receivers, *receiver)
		input.Routes = append(input.Routes, alertmanager.Route{
			Namespace: slo.Namespace, SLO: slo.Name, Receiver: receiver.Name, Severities: severities,
		})
	}
	return nil
}

// severities resolves the conditions of a policy to severity labels. "page" and
// "ticket" select two tiers each; anything else is taken as the label itself. A
// policy without conditions applies to every severity.
func (r *TenantAlertmanagerReconciler) severities(ctx context.Context, slo *openslov1.SLO, spec *openslov1.AlertPolicySpec) ([]string, error) {
	labels := helpers.AlertSeverities(slo)
	var out []string
	for i := range spec.Conditions {
		condition := spec.Conditions[i].Spec
		if ref := spec.Conditions[i].ConditionRef; ref != nil {
			object := &openslov1.AlertCondition{}
			err := r.Get(ctx, client.ObjectKey{Namespace: slo.Namespace, Name: *ref}, object)
			if err := firstError(missingObject(err, "AlertCondition", *ref), err); err != nil {
				return nil, err
			}
			condition = &object.Spec
		}
		if condition == nil || condition.Severity == "" {
			return nil, nil
		}
		switch strings.ToLower(condition.Severity) {
		case "page":
			out = append(out, labels[config.PageCritical], labels[config.PageHigh])
		case "ticket":
			out = append(out, labels[config.TicketHigh], labels[config.TicketMedium])
		default:
			out = append(out, condition.Severity)
		}
	}
	return out, nil
}

func (r *TenantAlertmanagerReconciler) referencedTarget(ctx context.Context, namespace, name string) (*alertmanager.Receiver, error) {
	target := &openslov1.AlertNotificationTarget{}
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, target)
	if err := firstError(missingObject(err, "AlertNotificationTarget", name), err); err != nil {
		return nil, err
	}
	return r.receiver(ctx, namespace, name, &target.Spec)
}

// receiver reads the credentials from the namespace the target is used in. They
// are sent to the address of the Datasource in that same namespace, because only
// SLOs with the same address and tenant are collected.
func (r *TenantAlertmanagerReconciler) receiver(ctx context.Context, namespace, name string, spec *openslov1.AlertNotificationTargetSpec) (*alertmanager.Receiver, error) {
	if spec == nil || spec.PagerDuty == nil {
		return nil, unresolvedError(fmt.Sprintf("target %q has no pagerduty settings", name))
	}
	ref := spec.PagerDuty.RoutingKeySecretRef
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, secret)
	if err := firstError(missingObject(err, "Secret", ref.Name), err); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(string(secret.Data[ref.Key]))
	if key == "" {
		return nil, unresolvedError(fmt.Sprintf("Secret %q has no key %q", ref.Name, ref.Key))
	}
	return &alertmanager.Receiver{Name: namespace + "/" + name, PagerDutyRoutingKey: key}, nil
}

// unresolvedError is a mistake in the user's objects, as opposed to a failure to
// read them.
type unresolvedError string

func (e unresolvedError) Error() string { return string(e) }

func missingObject(err error, kind, name string) error {
	if apierrors.IsNotFound(err) {
		return unresolvedError(fmt.Sprintf("%s %q not found", kind, name))
	}
	return nil
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// sortProblem records an unresolvedError and returns any other error.
func sortProblem(err error, problems *[]string, where string) error {
	if unresolved, ok := err.(unresolvedError); ok {
		*problems = append(*problems, where+": "+unresolved.Error())
		return nil
	}
	return err
}

func countSLOs(routes []alertmanager.Route) int {
	slos := map[string]bool{}
	for _, route := range routes {
		slos[route.Namespace+"/"+route.SLO] = true
	}
	return len(slos)
}

func managesAlertmanager(ds *openslov1.Datasource) bool {
	return ds.Spec.Alerting != nil && ds.Spec.Alerting.Managed
}

func alertmanagerLocation(details *oskov1alpha1.ConnectionDetails) openslov1.AlertmanagerLocation {
	return openslov1.AlertmanagerLocation{Address: strings.TrimRight(details.Address, "/"), TargetTenant: details.TargetTenant}
}

func sameTenant(a, b *oskov1alpha1.ConnectionDetails) bool {
	return alertmanagerLocation(a) == alertmanagerLocation(b)
}

// tenantOwner returns the Datasource that manages a tenant's Alertmanager
// configuration, or nil. If several claim it, the one that already wrote the
// configuration keeps it, and otherwise the oldest wins.
func tenantOwner(ctx context.Context, c client.Client, details *oskov1alpha1.ConnectionDetails) (*openslov1.Datasource, error) {
	datasources := &openslov1.DatasourceList{}
	if err := c.List(ctx, datasources); err != nil {
		return nil, err
	}
	location := alertmanagerLocation(details)
	wrote := func(ds *openslov1.Datasource) bool {
		return ds.Status.Alertmanager != nil && *ds.Status.Alertmanager == location
	}

	var owner *openslov1.Datasource
	for i := range datasources.Items {
		ds := &datasources.Items[i]
		if !managesAlertmanager(ds) || !ds.DeletionTimestamp.IsZero() || !sameTenant(&ds.Spec.ConnectionDetails, details) {
			continue
		}
		if owner == nil || (wrote(ds) && !wrote(owner)) || (wrote(ds) == wrote(owner) && olderThan(ds, owner)) {
			owner = ds
		}
	}
	return owner, nil
}

func olderThan(a, b client.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	return a.GetNamespace()+"/"+a.GetName() < b.GetNamespace()+"/"+b.GetName()
}

// managingDatasources maps any object to every Datasource that manages an
// Alertmanager configuration. There are few of them, and an unchanged
// configuration is not written again.
func (r *TenantAlertmanagerReconciler) managingDatasources(ctx context.Context, _ client.Object) []reconcile.Request {
	datasources := &openslov1.DatasourceList{}
	if err := r.List(ctx, datasources); err != nil {
		ctrllog.FromContext(ctx).Error(err, "Failed to list Datasources")
		return nil
	}
	var requests []reconcile.Request
	for i := range datasources.Items {
		if managesAlertmanager(&datasources.Items[i]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&datasources.Items[i])})
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *TenantAlertmanagerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toManagers := handler.EnqueueRequestsFromMapFunc(r.managingDatasources)
	changed := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenantalertmanager").
		For(&openslov1.Datasource{}, changed).
		Watches(&openslov1.Datasource{}, toManagers, changed).
		Watches(&openslov1.SLO{}, toManagers, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&openslov1.AlertPolicy{}, toManagers, changed).
		Watches(&openslov1.AlertCondition{}, toManagers, changed).
		Watches(&openslov1.AlertNotificationTarget{}, toManagers, changed).
		Watches(&corev1.Secret{}, toManagers, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		// One at a time, so that two Datasources never write one tenant at once.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
