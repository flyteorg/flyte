package service

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	semver "github.com/Masterminds/semver/v3"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/namespaceutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions/actionsconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project/projectconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
	"github.com/flyteorg/flyte/v2/runs/config"
	"github.com/flyteorg/flyte/v2/runs/repository/impl"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
	"github.com/flyteorg/flyte/v2/runs/repository/transformers"
)

// RunService implements the RunServiceHandler interface
type RunService struct {
	repo            interfaces.Repository
	settingsRepo    interfaces.SettingsRepo
	actionsClient   actionsconnect.ActionsServiceClient
	projectClient   projectconnect.ProjectServiceClient
	storagePrefix   string
	dataStore       *storage.DataStore
	abortReconciler *AbortReconciler
	enricher        *identityEnricher
	// trustHeaders gates deriving executed_by from proxy-forwarded auth headers.
	trustHeaders bool
	// identityHeaders names the proxy-forwarded headers identity is read from.
	identityHeaders config.IdentityHeadersConfig
	// namespaceTemplate is only used to reject runs whose namespace name would be invalid.
	namespaceTemplate string
}

const (
	runIDLength     = 20
	runStringFormat = "r%s"
	RootActionName  = "a0"
)

// runNameAlphabet is k8s.io/apimachinery/pkg/util/rand's: vowels (a, e, i, o, u, y) are left
// out so a random name cannot spell a word, and 0, 1 and 3 because they read as vowels.
const runNameAlphabet = "bcdfghjklmnpqrstvwxz2456789"

// generateRunName draws from crypto/rand. A generated name has to be unique, not just varied:
// CreateRun does not check it for duplicates. Seeding the process-global math/rand source with
// the time and then drawing from it did not give that, since concurrent creates reseeded it
// under each other and could draw the same name.
func generateRunName() string {
	b := make([]byte, runIDLength-1)
	n := big.NewInt(int64(len(runNameAlphabet)))
	for i := range b {
		k, err := crand.Int(crand.Reader, n)
		if err != nil {
			panic(fmt.Sprintf("crypto/rand: %v", err))
		}
		b[i] = runNameAlphabet[k.Int64()]
	}
	return fmt.Sprintf(runStringFormat, string(b))
}

// sdkVersionRegex extracts the MAJOR.MINOR.PATCH core from an SDK version string, ignoring any
// pre-release/dev suffix.
var sdkVersionRegex = regexp.MustCompile(`v?(\d+\.\d+\.\d+)`)

// minRunStartTimeSDKVersion is the minimum SDK version that understands run_start_time — it emits the
// {{.runStartTime}} container-arg placeholder and reads --run-start-time (flyte-sdk#1100, v2.3.6).
var minRunStartTimeSDKVersion = func() *semver.Constraints {
	c, _ := semver.NewConstraint(">= 2.3.6")
	return c
}()

// meetsRunStartTimeSDKVersion returns true if the task's runtime version is >= 2.3.6. Below it,
// run_start_time is not stamped onto the run, so the executor never substitutes the placeholder.
func meetsRunStartTimeSDKVersion(taskSpec *task.TaskSpec) bool {
	version := taskSpec.GetTaskTemplate().GetMetadata().GetRuntime().GetVersion()
	if version == "" {
		return false
	}
	matches := sdkVersionRegex.FindStringSubmatch(version)
	if len(matches) < 2 {
		return false
	}
	v, err := semver.NewVersion(matches[1])
	if err != nil {
		return false
	}
	return minRunStartTimeSDKVersion.Check(v)
}

// WatchGroups streams task groups (runs grouped by task) from the database.
func (s *RunService) WatchGroups(ctx context.Context, req *connect.Request[workflow.WatchGroupsRequest], stream *connect.ServerStream[workflow.WatchGroupsResponse]) error {
	logger.Infof(ctx, "Received WatchGroups request")

	groups, err := s.buildTaskGroups(ctx, req.Msg)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}

	// Send initial response with sentinel
	if err := stream.Send(&workflow.WatchGroupsResponse{
		TaskGroups: groups,
		Sentinel:   true,
	}); err != nil {
		return err
	}

	// If EndDate is set, this is a historical query — close the stream
	if req.Msg.EndDate != nil {
		return nil
	}

	// Otherwise poll for updates
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			updated, err := s.buildTaskGroups(ctx, req.Msg)
			if err != nil {
				logger.Warnf(ctx, "Failed to refresh task groups: %v", err)
				continue
			}
			if len(updated) > 0 {
				if err := stream.Send(&workflow.WatchGroupsResponse{
					TaskGroups: updated,
					Sentinel:   true,
				}); err != nil {
					return err
				}
			}
		}
	}
}

// NewRunService creates a new RunService instance
func NewRunService(
	repo interfaces.Repository,
	settingsRepo interfaces.SettingsRepo,
	actionsClient actionsconnect.ActionsServiceClient,
	projectClient projectconnect.ProjectServiceClient,
	storagePrefix string,
	dataStore *storage.DataStore,
	reconciler *AbortReconciler,
	authServerBaseURL string,
	trustForwardedIdentityHeaders bool,
	identityHeaders config.IdentityHeadersConfig,
	namespaceTemplate string,
) *RunService {
	return &RunService{
		repo:              repo,
		settingsRepo:      settingsRepo,
		actionsClient:     actionsClient,
		projectClient:     projectClient,
		storagePrefix:     storagePrefix,
		dataStore:         dataStore,
		abortReconciler:   reconciler,
		enricher:          newIdentityEnricher(authServerBaseURL),
		trustHeaders:      trustForwardedIdentityHeaders,
		identityHeaders:   identityHeaders,
		namespaceTemplate: namespaceTemplate,
	}
}

// Ensure we implement the interface
var _ workflowconnect.RunServiceHandler = (*RunService)(nil)

// CreateRun creates a new run
func (s *RunService) CreateRun(
	ctx context.Context,
	req *connect.Request[workflow.CreateRunRequest],
) (*connect.Response[workflow.CreateRunResponse], error) {
	logger.Infof(ctx, "Received CreateRun request")
	request := req.Msg
	// Validate request
	if err := request.Validate(); err != nil {
		logger.Errorf(ctx, "Invalid CreateRun request: %v", err)
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Resolve run identity from request. When only a ProjectId is given, generate
	// the run name here and normalise the request to a RunId so that the repo
	// receives a single, pre-formed identifier — avoiding a second independent
	// name generation inside the repo layer.
	var runId *common.RunIdentifier
	switch id := request.Id.(type) {
	case *workflow.CreateRunRequest_RunId:
		runId = request.GetRunId()
		if err := validateRunName(runId.GetName()); err != nil {
			return nil, err
		}
	case *workflow.CreateRunRequest_ProjectId:
		runId = &common.RunIdentifier{
			Project: id.ProjectId.Name,
			Domain:  id.ProjectId.Domain,
			Name:    generateRunName(),
		}
		request.Id = &workflow.CreateRunRequest_RunId{
			RunId: runId,
		}
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid run ID type"))
	}

	// Reject a project-domain whose namespace Kubernetes would refuse, rather than
	// persist a run that can never start.
	if _, err := namespaceutils.MappedNamespace(s.namespaceTemplate, "", runId.GetOrg(), runId.GetProject(), runId.GetDomain()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := validateProjectExists(ctx, s.projectClient, runId.GetProject()); err != nil {
		return nil, err
	}

	actionID := &common.ActionIdentifier{
		Run:  runId,
		Name: RootActionName,
	}

	// Get the task template and taskID
	var taskID *task.TaskIdentifier
	var taskSpec *task.TaskSpec
	var triggerName, triggerTaskName, triggerType, triggerKickoffArg string
	var triggerRevision int64
	var err error
	runSpec := request.GetRunSpec()
	switch request.GetTask().(type) {
	case *workflow.CreateRunRequest_TaskId:
		taskID = request.GetTaskId()
		taskSpec, err = fetchTaskSpecByID(ctx, s.repo.TaskRepo(), taskID)
		if err != nil {
			return nil, err
		}
	case *workflow.CreateRunRequest_TaskSpec:
		taskSpec = request.GetTaskSpec()
		taskID = taskIdFromTaskSpec(taskSpec)
	case *workflow.CreateRunRequest_TriggerName:
		// The trigger may since have moved to a task version that cannot be found. That must not
		// keep an existing run, which has its own stored spec, from being resumed.
		if err := s.rejectExistingRun(ctx, runId); err != nil {
			return nil, err
		}
		tn := request.GetTriggerName()
		triggerModel, triggerErr := s.repo.TriggerRepo().GetTrigger(ctx, transformers.ToTriggerKey(tn))
		if triggerErr != nil {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("trigger %q not found: %w", tn.GetName(), triggerErr))
		}
		triggerName = tn.GetName()
		triggerTaskName = triggerModel.TaskName
		triggerRevision = int64(triggerModel.LatestRevision)
		triggerType = triggerModel.AutomationType
		taskID = &task.TaskIdentifier{
			Project: triggerModel.Project,
			Domain:  triggerModel.Domain,
			Name:    triggerModel.TaskName,
			Version: triggerModel.TaskVersion,
		}
		taskSpec, err = fetchTaskSpecByID(ctx, s.repo.TaskRepo(), taskID)
		if err != nil {
			return nil, err
		}

		// If the trigger's inputs were offloaded at registration (SDK >= 2.3.6), launch from the
		// stored URI rather than merging a kickoff-time input. The scheduled fire time arrives via
		// CreateRunRequest.run_start_time and surfaces as flyte.ctx().run_start_time instead.
		triggerDetails, detailsErr := transformers.TriggerModelToTriggerDetails(ctx, triggerModel)
		if detailsErr != nil {
			return nil, connect.NewError(connect.CodeInternal, detailsErr)
		}
		if offloaded := triggerDetails.GetSpec().GetOffloadedInputData(); offloaded != nil && request.GetInputWrapper() == nil {
			request.InputWrapper = &workflow.CreateRunRequest_OffloadedInputData{OffloadedInputData: offloaded}
		}
		// Triggers whose inputs were kept inline (SDKs that don't offload) carry them in the spec.
		// Launch with them, letting request inputs (e.g. the scheduler's kickoff-time input) win.
		if inline := triggerDetails.GetSpec().GetInputs(); inline != nil {
			if _, isOffloaded := request.GetInputWrapper().(*workflow.CreateRunRequest_OffloadedInputData); !isOffloaded {
				request.InputWrapper = &workflow.CreateRunRequest_Inputs{Inputs: mergeInputs(inline, request.GetInputs())}
			}
		}
		// Restore the run spec captured at registration (env vars, labels, annotations,
		// interruptible, etc.) so trigger-fired runs carry them. The scheduler fires with only
		// a TriggerName and no run spec, so without this those overrides are silently dropped.
		if runSpec == nil {
			runSpec = triggerDetails.GetSpec().GetRunSpec()
		}
		triggerKickoffArg = triggerDetails.GetAutomationSpec().GetSchedule().GetKickoffTimeInputArg()
	}
	if taskSpec == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("task is required: set task_id, task_spec or trigger_name"))
	}

	if runSpec == nil {
		runSpec = &task.RunSpec{}
	}
	request.RunSpec = runSpec

	// Settings sit between an explicit request value and the static config defaults
	// applied below.
	resolveSettings, err := resolveSettings(ctx, s.settingsRepo, &settings.SettingsKey{
		Org:     runId.GetOrg(),
		Domain:  runId.GetDomain(),
		Project: runId.GetProject(),
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	applyRunSettings(runSpec, resolveSettings)
	// Reject a queue the router can't place before the run is saved; an enqueue error is only logged.
	if router, ok := s.actionsClient.(*ActionsRouter); ok {
		if _, err := router.pickCluster(runId.GetName(), runSpec); err != nil {
			return nil, err
		}
	}
	if err := validatePodTemplateName(runSpec.GetDefaultSettings().GetPodTemplateName()); err != nil {
		return nil, err
	}
	if err := impl.ValidateLabels(runSpec.GetLabels().GetValues()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Check if this is a recovery run and validate it if yes
	if runSpec.GetRelation().GetRelationType() == common.RelationType_RELATION_TYPE_RECOVER {
		if err := s.validateRecovery(ctx, runId, runSpec); err != nil {
			return nil, err
		}
	} else if runSpec.GetRecover() != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("run_spec.recover is only valid with relation_type RELATION_TYPE_RECOVER"))
	}

	// Stamp the run start time, but only for SDKs that understand it (>= 2.3.6) — older task
	// templates have no {{.runStartTime}} placeholder, so leaving it unset keeps the executor from
	// substituting anything. The scheduler sets CreateRunRequest.run_start_time to a trigger's
	// scheduled fire time; ad-hoc runs leave it unset and get the current time.
	if meetsRunStartTimeSDKVersion(taskSpec) && runSpec.GetRunStartTime() == nil {
		if reqStart := request.GetRunStartTime(); reqStart != nil {
			runSpec.RunStartTime = reqStart
		} else {
			runSpec.RunStartTime = timestamppb.Now()
		}
	}

	// A run name identifies one execution. Reject a request for a name that already
	// exists before writing inputs or enqueueing: the insert below is idempotent and
	// would return the existing run, but Enqueue would still create a TaskAction from
	// this request's inputs whenever the run's previous TaskAction is gone (aborted,
	// or garbage-collected after it finished), executing the run a second time and
	// replacing its outputs. Callers already expect AlreadyExists here (the SDK's
	// RunAlreadyExistsError, and the trigger executor's skip-if-fired path).
	if err := s.rejectExistingRun(ctx, runId); err != nil {
		return nil, err
	}

	// Compute storage URIs before DB insert so they're persisted in the ActionSpec.
	// runSpec.RunBaseDir overrides the configured storagePrefix when set, either by the
	// request or from settings above; it must resolve to the same base UploadInputs used
	// (UploadInputsRequest.base_dir) so the run reads offloaded inputs from where they
	// were written.
	runBase := s.storagePrefix
	if rb := runSpec.GetRunBaseDir(); rb != "" {
		runBase = rb
	}
	inputPrefix := buildInputPrefix(runBase, runId.GetProject(), runId.GetDomain(), runId.GetName())
	runOutputBase := buildRunOutputBase(runBase, runId.GetProject(), runId.GetDomain(), runId.GetName())

	cacheKey := ""
	switch iw := request.GetInputWrapper().(type) {
	case *workflow.CreateRunRequest_OffloadedInputData:
		// Inputs are already persisted by UploadInputs. Use the offloaded URI directly.
		inputPrefix = iw.OffloadedInputData.GetUri()

		if taskSpec.GetTaskTemplate().GetMetadata().GetDiscoverable() {
			// Fold run_start_time in when the trigger binds its time to an input — that input isn't in
			// the offloaded blob, so otherwise every fire would collide on one cache key.
			inputsHash := foldRunStartTimeIntoHash(iw.OffloadedInputData.GetInputsHash(), triggerKickoffArg, runSpec.GetRunStartTime(), taskSpec.GetTaskTemplate().GetMetadata().GetCacheIgnoreInputVars())
			cacheKey, err = generateCacheKeyForTask(taskSpec.GetTaskTemplate(), inputsHash)
			if err != nil {
				logger.Warnf(ctx, "Failed to generate cache key for root action %v: %v", actionID, err)
			}
		}
	default:
		inputs := request.GetInputs()
		inputs = fillDefaultInputs(inputs, taskSpec.GetDefaultInputs())

		// Persist the full Inputs proto so context survives CreateRun -> storage -> runtime.
		inputRef := storage.DataReference(inputPrefix + "/inputs.pb")
		if err := s.dataStore.WriteProtobuf(ctx, inputRef, storage.Options{}, inputs); err != nil {
			logger.Errorf(ctx, "Failed to write inputs to storage: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to write inputs: %w", err))
		}
		logger.Infof(ctx, "Wrote inputs to %s", inputRef)

		if taskSpec.GetTaskTemplate().GetMetadata().GetDiscoverable() {
			inputsHash, hashErr := computeFilteredInputsHash(taskSpec.GetTaskTemplate(), inputs)
			if hashErr != nil {
				logger.Warnf(ctx, "Failed to hash inputs for root action %v: %v", actionID, hashErr)
			} else {
				cacheKey, err = generateCacheKeyForTask(taskSpec.GetTaskTemplate(), inputsHash)
				if err != nil {
					logger.Warnf(ctx, "Failed to generate cache key for root action %v: %v", actionID, err)
				}
			}
		}
	}

	// Capture who created the run from the auth headers the load balancer forwards
	// (it enforces auth upstream). nil when there is no authenticated identity. On the
	// Bearer path the token carries only the subject, so enrich name/email via userinfo.
	// Only trust the proxy-forwarded identity headers when configured to (the JWTs are
	// decoded, not signature-verified — see Config.TrustForwardedIdentityHeaders).
	var executedBy *common.EnrichedIdentity
	if s.trustHeaders {
		// resolveIdentity enriches only on the Bearer path; the cookie path relies on
		// the claims the proxy injects (its forwarded access token is already expired).
		executedBy = resolveIdentity(ctx, req.Header(), s.identityHeaders, s.enricher)
	}

	// Persist task spec and create a run model
	run, err := s.persistRunModel(ctx, runId, taskID, taskSpec, inputPrefix, runOutputBase, cacheKey, runSpec, request.GetSource(), triggerName, triggerTaskName, triggerRevision, triggerType, executedBy)
	if err != nil {
		logger.Errorf(ctx, "Failed to create run: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	_, err = s.actionsClient.Enqueue(ctx, connect.NewRequest(&actions.EnqueueRequest{
		Action: &actions.Action{
			ActionId:      actionID,
			InputUri:      inputPrefix,
			RunOutputBase: runOutputBase,
			Spec: &actions.Action_Task{
				Task: &workflow.TaskAction{
					Id:       taskID,
					Spec:     taskSpec,
					CacheKey: wrapperspb.String(cacheKey),
				},
			},
		},
		RunSpec: runSpec,
	}))
	if err != nil {
		logger.Errorf(ctx, "Failed to enqueue root action: %v", err)
		// Only a definite rejection means the run can never start. Others, such as
		// AlreadyExists from a resubmitted run or a timeout, may have launched it.
		if code := connect.CodeOf(err); code == connect.CodeFailedPrecondition || code == connect.CodeInvalidArgument {
			s.failUnstartedAction(ctx, actionID, err)
			run.Phase = int32(common.ActionPhase_ACTION_PHASE_FAILED)
		}
	} else {
		logger.Infof(ctx, "Successfully enqueued root action for run %s", runId.Name)
	}

	return connect.NewResponse(&workflow.CreateRunResponse{
		Run: s.convertRunToProto(run),
	}), nil
}

// rejectExistingRun returns an AlreadyExists error if the run exists. A run still QUEUED may have
// been persisted by a CreateRun that was interrupted before it enqueued. It is enqueued again from
// its own stored spec, so a retry can still start it without ever running this request's inputs.
func (s *RunService) rejectExistingRun(ctx context.Context, runId *common.RunIdentifier) error {
	existing, err := s.repo.ActionRepo().GetRun(ctx, runId)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		logger.Errorf(ctx, "Failed to check for existing run: %v", err)
		return connect.NewError(connect.CodeInternal, err)
	}
	if existing.Phase == int32(common.ActionPhase_ACTION_PHASE_QUEUED) {
		s.resumeQueuedRun(ctx, existing)
	}
	return connect.NewError(connect.CodeAlreadyExists,
		fmt.Errorf("run %s/%s/%s already exists", runId.GetProject(), runId.GetDomain(), runId.GetName()))
}

// failUnstartedAction fails an action whose enqueue was rejected. Nothing retries the
// enqueue, so otherwise the run would stay queued forever.
func (s *RunService) failUnstartedAction(ctx context.Context, actionID *common.ActionIdentifier, cause error) {
	message := cause.Error()
	var connectErr *connect.Error
	if errors.As(cause, &connectErr) {
		message = connectErr.Message()
	}
	event := &workflow.ActionEvent{
		Id:          actionID,
		Attempt:     1,
		Phase:       common.ActionPhase_ACTION_PHASE_FAILED,
		UpdatedTime: timestamppb.Now(),
		ErrorInfo: &workflow.ErrorInfo{
			Message: "failed to start: " + message,
			Kind:    workflow.ErrorInfo_KIND_SYSTEM,
		},
	}
	if err := s.recordEvents(ctx, []*workflow.ActionEvent{event}); err != nil {
		logger.Errorf(ctx, "Failed to record enqueue failure for %s: %v", actionID.GetName(), err)
	}
	if err := s.updateSingleActionStatus(ctx, &workflow.UpdateActionStatusRequest{
		ActionId: actionID,
		Status:   &workflow.ActionStatus{Phase: common.ActionPhase_ACTION_PHASE_FAILED, Attempts: 1},
	}); err != nil {
		logger.Errorf(ctx, "Failed to mark %s failed after enqueue error: %v", actionID.GetName(), err)
	}
}

// resumeQueuedRun enqueues a QUEUED run again from its stored ActionSpec. It covers a
// CreateRun that persisted the run but did not reach Enqueue (for example, the process
// stopped in between). If the run's TaskAction already exists, Enqueue returns
// AlreadyExists and nothing changes. Errors are logged: the caller still reports that
// the run exists.
func (s *RunService) resumeQueuedRun(ctx context.Context, run *models.Run) {
	spec := &workflow.ActionSpec{}
	if err := proto.Unmarshal(run.ActionSpec, spec); err != nil || spec.GetTask() == nil {
		logger.Warnf(ctx, "CreateRun: cannot resume queued run %s: no stored task spec (%v)", run.RunName, err)
		return
	}
	_, err := s.actionsClient.Enqueue(ctx, connect.NewRequest(&actions.EnqueueRequest{
		Action: &actions.Action{
			ActionId:      spec.GetActionId(),
			InputUri:      strings.TrimSuffix(spec.GetInputUri(), "/inputs.pb"),
			RunOutputBase: spec.GetRunOutputBase(),
			Spec:          &actions.Action_Task{Task: spec.GetTask()},
		},
		RunSpec: spec.GetRunSpec(),
	}))
	switch {
	case err == nil:
		logger.Infof(ctx, "CreateRun: re-enqueued queued run %s from its stored spec", run.RunName)
		s.abortIfAborted(ctx, spec.GetActionId(), true)
	case connect.CodeOf(err) == connect.CodeAlreadyExists:
		// Already enqueued, possibly by an earlier attempt that reported an error.
		s.abortIfAborted(ctx, spec.GetActionId(), true)
	case connect.CodeOf(err) == connect.CodeFailedPrecondition, connect.CodeOf(err) == connect.CodeInvalidArgument:
		logger.Warnf(ctx, "CreateRun: queued run %s can never start: %v", run.RunName, err)
		s.failUnstartedAction(ctx, spec.GetActionId(), err)
	default:
		// The action may have been created even so, for example if the call timed out.
		logger.Warnf(ctx, "CreateRun: failed to re-enqueue queued run %s: %v", run.RunName, err)
		s.abortIfAborted(ctx, spec.GetActionId(), false)
	}
}

// abortCheckTimeout bounds the check for an abort, and separately storing the abort again. Both
// outlive the request that resumed the run. A variable so tests need not wait for it.
var abortCheckTimeout = 5 * time.Second

// abortCheckRetryDelay is the wait between attempts to read the run and to terminate it.
const abortCheckRetryDelay = 200 * time.Millisecond

// abortIfAborted terminates a just resumed action whose run was aborted meanwhile. The abort may
// have been carried out before the action was enqueued, when there was nothing to terminate yet.
// It does not depend on the request's context: a request that timed out may still have enqueued.
// created is whether the action is known to exist; if not, it may still be about to be created, so
// finding nothing to terminate is not final.
func (s *RunService) abortIfAborted(ctx context.Context, actionID *common.ActionIdentifier, created bool) {
	ctx = context.WithoutCancel(ctx)
	checkCtx, cancel := context.WithTimeout(ctx, abortCheckTimeout)
	defer cancel()

	var run *models.Run
	if err := retryUntilDone(checkCtx, func() (err error) {
		run, err = s.repo.ActionRepo().GetRun(checkCtx, actionID.GetRun())
		return err
	}); err != nil {
		logger.Errorf(ctx, "CreateRun: failed to check whether resumed run %s was aborted: %v", actionID.GetRun().GetName(), err)
		return
	}
	if run.Phase != int32(common.ActionPhase_ACTION_PHASE_ABORTED) {
		return
	}

	reason := "run was aborted while it was being resumed"
	err := retryUntilDone(checkCtx, func() error {
		_, err := s.actionsClient.Abort(checkCtx, connect.NewRequest(&actions.AbortRequest{ActionId: actionID, Reason: &reason}))
		if created && isAlreadyTerminated(err) {
			return nil
		}
		return err
	})
	if err == nil {
		return
	}
	logger.Warnf(ctx, "CreateRun: failed to terminate aborted run %s: %v", actionID.GetRun().GetName(), err)

	// Hand over to the reconciler the way a repeated AbortRun does: the original abort request may
	// have been cleared already, so store it again for the retries to survive a restart.
	storeCtx, cancelStore := context.WithTimeout(ctx, abortCheckTimeout)
	defer cancelStore()
	if err := s.repo.ActionRepo().AbortRun(storeCtx, actionID.GetRun(), reason, nil); err != nil && !errors.Is(err, interfaces.ErrActionAborted) {
		logger.Errorf(ctx, "CreateRun: failed to store the abort request of run %s: %v", actionID.GetRun().GetName(), err)
	}
	if s.abortReconciler != nil {
		s.abortReconciler.Push(storeCtx, actionID, reason)
	}
}

// retryUntilDone calls f until it succeeds or ctx is done, and returns its last error.
func retryUntilDone(ctx context.Context, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(abortCheckRetryDelay):
		}
	}
}

// cacheKeyValue wraps a non-empty cache key for a TaskAction.
func cacheKeyValue(cacheKey string) *wrapperspb.StringValue {
	if cacheKey == "" {
		return nil
	}
	return wrapperspb.String(cacheKey)
}

// persistRunModel stores the task spec, builds the run model, and inserts it to DB via CreateAction.
// triggerName should be non-empty when the run originates from a scheduled trigger; it is stored on
// the run model and triggers a triggered_at update on the trigger row.
func (s *RunService) persistRunModel(
	ctx context.Context,
	runId *common.RunIdentifier,
	taskID *task.TaskIdentifier,
	taskSpec *task.TaskSpec,
	inputPrefix, runOutputBase, cacheKey string,
	runSpec *task.RunSpec,
	source workflow.RunSource,
	triggerName, triggerTaskName string,
	triggerRevision int64,
	triggerType string,
	executedBy *common.EnrichedIdentity,
) (*models.Run, error) {
	// Store task spec and compute digest
	info := &workflow.RunInfo{InputsUri: inputPrefix + "/inputs.pb"}
	taskSpecModel, err := models.NewTaskSpecModel(ctx, taskSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to create task spec model: %w", err)
	}
	if taskSpecModel != nil {
		if err := s.repo.TaskRepo().CreateTaskSpec(ctx, taskSpecModel); err != nil {
			logger.Warnf(ctx, "CreateRun: failed to store task spec: %v", err)
		} else {
			info.TaskSpecDigest = taskSpecModel.Digest
		}
	}
	detailedInfo, err := proto.Marshal(info)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal run info: %w", err)
	}

	// Build ActionSpec
	actionSpec := &workflow.ActionSpec{
		ActionId:         &common.ActionIdentifier{Run: runId, Name: RootActionName},
		ParentActionName: nil,
		RunSpec:          runSpec,
		InputUri:         inputPrefix + "/inputs.pb",
		RunOutputBase:    runOutputBase,
		Spec: &workflow.ActionSpec_Task{
			Task: &workflow.TaskAction{
				Id:       taskID,
				Spec:     taskSpec,
				CacheKey: cacheKeyValue(cacheKey),
			},
		},
	}
	actionSpecBytes, err := proto.Marshal(actionSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal action spec: %w", err)
	}

	var runSpecBytes []byte
	if runSpec != nil {
		runSpecBytes, err = proto.Marshal(runSpec)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal run spec: %w", err)
		}
	}

	// An empty object rather than NULL, which marks runs from before the labels column.
	labels := []byte("{}")
	if values := runSpec.GetLabels().GetValues(); len(values) > 0 {
		labels, err = json.Marshal(values)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal run labels: %w", err)
		}
	}

	nullStr := func(s string) sql.NullString {
		return sql.NullString{String: s, Valid: s != ""}
	}

	// Persist the creator's identity two ways: the full EnrichedIdentity (subject, plus
	// name/email when captured) serialized in created_by for display, and its subject in
	// created_by_subject as an indexed scalar so runs can be filtered/listed by owner.
	var createdByBytes []byte
	var createdBySubject string
	if executedBy != nil {
		createdBySubject = executedBy.GetUser().GetId().GetSubject()
		if b, marshalErr := proto.Marshal(executedBy); marshalErr != nil {
			logger.Warnf(ctx, "CreateRun: failed to marshal created_by identity: %v", marshalErr)
		} else {
			createdByBytes = b
		}
	}

	runModel := &models.Run{
		Project:          runId.GetProject(),
		Domain:           runId.GetDomain(),
		RunName:          runId.GetName(),
		Name:             RootActionName,
		Phase:            int32(common.ActionPhase_ACTION_PHASE_QUEUED),
		ActionType:       int32(workflow.ActionType_ACTION_TYPE_TASK),
		TaskProject:      nullStr(taskID.GetProject()),
		TaskDomain:       nullStr(taskID.GetDomain()),
		TaskName:         nullStr(taskID.GetName()),
		TaskVersion:      nullStr(taskID.GetVersion()),
		TaskType:         taskSpec.GetTaskTemplate().GetType(),
		TaskShortName:    nullStr(taskSpec.GetShortName()),
		FunctionName:     taskID.GetName(),
		EnvironmentName:  nullStr(taskSpec.GetEnvironment().GetName()),
		ActionSpec:       actionSpecBytes,
		ActionDetails:    []byte("{}"),
		DetailedInfo:     detailedInfo,
		RunSpec:          runSpecBytes,
		Labels:           labels,
		Attempts:         1,
		RunSource:        source.String(),
		CreatedBy:        createdByBytes,
		CreatedBySubject: nullStr(createdBySubject),
		TriggerTaskName:  nullStr(triggerTaskName),
		TriggerName:      nullStr(triggerName),
		TriggerRevision:  sql.NullInt64{Int64: triggerRevision, Valid: triggerRevision != 0},
		TriggerType:      nullStr(triggerType),
	}

	return s.repo.ActionRepo().CreateAction(ctx, runModel, triggerName != "")
}

// AbortRun aborts a run
func (s *RunService) AbortRun(
	ctx context.Context,
	req *connect.Request[workflow.AbortRunRequest],
) (*connect.Response[workflow.AbortRunResponse], error) {
	logger.Infof(ctx, "Received AbortRun request for run: %s/%s/%s",
		req.Msg.RunId.Project, req.Msg.RunId.Domain, req.Msg.RunId.Name)

	// Validate request
	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	reason := "User requested abort"
	if req.Msg.Reason != nil {
		reason = *req.Msg.Reason
	}

	// Mark only the root action ABORTED in DB, then push it to the reconciler.
	// The reconciler deletes "a0"'s CRD; K8s cascades deletion to all child CRDs
	// via OwnerReferences, and the action service informer marks them ABORTED in DB.
	if err := s.repo.ActionRepo().AbortRun(ctx, req.Msg.RunId, reason, nil); err != nil {
		if errors.Is(err, interfaces.ErrActionFinished) {
			// The run already finished: aborting it is a no-op that keeps its outcome.
			return connect.NewResponse(&workflow.AbortRunResponse{}), nil
		}
		if errors.Is(err, interfaces.ErrActionAborted) {
			// Already aborted: keep the original abort, but retry terminating its pods
			// in case an earlier abort gave up.
			if s.abortReconciler != nil {
				s.abortReconciler.Push(ctx, &common.ActionIdentifier{Run: req.Msg.RunId, Name: "a0"}, reason)
			}
			return connect.NewResponse(&workflow.AbortRunResponse{}), nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("run not found: %s/%s/%s", req.Msg.RunId.Project, req.Msg.RunId.Domain, req.Msg.RunId.Name))
		}
		logger.Errorf(ctx, "Failed to abort run: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	if s.abortReconciler != nil {
		s.abortReconciler.Push(ctx, &common.ActionIdentifier{Run: req.Msg.RunId, Name: "a0"}, reason)
	}

	return connect.NewResponse(&workflow.AbortRunResponse{}), nil
}

// GetRunDetails gets detailed information about a run from the DB.
func (s *RunService) GetRunDetails(
	ctx context.Context,
	req *connect.Request[workflow.GetRunDetailsRequest],
) (*connect.Response[workflow.GetRunDetailsResponse], error) {
	logger.Infof(ctx, "Received GetRunDetails request")

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	run, err := s.repo.ActionRepo().GetRun(ctx, req.Msg.RunId)
	if err != nil {
		logger.Errorf(ctx, "Failed to get run: %v", err)
		return nil, connect.NewError(connect.CodeNotFound, err)
	}

	details, err := s.buildRunDetails(ctx, run, req.Msg.RunId)
	if err != nil {
		logger.Errorf(ctx, "Failed to build run action details: %v", err)
		return nil, err
	}

	logger.Infof(ctx, "Retrieved run details for: %s", run.Name)
	return connect.NewResponse(&workflow.GetRunDetailsResponse{Details: details}), nil
}

// GetActionDetails gets detailed information about an action from the DB.
func (s *RunService) GetActionDetails(
	ctx context.Context,
	req *connect.Request[workflow.GetActionDetailsRequest],
) (*connect.Response[workflow.GetActionDetailsResponse], error) {
	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	details, err := s.getActionDetails(ctx, req.Msg.GetActionId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&workflow.GetActionDetailsResponse{Details: details}), nil
}

func (s *RunService) getActionDetails(ctx context.Context, actionId *common.ActionIdentifier) (*workflow.ActionDetails, error) {
	model, err := s.repo.ActionRepo().GetAction(ctx, actionId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("action not found: %w", err))
	}
	return s.buildActionDetails(ctx, model, actionId)
}

// buildActionDetails enriches a pre-fetched action model with task spec and attempts.
func (s *RunService) buildActionDetails(ctx context.Context, model *models.Action, actionId *common.ActionIdentifier) (*workflow.ActionDetails, error) {
	// Get task spec and attempts in parallel
	var action *workflow.ActionDetails
	var eg errgroup.Group
	eg.Go(func() error {
		var info *workflow.RunInfo
		if len(model.DetailedInfo) > 0 {
			info = &workflow.RunInfo{}
			if err := proto.Unmarshal(model.DetailedInfo, info); err != nil {
				return err
			}
		}

		action = s.actionModelToDetails(model, actionId)

		// Get task spec by digest if available
		if info.GetTaskSpecDigest() != "" {
			specModel, err := s.repo.TaskRepo().GetTaskSpec(ctx, info.GetTaskSpecDigest())
			if err != nil {
				if ctx.Err() == nil {
					logger.Errorf(ctx, "failed to get task spec for action %v: %v", actionId, err)
				}
				return err
			}

			// Fill in the action spec based on the action type
			switch action.GetMetadata().GetActionType() {
			case workflow.ActionType_ACTION_TYPE_UNSPECIFIED:
				logger.Warnf(ctx, "action %v has unspecified action type, defaulting to task", actionId)
			case workflow.ActionType_ACTION_TYPE_TASK:
				spec, err := transformers.ToTaskSpec(specModel)
				if err != nil {
					logger.Errorf(ctx, "failed to convert task spec model for action %v: %v", actionId, err)
					return err
				}
				action.Spec = &workflow.ActionDetails_Task{Task: spec}
			case workflow.ActionType_ACTION_TYPE_TRACE:
				spec, err := transformers.ToTraceSpec(specModel)
				if err != nil {
					logger.Errorf(ctx, "failed to convert trace spec model for action %v: %v", actionId, err)
					return err
				}
				action.Spec = &workflow.ActionDetails_Trace{Trace: spec}
			default:
				return connect.NewError(connect.CodeInternal,
					fmt.Errorf("unknown action type %v for action %v", action.GetMetadata().GetActionType(), actionId))
			}
		}

		if action.Spec == nil {
			// Fall back to the embedded ActionSpec when no spec was loaded from task table.
			setActionDetailsSpecFromActionSpec(action, model.ActionSpec)
		}

		// A signalled condition serves its resolved value inline from RunInfo —
		// there is no outputs.pb.
		if action.GetMetadata().GetActionType() == workflow.ActionType_ACTION_TYPE_CONDITION && info.GetOutput() != nil {
			action.Result = &workflow.ActionDetails_SignalInfo{
				SignalInfo: &workflow.SignalInfo{
					SignalledBy: info.GetPrincipal(),
					Output:      info.GetOutput(),
				},
			}
		}

		return nil
	})

	// Get attempts
	var attempts []*workflow.ActionAttempt
	eg.Go(func() error {
		var err error
		attempts, err = s.getAttempts(ctx, actionId)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warnf(ctx, "failed to get action attempts for action %v: %v", actionId, err)
			}
			return err
		}
		return nil
	})

	if err := eg.Wait(); err != nil {
		if ctx.Err() == nil {
			logger.Errorf(ctx, "failed to get action details for action %v: %v", actionId, err)
		}
		return nil, err
	}

	action.Attempts = attempts

	switch action.GetStatus().GetPhase() {
	case common.ActionPhase_ACTION_PHASE_FAILED, common.ActionPhase_ACTION_PHASE_TIMED_OUT:
		// Get action error from last attempt. Events are eventually consistent, so we may not have
		// information from the latest attempt yet. A timed-out action carries its
		// error the same way a failed one does, so it resolves through this path too.
		numAttempts := len(action.GetAttempts())
		if numAttempts > 0 && action.GetAttempts()[numAttempts-1].GetAttempt() == action.GetStatus().GetAttempts() {
			action.Result = &workflow.ActionDetails_ErrorInfo{
				ErrorInfo: action.GetAttempts()[numAttempts-1].GetErrorInfo(),
			}
		}
	case common.ActionPhase_ACTION_PHASE_ABORTED:
		abortInfo := &workflow.AbortInfo{}
		if model.AbortReason != nil {
			abortInfo.Reason = *model.AbortReason
		}
		action.Result = &workflow.ActionDetails_AbortInfo{
			AbortInfo: abortInfo,
		}
	}

	return action, nil
}

// getAttempts looks up all events for this action and builds a list of attempts.
func (s *RunService) getAttempts(ctx context.Context, actionId *common.ActionIdentifier) ([]*workflow.ActionAttempt, error) {
	eventModels, err := s.repo.ActionRepo().ListEvents(ctx, actionId, 500)
	if err != nil {
		return nil, err
	}

	events := make([]*workflow.ActionEvent, 0, len(eventModels))
	for _, m := range eventModels {
		event, err := m.ToActionEvent()
		if err != nil {
			logger.Warnf(ctx, "failed to convert action event model for action %v: %v", actionId, err)
			return nil, err
		}
		events = append(events, event)
	}

	// Group events by attempt
	attemptToEvents := map[uint32][]*workflow.ActionEvent{}
	for _, event := range events {
		attemptToEvents[event.GetAttempt()] = append(attemptToEvents[event.GetAttempt()], event)
	}

	attempts := make([]*workflow.ActionAttempt, 0, len(attemptToEvents))
	for attempt, evts := range attemptToEvents {
		attempts = append(attempts, mergeEvents(attempt, evts))
	}
	sort.SliceStable(attempts, func(i, j int) bool {
		return attempts[i].GetAttempt() < attempts[j].GetAttempt()
	})

	return attempts, nil
}

// mergeEvents merges a set of events for the same attempt into a single ActionAttempt.
func mergeEvents(attempt uint32, events []*workflow.ActionEvent) *workflow.ActionAttempt {
	// Order events by reported time, falling back to updated time.
	sort.SliceStable(events, func(i, j int) bool {
		reportedTimeI := events[i].GetReportedTime()
		reportedTimeJ := events[j].GetReportedTime()
		if reportedTimeI != nil && reportedTimeJ != nil {
			return reportedTimeI.AsTime().Before(reportedTimeJ.AsTime())
		}
		return events[i].GetUpdatedTime().AsTime().Before(events[j].GetUpdatedTime().AsTime())
	})

	if len(events) == 0 {
		return &workflow.ActionAttempt{Attempt: attempt}
	}

	// Merge log info (latest takes precedence).
	logs := map[string]*core.TaskLog{}
	streamingLogsAvailable := false
	reportURI := ""
	lastEvent := events[len(events)-1]
	var logContext *core.LogContext
	for _, event := range slices.Backward(events) {
		if event.GetLogContext() != nil && logContext == nil {
			logContext = event.GetLogContext()
			streamingLogsAvailable = true
		}

		for _, log := range event.GetLogInfo() {
			if _, ok := logs[log.GetName()]; !ok {
				logs[log.GetName()] = log
			}
		}
		if reportURI == "" && event.GetOutputs().GetReportUri() != "" {
			reportURI = event.GetOutputs().GetReportUri()
		}
		phase := event.GetPhase()
		if IsTerminalPhase(phase) {
			lastEvent = event
		}
	}

	sortedLogs := make([]*core.TaskLog, 0, len(logs))
	for _, log := range logs {
		sortedLogs = append(sortedLogs, log)
	}
	sort.SliceStable(sortedLogs, func(i, j int) bool {
		return sortedLogs[i].GetName() < sortedLogs[j].GetName()
	})

	if reportURI != "" {
		if lastEvent.GetOutputs() == nil {
			lastEvent.Outputs = &task.OutputReferences{}
		}
		lastEvent.Outputs.ReportUri = reportURI
	}

	startTime := events[0].GetUpdatedTime()
	var endTime *timestamppb.Timestamp
	if IsTerminalPhase(lastEvent.GetPhase()) {
		endTime = lastEvent.GetUpdatedTime()
	}
	// Ensure endTime is never before startTime due to timestamp granularity differences.
	if endTime != nil && startTime.AsTime().After(endTime.AsTime()) {
		endTime = startTime
	}

	var clusterEvents []*workflow.ClusterEvent
	for _, event := range events {
		clusterEvents = append(clusterEvents, event.GetClusterEvents()...)
	}

	// Build phase transitions
	phaseTransitions := make([]*workflow.PhaseTransition, 0, len(common.ActionPhase_name))
	phaseSeen := map[common.ActionPhase]bool{}
	for _, event := range events {
		phase := event.GetPhase()
		if !phaseSeen[phase] {
			if len(phaseTransitions) > 0 {
				phaseTransitions[len(phaseTransitions)-1].EndTime = event.GetUpdatedTime()
			}
			phaseTransitions = append(phaseTransitions, &workflow.PhaseTransition{
				Phase:     phase,
				StartTime: event.GetUpdatedTime(),
			})
			if IsTerminalPhase(phase) {
				phaseTransitions[len(phaseTransitions)-1].EndTime = event.GetUpdatedTime()
				break
			}
			phaseSeen[phase] = true
		}
	}

	return &workflow.ActionAttempt{
		Attempt:          attempt,
		Phase:            lastEvent.GetPhase(),
		StartTime:        startTime,
		EndTime:          endTime,
		Outputs:          lastEvent.GetOutputs(),
		ErrorInfo:        lastEvent.GetErrorInfo(),
		LogsAvailable:    streamingLogsAvailable,
		LogContext:       logContext,
		LogInfo:          sortedLogs,
		CacheStatus:      lastEvent.GetCacheStatus(),
		CacheMetadata:    lastEvent.GetCacheMetadata(),
		ClusterEvents:    clusterEvents,
		Cluster:          lastEvent.GetCluster(),
		PhaseTransitions: phaseTransitions,
	}
}

func IsTerminalPhase(phase common.ActionPhase) bool {
	return phase == common.ActionPhase_ACTION_PHASE_FAILED ||
		phase == common.ActionPhase_ACTION_PHASE_SUCCEEDED ||
		phase == common.ActionPhase_ACTION_PHASE_TIMED_OUT ||
		phase == common.ActionPhase_ACTION_PHASE_ABORTED ||
		phase == common.ActionPhase_ACTION_PHASE_RECOVERED
}

func IsFailedPhase(phase common.ActionPhase) bool {
	return phase == common.ActionPhase_ACTION_PHASE_FAILED ||
		phase == common.ActionPhase_ACTION_PHASE_TIMED_OUT
}

func actionStreamComplete(details *workflow.ActionDetails) bool {
	attempts := details.GetAttempts()
	if len(attempts) == 0 {
		return false
	}

	// Get the last attempt
	last := attempts[0]
	for _, a := range attempts {
		if a.GetAttempt() > last.GetAttempt() {
			last = a
		}
	}
	status := details.GetStatus()
	return IsTerminalPhase(status.GetPhase()) && // Make sure the action's retries are all completed
		IsTerminalPhase(last.GetPhase()) && // Make sure the last attempt is in terminal phase
		last.GetAttempt() == status.GetAttempts()
}

// GetActionData is deprecated and no longer implemented. Clients should use
// DataProxyService.GetActionData instead. The RPC is retained in the proto for
// backwards compatibility but the server returns Unimplemented.
func (s *RunService) GetActionData(
	ctx context.Context,
	req *connect.Request[workflow.GetActionDataRequest],
) (*connect.Response[workflow.GetActionDataResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("RunService.GetActionData is deprecated; use DataProxyService.GetActionData instead"))
}

// ListRuns lists runs based on filter criteria
func (s *RunService) ListRuns(
	ctx context.Context,
	req *connect.Request[workflow.ListRunsRequest],
) (*connect.Response[workflow.ListRunsResponse], error) {
	logger.Debugf(ctx, "Received ListRuns request")

	// Validate request
	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Build scope filter: always restrict to root actions (runs).
	scopeFilter := interfaces.Filter(impl.NewIsRootActionFilter())
	switch scope := req.Msg.ScopeBy.(type) {
	case *workflow.ListRunsRequest_ProjectId:
		scopeFilter = scopeFilter.And(impl.NewProjectIdFilter(scope.ProjectId))
	case *workflow.ListRunsRequest_TriggerName:
		scopeFilter = scopeFilter.And(impl.NewTriggerNameFilter(scope.TriggerName))
	case *workflow.ListRunsRequest_TaskName:
		scopeFilter = scopeFilter.And(impl.NewRunTaskNameFilter(scope.TaskName))
	case *workflow.ListRunsRequest_TaskId:
		scopeFilter = scopeFilter.And(impl.NewRunTaskIdFilter(scope.TaskId))
	}

	// Restrict to runs that contain at least one PAUSED action (e.g. a
	// human-in-the-loop gate node awaiting input) when requested.
	if req.Msg.PausedActionsOnly {
		scopeFilter = scopeFilter.And(impl.NewHasPausedActionFilter())
	}

	// The console's run search box arrives as a filter on the synthetic "search" field
	// (run name OR task name), and run label filters on "labels.<key>". Resolve them here
	// and AND them onto the scope filter: the generic parser below validates fields
	// against the action column allow-list and would reject them.
	listReq := req.Msg.Request
	searchFilter, remainingFilters, err := impl.SplitSearchFilters(listReq.GetFilters())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	labelFilter, remainingFilters, err := impl.SplitLabelFilters(remainingFilters)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	for _, f := range []interfaces.Filter{searchFilter, labelFilter} {
		if f != nil {
			scopeFilter = scopeFilter.And(f)
		}
	}
	if len(remainingFilters) != len(listReq.GetFilters()) {
		// Clone so the caller's request is not mutated when the filters are stripped.
		listReq = proto.Clone(listReq).(*common.ListRequest)
		listReq.Filters = remainingFilters
	}

	// Parse pagination, sort, and user-supplied filters from the common ListRequest.
	listInput, err := impl.NewListResourceInputFromProto(listReq, models.ActionColumnsSet)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Merge: scope filter always takes precedence, user filters are ANDed on top.
	if listInput.Filter == nil {
		listInput.Filter = scopeFilter
	} else {
		listInput.Filter = scopeFilter.And(listInput.Filter)
	}

	actions, err := s.repo.ActionRepo().ListActions(ctx, listInput)
	if err != nil {
		logger.Errorf(ctx, "Failed to list runs: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	// We fetch Limit+1 rows to detect whether a next page exists without a separate COUNT
	// query. If we got more than Limit rows back, there is at least one more page: trim the
	// slice and encode the next offset (offset+limit) as the opaque page token.
	var nextToken string
	if len(actions) > listInput.Limit {
		actions = actions[:listInput.Limit]
		nextToken = strconv.Itoa(listInput.Offset + listInput.Limit)
	}

	protoRuns := make([]*workflow.Run, len(actions))
	for i, run := range actions {
		protoRuns[i] = s.convertRunToProto(run)
	}

	logger.Debugf(ctx, "Listed %d runs", len(actions))
	return connect.NewResponse(&workflow.ListRunsResponse{
		Runs:  protoRuns,
		Token: nextToken,
	}), nil
}

// ListActions lists actions for a run
func (s *RunService) ListActions(
	ctx context.Context,
	req *connect.Request[workflow.ListActionsRequest],
) (*connect.Response[workflow.ListActionsResponse], error) {
	if req.Msg.GetRunId() == nil && req.Msg.GetQueueId() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("a run_id or queue_id scope is required"))
	}
	if req.Msg.GetQueueId() != nil {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("queue-scoped action listing is not supported by this service"))
	}
	logger.Infof(ctx, "Received ListActions request")

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	listInput, err := impl.NewListResourceInputFromProto(req.Msg.Request, models.ActionColumnsSet)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	runFilter := interfaces.Filter(impl.NewRunActionsFilter(req.Msg.GetRunId()))
	if listInput.Filter == nil {
		listInput.Filter = runFilter
	} else {
		listInput.Filter = runFilter.And(listInput.Filter)
	}

	actions, err := s.repo.ActionRepo().ListActions(ctx, listInput)
	if err != nil {
		logger.Errorf(ctx, "Failed to list actions: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	// We fetch Limit+1 rows to detect whether a next page exists without a separate COUNT
	// query. If we got more than Limit rows back, there is at least one more page: trim the
	// slice and encode the next offset (offset+limit) as the opaque page token.
	var nextToken string
	if len(actions) > listInput.Limit {
		actions = actions[:listInput.Limit]
		nextToken = strconv.Itoa(listInput.Offset + listInput.Limit)
	}

	protoActions := make([]*workflow.Action, len(actions))
	for i, action := range actions {
		ea := s.convertActionToEnrichedProto(action)
		protoActions[i] = ea.Action
	}

	logger.Infof(ctx, "Listed %d actions", len(actions))
	return connect.NewResponse(&workflow.ListActionsResponse{
		Actions: protoActions,
		Token:   nextToken,
	}), nil
}

func (s *RunService) GetActionDataURIs(
	ctx context.Context,
	req *connect.Request[workflow.GetActionDataURIsRequest],
) (*connect.Response[workflow.GetActionDataURIsResponse], error) {
	action, err := s.repo.ActionRepo().GetAction(ctx, req.Msg.GetActionId())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("action not found: %w", err))
	}

	if len(action.DetailedInfo) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("run data not available"))
	}

	info := &workflow.RunInfo{}
	if err := proto.Unmarshal(action.DetailedInfo, info); err != nil {
		return nil, err
	}

	resp := &workflow.GetActionDataURIsResponse{
		InputsUri: info.GetInputsUri(),
	}

	if action.Phase == int32(common.ActionPhase_ACTION_PHASE_SUCCEEDED) ||
		action.Phase == int32(common.ActionPhase_ACTION_PHASE_RECOVERED) {
		if workflow.ActionType(action.ActionType) == workflow.ActionType_ACTION_TYPE_TRACE {
			resp.OutputsUri = info.GetOutputsUri()
		} else {
			attempts, err := s.getAttempts(ctx, req.Msg.GetActionId())
			if err != nil {
				return nil, err
			}
			if len(attempts) == 0 {
				return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("outputs not available, no attempts for action"))
			}
			outputUri := attempts[len(attempts)-1].GetOutputs().GetOutputUri()
			if outputUri == "" {
				return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("outputs not available"))
			}
			resp.OutputsUri = outputUri
		}
	}

	return connect.NewResponse(resp), nil
}

func (s *RunService) GetActionLogContext(
	ctx context.Context,
	req *connect.Request[workflow.GetActionLogContextRequest],
) (*connect.Response[workflow.GetActionLogContextResponse], error) {
	logContext, cluster, err := getLogContextAndClusterForAttempt(ctx, s.repo, req.Msg.GetActionId(), req.Msg.GetAttempt())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&workflow.GetActionLogContextResponse{
		LogContext: logContext,
		Cluster:    cluster,
	}), nil
}

// AbortAction aborts a specific action
func (s *RunService) AbortAction(
	ctx context.Context,
	req *connect.Request[workflow.AbortActionRequest],
) (*connect.Response[workflow.AbortActionResponse], error) {
	logger.Infof(ctx, "Received AbortAction request")

	// Validate request
	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	reason := "User requested abort"
	if req.Msg.Reason != "" {
		reason = req.Msg.Reason
	}

	// Abort in database, then push to reconciler for background pod termination.
	if err := s.repo.ActionRepo().AbortAction(ctx, req.Msg.ActionId, reason, nil); err != nil {
		if errors.Is(err, interfaces.ErrActionFinished) {
			// The action already finished: aborting it is a no-op that keeps its outcome.
			return connect.NewResponse(&workflow.AbortActionResponse{}), nil
		}
		if errors.Is(err, interfaces.ErrActionAborted) {
			// Already aborted: keep the original abort, but retry terminating its pods
			// in case an earlier abort gave up.
			if s.abortReconciler != nil {
				s.abortReconciler.Push(ctx, req.Msg.ActionId, reason)
			}
			return connect.NewResponse(&workflow.AbortActionResponse{}), nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("action not found: %s", req.Msg.ActionId.Name))
		}
		logger.Errorf(ctx, "Failed to abort action: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	if s.abortReconciler != nil {
		s.abortReconciler.Push(ctx, req.Msg.ActionId, reason)
	}

	return connect.NewResponse(&workflow.AbortActionResponse{}), nil
}

// SignalEvent resolves a paused condition action by forwarding the payload to
// the actions service, which validates and writes it onto the condition CR.
func (s *RunService) SignalEvent(
	ctx context.Context,
	req *connect.Request[workflow.SignalEventRequest],
) (*connect.Response[workflow.SignalEventResponse], error) {
	logger.Infof(ctx, "Received SignalEvent request")

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Record whoever the auth middleware says is calling; no authz gate (devbox).
	var signalledBy *common.EnrichedIdentity
	if s.trustHeaders {
		signalledBy = identityFromHeaders(req.Header(), s.identityHeaders)
	}

	if _, err := s.actionsClient.Signal(ctx, connect.NewRequest(&actions.SignalRequest{
		ActionId:         req.Msg.GetActionId(),
		ParentActionName: req.Msg.GetParentActionName(),
		Value:            payloadToLiteral(req.Msg.GetPayload()),
		SignalledBy:      signalledBy,
	})); err != nil {
		logger.Errorf(ctx, "Failed to signal action %s: %v", req.Msg.GetActionId().GetName(), err)
		// Actions-service errors (NotFound / InvalidArgument / FailedPrecondition)
		// pass through unchanged.
		return nil, err
	}

	return connect.NewResponse(&workflow.SignalEventResponse{}), nil
}

// payloadToLiteral converts the SignalEvent payload (bool/int/float/string)
// into the core.Literal the actions service expects.
func payloadToLiteral(payload *workflow.EventPayload) *core.Literal {
	primitive := &core.Primitive{}
	switch v := payload.GetValue().(type) {
	case *workflow.EventPayload_BoolValue:
		primitive.Value = &core.Primitive_Boolean{Boolean: v.BoolValue}
	case *workflow.EventPayload_IntValue:
		primitive.Value = &core.Primitive_Integer{Integer: v.IntValue}
	case *workflow.EventPayload_FloatValue:
		primitive.Value = &core.Primitive_FloatValue{FloatValue: v.FloatValue}
	case *workflow.EventPayload_StringValue:
		primitive.Value = &core.Primitive_StringValue{StringValue: v.StringValue}
	default:
		return nil
	}
	return &core.Literal{
		Value: &core.Literal_Scalar{Scalar: &core.Scalar{
			Value: &core.Scalar_Primitive{Primitive: primitive},
		}},
	}
}

// WatchRunDetails streams run details updates from the DB.
func (s *RunService) WatchRunDetails(
	ctx context.Context,
	req *connect.Request[workflow.WatchRunDetailsRequest],
	stream *connect.ServerStream[workflow.WatchRunDetailsResponse],
) error {
	logger.Infof(ctx, "Received WatchRunDetails request")

	run, err := s.repo.ActionRepo().GetRun(ctx, req.Msg.RunId)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, err)
	}

	details, err := s.buildRunDetails(ctx, run, req.Msg.RunId)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if err := stream.Send(&workflow.WatchRunDetailsResponse{Details: details}); err != nil {
		return err
	}

	logger.Infof(ctx, "Sent initial run details for: %s", run.Name)

	updates := make(chan *models.Run, 50)
	errs := make(chan error, 1)

	go s.repo.ActionRepo().WatchRunUpdates(ctx, req.Msg.RunId, updates, errs)

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return connect.NewError(connect.CodeInternal, err)
		case run := <-updates:
			details, err := s.buildRunDetails(ctx, run, req.Msg.RunId)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return connect.NewError(connect.CodeInternal, err)
			}
			if err := stream.Send(&workflow.WatchRunDetailsResponse{Details: details}); err != nil {
				return err
			}
			logger.Infof(ctx, "Sent run update for: %s", run.Name)
		}
	}
}

// buildRunDetails assembles RunDetails for a run model the same way GetRunDetails
// does: the root action via buildActionDetails (spec, attempts, result) and the
// RunSpec from the dedicated column with an ActionSpec fallback.
func (s *RunService) buildRunDetails(ctx context.Context, run *models.Run, runID *common.RunIdentifier) (*workflow.RunDetails, error) {
	rootActionID := &common.ActionIdentifier{Run: runID, Name: run.Name}
	action, err := s.buildActionDetails(ctx, run, rootActionID)
	if err != nil {
		return nil, err
	}
	return &workflow.RunDetails{
		RunSpec: extractRunSpecFromActionModel(ctx, run),
		Action:  action,
	}, nil
}

// WatchActionDetails streams action details updates from the DB.
func (s *RunService) WatchActionDetails(
	ctx context.Context,
	req *connect.Request[workflow.WatchActionDetailsRequest],
	stream *connect.ServerStream[workflow.WatchActionDetailsResponse],
) error {
	actionID := req.Msg.ActionId
	logger.Infof(ctx, "Received WatchActionDetails request for: %s/%s", actionID.Run.Name, actionID.Name)

	// Subscribe FIRST to avoid missing notifications that fire between the DB
	// read and the subscription setup (same pattern as WatchActions).
	updates := make(chan *models.Action, 50)
	errs := make(chan error, 1)
	go s.repo.ActionRepo().WatchActionUpdates(ctx, actionID, updates, errs)

	// Step 1: Send initial state from DB
	details, err := s.getActionDetails(ctx, req.Msg.GetActionId())
	if err != nil {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("failed to get action details: %w", err))
	}

	if err := stream.Send(&workflow.WatchActionDetailsResponse{
		Details: details,
	}); err != nil {
		return err
	}

	// Close only once the action is terminal AND action_events reflects it — a
	// terminal event for a retrying attempt must not end the stream.
	if actionStreamComplete(details) {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return connect.NewError(connect.CodeInternal, err)
		case updated, ok := <-updates:
			if !ok {
				return nil
			}
			// Reuse the already-fetched action model from WatchActionUpdates
			details, err := s.buildActionDetails(ctx, updated, actionID)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				logger.Errorf(ctx, "failed to get action details for action %s: %v", actionID.Name, err)
				return connect.NewError(connect.CodeInternal, err)
			}
			if err := stream.Send(&workflow.WatchActionDetailsResponse{
				Details: details,
			}); err != nil {
				return err
			}
			// Close once the action is terminal and action_events reflects it.
			if actionStreamComplete(details) {
				return nil
			}
		}
	}
}

// WatchRuns streams run updates based on filter criteria
func (s *RunService) WatchRuns(
	ctx context.Context,
	req *connect.Request[workflow.WatchRunsRequest],
	stream *connect.ServerStream[workflow.WatchRunsResponse],
) error {
	logger.Infof(ctx, "Received WatchRuns request")

	// Step 1: Subscribe to updates first to avoid missing events that arrive
	// between the initial list and the subscription (same pattern as WatchActions).
	updatesCh := make(chan *models.Run, 50)
	errsCh := make(chan error, 1)
	go s.repo.ActionRepo().WatchAllRunUpdates(ctx, updatesCh, errsCh)

	// Step 2: Send existing runs that match filter
	listInput := s.convertWatchRequestToListInput(req.Msg)
	sendRuns := func() error {
		runs, err := s.repo.ActionRepo().ListActions(ctx, listInput)
		if err != nil {
			logger.Errorf(ctx, "Failed to list runs: %v", err)
			// Continue even if list fails - still watch for new updates
			return nil
		}
		if len(runs) == 0 {
			return nil
		}
		protoRuns := make([]*workflow.Run, len(runs))
		for i, run := range runs {
			protoRuns[i] = s.convertRunToProto(run)
		}
		return stream.Send(&workflow.WatchRunsResponse{
			Runs: protoRuns,
		})
	}
	if err := sendRuns(); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errsCh:
			logger.Errorf(ctx, "Error watching runs: %v", err)
			return err
		case run := <-updatesCh:
			if run == nil {
				// Updates may have been lost; send the list again.
				if err := sendRuns(); err != nil {
					return err
				}
				continue
			}
			// Filter the run based on the watch request criteria
			if !s.runMatchesFilter(run, req.Msg) {
				continue
			}

			// Convert and send the updated run
			protoRun := s.convertRunToProto(run)
			if err := stream.Send(&workflow.WatchRunsResponse{
				Runs: []*workflow.Run{protoRun},
			}); err != nil {
				return err
			}
		}
	}
}

// WatchActions streams action updates for a run from the DB.
func (s *RunService) WatchActions(
	ctx context.Context,
	req *connect.Request[workflow.WatchActionsRequest],
	stream *connect.ServerStream[workflow.WatchActionsResponse],
) error {
	runID := req.Msg.RunId
	logger.Infof(ctx, "Received WatchActions request for run: %s", runID.Name)

	// Start watching for updates from DB first to prevent event miss
	updatesCh := make(chan *models.Action, 50)
	errsCh := make(chan error, 1)
	go s.repo.ActionRepo().WatchAllActionUpdates(ctx, runID, updatesCh, errsCh)

	rsm, err := newRunStateManager(req.Msg.GetFilter())
	if err != nil {
		return err
	}

	if err := s.listAndSendAllActions(ctx, runID, rsm, stream); err != nil {
		logger.Errorf(ctx, "Failed to list actions: %v", err)
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errsCh:
			return err
		case updated, ok := <-updatesCh:
			if !ok {
				return nil
			}
			if updated == nil {
				// Updates may have been lost; re-list the run.
				if err := s.listAndSendAllActions(ctx, runID, rsm, stream); err != nil {
					if !errors.Is(err, errListActions) {
						return err
					}
					logger.Errorf(ctx, "Failed to re-list actions: %v", err)
				}
				continue
			}
			updates, err := rsm.upsertActions(ctx, []*models.Action{updated})
			if err != nil {
				return err
			}
			if err := s.sendChangedActions(runID, updates, stream); err != nil {
				return err
			}
		}
	}
}

// errListActions marks a failed DB read in listAndSendAllActions, which a re-list can tolerate.
var errListActions = errors.New("list actions")

func (s *RunService) listAndSendAllActions(
	ctx context.Context,
	runID *common.RunIdentifier,
	rsm *runStateManager,
	stream *connect.ServerStream[workflow.WatchActionsResponse],
) error {
	// Page the initial snapshot with keyset (cursor) pagination on (created_at, name)
	// ascending, backed by idx_actions_run_created_name. Each page is an index
	// range-scan continuing after the previous page's last row, so the full snapshot
	// is O(n) — OFFSET paging was O(n^2/pageSize) and made large runs (tens of
	// thousands of actions) race the console's stream timeout, truncating the result.
	//
	// created_at is the primary sort so parents are inserted before their children
	// (insertAction requires the parent node to already exist). name is a unique
	// per-run tiebreaker giving a total order, so keyset pages never skip/overlap
	// even when a map task bulk-creates thousands of children with identical
	// created_at.
	const pageSize = 1000
	var afterCreatedAt *time.Time
	var afterName string
	for {
		batch, err := s.repo.ActionRepo().ListActions(ctx, interfaces.ListResourceInput{
			Filter:               impl.NewRunActionsFilter(runID),
			Limit:                pageSize,
			KeysetAfterCreatedAt: afterCreatedAt,
			KeysetAfterName:      afterName,
			SortParameters: []interfaces.SortParameter{
				impl.NewSortParameter("created_at", interfaces.SortOrderAscending),
				impl.NewSortParameter("name", interfaces.SortOrderAscending),
			},
		})
		if err != nil {
			return fmt.Errorf("%w: %w", errListActions, err)
		}

		// ListActions returns up to Limit+1 rows (the extra row is a has-more probe).
		// Trim it and use it only to decide whether to continue; the trimmed row is
		// re-read as the first row of the next page via the cursor, so nothing is lost.
		hasMore := len(batch) > pageSize
		if hasMore {
			batch = batch[:pageSize]
		}

		// On a re-list, skip actions the stream already has: upserting an existing one marks it
		// and its ancestors as changed even when nothing differs.
		fresh := make([]*models.Action, 0, len(batch))
		for _, action := range batch {
			if known := rsm.GetActionTreeNodeByName(action.Name); known == nil || !known.Action.UpdatedAt.Equal(action.UpdatedAt) {
				fresh = append(fresh, action)
			}
		}
		updates, err := rsm.upsertActions(ctx, fresh)
		if err != nil {
			return err
		}
		if err := s.sendChangedActions(runID, updates, stream); err != nil {
			return err
		}

		if !hasMore || len(batch) == 0 {
			return nil
		}
		last := batch[len(batch)-1]
		afterCreatedAt = &last.CreatedAt
		afterName = last.Name
	}
}

func (s *RunService) sendChangedActions(
	runID *common.RunIdentifier,
	updates []*nodeUpdate,
	stream *connect.ServerStream[workflow.WatchActionsResponse],
) error {
	if len(updates) == 0 {
		return nil
	}

	enriched := make([]*workflow.EnrichedAction, 0, len(updates))
	for _, update := range updates {
		enrichedAction := s.convertNodeUpdateToEnrichedProto(runID, update)
		if enrichedAction == nil {
			continue
		}
		enriched = append(enriched, enrichedAction)
	}

	return stream.Send(&workflow.WatchActionsResponse{
		EnrichedActions: enriched,
	})
}

// WatchClusterEvents streams Kubernetes cluster events recorded in action_events.
func (s *RunService) WatchClusterEvents(
	ctx context.Context,
	req *connect.Request[workflow.WatchClusterEventsRequest],
	stream *connect.ServerStream[workflow.WatchClusterEventsResponse],
) error {
	actionID := req.Msg.Id
	attempt := req.Msg.GetAttempt()
	logger.Infof(ctx, "Received WatchClusterEvents request for: %s/%s", actionID.Run.Name, actionID.Name)

	// Start watching first to reduce the chance of missing action updates
	// between initial state fetch and subscription setup.
	updatesCh := make(chan *models.Action, 50)
	errsCh := make(chan error, 1)
	go s.repo.ActionRepo().WatchActionUpdates(ctx, actionID, updatesCh, errsCh)

	action, err := s.repo.ActionRepo().GetAction(ctx, actionID)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("action not found: %w", err))
	}

	const maxEvents = 500
	var lastUpdatedAt time.Time

	for {
		offset := 0
		isTerminal := IsTerminalPhase(common.ActionPhase(action.Phase))

		// Drain all available cluster events for current action since lastUpdatedAt
		for {
			info, err := s.getClusterEventsInfo(ctx, actionID, attempt, lastUpdatedAt, offset, maxEvents)
			if err != nil {
				return connect.NewError(connect.CodeInternal, err)
			}
			isTerminal = isTerminal || info.isTerminal

			if len(info.events) > 0 {
				if err := stream.Send(&workflow.WatchClusterEventsResponse{ClusterEvents: info.events}); err != nil {
					return err
				}
			}

			if info.lastUpdatedAt.After(lastUpdatedAt) {
				lastUpdatedAt = info.lastUpdatedAt
			}

			if len(info.events) < maxEvents {
				break
			}
			offset += maxEvents
		}
		if isTerminal {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case err := <-errsCh:
			return connect.NewError(connect.CodeInternal, err)
		case updated, ok := <-updatesCh:
			if !ok {
				return nil
			}
			action = updated
		}
	}
}

type clusterEventsInfo struct {
	events        []*workflow.ClusterEvent
	lastUpdatedAt time.Time
	isTerminal    bool
}

func (s *RunService) getClusterEventsInfo(
	ctx context.Context,
	actionID *common.ActionIdentifier,
	attempt uint32,
	since time.Time,
	offset, limit int,
) (clusterEventsInfo, error) {
	eventModels, err := s.repo.ActionRepo().ListEventsSince(ctx, actionID, attempt, since, offset, limit)
	if err != nil {
		return clusterEventsInfo{}, fmt.Errorf("failed to list action events since %s: %w", since.Format(time.RFC3339Nano), err)
	}

	var info clusterEventsInfo
	for _, model := range eventModels {
		event, err := model.ToActionEvent()
		if err != nil {
			return clusterEventsInfo{}, fmt.Errorf("failed to convert action event: %w", err)
		}
		if model.UpdatedAt.After(info.lastUpdatedAt) {
			info.lastUpdatedAt = model.UpdatedAt
		}
		info.events = append(info.events, event.GetClusterEvents()...)
		if IsTerminalPhase(event.GetPhase()) {
			info.isTerminal = true
		}
	}

	return info, nil
}

// actionModelToDetails converts a DB Action model to an ActionDetails proto.
func (s *RunService) actionModelToDetails(action *models.Action, actionID *common.ActionIdentifier) *workflow.ActionDetails {
	status := &workflow.ActionStatus{
		Phase:       common.ActionPhase(action.Phase),
		StartTime:   timestamppb.New(action.CreatedAt),
		Attempts:    action.Attempts,
		CacheStatus: action.CacheStatus,
	}
	if action.EndedAt.Valid {
		status.EndTime = timestamppb.New(action.EndedAt.Time)
		durationMs := uint64(status.EndTime.AsTime().Sub(status.StartTime.AsTime()).Milliseconds())
		status.DurationMs = &durationMs
	}
	if action.DurationMs.Valid {
		durationMs := uint64(action.DurationMs.Int64)
		status.DurationMs = &durationMs
	}

	metadata := actionMetadataFromModel(action)

	return &workflow.ActionDetails{
		Id:       actionID,
		Metadata: metadata,
		Status:   status,
	}
}

// getLogContextAndClusterForAttempt fetches the latest event for the given attempt and returns
// its LogContext along with the cluster name.
func getLogContextAndClusterForAttempt(ctx context.Context, repo interfaces.Repository, actionID *common.ActionIdentifier, attempt uint32) (*core.LogContext, string, error) {
	m, err := repo.ActionRepo().GetLatestEventByAttempt(ctx, actionID, attempt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", connect.NewError(connect.CodeNotFound, fmt.Errorf("no event found for action %v attempt %d", actionID, attempt))
		}
		return nil, "", connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get event for action %v attempt %d: %w", actionID, attempt, err))
	}

	event, err := m.ToActionEvent()
	if err != nil {
		return nil, "", connect.NewError(connect.CodeInternal, fmt.Errorf("failed to deserialize event: %w", err))
	}

	if event.GetLogContext() == nil {
		return nil, "", connect.NewError(connect.CodeNotFound, fmt.Errorf("no log context found for action %v attempt %d", actionID, attempt))
	}

	return event.GetLogContext(), event.GetCluster(), nil
}

func setActionDetailsSpecFromActionSpec(details *workflow.ActionDetails, actionSpecBytes []byte) {
	specMsg := extractActionSpec(actionSpecBytes)
	if specMsg == nil {
		return
	}

	switch s := specMsg.Spec.(type) {
	case *workflow.ActionSpec_Task:
		if s.Task.GetSpec() != nil {
			details.Spec = &workflow.ActionDetails_Task{Task: s.Task.GetSpec()}
		}
	case *workflow.ActionSpec_Trace:
		if s.Trace.GetSpec() != nil {
			details.Spec = &workflow.ActionDetails_Trace{Trace: s.Trace.GetSpec()}
		}
	case *workflow.ActionSpec_Condition:
		details.Spec = &workflow.ActionDetails_Condition{Condition: s.Condition}
	}
}

// actionMetadataFromModel builds an ActionMetadata proto from DB model columns.
func actionMetadataFromModel(action *models.Action) *workflow.ActionMetadata {
	metadata := &workflow.ActionMetadata{
		ActionType:   workflow.ActionType(action.ActionType),
		FunctionName: action.FunctionName,
		// Deprecated field. Keep it set for clients that still read it.
		FuntionName: action.FunctionName,
	}
	if action.ParentActionName.Valid {
		metadata.Parent = action.ParentActionName.String
	}
	if action.ActionGroup.Valid {
		metadata.Group = action.ActionGroup.String
	}
	if action.EnvironmentName.Valid {
		metadata.EnvironmentName = action.EnvironmentName.String
	}

	if action.RunSource != "" {
		if v, ok := workflow.RunSource_value[action.RunSource]; ok {
			metadata.Source = workflow.RunSource(v)
		}
	}

	// The stored identity (subject, plus name/email when captured). Left nil for
	// unauthenticated runs or if the stored bytes are unreadable.
	if len(action.CreatedBy) > 0 {
		var id common.EnrichedIdentity
		if err := proto.Unmarshal(action.CreatedBy, &id); err == nil {
			metadata.ExecutedBy = &id
		}
	}

	if action.TriggerName.Valid {
		metadata.TriggerName = action.TriggerName.String
		metadata.TriggerId = &common.TriggerIdentifier{
			Name: &common.TriggerName{
				Project:  action.Project,
				Domain:   action.Domain,
				Name:     action.TriggerName.String,
				TaskName: action.TriggerTaskName.String,
			},
		}
		if action.TriggerRevision.Valid {
			metadata.TriggerId.Revision = uint64(action.TriggerRevision.Int64)
		}
	}

	switch workflow.ActionType(action.ActionType) {
	case workflow.ActionType_ACTION_TYPE_TASK:
		taskMeta := &workflow.TaskActionMetadata{
			TaskType: action.TaskType,
		}
		if action.TaskName.Valid {
			taskMeta.Id = &task.TaskIdentifier{
				Project: action.TaskProject.String,
				Domain:  action.TaskDomain.String,
				Name:    action.TaskName.String,
				Version: action.TaskVersion.String,
			}
		}
		if action.TaskShortName.Valid {
			taskMeta.ShortName = action.TaskShortName.String
		}
		metadata.Spec = &workflow.ActionMetadata_Task{Task: taskMeta}
	case workflow.ActionType_ACTION_TYPE_TRACE:
		traceMeta := &workflow.TraceActionMetadata{
			Name: action.FunctionName,
		}
		metadata.Spec = &workflow.ActionMetadata_Trace{Trace: traceMeta}
	case workflow.ActionType_ACTION_TYPE_CONDITION:
		condMeta := &workflow.ConditionActionMetadata{
			Name: action.FunctionName,
		}
		// Clients type-check the payload against metadata.condition.type before signaling, pull it from the stored spec.
		if spec := extractActionSpec(action.ActionSpec); spec != nil {
			if cond := spec.GetCondition(); cond != nil {
				condMeta.Type = cond.GetType()
				if condMeta.Name == "" {
					condMeta.Name = cond.GetName()
				}
			}
		}
		metadata.Spec = &workflow.ActionMetadata_Condition{Condition: condMeta}
	}

	return metadata
}

// extractRunSpec parses ActionSpec JSON to extract the RunSpec
func extractActionSpec(specProto []byte) *workflow.ActionSpec {
	if len(specProto) == 0 {
		return nil
	}
	var specMsg workflow.ActionSpec
	if err := proto.Unmarshal(specProto, &specMsg); err == nil {
		return &specMsg
	}
	return nil
}

// extractRunSpec parses ActionSpec JSON to extract the RunSpec
func extractRunSpec(specProto []byte) *task.RunSpec {
	if len(specProto) == 0 {
		return nil
	}
	spec := extractActionSpec(specProto)
	if spec == nil {
		return nil
	}
	return spec.RunSpec
}

func extractRunSpecFromActionModel(ctx context.Context, action *models.Action) *task.RunSpec {
	if action == nil {
		return nil
	}

	if len(action.RunSpec) > 0 {
		spec := &task.RunSpec{}
		if err := proto.Unmarshal(action.RunSpec, spec); err == nil {
			return spec
		} else {
			logger.Warnf(ctx, "Failed to unmarshal action.RunSpec for %s/%s/%s/%s, falling back to ActionSpec: %v",
				action.Project, action.Domain, action.RunName, action.Name, err)
		}
	}

	// Fallback to extract from ActionSpec
	return extractRunSpec(action.ActionSpec)
}

// Helper functions

// buildInputPrefix generates the input path prefix for the root action.
func buildInputPrefix(storagePrefix, project, domain, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s/inputs",
		strings.TrimRight(storagePrefix, "/"),
		project, domain, name)
}

// buildRunOutputBase generates the output base path for the run.
func buildRunOutputBase(storagePrefix, project, domain, name string) string {
	return fmt.Sprintf("%s/%s/%s/%s/",
		strings.TrimRight(storagePrefix, "/"),
		project, domain, name)
}

// convertRunToProto converts a repository Run to a proto Run
func (s *RunService) convertRunToProto(run *models.Run) *workflow.Run {
	if run == nil {
		return nil
	}

	runID := &common.RunIdentifier{
		Project: run.Project,
		Domain:  run.Domain,
		Name:    run.RunName,
	}

	action := &workflow.Action{
		Id: &common.ActionIdentifier{
			Run:  runID,
			Name: run.Name,
		},
		Metadata: actionMetadataFromModel(run),
		Status: &workflow.ActionStatus{
			Phase:       common.ActionPhase(run.Phase),
			StartTime:   timestamppb.New(run.CreatedAt),
			Attempts:    run.Attempts,
			CacheStatus: run.CacheStatus,
		},
	}
	if run.EndedAt.Valid {
		action.Status.EndTime = timestamppb.New(run.EndedAt.Time)
	}
	if run.DurationMs.Valid && run.DurationMs.Int64 >= 0 {
		ms := uint64(run.DurationMs.Int64)
		action.Status.DurationMs = &ms
	}

	var actionDetails workflow.ActionDetails
	if err := json.Unmarshal(run.ActionDetails, &actionDetails); err != nil {
		if len(run.ActionDetails) > 0 {
			logger.Warningf(context.Background(), "failed to unmarshal action details for run %s: %v", run.Name, err)
		}
	} else if actionDetails.Status != nil {
		action.Status.Attempts = actionDetails.Status.Attempts
		action.Status.CacheStatus = actionDetails.Status.CacheStatus
		if actionDetails.Status.StartTime != nil {
			action.Status.StartTime = actionDetails.Status.StartTime
		}
		if actionDetails.Status.EndTime != nil {
			action.Status.EndTime = actionDetails.Status.EndTime
		}
		if actionDetails.Status.DurationMs != nil {
			action.Status.DurationMs = actionDetails.Status.DurationMs
		} else if action.Status.StartTime != nil && action.Status.EndTime != nil {
			ms := uint64(action.Status.EndTime.AsTime().Sub(action.Status.StartTime.AsTime()).Milliseconds())
			action.Status.DurationMs = &ms
		}
	}

	spec := runSpec(run)
	return &workflow.Run{
		Action:      action,
		Labels:      runLabels(run, spec),
		Annotations: spec.GetAnnotations().GetValues(),
	}
}

// runSpec decodes a run's stored run spec.
func runSpec(run *models.Run) *task.RunSpec {
	var spec task.RunSpec
	if err := proto.Unmarshal(run.RunSpec, &spec); err != nil {
		logger.Warningf(context.Background(), "failed to unmarshal run spec for run %s: %v", run.RunName, err)
	}
	return &spec
}

// runLabels returns a run's labels. Runs created before the labels column existed have
// them only in their run spec.
func runLabels(run *models.Run, spec *task.RunSpec) map[string]string {
	if run.Labels == nil {
		return spec.GetLabels().GetValues()
	}
	var labels map[string]string
	if err := json.Unmarshal(run.Labels, &labels); err != nil {
		logger.Warningf(context.Background(), "failed to unmarshal labels for run %s: %v", run.RunName, err)
	}
	return labels
}

// convertActionToEnrichedProto converts a repository Action to an EnrichedAction proto
func (s *RunService) convertActionToEnrichedProto(action *models.Action) *workflow.EnrichedAction {
	if action == nil {
		return nil
	}

	actionID := &common.ActionIdentifier{
		Run: &common.RunIdentifier{
			Project: action.Project,
			Domain:  action.Domain,
			Name:    action.RunName,
		},
		Name: action.Name,
	}

	actionStatus := &workflow.ActionStatus{
		Phase:       common.ActionPhase(action.Phase),
		Attempts:    action.Attempts,
		StartTime:   timestamppb.New(action.CreatedAt),
		CacheStatus: action.CacheStatus,
	}

	if action.EndedAt.Valid {
		actionStatus.EndTime = timestamppb.New(action.EndedAt.Time)
	}

	if action.DurationMs.Valid && action.DurationMs.Int64 > 0 {
		durationMs := uint64(action.DurationMs.Int64)
		actionStatus.DurationMs = &durationMs
	}

	metadata := &workflow.ActionMetadata{
		Parent:       CoalesceNullString(action.ParentActionName),
		Group:        CoalesceNullString(action.ActionGroup),
		FunctionName: action.FunctionName,
	}

	return &workflow.EnrichedAction{
		Action: &workflow.Action{
			Id:       actionID,
			Metadata: metadata,
			Status:   actionStatus,
		},
		MeetsFilter: true,
	}
}

func (s *RunService) convertNodeUpdateToEnrichedProto(
	runID *common.RunIdentifier,
	update *nodeUpdate,
) *workflow.EnrichedAction {
	if update == nil || update.Node == nil || update.Node.Action == nil {
		return nil
	}

	action := update.Node.Action
	actionID := &common.ActionIdentifier{
		Run: &common.RunIdentifier{
			Project: runID.Project,
			Domain:  runID.Domain,
			Name:    runID.Name,
		},
		Name: action.Name,
	}

	actionStatus := &workflow.ActionStatus{
		Phase:       common.ActionPhase(action.Phase),
		StartTime:   timestamppb.New(action.CreatedAt),
		Attempts:    action.Attempts,
		CacheStatus: action.CacheStatus,
	}

	if action.EndedAt.Valid {
		actionStatus.EndTime = timestamppb.New(action.EndedAt.Time)
	}

	if action.DurationMs.Valid && action.DurationMs.Int64 > 0 {
		durationMs := uint64(action.DurationMs.Int64)
		actionStatus.DurationMs = &durationMs
	}

	metadata := &workflow.ActionMetadata{
		Parent: CoalesceNullString(action.ParentActionName),
		Group:  CoalesceNullString(action.ActionGroup),
	}

	// Pivot on known task types for response types
	switch workflow.ActionType(action.ActionType) {
	case workflow.ActionType_ACTION_TYPE_TRACE:
		metadata.Spec = &workflow.ActionMetadata_Trace{
			Trace: &workflow.TraceActionMetadata{
				Name: CoalesceNullString(action.TaskName),
			},
		}
	case workflow.ActionType_ACTION_TYPE_TASK:
		metadata.Spec = &workflow.ActionMetadata_Task{
			Task: &workflow.TaskActionMetadata{
				Id: &task.TaskIdentifier{
					Project: CoalesceNullString(action.TaskProject),
					Domain:  CoalesceNullString(action.TaskDomain),
					Name:    CoalesceNullString(action.TaskName),
					Version: CoalesceNullString(action.TaskVersion),
				},
				TaskType: action.TaskType,
			},
		}
		// Check if there's a task short name override, if so, use that. Otherwise, fall back to the parsed task name.
		if action.TaskShortName.Valid {
			metadata.GetTask().ShortName = action.TaskShortName.String
		} else {
			metadata.GetTask().ShortName = transformers.ExtractFunctionName(context.Background(), CoalesceNullString(action.TaskName), "")
		}
		metadata.EnvironmentName = action.EnvironmentName.String

	case workflow.ActionType_ACTION_TYPE_CONDITION:
		condMeta := &workflow.ConditionActionMetadata{
			Name: action.FunctionName,
		}
		if spec := extractActionSpec(action.ActionSpec); spec != nil {
			if cond := spec.GetCondition(); cond != nil {
				condMeta.Type = cond.GetType()
				if condMeta.Name == "" {
					condMeta.Name = cond.GetName()
				}
			}
		}
		metadata.Spec = &workflow.ActionMetadata_Condition{Condition: condMeta}
	case workflow.ActionType_ACTION_TYPE_UNSPECIFIED:
		// No-op, this should never happen.
	}

	metadata.FunctionName = action.FunctionName
	// Deprecated field. Keep it set for clients that still read it.
	metadata.FuntionName = action.FunctionName
	metadata.Source = workflow.RunSource(workflow.RunSource_value[action.RunSource])

	if action.TriggerName.Valid {
		metadata.TriggerName = action.TriggerName.String
		metadata.TriggerId = &common.TriggerIdentifier{
			Name: &common.TriggerName{
				Project:  action.Project,
				Domain:   action.Domain,
				Name:     action.TriggerName.String,
				TaskName: action.TriggerTaskName.String,
			},
		}
		if action.TriggerRevision.Valid {
			metadata.TriggerId.Revision = uint64(action.TriggerRevision.Int64)
		}
	}

	childrenPhaseCounts := make(map[int32]int32, len(update.Node.ChildPhaseCounts))
	for phase, count := range update.Node.ChildPhaseCounts {
		childrenPhaseCounts[int32(phase)] = int32(count)
	}

	return &workflow.EnrichedAction{
		Action: &workflow.Action{
			Id:       actionID,
			Metadata: metadata,
			Status:   actionStatus,
		},
		MeetsFilter:         update.MeetsFilter,
		ChildrenPhaseCounts: childrenPhaseCounts,
	}
}

// buildTaskGroups queries the DB for root actions and groups them by task name in memory.
func (s *RunService) buildTaskGroups(ctx context.Context, req *workflow.WatchGroupsRequest) ([]*workflow.TaskGroup, error) {
	var project, domain string
	if pid := req.GetProjectId(); pid != nil {
		project = pid.Name
		domain = pid.Domain
	}

	var startDate, endDate *time.Time
	if req.StartDate != nil {
		t := req.StartDate.AsTime()
		startDate = &t
	}
	if req.EndDate != nil {
		t := req.EndDate.AsTime()
		endDate = &t
	}

	rootActions, err := s.repo.ActionRepo().ListRootActions(ctx, project, domain, startDate, endDate, 1000)
	if err != nil {
		return nil, fmt.Errorf("failed to list root actions: %w", err)
	}

	// Group by task name extracted from ActionSpec JSON
	type recentAction struct {
		runName string
		phase   common.ActionPhase
		created time.Time
	}
	type groupAccum struct {
		taskName      string
		envName       string
		shortName     string
		count         int64
		latestTime    time.Time
		phaseCounts   map[common.ActionPhase]int64
		failCount     int64
		recentActions []recentAction
	}
	groups := make(map[string]*groupAccum)

	for _, action := range rootActions {
		taskName := extractTaskName(action.ActionSpec)
		if taskName == "" {
			taskName = action.Name // fallback to action name
		}

		g, ok := groups[taskName]
		if !ok {
			g = &groupAccum{
				taskName:    taskName,
				phaseCounts: make(map[common.ActionPhase]int64),
			}
			groups[taskName] = g
		}
		// Root actions arrive newest first, so the first non-empty value is the latest.
		if g.envName == "" {
			g.envName = action.EnvironmentName.String
		}
		if g.shortName == "" {
			g.shortName = action.TaskShortName.String
		}
		g.count++
		if action.CreatedAt.After(g.latestTime) {
			g.latestTime = action.CreatedAt
		}

		phase := common.ActionPhase(action.Phase)
		g.phaseCounts[phase]++

		if IsFailedPhase(phase) {
			g.failCount++
		}

		g.recentActions = append(g.recentActions, recentAction{
			runName: action.GetRunName(),
			phase:   phase,
			created: action.CreatedAt,
		})
	}

	// Convert to proto
	result := make([]*workflow.TaskGroup, 0, len(groups))
	for _, g := range groups {
		var phaseCounts []*workflow.TaskGroup_PhaseCounts
		for phase, count := range g.phaseCounts {
			phaseCounts = append(phaseCounts, &workflow.TaskGroup_PhaseCounts{
				Phase: phase,
				Count: count,
			})
		}

		var failRate float64
		if g.count > 0 {
			failRate = float64(g.failCount) / float64(g.count)
		}

		sort.Slice(g.recentActions, func(i, j int) bool {
			return g.recentActions[i].created.After(g.recentActions[j].created)
		})
		limit := 10
		if len(g.recentActions) < limit {
			limit = len(g.recentActions)
		}
		recentStatuses := make([]*workflow.TaskGroup_RecentStatus, limit)
		for i := 0; i < limit; i++ {
			recentStatuses[i] = &workflow.TaskGroup_RecentStatus{
				RunName: g.recentActions[i].runName,
				Phase:   g.recentActions[i].phase,
			}
		}

		tg := &workflow.TaskGroup{
			TaskName:           g.taskName,
			EnvironmentName:    g.envName,
			ShortName:          g.shortName,
			TotalRuns:          g.count,
			LatestRunTime:      timestamppb.New(g.latestTime),
			AverageFailureRate: failRate,
			PhaseCounts:        phaseCounts,
			RecentStatuses:     recentStatuses,
		}
		result = append(result, tg)
	}
	return result, nil
}

// extractTaskName attempts to extract the task name from an ActionSpec protobuf blob.
func extractTaskName(specBytes []byte) string {
	if len(specBytes) == 0 {
		return ""
	}
	var spec workflow.ActionSpec
	if err := proto.Unmarshal(specBytes, &spec); err != nil {
		return ""
	}
	if taskAction := spec.GetTask(); taskAction != nil {
		if id := taskAction.GetId(); id != nil && id.GetName() != "" {
			return id.GetName()
		}
		if taskSpec := taskAction.GetSpec(); taskSpec != nil && taskSpec.GetShortName() != "" {
			return taskSpec.GetShortName()
		}
	}
	return ""
}

// extractShortName extracts a human-readable function name from a task template ID name.
func extractShortName(name string) string {
	if name == "" {
		return ""
	}
	parts := strings.Split(name, ".")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return name
}

func fetchTaskSpecByID(ctx context.Context, taskRepo interfaces.TaskRepo, taskID *task.TaskIdentifier) (*task.TaskSpec, error) {
	taskModel, err := taskRepo.GetTask(ctx, transformers.ToTaskKey(taskID))
	if errors.Is(err, interfaces.ErrTaskNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	tasks, err := transformers.TaskModelsToTaskDetailsWithoutIdentity(ctx, []*models.Task{taskModel})
	if err != nil {
		return nil, err
	}
	return tasks[0].GetSpec(), nil
}

func fillDefaultInputs(inputs *task.Inputs, defaultInputs []*task.NamedParameter) *task.Inputs {
	inputMap := make(map[string]struct{}, len(inputs.GetLiterals()))
	for _, literal := range inputs.GetLiterals() {
		inputMap[literal.GetName()] = struct{}{}
	}
	if inputs == nil {
		inputs = &task.Inputs{}
	}
	for _, param := range defaultInputs {
		if _, ok := inputMap[param.GetName()]; !ok {
			defaultValue := param.GetParameter().GetDefault()
			if defaultValue != nil {
				inputs.Literals = append(inputs.Literals, &task.NamedLiteral{
					Name:  param.GetName(),
					Value: defaultValue,
				})
			}
		}
	}
	return inputs
}

// mergeInputs returns a copy of base with the literals and context entries of override
// replacing those of the same name, and any new ones appended.
func mergeInputs(base, override *task.Inputs) *task.Inputs {
	merged := proto.Clone(base).(*task.Inputs)
	for _, lit := range override.GetLiterals() {
		idx := slices.IndexFunc(merged.Literals, func(l *task.NamedLiteral) bool { return l.GetName() == lit.GetName() })
		if idx >= 0 {
			merged.Literals[idx] = lit
		} else {
			merged.Literals = append(merged.Literals, lit)
		}
	}
	for _, kv := range override.GetContext() {
		idx := slices.IndexFunc(merged.Context, func(c *core.KeyValuePair) bool { return c.GetKey() == kv.GetKey() })
		if idx >= 0 {
			merged.Context[idx] = kv
		} else {
			merged.Context = append(merged.Context, kv)
		}
	}
	return merged
}

func taskIdFromTaskSpec(taskSpec *task.TaskSpec) *task.TaskIdentifier {
	if taskSpec == nil {
		return nil
	}
	return &task.TaskIdentifier{
		Project: taskSpec.GetTaskTemplate().GetId().GetProject(),
		Domain:  taskSpec.GetTaskTemplate().GetId().GetDomain(),
		Name:    taskSpec.GetTaskTemplate().GetId().GetName(),
		Version: taskSpec.GetTaskTemplate().GetId().GetVersion(),
	}
}

// convertWatchRequestToListInput converts a WatchRunsRequest to a ListResourceInput for the initial run snapshot.
func (s *RunService) convertWatchRequestToListInput(req *workflow.WatchRunsRequest) interfaces.ListResourceInput {
	scopeFilter := interfaces.Filter(impl.NewIsRootActionFilter())
	switch target := req.Target.(type) {
	case *workflow.WatchRunsRequest_ProjectId:
		scopeFilter = scopeFilter.And(impl.NewProjectIdFilter(target.ProjectId))
	case *workflow.WatchRunsRequest_TaskId:
		scopeFilter = scopeFilter.And(impl.NewRunTaskIdFilter(target.TaskId))
	}
	return interfaces.ListResourceInput{
		Limit:  100,
		Filter: scopeFilter,
	}
}

// runMatchesFilter checks if a run matches the WatchRunsRequest filter criteria
func (s *RunService) runMatchesFilter(run *models.Run, req *workflow.WatchRunsRequest) bool {
	if req.Target == nil {
		return true
	}

	switch target := req.Target.(type) {
	case *workflow.WatchRunsRequest_ProjectId:
		return run.Project == target.ProjectId.Name &&
			run.Domain == target.ProjectId.Domain
	case *workflow.WatchRunsRequest_TaskId:
		return run.TaskProject.String == target.TaskId.GetProject() &&
			run.TaskDomain.String == target.TaskId.GetDomain() &&
			run.TaskName.String == target.TaskId.GetName() &&
			run.TaskVersion.String == target.TaskId.GetVersion()
	default:
		return true
	}
}
