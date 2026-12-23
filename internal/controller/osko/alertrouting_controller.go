package osko

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openslov1 "github.com/oskoperator/osko/api/openslo/v1"
	"github.com/oskoperator/osko/internal/alertmanager"
	"github.com/oskoperator/osko/internal/backend"
	"github.com/oskoperator/osko/internal/config"
	"github.com/oskoperator/osko/internal/helpers"
)

// The annotations of an AlertNotificationTarget. OpenSLO keeps such details out
// of its own fields.
const (
	// secretRefAnnotation names the credentials, as <Secret>/<key>.
	secretRefAnnotation = "osko.dev/secretRef"
	channelAnnotation   = "osko.dev/channel"
	// receiverRefAnnotation names an existing receiver instead, as
	// <AlertmanagerConfig>/<receiver>.
	receiverRefAnnotation = "osko.dev/receiverRef"
)

// policiesAppliedCondition says on an SLO whether its alert policies took effect.
const policiesAppliedCondition = "AlertPoliciesApplied"

// AlertRoutingReconciler turns the alert policies of an SLO into an
// AlertmanagerConfig of Prometheus Operator with the name of the SLO.
type AlertRoutingReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=alertmanagerconfigs,verbs=get;list;watch;create;update;patch;delete

func (r *AlertRoutingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	slo := &openslov1.SLO{}
	if err := r.Get(ctx, req.NamespacedName, slo); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !slo.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	routing := &sloRouting{Client: r.Client, slo: slo}
	if slo.Annotations[magicAlertingAnnotation] == "true" {
		if err := routing.resolve(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := routing.problem(r.apply(ctx, slo, routing.receivers)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.report(ctx, slo, routing)
}

// apply writes the AlertmanagerConfig, or deletes it if nothing is left to route.
func (r *AlertRoutingReconciler) apply(ctx context.Context, slo *openslov1.SLO, receivers []alertmanager.SLOReceiver) error {
	existing := prometheusAlertmanagerConfig()
	err := r.Get(ctx, client.ObjectKeyFromObject(slo), existing)
	if meta.IsNoMatchError(err) {
		if len(receivers) == 0 {
			return nil
		}
		return errNoAlertmanagerConfigCRD
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	found := err == nil
	owned := found && metav1.IsControlledBy(existing, slo)

	if len(receivers) == 0 {
		if !owned {
			return nil
		}
		return client.IgnoreNotFound(r.Delete(ctx, existing))
	}
	if found && !owned {
		return alertmanager.InvalidError(fmt.Sprintf(
			"AlertmanagerConfig %q exists and does not belong to this SLO, so OSKO does not overwrite it", slo.Name))
	}

	spec, err := alertmanager.SLO{
		Namespace: slo.Namespace, Name: slo.Name, Receivers: receivers,
		Severities: helpers.AlertSeverities(slo), GroupLabels: helpers.GroupByLabels(slo),
	}.Spec()
	if err != nil {
		return err
	}
	desired := existing.DeepCopy()
	desired.SetNamespace(slo.Namespace)
	desired.SetName(slo.Name)
	desired.SetLabels(helpers.OwnedLabels(slo))
	desired.Object["spec"] = spec
	if err := controllerutil.SetControllerReference(slo, desired, r.Scheme); err != nil {
		return err
	}
	if !found {
		return r.Create(ctx, desired)
	}
	if equality.Semantic.DeepEqual(existing, desired) {
		return nil
	}
	return r.Update(ctx, desired)
}

// report says on the SLO whether its policies took effect.
func (r *AlertRoutingReconciler) report(ctx context.Context, slo *openslov1.SLO, routing *sloRouting) error {
	condition := metav1.Condition{
		Type: policiesAppliedCondition, Status: metav1.ConditionTrue, Reason: "Applied",
		Message: "the alerts follow the alert policies",
	}
	switch {
	case len(slo.Spec.AlertPolicies) > 0 && slo.Annotations[magicAlertingAnnotation] != "true":
		condition.Status, condition.Reason = metav1.ConditionFalse, "NoAlerts"
		condition.Message = fmt.Sprintf("OSKO creates alerts only with the annotation %s: \"true\"", magicAlertingAnnotation)
	case len(routing.problems) > 0:
		condition.Status, condition.Reason = metav1.ConditionFalse, "Incomplete"
		condition.Message = "these routes are missing: " + strings.Join(routing.problems, "; ")
	case len(routing.ignored) > 0:
		condition.Status, condition.Reason = metav1.ConditionFalse, "SettingsIgnored"
		condition.Message = "OSKO does not act on these settings: " + strings.Join(routing.ignored, "; ")
	}
	condition.Message = truncate(condition.Message)

	known := meta.FindStatusCondition(slo.Status.Conditions, policiesAppliedCondition)
	if condition.Reason == "Incomplete" && (known == nil || known.Message != condition.Message) {
		r.Recorder.Event(slo, "Warning", "AlertPoliciesIncomplete", condition.Message)
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &openslov1.SLO{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(slo), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		var changed bool
		if len(slo.Spec.AlertPolicies) == 0 {
			changed = meta.RemoveStatusCondition(&current.Status.Conditions, policiesAppliedCondition)
		} else {
			changed = meta.SetStatusCondition(&current.Status.Conditions, condition)
		}
		if !changed {
			return nil
		}
		return r.Status().Update(ctx, current)
	})
}

// sloRouting resolves the alert policies of one SLO. Everything is looked up in
// the namespace of the SLO, so that nobody can use credentials of another one.
type sloRouting struct {
	client.Client
	slo       *openslov1.SLO
	forMimir  bool
	receivers []alertmanager.SLOReceiver
	// problems are routes left out because of a mistake in the user's objects.
	problems []string
	// ignored are valid OpenSLO settings that OSKO does not act on.
	ignored []string
}

// problem records a mistake of the user, so that it does not hold up the other
// targets, and returns any other error.
func (s *sloRouting) problem(err error) error {
	var invalid alertmanager.InvalidError
	if stderrors.As(err, &invalid) {
		s.problems = append(s.problems, invalid.Error())
		return nil
	}
	return err
}

func (s *sloRouting) get(ctx context.Context, kind, name string, into client.Object) error {
	return missing(s.Get(ctx, client.ObjectKey{Namespace: s.slo.Namespace, Name: name}, into), kind, name)
}

func (s *sloRouting) resolve(ctx context.Context) error {
	ds := &openslov1.Datasource{}
	err := s.Get(ctx, client.ObjectKey{Namespace: s.slo.Namespace, Name: s.slo.Annotations[datasourceRefAnnotation]}, ds)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if err == nil {
		backendType, err := backend.Parse(ds.Spec.Type)
		s.forMimir = err == nil && backendType.SupportsMagicAlerting()
	}
	for i := range s.slo.Spec.AlertPolicies {
		if err := s.problem(s.policy(ctx, &s.slo.Spec.AlertPolicies[i], i)); err != nil {
			return err
		}
	}
	return nil
}

func (s *sloRouting) policy(ctx context.Context, entry *openslov1.SLOAlertPolicy, index int) error {
	spec, name := entry.Spec, entry.Metadata.Name
	if ref := entry.AlertPolicyRef; ref != nil {
		policy := &openslov1.AlertPolicy{}
		if err := s.get(ctx, "AlertPolicy", *ref, policy); err != nil {
			return err
		}
		spec, name = &policy.Spec, *ref
	}
	if spec == nil {
		return nil
	}
	if spec.AlertWhenNoData {
		s.ignored = append(s.ignored, fmt.Sprintf("policy %q: alertWhenNoData", name))
	}
	severities, err := s.severities(ctx, spec, name)
	if err != nil {
		return err
	}
	for i := range spec.NotificationTargets {
		receiver, err := s.target(ctx, &spec.NotificationTargets[i], fmt.Sprintf("policy-%d-target-%d", index, i))
		if err != nil {
			if err := s.problem(err); err != nil {
				return err
			}
			continue
		}
		s.receivers = append(s.receivers, alertmanager.SLOReceiver{Receiver: receiver, Severities: severities})
	}
	return nil
}

// severities resolves the conditions of a policy to severity labels. "page" and
// "ticket" select two tiers each; anything else is taken as the label itself. A
// policy without conditions applies to every severity.
func (s *sloRouting) severities(ctx context.Context, spec *openslov1.AlertPolicySpec, policy string) ([]string, error) {
	labels := helpers.AlertSeverities(s.slo)
	var out []string
	for i := range spec.Conditions {
		condition := spec.Conditions[i].Spec
		if ref := spec.Conditions[i].ConditionRef; ref != nil {
			object := &openslov1.AlertCondition{}
			if err := s.get(ctx, "AlertCondition", *ref, object); err != nil {
				return nil, err
			}
			condition = &object.Spec
		}
		if condition == nil {
			return nil, nil
		}
		if condition.Condition != (openslov1.ConditionSpec{}) {
			s.ignored = append(s.ignored, fmt.Sprintf("policy %q: the threshold and windows of its condition", policy))
		}
		switch strings.ToLower(condition.Severity) {
		case "":
			return nil, nil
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

// target returns the receiver of a notification target, named after the target.
func (s *sloRouting) target(ctx context.Context, entry *openslov1.AlertPolicyNotificationTarget, fallbackName string) (map[string]any, error) {
	annotations, name := entry.Metadata.Annotations, entry.Metadata.Name
	kind := ""
	if entry.Spec != nil {
		kind = entry.Spec.Target
	}
	if ref := entry.TargetRef; ref != nil {
		target := &openslov1.AlertNotificationTarget{}
		if err := s.get(ctx, "AlertNotificationTarget", *ref, target); err != nil {
			return nil, err
		}
		annotations, name, kind = target.Annotations, *ref, target.Spec.Target
	}
	if name == "" {
		name = fallbackName
	}

	receiver, err := s.receiver(ctx, name, kind, annotations)
	if err != nil {
		return nil, err
	}
	for _, other := range s.receivers {
		if other.Receiver["name"] == name && !reflect.DeepEqual(other.Receiver, receiver) {
			return nil, alertmanager.InvalidError(fmt.Sprintf("two different AlertNotificationTargets are named %q", name))
		}
	}
	return receiver, s.usable(ctx, receiver)
}

func (s *sloRouting) receiver(ctx context.Context, name, kind string, annotations map[string]string) (map[string]any, error) {
	if object, receiverName, ok := strings.Cut(annotations[receiverRefAnnotation], "/"); ok {
		source := prometheusAlertmanagerConfig()
		err := s.get(ctx, "AlertmanagerConfig", object, source)
		if meta.IsNoMatchError(err) {
			return nil, errNoAlertmanagerConfigCRD
		}
		if err != nil {
			return nil, err
		}
		parsed, err := parseConfig(ctx, s.Client, source)
		if err != nil {
			return nil, err
		}
		receiver, err := parsed.Raw(receiverName)
		if err != nil {
			return nil, err
		}
		receiver["name"] = name
		return receiver, nil
	}

	secret, key, ok := strings.Cut(annotations[secretRefAnnotation], "/")
	if !ok {
		return nil, alertmanager.InvalidError(fmt.Sprintf(
			"AlertNotificationTarget %q needs a %s annotation, as <Secret>/<key>, or a %s annotation, as <AlertmanagerConfig>/<receiver>",
			name, secretRefAnnotation, receiverRefAnnotation))
	}
	if _, err := secretValue(ctx, s.Client, s.slo.Namespace, secret, key); err != nil {
		return nil, err
	}
	return alertmanager.Target{
		Name: name, Kind: kind, SecretName: secret, SecretKey: key, Channel: annotations[channelAnnotation],
	}.Receiver(helpers.AlertSeverities(s.slo))
}

// usable checks a receiver on its own, so that a broken one does not take the
// others of the SLO with it. Only Mimir gets its configuration from OSKO;
// Prometheus Operator supports receivers that OSKO does not.
func (s *sloRouting) usable(ctx context.Context, receiver map[string]any) error {
	if !s.forMimir {
		return nil
	}
	spec, err := alertmanager.SLO{
		Namespace: s.slo.Namespace, Name: s.slo.Name, Severities: helpers.AlertSeverities(s.slo),
		Receivers: []alertmanager.SLOReceiver{{Receiver: receiver}},
	}.Spec()
	if err != nil {
		return err
	}
	object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	object.SetNamespace(s.slo.Namespace)
	object.SetName(s.slo.Name)
	parsed, err := parseConfig(ctx, s.Client, object)
	if err != nil {
		return err
	}
	return parsed.Check()
}

// slosWithPolicies returns the SLOs that an object of their namespace can affect.
func (r *AlertRoutingReconciler) slosWithPolicies(ctx context.Context, changed client.Object) []reconcile.Request {
	slos := &openslov1.SLOList{}
	if err := r.List(ctx, slos, client.InNamespace(changed.GetNamespace())); err != nil {
		ctrllog.FromContext(ctx).Error(err, "Failed to list SLOs", "namespace", changed.GetNamespace())
		return nil
	}
	var requests []reconcile.Request
	for i := range slos.Items {
		if len(slos.Items[i].Spec.AlertPolicies) > 0 {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&slos.Items[i])})
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *AlertRoutingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	changed := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	specOrMetadata := builder.WithPredicates(predicate.Or(
		predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.LabelChangedPredicate{}))
	related := handler.EnqueueRequestsFromMapFunc(r.slosWithPolicies)

	b := ctrl.NewControllerManagedBy(mgr).
		Named("alertrouting").
		For(&openslov1.SLO{}, specOrMetadata).
		Watches(&openslov1.AlertPolicy{}, related, changed).
		Watches(&openslov1.AlertCondition{}, related, changed).
		Watches(&openslov1.AlertNotificationTarget{}, related, specOrMetadata).
		Watches(&openslov1.Datasource{}, related, changed).
		Watches(&corev1.Secret{}, related, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}))

	installed, err := alertmanagerConfigInstalled(mgr)
	if err != nil {
		return err
	}
	if installed {
		b = b.Owns(prometheusAlertmanagerConfig()).Watches(prometheusAlertmanagerConfig(), related, specOrMetadata)
	}
	return b.Complete(r)
}
