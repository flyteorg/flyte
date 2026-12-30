package executor

import (
	"context"
	"fmt"
	"hash/fnv"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	corepb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	taskpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

// TriggerExecutor creates runs for scheduled trigger executions.
type TriggerExecutor struct {
	runs    workflowconnect.RunServiceHandler
	limiter *rate.Limiter
}

// NewTriggerExecutor rate-limits scheduled calls to the in-process run service.
func NewTriggerExecutor(runs workflowconnect.RunServiceHandler, qps float64, burst int) *TriggerExecutor {
	return &TriggerExecutor{
		runs:    runs,
		limiter: rate.NewLimiter(rate.Limit(qps), burst),
	}
}

// Execute fires a single CreateRun for the trigger at the given scheduled time.
// It uses a deterministic run name so that duplicate executions are idempotent.
func (e *TriggerExecutor) Execute(ctx context.Context, t *models.Trigger, scheduledAt time.Time) error {
	if err := e.limiter.Wait(ctx); err != nil {
		return err
	}

	runName := runName(t, scheduledAt)

	if limit := concurrencyLimit(t); limit > 0 {
		active, err := e.countActiveRuns(ctx, t, limit)
		if err != nil {
			return fmt.Errorf("failed to count active runs of trigger %s/%s/%s: %w", t.Project, t.Domain, t.Name, err)
		}
		// SKIP (the only behavior today, and what UNSPECIFIED means): drop this firing.
		if active >= limit {
			logger.Infof(ctx, "scheduler: skipping run %s for trigger %s/%s/%s at %s: %d runs active, concurrency limit is %d",
				runName, t.Project, t.Domain, t.Name, scheduledAt.Format(time.RFC3339), active, limit)
			return nil
		}
	}

	createReq := &workflow.CreateRunRequest{
		Id: &workflow.CreateRunRequest_RunId{
			RunId: &common.RunIdentifier{
				Project: t.Project,
				Domain:  t.Domain,
				Name:    runName,
			},
		},
		Task: &workflow.CreateRunRequest_TriggerName{
			TriggerName: &common.TriggerName{
				Project:  t.Project,
				Domain:   t.Domain,
				Name:     t.Name,
				TaskName: t.TaskName,
			},
		},
		Source: workflow.RunSource_RUN_SOURCE_SCHEDULE_TRIGGER,
		// The scheduled fire time. The run service stamps it onto the run so it surfaces as
		// flyte.ctx().run_start_time (SDK >= 2.3.6). For older triggers that pin the time to an
		// input variable, it is additionally injected as the kickoff input arg below.
		RunStartTime: timestamppb.New(scheduledAt),
	}

	// Inject the scheduled time as the kickoff input arg if the trigger spec defines one.
	// Triggers registered by SDKs that offload inputs do not set a kickoff arg and rely on
	// run_start_time above instead.
	if argName := kickoffTimeInputArg(t); argName != "" {
		createReq.InputWrapper = &workflow.CreateRunRequest_Inputs{
			Inputs: appendKickoffTimeInput(nil, argName, scheduledAt),
		}
	}

	req := connect.NewRequest(createReq)

	_, err := e.runs.CreateRun(ctx, req)
	if err != nil {
		// AlreadyExists means the run was already fired — treat as success.
		if connect.CodeOf(err) == connect.CodeAlreadyExists {
			logger.Infof(ctx, "scheduler: run %s already exists, skipping", runName)
			return nil
		}
		return err
	}

	logger.Infof(ctx, "scheduler: fired run %s for trigger %s/%s/%s at %s",
		runName, t.Project, t.Domain, t.Name, scheduledAt.Format(time.RFC3339))
	return nil
}

// activeRunPhases are the phases of a run that has not finished yet.
var activeRunPhases = []string{
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_UNSPECIFIED)),
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_QUEUED)),
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_WAITING_FOR_RESOURCES)),
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_INITIALIZING)),
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_RUNNING)),
	strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_PAUSED)),
}

// countActiveRuns returns the number of unfinished runs of the trigger, counting at most limit.
func (e *TriggerExecutor) countActiveRuns(ctx context.Context, t *models.Trigger, limit uint32) (uint32, error) {
	resp, err := e.runs.ListRuns(ctx, connect.NewRequest(&workflow.ListRunsRequest{
		Request: &common.ListRequest{
			Limit: limit,
			Filters: []*common.Filter{{
				Function: common.Filter_VALUE_IN,
				Field:    "phase",
				Values:   activeRunPhases,
			}},
		},
		ScopeBy: &workflow.ListRunsRequest_TriggerName{
			TriggerName: &common.TriggerName{
				Project:  t.Project,
				Domain:   t.Domain,
				Name:     t.Name,
				TaskName: t.TaskName,
			},
		},
	}))
	if err != nil {
		return 0, err
	}
	return uint32(len(resp.Msg.GetRuns())), nil
}

// parseAutomationSpec returns the trigger's AutomationSpec, or nil if it is not set or cannot be parsed.
func parseAutomationSpec(t *models.Trigger) *taskpb.TriggerAutomationSpec {
	if len(t.AutomationSpec) == 0 {
		return nil
	}
	spec := &taskpb.TriggerAutomationSpec{}
	if err := proto.Unmarshal(t.AutomationSpec, spec); err != nil {
		return nil
	}
	return spec
}

// concurrencyLimit returns the maximum number of active runs of the trigger, or 0 for no limit.
func concurrencyLimit(t *models.Trigger) uint32 {
	return parseAutomationSpec(t).GetConcurrencyPolicy().GetMax()
}

// kickoffTimeInputArg extracts the KickoffTimeInputArg from the trigger's AutomationSpec.
// Returns "" if not set or the spec cannot be parsed.
func kickoffTimeInputArg(t *models.Trigger) string {
	return parseAutomationSpec(t).GetSchedule().GetKickoffTimeInputArg()
}

// runName returns a deterministic run name for a scheduled trigger execution.
func runName(t *models.Trigger, scheduledAt time.Time) string {
	h := fnv.New64()
	_, _ = fmt.Fprintf(h, "%s:%s:%s:%s:%d:%d:%d:%d:%d:%d",
		t.Project, t.Domain, t.TaskName, t.Name,
		scheduledAt.Year(), scheduledAt.Month(), scheduledAt.Day(),
		scheduledAt.Hour(), scheduledAt.Minute(), scheduledAt.Second())
	return fmt.Sprintf("r%x", h.Sum64())
}

// appendKickoffTimeInput adds a datetime literal for the kickoff time to the inputs.
func appendKickoffTimeInput(inputs *taskpb.Inputs, argName string, scheduledAt time.Time) *taskpb.Inputs {
	if inputs == nil {
		inputs = &taskpb.Inputs{}
	}
	inputs.Literals = append(inputs.Literals, &taskpb.NamedLiteral{
		Name: argName,
		Value: &corepb.Literal{
			Value: &corepb.Literal_Scalar{
				Scalar: &corepb.Scalar{
					Value: &corepb.Scalar_Primitive{
						Primitive: &corepb.Primitive{
							Value: &corepb.Primitive_Datetime{
								Datetime: timestamppb.New(scheduledAt),
							},
						},
					},
				},
			},
		},
	})
	return inputs
}
