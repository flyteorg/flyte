package flytek8s

import (
	"strings"

	v1 "k8s.io/api/core/v1"
)

const (
	// EphemeralStorageLimitExceeded is the error code for a pod the kubelet evicted because the
	// pod, one of its containers or one of its emptyDir volumes used more local storage than its
	// own limit allows.
	EphemeralStorageLimitExceeded = "EphemeralStorageLimitExceeded"
	// NodePressureEviction is the error code for a running pod the kubelet evicted to relieve a
	// node that ran low on memory, disk or process IDs.
	NodePressureEviction = "NodePressureEviction"
	// NodePressureRejected is the error code for a pod the kubelet refused to start because the
	// node was already under resource pressure.
	NodePressureRejected = "NodePressureRejected"
)

// The kubelet's eviction manager reports every eviction with this pod status reason, and says
// which kind it was only in the status message. The prefixes below are the fixed parts of its
// message formats (pkg/kubelet/eviction/helpers.go), unchanged from Kubernetes 1.29 to 1.36.
const (
	evictedReason = "Evicted"

	podStorageLimitMessagePrefix      = "Pod ephemeral local storage usage exceeds the total limit of containers"
	containerStorageLimitMessageInfix = "exceeded its local ephemeral storage limit"
	emptyDirLimitMessagePrefix        = "Usage of EmptyDir volume"
	nodeLowOnResourceMessagePrefix    = "The node was low on resource:"
	nodeHadConditionMessagePrefix     = "The node had condition:"
)

// eviction is how the kubelet's eviction manager ended a pod.
type eviction int

const (
	// notEvicted is a pod the eviction manager did not end, or one whose eviction it described in
	// words this package does not recognise.
	notEvicted eviction = iota
	// evictedOverLimit is a pod that exceeded its own ephemeral storage limit. Its node was not
	// short of anything, so the same pod exceeds the same limit wherever it runs.
	evictedOverLimit
	// evictedForNodePressure is a running pod removed because its node ran low on a resource. The
	// kubelet picks the pods that use the most over their requests first, so the pod is usually a
	// cause of the pressure, though it can also be a bystander.
	evictedForNodePressure
	// rejectedForNodePressure is a pod that was never started: the node was under pressure when
	// the pod arrived, so nothing the pod did caused it.
	rejectedForNodePressure
)

// classifyEviction tells apart the ways the kubelet's eviction manager ends a pod.
//
// A pod over its own limit and a pod removed for node pressure both end Failed with reason
// Evicted and a SIGKILLed container, so the exit code cannot tell them apart. Two things can. The
// kubelet adds the DisruptionTarget condition with reason TerminationByKubelet when it evicts for
// node pressure and never when a pod exceeded its own limit, and the status message names the
// cause. A limit eviction is recognised only when both agree, so that a pod whose message is
// worded differently by some other Kubernetes version is left to the caller's other checks rather
// than misread.
//
// The condition alone does not mean an eviction: the kubelet also sets it on a pod it terminated
// for a node shutdown or to admit a critical pod, under other status reasons.
func classifyEviction(status v1.PodStatus) eviction {
	if status.Reason != evictedReason {
		return notEvicted
	}

	terminatedByKubelet := false
	for _, c := range status.Conditions {
		if c.Type == v1.DisruptionTarget && c.Status == v1.ConditionTrue &&
			c.Reason == v1.PodReasonTerminationByKubelet {
			terminatedByKubelet = true
			break
		}
	}

	message := status.Message
	switch {
	case terminatedByKubelet, strings.HasPrefix(message, nodeLowOnResourceMessagePrefix):
		return evictedForNodePressure
	case strings.HasPrefix(message, nodeHadConditionMessagePrefix):
		return rejectedForNodePressure
	case strings.HasPrefix(message, podStorageLimitMessagePrefix),
		strings.HasPrefix(message, emptyDirLimitMessagePrefix),
		strings.HasPrefix(message, "Container ") && strings.Contains(message, containerStorageLimitMessageInfix):
		return evictedOverLimit
	}
	return notEvicted
}
