package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// updateStatus updates the pod's ENI tagging condition status.
// It creates or updates a pod condition of type ConditionTypeEniTagged with the
// given status, reason, and message. LastTransitionTime is only bumped when the
// condition's status actually transitions, and the patch is skipped entirely
// when nothing changed — otherwise every no-op reconcile (e.g. the restart
// resync of thousands of already-synced pods) writes to the apiserver.
func (r *PodReconciler) updateStatus(ctx context.Context, pod *corev1.Pod, status corev1.ConditionStatus, reason, message string) error {
	// Create a patch for the status
	patch := client.MergeFrom(pod.DeepCopy())

	found := false
	changed := false
	for i, c := range pod.Status.Conditions {
		if c.Type == corev1.PodConditionType(ConditionTypeEniTagged) {
			found = true
			if c.Status == status && c.Reason == reason && c.Message == message {
				break
			}
			changed = true
			if c.Status != status {
				pod.Status.Conditions[i].LastTransitionTime = metav1.Now()
			}
			pod.Status.Conditions[i].Status = status
			pod.Status.Conditions[i].Reason = reason
			pod.Status.Conditions[i].Message = message
			break
		}
	}

	if !found {
		changed = true
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:               corev1.PodConditionType(ConditionTypeEniTagged),
			Status:             status,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
	}

	if !changed {
		return nil
	}

	return r.Status().Patch(ctx, pod, patch)
}

// isConditionTrue checks if a pod condition of the given type exists and has status True.
// Returns false if the condition doesn't exist or has a different status.
func isConditionTrue(conditions []corev1.PodCondition, conditionType string) bool {
	for _, c := range conditions {
		if c.Type == corev1.PodConditionType(conditionType) {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
