package service

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func traceModel(t *testing.T, name string) *models.Action {
	info, err := proto.Marshal(&workflow.RunInfo{OutputsUri: "s3://bucket/r1/" + name + "/outputs.pb"})
	require.NoError(t, err)
	return &models.Action{
		Name:         name,
		Phase:        int32(common.ActionPhase_ACTION_PHASE_SUCCEEDED),
		ActionType:   int32(workflow.ActionType_ACTION_TYPE_TRACE),
		DetailedInfo: info,
	}
}

func TestListChildTraces_PagesAndReadsOutputURIs(t *testing.T) {
	actionRepo, svc := newRecoveryTestService(t)
	parentID := lookupActionID("r1", "a0")

	const pageSize = 1000
	firstPage := make([]*models.Action, 0, pageSize+1)
	for i := 0; i <= pageSize; i++ {
		firstPage = append(firstPage, traceModel(t, fmt.Sprintf("t%04d", i)))
	}
	actionRepo.On("ListActions", mock.Anything, mock.MatchedBy(func(input interfaces.ListResourceInput) bool {
		return input.KeysetAfterCreatedAt == nil
	})).Return(firstPage, nil).Once()
	actionRepo.On("ListActions", mock.Anything, mock.MatchedBy(func(input interfaces.ListResourceInput) bool {
		return input.KeysetAfterName == "t0999"
	})).Return([]*models.Action{firstPage[pageSize]}, nil).Once()

	resp, err := svc.ListChildTraces(context.Background(),
		connect.NewRequest(&workflow.ListChildTracesRequest{ParentActionId: parentID}))
	require.NoError(t, err)

	traces := resp.Msg.GetTraces()
	require.Len(t, traces, pageSize+1)
	last := traces[pageSize]
	assert.True(t, proto.Equal(&common.ActionIdentifier{Run: parentID.GetRun(), Name: "t1000"}, last.GetActionId()))
	assert.Equal(t, common.ActionPhase_ACTION_PHASE_SUCCEEDED, last.GetPhase())
	assert.Equal(t, "s3://bucket/r1/t1000/outputs.pb", last.GetOutputUri())
}

func TestListChildTraces_RepositoryFailureIsAnError(t *testing.T) {
	actionRepo, svc := newRecoveryTestService(t)

	actionRepo.On("ListActions", mock.Anything, mock.Anything).
		Return(nil, fmt.Errorf("connection refused")).Once()

	_, err := svc.ListChildTraces(context.Background(),
		connect.NewRequest(&workflow.ListChildTracesRequest{ParentActionId: lookupActionID("r1", "a0")}))
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}
