/*
Copyright 2025.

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

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

type (
	TaskActionConditionType   string
	TaskActionConditionReason string
)

// Condition type constants
// Following Kubernetes API conventions:
// - Condition types describe the current observed state
// - Use Reason field to track sub-states (like Queued, Initializing, Executing)
const (
	// ConditionTypeProgressing indicates whether the TaskAction is actively progressing.
	// This is True when the TaskAction is queued, initializing, or executing.
	// This is False when the TaskAction has completed or failed.
	ConditionTypeProgressing TaskActionConditionType = "Progressing"

	// ConditionTypeSucceeded indicates whether the TaskAction has completed successfully.
	// This is a terminal condition. Once True, the TaskAction will not be reconciled further.
	ConditionTypeSucceeded TaskActionConditionType = "Succeeded"

	// ConditionTypeFailed is terminal; pending cleanup does not change the failure.
	ConditionTypeFailed TaskActionConditionType = "Failed"

	ConditionTypeCleanupPending TaskActionConditionType = "CleanupPending"
)

// Condition reason constants
// Reasons explain why a condition has a particular status.
// These are used in the Reason field of conditions to provide detailed sub-state information.
const (
	// ConditionReasonQueued indicates the TaskAction is queued and waiting for resources
	ConditionReasonQueued TaskActionConditionReason = "Queued"

	// ConditionReasonInitializing indicates the TaskAction is being initialized
	ConditionReasonInitializing TaskActionConditionReason = "Initializing"

	// ConditionReasonExecuting indicates the TaskAction is actively executing
	ConditionReasonExecuting TaskActionConditionReason = "Executing"

	// ConditionReasonCompleted indicates the TaskAction has completed successfully
	ConditionReasonCompleted TaskActionConditionReason = "Completed"

	// ConditionReasonRetryableFailure indicates the TaskAction experienced a retryable failure
	ConditionReasonRetryableFailure TaskActionConditionReason = "RetryableFailure"

	// ConditionReasonPermanentFailure indicates the TaskAction experienced a permanent failure
	ConditionReasonPermanentFailure TaskActionConditionReason = "PermanentFailure"

	// ConditionReasonAborted indicates the TaskAction was aborted
	ConditionReasonAborted TaskActionConditionReason = "Aborted"

	// ConditionReasonPluginNotFound indicates no plugin was found for the task type
	ConditionReasonPluginNotFound TaskActionConditionReason = "PluginNotFound"

	// ConditionReasonInvalidSpec indicates the TaskAction spec is missing required fields
	ConditionReasonInvalidSpec TaskActionConditionReason = "InvalidSpec"

	// ConditionReasonPaused indicates a condition action is waiting for a signal (Progressing=True)
	ConditionReasonPaused TaskActionConditionReason = "Paused"

	// ConditionReasonSignaled indicates a condition action received its signal (Succeeded=True)
	ConditionReasonSignaled TaskActionConditionReason = "Signaled"

	// ConditionReasonTimedOut indicates the action reached its deadline (Failed=True).
	// This applies to condition actions that were not signalled in time, to task
	// actions whose per-attempt max-runtime was exhausted, and to task actions that
	// did not finish within their deadline.
	ConditionReasonTimedOut TaskActionConditionReason = "TimedOut"

	// ConditionReasonRecovered indicates the action reused a prior run's result and never
	// executed (Succeeded=True). Reported as ACTION_PHASE_RECOVERED, not SUCCEEDED.
	ConditionReasonRecovered TaskActionConditionReason = "Recovered"
)

// ActionType values for TaskActionSpec.ActionType.
const (
	// ActionTypeTask is the default action type (plugin-driven task with a pod).
	ActionTypeTask = "task"

	// ActionTypeCondition is a HITL condition: no plugin, no pod. It reaches
	// terminal state via Signal (Succeeded) or timeout (Failed).
	ActionTypeCondition = "condition"
)

// TaskActionSpec defines the desired state of TaskAction
type TaskActionSpec struct {
	// RunName is the name of the run this action belongs to
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	RunName string `json:"runName"`

	// Project this action belongs to
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Project string `json:"project"`

	// Domain this action belongs to
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Domain string `json:"domain"`

	// ActionName is the unique name of this action within the run
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	ActionName string `json:"actionName"`

	// ParentActionName is the optional name of the parent action
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	ParentActionName *string `json:"parentActionName,omitempty"`

	// ActionType discriminates what kind of action this CR represents.
	// Mirrors cloud's explicit ActionType enum. Empty means "task" for
	// backward compatibility with existing CRs.
	// +kubebuilder:validation:Enum=task;condition
	// +optional
	ActionType string `json:"actionType,omitempty"`

	// ConditionSpec is the proto-serialized workflow.ConditionAction, present iff
	// actionType == "condition". Carries type/prompt/description/timeout/webhook.
	// +optional
	ConditionSpec []byte `json:"conditionSpec,omitempty"`

	// InputURI is the path to the input data for this action.
	// Empty for conditions; the reconciler validates presence for tasks.
	// +optional
	InputURI string `json:"inputUri,omitempty"`

	// RunOutputBase is the base path where this action should write its output.
	// Empty for conditions; the reconciler validates presence for tasks.
	// +optional
	RunOutputBase string `json:"runOutputBase,omitempty"`

	// CacheKey enables cache lookup/writeback for this task action when set.
	// This is propagated from workflow.TaskAction.cache_key.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	CacheKey string `json:"cacheKey,omitempty"`

	// OverwriteCache is the run-scoped cache overwrite flag projected from RunSpec. A cacheable
	// task then skips the cache lookup and reservation, runs, and replaces the cached entry.
	// +optional
	OverwriteCache bool `json:"overwriteCache,omitempty"`

	// TaskType identifies which plugin handles this task (e.g. "container", "spark", "ray").
	// Empty for conditions; the reconciler validates presence for tasks.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	TaskType string `json:"taskType,omitempty"`

	// ShortName is the human-readable display name for this task
	// +optional
	// +kubebuilder:validation:MaxLength=63
	ShortName string `json:"shortName,omitempty"`

	// TaskTemplate is the proto-serialized core.TaskTemplate stored inline in etcd.
	// Empty for conditions; the reconciler validates presence for tasks.
	// +optional
	TaskTemplate []byte `json:"taskTemplate,omitempty"`

	// EnvVars are run-scoped environment variables projected from RunSpec for executor runtime use.
	// +optional
	EnvVars map[string]string `json:"envVars,omitempty"`

	// DefaultEnvVars are run-scoped environment variables projected from RunSpec.DefaultSettings.
	// The executor adds each one to the task's containers that do not set the same key themselves.
	// +optional
	DefaultEnvVars map[string]string `json:"defaultEnvVars,omitempty"`

	// Interruptible is the run-scoped interruptibility override projected from RunSpec.
	// +optional
	Interruptible *bool `json:"interruptible,omitempty"`

	// PodTemplateName is the run-scoped pod template name projected from RunSpec.DefaultSettings.
	// Stamped onto tasks that do not name one themselves.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PodTemplateName string `json:"podTemplateName,omitempty"`

	// ServiceAccount is the run-scoped Kubernetes service account projected from
	// RunSpec.SecurityContext. Stamped onto tasks that do not set one themselves.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// RawDataPrefix is the run-scoped raw data base projected from RunSpec.RawDataStorage.
	// Empty writes raw data under RunOutputBase.
	// +optional
	RawDataPrefix string `json:"rawDataPrefix,omitempty"`

	// RunStartTime is the run-scoped start time in RFC3339 UTC, inherited by child tasks.
	// +optional
	RunStartTime string `json:"runStartTime,omitempty"`

	// TaskResourceDefaults is the proto-serialized task.TaskResourceDefaults projected from RunSpec.DefaultSettings.
	// +optional
	TaskResourceDefaults []byte `json:"taskResourceDefaults,omitempty"`

	// Group is the group this action belongs to, if applicable.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Group string `json:"group,omitempty"`

	// RecoveryContext is the run-scoped input to the recovery decision, stamped on the root
	// from RunSpec and inherited by every descendant.
	// +optional
	RecoveryContext *RecoveryContext `json:"recoveryContext,omitempty"`

	// RecoveredFrom marks this action as recovered from a prior run's result. It is carried on
	// the spec rather than the status because status is a subresource that Create drops, and a
	// single Create is what keeps the reconciler from starting the task before it is marked.
	// +optional
	RecoveredFrom *RecoveredFrom `json:"recoveredFrom,omitempty"`
}

// RecoveredFrom is the source action's result, reused verbatim.
type RecoveredFrom struct {
	// SourceRunName is the run the result came from.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	SourceRunName string `json:"sourceRunName"`

	// OutputUri is where the source action's outputs live. Consumed as-is; never recomputed
	// from this run's output base.
	// +optional
	OutputUri string `json:"outputUri,omitempty"`

	// Output is the proto-serialized core.Literal a recovered condition settled on. Conditions
	// have no outputs file, so OutputUri is empty for them and this carries the result instead;
	// tasks and traces leave it unset.
	// +optional
	Output []byte `json:"output,omitempty"`

	// Attempts the source action took.
	// +optional
	Attempts uint32 `json:"attempts,omitempty"`

	// CacheStatus is the core.CatalogCacheStatus the source action reported.
	// +optional
	CacheStatus int32 `json:"cacheStatus,omitempty"`
}

type RecoveryContext struct {
	// Relation is the proto-serialized common.Relation naming the run being recovered.
	// +optional
	Relation []byte `json:"relation,omitempty"`

	// ForceRerunActions mirrors RunSpec.recover.force_rerun_actions.
	// +optional
	ForceRerunActions []string `json:"forceRerunActions,omitempty"`
}

func (in *TaskActionSpec) GetActionSpec() (*workflow.ActionSpec, error) {
	// Build ActionSpec from structured fields
	spec := &workflow.ActionSpec{
		ActionId: &common.ActionIdentifier{
			Run: &common.RunIdentifier{
				Project: in.Project,
				Domain:  in.Domain,
				Name:    in.RunName,
			},
			Name: in.ActionName,
		},
		ParentActionName: in.ParentActionName,
		InputUri:         in.InputURI,
		RunOutputBase:    in.RunOutputBase,
		Group:            in.Group,
	}

	return spec, nil
}

func (in *TaskActionSpec) SetActionSpec(spec *workflow.ActionSpec) error {
	// Populate structured fields from ActionSpec
	if spec.ActionId != nil {
		if spec.ActionId.Run != nil {
			in.Project = spec.ActionId.Run.Project
			in.Domain = spec.ActionId.Run.Domain
			in.RunName = spec.ActionId.Run.Name
		}
		in.ActionName = spec.ActionId.Name
	}
	in.ParentActionName = spec.ParentActionName
	in.InputURI = spec.InputUri
	in.RunOutputBase = spec.RunOutputBase
	in.Group = spec.Group

	return nil
}

// ActionAddress is where a running action can be reached. Callers use URL when it is set, and
// otherwise Pod and Path.
type ActionAddress struct {
	// Pod is the pod serving the action: its own, or that of a worker serving many actions.
	// +optional
	Pod *PodAddress `json:"pod,omitempty"`
	// Path is the path on Pod that reaches this action (e.g. /s/<session>); empty when the whole
	// pod serves it.
	// +optional
	Path string `json:"path,omitempty"`
	// URL is an endpoint that cannot be derived from Pod (a gateway or tunnel); it takes
	// precedence when set.
	// +optional
	URL string `json:"url,omitempty"`
	// Cluster is the cluster the action runs in.
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// Attempt is the attempt that reported the address, and SystemRetries the TaskAction's
	// system-retry count when it did. The address is delivered only while both are still the
	// TaskAction's own, so a new attempt or an in-place relaunch never exposes a dead pod.
	// +optional
	Attempt uint32 `json:"attempt,omitempty"`
	// +optional
	SystemRetries uint32 `json:"systemRetries,omitempty"`
}

// PodAddress locates a pod that serves an action.
type PodAddress struct {
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	Name string `json:"name,omitempty"`
	// IP is the pod's IP, reachable from inside the cluster.
	// +optional
	IP string `json:"ip,omitempty"`
	// Port is the port the action serves on.
	// +optional
	Port uint32 `json:"port,omitempty"`
}

// ErrorState captures the structured error returned by the plugin for a
// failed/aborted attempt. Persisted on TaskAction status so it can be
// surfaced as a full core.ExecutionError on the ActionUpdate (and reach
// the SDK with its Code intact, e.g. "OOMKilled").
type ErrorState struct {
	// Code is the plugin-defined error code (e.g. "OOMKilled",
	// "ContainerCreating", "PrimaryContainerNotFound").
	// +optional
	Code string `json:"code,omitempty"`

	// Kind is the error kind: "USER", "SYSTEM", or "" (unspecified).
	// +optional
	Kind string `json:"kind,omitempty"`

	// Message is the human-readable error message.
	// +optional
	Message string `json:"message,omitempty"`
}

// PhaseTransition records a phase change with its timestamp.
type PhaseTransition struct {
	// Phase is the phase that was entered (e.g. "Queued", "Initializing", "Executing", "Succeeded", "Failed").
	Phase string `json:"phase"`

	// OccurredAt is when this phase transition happened.
	OccurredAt metav1.Time `json:"occurredAt"`

	// Message is an optional human-readable message about the transition.
	// +optional
	Message string `json:"message,omitempty"`
}

// TaskActionStatus defines the observed state of TaskAction.
type TaskActionStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// For Kubernetes API conventions, see:
	// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

	// StateJSON is the JSON serialized NodeStatus that was last sent to the State Service
	// +optional
	StateJSON string `json:"stateJson,omitempty"`

	// PluginState is the Gob-encoded plugin state from the last reconciliation round.
	// +optional
	PluginState []byte `json:"pluginState,omitempty"`

	// PluginStateVersion tracks the version of the plugin state schema for compatibility.
	// +optional
	PluginStateVersion uint8 `json:"pluginStateVersion,omitempty"`

	// PluginPhase is a human-readable representation of the plugin's current phase.
	// +optional
	PluginPhase string `json:"pluginPhase,omitempty"`

	// PluginPhaseVersion is the version of the current plugin phase.
	// +optional
	PluginPhaseVersion uint32 `json:"pluginPhaseVersion,omitempty"`

	// Attempts is the latest observed action attempt number, starting from 1.
	// +optional
	Attempts uint32 `json:"attempts,omitempty"`

	// AttemptQueuedAt anchors the queue budget for the current launch, including system relaunches.
	// Controller and event-service outages do not reset it.
	// +optional
	AttemptQueuedAt *metav1.Time `json:"attemptQueuedAt,omitempty"`

	// AttemptInitializedAt records initialization unless it is known to have missed the queue deadline.
	// System relaunches reset it; controller and event-service outages do not.
	// +optional
	AttemptInitializedAt *metav1.Time `json:"attemptInitializedAt,omitempty"`

	// AttemptStartedAt anchors max-runtime for the current launch.
	// System relaunches reset it; controller and event-service outages do not.
	// +optional
	AttemptStartedAt *metav1.Time `json:"attemptStartedAt,omitempty"`

	// TimeoutAt is the expired deadline that ended the current attempt: its queued
	// timeout or max runtime, or the action's deadline across all attempts once that
	// has passed.
	// While set on a non-terminal action, timeout cleanup is pending and the
	// plugin resource must not be handled or recreated.
	// +optional
	TimeoutAt *metav1.Time `json:"timeoutAt,omitempty"`

	// NextAttemptAt is the earliest time the next user attempt may launch, set when a
	// failed attempt is retried under a RetryStrategy with a backoff. While it lies in
	// the future the plugin is not handled; it is cleared when the attempt launches.
	// +optional
	NextAttemptAt *metav1.Time `json:"nextAttemptAt,omitempty"`

	// SystemFailures counts system-level failures observed during reconciliation —
	// either Go errors returned from Plugin.Handle (e.g. transient k8s API errors,
	// admission webhook denials) or plugin transitions reporting a system-retryable
	// failure (e.g. resource deleted externally). When it exceeds the configured
	// maximum, the TaskAction is converted to a permanent failure.
	// +optional
	SystemFailures uint32 `json:"systemFailures,omitempty"`

	// SystemRetries counts the times this TaskAction was relaunched in place after a
	// system-retryable failure. Unlike SystemFailures it is never reset, so it gives
	// each system-retry event a version no earlier one used.
	// +optional
	SystemRetries uint32 `json:"systemRetries,omitempty"`

	// CacheStatus is the latest observed cache lookup result for this action.
	// +optional
	CacheStatus core.CatalogCacheStatus `json:"cacheStatus,omitempty"`

	// conditions represent the current state of the TaskAction resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is being created or updated
	// - "Degraded": the resource failed to reach or maintain its desired state
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// PhaseHistory is an append-only log of phase transitions. Unlike conditions
	// (which are updated in-place by type), this preserves the full timeline:
	// Queued → Initializing → Executing → Succeeded/Failed, each with a timestamp.
	// +optional
	PhaseHistory []PhaseTransition `json:"phaseHistory,omitempty"`

	// ErrorState is the structured error from the last failed/aborted attempt.
	// Populated when the plugin returns a core.ExecutionError; preserves the
	// Code field that ActionEvent.ErrorInfo cannot carry.
	// +optional
	ErrorState *ErrorState `json:"errorState,omitempty"`

	// SignalValue is the proto-serialized core.Literal supplied by Signal.
	// Set exactly once; the reconciler transitions the CR to Succeeded when present.
	// Only meaningful for condition actions.
	// +optional
	SignalValue []byte `json:"signalValue,omitempty"`

	// Address is where the running task can be reached, as reported by its worker with
	// actions.UpdateRequest.address (e.g. an interactive sandbox session). Watchers of the parent
	// receive it on ActionUpdate.address while the task runs. The actions service owns it: the
	// reconciler keeps it when persisting status. A later address replaces it and an empty one
	// withdraws it; it is not delivered once Attempts or SystemRetries move past the ones it was
	// reported for, or once the task is terminal.
	// +optional
	Address *ActionAddress `json:"address,omitempty"`

	// SignalledBy identifies the principal that signalled the condition.
	// +optional
	SignalledBy string `json:"signalledBy,omitempty"`

	// SignalledAt is when the signal was received.
	// +optional
	SignalledAt *metav1.Time `json:"signalledAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Run",type="string",JSONPath=".spec.runName"
// +kubebuilder:printcolumn:name="Action",type="string",JSONPath=".spec.actionName"
// +kubebuilder:printcolumn:name="TaskType",type="string",JSONPath=".spec.taskType"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.conditions[?(@.type=='Progressing')].reason"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Progressing",type="string",JSONPath=".status.conditions[?(@.type=='Progressing')].status",priority=1
// +kubebuilder:printcolumn:name="Succeeded",type="string",JSONPath=".status.conditions[?(@.type=='Succeeded')].status",priority=1
// +kubebuilder:printcolumn:name="Failed",type="string",JSONPath=".status.conditions[?(@.type=='Failed')].status",priority=1

// TaskAction is the Schema for the taskactions API
type TaskAction struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of TaskAction
	// +required
	Spec TaskActionSpec `json:"spec"`

	// status defines the observed state of TaskAction
	// +optional
	Status TaskActionStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// TaskActionList contains a list of TaskAction
type TaskActionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TaskAction `json:"items"`
}

func init() {
	SchemeBuilder.Register(&TaskAction{}, &TaskActionList{})
}
