package executor

import (
	"context"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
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

	// triggers holds the state of each trigger, by trigger key.
	triggers sync.Map // string -> *triggerState
}

// triggerState is what the executor keeps about one trigger between firings.
type triggerState struct {
	// mu serializes firings of the trigger, so a live tick and a catch-up firing cannot both count a
	// free concurrency slot before either has created its run. Firings without a limit share the
	// lock: they need not wait for each other, but one still in flight when a limit is deployed
	// must finish before the first limited firing counts.
	mu sync.RWMutex

	// newest is the latest revision of the trigger that has fired, with its concurrency limit.
	newestMu sync.Mutex
	newest   triggerLimit

	// resumed holds when each queued run holding a slot was last resumed. Guarded by mu held
	// exclusively.
	resumed map[string]time.Time
}

type triggerLimit struct {
	revision uint64
	limit    uint32
}

// NewTriggerExecutor rate-limits scheduled calls to the in-process run service.
func NewTriggerExecutor(runs workflowconnect.RunServiceHandler, qps float64, burst int) *TriggerExecutor {
	return &TriggerExecutor{
		runs:    runs,
		limiter: rate.NewLimiter(rate.Limit(qps), burst),
	}
}

// resumeInterval is how long a queued run is left alone after it was resumed.
const resumeInterval = 10 * time.Minute

// latest returns the newest revision seen of the trigger, which is own unless a later one has fired.
func (s *triggerState) latest(own triggerLimit) triggerLimit {
	s.newestMu.Lock()
	defer s.newestMu.Unlock()
	if own.revision >= s.newest.revision {
		s.newest = own
	}
	return s.newest
}

// lock takes the lock a firing of t needs, and returns the concurrency limit to apply. A firing can
// wait long enough for the trigger to be redeployed: once the new revision has fired, its limit
// applies to the older firing as well.
func (s *triggerState) lock(t *models.Trigger) (limit uint32, unlock func()) {
	current := triggerLimit{revision: t.LatestRevision, limit: concurrencyLimit(t)}
	for {
		current = s.latest(current)
		if current.limit > 0 {
			s.mu.Lock()
			unlock = s.mu.Unlock
		} else {
			s.mu.RLock()
			unlock = s.mu.RUnlock
		}
		if s.latest(current).revision == current.revision {
			return current.limit, unlock
		}
		unlock()
	}
}

// nextToResume picks the queued run to resume and records that it is, or returns "" if none is due.
// Runs never resumed come first, then the one resumed longest ago, so every run gets its turn.
func (s *triggerState) nextToResume(queued []string, now time.Time) string {
	resumed := make(map[string]time.Time, len(queued))
	next := ""
	for _, name := range queued {
		at, ok := s.resumed[name]
		if ok {
			resumed[name] = at
		}
		if now.Sub(at) >= resumeInterval && (next == "" || at.Before(s.resumed[next])) {
			next = name
		}
	}
	if next != "" {
		resumed[next] = now
	}
	// Runs that no longer hold a slot are forgotten.
	s.resumed = resumed
	return next
}

func (e *TriggerExecutor) triggerState(t *models.Trigger) *triggerState {
	key := strings.Join([]string{t.Project, t.Domain, t.TaskName, t.Name}, "/")
	v, _ := e.triggers.LoadOrStore(key, &triggerState{})
	return v.(*triggerState)
}

// Execute fires a single CreateRun for the trigger at the given scheduled time.
// It uses a deterministic run name so that duplicate executions are idempotent.
func (e *TriggerExecutor) Execute(ctx context.Context, t *models.Trigger, scheduledAt time.Time) error {
	if err := e.limiter.Wait(ctx); err != nil {
		return err
	}

	runName := runName(t, scheduledAt)

	state := e.triggerState(t)
	limit, unlock := state.lock(t)
	defer unlock()
	if limit > 0 {
		active, err := e.listActiveRuns(ctx, t, limit)
		if err != nil {
			return fmt.Errorf("failed to count active runs of trigger %s/%s/%s: %w", t.Project, t.Domain, t.Name, err)
		}
		// A retry of a firing whose run already exists goes on to CreateRun, which reports
		// AlreadyExists and enqueues the run again if it was left QUEUED; it adds no run.
		retry := containsRun(active, runName)
		if !retry && uint32(len(active)) >= limit {
			// The run may be active but not among the first limit runs, if the limit was lowered.
			if retry, err = e.isRunQueued(ctx, t, runName); err != nil {
				return fmt.Errorf("failed to look up run %s of trigger %s/%s/%s: %w", runName, t.Project, t.Domain, t.Name, err)
			}
		}
		if !retry && uint32(len(active)) >= limit {
			// SKIP (the only behavior today, and what UNSPECIFIED means): drop this firing.
			logger.Infof(ctx, "scheduler: skipping run %s for trigger %s/%s/%s at %s: %d runs active, concurrency limit is %d",
				runName, t.Project, t.Domain, t.Name, scheduledAt.Format(time.RFC3339), len(active), limit)
			e.resumeQueuedRun(ctx, t, state, scheduledAt, active)
			return nil
		}
	}

	_, err := e.runs.CreateRun(ctx, connect.NewRequest(buildCreateRunRequest(t, runName, scheduledAt)))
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

func buildCreateRunRequest(t *models.Trigger, runName string, scheduledAt time.Time) *workflow.CreateRunRequest {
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
	return createReq
}

// resumeQueuedRun asks the run service to resume one of the QUEUED runs holding the trigger's
// concurrency slots. A CreateRun interrupted after it stored a run but before it enqueued it
// leaves the run QUEUED for good, which would otherwise block every later firing. CreateRun on
// an existing QUEUED run enqueues it from its own stored spec (this request's inputs are not
// used) and is a no-op if it is already enqueued. Later skipped firings resume the others: one call
// is covered by this firing's rate-limit token, and does not hold up the trigger's lock. A run is
// resumed at most once per resumeInterval, as most queued runs are only waiting to start.
func (e *TriggerExecutor) resumeQueuedRun(ctx context.Context, t *models.Trigger, state *triggerState, scheduledAt time.Time, active []*workflow.Run) {
	var queued []string
	for _, run := range active {
		name := run.GetAction().GetId().GetRun().GetName()
		if name != "" && run.GetAction().GetStatus().GetPhase() == common.ActionPhase_ACTION_PHASE_QUEUED {
			queued = append(queued, name)
		}
	}
	name := state.nextToResume(queued, time.Now())
	if name == "" {
		return
	}
	_, err := e.runs.CreateRun(ctx, connect.NewRequest(buildCreateRunRequest(t, name, scheduledAt)))
	if err != nil && connect.CodeOf(err) != connect.CodeAlreadyExists {
		logger.Warnf(ctx, "scheduler: failed to resume queued run %s of trigger %s/%s/%s: %v",
			name, t.Project, t.Domain, t.Name, err)
	}
}

func containsRun(runs []*workflow.Run, name string) bool {
	for _, run := range runs {
		if run.GetAction().GetId().GetRun().GetName() == name {
			return true
		}
	}
	return false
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

// listRunsMaxPageSize is the largest page ListRuns accepts (runs/repository/impl/requests.go).
const listRunsMaxPageSize = 200

// listActiveRuns returns the unfinished runs of the trigger, reading at most limit of them. It pages
// through ListRuns so a limit above the maximum page size still works.
func (e *TriggerExecutor) listActiveRuns(ctx context.Context, t *models.Trigger, limit uint32) ([]*workflow.Run, error) {
	var active []*workflow.Run
	token := ""
	for uint32(len(active)) < limit {
		resp, err := e.runs.ListRuns(ctx, connect.NewRequest(&workflow.ListRunsRequest{
			Request: &common.ListRequest{
				Limit: min(limit-uint32(len(active)), listRunsMaxPageSize),
				Token: token,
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
			return nil, err
		}
		active = append(active, resp.Msg.GetRuns()...)
		token = resp.Msg.GetToken()
		if token == "" || len(resp.Msg.GetRuns()) == 0 {
			break
		}
	}
	return active, nil
}

// isRunQueued reports whether the trigger has a run of that name which is still QUEUED.
func (e *TriggerExecutor) isRunQueued(ctx context.Context, t *models.Trigger, name string) (bool, error) {
	resp, err := e.runs.ListRuns(ctx, connect.NewRequest(&workflow.ListRunsRequest{
		Request: &common.ListRequest{
			Limit: 1,
			Filters: []*common.Filter{
				{Function: common.Filter_EQUAL, Field: "run_name", Values: []string{name}},
				{
					Function: common.Filter_VALUE_IN,
					Field:    "phase",
					Values:   []string{strconv.Itoa(int(common.ActionPhase_ACTION_PHASE_QUEUED))},
				},
			},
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
		return false, err
	}
	return containsRun(resp.Msg.GetRuns(), name), nil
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
