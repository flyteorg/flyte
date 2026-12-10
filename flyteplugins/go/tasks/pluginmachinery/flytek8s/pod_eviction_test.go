package flytek8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func sigkilledContainer(name string) v1.ContainerStatus {
	return v1.ContainerStatus{
		Name: name,
		State: v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{Reason: "Error", ExitCode: SIGKILL},
		},
	}
}

func terminationByKubelet(message string) v1.PodCondition {
	return v1.PodCondition{
		Type:    v1.DisruptionTarget,
		Status:  v1.ConditionTrue,
		Reason:  v1.PodReasonTerminationByKubelet,
		Message: message,
	}
}

func TestDemystifyFailureEviction(t *testing.T) {
	ctx := context.TODO()
	const (
		// The status the kubelet (1.36) left on a pod with a 1Gi ephemeral-storage limit that wrote 2Gi.
		podOverLimit       = "Pod ephemeral local storage usage exceeds the total limit of containers 1Gi. "
		containerOverLimit = "Container primary exceeded its local ephemeral storage limit \"1Gi\". "
		emptyDirOverLimit  = "Usage of EmptyDir volume \"scratch\" exceeds the limit \"1Gi\". "
		nodeLowOnDisk      = "The node was low on resource: ephemeral-storage. Threshold quantity: 10%, available: 5%. " +
			"Container primary was using 50Gi, request is 24Gi, has larger consumption of ephemeral-storage. "
		nodeLowOnMemory = "The node was low on resource: memory. Threshold quantity: 100Mi, available: 60Mi. "
		// Kubernetes 1.36 words the clause this way when resources are set at pod level.
		nodeLowPodOverRequest = "The node was low on resource: memory. Threshold quantity: 100Mi, available: 60Mi. " +
			"Pod task-pod was using 6Gi, request is 1Gi, has larger consumption of memory. "
		// The kubelet writes the pod-level clause whatever the usage, so a pod within its request
		// carries it too.
		nodeLowPodUnderRequest = "The node was low on resource: memory. Threshold quantity: 100Mi, available: 60Mi. " +
			"Pod task-pod was using 600Mi, request is 1Gi, has larger consumption of memory. "
		nodeLowPodAtRequest = "The node was low on resource: memory. Threshold quantity: 100Mi, available: 60Mi. " +
			"Pod task-pod was using 1024Mi, request is 1Gi, has larger consumption of memory. "
		// A pod within its pod-level request whose container is above its own.
		nodeLowPodUnderContainerOver = "The node was low on resource: memory. Threshold quantity: 100Mi, available: 60Mi. " +
			"Pod task-pod was using 600Mi, request is 1Gi, has larger consumption of memory. " +
			"Container primary was using 600Mi, request is 100Mi, has larger consumption of memory. "
		// The eviction manager's own sentence, and the same as the kubelet reports it on the pod.
		nodeRejectedBare = "The node had condition: [DiskPressure]. "
		nodeRejected     = "Pod was rejected: " + nodeRejectedBare
	)

	tests := []struct {
		name         string
		status       v1.PodStatus
		wantCode     string
		wantKind     core.ExecutionError_ErrorKind
		wantCategory core.ExecutionError_Category
	}{
		{
			name: "pod over its ephemeral storage limit",
			status: v1.PodStatus{
				Reason: "Evicted", Message: podOverLimit,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     EphemeralStorageLimitExceeded,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "container over its ephemeral storage limit",
			status: v1.PodStatus{
				Reason: "Evicted", Message: containerOverLimit,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     EphemeralStorageLimitExceeded,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "emptyDir over its size limit",
			status: v1.PodStatus{
				Reason: "Evicted", Message: emptyDirOverLimit,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     EphemeralStorageLimitExceeded,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "node pressure, a container over its request",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowOnDisk,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowOnDisk)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "node pressure, the pod over its pod-level request",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowPodOverRequest,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowPodOverRequest)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "node pressure, the pod under its pod-level request",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowPodUnderRequest,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowPodUnderRequest)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name: "node pressure, the pod under its pod-level request, without the disruption condition",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowPodUnderRequest,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// Only the condition carries the kubelet's sentence.
			name: "node pressure, the pod under its pod-level request, reported on the condition",
			status: v1.PodStatus{
				Reason:            "Evicted",
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowPodUnderRequest)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name: "node pressure, the pod exactly at its pod-level request",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowPodAtRequest,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowPodAtRequest)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name: "node pressure, the pod under its pod-level request but a container over its own",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowPodUnderContainerOver,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowPodUnderContainerOver)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			// A kubelet with the PodDisruptionConditions gate off sets no condition.
			name: "node pressure, over its request, without the disruption condition",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowOnDisk,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			// The kubelet names nobody: the pod kept within its request and something else, a
			// neighbour or another tenant's workload, filled the node.
			name: "node pressure, a bystander",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowOnMemory,
				Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowOnMemory)},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name: "node pressure, a bystander, without the disruption condition",
			status: v1.PodStatus{
				Reason: "Evicted", Message: nodeLowOnMemory,
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// The condition outranks the message: a kubelet that words a limit eviction this way
			// but also says it terminated the pod for the node's sake is believed on the latter,
			// and nothing says the pod was over its request.
			name: "the disruption condition decides when the message disagrees",
			status: v1.PodStatus{
				Reason: "Evicted", Message: podOverLimit,
				Conditions:        []v1.PodCondition{terminationByKubelet("")},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     NodePressureEviction,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// The pod never ran, so there is no container status at all.
			name:         "rejected by a node under pressure",
			status:       v1.PodStatus{Reason: "Evicted", Message: nodeRejected},
			wantCode:     NodePressureRejected,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name:         "rejected by a node under pressure, without the kubelet's wrapper",
			status:       v1.PodStatus{Reason: "Evicted", Message: nodeRejectedBare},
			wantCode:     NodePressureRejected,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// An eviction this package cannot place keeps the classification it had before.
			name: "evicted with an unrecognised message",
			status: v1.PodStatus{
				Reason: "Evicted", Message: "Evicted for a reason nobody has written down yet.",
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     Interrupted,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// A graceful node shutdown carries the same condition under another status reason.
			name: "node shutdown is not an eviction",
			status: v1.PodStatus{
				Reason: "Terminated", Message: "Pod was terminated in response to imminent node shutdown.",
				Conditions:        []v1.PodCondition{terminationByKubelet("Pod was terminated in response to imminent node shutdown.")},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     Interrupted,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			// So does a pod preempted to admit a critical pod.
			name: "critical pod preemption is not an eviction",
			status: v1.PodStatus{
				Reason: "Preempting", Message: "Preempted in order to admit critical pod",
				Conditions:        []v1.PodCondition{terminationByKubelet("Pod was preempted by Kubelet to accommodate a critical pod.")},
				ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
			},
			wantCode:     Interrupted,
			wantKind:     core.ExecutionError_SYSTEM,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
		{
			name: "OOM killed",
			status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{{
					Name: "primary",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{Reason: OOMKilled, ExitCode: SIGKILL},
					},
				}},
			},
			wantCode:     OOMKilled,
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
		},
		{
			name: "an ordinary application failure has no category",
			status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{{
					Name: "primary",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{Reason: "Error", ExitCode: 1},
					},
				}},
			},
			wantCode:     "Error",
			wantKind:     core.ExecutionError_USER,
			wantCategory: core.ExecutionError_CATEGORY_UNSPECIFIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			phaseInfo, err := DemystifyFailure(ctx, tt.status, pluginsCore.TaskInfo{}, "primary")
			assert.NoError(t, err)
			assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
			assert.Equal(t, tt.wantCode, phaseInfo.Err().GetCode())
			assert.Equal(t, tt.wantKind, phaseInfo.Err().GetKind())
			assert.Equal(t, tt.wantCategory, phaseInfo.Err().GetCategory())
		})
	}

	t.Run("the kubelet's message leads and the exit code follows as detail", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Reason: "Evicted", Message: nodeLowOnDisk,
			Conditions:        []v1.PodCondition{terminationByKubelet(nodeLowOnDisk)},
			ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Contains(t, phaseInfo.Err().GetMessage(), "Container primary was using 50Gi, request is 24Gi")
		assert.Contains(t, phaseInfo.Err().GetMessage(), "[primary] terminated with exit code (137)")
	})

	// A controller that stopped the pod on purpose still names the failure, as it did before.
	t.Run("an external controller's reason outranks the eviction", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Reason: "Evicted", Message: podOverLimit,
			Conditions: []v1.PodCondition{{
				Type: TerminationTargetCondition, Status: v1.ConditionTrue, Reason: "WorkloadEvicted",
			}},
			ContainerStatuses: []v1.ContainerStatus{sigkilledContainer("primary")},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, "WorkloadEvicted", phaseInfo.Err().GetCode())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
		assert.Equal(t, core.ExecutionError_CATEGORY_UNSPECIFIED, phaseInfo.Err().GetCategory())
	})
}

func TestOOMKilledIsAResourceFailure(t *testing.T) {
	oomKilled := v1.ContainerStatus{
		Name: "primary",
		State: v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{Reason: OOMKilled, ExitCode: SIGKILL},
		},
	}

	t.Run("a pod that reported success", func(t *testing.T) {
		phaseInfo, err := DemystifySuccess(v1.PodStatus{ContainerStatuses: []v1.ContainerStatus{oomKilled}}, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().GetKind())
		assert.Equal(t, core.ExecutionError_CATEGORY_COMPUTE_RESOURCE, phaseInfo.Err().GetCategory())
	})

	t.Run("the primary container of a running pod", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(context.TODO(), "primary", []v1.ContainerStatus{oomKilled}, &pluginsCore.TaskInfo{})
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().GetKind())
		assert.Equal(t, core.ExecutionError_CATEGORY_COMPUTE_RESOURCE, phaseInfo.Err().GetCategory())
	})
}
