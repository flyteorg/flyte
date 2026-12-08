package flytek8s

import (
	"regexp"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	// EphemeralStorageLimitExceeded is the error code for a pod the kubelet evicted because the
	// pod, one of its containers or one of its emptyDir volumes used more local storage than its
	// own limit allows.
	EphemeralStorageLimitExceeded = "EphemeralStorageLimitExceeded"
	// NodePressureEviction is the error code for a running pod the kubelet evicted to relieve a
	// node that ran low on memory, disk or process IDs. Whether the failure is the workload's
	// depends on whether the pod was using more than it requested.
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
	// What the kubelet puts in front of the reason when it refuses a pod at admission
	// (rejectPod in pkg/kubelet/kubelet.go), so a refusal by the eviction manager reads
	// "Pod was rejected: The node had condition: [DiskPressure]. ".
	podRejectedMessagePrefix = "Pod was rejected: "
	// What the kubelet puts in front of a container's name in the clause about its usage.
	containerUsageSubject = "Container"
)

// usageClause matches the clause in which the kubelet reports how much of the starved resource
// a container, or the pod itself when resources are set at pod level, was using:
// "Container %s was using %s, request is %s, has larger consumption of %v. ".
//
// The kubelet writes the clause for a container only when its usage is above its request. For
// the pod it writes the clause whenever the pod has a pod-level request, whatever the usage, so
// the two quantities have to be compared.
var usageClause = regexp.MustCompile(`(Container|Pod) \S+ was using (\S+), request is (\S+), has larger consumption of `)

// reportsOverRequest reports whether message, a kubelet eviction message, says that the pod or
// one of its containers was using more of the starved resource than it requested.
func reportsOverRequest(message string) bool {
	for _, clause := range usageClause.FindAllStringSubmatch(message, -1) {
		subject, usage, request := clause[1], clause[2], clause[3]
		used, usedErr := resource.ParseQuantity(usage)
		requested, requestedErr := resource.ParseQuantity(request)
		if usedErr != nil || requestedErr != nil {
			// Quantities this package cannot read leave the kubelet's own comparison, which it
			// makes only for a container.
			if subject == containerUsageSubject {
				return true
			}
			continue
		}
		if used.Cmp(requested) > 0 {
			return true
		}
	}
	return false
}

// eviction is how the kubelet's eviction manager ended a pod.
type eviction int

const (
	// notEvicted is a pod the eviction manager did not end, or one whose eviction it described in
	// words this package does not recognise.
	notEvicted eviction = iota
	// evictedOverLimit is a pod that exceeded its own ephemeral storage limit. Its node was not
	// short of anything, so the same pod exceeds the same limit wherever it runs.
	evictedOverLimit
	// evictedOverRequest is a running pod removed because its node ran low on a resource the pod
	// was using more of than it requested. The kubelet removes such pods first, and says so.
	evictedOverRequest
	// evictedAsBystander is a running pod removed because its node ran low on a resource, with no
	// word from the kubelet that the pod was using more than it requested. Whatever filled the
	// node, a neighbour or another tenant's workload, this pod is not known to be it.
	evictedAsBystander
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
//
// A node-pressure eviction is the pod's own doing only when the kubelet reports usage above the
// request, for one of its containers or for the pod as a whole. The report can miss a pod that filled an emptyDir volume, which the kubelet counts
// when choosing whom to evict but not when writing the message; such a pod is taken for a
// bystander, which is how every eviction was treated before these cases were told apart.
func classifyEviction(status v1.PodStatus) eviction {
	if status.Reason != evictedReason {
		return notEvicted
	}

	terminatedByKubelet := false
	conditionMessage := ""
	for _, c := range status.Conditions {
		if c.Type == v1.DisruptionTarget && c.Status == v1.ConditionTrue &&
			c.Reason == v1.PodReasonTerminationByKubelet {
			terminatedByKubelet = true
			conditionMessage = c.Message
			break
		}
	}

	message := strings.TrimPrefix(status.Message, podRejectedMessagePrefix)
	switch {
	case terminatedByKubelet, strings.HasPrefix(message, nodeLowOnResourceMessagePrefix):
		// The kubelet writes the same sentence to the status and to the condition.
		if reportsOverRequest(message) || reportsOverRequest(conditionMessage) {
			return evictedOverRequest
		}
		return evictedAsBystander
	case strings.HasPrefix(message, nodeHadConditionMessagePrefix):
		return rejectedForNodePressure
	case strings.HasPrefix(message, podStorageLimitMessagePrefix),
		strings.HasPrefix(message, emptyDirLimitMessagePrefix),
		strings.HasPrefix(message, "Container ") && strings.Contains(message, containerStorageLimitMessageInfix):
		return evictedOverLimit
	}
	return notEvicted
}
