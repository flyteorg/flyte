package k8s

import (
	"context"
	stderrors "errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/ioutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/gpufault"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	pluginsUtils "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils"
	stdErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
)

const pluginStateVersion = 1

const (
	// codeResourceDeletedExternally is the failure reported when the plugin's resource is
	// gone from the cluster before the plugin saw it end.
	codeResourceDeletedExternally = "ResourceDeletedExternally"
	// codeUnexpectedObjectDeletion is the failure reported when the plugin's resource is
	// being deleted while the plugin still considers it running.
	codeUnexpectedObjectDeletion = "UnexpectedObjectDeletion"
	// codePreviousResourceStuckTerminating is the failure reported when a launch has waited
	// too long for the previous incarnation of its resource to finish terminating.
	codePreviousResourceStuckTerminating = "PreviousResourceStuckTerminating"
	// stoppedEventReason is the reason of the event Kueue's job framework records on a pod
	// it stops, carrying the same message it puts on the pod's TerminationTarget condition.
	stoppedEventReason = "Stopped"
)

// PluginPhase tracks the high-level phase of the PluginManager's state machine.
type PluginPhase uint8

const (
	PluginPhaseNotStarted PluginPhase = iota
	PluginPhaseStarted
)

// PluginState is the state persisted by the PluginManager between reconciliation rounds.
type PluginState struct {
	Phase               PluginPhase
	K8sPluginState      k8s.PluginState
	LastEventUpdate     time.Time
	LastEventRecordedAt time.Time
}

var _ pluginsCore.Plugin = &PluginManager{}

// PluginManager wraps a k8s.Plugin to implement pluginsCore.Plugin. It manages the lifecycle
// of creating, monitoring, aborting, and finalizing Kubernetes resources for task execution.
type PluginManager struct {
	id         string
	plugin     k8s.Plugin
	kubeClient pluginsCore.KubeClient

	// eventWatcher is shared by every PluginManager in the executor. Nil disables event lookups.
	eventWatcher ObjectEventWatcher

	// quotaBackoff is shared by every PluginManager in the executor. Nil disables it.
	quotaBackoff *QuotaBackoff
}

// PluginManagerOption configures optional PluginManager behavior.
type PluginManagerOption func(*PluginManager)

// WithQuotaBackoff makes the PluginManager hold back pod creates in namespaces whose
// ResourceQuota recently rejected a pod. The backoff should be shared by every
// PluginManager in the executor.
func WithQuotaBackoff(backoff *QuotaBackoff) PluginManagerOption {
	return func(pm *PluginManager) {
		pm.quotaBackoff = backoff
	}
}

// NewPluginManager creates a PluginManager that wraps a k8s.Plugin. eventWatcher is the
// executor-wide watcher it reads object events from, and may be nil.
func NewPluginManager(
	id string,
	plugin k8s.Plugin,
	kubeClient pluginsCore.KubeClient,
	eventWatcher ObjectEventWatcher,
	opts ...PluginManagerOption,
) *PluginManager {
	pm := &PluginManager{
		id:           id,
		plugin:       plugin,
		kubeClient:   kubeClient,
		eventWatcher: eventWatcher,
	}
	for _, opt := range opts {
		opt(pm)
	}
	return pm
}

func (pm *PluginManager) GetID() string {
	return pm.id
}

func (pm *PluginManager) GetProperties() pluginsCore.PluginProperties {
	props := pm.plugin.GetProperties()
	return pluginsCore.PluginProperties{
		GeneratedNameMaxLength: props.GeneratedNameMaxLength,
	}
}

func (pm *PluginManager) addObjectMetadata(taskCtx pluginsCore.TaskExecutionMetadata, o client.Object, cfg *config.K8sPluginConfig, taskTemplate *core.TaskTemplate) {
	// Task-level metadata goes on the object itself (the pod, or the CR for CRD-backed tasks),
	// while pod template metadata only reaches the CR's pods.
	k8sMetadata := taskTemplate.GetMetadata().GetMetadata()

	o.SetNamespace(taskCtx.GetNamespace())
	o.SetAnnotations(pluginsUtils.UnionMaps(cfg.DefaultAnnotations, o.GetAnnotations(), k8sMetadata.GetAnnotations(), pluginsUtils.CopyMap(taskCtx.GetAnnotations())))
	o.SetLabels(pluginsUtils.UnionMaps(cfg.DefaultLabels, o.GetLabels(), k8sMetadata.GetLabels(), pluginsUtils.CopyMap(taskCtx.GetLabels())))
	name := taskCtx.GetTaskExecutionID().GetGeneratedName()
	if pm.plugin.GetProperties().GeneratedNameMaxLength != nil {
		if truncatedName, err := taskCtx.GetTaskExecutionID().GetGeneratedNameWith(0, *pm.plugin.GetProperties().GeneratedNameMaxLength); err == nil {
			name = truncatedName
		}
	}
	o.SetName(name)

	if !pm.plugin.GetProperties().DisableInjectOwnerReferences && !cfg.DisableInjectOwnerReferences {
		o.SetOwnerReferences([]metav1.OwnerReference{taskCtx.GetOwnerReference()})
	}

	if cfg.InjectFinalizer && !pm.plugin.GetProperties().DisableInjectFinalizer {
		f := append(o.GetFinalizers(), "flyte/flytek8s")
		o.SetFinalizers(f)
	}

	if errs := validation.IsDNS1123Subdomain(o.GetName()); len(errs) > 0 {
		o.SetName(pluginsUtils.ConvertToDNS1123SubdomainCompatibleString(o.GetName()))
	}
}

func (pm *PluginManager) launchResource(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
	o, err := pm.plugin.BuildResource(ctx, tCtx)
	if err != nil {
		return pluginsCore.UnknownTransition, err
	}

	taskTemplate, err := tCtx.TaskReader().Read(ctx)
	if err != nil {
		logger.Errorf(ctx, "Failed to read task template. Error: %v", err)
		return pluginsCore.UnknownTransition, err
	}

	pm.addObjectMetadata(tCtx.TaskExecutionMetadata(), o, config.GetK8sPluginConfig(), taskTemplate)
	logger.Infof(ctx, "Creating Object: Type:[%v], Object:[%v/%v]", o.GetObjectKind().GroupVersionKind(), o.GetNamespace(), o.GetName())

	// Only pods take part in the quota backoff: their quota usage can be read off the spec,
	// while a custom resource's pods are created, and admitted, by its operator.
	pod, backoff := o.(*v1.Pod)
	backoff = backoff && pm.quotaBackoff != nil
	if backoff {
		if reason, held := pm.quotaBackoff.holdBack(o.GetNamespace(), podQuotaUsage(pod)); held {
			logger.Debugf(ctx, "Holding back pod create during the quota backoff of namespace %s", o.GetNamespace())
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoWaitingForResources(
				time.Now(), pluginsCore.DefaultPhaseVersion, reason)), nil
		}
	}

	err = pm.kubeClient.GetClient().Create(ctx, o)
	if err == nil && backoff {
		pm.quotaBackoff.admitted(o.GetNamespace())
	}
	if k8serrors.IsAlreadyExists(err) && !pm.canAdoptExisting(ctx, o) {
		// The name is taken by the previous incarnation of this resource, still draining
		// its grace period after a system retry aborted it. It is not this launch's
		// resource: adopting it would only rediscover its deletion next round, abort and
		// reset again, and land back here, once per reconcile until it is gone, reporting
		// the same failure to the user each time. Wait for the name to free up instead,
		// but not forever: a resource stuck terminating well past its grace period (an
		// unreachable node, a finalizer that never clears) may never free it, so fail the
		// launch and let the system-retry budget bound it.
		if stuckFor, stuck := stuckTerminating(o, config.GetK8sPluginConfig().TerminatingResourceGracePeriod.Duration); stuck {
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
				codePreviousResourceStuckTerminating,
				fmt.Sprintf("previous resource [%s] is still terminating %s past its deletion grace period",
					client.ObjectKeyFromObject(o), stuckFor.Round(time.Second)),
				nil)), nil
		}
		if o.GetDeletionTimestamp() == nil {
			// The resource under the name could not be read, or was gone by the time it
			// was: nothing was seen draining, so the wait has no known cause. The next
			// round creates the resource or reads it again.
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoWaitingForResources(
				time.Now(), pluginsCore.DefaultPhaseVersion, "could not read the existing resource; retrying")), nil
		}
		return pluginsCore.DoTransition(pluginsCore.PhaseInfoWaitingForResources(
			time.Now(), pluginsCore.DefaultPhaseVersion, "waiting for the previous resource to be deleted").
			WithReasonCode(pluginsCore.ReasonCodePreviousResourceTerminating)), nil
	}
	if err != nil && !k8serrors.IsAlreadyExists(err) {
		if k8serrors.IsForbidden(err) {
			if isQuotaExceeded(err) {
				if quotaRequestExceedsHardLimit(err) {
					return pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("QuotaRequestExceedsHardLimit",
						fmt.Sprintf("resource request exceeds a hard quota limit and cannot fit even without other usage: %v", err), nil)), nil
				}
				if backoff {
					pm.quotaBackoff.rejected(o.GetNamespace(), err)
				}
				// The task's queued timeout bounds this wait.
				logger.Infof(ctx, "Waiting for resource quota admission: %v", err)
				return pluginsCore.DoTransition(pluginsCore.PhaseInfoWaitingForResources(
					time.Now(), pluginsCore.DefaultPhaseVersion, quotaWaitReason(err)).
					WithReasonCode(pluginsCore.ReasonCodeNamespaceQuota)), nil
			}
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailure("RuntimeFailure", err.Error(), nil)), nil
		}
		if k8serrors.IsRequestEntityTooLargeError(err) {
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("EntityTooLarge", err.Error(), nil)), nil
		}
		// Admission/validation rejections (e.g. a generated object or derived child name
		// exceeding k8s length limits) are deterministic: retrying re-submits the identical
		// object and fails the same way, leaving the execution stuck RUNNING. Fast-fail
		// instead of looping via UnknownTransition.
		if k8serrors.IsInvalid(err) {
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("InvalidResource", err.Error(), nil)), nil
		}
		// Same for HTTP 400, which is what a validating admission webhook returns when it
		// rejects the spec outright. Distinct code from InvalidResource because a webhook
		// rejection and a field the apiserver itself found invalid are different diagnoses.
		if k8serrors.IsBadRequest(err) {
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("BadRequest", err.Error(), nil)), nil
		}
		reason := k8serrors.ReasonForError(err)
		logger.Errorf(ctx, "Failed to launch job, system error. err: %v", err)
		return pluginsCore.UnknownTransition, errors.Wrapf(stdErrors.ErrorCode(reason), err, "failed to create resource")
	}

	return pluginsCore.DoTransition(pluginsCore.PhaseInfoQueued(time.Now(), pluginsCore.DefaultPhaseVersion, "task submitted to K8s")), nil
}

func isQuotaExceeded(err error) bool {
	var status k8serrors.APIStatus
	if !k8serrors.IsForbidden(err) || !stderrors.As(err, &status) {
		return false
	}
	_, reason, found := strings.Cut(status.Status().Message, " is forbidden: ")
	return found && strings.HasPrefix(reason, quotaWaitReasonPrefix)
}

const quotaWaitReasonPrefix = "exceeded quota: "

// quotaWaitReason names the quota and the resources over it, leaving out usage so the
// reason stays the same across rounds.
func quotaWaitReason(err error) string {
	var status k8serrors.APIStatus
	if !stderrors.As(err, &status) {
		return strings.TrimSuffix(quotaWaitReasonPrefix, ": ")
	}
	_, reason, _ := strings.Cut(status.Status().Message, " is forbidden: ")
	reason = strings.TrimPrefix(reason, quotaWaitReasonPrefix)
	name, details, _ := strings.Cut(reason, ", requested: ")
	_, limited, found := strings.Cut(details, ", limited: ")
	if !found {
		return quotaWaitReasonPrefix + name
	}
	var resources []string
	for _, entry := range strings.Split(limited, ",") {
		if resourceName, _, ok := strings.Cut(strings.TrimSpace(entry), "="); ok && resourceName != "" {
			resources = append(resources, resourceName)
		}
	}
	if len(resources) == 0 {
		return quotaWaitReasonPrefix + name
	}
	sort.Strings(resources)
	return fmt.Sprintf("%s%s (%s)", quotaWaitReasonPrefix, name, strings.Join(resources, ","))
}

func quotaRequestExceedsHardLimit(err error) bool {
	var status k8serrors.APIStatus
	if !stderrors.As(err, &status) {
		return false
	}
	_, usage, found := strings.Cut(status.Status().Message, ", requested: ")
	if !found {
		return false
	}
	requested, usage, found := strings.Cut(usage, ", used: ")
	if !found {
		return false
	}
	_, limited, found := strings.Cut(usage, ", limited: ")
	if !found {
		return false
	}
	requests, valid := parseQuotaResources(requested)
	if !valid {
		return false
	}
	limits, valid := parseQuotaResources(limited)
	if !valid {
		return false
	}
	for name, request := range requests {
		if limit, exists := limits[name]; exists && request.Cmp(limit) > 0 {
			return true
		}
	}
	return false
}

func parseQuotaResources(value string) (v1.ResourceList, bool) {
	resources := make(v1.ResourceList)
	for _, entry := range strings.Split(value, ",") {
		name, amount, found := strings.Cut(strings.TrimSpace(entry), "=")
		if !found || name == "" {
			return nil, false
		}
		quantity, err := resource.ParseQuantity(amount)
		if err != nil || quantity.Sign() < 0 {
			return nil, false
		}
		key := v1.ResourceName(name)
		if _, exists := resources[key]; exists {
			return nil, false
		}
		resources[key] = quantity
	}
	return resources, true
}

// canAdoptExisting reports whether the resource a launch collided with can stand in for
// the one it meant to create: it is there and not being deleted. That is the resource of
// a launch whose state did not persist. A resource on its way out is not, and neither is
// one that cannot be read; the next round can tell. o is overwritten with what the
// cluster holds under its name.
func (pm *PluginManager) canAdoptExisting(ctx context.Context, o client.Object) bool {
	if err := pm.kubeClient.GetClient().Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return false
	}
	return o.GetDeletionTimestamp() == nil
}

// stuckTerminating reports how long o has been terminating past the end of its deletion
// grace period, and whether that exceeds gracePeriod. A resource that could not be read
// carries no deletion timestamp and is never stuck; a zero gracePeriod disables the bound.
func stuckTerminating(o client.Object, gracePeriod time.Duration) (time.Duration, bool) {
	deletion := o.GetDeletionTimestamp()
	if gracePeriod <= 0 || deletion == nil {
		return 0, false
	}
	stuckFor := time.Since(deletion.Time)
	return stuckFor, stuckFor > gracePeriod
}

func (pm *PluginManager) getResource(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) (client.Object, error) {
	o, err := pm.plugin.BuildIdentityResource(ctx, tCtx.TaskExecutionMetadata())
	if err != nil {
		logger.Errorf(ctx, "Failed to build the Resource with name: %v. Error: %v",
			tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetGeneratedName(), err)
		return nil, err
	}
	// Identity only needs name and namespace; reading the template here would let a malformed one block Abort/Finalize cleanup.
	pm.addObjectMetadata(tCtx.TaskExecutionMetadata(), o, config.GetK8sPluginConfig(), nil)
	return o, nil
}

func (pm *PluginManager) checkResourcePhase(ctx context.Context, tCtx pluginsCore.TaskExecutionContext, o client.Object, k8sPluginState *k8s.PluginState) (pluginsCore.Transition, error) {
	nsName := k8stypes.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}

	if err := pm.getResourceState(ctx, nsName, o); err != nil {
		if k8serrors.IsNotFound(err) || k8serrors.IsGone(err) || k8serrors.IsResourceExpired(err) {
			logger.Warningf(ctx, "Failed to find the Resource with name: %v. Error: %v", nsName, err)
			failureReason := fmt.Sprintf("resource not found, name [%s]. reason: %s", nsName.String(), err.Error())
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(codeResourceDeletedExternally, failureReason, nil)), nil
		}
		logger.Warningf(ctx, "Failed to retrieve Resource Details with name: %v. Error: %v", nsName, err)
		return pluginsCore.UnknownTransition, err
	}

	reader := actionReader{
		Reader:    pm.kubeClient.GetClient(),
		namespace: o.GetNamespace(),
		podLabels: flytek8s.AttemptIdentityLabels(tCtx.TaskExecutionMetadata()),
	}
	pCtx := newPluginContext(tCtx, k8sPluginState, reader)
	p, err := pm.plugin.GetTaskPhase(ctx, pCtx, o)
	if err != nil {
		logger.Warnf(ctx, "failed to check status of resource in plugin [%s], with error: %s", pm.GetID(), err.Error())
		return pluginsCore.UnknownTransition, err
	}

	if p.Phase() == k8sPluginState.Phase && p.Version() < k8sPluginState.PhaseVersion {
		p = p.WithVersion(k8sPluginState.PhaseVersion)
	}

	if p.Phase() == pluginsCore.PhaseSuccess {
		var opReader io.OutputReader
		if pCtx.ow == nil {
			opReader = ioutils.NewRemoteFileOutputReader(ctx, tCtx.DataStore(), tCtx.OutputWriter(), 0)
		} else {
			opReader = pCtx.ow.GetReader()
		}
		y, err := opReader.IsError(ctx)
		if err != nil {
			return pluginsCore.UnknownTransition, err
		}
		if y {
			taskErr, err := opReader.ReadError(ctx)
			if err != nil {
				return pluginsCore.UnknownTransition, err
			}

			if taskErr.ExecutionError == nil {
				taskErr.ExecutionError = &core.ExecutionError{Kind: core.ExecutionError_UNKNOWN, Code: "Unknown", Message: "Unknown"}
			}
			var phase pluginsCore.Phase
			if taskErr.IsRecoverable {
				phase = pluginsCore.PhaseRetryableFailure
			} else {
				phase = pluginsCore.PhasePermanentFailure
			}
			return pluginsCore.DoTransitionType(
				pluginsCore.TransitionTypeEphemeral,
				pluginsCore.PhaseInfoFailed(phase, taskErr.ExecutionError, p.Info()),
			), nil
		}

		if err := tCtx.OutputWriter().Put(ctx, opReader); err != nil {
			// Outputs over the download limit stay over it, so retrying can't help.
			if storage.IsExceedsLimit(err) {
				return pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("OutputsTooLarge", err.Error(), p.Info())), nil
			}
			// Nothing writes outputs.pb for a raw container that declares no outputs:
			// co-pilot only adds its uploader when there are outputs to upload.
			if storage.IsNotFound(err) {
				declared, readErr := declaresOutputs(ctx, tCtx)
				if readErr != nil {
					return pluginsCore.UnknownTransition, readErr
				}
				if !declared {
					return pluginsCore.DoTransition(p), nil
				}
			}
			return pluginsCore.UnknownTransition, err
		}
		return pluginsCore.DoTransition(p), nil
	}

	return pluginsCore.DoTransition(p), nil
}

// apiReaderProvider is implemented by KubeClients that can bypass the cache, such as the
// controller-runtime manager.
type apiReaderProvider interface {
	GetAPIReader() client.Reader
}

// getResourceState reads o from the cache, falling back to the API server on a miss. The cache
// can lag behind a just-created resource or be mid re-list, and treating that as a deletion
// relaunches the resource in a loop until the system retries run out. If the API read is
// forbidden, the cache result is used.
func (pm *PluginManager) getResourceState(ctx context.Context, nsName k8stypes.NamespacedName, o client.Object) error {
	err := pm.kubeClient.GetClient().Get(ctx, nsName, o)
	if !k8serrors.IsNotFound(err) && !k8serrors.IsGone(err) && !k8serrors.IsResourceExpired(err) {
		return err
	}
	apiReader, ok := pm.kubeClient.(apiReaderProvider)
	if !ok {
		return err
	}
	if apiErr := apiReader.GetAPIReader().Get(ctx, nsName, o); !k8serrors.IsForbidden(apiErr) {
		return apiErr
	}
	return err
}

func declaresOutputs(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) (bool, error) {
	task, err := tCtx.TaskReader().Read(ctx)
	if err != nil {
		return false, fmt.Errorf("reading task template: %w", err)
	}
	return len(task.GetInterface().GetOutputs().GetVariables()) > 0, nil
}

// Handle implements pluginsCore.Plugin. It is invoked for every reconciliation round.
func (pm *PluginManager) Handle(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
	pluginState := PluginState{}
	if v, err := tCtx.PluginStateReader().Get(&pluginState); err != nil {
		if v != pluginStateVersion {
			// Failing to read plugin state is deterministic, the stored bytes don't
			// change between reconciles, so fail permanently instead of retrying.
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemFailureWithCleanup(errors.CorruptedPluginState,
				fmt.Sprintf("plugin state version mismatch expected [%d] got [%d]", pluginStateVersion, v), nil)), nil
		}
		return pluginsCore.UnknownTransition, errors.Wrapf(errors.CorruptedPluginState, err, "Failed to read unmarshal custom state")
	}

	var err error
	var transition pluginsCore.Transition
	pluginPhase := pluginState.Phase
	var resource client.Object

	if pluginState.Phase == PluginPhaseNotStarted {
		transition, err = pm.launchResource(ctx, tCtx)
		if err == nil && transition.Info().Phase() == pluginsCore.PhaseQueued {
			pluginPhase = PluginPhaseStarted
		}
	} else {
		o, getErr := pm.getResource(ctx, tCtx)
		if getErr != nil {
			transition, err = pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("BadTaskDefinition",
				fmt.Sprintf("Failed to build resource, caused by: %s", getErr.Error()), nil)), nil
		} else {
			resource = o
			transition, err = pm.checkResourcePhase(ctx, tCtx, o, &pluginState.K8sPluginState)
		}
	}

	if err != nil {
		return transition, err
	}

	phaseInfo := transition.Info()
	lastEventUpdate := pluginState.LastEventUpdate
	lastEventRecordedAt := pluginState.LastEventRecordedAt
	if resource != nil {
		phaseInfo, lastEventUpdate, lastEventRecordedAt = pm.attachRecentObjectEvents(
			resource,
			phaseInfo,
			pluginState.K8sPluginState,
			lastEventUpdate,
			lastEventRecordedAt,
		)
		phaseInfo = pm.classifyExternalTermination(resource, phaseInfo)
		phaseInfo = pm.classifyGpuFailure(ctx, tCtx, resource, phaseInfo)
		transition.SetInfo(phaseInfo)
	}

	newPluginState := PluginState{
		Phase: pluginPhase,
		K8sPluginState: k8s.PluginState{
			Phase:        phaseInfo.Phase(),
			PhaseVersion: phaseInfo.Version(),
			Reason:       phaseInfo.Reason(),
		},
		LastEventUpdate:     lastEventUpdate,
		LastEventRecordedAt: lastEventRecordedAt,
	}
	if pluginState != newPluginState {
		if err := tCtx.PluginStateWriter().Put(pluginStateVersion, &newPluginState); err != nil {
			return pluginsCore.UnknownTransition, err
		}
	}

	return transition, nil
}

func (pm *PluginManager) attachRecentObjectEvents(
	resource client.Object,
	phaseInfo pluginsCore.PhaseInfo,
	lastObservedState k8s.PluginState,
	lastEventUpdate time.Time,
	lastEventRecordedAt time.Time,
) (pluginsCore.PhaseInfo, time.Time, time.Time) {
	if pm.eventWatcher == nil || resource == nil {
		return phaseInfo, lastEventUpdate, lastEventRecordedAt
	}

	info := phaseInfo.Info()
	if info == nil {
		return phaseInfo, lastEventUpdate, lastEventRecordedAt
	}

	recentEvents := pm.eventWatcher.List(objectKeyFor(resource), lastEventUpdate, lastEventRecordedAt)
	resourceUID := resource.GetUID()
	reasonCount := len(info.AdditionalReasons)

	// A reason carries its GPU fault as data only when the event passes the same trust
	// rule classification applies, so nobody downstream has to read it out of the text.
	pod, isPod := gpuFaultPod(resource)
	for _, event := range recentEvents {
		// A replacement resource can reuse the same cache key.
		if resourceUID != "" && event.RegardingUID != "" && event.RegardingUID != resourceUID {
			continue
		}
		reason := pluginsCore.ReasonInfo{
			Reason:     event.Message,
			OccurredAt: &event.CreatedAt,
		}
		if isPod {
			reason.GpuFault = gpufault.FromPodEvent(asPodEvent(event), pod)
		}
		info.AdditionalReasons = append(info.AdditionalReasons, reason)
		lastEventUpdate = event.CreatedAt
		lastEventRecordedAt = event.RecordedAt
	}

	if len(info.AdditionalReasons) > reasonCount &&
		phaseInfo.Phase() == lastObservedState.Phase && phaseInfo.Version() <= lastObservedState.PhaseVersion {
		phaseInfo = phaseInfo.WithVersion(lastObservedState.PhaseVersion + 1)
	}

	return phaseInfo, lastEventUpdate, lastEventRecordedAt
}

func objectKeyFor(resource client.Object) watchedObjectKey {
	return watchedObjectKey{
		Namespace: resource.GetNamespace(),
		Name:      resource.GetName(),
		Kind:      resource.GetObjectKind().GroupVersionKind().Kind,
	}
}

// observedFault is a fault recorded against one pod, kept with the times that order it and
// the pod it was observed on. The pod name is what tells the user which worker of a
// distributed job the fault happened on.
type observedFault struct {
	fault *core.GpuFault
	// createdAt is when the fault's event was first created, on the API server's clock,
	// which is the one clock every node's events share. It is what orders faults gathered
	// from several pods into the single sequence ClassifyFailure expects, so that the
	// first fault of a severity is the earliest.
	createdAt time.Time
	podName   string
}

// classifyGpuFailure folds the GPU faults recorded against a failed attempt's pods into
// the failure the plugin reported, so that a fault the node saw becomes the code and the
// message the user reads. Anything that is not a failure is left alone.
//
// The pods it looks at are the tracked resource itself when the plugin tracks a Pod, and
// otherwise the child pods the plugin names through k8s.ChildPodDiscovery. A plugin that
// tracks a CRD and does not implement that interface contributes no pods and so no faults,
// which is exactly what it did before the interface existed.
func (pm *PluginManager) classifyGpuFailure(
	ctx context.Context,
	tCtx pluginsCore.TaskExecutionContext,
	resource client.Object,
	phaseInfo pluginsCore.PhaseInfo,
) pluginsCore.PhaseInfo {
	if pm.eventWatcher == nil || resource == nil || !phaseInfo.Phase().IsFailure() {
		return phaseInfo
	}

	// Every event cached for a pod, not only the ones since the last watermark: the Xid
	// that killed the task is usually recorded rounds before the pod's status catches up
	// with it, and by then the watermark has moved past it. What bounds the search is the
	// identity and the recency of each event.
	//
	// The attempt's own failure time is what a child pod's anchor is bounded by, and what
	// stands in for a pod that offers nothing better. Every CRD plugin stamps it with the
	// time of the reconcile that noticed the failure rather than with anything the kubelet
	// recorded, which is why each pod is anchored on itself below.
	attemptFailedAt := phaseInfoOccurredAt(phaseInfo)

	// A plugin that tracks the Pod is looking at the pod the failure is already reported
	// against, so naming it again would tell the user nothing. Only a CRD's child pods
	// need naming, which is what namesTheFaultingPod tracks.
	var observed []observedFault
	namesTheFaultingPod := false
	if pod, isPod := resource.(*v1.Pod); isPod {
		observed = pm.faultsOnPod(
			ctx, objectKeyFor(resource), gpufault.Pod{UID: string(pod.UID), NodeName: pod.Spec.NodeName}, flytek8s.PodFailureTime(pod, attemptFailedAt))
	} else {
		observed = pm.faultsOnChildPods(ctx, tCtx, resource, attemptFailedAt)
		namesTheFaultingPod = true
	}
	if len(observed) == 0 {
		return phaseInfo
	}

	// ClassifyFailure reads the list as a sequence in time, taking the first fault of the
	// severity it settles on. Faults gathered from several pods arrive grouped by pod, so
	// they have to be put back in order for first to mean earliest. The order is on when
	// each fault was first recorded, not on when it was last seen: a fault that is still
	// repeating has a later last observation than a one-shot fault that followed it, and
	// ordering on that would let a downstream symptom outrank the root cause.
	sort.SliceStable(observed, func(i, j int) bool {
		return observed[i].createdAt.Before(observed[j].createdAt)
	})

	faults := make([]*core.GpuFault, 0, len(observed))
	for _, o := range observed {
		faults = append(faults, o.fault)
	}

	classified := gpufault.ClassifyFailure(phaseInfo, faults)
	if namesTheFaultingPod {
		classified = attachFaultingPod(ctx, classified, observed)
	}
	return classified
}

// attachFaultingPod names the one pod whose fault the classification settled on. The fault
// sentence carries the Xid, the GPU and the node but not the pod, which on a job with many
// workers is not enough to act on, and the pod is not part of the fault contract itself
// because a fault reported as an event on a pod already says which pod it is about to
// anyone reading the event.
//
// Only the fault that decided the verdict is named. Naming every pod that saw any fault
// would put a misleading reason on a failure the faults did not explain, for example a
// plain OOMKilled that a warning happened to coincide with, and would emit one cluster
// event per pod when a whole node's worth of GPUs faults at once.
func attachFaultingPod(
	ctx context.Context,
	phaseInfo pluginsCore.PhaseInfo,
	observed []observedFault,
) pluginsCore.PhaseInfo {
	info := phaseInfo.Info()

	// The fault the classification settled on is the one it put on the error. Its presence
	// is the only reliable sign that a fault was folded in: the code is not, because
	// ClassifyFailure only replaces a code the plugin had no real opinion about, and the
	// CRD plugins all report codes of their own (TaskFailedWithError, DownstreamSystemError,
	// a JobSet condition reason) which it correctly leaves alone.
	settled := phaseInfo.Err().GetGpuFault()
	if info == nil || settled == nil {
		return phaseInfo
	}

	// A warning rides along as data without deciding anything, so the failure is still
	// whatever the plugin said it was. Pointing at a pod there would send the user after
	// hardware that did not cause their failure.
	if fault, _ := gpufault.FromProto(settled); fault.Severity == gpufault.SeverityWarn {
		return phaseInfo
	}

	// Matching the settled fault back by identity finds the pod it came from without
	// repeating the precedence rules. It holds only while ClassifyFailure passes the very
	// same fault through rather than a copy of it, which is pinned by a test.
	for _, o := range observed {
		if o.fault != settled || o.podName == "" {
			continue
		}
		occurredAt := o.createdAt
		info.AdditionalReasons = append(info.AdditionalReasons, pluginsCore.ReasonInfo{
			Reason:     fmt.Sprintf("GPU fault recorded on pod %s", o.podName),
			OccurredAt: &occurredAt,
		})
		return phaseInfo
	}

	// The fault came from one of these pods, so failing to find it again means the identity
	// the match relies on has been broken upstream. Say so rather than quietly dropping the
	// one piece of information that tells the user which worker to look at.
	logger.Warnf(ctx, "GPU fault classified for %s but no observed pod matched it; the faulting pod cannot be named",
		phaseInfo.Err().GetCode())
	return phaseInfo
}

// faultsOnChildPods gathers the faults recorded against the pods an operator expanded from
// the resource this plugin tracks. A plugin that cannot name its child pods, either because
// it does not implement the interface or because it declined for this resource, contributes
// nothing: there is no safe wider search, since an operator's child pod names carry a random
// suffix and the events are cached under those names.
func (pm *PluginManager) faultsOnChildPods(
	ctx context.Context,
	tCtx pluginsCore.TaskExecutionContext,
	resource client.Object,
	failureAt time.Time,
) []observedFault {
	discovery, ok := pm.plugin.(k8s.ChildPodDiscovery)
	if !ok || tCtx == nil {
		return nil
	}

	tracked := fmt.Sprintf("%s/%s", resource.GetNamespace(), resource.GetName())

	selector, err := discovery.ChildPods(ctx, tCtx.TaskExecutionMetadata(), resource)
	if err != nil {
		logger.Warnf(ctx, "plugin [%s] failed to name the child pods of %s: %v", pm.GetID(), tracked, err)
		return nil
	}
	if selector == nil {
		logger.Debugf(ctx, "plugin [%s] did not name the child pods of %s, so its GPU faults are not classified",
			pm.GetID(), tracked)
		return nil
	}

	podList := &v1.PodList{}
	listOptions := []client.ListOption{
		client.InNamespace(resource.GetNamespace()),
		client.MatchingLabelsSelector{Selector: selector},
	}
	if err := pm.kubeClient.GetClient().List(ctx, podList, listOptions...); err != nil {
		logger.Warnf(ctx, "failed to list the child pods of %s for GPU fault classification: %v", tracked, err)
		return nil
	}
	if len(podList.Items) == 0 {
		// The pods are gone by the time the failure is classified, most often because the
		// operator tore them down with the job. Nothing can be recovered: the events are
		// cached under pod names that are not derivable without the pods.
		logger.Debugf(ctx, "no child pods left for %s matching %s, so any GPU fault on them is not classified",
			tracked, selector.String())
		return nil
	}

	var observed []observedFault
	for i := range podList.Items {
		pod := &podList.Items[i]
		// A worker that finished its work cannot be the reason the job failed. It may
		// still have logged a fault mid-run, and crediting that to another pod's failure
		// would turn a plain user error into a hardware one. A pod that is still running
		// is kept: a worker wedged on a GPU that fell off the bus is exactly the case
		// this path exists for.
		if podSucceeded(pod) {
			continue
		}
		podKey := watchedObjectKey{Namespace: pod.Namespace, Name: pod.Name, Kind: "Pod"}
		observed = append(observed, pm.faultsOnPod(ctx, podKey, gpufault.Pod{UID: string(pod.UID), NodeName: pod.Spec.NodeName}, childPodFailureTime(pod, failureAt))...)
	}
	return observed
}

// podSucceeded reports whether this pod finished its work. The phase is the kubelet's own
// verdict; the container checks below catch the pod whose work is done but whose phase has
// not caught up, or never will.
//
// What settles it is the container running the task's own work. A worker that finished
// cleanly can be held Running indefinitely by a sidecar that does not know to stop, which
// is what a legacy-injected service mesh proxy does, and judging such a pod by all its
// containers would call it unfinished forever. The reverse matters just as much: a helper
// container that exited first must not make a pod look finished while the real work is
// still running, or still crash-looping.
//
// Only a declared primary container counts. When nobody declared one there is nothing to
// tell the work apart from its helpers, so the older rule stands: every container has to
// have exited cleanly.
func podSucceeded(pod *v1.Pod) bool {
	if pod.Status.Phase == v1.PodSucceeded {
		return true
	}
	if pod.Status.Phase != v1.PodRunning || len(pod.Status.ContainerStatuses) == 0 {
		return false
	}

	if primary := flytek8s.DeclaredPrimaryContainerName(pod); primary != "" {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != primary {
				continue
			}
			terminated := status.State.Terminated
			return terminated != nil && terminated.ExitCode == 0
		}
		// The declared primary is not among the statuses yet. Nothing is known about the
		// work, so fall through rather than guess.
	}

	for _, status := range pod.Status.ContainerStatuses {
		terminated := status.State.Terminated
		if terminated == nil || terminated.ExitCode != 0 {
			return false
		}
	}
	return true
}

// childPodFailureTime is podFailureTime bounded by the attempt's own failure.
//
// A child pod is anchored on itself, so a worker that died an hour before the operator
// admitted the job had failed is judged against its own death, which is the whole point of
// anchoring per pod. What it must not do is anchor later than the failure: an operator
// tearing its pods down long after the job failed would otherwise let faults recorded in
// the meantime explain it, and the slack after the failure is deliberately small. The risk
// the earlier direction leaves, a fault from a pod's earlier life explaining an unrelated
// failure, is what excluding succeeded pods above bounds.
func childPodFailureTime(pod *v1.Pod, failureAt time.Time) time.Time {
	anchor := flytek8s.PodFailureTime(pod, failureAt)

	// A plugin that reported no failure time at all still has to be bounded, or a pod the
	// operator has not finished tearing down anchors at the moment of this reconcile and
	// sweeps in every fault the node has recorded since. Now is the closest thing to the
	// failure there is in that case, and PodFailureTime has already used it as its own last
	// resort, so the two agree.
	bound := failureAt
	if bound.IsZero() {
		bound = time.Now()
	}
	if anchor.After(bound) {
		return bound
	}
	return anchor
}

// faultsOnPod reads the faults recorded against one pod.
//
// It takes every event cached for the pod, not only the ones since the last watermark: the
// Xid that killed the task is usually recorded rounds before the pod's status catches up
// with it, and by then the watermark has moved past it. What bounds the search is the
// identity and the recency of each event, checked below.
func (pm *PluginManager) faultsOnPod(
	ctx context.Context,
	podKey watchedObjectKey,
	pod gpufault.Pod,
	failureAt time.Time,
) []observedFault {
	events := pm.eventWatcher.List(podKey, time.Time{}, time.Time{})
	if len(events) == 0 {
		return nil
	}

	observed := make([]observedFault, 0, len(events))
	for _, event := range events {
		// Only events the GPU fault emitter wrote, recognized by their reason, are
		// considered; the message prefix alone is free text anyone can put in an event.
		if !gpufault.IsFaultReason(event.Reason) {
			continue
		}
		// Events are cached under the pod's namespace and name, which a recreated pod
		// reuses, so the fault has to have been recorded against this very pod, and
		// from the node the pod ran on. FromPodEvent is where those checks live, along
		// with what is accepted when the pod is gone and its UID and node are unknown.
		fault := gpufault.FromPodEvent(asPodEvent(event), pod)
		if fault == nil {
			if pod.NodeName != "" && event.ReportingNode != pod.NodeName {
				logger.Debugf(context.TODO(),
					"ignoring GPU fault event %q on %s: reported from node %q, not the pod's node %q",
					event.Reason, podKey.Name, event.ReportingNode, pod.NodeName)
			}
			continue
		}
		// The fault is judged from its first to its last observation, both on the clock of
		// the recorder that saw it. Its creation is stamped by the API server when the write
		// lands, which can be after the recorder's last observation and would make a genuine
		// fault look like an inverted interval or like one that started after the failure.
		if !gpufault.RelevantToFailure(event.FirstObservedAt, event.LastObservedAt, failureAt) {
			logger.Debugf(ctx,
				"ignoring GPU fault event %q on %s: active %s to %s, which does not reach the failure at %s",
				event.Reason, podKey.Name, event.FirstObservedAt, event.LastObservedAt, failureAt)
			continue
		}
		observed = append(observed, observedFault{fault: fault, createdAt: event.CreatedAt, podName: podKey.Name})
	}

	return observed
}

// gpuFaultPod is the pod a GPU fault event would be credited to, as gpufault needs it.
// It reports false for anything that is not a pod, which never has faults of its own.
func gpuFaultPod(resource client.Object) (gpufault.Pod, bool) {
	pod, isPod := resource.(*v1.Pod)
	if !isPod {
		return gpufault.Pod{}, false
	}
	return gpufault.Pod{UID: string(pod.GetUID()), NodeName: pod.Spec.NodeName}, true
}

// asPodEvent is the part of a cached event the GPU fault trust rule reads.
func asPodEvent(event *eventInfo) gpufault.PodEvent {
	return gpufault.PodEvent{
		Reason:        event.Reason,
		Message:       event.Message,
		RegardingUID:  string(event.RegardingUID),
		ReportingNode: event.ReportingNode,
	}
}

// classifyExternalTermination folds what an external controller left behind on a pod it
// stopped into the failure this manager reported for the pod's disappearance, so the user
// reads that controller's reason (for Kueue, why the Workload was preempted) instead of a
// bare deletion. Only the two failures the manager reports without looking at the pod are
// touched; a pod the plugin itself classified is left alone, and so is anything that is
// not a failed pod.
//
// A pod caught on its way out still carries the reason as its TerminationTarget
// condition. A pod that is already gone left only its events behind, cached under a name
// a replacement pod reuses, so its Stopped event is credited only when the event's
// regarding UID is the pod's, or when the pod's UID is unknown because it vanished before
// this round reached it (the same trade gpufault.FromPodEvent makes for a fault).
func (pm *PluginManager) classifyExternalTermination(
	resource client.Object,
	phaseInfo pluginsCore.PhaseInfo,
) pluginsCore.PhaseInfo {
	if resource == nil || !phaseInfo.Phase().IsFailure() || phaseInfo.Err() == nil {
		return phaseInfo
	}
	pod, isPod := resource.(*v1.Pod)
	if !isPod {
		return phaseInfo
	}

	switch phaseInfo.Err().GetCode() {
	case codeUnexpectedObjectDeletion:
		c := flytek8s.GetTerminationTarget(pod.Status, flytek8s.GetPrimaryContainerName(pod))
		if c == nil {
			return phaseInfo
		}
		return pluginsCore.PhaseInfoSystemRetryableFailure(
			flytek8s.ExternalTerminationCode(c),
			flytek8s.ExternalTerminationMessage(c),
			phaseInfo.Info(),
		)
	case codeResourceDeletedExternally:
		message, found := pm.stoppedEventMessage(pod)
		if !found {
			return phaseInfo
		}
		execErr := proto.Clone(phaseInfo.Err()).(*core.ExecutionError)
		execErr.Message = fmt.Sprintf("%s; last event [%s]: %s", execErr.GetMessage(), stoppedEventReason, message)
		return pluginsCore.PhaseInfoFailed(phaseInfo.Phase(), execErr, phaseInfo.Info())
	}
	return phaseInfo
}

// stoppedEventMessage is the message of the latest Stopped event recorded against the pod,
// when there is one that can be credited to this pod.
func (pm *PluginManager) stoppedEventMessage(pod *v1.Pod) (string, bool) {
	if pm.eventWatcher == nil {
		return "", false
	}
	var latest *eventInfo
	for _, event := range pm.eventWatcher.List(objectKeyFor(pod), time.Time{}, time.Time{}) {
		if event.Reason != stoppedEventReason || event.RegardingUID == "" {
			continue
		}
		if pod.GetUID() != "" && event.RegardingUID != pod.GetUID() {
			continue
		}
		if latest == nil || event.CreatedAt.After(latest.CreatedAt) {
			latest = event
		}
	}
	if latest == nil {
		return "", false
	}
	return latest.Message, true
}

// phaseInfoOccurredAt is the time the plugin put on the failure, or the zero time when it
// put none there.
func phaseInfoOccurredAt(phaseInfo pluginsCore.PhaseInfo) time.Time {
	if info := phaseInfo.Info(); info != nil && info.OccurredAt != nil {
		return *info.OccurredAt
	}
	return time.Time{}
}

// Abort implements pluginsCore.Plugin. Called when the task should be killed/aborted.
func (pm *PluginManager) Abort(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) error {
	logger.Infof(ctx, "KillTask invoked. We will attempt to delete object [%v].",
		tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetGeneratedName())

	o, err := pm.getResource(ctx, tCtx)
	if err != nil {
		logger.Errorf(ctx, "%v", err)
		return nil
	}

	deleteResource := true
	abortOverride, hasAbortOverride := pm.plugin.(k8s.PluginAbortOverride)

	resourceToFinalize := o
	var behavior k8s.AbortBehavior

	if hasAbortOverride {
		behavior, err = abortOverride.OnAbort(ctx, tCtx, o)
		deleteResource = err == nil && behavior.DeleteResource
		if err == nil && behavior.Resource != nil {
			resourceToFinalize = behavior.Resource
		}
	}

	if err != nil {
		// fall through to error check below
	} else if deleteResource {
		err = pm.kubeClient.GetClient().Delete(ctx, resourceToFinalize)
	} else {
		if behavior.Patch != nil && behavior.Update == nil {
			err = pm.kubeClient.GetClient().Patch(ctx, resourceToFinalize, behavior.Patch.Patch, behavior.Patch.Options...)
		} else if behavior.Patch == nil && behavior.Update != nil {
			err = pm.kubeClient.GetClient().Update(ctx, resourceToFinalize, behavior.Update.Options...)
		} else {
			err = fmt.Errorf("AbortBehavior for resource %v must specify either a Patch or an Update operation if Delete is set to false", resourceToFinalize.GetName())
		}
		if behavior.DeleteOnErr && err != nil {
			logger.Warningf(ctx, "Failed to apply AbortBehavior for resource %v with error %v. Will attempt to delete.", resourceToFinalize.GetName(), err)
			err = pm.kubeClient.GetClient().Delete(ctx, resourceToFinalize)
		}
	}

	if err != nil && !isResourceGone(err) {
		logger.Warningf(ctx, "Failed to abort Resource with name: %v/%v. Error: %v",
			resourceToFinalize.GetNamespace(), resourceToFinalize.GetName(), err)
		return err
	}

	return nil
}

// Finalize implements pluginsCore.Plugin. Called after Handle or Abort to clean up resources.
func (pm *PluginManager) Finalize(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) error {
	o, err := pm.getResource(ctx, tCtx)
	if err != nil {
		logger.Errorf(ctx, "%v", err)
		return nil
	}

	nsName := k8stypes.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}

	// Clear finalizers
	if err := pm.kubeClient.GetClient().Get(ctx, nsName, o); err != nil {
		if isResourceGone(err) {
			return nil
		}
		return err
	}

	if len(o.GetFinalizers()) > 0 {
		o.SetFinalizers([]string{})
		if err := pm.kubeClient.GetClient().Update(ctx, o); err != nil {
			if isResourceGone(err) {
				return nil
			}
			logger.Warningf(ctx, "Failed to clear finalizers for Resource: %v. Error: %v", nsName, err)
			return err
		}
	}

	cfg := config.GetK8sPluginConfig()
	if cfg.DeleteResourceOnFinalize && !pm.plugin.GetProperties().DisableDeleteResourceOnFinalize {
		if err := pm.kubeClient.GetClient().Delete(ctx, o); err != nil {
			if isResourceGone(err) {
				return nil
			}
			logger.Warningf(ctx, "Failed to delete Resource: %v. Error: %v", nsName, err)
			return err
		}
	}

	return nil
}

// isResourceGone reports whether err means the resource no longer exists, including when its CRD was never installed.
func isResourceGone(err error) bool {
	return k8serrors.IsNotFound(err) || k8serrors.IsGone(err) || meta.IsNoMatchError(err)
}
