package maintenance

import (
	"context"
	"fmt"

	"github.com/Nils-Svensson/node-maintenance-orchestrator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// drainConfig holds resolved drain options with defaults applied.
// MaxParallel is intentionally excluded — it is a plan-level concurrency
// concern handled by drain_reconcile.go, not a per-node execution concern.
type drainConfig struct {
	IgnoreDaemonSets                 bool
	DeleteEmptyDirData               bool
	Force                            bool
	PodTerminationGracePeriodSeconds *int64
	RespectPodDisruptionBudgets      bool
}

// drainOutcome carries per-node counters back to ReconcileDrain so it can
// compute requeue intervals and update NodeStatus without re-listing pods.
type drainOutcome struct {
	Evicted          int32        // eviction requests sent in this reconcile pass
	Total            int32        // evictable + config-blocked + stuck-terminating pods
	Evictable        int32        // pods that were evictable at classification time
	Terminating      int32        // pods actively terminating within their grace period
	StuckTerminating int32        // pods whose DeletionTimestamp has exceeded their grace period
	StuckPods        []corev1.Pod // pod objects for stuck terminating pods (for Issues)
}

// drainBlockedError is returned when pods on the node prevent drain from proceeding.
type drainBlockedError struct {
	node       string
	pods       []corev1.Pod
	pdbBlocked bool
}

func (e *drainBlockedError) Error() string {
	if e.pdbBlocked {
		return fmt.Sprintf("node %s: drain blocked by PDB on %d pod(s)", e.node, len(e.pods))
	}
	return fmt.Sprintf("node %s: drain blocked by %d unevictable pod(s)", e.node, len(e.pods))
}

func (s *MaintenanceService) drainNode(ctx context.Context, plan *v1alpha1.NodeMaintenancePlan, node *corev1.Node) (drainOutcome, error) {
	cfg := getDrainConfig(plan)
	if cfg == nil {
		return drainOutcome{}, fmt.Errorf("drain not enabled for plan %s/%s", plan.Namespace, plan.Name)
	}

	result, err := s.filterPodsForDrain(ctx, node, cfg)
	if err != nil {
		return drainOutcome{}, err
	}

	outcome := drainOutcome{
		Total:            int32(len(result.Evictable) + len(result.Blocked) + len(result.Terminating) + len(result.StuckTerminating)),
		Evictable:        int32(len(result.Evictable)),
		Terminating:      int32(len(result.Terminating)),
		StuckTerminating: int32(len(result.StuckTerminating)),
		StuckPods:        result.StuckTerminating,
	}

	var pdbBlocked []corev1.Pod
	for i := range result.Evictable {
		pod := &result.Evictable[i]
		if err := s.evictPod(ctx, pod, cfg.PodTerminationGracePeriodSeconds); err != nil {
			if apierrors.IsTooManyRequests(err) {
				if !cfg.RespectPodDisruptionBudgets {
					// PDB checks bypassed — delete the pod directly.
					if delErr := s.client.Delete(ctx, pod); delErr != nil && !apierrors.IsNotFound(delErr) {
						return outcome, fmt.Errorf("force-deleting PDB-blocked pod %s/%s: %w", pod.Namespace, pod.Name, delErr)
					}
					outcome.Evicted++
					continue
				}
				pdbBlocked = append(pdbBlocked, *pod)
				continue
			}
			if apierrors.IsNotFound(err) {
				// Pod was already deleted between classification and eviction.
				continue
			}
			return outcome, fmt.Errorf("evicting pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		outcome.Evicted++
	}

	// Config-blocked pods require user action (e.g. set force=true); report them first.
	// PDB-blocked pods are kept separate so blockedPodIssues can label each correctly.
	if len(result.Blocked) > 0 {
		return outcome, &drainBlockedError{node: node.Name, pods: result.Blocked}
	}
	if len(pdbBlocked) > 0 {
		return outcome, &drainBlockedError{node: node.Name, pods: pdbBlocked, pdbBlocked: true}
	}
	return outcome, nil
}

// TODO(KEP-4563): when the EvictionRequest API (evictionrequest.lifecycle.k8s.io) graduates to
// beta with workload-controller responder support, replace evictPod with an EvictionRequest
// create/watch loop. Benefits: single-replica PDB blocks self-resolve (the owning controller acts
// as a responder and reschedules before signalling completion), cancellation is a clean
// spec.intent=Withdrawn rather than force-delete, and responder heartbeat/expectedCompletionTime
// gives richer DrainBlocked status. The pdbBlocked error path and bestEffort option become
// largely redundant once responders are in place. Track: https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/4563-eviction-request-api

// evictPod sends an eviction request for a pod. If gracePeriodSeconds is non-nil
// it overrides the pod's terminationGracePeriodSeconds.
func (s *MaintenanceService) evictPod(ctx context.Context, pod *corev1.Pod, gracePeriodSeconds *int64) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
	}
	if gracePeriodSeconds != nil {
		eviction.DeleteOptions = &metav1.DeleteOptions{
			GracePeriodSeconds: gracePeriodSeconds,
		}
	}
	return s.client.SubResource("eviction").Create(ctx, pod, eviction)
}

// getDrainConfig resolves drain options from the plan, applying CRD defaults
// when the options block is absent. The result matches standard kubectl drain
// behaviour when no options are configured.
func getDrainConfig(plan *v1alpha1.NodeMaintenancePlan) *drainConfig {
	if plan.Spec.Drain == nil || !plan.Spec.Drain.Enabled {
		return nil
	}
	if plan.Spec.Drain.Options == nil {
		return &drainConfig{
			IgnoreDaemonSets:            true, // matches CRD default
			RespectPodDisruptionBudgets: true,
		}
	}
	opts := plan.Spec.Drain.Options
	return &drainConfig{
		IgnoreDaemonSets:                 opts.IgnoreDaemonSets,
		DeleteEmptyDirData:               opts.DeleteEmptyDirData,
		Force:                            opts.Force,
		PodTerminationGracePeriodSeconds: opts.PodTerminationGracePeriodSeconds,
		RespectPodDisruptionBudgets:      opts.RespectPodDisruptionBudgets,
	}
}
