/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	gocontext "context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	kubevirtv1 "kubevirt.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/annotationfilter"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/infracluster"
)

// resumeGracePeriod is how long to stay idle after a pause was lifted, for the
// MachineHealthCheck, paused as well, to re-evaluate the Machine.
const resumeGracePeriod = time.Minute

// restartImpossibleError reports a precondition that retrying cannot fix.
type restartImpossibleError struct {
	reason string
}

func (e *restartImpossibleError) Error() string {
	return e.reason
}

// KubevirtRemediationReconciler reconciles the KubevirtRemediation objects
// created by the MachineHealthCheck controller. It restarts the
// VirtualMachineInstance of an unhealthy Machine, which the KubeVirt VM
// controller recreates with the same disks, and hands the Machine back to its
// owner (OwnerRemediated=False) when restarts do not help or cannot preserve
// the node, as for control plane Machines and VMs without persistent storage.
type KubevirtRemediationReconciler struct {
	client.Client
	InfraCluster        infracluster.InfraCluster
	ExcludedAnnotations annotationfilter.Filter
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=kubevirtremediations,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=kubevirtremediations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=kubevirtmachines,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines/status,verbs=update;patch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;delete

// Reconcile drives one KubevirtRemediation through its phases.
func (r *KubevirtRemediationReconciler) Reconcile(ctx gocontext.Context, req ctrl.Request) (_ ctrl.Result, rerr error) {
	logger := log.FromContext(ctx)

	remediation := &infrav1.KubevirtRemediation{}
	if err := r.Get(ctx, req.NamespacedName, remediation); err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted on recovery, or garbage-collected with the Machine.
			return ctrl.Result{}, r.reconcileRequestGone(ctx, req.NamespacedName)
		}
		return ctrl.Result{}, err
	}
	if r.ExcludedAnnotations.Excludes(remediation) {
		logger.Info("Skipping KubevirtRemediation with excluded annotation")
		return ctrl.Result{}, nil
	}

	machine, err := util.GetOwnerMachine(ctx, r.Client, remediation.ObjectMeta)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The Machine is gone; this object is garbage-collected with it.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, errors.Wrap(err, "failed to get owner Machine")
	}
	if machine == nil {
		// Only hand-made requests lack the owner reference.
		logger.Info("KubevirtRemediation has no owner Machine, ignoring")
		return ctrl.Result{}, nil
	}
	logger = logger.WithValues("machine", machine.Name)

	if !isOwnedBy(remediation, machine) {
		// The name was reused by a new Machine.
		logger.Info("KubevirtRemediation belongs to an earlier Machine of the same name, ignoring")
		return ctrl.Result{}, nil
	}

	if !machine.DeletionTimestamp.IsZero() {
		// Already being replaced.
		return ctrl.Result{}, nil
	}

	if excluded, err := r.excludesKubevirtMachine(ctx, machine); err != nil || excluded {
		if excluded {
			logger.Info("Skipping KubevirtRemediation of a KubevirtMachine with excluded annotation")
		}
		return ctrl.Result{}, err
	}

	cluster, err := util.GetClusterByName(ctx, r.Client, machine.Namespace, machine.Spec.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	if annotations.IsPaused(cluster, remediation) || annotations.HasPaused(machine) {
		// The MachineHealthCheck is paused as well, so nothing re-evaluates
		// the Machine. The watches bring this object back on unpause.
		logger.Info("Cluster, Machine or KubevirtRemediation is paused, skipping remediation")
		return ctrl.Result{}, nil
	}

	patchHelper, err := patch.NewHelper(remediation, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	original := remediation.DeepCopy()
	skipPatch := false
	defer func() {
		if skipPatch {
			return
		}
		if err := patchHelper.Patch(ctx, remediation); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, err})
		}
	}()

	// The MachineHealthCheck ignores such a Machine, as when paused.
	if annotations.HasSkipRemediation(machine) {
		conditions.Set(remediation, metav1.Condition{
			Type:    infrav1.RemediationSkippedCondition,
			Status:  metav1.ConditionTrue,
			Reason:  infrav1.RemediationSkippedReason,
			Message: fmt.Sprintf("Machine has the %s annotation", clusterv1.MachineSkipRemediationAnnotation),
		})
		logger.Info("Machine has the skip-remediation annotation, skipping remediation")
		return ctrl.Result{}, nil
	}
	if conditions.IsTrue(remediation, infrav1.RemediationSkippedCondition) {
		conditions.Set(remediation, metav1.Condition{
			Type:   infrav1.RemediationSkippedCondition,
			Status: metav1.ConditionFalse,
			Reason: infrav1.RemediationNotSkippedReason,
		})
	}

	if wait := resumeGraceRemaining(cluster, machine, remediation); wait > 0 {
		logger.Info("Waiting out the grace period after a pause, so the Machine's health can be re-evaluated", "wait", wait)
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	if recoveredSince(machine, remediation) {
		// A short-circuited MachineHealthCheck leaves the request behind,
		// which blocks the next remediation of the Machine.
		skipPatch = true
		return ctrl.Result{}, r.retire(ctx, logger, remediation)
	}

	if remediation.Status.Phase == infrav1.PhaseFailed {
		// Handed back: the owner replaces the Machine unless it recovers.
		if conditions.IsTrue(machine, clusterv1.MachineHealthCheckSucceededCondition) {
			skipPatch = true
			return ctrl.Result{}, r.retire(ctx, logger, remediation)
		}
		return ctrl.Result{}, nil
	}

	if util.IsControlPlaneMachine(machine) {
		// Restarts do not guard etcd quorum; the owner's remediation does.
		return ctrl.Result{}, r.handOverToCAPI(ctx, logger, remediation, machine,
			"control plane Machines are remediated by their owner, not restarted")
	}

	strategy := effectiveStrategy(remediation)
	if strategy.Type != infrav1.RebootRemediationType {
		// The CRD enum only admits Reboot.
		return ctrl.Result{}, r.handOverToCAPI(ctx, logger, remediation, machine,
			fmt.Sprintf("unsupported remediation strategy %q", strategy.Type))
	}

	if remediation.Status.Phase == "" {
		remediation.Status.Phase = infrav1.PhaseRunning
	}

	timeout := time.Duration(strategy.TimeoutSeconds) * time.Second

	if remediation.Status.Phase == infrav1.PhaseWaiting {
		// Without a timestamp there is no window to wait for.
		var remaining time.Duration
		if remediation.Status.LastRemediated != nil {
			remaining = time.Until(remediation.Status.LastRemediated.Add(timeout))
		}
		if remaining > 0 {
			// Still inside the boot window.
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}

	if remediation.Status.RetryCount > 0 && conditions.IsTrue(machine, clusterv1.MachineHealthCheckSucceededCondition) {
		// A condition older than the request, as on a hand-made one, is only
		// trusted after the boot window of a restart.
		skipPatch = true
		return ctrl.Result{}, r.retire(ctx, logger, remediation)
	}

	if remediation.Status.Phase == infrav1.PhaseWaiting {
		// Still unhealthy: retry, or hand back once the budget is used up.
		if remediation.Status.RetryCount >= strategy.RetryLimit {
			return ctrl.Result{}, r.handOverToCAPI(ctx, logger, remediation, machine,
				fmt.Sprintf("machine still unhealthy after %d restart(s)", remediation.Status.RetryCount))
		}
		remediation.Status.Phase = infrav1.PhaseRunning
	}

	// Phase Running: issue a restart, or count the one an earlier attempt issued.
	infraClient, vmi, err := r.getVMI(ctx, machine)
	if err != nil {
		var impossible *restartImpossibleError
		if !errors.As(err, &impossible) {
			// Transient: retry rather than replace the Machine.
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.handOverToCAPI(ctx, logger, remediation, machine, impossible.reason)
	}

	if vmi != nil && remediation.Status.TargetVMIUID == "" {
		// Record the target before deleting it, so that a later attempt counts
		// its replacement instead of deleting that too. The optimistic lock
		// keeps a stale copy of this object from restarting again.
		remediation.Status.TargetVMIUID = vmi.UID
		if err := r.Status().Patch(ctx, remediation, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			skipPatch = true
			return ctrl.Result{}, errors.Wrap(err, "failed to record the VirtualMachineInstance to restart")
		}
		if patchHelper, err = patch.NewHelper(remediation, r.Client); err != nil {
			skipPatch = true
			return ctrl.Result{}, err
		}
	}

	restarted := "Restarted VirtualMachineInstance"
	switch {
	case vmi == nil:
		restarted = "VirtualMachineInstance is already gone, counting the restart"
	case vmi.UID != remediation.Status.TargetVMIUID:
		restarted = "VirtualMachineInstance was already replaced, counting the restart"
	default:
		// The restart subresource is not reachable through controller-runtime.
		err := infraClient.Delete(ctx, vmi, client.Preconditions{UID: &vmi.UID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return ctrl.Result{}, errors.Wrap(err, "failed to delete VirtualMachineInstance")
		}
	}

	now := metav1.Now()
	remediation.Status.LastRemediated = &now
	remediation.Status.RetryCount++
	remediation.Status.TargetVMIUID = ""
	remediation.Status.Phase = infrav1.PhaseWaiting
	logger.Info(restarted, "retryCount", remediation.Status.RetryCount, "retryLimit", strategy.RetryLimit)

	return ctrl.Result{RequeueAfter: timeout}, nil
}

// getVMI returns the VirtualMachineInstance of the Machine, nil if it is gone,
// and the client of its infra cluster. Deleting the VMI restarts it: under
// runStrategy Always the VM controller recreates it with the same disks. A
// restartImpossibleError means no restart can help.
func (r *KubevirtRemediationReconciler) getVMI(ctx gocontext.Context,
	machine *clusterv1.Machine) (client.Client, *kubevirtv1.VirtualMachineInstance, error) {
	kubevirtMachine := &infrav1.KubevirtMachine{}
	kvmKey := types.NamespacedName{Namespace: machine.Namespace, Name: machine.Spec.InfrastructureRef.Name}
	if err := r.Get(ctx, kvmKey, kubevirtMachine); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, &restartImpossibleError{reason: fmt.Sprintf("KubevirtMachine %s not found", kvmKey)}
		}
		return nil, nil, errors.Wrap(err, "failed to get KubevirtMachine")
	}

	infraClient, infraNamespace, err := r.InfraCluster.GenerateInfraClusterClient(
		kubevirtMachine.Spec.InfraClusterSecretRef, kubevirtMachine.Namespace, ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to generate infra cluster client")
	}

	// Same namespace defaulting as the KubevirtMachine controller.
	vmNamespace := kubevirtMachine.Spec.VirtualMachineTemplate.ObjectMeta.Namespace
	if vmNamespace == "" {
		vmNamespace = infraNamespace
	}
	vmKey := types.NamespacedName{Namespace: vmNamespace, Name: kubevirtMachine.Name}

	vm := &kubevirtv1.VirtualMachine{}
	if err := infraClient.Get(ctx, vmKey, vm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, &restartImpossibleError{reason: fmt.Sprintf("VirtualMachine %s not found", vmKey)}
		}
		return nil, nil, errors.Wrap(err, "failed to get VirtualMachine")
	}

	runStrategy, err := vm.RunStrategy()
	if err != nil {
		// Only happens when both running and runStrategy are set.
		return nil, nil, &restartImpossibleError{reason: fmt.Sprintf("invalid VM run strategy: %v", err)}
	}
	if runStrategy != kubevirtv1.RunStrategyAlways {
		// Only Always recreates a deleted VMI.
		return nil, nil, &restartImpossibleError{
			reason: fmt.Sprintf("VM run strategy is %q, restart requires %q", runStrategy, kubevirtv1.RunStrategyAlways),
		}
	}

	if name, found := findNonPersistentVolume(vm); found {
		// A node booting from a pristine image cannot rejoin.
		return nil, nil, &restartImpossibleError{
			reason: fmt.Sprintf("volume %q does not persist across a restart, restart requires persistent storage", name),
		}
	}

	vmi := &kubevirtv1.VirtualMachineInstance{}
	if err := infraClient.Get(ctx, vmKey, vmi); err != nil {
		if apierrors.IsNotFound(err) {
			return infraClient, nil, nil
		}
		return nil, nil, errors.Wrap(err, "failed to get VirtualMachineInstance")
	}

	return infraClient, vmi, nil
}

// findNonPersistentVolume returns the first containerDisk or ephemeral volume
// of the VM, whose writes a recreated VMI discards.
func findNonPersistentVolume(vm *kubevirtv1.VirtualMachine) (string, bool) {
	if vm.Spec.Template == nil {
		return "", false
	}
	for _, volume := range vm.Spec.Template.Spec.Volumes {
		if volume.ContainerDisk != nil || volume.Ephemeral != nil {
			return volume.Name, true
		}
	}

	return "", false
}

// resumeGraceRemaining returns how much longer to stay idle after a pause or
// skip-remediation was lifted, from the Paused conditions of the Cluster and
// the Machine and the RemediationSkipped condition of the request.
func resumeGraceRemaining(cluster *clusterv1.Cluster, machine *clusterv1.Machine, remediation *infrav1.KubevirtRemediation) time.Duration {
	clusterPaused := conditions.Get(cluster, clusterv1.PausedCondition)
	if annotations.HasPaused(cluster) {
		// The annotation keeps the condition True but pauses neither Machines
		// nor MachineHealthChecks; the Machine's condition covers spec.paused.
		clusterPaused = nil
	}

	return max(
		graceRemaining(clusterPaused),
		graceRemaining(conditions.Get(machine, clusterv1.PausedCondition)),
		graceRemaining(conditions.Get(remediation, infrav1.RemediationSkippedCondition)),
	)
}

func graceRemaining(paused *metav1.Condition) time.Duration {
	if paused == nil {
		return 0
	}
	if paused.Status == metav1.ConditionTrue {
		// Lifted, but not yet reflected in the condition.
		return resumeGracePeriod
	}

	return max(0, resumeGracePeriod-time.Since(paused.LastTransitionTime.Time))
}

// recoveredSince reports whether the Machine passed its health check after the
// request was created. The MachineHealthCheck creates the request before it
// sets the condition to False, so an older True predates the failure.
func recoveredSince(machine *clusterv1.Machine, remediation *infrav1.KubevirtRemediation) bool {
	passed := conditions.Get(machine, clusterv1.MachineHealthCheckSucceededCondition)
	return passed != nil && passed.Status == metav1.ConditionTrue &&
		passed.LastTransitionTime.After(remediation.CreationTimestamp.Time)
}

// handOverToCAPI fails the remediation and sets OwnerRemediated=False on a
// Machine that fails its health check, which has its owner (MachineSet or
// control plane) remediate it.
func (r *KubevirtRemediationReconciler) handOverToCAPI(ctx gocontext.Context, logger logr.Logger,
	remediation *infrav1.KubevirtRemediation, machine *clusterv1.Machine, reason string) error {
	if !conditions.IsFalse(machine, clusterv1.MachineHealthCheckSucceededCondition) {
		// The owner only replaces a Machine that fails its health check. A new
		// request can get here before the MachineHealthCheck patched the
		// condition; the Machine watch brings it back.
		logger.Info("Machine does not fail its health check, not handing it back", "reason", reason)
		return nil
	}

	logger.Info("Handing Machine back to Cluster API for replacement", "reason", reason)

	machineHelper, err := patch.NewHelper(machine, r.Client)
	if err != nil {
		return err
	}

	// As the MachineHealthCheck does, leave a remediation in progress to the owner.
	if owned := conditions.Get(machine, clusterv1.MachineOwnerRemediatedCondition); owned == nil || owned.Status == metav1.ConditionTrue {
		conditions.Set(machine, metav1.Condition{
			Type:    clusterv1.MachineOwnerRemediatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  clusterv1.MachineOwnerRemediatedWaitingForRemediationReason,
			Message: fmt.Sprintf("Handed back by KubevirtRemediation: %s", reason),
		})
	}
	// Set by the MachineHealthCheck with the request; up to the owner now.
	conditions.Delete(machine, clusterv1.MachineExternallyRemediatedCondition)
	if err := machineHelper.Patch(ctx, machine); err != nil {
		return errors.Wrap(err, "failed to patch Machine with OwnerRemediated condition")
	}

	remediation.Status.Phase = infrav1.PhaseFailed

	return nil
}

// retire deletes the request of a Machine that passes its health check
// again. A Conflict means the request was already replaced by a new one. The
// delete event brings in reconcileRequestGone, which clears the condition.
func (r *KubevirtRemediationReconciler) retire(ctx gocontext.Context, logger logr.Logger,
	remediation *infrav1.KubevirtRemediation) error {
	logger.Info("Machine passes its health check, removing the remediation request")

	err := r.Delete(ctx, remediation, client.Preconditions{UID: &remediation.UID})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return errors.Wrap(err, "failed to delete KubevirtRemediation")
	}

	return nil
}

// reconcileRequestGone removes the ExternallyRemediated condition from a
// Machine that passes its health check and has no remediation request left:
// the MachineHealthCheck deletes the request but leaves the condition behind.
func (r *KubevirtRemediationReconciler) reconcileRequestGone(ctx gocontext.Context, key types.NamespacedName) error {
	machine := &clusterv1.Machine{}
	if err := r.Get(ctx, key, machine); err != nil {
		return client.IgnoreNotFound(err)
	}
	if machine.Spec.InfrastructureRef.GroupKind() != infrav1.GroupVersion.WithKind("KubevirtMachine").GroupKind() ||
		!machine.DeletionTimestamp.IsZero() || annotations.HasPaused(machine) ||
		!conditions.Has(machine, clusterv1.MachineExternallyRemediatedCondition) ||
		!conditions.IsTrue(machine, clusterv1.MachineHealthCheckSucceededCondition) {
		return nil
	}

	cluster, err := util.GetClusterByName(ctx, r.Client, machine.Namespace, machine.Spec.ClusterName)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if annotations.IsPaused(cluster, machine) {
		return nil
	}
	if excluded, err := r.excludesKubevirtMachine(ctx, machine); err != nil || excluded {
		return err
	}

	return r.clearExternallyRemediated(ctx, machine)
}

func (r *KubevirtRemediationReconciler) clearExternallyRemediated(ctx gocontext.Context, machine *clusterv1.Machine) error {
	if !conditions.Has(machine, clusterv1.MachineExternallyRemediatedCondition) {
		return nil
	}

	machineHelper, err := patch.NewHelper(machine, r.Client)
	if err != nil {
		return err
	}
	conditions.Delete(machine, clusterv1.MachineExternallyRemediatedCondition)
	if err := machineHelper.Patch(ctx, machine); err != nil {
		return errors.Wrap(err, "failed to remove the ExternallyRemediated condition from the Machine")
	}

	return nil
}

// excludesKubevirtMachine reports whether the KubevirtMachine of the Machine
// carries an excluded annotation, i.e. is managed by another CAPK instance.
func (r *KubevirtRemediationReconciler) excludesKubevirtMachine(ctx gocontext.Context, machine *clusterv1.Machine) (bool, error) {
	if r.ExcludedAnnotations.IsEmpty() {
		return false, nil
	}

	kubevirtMachine := &infrav1.KubevirtMachine{}
	key := types.NamespacedName{Namespace: machine.Namespace, Name: machine.Spec.InfrastructureRef.Name}
	if err := r.Get(ctx, key, kubevirtMachine); err != nil {
		return false, client.IgnoreNotFound(err)
	}

	return r.ExcludedAnnotations.Excludes(kubevirtMachine), nil
}

// isOwnedBy reports whether obj is owned by this very Machine, not just by one
// of the same name.
func isOwnedBy(obj metav1.Object, machine *clusterv1.Machine) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "Machine" && ref.UID == machine.UID {
			return true
		}
	}

	return false
}

// effectiveStrategy applies the API defaults, for objects that bypassed CRD
// defaulting.
func effectiveStrategy(remediation *infrav1.KubevirtRemediation) infrav1.RemediationStrategy {
	strategy := infrav1.RemediationStrategy{
		Type:           infrav1.RebootRemediationType,
		RetryLimit:     1,
		TimeoutSeconds: 600,
	}
	if in := remediation.Spec.Strategy; in != nil {
		if in.Type != "" {
			strategy.Type = in.Type
		}
		if in.RetryLimit > 0 {
			strategy.RetryLimit = in.RetryLimit
		}
		if in.TimeoutSeconds > 0 {
			strategy.TimeoutSeconds = in.TimeoutSeconds
		}
	}

	return strategy
}

// SetupWithManager sets up the controller with the Manager.
func (r *KubevirtRemediationReconciler) SetupWithManager(ctx gocontext.Context, mgr ctrl.Manager) error {
	clusterToRemediations, err := util.ClusterToTypedObjectsMapper(mgr.GetClient(), &infrav1.KubevirtRemediationList{}, mgr.GetScheme())
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&infrav1.KubevirtRemediation{}).
		WithEventFilter(r.eventFilter(ctx, mgr.GetScheme())).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(machineToRemediation),
		).
		Watches(
			&infrav1.KubevirtMachine{},
			handler.EnqueueRequestsFromMapFunc(kubevirtMachineToRemediation),
			builder.WithPredicates(predicate.AnnotationChangedPredicate{}),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToRemediations),
			builder.WithPredicates(predicates.ClusterUnpaused(mgr.GetScheme(), ctrl.LoggerFrom(ctx))),
		).
		Complete(r)
}

// eventFilter drops the events of paused and excluded objects.
func (r *KubevirtRemediationReconciler) eventFilter(ctx gocontext.Context, scheme *runtime.Scheme) predicate.Predicate {
	filters := []predicate.Predicate{predicates.ResourceNotPaused(scheme, ctrl.LoggerFrom(ctx))}
	if !r.ExcludedAnnotations.IsEmpty() {
		filters = append(filters, r.ExcludedAnnotations.Predicate())
	}

	return predicate.And(filters...)
}

// machineToRemediation maps a Machine to the request named after it.
func machineToRemediation(_ gocontext.Context, o client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(o)}}
}

// kubevirtMachineToRemediation maps a KubevirtMachine to the remediation
// request of its Machine, so that lifting an exclusion is noticed.
func kubevirtMachineToRemediation(_ gocontext.Context, o client.Object) []reconcile.Request {
	for _, ref := range o.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err == nil && ref.Kind == "Machine" && gv.Group == clusterv1.GroupVersion.Group {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: ref.Name}}}
		}
	}

	return nil
}
