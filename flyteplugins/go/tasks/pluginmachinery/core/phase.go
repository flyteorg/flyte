package core

import (
	"fmt"
	"time"

	structpb "github.com/golang/protobuf/ptypes/struct"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const DefaultPhaseVersion = uint32(0)
const SystemErrorCode = "SystemError"

//go:generate enumer -type=Phase

type Phase int8

const (
	// Does not mean an error, but simply states that we dont know the state in this round, try again later. But can be used to signal a system error too
	PhaseUndefined Phase = iota
	PhaseNotReady
	// Indicates plugin is not ready to submit the request as it is waiting for resources
	PhaseWaitingForResources
	// Indicates plugin has submitted the execution, but it has not started executing yet
	PhaseQueued
	// The system has started the pre-execution process, like container download, cluster startup etc
	PhaseInitializing
	// Indicates that the task has started executing
	PhaseRunning
	// Indicates that the task has completed successfully
	PhaseSuccess
	// Indicates that the Failure is recoverable, by re-executing the task if retries permit
	PhaseRetryableFailure
	// Indicate that the failure is non recoverable even if retries exist
	PhasePermanentFailure
	// Indicates the task is waiting for the cache to be populated so it can reuse results
	PhaseWaitingForCache
	// Indicate the task has been aborted
	PhaseAborted
)

var Phases = []Phase{
	PhaseUndefined,
	PhaseNotReady,
	PhaseWaitingForResources,
	PhaseQueued,
	PhaseInitializing,
	PhaseRunning,
	PhaseSuccess,
	PhaseRetryableFailure,
	PhasePermanentFailure,
	PhaseWaitingForCache,
	PhaseAborted,
}

// Returns true if the given phase is failure, retryable failure or success
func (p Phase) IsTerminal() bool {
	return p.IsFailure() || p.IsSuccess() || p.IsAborted()
}

func (p Phase) IsFailure() bool {
	return p == PhasePermanentFailure || p == PhaseRetryableFailure
}

func (p Phase) IsSuccess() bool {
	return p == PhaseSuccess
}

func (p Phase) IsAborted() bool {
	return p == PhaseAborted
}

func (p Phase) IsWaitingForResources() bool {
	return p == PhaseWaitingForResources
}

// ReasonCode says why a task is in a phase before running, as one of a small fixed set of values.
// It complements the free-text reason on PhaseInfo: the text is written for people and carries
// unbounded detail such as pod and node names, the code is for programs. Consumers can branch on it
// or use it as a metric label without parsing the text.
//
// The values below are the ones the shared pod and Kubernetes code sets. A plugin with its own
// kinds of wait can define further values, as long as it keeps them few and fixed: no names, counts
// or other per-task detail.
type ReasonCode string

const (
	// ReasonCodeUnspecified means the plugin gave no code for the phase.
	ReasonCodeUnspecified ReasonCode = ""
	// ReasonCodeNamespaceQuota means the resource was not created because a ResourceQuota in its
	// namespace is full. It is created once other usage in the namespace goes down.
	ReasonCodeNamespaceQuota ReasonCode = "namespace_quota"
	// ReasonCodePreviousResourceTerminating means the resource was not created because the one from
	// an earlier attempt still holds its name while it terminates.
	ReasonCodePreviousResourceTerminating ReasonCode = "previous_resource_terminating"
	// ReasonCodeUnschedulable means the pod exists and the scheduler found no node for it.
	ReasonCodeUnschedulable ReasonCode = "unschedulable"
	// ReasonCodeSchedulingGated means the pod exists and a scheduling gate keeps the scheduler
	// from considering it yet.
	ReasonCodeSchedulingGated ReasonCode = "scheduling_gated"
	// ReasonCodePodInitializing means the pod is on a node and its init containers are running.
	ReasonCodePodInitializing ReasonCode = "pod_initializing"
	// ReasonCodeContainerCreating means the pod is on a node and a container is being created,
	// which includes a first image pull that has not failed.
	ReasonCodeContainerCreating ReasonCode = "container_creating"
	// ReasonCodeImagePullError means an image pull failed and is being retried.
	ReasonCodeImagePullError ReasonCode = "image_pull_error"
	// ReasonCodeContainerCreateError means the container runtime failed to create a container and
	// is retrying.
	ReasonCodeContainerCreateError ReasonCode = "container_create_error"
	// ReasonCodeContainerConfigError means a container cannot be created from its configuration,
	// for example because it refers to a missing secret or config map.
	ReasonCodeContainerConfigError ReasonCode = "container_config_error"
)

type ExternalResource struct {
	// A unique identifier for the external resource
	ExternalID string
	// Captures the status of caching for this external resource
	CacheStatus core.CatalogCacheStatus
	// A unique index for the external resource. Although the ID may change, this will remain the same
	// throughout task event reports and retries.
	Index uint32
	// Log information for the external resource
	Logs []*core.TaskLog
	// Contains metadata required to identify logs related to this task execution
	LogContext *core.LogContext
	// The number of times this external resource has been attempted
	RetryAttempt uint32
	// Phase (if exists) associated with the external resource
	Phase Phase
	// Extensible field for custom, plugin-specific info
	CustomInfo *structpb.Struct
}

type ReasonInfo struct {
	Reason     string
	OccurredAt *time.Time
	// KubernetesEvent carries structured metadata about the Kubernetes object event this reason
	// originated from, when applicable.
	KubernetesEvent *K8sEventMetadata
	// GpuFault is the GPU fault this reason reports, as data. It is set only for an event
	// whose fault passed the trust rule in gpufault.FromPodEvent, so a consumer can rely on
	// it without reading the reason text, and should not look for a fault in the text when
	// it is unset.
	GpuFault *core.GpuFault
}

// K8sEventMetadata describes the Kubernetes object event a reason originated from.
type K8sEventMetadata struct {
	// Type is the Kubernetes event type, "Normal" or "Warning".
	Type string
	// Reason is the machine-readable, CamelCase reason, e.g. "FailedMount".
	Reason string
	// SourceComponent is the emitting component, e.g. "kubelet" or "default-scheduler".
	SourceComponent string
	// Count is the number of occurrences the cluster had observed when the event was recorded.
	Count int32
}

type TaskInfo struct {
	// Source of the outputs reused by a cache-hit task.
	CacheMetadata *common.CacheMetadata
	// log information for the task execution
	Logs []*core.TaskLog
	// Contains metadata required to identify logs related to this task execution
	LogContext *core.LogContext
	// This value represents the time the status occurred at. If not provided, it will be defaulted to the time Flyte
	// checked the task status.
	OccurredAt *time.Time
	// This value represents the time the status was reported at. If not provided, will be defaulted to the current time
	// when Flyte published the event.
	ReportedAt *time.Time
	// Custom Event information that the plugin would like to expose to the front-end
	CustomInfo *structpb.Struct
	// A collection of information about external resources launched by this task
	ExternalResources []*ExternalResource
	// Additional reasons for this case. Note, these are not included in the phase state.
	AdditionalReasons []ReasonInfo
}

func (t *TaskInfo) String() string {
	return fmt.Sprintf("Info<@%s>", t.OccurredAt.String())
}

// Additional info that should be sent to the front end. The Information is sent to the front-end if it meets certain
// criterion, for example currently, it is sent only if an event was not already sent for
type PhaseInfo struct {
	// Observed Phase of the launched Task execution
	phase Phase
	// Phase version. by default this can be left as empty => 0. This can be used if there is some additional information
	// to be provided to the Control plane. Phase information is immutable in control plane for a given Phase, unless
	// a new version is provided.
	version uint32
	// In case info needs to be provided
	info *TaskInfo
	// If only an error is observed. It is complementary to info
	err *core.ExecutionError
	// reason why the current phase exists.
	reason string
	// reasonCode is the machine-readable counterpart of reason. See ReasonCode.
	reasonCode ReasonCode
	// cleanupOnFailure indicates that this task should be cleaned up even though the phase indicates a failure. This
	// applies to situations where a task is marked a failure but is still running, for example an ImagePullBackoff in
	// a k8s Pod where the image does not exist will continually reattempt the pull even though it will never succeed.
	cleanupOnFailure bool
}

func (p PhaseInfo) Phase() Phase {
	return p.phase
}

func (p PhaseInfo) Version() uint32 {
	return p.version
}

func (p PhaseInfo) Reason() string {
	return p.reason
}

// ReasonCode is the machine-readable reason for the current phase, or ReasonCodeUnspecified when
// the plugin set none.
func (p PhaseInfo) ReasonCode() ReasonCode {
	return p.reasonCode
}

func (p PhaseInfo) Info() *TaskInfo {
	return p.info
}

func (p PhaseInfo) Err() *core.ExecutionError {
	return p.err
}

func (p PhaseInfo) CleanupOnFailure() bool {
	return p.cleanupOnFailure
}

func (p PhaseInfo) WithVersion(version uint32) PhaseInfo {
	return PhaseInfo{
		phase:            p.phase,
		version:          version,
		info:             p.info,
		err:              p.err,
		reason:           p.reason,
		reasonCode:       p.reasonCode,
		cleanupOnFailure: p.cleanupOnFailure,
	}
}

// WithReasonCode returns a copy of this PhaseInfo with the reason code set.
func (p PhaseInfo) WithReasonCode(code ReasonCode) PhaseInfo {
	p.reasonCode = code
	return p
}

// WithCleanupOnFailure returns a copy of this PhaseInfo with the cleanup flag set,
// for callers that rebuild a failure and must not lose the original's cleanup
// requirement.
func (p PhaseInfo) WithCleanupOnFailure() PhaseInfo {
	p.cleanupOnFailure = true
	return p
}

func (p *PhaseInfo) WithReason(reason string) {
	if p.reason != "" {
		p.reason += ", " + reason
	} else {
		p.reason = reason
	}
}

func (p PhaseInfo) String() string {
	if p.err != nil {
		return fmt.Sprintf("Phase<%s:%d Error:%s>", p.phase, p.version, p.err)
	}
	return fmt.Sprintf("Phase<%s:%d %s Reason:%s>", p.phase, p.version, p.info, p.reason)
}

// PhaseInfoUndefined should be used when the Phase is unknown usually associated with an error
var PhaseInfoUndefined = PhaseInfo{phase: PhaseUndefined}

func phaseInfo(p Phase, v uint32, err *core.ExecutionError, info *TaskInfo, cleanupOnFailure bool) PhaseInfo {
	if info == nil {
		info = &TaskInfo{}
	}
	if info.OccurredAt == nil {
		t := time.Now()
		info.OccurredAt = &t
	}
	return PhaseInfo{
		phase:            p,
		version:          v,
		info:             info,
		err:              err,
		cleanupOnFailure: cleanupOnFailure,
	}
}

// PhaseInfoNotReady represents the case the plugin is not ready to start
func PhaseInfoNotReady(t time.Time, version uint32, reason string) PhaseInfo {
	pi := phaseInfo(PhaseNotReady, version, nil, &TaskInfo{OccurredAt: &t}, false)
	pi.reason = reason
	return pi
}

// Deprecated: Please use PhaseInfoWaitingForResourcesInfo instead
func PhaseInfoWaitingForResources(t time.Time, version uint32, reason string) PhaseInfo {
	pi := phaseInfo(PhaseWaitingForResources, version, nil, &TaskInfo{OccurredAt: &t}, false)
	pi.reason = reason
	return pi
}

// PhaseInfoWaitingForResourcesInfo represents the case the plugin is not ready to start
func PhaseInfoWaitingForResourcesInfo(t time.Time, version uint32, reason string, info *TaskInfo) PhaseInfo {
	pi := phaseInfo(PhaseWaitingForResources, version, nil, info, false)
	pi.reason = reason
	return pi
}

func PhaseInfoQueued(t time.Time, version uint32, reason string) PhaseInfo {
	pi := phaseInfo(PhaseQueued, version, nil, &TaskInfo{OccurredAt: &t}, false)
	pi.reason = reason
	return pi
}

func PhaseInfoQueuedWithTaskInfo(t time.Time, version uint32, reason string, info *TaskInfo) PhaseInfo {
	pi := phaseInfo(PhaseQueued, version, nil, info, false)
	pi.reason = reason
	return pi
}

func PhaseInfoInitializing(t time.Time, version uint32, reason string, info *TaskInfo) PhaseInfo {
	pi := phaseInfo(PhaseInitializing, version, nil, info, false)
	pi.reason = reason
	return pi
}

func phaseInfoFailed(p Phase, err *core.ExecutionError, info *TaskInfo, cleanupOnFailure bool) PhaseInfo {
	if err == nil {
		err = &core.ExecutionError{
			Code:    "Unknown",
			Message: "Unknown error message",
		}
	}
	return phaseInfo(p, DefaultPhaseVersion, err, info, cleanupOnFailure)
}

func PhaseInfoFailed(p Phase, err *core.ExecutionError, info *TaskInfo) PhaseInfo {
	return phaseInfo(p, DefaultPhaseVersion, err, info, false)
}

func PhaseInfoRunning(version uint32, info *TaskInfo) PhaseInfo {
	return phaseInfo(PhaseRunning, version, nil, info, false)
}

func PhaseInfoSuccess(info *TaskInfo) PhaseInfo {
	return phaseInfo(PhaseSuccess, DefaultPhaseVersion, nil, info, false)
}

func PhaseInfoAborted(t time.Time, version uint32, reason string) PhaseInfo {
	pi := phaseInfo(PhaseAborted, version, nil, &TaskInfo{OccurredAt: &t}, false)
	pi.reason = reason
	return pi
}

func PhaseInfoSystemFailure(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhasePermanentFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_SYSTEM}, info, false)
}

func PhaseInfoSystemFailureWithCleanup(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhasePermanentFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_SYSTEM}, info, true)
}

func PhaseInfoFailure(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhasePermanentFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_USER}, info, false)
}

func PhaseInfoFailureWithCleanup(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhasePermanentFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_USER}, info, true)
}

func PhaseInfoRetryableFailure(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhaseRetryableFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_USER}, info, false)
}

func PhaseInfoRetryableFailureWithCleanup(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhaseRetryableFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_USER}, info, true)
}

// PhaseInfoResourceRetryableFailure is a retryable failure of a workload that did not fit its
// resources: it was OOM killed, exceeded its ephemeral storage limit, or was evicted because its
// node ran low on a resource. It is attributed to the user, so it is retried under the task's user
// retries, and marked as a resource failure so that consumers can tell it from a failure in the
// task's code.
func PhaseInfoResourceRetryableFailure(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhaseRetryableFailure, &core.ExecutionError{
		Code:     code,
		Message:  reason,
		Kind:     core.ExecutionError_USER,
		Category: core.ExecutionError_CATEGORY_COMPUTE_RESOURCE,
	}, info, false)
}

func PhaseInfoSystemRetryableFailure(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhaseRetryableFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_SYSTEM}, info, false)
}

func PhaseInfoSystemRetryableFailureWithCleanup(code, reason string, info *TaskInfo) PhaseInfo {
	return phaseInfoFailed(PhaseRetryableFailure, &core.ExecutionError{Code: code, Message: reason, Kind: core.ExecutionError_SYSTEM}, info, true)
}

// Creates a new PhaseInfo with phase set to PhaseWaitingForCache
func PhaseInfoWaitingForCache(version uint32, info *TaskInfo) PhaseInfo {
	return phaseInfo(PhaseWaitingForCache, version, nil, info, false)
}
