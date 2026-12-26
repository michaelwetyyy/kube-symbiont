/*
Copyright 2026.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	symbiontv1alpha1 "github.com/michaelwetyyy/kube-symbiont/api/v1alpha1"
	"github.com/michaelwetyyy/kube-symbiont/internal/metrics"
	"github.com/michaelwetyyy/kube-symbiont/internal/shadow"
	"github.com/michaelwetyyy/kube-symbiont/internal/sources"
)

const (
	conditionReady    = "Ready"
	conditionDegraded = "Degraded"

	reasonMetricsSynced             = "MetricsSynced"
	reasonWithinThreshold           = "WithinThreshold"
	reasonPhantomCreated            = "PhantomCreated"
	reasonPhantomRecreating         = "PhantomRecreating"
	reasonResized                   = "Resized"
	reasonNodeMissing               = "NodeMissing"
	reasonNodeNotReady              = "NodeNotReady"
	reasonNodeTerminating           = "NodeTerminating"
	reasonSourceInvalid             = "SourceInvalid"
	reasonPrometheusUnavailable     = "PrometheusUnavailable"
	reasonCadvisorTargetUnavailable = "CadvisorTargetUnavailable"
	reasonPriorityClassMissing      = "PriorityClassMissing"
	reasonResizeRejected            = "ResizeRejected"
	reasonPhantomConflict           = "PhantomConflict"
	reasonAsExpected                = "AsExpected"

	defaultPollInterval = 30 * time.Second
	queryTimeout        = 10 * time.Second
)

// MetricsQuerier issues resolved query pairs against a metrics backend.
type MetricsQuerier interface {
	QueryPair(ctx context.Context, q sources.Queries) (cpuCores, memoryBytes float64, found bool, err error)
}

// ShadowWorkloadReconciler reconciles a ShadowWorkload object: it measures the
// declared bare-metal workload and keeps a phantom ballast pod's requests
// mirroring that footprint on the scheduler ledger.
type ShadowWorkloadReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// APIReader performs get-only cluster-scoped lookups without making the
	// shared cache require list/watch permissions.
	APIReader client.Reader

	// QuerierFor builds a metrics querier for a Prometheus URL. Defaults to
	// sources.NewClient; overridable for tests.
	QuerierFor func(rawURL string) (MetricsQuerier, error)
	// PrometheusDestinationPolicy is immutable manager-owned configuration.
	// Its zero value fails closed when no destinations were declared.
	PrometheusDestinationPolicy sources.DestinationPolicy

	// Metrics instruments the measure → clamp → resize loop on the manager's
	// Prometheus registry. Nil-safe: every call is a no-op until
	// SetupWithManager installs a recorder.
	Metrics *metrics.Recorder
}

// +kubebuilder:rbac:groups=symbiont.tensorhost.com,resources=shadowworkloads,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=symbiont.tensorhost.com,resources=shadowworkloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods/resize,verbs=patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile runs the measure → clamp → resize loop:
//
//  1. gate on target-node eligibility (nodes get): an absent, terminating
//     or not-Ready node defers all phantom management — a nodeName-pinned
//     pod created anyway could never run its containers,
//  2. resolve spec.source into a PromQL pair and measure it,
//  3. clamp the measurement to [floor, ceiling],
//  4. ensure the phantom pod exists (create if missing, recreate if its node
//     pin no longer matches), pinned via spec.nodeName with Guaranteed QoS,
//  5. when relative drift exceeds deltaThresholdPercent, PATCH the pod resize
//     subresource — requests AND limits together, preserving Guaranteed QoS,
//  6. update status and requeue after pollInterval (metric-driven loop).
func (r *ShadowWorkloadReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var sw symbiontv1alpha1.ShadowWorkload
	if err := r.Get(ctx, req.NamespacedName, &sw); err != nil {
		if apierrors.IsNotFound(err) {
			// The CR is gone: drop every series it owned so the registry
			// never accumulates stale namespaces.
			r.Metrics.RemoveShadowWorkload(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log := logf.FromContext(ctx).WithValues("shadowWorkload", req.NamespacedName, "node", sw.Spec.Node)
	ctx = logf.IntoContext(ctx, log)

	statusBase := sw.DeepCopy()
	poll := pollInterval(&sw)

	degradedReason := ""
	degradedMsg := ""
	readyReason := reasonWithinThreshold
	phantomObserved := false
	requeueImmediately := false

	// Phantom identity/effective requests observed by this pass; only read
	// when phantomObserved is true (the eligible-management path).
	var (
		phantomPodName string
		observedPod    *corev1.Pod
	)

	setReady := func(reason string) { readyReason = reason }
	setDegraded := func(reason, format string, args ...any) {
		if degradedReason == "" { // first failure wins
			degradedReason = reason
			degradedMsg = fmt.Sprintf(format, args...)
		}
	}

	// Node gate: the phantom is pinned via nodeName and bypasses the
	// scheduler entirely, so creating one against an absent, terminating or
	// not-Ready node would strand it Pending forever. Until the node is
	// live again, no phantom is created or resized; the loop retries on the
	// poll clock and the phantom appears on the first eligible reconcile.
	var node corev1.Node
	apiReader := r.APIReader
	if apiReader == nil {
		// Tests and direct library users may not provide a separate reader. The
		// production manager always injects its uncached API reader so get-only
		// cluster-scoped checks never make the cache require list/watch privileges.
		apiReader = r.Client
	}
	nodeErr := apiReader.Get(ctx, client.ObjectKey{Name: sw.Spec.Node}, &node)
	nodeEligible := false
	switch {
	case nodeErr == nil:
		ok, why := shadow.NodeEligible(&node)
		nodeEligible = ok
		if !ok {
			reason := nodeConditionReason(why)
			msg := shadow.NodeEligibilityError(sw.Spec.Node, why)
			setDegraded(reason, "%s", msg)
			r.warnOnDegradedTransition(&sw, reason, msg)
		}
	case apierrors.IsNotFound(nodeErr):
		msg := shadow.NodeEligibilityError(sw.Spec.Node, shadow.NodeReasonMissing)
		setDegraded(reasonNodeMissing, "%s", msg)
		r.warnOnDegradedTransition(&sw, reasonNodeMissing, msg)
	default:
		return ctrl.Result{}, fmt.Errorf("get target node %q: %w", sw.Spec.Node, nodeErr)
	}

	prerequisitesReady := nodeEligible
	if nodeEligible {
		var priorityClass schedulingv1.PriorityClass
		priorityErr := apiReader.Get(ctx, client.ObjectKey{Name: shadow.BallastPriorityClassName}, &priorityClass)
		switch {
		case priorityErr == nil:
		case apierrors.IsNotFound(priorityErr):
			prerequisitesReady = false
			msg := fmt.Sprintf("required PriorityClass %q is missing; keeping the last accepted reservation", shadow.BallastPriorityClassName)
			setDegraded(reasonPriorityClassMissing, "%s", msg)
			r.warnOnDegradedTransition(&sw, reasonPriorityClassMissing, msg)
		default:
			return ctrl.Result{}, fmt.Errorf("get required PriorityClass %q: %w", shadow.BallastPriorityClassName, priorityErr)
		}
	}

	measuredCPU, measuredMem := 0.0, 0.0
	if prerequisitesReady {
		r.measure(ctx, &sw, setDegraded, &measuredCPU, &measuredMem)
	}

	floor := sw.Spec.Update.Floor
	ceiling := sw.Spec.Update.Ceiling
	desired := shadow.Clamp(shadow.PairOf(measuredCPU, measuredMem), floor, ceiling)

	if prerequisitesReady {
		// Ensure the phantom exists and matches the current node pin. Skipped
		// entirely while the node or prerequisite is ineligible: no create, no
		// resize, and any pre-existing phantom keeps reporting its last requests
		// as last truth.
		name := shadow.PhantomName(sw.Name)
		key := client.ObjectKey{Namespace: sw.Namespace, Name: name}
		var pod corev1.Pod
		err := r.Get(ctx, key, &pod)
		switch {
		case apierrors.IsNotFound(err):
			created, observedNow, res, cerr := r.createOrRecoverPhantom(ctx, &sw, key, name, desired, poll, setReady, setDegraded)
			if cerr != nil || res.RequeueAfter > 0 {
				return res, cerr
			}
			if observedNow {
				pod = *created
				phantomObserved = true
			}
		case err != nil:
			return ctrl.Result{}, fmt.Errorf("get phantom pod %s: %w", name, err)
		case !ownedBySw(&pod, &sw):
			msg := fmt.Sprintf("pod %s exists but is not owned by this ShadowWorkload; refusing to manage it", name)
			setDegraded(reasonPhantomConflict, "%s", msg)
			r.warnOnDegradedTransition(&sw, reasonPhantomConflict, msg)
		case pod.Spec.NodeName != sw.Spec.Node:
			// Target node changed: the pin must follow. Delete and recreate next pass.
			observedUID := pod.UID
			if derr := r.Delete(ctx, &pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &observedUID}); derr != nil && !apierrors.IsNotFound(derr) {
				if apierrors.IsConflict(derr) {
					return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
				}
				return ctrl.Result{}, fmt.Errorf("delete stale phantom pod %s: %w", name, derr)
			}
			log.Info("Deleted phantom Pod for node re-pin", "pod", name, "oldNode", pod.Spec.NodeName, "newNode", sw.Spec.Node)
			r.Recorder.Eventf(&sw, corev1.EventTypeNormal, reasonPhantomRecreating,
				"Deleted phantom Pod %s; re-pinning from node %q to %q", name, pod.Spec.NodeName, sw.Spec.Node)
			setDegraded(reasonPhantomRecreating,
				"phantom pod %s was deleted for node re-pin; replacement is pending", name)
			requeueImmediately = true
		default:
			phantomObserved = true
			r.resizeIfDrifting(ctx, &sw, &pod, name, desired, degradedReason == "", setDegraded, setReady)
		}
		phantomPodName = name
		observedPod = &pod
	}

	// Status currents are only refreshed when this pass actually observed or
	// managed the phantom; during outages (node missing, Prometheus down,
	// resize rejected, foreign-pod conflict) they keep reporting last truth.
	// LastResize is stamped only by an accepted resize.
	if phantomObserved {
		sw.Status.PhantomPod = phantomPodName
		effective := shadow.CurrentPairOf(observedPod)
		sw.Status.CurrentCPU = effective.CPU
		sw.Status.CurrentMemory = effective.Memory
		r.Metrics.SetReserved(sw.Namespace, sw.Name,
			effective.CPU.AsApproximateFloat64(), effective.Memory.AsApproximateFloat64())
	}

	if degradedReason != "" {
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{
			Type: conditionReady, Status: metav1.ConditionFalse, Reason: degradedReason,
			ObservedGeneration: sw.Generation, Message: degradedMsg,
		})
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{
			Type: conditionDegraded, Status: metav1.ConditionTrue, Reason: degradedReason,
			ObservedGeneration: sw.Generation, Message: degradedMsg,
		})
	} else {
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{
			Type: conditionReady, Status: metav1.ConditionTrue, Reason: readyReason,
			ObservedGeneration: sw.Generation,
			Message: fmt.Sprintf("tracking node %q at cpu=%s memory=%s",
				sw.Spec.Node, sw.Status.CurrentCPU.String(), sw.Status.CurrentMemory.String()),
		})
		meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{
			Type: conditionDegraded, Status: metav1.ConditionFalse, Reason: reasonAsExpected,
			ObservedGeneration: sw.Generation, Message: "phantom tracking nominal",
		})
	}

	// Stable failures have no new measurement. Keep polling, but avoid an
	// empty API patch. Fresh measurements and condition changes still persist.
	if !equality.Semantic.DeepEqual(statusBase.Status, sw.Status) {
		if perr := r.Status().Patch(ctx, &sw, client.MergeFrom(statusBase)); perr != nil {
			return ctrl.Result{}, fmt.Errorf("patch ShadowWorkload status: %w", perr)
		}
	}

	log.V(1).Info("Reconciled", "ready", degradedReason == "", "requeueAfter", poll.String())
	if requeueImmediately {
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}
	return ctrl.Result{RequeueAfter: poll}, nil
}

// measure resolves the source to queries and fills in the measured pair.
// Prometheus problems are soft failures: the phantom keeps its last requests
// and the loop retries after pollInterval.
func (r *ShadowWorkloadReconciler) measure(
	ctx context.Context,
	sw *symbiontv1alpha1.ShadowWorkload,
	setDegraded func(reason, format string, args ...any),
	cpuOut, memOut *float64,
) {
	log := logf.FromContext(ctx)
	queries, err := sources.Resolve(&sw.Spec)
	if err != nil {
		r.Metrics.MeasurementFailed(sw.Namespace, sw.Name, metrics.FailureSourceMissing)
		setDegraded(reasonSourceInvalid, "source configuration is invalid")
		return
	}
	description := sources.Describe(&sw.Spec)
	querier, err := r.QuerierFor(sw.Spec.Metrics.PrometheusURL)
	if err != nil {
		r.Metrics.MeasurementFailed(sw.Namespace, sw.Name, metrics.FailureSourceMissing)
		setDegraded(reasonSourceInvalid, "metrics backend configuration is invalid")
		return
	}
	qctx, cancel := context.WithTimeout(ctx, queryTimeout+5*time.Second)
	defer cancel()
	cpu, mem, found, qerr := querier.QueryPair(qctx, queries)
	if qerr != nil {
		failureReason := metrics.FailurePrometheusUnavailable
		conditionReason := reasonPrometheusUnavailable
		conditionMessage := "metrics backend query failed"
		eventMessage := "Metrics backend query failed (%s)"
		switch {
		case errors.Is(qerr, sources.ErrTargetUnavailable):
			failureReason = metrics.FailureTargetUnavailable
			conditionReason = reasonCadvisorTargetUnavailable
			conditionMessage = "pinned cAdvisor target is unavailable; keeping the last accepted reservation"
			eventMessage = "Pinned cAdvisor target unavailable (%s)"
		case errors.Is(qerr, sources.ErrMultiSample):
			failureReason = metrics.FailureMultiSample
		case errors.Is(qerr, sources.ErrPartialSample):
			failureReason = metrics.FailurePartialSample
		case errors.Is(qerr, sources.ErrInvalidSample):
			failureReason = metrics.FailureInvalidSample
		}
		r.Metrics.MeasurementFailed(sw.Namespace, sw.Name, failureReason)
		setDegraded(conditionReason, "%s", conditionMessage)
		// Backend-controlled errors can contain URLs, identifiers, reflected
		// query text, or very large strings. Durable status, Events and logs use
		// only the bounded classification.
		log.Error(errors.New(string(failureReason)), "Failed to query metrics backend")
		r.Recorder.Eventf(sw, corev1.EventTypeWarning, conditionReason, eventMessage, failureReason)
		return
	}
	r.Metrics.ObservedMeasurement(sw.Namespace, sw.Name, cpu, mem)
	now := time.Now()
	r.Metrics.MeasurementSucceeded(sw.Namespace, sw.Name, now)
	measured := shadow.MeasurementPairOf(cpu, mem)
	// Advance the measurement and its source description together. If a later
	// source/backend failure occurs, both remain a coherent last-known-good
	// snapshot while Conditions describe the current failure.
	sw.Status.LastMeasurement = &symbiontv1alpha1.MeasurementStatus{
		ObservedGeneration: sw.Generation,
		Time:               metav1.NewTime(now),
		CPU:                measured.CPU,
		Memory:             measured.Memory,
		SeriesFound:        found,
	}
	sw.Status.ResolvedSource = &symbiontv1alpha1.ResolvedSourceStatus{
		Type:             description.Type,
		CgroupPath:       description.CgroupPath,
		CadvisorJob:      description.CadvisorJob,
		CadvisorInstance: description.CadvisorInstance,
	}
	// Per-poll telemetry lives in the kube_symbiont_* metrics series; keep
	// the verbose log for debugging only so a 30-second poll does not emit
	// thousands of identical lines per day.
	log.V(1).Info("Measured bare-metal footprint", "cpuCores", cpu, "memoryBytes", mem, "seriesFound", found)
	*cpuOut, *memOut = cpu, mem
}

// resizePhantom patches the pod resize subresource. Requests and limits are
// always written together: QoS class is immutable, so changing only one side
// would be rejected (or worse, change QoS).
func (r *ShadowWorkloadReconciler) resizePhantom(ctx context.Context, pod *corev1.Pod, desired symbiontv1alpha1.ResourcePair) error {
	base := pod.DeepCopy()
	resized := pod.DeepCopy()
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    desired.CPU,
		corev1.ResourceMemory: desired.Memory,
	}
	for i := range resized.Spec.Containers {
		resized.Spec.Containers[i].Resources.Requests = resources.DeepCopy()
		resized.Spec.Containers[i].Resources.Limits = resources.DeepCopy()
	}
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.SubResource("resize").Patch(ctx, resized, patch); err != nil {
		return err
	}
	// Keep the caller's observation aligned with the accepted API mutation so
	// status reflects the new requests. On rejection, pod remains untouched and
	// status continues to report the last accepted requests.
	*pod = *resized
	return nil
}

// nodeConditionReason maps a shadow.NodeEligible reason onto the Degraded
// condition reason reported in the ShadowWorkload status.
func nodeConditionReason(eligibilityReason string) string {
	switch eligibilityReason {
	case shadow.NodeReasonTerminating:
		return reasonNodeTerminating
	case shadow.NodeReasonNotReady:
		return reasonNodeNotReady
	default:
		return reasonNodeMissing
	}
}

// warnOnDegradedTransition emits a warning event only when the previously
// recorded Degraded condition carries a different reason. A steady poll clock
// (30s by default) would otherwise spam the event stream while a node stays
// down; identical consecutive reasons are already visible via the status.
func (r *ShadowWorkloadReconciler) warnOnDegradedTransition(sw *symbiontv1alpha1.ShadowWorkload, reason, msg string) {
	if cur := meta.FindStatusCondition(sw.Status.Conditions, conditionDegraded); cur != nil &&
		cur.Reason == reason && cur.Status == metav1.ConditionTrue {
		return
	}
	r.Recorder.Eventf(sw, corev1.EventTypeWarning, reason, "%s", msg)
}

// resolveCreateConflict handles a Create that collided with a same-name pod
// invisible to the scoped informer. Foreign pods are reported untouched. An
// owned pod that lost its discovery labels is deleted and recreated from the
// canonical hardened template, avoiding broad cluster-wide Pod update access.
func (r *ShadowWorkloadReconciler) resolveCreateConflict(
	ctx context.Context,
	sw *symbiontv1alpha1.ShadowWorkload,
	key client.ObjectKey,
	name string,
	poll time.Duration,
) (bool, ctrl.Result, error) {
	var live corev1.Pod
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	gerr := reader.Get(ctx, key, &live)
	if gerr != nil && !apierrors.IsNotFound(gerr) {
		return false, ctrl.Result{}, fmt.Errorf("read existing phantom pod %s: %w", name, gerr)
	}
	if apierrors.IsNotFound(gerr) {
		// The conflicting object vanished between Create and Get; retry
		// cleanly on the next poll.
		return false, ctrl.Result{RequeueAfter: poll}, nil
	}
	if !ownedBySw(&live, sw) {
		return true, ctrl.Result{}, nil
	}
	observedUID := live.UID
	if derr := r.Delete(ctx, &live, client.GracePeriodSeconds(0), client.Preconditions{UID: &observedUID}); derr != nil && !apierrors.IsNotFound(derr) {
		if apierrors.IsConflict(derr) {
			return false, ctrl.Result{RequeueAfter: time.Nanosecond}, nil
		}
		return false, ctrl.Result{}, fmt.Errorf("delete noncanonical phantom pod %s: %w", name, derr)
	}
	logf.FromContext(ctx).Info("Deleted noncanonical phantom Pod", "pod", name)
	r.Recorder.Eventf(sw, corev1.EventTypeNormal, reasonPhantomRecreating,
		"Deleted owned phantom Pod %s after its management labels changed; canonical recreation pending", name)
	return false, ctrl.Result{RequeueAfter: poll}, nil
}

// resizeIfDrifting patches the phantom's requests and limits together when
// relative drift exceeds deltaThresholdPercent. Resize rejections keep the
// last accepted requests and report Degraded/ResizeRejected.
func (r *ShadowWorkloadReconciler) resizeIfDrifting(
	ctx context.Context,
	sw *symbiontv1alpha1.ShadowWorkload,
	pod *corev1.Pod,
	name string,
	desired symbiontv1alpha1.ResourcePair,
	healthy bool,
	setDegraded func(reason, format string, args ...any),
	setReady func(reason string),
) {
	log := logf.FromContext(ctx)
	current := shadow.CurrentPairOf(pod)
	if healthy && shadow.DriftExceeds(current, desired, sw.Spec.Update.DeltaThresholdPercent) {
		before := current
		if rerr := r.resizePhantom(ctx, pod, desired); rerr != nil {
			r.Metrics.MeasurementFailed(sw.Namespace, sw.Name, metrics.FailureResizeRejected)
			setDegraded(reasonResizeRejected, "in-place resize of %s was rejected", name)
			log.Error(errors.New(reasonResizeRejected), "In-place resize rejected", "pod", name)
			r.Recorder.Eventf(sw, corev1.EventTypeWarning, reasonResizeRejected,
				"In-place resize of Pod %s was rejected; keeping previous requests (desired cpu=%s memory=%s)",
				name, desired.CPU.String(), desired.Memory.String())
			return
		}
		log.Info("Resized phantom Pod", "pod", name,
			"cpu", before.CPU.String()+"->"+desired.CPU.String(),
			"memory", before.Memory.String()+"->"+desired.Memory.String())
		r.Recorder.Eventf(sw, corev1.EventTypeNormal, reasonResized,
			"Resized Pod %s: cpu %s -> %s, memory %s -> %s",
			name, before.CPU.String(), desired.CPU.String(), before.Memory.String(), desired.Memory.String())
		now := metav1.Now()
		sw.Status.LastResize = now
		sw.Status.CurrentCPU = desired.CPU
		sw.Status.CurrentMemory = desired.Memory
		r.Metrics.ReservationUpdated(sw.Namespace, sw.Name)
		setReady(reasonResized)
		return
	}
	if healthy {
		setReady(reasonWithinThreshold)
	}
}

// ownedBySw reports whether the pod carries this ShadowWorkload's controller
// owner reference.
func ownedBySw(pod *corev1.Pod, sw *symbiontv1alpha1.ShadowWorkload) bool {
	ref := metav1.GetControllerOf(pod)
	return ref != nil && ref.Name == sw.Name && ref.UID == sw.UID &&
		ref.Kind == "ShadowWorkload" && ref.APIVersion == symbiontv1alpha1.GroupVersion.String()
}

// createOrRecoverPhantom builds and creates the phantom for a ShadowWorkload
// whose previous phantom is gone from the scoped cache. A Create collision
// against an object invisible to that cache is verified through the uncached
// reader: foreign pods surface as Degraded/PhantomConflict, while owned
// noncanonical phantoms are deleted for canonical recreation.
func (r *ShadowWorkloadReconciler) createOrRecoverPhantom(
	ctx context.Context,
	sw *symbiontv1alpha1.ShadowWorkload,
	key client.ObjectKey,
	name string,
	desired symbiontv1alpha1.ResourcePair,
	poll time.Duration,
	setReady func(reason string),
	setDegraded func(reason, format string, args ...any),
) (*corev1.Pod, bool, ctrl.Result, error) {
	log := logf.FromContext(ctx)
	fresh, berr := shadow.BuildPhantomPod(sw, r.Scheme, desired)
	if berr != nil {
		return nil, false, ctrl.Result{}, fmt.Errorf("build phantom pod: %w", berr)
	}
	if cerr := r.Create(ctx, fresh); cerr != nil {
		if !apierrors.IsAlreadyExists(cerr) {
			return nil, false, ctrl.Result{}, fmt.Errorf("create phantom pod %s: %w", name, cerr)
		}
		// The scoped Pod informer only tracks pods carrying the managed-by
		// label. Resolve the invisible same-name object exactly once through
		// the uncached reader before deciding whether to recover or refuse it.
		conflict, res, cerr2 := r.resolveCreateConflict(ctx, sw, key, name, poll)
		if cerr2 != nil || res.RequeueAfter > 0 {
			return nil, false, res, cerr2
		}
		if conflict {
			msg := fmt.Sprintf("pod %s exists without the managed-by label or controller owner reference; refusing to manage it", name)
			setDegraded(reasonPhantomConflict, "%s", msg)
			r.warnOnDegradedTransition(sw, reasonPhantomConflict, msg)
			return nil, false, ctrl.Result{}, nil
		}
		return nil, false, res, nil
	}
	log.Info("Created phantom Pod", "pod", name, "node", sw.Spec.Node,
		"cpu", desired.CPU.String(), "memory", desired.Memory.String())
	r.Recorder.Eventf(sw, corev1.EventTypeNormal, reasonPhantomCreated,
		"Created phantom Pod %s on node %q (cpu=%s memory=%s)", name, sw.Spec.Node, desired.CPU.String(), desired.Memory.String())
	r.Metrics.ReservationUpdated(sw.Namespace, sw.Name)
	setReady(reasonPhantomCreated)
	return fresh, true, ctrl.Result{}, nil
}

func pollInterval(sw *symbiontv1alpha1.ShadowWorkload) time.Duration {
	d, err := time.ParseDuration(sw.Spec.Update.PollInterval)
	if err != nil || d <= 0 {
		return defaultPollInterval
	}
	return d
}

// primaryShadowWorkloadPredicate accepts create/delete events and spec changes,
// but filters status-only updates. Reconcile writes a fresh measurement timestamp
// to status on successful polls; allowing that status update to enqueue the same
// object immediately creates a self-triggering PATCH/reconcile loop that defeats
// spec.update.pollInterval.
func primaryShadowWorkloadPredicate() predicate.Predicate {
	return predicate.GenerationChangedPredicate{}
}

// SetupWithManager sets up the controller with the Manager. Owning phantom
// pods means external deletion or modification triggers an immediate
// reconcile; the poll clock keeps the metric-driven cadence regardless.
// Status-only ShadowWorkload updates are deliberately filtered so the
// controller's own status write cannot bypass that poll clock.
func (r *ShadowWorkloadReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		// GetEventRecorder returns the newer events recorder, which does not
		// implement the record.EventRecorder interface used by the fake recorder
		// in controller tests. Keep the compatible recorder until that interface
		// migration can be made deliberately across production and tests.
		r.Recorder = mgr.GetEventRecorderFor("kube-symbiont") //nolint:staticcheck
	}
	if r.QuerierFor == nil {
		r.QuerierFor = func(rawURL string) (MetricsQuerier, error) {
			return sources.NewClient(rawURL, queryTimeout, r.PrometheusDestinationPolicy)
		}
	}
	if r.Metrics == nil {
		r.Metrics = metrics.New()
	}
	// Serve the symbiont series from controller-runtime's metrics.Registry —
	// the same registry the manager's metrics endpoint exposes — alongside,
	// never duplicating, controller-runtime's own reconcile metrics.
	if err := r.Metrics.Register(crmetrics.Registry); err != nil {
		return fmt.Errorf("register shadow workload metrics: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(
			&symbiontv1alpha1.ShadowWorkload{},
			builder.WithPredicates(primaryShadowWorkloadPredicate()),
		).
		Owns(&corev1.Pod{}).
		Named("shadowworkload").
		Complete(r)
}
