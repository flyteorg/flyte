package service

import (
	"context"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/flytestdlib/app"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cluster"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cluster/clusterconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
)

func TestSelectCluster_ReturnsSchemeQualifiedEndpoint(t *testing.T) {
	svc := NewClusterService()

	tests := []struct {
		name     string
		host     string
		fwdProto string
		want     string
	}{
		{name: "ALB sets X-Forwarded-Proto https", host: "development.uniondemo.run", fwdProto: "https", want: "https://development.uniondemo.run"},
		{name: "devbox direct http (no forwarded proto)", host: "localhost:8090", want: "http://localhost:8090"},
		{name: "explicit http forwarded proto", host: "localhost:8090", fwdProto: "http", want: "http://localhost:8090"},
		{name: "takes first of proxy-chain list", host: "development.uniondemo.run", fwdProto: "https, http", want: "https://development.uniondemo.run"},
		{name: "normalizes uppercase forwarded proto", host: "development.uniondemo.run", fwdProto: "HTTPS", want: "https://development.uniondemo.run"},
		{name: "blank forwarded proto defaults to http", host: "localhost:8090", fwdProto: "  ", want: "http://localhost:8090"},
		{name: "empty host yields empty endpoint", host: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := connect.NewRequest(&cluster.SelectClusterRequest{})
			if tt.host != "" {
				req.Header().Set("Host", tt.host)
			}
			if tt.fwdProto != "" {
				req.Header().Set("X-Forwarded-Proto", tt.fwdProto)
			}
			resp, err := svc.SelectCluster(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.Msg.GetClusterEndpoint())
		})
	}
}

func TestSelectClusterUploadWithoutOrganization(t *testing.T) {
	_, handler := clusterconnect.NewClusterServiceHandler(NewClusterService(), app.ConnectHandlerOptions())
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := clusterconnect.NewClusterServiceClient(server.Client(), server.URL)

	project := &common.ProjectIdentifier{Name: "flytesnacks", Domain: "development"}
	req := &cluster.SelectClusterRequest{
		Resource:  &cluster.SelectClusterRequest_ProjectId{ProjectId: project},
		Operation: cluster.SelectClusterRequest_OPERATION_CREATE_UPLOAD_LOCATION,
	}
	_, err := client.SelectCluster(t.Context(), connect.NewRequest(req))
	require.NoError(t, err)

	project.Domain = ""
	_, err = client.SelectCluster(t.Context(), connect.NewRequest(req))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.ErrorContains(t, err, "project_id.domain")
}
