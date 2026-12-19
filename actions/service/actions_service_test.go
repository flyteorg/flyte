package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/flyteorg/flyte/v2/actions/k8s"
	"github.com/flyteorg/flyte/v2/actions/service/mocks"
	executorv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions/actionsconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
)

var (
	testActionID = &common.ActionIdentifier{
		Run: &common.RunIdentifier{
			Project: "project",
			Domain:  "domain",
			Name:    "run",
		},
		Name: "action",
	}

	testAction = &actions.Action{
		ActionId:      testActionID,
		InputUri:      "s3://bucket/input",
		RunOutputBase: "s3://bucket/output",
		Spec: &actions.Action_Task{
			Task: &workflow.TaskAction{
				Spec: &task.TaskSpec{
					TaskTemplate: &core.TaskTemplate{
						Type: "container",
					},
				},
			},
		},
	}
)

func TestEnqueue(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Enqueue(mock.Anything, testAction, (*task.RunSpec)(nil)).Return(nil)

		resp, err := svc.Enqueue(context.Background(), connect.NewRequest(&actions.EnqueueRequest{
			Action: testAction,
		}))

		assert.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("client error returns internal", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Enqueue(mock.Anything, testAction, (*task.RunSpec)(nil)).Return(errors.New("k8s error"))

		_, err := svc.Enqueue(context.Background(), connect.NewRequest(&actions.EnqueueRequest{
			Action: testAction,
		}))

		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	})

	t.Run("already exists is preserved", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Enqueue(mock.Anything, testAction, (*task.RunSpec)(nil)).
			Return(connect.NewError(connect.CodeAlreadyExists, errors.New("already exists")))

		_, err := svc.Enqueue(context.Background(), connect.NewRequest(&actions.EnqueueRequest{
			Action: testAction,
		}))

		assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))
	})
}

func TestUpdate(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		status := &workflow.ActionStatus{Phase: common.ActionPhase_ACTION_PHASE_SUCCEEDED}
		m.EXPECT().PutStatus(mock.Anything, testActionID, uint32(1), status, (*common.ActionAddress)(nil)).Return(nil)

		resp, err := svc.Update(context.Background(), connect.NewRequest(&actions.UpdateRequest{
			ActionId: testActionID,
			Attempt:  1,
			Status:   status,
		}))

		assert.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("passes the address through", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		status := &workflow.ActionStatus{Phase: common.ActionPhase_ACTION_PHASE_RUNNING}
		address := &common.ActionAddress{
			Pod:     &common.PodAddress{Namespace: "ns", Name: "agent-0", Ip: "10.0.0.7", Port: 8080},
			Path:    "/s/x",
			Cluster: "c1",
		}
		m.EXPECT().PutStatus(mock.Anything, testActionID, uint32(1), status, address).Return(nil)

		_, err := svc.Update(context.Background(), connect.NewRequest(&actions.UpdateRequest{
			ActionId: testActionID,
			Attempt:  1,
			Status:   status,
			Address:  address,
		}))
		assert.NoError(t, err)
	})

	t.Run("client error returns internal", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		status := &workflow.ActionStatus{Phase: common.ActionPhase_ACTION_PHASE_RUNNING}
		m.EXPECT().PutStatus(mock.Anything, testActionID, uint32(1), status, (*common.ActionAddress)(nil)).Return(errors.New("write failed"))

		_, err := svc.Update(context.Background(), connect.NewRequest(&actions.UpdateRequest{
			ActionId: testActionID,
			Attempt:  1,
			Status:   status,
		}))

		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	})

	t.Run("typed client error passes through", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		status := &workflow.ActionStatus{Phase: common.ActionPhase_ACTION_PHASE_RUNNING}
		m.EXPECT().PutStatus(mock.Anything, testActionID, uint32(1), status, (*common.ActionAddress)(nil)).
			Return(connect.NewError(connect.CodeNotFound, errors.New("not found")))

		_, err := svc.Update(context.Background(), connect.NewRequest(&actions.UpdateRequest{
			ActionId: testActionID,
			Attempt:  1,
			Status:   status,
		}))

		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})
}

func TestAbort(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		reason := "user requested"
		m.EXPECT().AbortAction(mock.Anything, testActionID, &reason).Return(nil)

		resp, err := svc.Abort(context.Background(), connect.NewRequest(&actions.AbortRequest{
			ActionId: testActionID,
			Reason:   &reason,
		}))

		assert.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("client error returns internal", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().AbortAction(mock.Anything, testActionID, (*string)(nil)).Return(errors.New("delete failed"))

		_, err := svc.Abort(context.Background(), connect.NewRequest(&actions.AbortRequest{
			ActionId: testActionID,
		}))

		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	})

	t.Run("typed client error passes through", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().AbortAction(mock.Anything, testActionID, (*string)(nil)).
			Return(connect.NewError(connect.CodeNotFound, errors.New("not found")))

		_, err := svc.Abort(context.Background(), connect.NewRequest(&actions.AbortRequest{
			ActionId: testActionID,
		}))

		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})
}

func TestSignal(t *testing.T) {
	value := &core.Literal{
		Value: &core.Literal_Scalar{Scalar: &core.Scalar{
			Value: &core.Scalar_Primitive{Primitive: &core.Primitive{
				Value: &core.Primitive_Boolean{Boolean: true},
			}},
		}},
	}
	signalledBy := &common.EnrichedIdentity{
		Principal: &common.EnrichedIdentity_User{
			User: &common.User{Id: &common.UserIdentifier{Subject: "user@example.com"}},
		},
	}

	t.Run("success extracts caller subject", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Signal(mock.Anything, testActionID, value, "user@example.com").Return(nil)

		resp, err := svc.Signal(context.Background(), connect.NewRequest(&actions.SignalRequest{
			ActionId:    testActionID,
			Value:       value,
			SignalledBy: signalledBy,
		}))

		assert.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("typed client error passes through", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Signal(mock.Anything, testActionID, value, "").
			Return(connect.NewError(connect.CodeNotFound, errors.New("not found")))

		_, err := svc.Signal(context.Background(), connect.NewRequest(&actions.SignalRequest{
			ActionId: testActionID,
			Value:    value,
		}))

		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})

	t.Run("untyped client error becomes internal", func(t *testing.T) {
		m := mocks.NewActionsClientInterface(t)
		svc := NewActionsService(m)

		m.EXPECT().Signal(mock.Anything, testActionID, value, "").Return(errors.New("k8s down"))

		_, err := svc.Signal(context.Background(), connect.NewRequest(&actions.SignalRequest{
			ActionId: testActionID,
			Value:    value,
		}))

		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	})
}

// A retried parent opens a fresh watch, and replays its traces only if the snapshot has them.
func TestWatchForUpdates_SnapshotIncludesTraces(t *testing.T) {
	m := mocks.NewActionsClientInterface(t)
	traceID := &common.ActionIdentifier{Run: testActionID.GetRun(), Name: "trace1"}
	m.EXPECT().ListChildTraces(mock.Anything, mock.Anything).Return([]*workflow.ChildTrace{{
		ActionId:  traceID,
		Phase:     common.ActionPhase_ACTION_PHASE_SUCCEEDED,
		OutputUri: "s3://bucket/run/trace1/outputs.pb",
	}}, nil)

	snapshot := watchSnapshot(t, m)

	require.Len(t, snapshot, 1)
	assert.True(t, proto.Equal(traceID, snapshot[0].GetActionId()))
	assert.Equal(t, common.ActionPhase_ACTION_PHASE_SUCCEEDED, snapshot[0].GetPhase())
	assert.Equal(t, "s3://bucket/run/trace1/outputs.pb", snapshot[0].GetOutputUri())
}

// A run service from before ListChildTraces must not fail the watch.
func TestWatchForUpdates_RunServiceWithoutListChildTraces(t *testing.T) {
	m := mocks.NewActionsClientInterface(t)
	m.EXPECT().ListChildTraces(mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodeUnimplemented, errors.New("404 Not Found")))

	assert.Empty(t, watchSnapshot(t, m))
}

// watchSnapshot watches testActionID and returns the updates sent before the sentinel.
func watchSnapshot(t *testing.T, m *mocks.ActionsClientInterface) []*workflow.ActionUpdate {
	updates := make(chan *k8s.ActionUpdate)
	m.EXPECT().Subscribe(mock.Anything, testActionID.GetName()).Return(updates)
	m.EXPECT().Unsubscribe(mock.Anything, testActionID.GetName(), updates).Return()
	m.EXPECT().ListChildActions(mock.Anything, mock.Anything).Return(nil, nil)

	path, handler := actionsconnect.NewActionsServiceHandler(NewActionsService(m))
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := actionsconnect.NewActionsServiceClient(http.DefaultClient, server.URL).
		WatchForUpdates(ctx, connect.NewRequest(&actions.WatchForUpdatesRequest{
			Filter: &actions.WatchForUpdatesRequest_ParentActionId{ParentActionId: testActionID},
		}))
	require.NoError(t, err)

	var snapshot []*workflow.ActionUpdate
	for stream.Receive() && !stream.Msg().GetControlMessage().GetSentinel() {
		snapshot = append(snapshot, stream.Msg().GetActionUpdate())
	}
	require.NoError(t, stream.Err())
	return snapshot
}

func TestErrorStateToExecutionError(t *testing.T) {
	t.Run("USER kind", func(t *testing.T) {
		got := errorStateToExecutionError(&executorv1.ErrorState{
			Code: "OOMKilled", Kind: "USER", Message: "pod oom",
		})
		assert.Equal(t, "OOMKilled", got.Code)
		assert.Equal(t, core.ExecutionError_USER, got.Kind)
		assert.Equal(t, "pod oom", got.Message)
	})

	t.Run("SYSTEM kind", func(t *testing.T) {
		got := errorStateToExecutionError(&executorv1.ErrorState{
			Code: "NodeLost", Kind: "SYSTEM", Message: "node lost",
		})
		assert.Equal(t, core.ExecutionError_SYSTEM, got.Kind)
	})

	t.Run("unknown kind defaults to UNKNOWN", func(t *testing.T) {
		got := errorStateToExecutionError(&executorv1.ErrorState{Code: "X", Kind: ""})
		assert.Equal(t, core.ExecutionError_UNKNOWN, got.Kind)
	})
}

func TestTaskActionToUpdate_PopulatesErrorOnFailure(t *testing.T) {
	ta := &executorv1.TaskAction{
		Spec: executorv1.TaskActionSpec{
			Project: "flytesnacks", Domain: "development", RunName: "r1", ActionName: "a0",
			RunOutputBase: "s3://bucket/run",
		},
		Status: executorv1.TaskActionStatus{
			Conditions: []metav1.Condition{
				{Type: string(executorv1.ConditionTypeFailed), Status: metav1.ConditionTrue},
			},
			ErrorState: &executorv1.ErrorState{
				Code: "OOMKilled", Kind: "USER", Message: "container oom",
			},
		},
	}

	upd := taskActionToUpdate(context.Background(), ta)

	assert.Equal(t, common.ActionPhase_ACTION_PHASE_FAILED, upd.Phase)
	if assert.NotNil(t, upd.Error, "ActionUpdate.Error must be populated for failed actions with ErrorState") {
		assert.Equal(t, "OOMKilled", upd.Error.Code)
		assert.Equal(t, core.ExecutionError_USER, upd.Error.Kind)
		assert.Equal(t, "container oom", upd.Error.Message)
	}
}

func TestTaskActionToUpdate_PopulatesErrorOnTimeout(t *testing.T) {
	ta := &executorv1.TaskAction{
		Spec: executorv1.TaskActionSpec{
			Project: "flytesnacks", Domain: "development", RunName: "r1", ActionName: "a0",
			RunOutputBase: "s3://bucket/run",
		},
		Status: executorv1.TaskActionStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(executorv1.ConditionTypeFailed),
					Status: metav1.ConditionTrue,
					Reason: string(executorv1.ConditionReasonTimedOut),
				},
			},
			ErrorState: &executorv1.ErrorState{
				Code: "TaskExecutionTimedOut", Kind: "USER", Message: "max runtime exceeded",
			},
		},
	}

	upd := taskActionToUpdate(context.Background(), ta)

	assert.Equal(t, common.ActionPhase_ACTION_PHASE_TIMED_OUT, upd.Phase)
	if assert.NotNil(t, upd.Error) {
		assert.Equal(t, "TaskExecutionTimedOut", upd.Error.Code)
		assert.Equal(t, core.ExecutionError_USER, upd.Error.Kind)
		assert.Equal(t, "max runtime exceeded", upd.Error.Message)
	}
}

func TestTaskActionToUpdate_NoErrorWhenNotFailed(t *testing.T) {
	ta := &executorv1.TaskAction{
		Spec: executorv1.TaskActionSpec{
			Project: "p", Domain: "d", RunName: "r", ActionName: "a",
		},
		Status: executorv1.TaskActionStatus{
			Conditions: []metav1.Condition{
				{Type: string(executorv1.ConditionTypeSucceeded), Status: metav1.ConditionTrue},
			},
			// ErrorState left from a prior retry should be ignored on success.
			ErrorState: &executorv1.ErrorState{Code: "OOMKilled", Kind: "USER"},
		},
	}

	upd := taskActionToUpdate(context.Background(), ta)

	assert.Equal(t, common.ActionPhase_ACTION_PHASE_SUCCEEDED, upd.Phase)
	assert.Nil(t, upd.Error)
}

func TestTaskActionToUpdate_FailedWithoutErrorState(t *testing.T) {
	ta := &executorv1.TaskAction{
		Spec: executorv1.TaskActionSpec{
			Project: "p", Domain: "d", RunName: "r", ActionName: "a",
		},
		Status: executorv1.TaskActionStatus{
			Conditions: []metav1.Condition{
				{Type: string(executorv1.ConditionTypeFailed), Status: metav1.ConditionTrue},
			},
		},
	}

	upd := taskActionToUpdate(context.Background(), ta)

	assert.Equal(t, common.ActionPhase_ACTION_PHASE_FAILED, upd.Phase)
	assert.Nil(t, upd.Error, "no ErrorState on CR should leave ActionUpdate.Error nil")
}

// The initial watch snapshot carries a running task's address, and drops it
// once the task is terminal or has moved to another attempt.
func TestTaskActionToUpdate_Address(t *testing.T) {
	ta := &executorv1.TaskAction{
		Spec: executorv1.TaskActionSpec{
			Project: "p", Domain: "d", RunName: "r", ActionName: "session",
		},
		Status: executorv1.TaskActionStatus{
			Attempts: 1,
			Conditions: []metav1.Condition{{
				Type: string(executorv1.ConditionTypeProgressing), Status: metav1.ConditionTrue,
				Reason: string(executorv1.ConditionReasonExecuting),
			}},
			Address: &executorv1.ActionAddress{
				Pod:     &executorv1.PodAddress{Namespace: "ns", Name: "agent-0", IP: "10.0.0.7", Port: 8080},
				Path:    "/s/session",
				Attempt: 1,
			},
		},
	}

	upd := taskActionToUpdate(context.Background(), ta)
	assert.Equal(t, "/s/session", upd.GetAddress().GetPath(), "running: delivered")
	assert.Equal(t, "10.0.0.7", upd.GetAddress().GetPod().GetIp())

	ta.Status.Attempts = 2
	assert.Nil(t, taskActionToUpdate(context.Background(), ta).GetAddress(), "a newer attempt: dropped")

	ta.Status.Attempts = 1
	ta.Status.Conditions = []metav1.Condition{{Type: string(executorv1.ConditionTypeSucceeded), Status: metav1.ConditionTrue}}
	assert.Nil(t, taskActionToUpdate(context.Background(), ta).GetAddress(), "terminal: dropped")
}
