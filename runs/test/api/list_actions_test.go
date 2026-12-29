package api

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
)

func TestListActions_ParentName(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })
	client := newClient()
	runs := workflowconnect.NewRunServiceClient(client, endpoint)
	internal := workflowconnect.NewInternalRunServiceClient(client, endpoint)
	runID := &common.RunIdentifier{Org: testOrg, Project: testProject, Domain: testDomain, Name: "r" + uniqueString()}

	for _, node := range []struct{ name, parent string }{
		{"a0", ""},
		{"a1", "a0"},
		{"a2", "a0"},
		{"a3", "a1"},
	} {
		resp, err := internal.RecordAction(t.Context(), connect.NewRequest(&workflow.RecordActionRequest{
			ActionId: &common.ActionIdentifier{Run: runID, Name: node.name},
			Parent:   node.parent,
			Spec: &workflow.RecordActionRequest_Task{Task: &workflow.TaskAction{
				Id: &task.TaskIdentifier{Name: "task-" + node.name},
			}},
		}))
		require.NoError(t, err)
		require.Zero(t, resp.Msg.GetStatus().GetCode(), resp.Msg.GetStatus().GetMessage())
	}

	resp, err := runs.ListActions(t.Context(), connect.NewRequest(&workflow.ListActionsRequest{
		ScopeBy: &workflow.ListActionsRequest_RunId{RunId: runID},
		Request: &common.ListRequest{
			Filters:      []*common.Filter{{Field: "parent_name", Function: common.Filter_VALUE_IN, Values: []string{"a0", "a1"}}},
			SortByFields: []*common.Sort{{Key: "parent_name", Direction: common.Sort_DESCENDING}},
		},
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Actions, 3)
	require.Equal(t, "a3", resp.Msg.Actions[0].GetId().GetName())

	for _, tc := range []struct {
		parent   string
		taskName string
		children []string
	}{
		{"a0", "", []string{"a1", "a2"}},
		{"a1", "", []string{"a3"}},
		{"a2", "", nil},
		{"a0", "task-a2", []string{"a2"}},
	} {
		filters := []*common.Filter{{Field: "parent_name", Function: common.Filter_EQUAL, Values: []string{tc.parent}}}
		if tc.taskName != "" {
			filters = append(filters, &common.Filter{Field: "task_name", Function: common.Filter_EQUAL, Values: []string{tc.taskName}})
		}
		resp, err := runs.ListActions(t.Context(), connect.NewRequest(&workflow.ListActionsRequest{
			ScopeBy: &workflow.ListActionsRequest_RunId{RunId: runID},
			Request: &common.ListRequest{Filters: filters},
		}))
		require.NoError(t, err)
		var names []string
		for _, action := range resp.Msg.Actions {
			names = append(names, action.GetId().GetName())
		}
		require.ElementsMatch(t, tc.children, names, "parent=%s task=%s", tc.parent, tc.taskName)
	}
}

func TestListActions_InvalidFilter(t *testing.T) {
	client := workflowconnect.NewRunServiceClient(newClient(), endpoint)
	runID := &common.RunIdentifier{Org: testOrg, Project: testProject, Domain: testDomain, Name: "r" + uniqueString()}
	for _, filter := range []*common.Filter{
		{Field: "parent_name", Function: common.Filter_EQUAL},
		{Field: "parent_action_name", Function: common.Filter_EQUAL, Values: []string{"a0"}},
		{Field: "unknown_field", Function: common.Filter_EQUAL, Values: []string{"a0"}},
	} {
		_, err := client.ListActions(t.Context(), connect.NewRequest(&workflow.ListActionsRequest{
			ScopeBy: &workflow.ListActionsRequest_RunId{RunId: runID},
			Request: &common.ListRequest{Filters: []*common.Filter{filter}},
		}))
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
}
