package osko

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	mimirclient "github.com/grafana/mimir/pkg/mimirtool/client"
	"github.com/grafana/mimir/pkg/mimirtool/rules/rwrulefmt"
	"github.com/oskoperator/osko/internal/errors"
	"github.com/oskoperator/osko/internal/helpers"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/rulefmt"
	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	oskov1alpha1 "github.com/oskoperator/osko/api/osko/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MimirRuleReconciler reconciles a MimirRule object
type MimirRuleReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// RequeueAfterPeriod is how often unchanged rule groups are written again, which
	// restores groups that were changed or deleted in Mimir directly.
	RequeueAfterPeriod time.Duration

	// pushes maps a PushedRuleGroup to its last pushRecord. It is kept in memory on
	// purpose: a restart pushes everything once and so repairs any drift.
	pushes sync.Map
}

type pushRecord struct {
	fingerprint string
	at          time.Time
}

const (
	mimirRuleNamespace = "osko"
	mimirRuleFinalizer = "finalizer.osko.dev/mimir"

	// staleRetryPeriod is how soon to retry removing a group that is no longer wanted.
	staleRetryPeriod = time.Minute
)

// +kubebuilder:rbac:groups=osko.dev,resources=mimirrules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=osko.dev,resources=mimirrules/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=osko.dev,resources=mimirrules/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

func (r *MimirRuleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	mimirRule := &oskov1alpha1.MimirRule{}
	if err := r.Get(ctx, req.NamespacedName, mimirRule); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("MimirRule resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get MimirRule")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if !mimirRule.GetDeletionTimestamp().IsZero() {
		return r.reconcileDelete(ctx, mimirRule)
	}

	prometheusRule := &monitoringv1.PrometheusRule{}
	if err := r.Get(ctx, req.NamespacedName, prometheusRule); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("PrometheusRule not found, waiting for the SLO controller to create it")
			return ctrl.Result{RequeueAfter: r.RequeueAfterPeriod}, nil
		}
		log.Error(err, "Failed to get PrometheusRule")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	connection := mimirRule.Spec.ConnectionDetails
	groups, err := helpers.NewMimirRuleGroups(prometheusRule, &connection)
	if err != nil {
		log.Error(err, "Failed to convert MimirRuleGroup")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if controllerutil.AddFinalizer(mimirRule, mimirRuleFinalizer) {
		if err := r.Update(ctx, mimirRule); err != nil {
			log.Error(err, "Failed to add the finalizer to the MimirRule")
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}

	previous := pushedGroups(mimirRule)
	desired := make([]oskov1alpha1.PushedRuleGroup, 0, len(groups))
	for _, group := range groups {
		desired = append(desired, pushedGroup(group.Name, &connection))
	}
	recorded := slices.Clone(previous)
	for _, group := range desired {
		if !slices.Contains(recorded, group) {
			recorded = append(recorded, group)
		}
	}

	// Recorded before pushing: a crash or a rejected group must never leave rules
	// in Mimir that cleanup does not know about.
	if err := r.updateStatus(ctx, req.NamespacedName, func(status *oskov1alpha1.MimirRuleStatus) {
		status.PushedGroups = recorded
	}); err != nil {
		log.Error(err, "Failed to record the groups about to be pushed")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	mimirClient, err := newMimirClient(connection.Address, connection.TargetTenant)
	if err != nil {
		log.Error(err, "Failed to create MimirClient")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}
	nextPush, err := r.pushGroups(ctx, mimirRule, mimirClient, groups)
	if err != nil {
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if err := r.updateStatus(ctx, req.NamespacedName, func(status *oskov1alpha1.MimirRuleStatus) {
		status.Ready = "True"
	}); err != nil {
		log.Error(err, "Failed to mark MimirRule ready")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	stale := slices.DeleteFunc(slices.Clone(previous), func(group oskov1alpha1.PushedRuleGroup) bool {
		return slices.Contains(desired, group)
	})
	undeleted := r.deleteStaleGroups(ctx, mimirRule, stale)
	if len(undeleted) < len(stale) {
		// The old and new address of a moved group may lead to the same Mimir, in
		// which case the deletion took the group that was just pushed with it.
		if nextPush, err = r.pushGroups(ctx, mimirRule, mimirClient, groups); err != nil {
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}
	if len(undeleted) > 0 {
		nextPush = min(nextPush, staleRetryPeriod)
	}
	if err := r.updateStatus(ctx, req.NamespacedName, func(status *oskov1alpha1.MimirRuleStatus) {
		status.PushedGroups = append(slices.Clone(desired), undeleted...)
	}); err != nil {
		log.Error(err, "Failed to update MimirRule status")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	if reflect.DeepEqual(mimirRule.Spec.Groups, groups) {
		log.V(1).Info("MimirRule is up to date")
		return ctrl.Result{RequeueAfter: nextPush}, nil
	}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, req.NamespacedName, mimirRule); err != nil {
			return err
		}
		mimirRule.Labels = prometheusRule.Labels
		mimirRule.Annotations = prometheusRule.Annotations
		mimirRule.Spec.Groups = groups
		return r.Update(ctx, mimirRule)
	}); err != nil {
		log.Error(err, "Failed to update MimirRule")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}

	r.Recorder.Event(mimirRule, "Normal", "MimirRuleUpdated", "MimirRule updated successfully")
	log.V(1).Info("MimirRule reconciled")
	return ctrl.Result{RequeueAfter: nextPush}, nil
}

// reconcileDelete works from the MimirRule alone: the PrometheusRule and the
// Datasource may already be gone by the time it runs.
func (r *MimirRuleReconciler) reconcileDelete(ctx context.Context, mimirRule *oskov1alpha1.MimirRule) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(mimirRule, mimirRuleFinalizer) {
		return ctrl.Result{}, nil
	}

	for _, group := range pushedGroups(mimirRule) {
		r.pushes.Delete(group)
		if err := deleteMimirRuleGroupAPI(ctx, group); err != nil {
			log.Error(err, "Failed to delete MimirRule from the Mimir API", "group", group.Name)
			r.Recorder.Event(mimirRule, "Warning", "MimirRuleGroupDeleteFailed",
				fmt.Sprintf("Failed to delete rule group %q from Mimir: %v", group.Name, err))
			return ctrl.Result{}, errors.Transient(err, 5*time.Second)
		}
	}

	controllerutil.RemoveFinalizer(mimirRule, mimirRuleFinalizer)
	if err := r.Update(ctx, mimirRule); err != nil {
		log.Error(err, "Failed to remove the finalizer from the MimirRule")
		return ctrl.Result{}, errors.Transient(err, 5*time.Second)
	}
	return ctrl.Result{}, nil
}

// pushGroups writes the groups that changed or are due to be rewritten, and
// returns how long until the next one is due.
func (r *MimirRuleReconciler) pushGroups(ctx context.Context, mimirRule *oskov1alpha1.MimirRule, mimirClient *mimirclient.MimirClient, groups []oskov1alpha1.RuleGroup) (time.Duration, error) {
	nextPush := r.RequeueAfterPeriod
	for i := range groups {
		target := pushedGroup(groups[i].Name, &mimirRule.Spec.ConnectionDetails)
		content, err := fingerprint(&groups[i])
		if err != nil {
			return 0, err
		}
		if remaining := r.untilNextPush(target, content); remaining > 0 {
			nextPush = min(nextPush, remaining)
			continue
		}
		r.pushes.Delete(target)
		if err := createMimirRuleGroupAPI(ctx, mimirClient, &groups[i]); err != nil {
			log := ctrllog.FromContext(ctx)
			log.Error(err, "Failed to create MimirRuleGroup", "group", groups[i].Name)
			if statusErr := r.updateStatus(ctx, client.ObjectKeyFromObject(mimirRule), func(status *oskov1alpha1.MimirRuleStatus) {
				status.Ready = "False"
			}); statusErr != nil {
				log.Error(statusErr, "Failed to mark MimirRule not ready")
			}
			r.Recorder.Event(mimirRule, "Warning", "MimirRuleGroupPushFailed",
				fmt.Sprintf("Failed to push rule group %q to Mimir: %v", groups[i].Name, err))
			return 0, err
		}
		r.pushes.Store(target, pushRecord{fingerprint: content, at: time.Now()})
	}
	return nextPush, nil
}

// deleteStaleGroups removes groups from Mimir and returns the ones it could not.
// One that is unreachable must not hold up the others, nor the rules in use.
func (r *MimirRuleReconciler) deleteStaleGroups(ctx context.Context, mimirRule *oskov1alpha1.MimirRule, groups []oskov1alpha1.PushedRuleGroup) []oskov1alpha1.PushedRuleGroup {
	var failed []oskov1alpha1.PushedRuleGroup
	for _, group := range groups {
		if err := deleteMimirRuleGroupAPI(ctx, group); err != nil {
			ctrllog.FromContext(ctx).Error(err, "Failed to delete a stale rule group", "group", group.Name, "address", group.Address)
			r.Recorder.Event(mimirRule, "Warning", "MimirRuleGroupDeleteFailed",
				fmt.Sprintf("Failed to delete stale rule group %q from %s: %v", group.Name, group.Address, err))
			failed = append(failed, group)
			continue
		}
		r.pushes.Delete(group)
		r.pushes.Delete(pushedGroup(group.Name, &mimirRule.Spec.ConnectionDetails))
	}
	return failed
}

// untilNextPush returns how long a group may stay as it is in Mimir, or zero when
// it has to be pushed now.
func (r *MimirRuleReconciler) untilNextPush(group oskov1alpha1.PushedRuleGroup, content string) time.Duration {
	last, ok := r.pushes.Load(group)
	if !ok {
		return 0
	}
	record := last.(pushRecord)
	if record.fingerprint != content {
		return 0
	}
	return max(0, r.RequeueAfterPeriod-time.Since(record.at))
}

func fingerprint(group *oskov1alpha1.RuleGroup) (string, error) {
	content, err := json.Marshal(group)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(content)), nil
}

func pushedGroup(name string, connection *oskov1alpha1.ConnectionDetails) oskov1alpha1.PushedRuleGroup {
	return oskov1alpha1.PushedRuleGroup{Name: name, Address: strings.TrimRight(connection.Address, "/"), TargetTenant: connection.TargetTenant}
}

// pushedGroups returns the groups this MimirRule may hold in Mimir. Releases up
// to 0.0.22 recorded nothing and pushed names without a namespace. They also
// left "<slo>_alert" behind when magic alerting was turned off, so both names
// are returned for them whatever the spec says now.
func pushedGroups(mimirRule *oskov1alpha1.MimirRule) []oskov1alpha1.PushedRuleGroup {
	if len(mimirRule.Status.PushedGroups) > 0 {
		return mimirRule.Status.PushedGroups
	}
	legacyRecording := mimirRule.Name + "_recording"
	if !slices.ContainsFunc(mimirRule.Spec.Groups, func(group oskov1alpha1.RuleGroup) bool {
		return group.Name == legacyRecording
	}) {
		return nil
	}
	connection := &mimirRule.Spec.ConnectionDetails
	return []oskov1alpha1.PushedRuleGroup{
		pushedGroup(legacyRecording, connection),
		pushedGroup(mimirRule.Name+"_alert", connection),
	}
}

// updateStatus skips the write when nothing changed, because every status write
// wakes this controller again.
func (r *MimirRuleReconciler) updateStatus(ctx context.Context, name types.NamespacedName, mutate func(*oskov1alpha1.MimirRuleStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mimirRule := &oskov1alpha1.MimirRule{}
		if err := r.Get(ctx, name, mimirRule); err != nil {
			return err
		}
		before := mimirRule.Status.DeepCopy()
		mutate(&mimirRule.Status)
		if reflect.DeepEqual(before, &mimirRule.Status) {
			return nil
		}
		return r.Status().Update(ctx, mimirRule)
	})
}

func newMimirClient(address, tenant string) (*mimirclient.MimirClient, error) {
	mClientConfig := helpers.MimirClientConfig{Address: address, TenantId: tenant}
	return mClientConfig.NewMimirClient()
}

func ignoreMimirNotFound(err error) error {
	if stderrors.Is(err, mimirclient.ErrResourceNotFound) {
		return nil
	}
	return err
}

func createMimirRuleGroupAPI(ctx context.Context, mimirClient *mimirclient.MimirClient, rule *oskov1alpha1.RuleGroup) error {
	var mimirRuleNodes []rulefmt.RuleNode
	mimirRuleNode := rulefmt.RuleNode{}
	for _, r := range rule.Rules {
		if r.Alert == "" {
			mimirRuleNode = rulefmt.RuleNode{
				Record: yaml.Node{
					Kind:  8,
					Value: r.Record,
				},
				Alert: yaml.Node{},
				Expr: yaml.Node{
					Kind:  8,
					Value: r.Expr,
				},
				Labels: r.Labels,
			}
		} else {
			var modelDuration model.Duration
			if r.For != nil {
				parsedDuration, err := model.ParseDuration(string(*r.For))
				if err != nil {
					return err
				}
				modelDuration = parsedDuration
			}
			mimirRuleNode = rulefmt.RuleNode{
				Alert: yaml.Node{
					Kind:  8,
					Value: r.Alert,
				},
				Expr: yaml.Node{
					Kind:  8,
					Value: r.Expr,
				},
				For:    modelDuration,
				Labels: r.Labels,
			}
		}
		mimirRuleNodes = append(mimirRuleNodes, mimirRuleNode)
	}

	var interval model.Duration
	if rule.Interval != "" {
		parsed, err := model.ParseDuration(string(rule.Interval))
		if err != nil {
			return err
		}
		interval = parsed
	}

	mimirRule := rwrulefmt.RuleGroup{
		RuleGroup: rulefmt.RuleGroup{
			Name:          rule.Name,
			Interval:      interval,
			Rules:         mimirRuleNodes,
			SourceTenants: rule.SourceTenants,
		},
	}

	return mimirClient.CreateRuleGroup(ctx, mimirRuleNamespace, mimirRule)
}

func deleteMimirRuleGroupAPI(ctx context.Context, group oskov1alpha1.PushedRuleGroup) error {
	mimirClient, err := newMimirClient(group.Address, group.TargetTenant)
	if err != nil {
		return err
	}
	return ignoreMimirNotFound(mimirClient.DeleteRuleGroup(ctx, mimirRuleNamespace, group.Name))
}

// SetupWithManager sets up the controller with the Manager.
func (r *MimirRuleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&oskov1alpha1.MimirRule{}).
		// A MimirRule shares its name with the PrometheusRule it is built from.
		Watches(
			&monitoringv1.PrometheusRule{},
			&handler.EnqueueRequestForObject{},
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Complete(r)
}
