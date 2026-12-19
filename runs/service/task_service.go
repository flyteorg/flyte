package service

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	commonpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project/projectconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task/taskconnect"
	triggerpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	"github.com/flyteorg/flyte/v2/runs/repository/impl"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
	"github.com/flyteorg/flyte/v2/runs/repository/transformers"
)

type taskService struct {
	taskconnect.UnimplementedTaskServiceHandler
	db            interfaces.Repository
	projectClient projectconnect.ProjectServiceClient
}

func NewTaskService(repo interfaces.Repository, projectClient projectconnect.ProjectServiceClient) taskconnect.TaskServiceHandler {
	return &taskService{
		db:            repo,
		projectClient: projectClient,
	}
}

func (s *taskService) DeployTask(ctx context.Context, c *connect.Request[task.DeployTaskRequest]) (*connect.Response[task.DeployTaskResponse], error) {
	request := c.Msg

	if err := request.Validate(); err != nil {
		logger.Errorf(ctx, "Invalid DeployTask request: %v", err)
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := validateProjectExists(ctx, s.projectClient, request.GetTaskId().GetProject()); err != nil {
		return nil, err
	}

	taskSpec := request.GetSpec()

	// Truncate fields that exceed maximum length.
	if env := taskSpec.GetEnvironment(); env != nil {
		env.Description = truncateShortDescription(env.GetDescription())
	}
	if doc := taskSpec.GetDocumentation(); doc != nil {
		doc.ShortDescription = truncateShortDescription(doc.GetShortDescription())
		doc.LongDescription = truncateLongDescription(doc.GetLongDescription())
	}

	taskId := request.GetTaskId()

	// Build trigger models before writing anything, so validation failures are
	// caught before we touch the DB (mirrors close-source TaskService.DeployTask).
	triggerModels, err := buildTriggerModels(ctx, taskId, request.GetTriggers())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.validatePinnedTriggerVersions(ctx, taskId, request.GetTriggers()); err != nil {
		return nil, err
	}

	taskModel, err := transformers.NewTaskModel(ctx, taskId, taskSpec)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	taskModel.TotalTriggers = uint32(len(request.GetTriggers()))

	// Single transaction: upsert task + insert trigger revisions + refresh task meta.
	if err := s.db.TaskRepo().CreateTask(ctx, taskModel, triggerModels); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&task.DeployTaskResponse{}), nil
}

// buildTriggerModels converts the embedded TaskTrigger list into Trigger revision models
// ready for persistence. Validation (e.g. cron expression) is performed here so errors
// surface before any DB write occurs.
func buildTriggerModels(
	ctx context.Context,
	taskId *task.TaskIdentifier,
	taskTriggers []*task.TaskTrigger,
) ([]*models.Trigger, error) {
	triggerModels := make([]*models.Trigger, 0, len(taskTriggers))
	for _, tt := range taskTriggers {
		// Validate cron expression up-front.
		if err := validateCronExpression(tt.GetName(), tt.GetAutomationSpec()); err != nil {
			return nil, err
		}

		// A trigger follows the task being deployed unless it pins a task version.
		taskVersion := taskId.GetVersion()
		if pinned := tt.GetSpec().GetTaskVersion(); pinned != "" {
			taskVersion = pinned
		}

		spec := &triggerpb.TriggerSpec{
			Active:      tt.GetSpec().GetActive(),
			TaskVersion: taskVersion,
			Description: truncateShortDescription(tt.GetSpec().GetDescription()),
			RunSpec:     tt.GetSpec().GetRunSpec(),
		}
		// Carry over whichever input form the request used — inline literals or an offloaded URI.
		if offloaded := tt.GetSpec().GetOffloadedInputData(); offloaded != nil {
			spec.InputWrapper = &triggerpb.TriggerSpec_OffloadedInputData{OffloadedInputData: offloaded}
		} else if inputs := tt.GetSpec().GetInputs(); inputs != nil {
			spec.InputWrapper = &triggerpb.TriggerSpec_Inputs{Inputs: inputs}
		}
		id := &commonpb.TriggerIdentifier{
			Name: &commonpb.TriggerName{
				Project:  taskId.GetProject(),
				Domain:   taskId.GetDomain(),
				TaskName: taskId.GetName(),
				Name:     tt.GetName(),
			},
			// Revision 0: repo will compute the next revision inside the transaction.
			Revision: 0,
		}
		m, err := transformers.NewTriggerModel(ctx, id, spec, tt.GetAutomationSpec())
		if err != nil {
			logger.Errorf(ctx, "failed to build trigger model for %q: %v", tt.GetName(), err)
			return nil, fmt.Errorf("failed to build trigger model for %q: %w", tt.GetName(), err)
		}
		triggerModels = append(triggerModels, m)
	}
	return triggerModels, nil
}

// validatePinnedTriggerVersions checks that every trigger pinned to another version of the
// task points at a version that is already deployed.
func (s *taskService) validatePinnedTriggerVersions(
	ctx context.Context,
	taskId *task.TaskIdentifier,
	taskTriggers []*task.TaskTrigger,
) error {
	for _, tt := range taskTriggers {
		pinned := tt.GetSpec().GetTaskVersion()
		if pinned == "" || pinned == taskId.GetVersion() {
			continue
		}
		key := transformers.ToTaskKey(taskId)
		key.Version = pinned
		if _, err := s.db.TaskRepo().GetTask(ctx, key); err != nil {
			if errors.Is(err, interfaces.ErrTaskNotFound) {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
					"trigger %q pins task version %q, which is not deployed for task %q",
					tt.GetName(), pinned, taskId.GetName()))
			}
			return connect.NewError(connect.CodeInternal, err)
		}
	}
	return nil
}

func (s *taskService) GetTaskDetails(ctx context.Context, c *connect.Request[task.GetTaskDetailsRequest]) (*connect.Response[task.GetTaskDetailsResponse], error) {
	request := c.Msg
	model, err := s.db.TaskRepo().GetTask(ctx, transformers.ToTaskKey(request.GetTaskId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}

	// TODO(nary): Add identity enrichment after adding auth
	tasks, err := transformers.TaskModelsToTaskDetailsWithoutIdentity(ctx, []*models.Task{model})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&task.GetTaskDetailsResponse{
		Details: tasks[0],
	}), nil
}

// ListTasks lists tasks based on the provided request. This implicitly returns a list that is sorted by project, domain, name in descending order.
// Thus there is no need to add a sort by name clause to this request.
func (s *taskService) ListTasks(ctx context.Context, c *connect.Request[task.ListTasksRequest]) (*connect.Response[task.ListTasksResponse], error) {
	request := c.Msg

	// TODO(nary): Add auth and get organization from identity context
	// org := authz.IdentityContextFromContext(ctx).Organization()
	// For now, we'll skip org-level filtering

	// Convert request to ListResourceInput
	listInput, err := impl.NewListResourceInputFromProto(request.GetRequest(), models.TaskColumns)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Apply scope filters based on request
	switch scope := request.GetScopeBy().(type) {
	case *task.ListTasksRequest_ProjectId:
		// Filter by project (org + project + domain)
		projectFilter := impl.NewProjectIdFilter(scope.ProjectId)
		listInput.ScopeByFilter = projectFilter
	}

	// Handle known filters
	if request.GetKnownFilters() != nil {
		for _, knownFilter := range request.GetKnownFilters() {
			switch filterType := knownFilter.GetFilterBy().(type) {
			case *task.ListTasksRequest_KnownFilter_DeployedBy:
				deployedByFilter := impl.NewDeployedByFilter(filterType.DeployedBy)
				if listInput.Filter == nil {
					listInput.Filter = deployedByFilter
				} else {
					listInput.Filter = listInput.Filter.And(deployedByFilter)
				}
			}
		}
	}

	taskResWithCounts, err := s.db.TaskRepo().ListTasks(ctx, listInput)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	// TODO(nary): Extract task names and get latest runs after adding ActionRepo.GetLatestRunByTasks
	// For now, return tasks without latest run information
	var latestRuns map[models.TaskName]*models.Action

	// TODO(nary): Add identity enrichment after adding auth
	tasks, taskMetadata, err := transformers.TaskListResultToTasksAndMetadata(
		ctx, taskResWithCounts, latestRuns, nil, false, false)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	var token string
	if len(tasks) > 0 && len(tasks) == int(listInput.Limit) {
		token = fmt.Sprintf("%d", listInput.Offset+listInput.Limit)
	}

	return connect.NewResponse(&task.ListTasksResponse{
		Tasks:    tasks,
		Token:    token,
		Metadata: taskMetadata,
	}), nil
}

// ListVersions lists versions based on the provided request. This implicitly returns a list that is sorted by deployedAt in descending order.
func (s *taskService) ListVersions(ctx context.Context, c *connect.Request[task.ListVersionsRequest]) (*connect.Response[task.ListVersionsResponse], error) {
	request := c.Msg

	// Convert request to ListResourceInput
	listInput, err := impl.NewListResourceInputFromProto(request.GetRequest(), models.TaskVersionColumns)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Add task name filter
	taskNameFilter := impl.NewTaskNameFilter(request.GetTaskName())
	listInput = listInput.WithFilter(taskNameFilter)

	versionModels, err := s.db.TaskRepo().ListVersions(ctx, listInput)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	versions := transformers.VersionModelsToVersionResponses(versionModels)

	// Generate pagination token
	var token string
	if len(versions) > 0 && len(versions) == int(listInput.Limit) {
		token = fmt.Sprintf("%d", listInput.Offset+listInput.Limit)
	}

	return connect.NewResponse(&task.ListVersionsResponse{
		Versions: versions,
		Token:    token,
	}), nil
}
