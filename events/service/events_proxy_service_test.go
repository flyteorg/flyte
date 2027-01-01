package service

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	grpcstatus "google.golang.org/genproto/googleapis/rpc/status"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
)

type fakeRunClient struct {
	workflowconnect.InternalRunServiceClient
	resp *workflow.RecordActionEventsResponse
	err  error
}

func (f *fakeRunClient) RecordActionEvents(context.Context, *connect.Request[workflow.RecordActionEventsRequest]) (*connect.Response[workflow.RecordActionEventsResponse], error) {
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.resp), nil
}

func recordRequest() *connect.Request[workflow.RecordRequest] {
	return connect.NewRequest(&workflow.RecordRequest{Events: []*workflow.ActionEvent{{
		Id: &common.ActionIdentifier{
			Run:  &common.RunIdentifier{Org: "org", Project: "project", Domain: "domain", Name: "run"},
			Name: "action",
		},
		Attempt: 1,
		Phase:   common.ActionPhase_ACTION_PHASE_RUNNING,
	}}})
}

func TestRecord_PreservesUpstreamErrorCode(t *testing.T) {
	tests := []struct {
		name     string
		client   *fakeRunClient
		wantCode connect.Code
	}{
		{
			name: "non-ok status in response",
			client: &fakeRunClient{resp: &workflow.RecordActionEventsResponse{
				Status: &grpcstatus.Status{Code: int32(connect.CodeNotFound), Message: "action not found"},
			}},
			wantCode: connect.CodeNotFound,
		},
		{
			name:     "connect error from run service",
			client:   &fakeRunClient{err: connect.NewError(connect.CodeInvalidArgument, errors.New("bad event"))},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:     "plain error falls back to internal",
			client:   &fakeRunClient{err: errors.New("boom")},
			wantCode: connect.CodeInternal,
		},
		{
			name: "out-of-range status code falls back to internal",
			client: &fakeRunClient{resp: &workflow.RecordActionEventsResponse{
				Status: &grpcstatus.Status{Code: 999, Message: "weird"},
			}},
			wantCode: connect.CodeInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewEventsProxyService(tt.client)
			_, err := svc.Record(context.Background(), recordRequest())
			require.Error(t, err)
			assert.Equal(t, tt.wantCode, connect.CodeOf(err))
		})
	}
}

func TestRecord_OKStatus(t *testing.T) {
	svc := NewEventsProxyService(&fakeRunClient{resp: &workflow.RecordActionEventsResponse{Status: &grpcstatus.Status{}}})
	_, err := svc.Record(context.Background(), recordRequest())
	assert.NoError(t, err)
}
