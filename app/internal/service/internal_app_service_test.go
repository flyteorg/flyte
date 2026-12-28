package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	appk8s "github.com/flyteorg/flyte/v2/app/internal/k8s"
	flyteapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app/appconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	flytecoreapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

// mockAppK8sClient is a testify mock for AppK8sClientInterface.
type mockAppK8sClient struct {
	mock.Mock
}

func (m *mockAppK8sClient) Deploy(ctx context.Context, app *flyteapp.App) error {
	return m.Called(ctx, app).Error(0)
}

func (m *mockAppK8sClient) Stop(ctx context.Context, appID *flyteapp.Identifier) error {
	return m.Called(ctx, appID).Error(0)
}

func (m *mockAppK8sClient) Delete(ctx context.Context, appID *flyteapp.Identifier) error {
	return m.Called(ctx, appID).Error(0)
}

func (m *mockAppK8sClient) GetApp(ctx context.Context, appID *flyteapp.Identifier) (*flyteapp.App, error) {
	args := m.Called(ctx, appID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*flyteapp.App), args.Error(1)
}

func (m *mockAppK8sClient) List(ctx context.Context, project, domain string, limit uint32, token string) ([]*flyteapp.App, string, error) {
	args := m.Called(ctx, project, domain, limit, token)
	if args.Get(0) == nil {
		return nil, "", args.Error(2)
	}
	return args.Get(0).([]*flyteapp.App), args.String(1), args.Error(2)
}

func (m *mockAppK8sClient) GetReplicas(ctx context.Context, appID *flyteapp.Identifier) ([]*flyteapp.Replica, error) {
	args := m.Called(ctx, appID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]*flyteapp.Replica), args.Error(1)
}

func (m *mockAppK8sClient) DeleteReplica(ctx context.Context, replicaID *flyteapp.ReplicaIdentifier) error {
	return m.Called(ctx, replicaID).Error(0)
}

func (m *mockAppK8sClient) StartWatching(ctx context.Context) error {
	return m.Called(ctx).Error(0)
}

func (m *mockAppK8sClient) StopWatching() {
	m.Called()
}

func (m *mockAppK8sClient) Subscribe(appID *flyteapp.Identifier) chan *flyteapp.WatchResponse {
	args := m.Called(appID)
	return args.Get(0).(chan *flyteapp.WatchResponse)
}

func (m *mockAppK8sClient) Unsubscribe(appID *flyteapp.Identifier, ch chan *flyteapp.WatchResponse) {
	m.Called(appID, ch)
}

func (m *mockAppK8sClient) PublicIngress(id *flyteapp.Identifier) *flyteapp.Ingress {
	args := m.Called(id)
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).(*flyteapp.Ingress)
}

// --- helpers ---

func testAppID() *flyteapp.Identifier {
	return &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
}

func testApp() *flyteapp.App {
	return &flyteapp.App{
		Metadata: &flyteapp.Meta{Id: testAppID()},
		Spec: &flyteapp.Spec{
			AppPayload: &flyteapp.Spec_Container{
				Container: &flytecoreapp.Container{Image: "nginx:latest"},
			},
		},
	}
}

func testAppWithStatus(phase flyteapp.Status_DeploymentStatus) *flyteapp.App {
	return &flyteapp.App{
		Metadata: &flyteapp.Meta{Id: testAppID()},
		Status: &flyteapp.Status{
			Conditions: []*flyteapp.Condition{
				{DeploymentStatus: phase},
			},
		},
	}
}

func newTestClient(t *testing.T, k8s *mockAppK8sClient) appconnect.AppServiceClient {
	svc := NewInternalAppService(k8s)
	path, handler := appconnect.NewAppServiceHandler(svc)
	mux := http.NewServeMux()
	mux.Handle("/internal"+path, http.StripPrefix("/internal", handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return appconnect.NewAppServiceClient(http.DefaultClient, server.URL+"/internal")
}

// --- Create ---

func TestCreate_Success(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	app := testApp()
	ingress := &flyteapp.Ingress{PublicUrl: "https://myapp-3dcbfc92-flyte.example.com"}
	k8s.On("Deploy", mock.Anything, app).Return(nil)
	k8s.On("PublicIngress", app.Metadata.Id).Return(ingress)

	resp, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{App: app}))
	require.NoError(t, err)
	// Conditions are written by handleKServiceEvent, not by Create directly.
	assert.Empty(t, resp.Msg.App.Status.Conditions)
	assert.Equal(t, ingress.PublicUrl, resp.Msg.App.Status.Ingress.PublicUrl)
	k8s.AssertExpectations(t)
}

func TestCreate_MissingID(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{
		App: &flyteapp.App{Spec: testApp().Spec},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreate_MissingSpec(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{
		App: &flyteapp.App{Metadata: &flyteapp.Meta{Id: testAppID()}},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreate_MissingPayload(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{
		App: &flyteapp.App{
			Metadata: &flyteapp.Meta{Id: testAppID()},
			Spec:     &flyteapp.Spec{},
		},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestCreate_IngressWithPort(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	app := testApp()
	ingress := &flyteapp.Ingress{PublicUrl: "https://myapp-3dcbfc92-flyte.example.com:30081"}
	k8s.On("Deploy", mock.Anything, app).Return(nil)
	k8s.On("PublicIngress", app.Metadata.Id).Return(ingress)

	resp, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{App: app}))
	require.NoError(t, err)
	assert.Equal(t, ingress.PublicUrl, resp.Msg.App.Status.Ingress.PublicUrl)
	k8s.AssertExpectations(t)
}

func TestCreate_NoBaseDomain_NoIngress(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	app := testApp()
	k8s.On("Deploy", mock.Anything, app).Return(nil)
	k8s.On("PublicIngress", app.Metadata.Id).Return((*flyteapp.Ingress)(nil))

	resp, err := svc.Create(context.Background(), connect.NewRequest(&flyteapp.CreateRequest{App: app}))
	require.NoError(t, err)
	assert.Nil(t, resp.Msg.App.Status.Ingress)
	k8s.AssertExpectations(t)
}

// --- Get ---

func TestGet_Success(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	appID := testAppID()
	k8s.On("GetApp", mock.Anything, appID).Return(testAppWithStatus(flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE), nil)

	resp, err := svc.Get(context.Background(), connect.NewRequest(&flyteapp.GetRequest{
		Identifier: &flyteapp.GetRequest_AppId{AppId: appID},
	}))
	require.NoError(t, err)
	assert.Equal(t, flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE, resp.Msg.App.Status.Conditions[0].DeploymentStatus)
	k8s.AssertExpectations(t)
}

func TestGet_MissingAppID(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Get(context.Background(), connect.NewRequest(&flyteapp.GetRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// --- Update ---

func TestUpdate_Deploy(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	app := testApp()
	k8s.On("Deploy", mock.Anything, app).Return(nil)
	k8s.On("GetApp", mock.Anything, app.Metadata.Id).Return(testAppWithStatus(flyteapp.Status_DEPLOYMENT_STATUS_DEPLOYING), nil)

	resp, err := svc.Update(context.Background(), connect.NewRequest(&flyteapp.UpdateRequest{App: app}))
	require.NoError(t, err)
	assert.Equal(t, flyteapp.Status_DEPLOYMENT_STATUS_DEPLOYING, resp.Msg.App.Status.Conditions[0].DeploymentStatus)
	k8s.AssertExpectations(t)
}

func TestUpdate_Stop(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	app := testApp()
	app.Spec.DesiredState = flyteapp.Spec_DESIRED_STATE_STOPPED
	k8s.On("Stop", mock.Anything, app.Metadata.Id).Return(nil)
	k8s.On("GetApp", mock.Anything, app.Metadata.Id).Return(testAppWithStatus(flyteapp.Status_DEPLOYMENT_STATUS_STOPPED), nil)

	resp, err := svc.Update(context.Background(), connect.NewRequest(&flyteapp.UpdateRequest{App: app}))
	require.NoError(t, err)
	assert.Equal(t, flyteapp.Status_DEPLOYMENT_STATUS_STOPPED, resp.Msg.App.Status.Conditions[0].DeploymentStatus)
	k8s.AssertExpectations(t)
}

func TestUpdate_MissingID(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Update(context.Background(), connect.NewRequest(&flyteapp.UpdateRequest{
		App: &flyteapp.App{},
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// --- Delete ---

func TestDelete_Success(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	appID := testAppID()
	k8s.On("Delete", mock.Anything, appID).Return(nil)

	_, err := svc.Delete(context.Background(), connect.NewRequest(&flyteapp.DeleteRequest{AppId: appID}))
	require.NoError(t, err)
	k8s.AssertExpectations(t)
}

func TestDelete_MissingID(t *testing.T) {
	svc := NewInternalAppService(&mockAppK8sClient{})

	_, err := svc.Delete(context.Background(), connect.NewRequest(&flyteapp.DeleteRequest{}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// --- List ---

func TestList_ByProject(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	apps := []*flyteapp.App{testApp()}
	k8s.On("List", mock.Anything, "proj", "dev", uint32(10), "tok").Return(apps, "nexttok", nil)

	resp, err := svc.List(context.Background(), connect.NewRequest(&flyteapp.ListRequest{
		FilterBy: &flyteapp.ListRequest_Project{
			Project: &common.ProjectIdentifier{Name: "proj", Domain: "dev"},
		},
		Request: &common.ListRequest{Limit: 10, Token: "tok"},
	}))
	require.NoError(t, err)
	assert.Len(t, resp.Msg.Apps, 1)
	assert.Equal(t, "nexttok", resp.Msg.Token)
	k8s.AssertExpectations(t)
}

func TestList_NoFilter(t *testing.T) {
	k8s := &mockAppK8sClient{}
	svc := NewInternalAppService(k8s)

	k8s.On("List", mock.Anything, "", "", uint32(0), "").Return([]*flyteapp.App{}, "", nil)

	resp, err := svc.List(context.Background(), connect.NewRequest(&flyteapp.ListRequest{}))
	require.NoError(t, err)
	assert.Empty(t, resp.Msg.Apps)
	k8s.AssertExpectations(t)
}

// --- Watch ---

func TestWatch_AppIDTarget(t *testing.T) {
	k8s := &mockAppK8sClient{}

	ch := make(chan *flyteapp.WatchResponse)
	close(ch)

	k8s.On("List", mock.Anything, "proj", "dev", uint32(0), "").Return([]*flyteapp.App{}, "", nil)
	k8s.On("Subscribe", mock.MatchedBy(func(id *flyteapp.Identifier) bool { return proto.Equal(id, testAppID()) })).Return(ch)
	k8s.On("Unsubscribe", mock.MatchedBy(func(id *flyteapp.Identifier) bool { return proto.Equal(id, testAppID()) }), ch).Return()

	client := newTestClient(t, k8s)
	stream, err := client.Watch(context.Background(), connect.NewRequest(&flyteapp.WatchRequest{
		Target: &flyteapp.WatchRequest_AppId{AppId: testAppID()},
	}))
	require.NoError(t, err)

	// No snapshot apps, channel closed — stream ends immediately.
	assert.False(t, stream.Receive())
	k8s.AssertExpectations(t)
}

func TestDeployErrorCode_K8sRejections(t *testing.T) {
	gk := schema.GroupKind{Group: "serving.knative.dev", Kind: "Service"}
	for name, tc := range map[string]struct {
		err  error
		want connect.Code
	}{
		"invalid object":           {k8serrors.NewInvalid(gk, "a_b", field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), "a_b", "bad")}), connect.CodeInvalidArgument},
		"webhook denial":           {k8serrors.NewBadRequest(`admission webhook "x" denied the request`), connect.CodeInvalidArgument},
		"webhook down":             {k8serrors.NewInternalError(fmt.Errorf("failed calling webhook")), connect.CodeInternal},
		"invalid spec":             {fmt.Errorf("%w: bad memory quantity", appk8s.ErrInvalidAppSpec), connect.CodeInvalidArgument},
		"missing mapped namespace": {connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(`namespace "proj-dev" does not exist`)), connect.CodeFailedPrecondition},
		"invalid mapped namespace": {connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(`namespace "Proj_dev" is not a valid Kubernetes namespace name`)), connect.CodeInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, deployErrorCode(fmt.Errorf("failed to create KService: %w", tc.err)))
		})
	}
}
