package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8swatch "k8s.io/apimachinery/pkg/watch"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	appconfig "github.com/flyteorg/flyte/v2/app/config"
	"github.com/flyteorg/flyte/v2/app/internal/config"
	pluginserrors "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	k8sconfig "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	stdErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	flyteapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
	flytecoreapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

// testScheme builds a runtime.Scheme with Knative and core types registered.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, servingv1.AddToScheme(s))
	return s
}

// AppNamespace is the namespace all test clients are configured with.
const AppNamespace = "flyte"

// testRevision builds a Knative Revision object with a given ActualReplicas count.
func testRevision(name, namespace string, actualReplicas int32) *servingv1.Revision {
	return &servingv1.Revision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: servingv1.RevisionStatus{
			ActualReplicas: &actualReplicas,
		},
	}
}

// testClient builds an AppK8sClient backed by a fake K8s client.
func testClient(t *testing.T, objs ...client.Object) *AppK8sClient {
	t.Helper()
	s := testScheme(t)
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		Build()
	cfg := &config.InternalAppConfig{
		DefaultRequestTimeout: 5 * time.Minute,
		MaxRequestTimeout:     time.Hour,
		WatchBufferSize:       100,
	}
	return NewAppK8sClient(fc, nil, AppNamespace, cfg, "", true)
}

// testApp builds a minimal flyteapp.App for use in tests.
func testApp(project, domain, name, image string) *flyteapp.App {
	return &flyteapp.App{
		Metadata: &flyteapp.Meta{
			Id: &flyteapp.Identifier{
				Project: project,
				Domain:  domain,
				Name:    name,
			},
		},
		Spec: &flyteapp.Spec{
			AppPayload: &flyteapp.Spec_Container{
				Container: &flytecoreapp.Container{
					Image: image,
				},
			},
		},
	}
}

func TestDeploy_DefaultConfigCapsTimeoutAtKnativeDefaultMax(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	c := NewAppK8sClient(fc, nil, AppNamespace, appconfig.GetInternalAppConfig(), "", true)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.Timeouts = &flyteapp.TimeoutConfig{RequestTimeout: durationpb.New(20 * time.Minute)}

	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, int64(600), *ksvc.Spec.Template.Spec.TimeoutSeconds)
}

func TestDeploy_Create(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	err := c.Deploy(context.Background(), app)
	require.NoError(t, err)

	ksvc := &servingv1.Service{}
	err = c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc)
	require.NoError(t, err)
	assert.Equal(t, "proj", ksvc.Labels[labelProject])
	assert.Equal(t, "dev", ksvc.Labels[labelDomain])
	assert.Equal(t, "myapp", ksvc.Labels[labelAppName])
	assert.NotEmpty(t, ksvc.Annotations[annotationSpecSHA])
	assert.Equal(t, "proj/dev/myapp", ksvc.Annotations[annotationAppID])
}

func TestDeploy_InvalidResourceQuantityReturnsError(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.GetContainer().Resources = &flytecoreapp.Resources{
		Requests: []*flytecoreapp.Resources_ResourceEntry{
			{Name: flytecoreapp.Resources_MEMORY, Value: "1GB"},
		},
	}

	var err error
	require.NotPanics(t, func() { err = c.Deploy(context.Background(), app) })
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidAppSpec)
	assert.Contains(t, err.Error(), "1GB")

	ksvc := &servingv1.Service{}
	err = c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc)
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestDeploy_InjectsInternalAppEndpointPattern(t *testing.T) {
	c := testClient(t)
	c.cfg.NamespacedNameSuffixTemplate = "{{ project }}-{{ domain }}"
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

	envVars := ksvc.Spec.Template.Spec.Containers[0].Env
	var pattern string
	for _, e := range envVars {
		if e.Name == "INTERNAL_APP_ENDPOINT_PATTERN" {
			pattern = e.Value
			break
		}
	}
	assert.Equal(t, "http://{app_fqdn}-proj-dev.flyte.svc.cluster.local", pattern)
}

func TestDeploy_AppEnvOverridesDefaultEnvVars(t *testing.T) {
	c := testClient(t)
	c.cfg.DefaultEnvVars = map[string]string{"_U_EP_OVERRIDE": "cluster", "OTHER": "default"}
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.GetContainer().Env = []*flytecoreapp.KeyValuePair{{Key: "_U_EP_OVERRIDE", Value: "app"}}
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

	got := map[string][]string{}
	for _, e := range ksvc.Spec.Template.Spec.Containers[0].Env {
		got[e.Name] = append(got[e.Name], e.Value)
	}
	assert.Equal(t, []string{"app"}, got["_U_EP_OVERRIDE"])
	assert.Equal(t, []string{"default"}, got["OTHER"])
}

func TestDeploy_InjectsExecutionEnvVars(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

	envVars := ksvc.Spec.Template.Spec.Containers[0].Env
	var gotProject, gotDomain string
	for _, e := range envVars {
		if e.Name == "FLYTE_INTERNAL_EXECUTION_PROJECT" {
			gotProject = e.Value
		}
		if e.Name == "FLYTE_INTERNAL_EXECUTION_DOMAIN" {
			gotDomain = e.Value
		}
	}
	assert.Equal(t, "proj", gotProject)
	assert.Equal(t, "dev", gotDomain)
}

func TestDeploy_InjectsSecretLabelsAndAnnotations(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.SecurityContext = &flyteapp.SecurityContext{
		Secrets: []*flytecoreapp.Secret{
			{Group: "my_group", Key: "my_key", MountRequirement: flytecoreapp.Secret_ENV_VAR},
		},
	}
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

	tpl := ksvc.Spec.Template
	assert.Equal(t, "flyte", tpl.Labels["organization"])
	assert.Equal(t, "proj", tpl.Labels["project"])
	assert.Equal(t, "dev", tpl.Labels["domain"])
	assert.Equal(t, "true", tpl.Labels["inject-flyte-secrets"])
	assert.Contains(t, tpl.Annotations, "flyte.secrets/s0")
}

func TestDeploy_NoSecretLabelsOrAnnotationsWhenNoSecrets(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

	tpl := ksvc.Spec.Template
	_, hasLabel := tpl.Labels["inject-flyte-secrets"]
	assert.False(t, hasLabel, "no inject-flyte-secrets label when no secrets configured")
	_, hasAnnotation := tpl.Annotations["flyte.secrets/s0"]
	assert.False(t, hasAnnotation, "no secret annotations when no secrets configured")
}

func TestDeploy_DefaultServiceAccount(t *testing.T) {
	c := testClient(t)
	c.cfg.DefaultServiceAccount = "flyte2"
	require.NoError(t, c.Deploy(context.Background(), testApp("proj", "dev", "myapp", "nginx:latest")))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "flyte2", ksvc.Spec.Template.Spec.ServiceAccountName)
}

func TestDeploy_AppServiceAccountOverridesDefault(t *testing.T) {
	c := testClient(t)
	c.cfg.DefaultServiceAccount = "flyte2"
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.SecurityContext = &flyteapp.SecurityContext{
		RunAs: &flytecoreapp.Identity{K8SServiceAccount: "app-requested-sa"},
	}
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "app-requested-sa", ksvc.Spec.Template.Spec.ServiceAccountName)
}

func TestDeploy_NoServiceAccountWhenUnset(t *testing.T) {
	c := testClient(t) // cfg.DefaultServiceAccount is empty
	require.NoError(t, c.Deploy(context.Background(), testApp("proj", "dev", "myapp", "nginx:latest")))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Empty(t, ksvc.Spec.Template.Spec.ServiceAccountName)
}

func TestDeploy_UpdateOnSpecChange(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:1.0")
	require.NoError(t, c.Deploy(context.Background(), app))

	// Change image — spec SHA changes → update should happen.
	app.Spec.GetContainer().Image = "nginx:2.0"
	require.NoError(t, c.Deploy(context.Background(), app))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "nginx:2.0", ksvc.Spec.Template.Spec.Containers[0].Image)
}

func TestDeploy_SkipUpdateWhenUnchanged(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	// Get initial resource version.
	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	initialRV := ksvc.ResourceVersion

	// Deploy same spec — should be a no-op.
	require.NoError(t, c.Deploy(context.Background(), app))

	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, initialRV, ksvc.ResourceVersion, "resource version should not change on no-op deploy")
}

func TestDeploy_AfterStop_ClearsStoppedLabels(t *testing.T) {
	// Regression: Deploy() was skipping the update when the spec SHA was unchanged,
	// even if Stop() had marked the KService as stopped. Clicking "Start App" in the UI sends
	// the same spec, so the SHA matched and the app could never restart.
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Stop(context.Background(), id))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "true", ksvc.Labels[labelAppStopped], "app-stopped label should be set after Stop")
	assert.Equal(t, visibilityClusterLocal, ksvc.Labels[labelKnativeVisibility], "service should be cluster-local after Stop")

	// Deploy same spec (as "Start App" would) — must not skip due to SHA match.
	require.NoError(t, c.Deploy(context.Background(), app))

	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	_, stopped := ksvc.Labels[labelAppStopped]
	assert.False(t, stopped, "app-stopped label must be cleared after Deploy following a Stop")
	_, visibility := ksvc.Labels[labelKnativeVisibility]
	assert.False(t, visibility, "visibility label must be cleared after Deploy following a Stop")
}

func TestStop(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Stop(context.Background(), id))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "true", ksvc.Labels[labelAppStopped])
	assert.Equal(t, visibilityClusterLocal, ksvc.Labels[labelKnativeVisibility])
	assert.Equal(t, "0", ksvc.Spec.Template.Annotations["autoscaling.knative.dev/min-scale"])
	assert.Equal(t, "0", ksvc.Spec.Template.Annotations["autoscaling.knative.dev/initial-scale"])
}

func TestStop_NotFound(t *testing.T) {
	c := testClient(t)
	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "missing"}
	// Should succeed silently — already gone.
	require.NoError(t, c.Stop(context.Background(), id))
}

func TestStop_DeletesLatestReadyRevision(t *testing.T) {
	// When a KService has a LatestReadyRevisionName, Stop() must delete that
	// Revision so its Deployment and pods are immediately terminated.
	// Updating the KService template alone is not sufficient — it does not immediately terminate existing pods.
	// for the autoscaler and does not kill running pods; they only scale down after
	// the stable window (~60s) with no traffic.
	s := testScheme(t)
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-proj-dev",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelAppManaged: "true",
				labelProject:    "proj",
				labelDomain:     "dev",
				labelAppName:    "myapp",
			},
			Annotations: map[string]string{
				annotationAppID: "proj/dev/myapp",
			},
		},
	}
	ksvc.Status.LatestReadyRevisionName = "myapp-proj-dev-00001"

	rev := &servingv1.Revision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-proj-dev-00001",
			Namespace: AppNamespace,
		},
	}

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ksvc, rev).
		WithStatusSubresource(ksvc).
		Build()
	c := &AppK8sClient{
		k8sClient: fc,
		namespace: AppNamespace,
		cfg:       &config.InternalAppConfig{},
	}

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Stop(context.Background(), id))

	// KService must be marked stopped so Deploy can reliably clear the stopped state.
	gotKsvc := &servingv1.Service{}
	require.NoError(t, fc.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, gotKsvc))
	assert.Equal(t, "true", gotKsvc.Labels[labelAppStopped],
		"KService must carry the app-stopped label after Stop")
	assert.Equal(t, visibilityClusterLocal, gotKsvc.Labels[labelKnativeVisibility],
		"KService must be cluster-local after Stop")

	// LatestReadyRevision must be deleted so its pods are terminated immediately.
	gotRev := &servingv1.Revision{}
	err := fc.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev-00001", Namespace: AppNamespace}, gotRev)
	assert.True(t, k8serrors.IsNotFound(err), "LatestReadyRevision must be deleted after Stop")
}

func TestDelete(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Delete(context.Background(), id))

	ksvc := &servingv1.Service{}
	err := c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc)
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestDelete_NotFound(t *testing.T) {
	c := testClient(t)
	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "missing"}
	require.NoError(t, c.Delete(context.Background(), id))
}

func TestGetApp_NotFound(t *testing.T) {
	c := testClient(t)
	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "missing"}
	app, err := c.GetApp(context.Background(), id)
	require.Error(t, err)
	assert.True(t, k8serrors.IsNotFound(err))
	assert.Nil(t, app)
}

func TestGetApp_Stopped(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Stop(context.Background(), id))

	result, err := c.GetApp(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, result.Status.Conditions, 1)
	assert.Equal(t, flyteapp.Status_DEPLOYMENT_STATUS_STOPPED, result.Status.Conditions[0].DeploymentStatus)
}

func TestGetApp_CurrentReplicas(t *testing.T) {
	s := testScheme(t)
	// Pre-populate a KService with LatestReadyRevisionName already set in status,
	// and the corresponding Revision with ActualReplicas=4.
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-proj-dev",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelAppManaged: "true",
				labelProject:    "proj",
				labelDomain:     "dev",
				labelAppName:    "myapp",
			},
			Annotations: map[string]string{
				annotationAppID: "proj/dev/myapp",
			},
		},
	}
	ksvc.Status.LatestReadyRevisionName = "myapp-00001"

	rev := testRevision("myapp-00001", AppNamespace, 4)

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ksvc, rev).
		WithStatusSubresource(ksvc).
		Build()
	c := &AppK8sClient{
		k8sClient: fc,
		namespace: AppNamespace,
		cfg:       &config.InternalAppConfig{},
	}

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	result, err := c.GetApp(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, uint32(4), result.Status.CurrentReplicas)
}

func TestGetApp_SpecRoundTrip(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.Profile = &flyteapp.Profile{
		Type:             "FastAPI",
		Name:             "My App",
		ShortDescription: "A test app",
	}
	app.Spec.Autoscaling = &flyteapp.AutoscalingConfig{
		Replicas: &flyteapp.Replicas{Min: 1, Max: 5},
	}
	require.NoError(t, c.Deploy(context.Background(), app))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	result, err := c.GetApp(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, result.Spec)
	assert.Equal(t, "FastAPI", result.Spec.Profile.Type)
	assert.Equal(t, "My App", result.Spec.Profile.Name)
	assert.Equal(t, uint32(1), result.Spec.Autoscaling.Replicas.Min)
	assert.Equal(t, uint32(5), result.Spec.Autoscaling.Replicas.Max)
}

func TestList(t *testing.T) {
	s := testScheme(t)
	// Pre-populate two KServices with different project labels.
	ksvc1 := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app1",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelAppManaged: "true",
				labelProject:    "proj",
				labelDomain:     "dev",
				labelAppName:    "app1",
			},
			Annotations: map[string]string{
				annotationAppID: "proj/dev/app1",
			},
		},
	}
	ksvc2 := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app2",
			Namespace: "other-dev",
			Labels: map[string]string{
				labelAppManaged: "true",
				labelProject:    "other",
				labelDomain:     "dev",
				labelAppName:    "app2",
			},
			Annotations: map[string]string{
				annotationAppID: "other/dev/app2",
			},
		},
	}

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ksvc1, ksvc2).
		Build()
	c := &AppK8sClient{
		k8sClient: fc,
		namespace: AppNamespace,
		cfg: &config.InternalAppConfig{
			DefaultRequestTimeout: 5 * time.Minute,
			MaxRequestTimeout:     time.Hour,
		},
	}

	apps, nextToken, err := c.List(context.Background(), "proj", "dev", 0, "")
	require.NoError(t, err)
	assert.Empty(t, nextToken)
	require.Len(t, apps, 1)
	assert.Equal(t, "proj", apps[0].Metadata.Id.Project)
	assert.Equal(t, "app1", apps[0].Metadata.Id.Name)
}

// listCache is a ctrlcache.Cache whose List reads from a fake client, since
// informertest.FakeInformers.List returns nothing. A non-nil err fails List.
type listCache struct {
	*informertest.FakeInformers
	reader client.Reader
	err    error
}

func (c *listCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.err != nil {
		return c.err
	}
	return c.reader.List(ctx, list, opts...)
}

// testReadyKService builds a managed KService in AppNamespace whose Ready
// condition has the given status. An empty status leaves Ready unset.
func testReadyKService(name string, ready corev1.ConditionStatus) *servingv1.Service {
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: AppNamespace,
			Labels:    map[string]string{labelAppManaged: "true"},
		},
	}
	if ready != "" {
		ksvc.Status.Status = duckv1.Status{
			Conditions: duckv1.Conditions{{Type: servingv1.ServiceConditionReady, Status: ready}},
		}
	}
	return ksvc
}

func TestCountActiveApps(t *testing.T) {
	stopped := func(ksvc *servingv1.Service) *servingv1.Service {
		ksvc.Labels[labelAppStopped] = "true"
		return ksvc
	}
	unmanaged := func(ksvc *servingv1.Service) *servingv1.Service {
		delete(ksvc.Labels, labelAppManaged)
		return ksvc
	}
	inNamespace := func(ns string, ksvc *servingv1.Service) *servingv1.Service {
		ksvc.Namespace = ns
		return ksvc
	}

	for _, tc := range []struct {
		desc  string
		ksvcs []client.Object
		want  int64
	}{
		{
			desc: "counts ready managed apps",
			ksvcs: []client.Object{
				testReadyKService("app1", corev1.ConditionTrue),
				testReadyKService("app2", corev1.ConditionTrue),
			},
			want: 2,
		},
		{
			desc: "counts only the active apps in a mixed set",
			ksvcs: []client.Object{
				testReadyKService("active", corev1.ConditionTrue),
				stopped(testReadyKService("stopped", corev1.ConditionTrue)),
				testReadyKService("failed", corev1.ConditionFalse),
				testReadyKService("deploying", corev1.ConditionUnknown),
				unmanaged(testReadyKService("unmanaged", corev1.ConditionTrue)),
			},
			want: 1,
		},
		{
			desc:  "no apps",
			ksvcs: nil,
			want:  0,
		},
		{
			desc:  "skips a stopped app",
			ksvcs: []client.Object{stopped(testReadyKService("app1", corev1.ConditionTrue))},
			want:  0,
		},
		{
			desc:  "skips an app whose Ready is False",
			ksvcs: []client.Object{testReadyKService("app1", corev1.ConditionFalse)},
			want:  0,
		},
		{
			desc:  "skips an app whose Ready is Unknown",
			ksvcs: []client.Object{testReadyKService("app1", corev1.ConditionUnknown)},
			want:  0,
		},
		{
			desc:  "skips an app with no Ready condition",
			ksvcs: []client.Object{testReadyKService("app1", "")},
			want:  0,
		},
		{
			desc:  "skips a service Flyte doesn't manage",
			ksvcs: []client.Object{unmanaged(testReadyKService("app1", corev1.ConditionTrue))},
			want:  0,
		},
		{
			desc:  "skips an app in another namespace",
			ksvcs: []client.Object{inNamespace("other", testReadyKService("app1", corev1.ConditionTrue))},
			want:  0,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(tc.ksvcs...).Build()
			c := &AppK8sClient{
				cache:     &listCache{FakeInformers: &informertest.FakeInformers{}, reader: fc},
				namespace: AppNamespace,
			}

			n, err := c.CountActiveApps(context.Background())

			require.NoError(t, err)
			assert.Equal(t, tc.want, n)
		})
	}

	t.Run("returns the cache error", func(t *testing.T) {
		cacheErr := errors.New("cache not synced")
		c := &AppK8sClient{
			cache:     &listCache{FakeInformers: &informertest.FakeInformers{}, err: cacheErr},
			namespace: AppNamespace,
		}

		n, err := c.CountActiveApps(context.Background())

		require.ErrorIs(t, err, cacheErr)
		assert.Zero(t, n)
	})
}

func TestGetReplicas(t *testing.T) {
	s := testScheme(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-abc",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelKnativeService: "myapp-proj-dev",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Ready: true},
			},
		},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(pod).Build()
	c := &AppK8sClient{
		k8sClient: fc,
		namespace: AppNamespace,
		cfg:       &config.InternalAppConfig{},
	}

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	replicas, err := c.GetReplicas(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, replicas, 1)
	assert.Equal(t, "myapp-abc", replicas[0].Metadata.Id.Name)
	assert.Equal(t, "ACTIVE", replicas[0].Status.DeploymentStatus)
}

func TestGetReplicas_FiltersToLatestRevision(t *testing.T) {
	s := testScheme(t)
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "myapp-proj-dev", Namespace: AppNamespace},
		Status: servingv1.ServiceStatus{
			ConfigurationStatusFields: servingv1.ConfigurationStatusFields{
				LatestReadyRevisionName: "myapp-00002",
			},
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-new",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelKnativeService:  "myapp-proj-dev",
				labelKnativeRevision: "myapp-00002",
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Ready: true}}},
	}
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-old",
			Namespace: AppNamespace,
			Labels: map[string]string{
				labelKnativeService:  "myapp-proj-dev",
				labelKnativeRevision: "myapp-00001",
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(ksvc, newPod, oldPod).Build()
	c := &AppK8sClient{k8sClient: fc, namespace: AppNamespace, cfg: &config.InternalAppConfig{}}

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	replicas, err := c.GetReplicas(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, replicas, 1)
	assert.Equal(t, "myapp-new", replicas[0].Metadata.Id.Name)
}

func TestDeleteReplica(t *testing.T) {
	s := testScheme(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-abc",
			Namespace: AppNamespace,
		},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(pod).Build()
	c := &AppK8sClient{
		k8sClient: fc,
		namespace: AppNamespace,
		cfg:       &config.InternalAppConfig{},
	}

	replicaID := &flyteapp.ReplicaIdentifier{
		AppId: &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"},
		Name:  "myapp-abc",
	}
	require.NoError(t, c.DeleteReplica(context.Background(), replicaID))

	err := fc.Get(context.Background(),
		client.ObjectKey{Name: "myapp-abc", Namespace: AppNamespace}, &corev1.Pod{})
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestHandleKServiceEvent(t *testing.T) {
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp",
			Namespace: AppNamespace,
			Annotations: map[string]string{
				annotationAppID: "proj/dev/myapp",
			},
			Labels: map[string]string{labelAppManaged: "true"},
		},
	}

	tests := []struct {
		eventType    k8swatch.EventType
		wantEventKey string
	}{
		{k8swatch.Added, "create"},
		{k8swatch.Modified, "update"},
		{k8swatch.Deleted, "delete"},
	}

	for _, tt := range tests {
		t.Run(string(tt.eventType), func(t *testing.T) {
			c := testClient(t)
			ch := c.Subscribe(testAppIDFor("myapp"))
			c.handleKServiceEvent(context.Background(), ksvc, tt.eventType)

			select {
			case resp := <-ch:
				require.NotNil(t, resp)
				switch tt.wantEventKey {
				case "create":
					assert.NotNil(t, resp.GetCreateEvent())
					assert.Equal(t, "proj", resp.GetCreateEvent().App.Metadata.Id.Project)
				case "update":
					assert.NotNil(t, resp.GetUpdateEvent())
					assert.Equal(t, "myapp", resp.GetUpdateEvent().UpdatedApp.Metadata.Id.Name)
				case "delete":
					assert.NotNil(t, resp.GetDeleteEvent())
				}
			case <-time.After(100 * time.Millisecond):
				t.Fatal("expected event not received")
			}
		})
	}
}

func TestKServiceName(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"myapp", "myapp-proj-dev"},
		{"MyApp", "myapp-proj-dev"},
		{"my-long-service-name-v1", "my-long-service-name-v1-proj-dev"},
		{"my-long-service-name-v2", "my-long-service-name-v2-proj-dev"},
		// Names whose {name}-{project}-{domain} exceeds 63 chars get a hash
		// suffix instead of blind truncation.
		{
			"this-is-a-very-long-app-name-that-exceeds-the-kubernetes-dns-label-limit",
			func() string {
				raw := "this-is-a-very-long-app-name-that-exceeds-the-kubernetes-dns-label-limit-proj-dev"
				sum := sha256.Sum256([]byte("proj/dev/this-is-a-very-long-app-name-that-exceeds-the-kubernetes-dns-label-limit"))
				return raw[:54] + "-" + hex.EncodeToString(sum[:4])
			}(),
		},
	}
	for _, tt := range tests {
		id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: tt.name}
		got := KServiceName(id)
		assert.Equal(t, tt.want, got)
		assert.LessOrEqual(t, len(got), maxKServiceNameLen)
	}
}

func TestRenderNamespacedSuffix(t *testing.T) {
	tests := []struct {
		tmpl    string
		project string
		domain  string
		want    string
	}{
		{"{{ project }}-{{ domain }}", "myproject", "dev", "myproject-dev"},
		{"{{ project }}-{{ domain }}", "MyProject", "Dev", "myproject-dev"},
		{"{{ project }}-{{ domain }}", "proj", "prod", "proj-prod"},
		{"custom-{{ domain }}", "proj", "dev", "custom-dev"},
		{"", "proj", "dev", ""},
	}
	for _, tt := range tests {
		got := renderNamespacedSuffix(tt.tmpl, tt.project, tt.domain)
		assert.Equal(t, tt.want, got)
	}
}

func TestPodDeploymentStatus(t *testing.T) {
	tests := []struct {
		name       string
		pod        corev1.Pod
		wantStatus string
		wantReason string
	}{
		{
			name: "running and ready",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase:             corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
				},
			},
			wantStatus: "ACTIVE",
		},
		{
			name: "running but container not ready",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{Ready: false, State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"},
						}},
					},
				},
			},
			wantStatus: "DEPLOYING",
			wantReason: "ContainerCreating",
		},
		{
			name: "pending with waiting reason",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{
						{State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"},
						}},
					},
				},
			},
			wantStatus: "PENDING",
			wantReason: "ImagePullBackOff",
		},
		{
			name: "failed",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodFailed,
					Reason: "OOMKilled",
				},
			},
			wantStatus: "FAILED",
			wantReason: "OOMKilled",
		},
		{
			name: "succeeded",
			pod: corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			wantStatus: "STOPPED",
			wantReason: "pod completed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, reason := podDeploymentStatus(&tt.pod)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

// --- Informer subscribe/unsubscribe tests ---

func TestSubscribe_ReceivesEvent(t *testing.T) {
	c := testClient(t)
	ch := c.Subscribe(testAppIDFor("myapp"))
	defer c.Unsubscribe(testAppIDFor("myapp"), ch)

	ksvc := testKsvc("myapp", AppNamespace, "100")
	c.handleKServiceEvent(context.Background(), ksvc, k8swatch.Added)

	select {
	case resp := <-ch:
		require.NotNil(t, resp.GetCreateEvent())
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected event not received")
	}
}

func TestSubscribe_AppSpecificDoesNotReceiveOtherApps(t *testing.T) {
	c := testClient(t)
	ch := c.Subscribe(testAppIDFor("app1"))
	defer c.Unsubscribe(testAppIDFor("app1"), ch)

	// Event for app2 should not be delivered to app1 subscriber.
	c.handleKServiceEvent(context.Background(), testKsvc("app2", AppNamespace, "1"), k8swatch.Added)

	select {
	case <-ch:
		t.Fatal("received unexpected event for a different app")
	case <-time.After(30 * time.Millisecond):
		// Correct: no event delivered.
	}
}

func TestUnsubscribe_ClosesChannel(t *testing.T) {
	c := testClient(t)
	ch := c.Subscribe(testAppIDFor("myapp"))
	c.Unsubscribe(testAppIDFor("myapp"), ch)

	_, ok := <-ch
	assert.False(t, ok, "channel should be closed after Unsubscribe")
}

func TestSubscribe_MultipleSubscribers(t *testing.T) {
	c := testClient(t)
	ch1 := c.Subscribe(testAppIDFor("myapp"))
	ch2 := c.Subscribe(testAppIDFor("myapp"))
	defer c.Unsubscribe(testAppIDFor("myapp"), ch1)
	defer c.Unsubscribe(testAppIDFor("myapp"), ch2)

	c.handleKServiceEvent(context.Background(), testKsvc("myapp", AppNamespace, "1"), k8swatch.Added)

	for _, ch := range []chan *flyteapp.WatchResponse{ch1, ch2} {
		select {
		case resp := <-ch:
			require.NotNil(t, resp.GetCreateEvent())
		case <-time.After(100 * time.Millisecond):
			t.Fatal("expected event not received by subscriber")
		}
	}
}

// testAppIDFor returns the identifier testKsvc encodes for name.
func testAppIDFor(name string) *flyteapp.Identifier {
	return &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: name}
}

// testKsvc builds a minimal KService that kserviceToApp can parse.
func testKsvc(name, ns, rv string) *servingv1.Service {
	return &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       ns,
			ResourceVersion: rv,
			Annotations:     map[string]string{annotationAppID: "proj/dev/" + name},
			Labels:          map[string]string{labelAppManaged: "true"},
		},
	}
}

// --- Status message format tests ---

func TestKserviceToApp_StoppedDesiredState(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	require.NoError(t, c.Deploy(context.Background(), app))
	require.NoError(t, c.Stop(context.Background(), app.Metadata.Id))

	got, err := c.GetApp(context.Background(), app.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, flyteapp.Spec_DESIRED_STATE_STOPPED, got.GetSpec().GetDesiredState(),
		"stopped app should have DesiredState=STOPPED in the returned spec")
}

func TestKserviceToStatus_Messages(t *testing.T) {
	tests := []struct {
		name           string
		ksvc           func() *servingv1.Service
		wantConditions []struct {
			phase   flyteapp.Status_DeploymentStatus
			message string
		}
	}{
		{
			name: "active — single Ready=True condition",
			ksvc: func() *servingv1.Service {
				ksvc := testKsvc("myapp", AppNamespace, "1")
				ksvc.Status.Status = duckv1.Status{
					Conditions: duckv1.Conditions{{
						Type:   servingv1.ServiceConditionReady,
						Status: corev1.ConditionTrue,
					}},
				}
				return ksvc
			},
			wantConditions: []struct {
				phase   flyteapp.Status_DeploymentStatus
				message string
			}{
				{flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE, "Service is ready"},
			},
		},
		{
			name: "active — all three sub-conditions True",
			ksvc: func() *servingv1.Service {
				ksvc := testKsvc("myapp", AppNamespace, "1")
				ksvc.Status.Status = duckv1.Status{
					Conditions: duckv1.Conditions{
						{Type: servingv1.ServiceConditionConfigurationsReady, Status: corev1.ConditionTrue},
						{Type: servingv1.ServiceConditionRoutesReady, Status: corev1.ConditionTrue},
						{Type: servingv1.ServiceConditionReady, Status: corev1.ConditionTrue},
					},
				}
				return ksvc
			},
			wantConditions: []struct {
				phase   flyteapp.Status_DeploymentStatus
				message string
			}{
				{flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE, "Configuration is ready"},
				{flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE, "Routes are ready"},
				{flyteapp.Status_DEPLOYMENT_STATUS_ACTIVE, "Service is ready"},
			},
		},
		{
			name: "deploying — RoutesReady=Unknown skipped, only Ready=Unknown emitted",
			ksvc: func() *servingv1.Service {
				ksvc := testKsvc("myapp", AppNamespace, "1")
				ksvc.Status.LatestCreatedRevisionName = "myapp-00002"
				ksvc.Status.LatestReadyRevisionName = "myapp-00001"
				ksvc.Status.MarkRouteNotYetReady()
				return ksvc
			},
			wantConditions: []struct {
				phase   flyteapp.Status_DeploymentStatus
				message string
			}{
				{flyteapp.Status_DEPLOYMENT_STATUS_PENDING, "TrafficNotMigrated: Traffic is not yet migrated to the latest revision."},
			},
		},
		{
			name: "stopped",
			ksvc: func() *servingv1.Service {
				ksvc := testKsvc("myapp", AppNamespace, "1")
				if ksvc.Labels == nil {
					ksvc.Labels = map[string]string{}
				}
				ksvc.Labels[labelAppStopped] = "true"
				return ksvc
			},
			wantConditions: []struct {
				phase   flyteapp.Status_DeploymentStatus
				message string
			}{
				{flyteapp.Status_DEPLOYMENT_STATUS_STOPPED, "App scaled to zero"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t)
			status := c.kserviceToStatus(context.Background(), tt.ksvc())
			require.NotNil(t, status)
			require.Len(t, status.Conditions, len(tt.wantConditions))
			for i, want := range tt.wantConditions {
				assert.Equal(t, want.phase, status.Conditions[i].DeploymentStatus, "condition[%d] phase", i)
				assert.Equal(t, want.message, status.Conditions[i].Message, "condition[%d] message", i)
			}
		})
	}
}

// transformStructToStructPB converts an arbitrary Go object into a *structpb.Struct
// by round-tripping through JSON. It fails the test on any marshaling error.
func transformStructToStructPB(t *testing.T, obj interface{}) *structpb.Struct {
	t.Helper()
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	m := make(map[string]interface{})
	err = json.Unmarshal(data, &m)
	require.NoError(t, err)
	s, err := structpb.NewStruct(m)
	require.NoError(t, err)
	return s
}

func TestBuildPodSpec_Container(t *testing.T) {
	spec := &flyteapp.Spec{
		AppPayload: &flyteapp.Spec_Container{
			Container: &flytecoreapp.Container{
				Image:   "nginx:latest",
				Command: []string{"nginx"},
				Args:    []string{"-g", "daemon off;"},
				Env: []*flytecoreapp.KeyValuePair{
					{Key: "FOO", Value: "bar"},
				},
				Ports: []*flytecoreapp.ContainerPort{
					{ContainerPort: 8080, Name: "http"},
				},
				Resources: &flytecoreapp.Resources{
					Requests: []*flytecoreapp.Resources_ResourceEntry{
						{Name: flytecoreapp.Resources_CPU, Value: "100m"},
						{Name: flytecoreapp.Resources_MEMORY, Value: "128Mi"},
					},
				},
			},
		},
	}

	podSpec, err := buildPodSpec(spec)
	require.NoError(t, err)
	require.Len(t, podSpec.Containers, 1)
	assert.Equal(t, "app", podSpec.Containers[0].Name)
	assert.Equal(t, "nginx:latest", podSpec.Containers[0].Image)
	assert.Equal(t, []string{"nginx"}, podSpec.Containers[0].Command)
	assert.Equal(t, []string{"-g", "daemon off;"}, podSpec.Containers[0].Args)
	assert.Equal(t, []corev1.EnvVar{{Name: "FOO", Value: "bar"}}, podSpec.Containers[0].Env)
	assert.Equal(t, []corev1.ContainerPort{{ContainerPort: 8080, Name: "http"}}, podSpec.Containers[0].Ports)
	assert.Equal(t, "100m", podSpec.Containers[0].Resources.Requests.Cpu().String())
	assert.Equal(t, "128Mi", podSpec.Containers[0].Resources.Requests.Memory().String())
	assert.NotNil(t, podSpec.EnableServiceLinks)
	assert.False(t, *podSpec.EnableServiceLinks)
}

func TestBuildPodSpec_Pod(t *testing.T) {
	podSpecMap := map[string]interface{}{
		"containers": []map[string]interface{}{
			{
				"name":  "app",
				"image": "my-image:v1",
				"ports": []map[string]interface{}{
					{"containerPort": float64(80), "name": "http"},
				},
				"resources": map[string]interface{}{
					"requests": map[string]interface{}{
						"cpu":    "250m",
						"memory": "256Mi",
					},
				},
			},
		},
		"restartPolicy": "Always",
	}

	spec := &flyteapp.Spec{
		AppPayload: &flyteapp.Spec_Pod{
			Pod: &flytecoreapp.K8SPod{
				PodSpec: transformStructToStructPB(t, podSpecMap),
			},
		},
	}

	podSpec, err := buildPodSpec(spec)
	require.NoError(t, err)
	require.Len(t, podSpec.Containers, 1)
	assert.Equal(t, "app", podSpec.Containers[0].Name)
	assert.Equal(t, "my-image:v1", podSpec.Containers[0].Image)
	assert.Len(t, podSpec.Containers[0].Ports, 1)
	assert.Equal(t, int32(80), podSpec.Containers[0].Ports[0].ContainerPort)
	assert.Equal(t, "250m", podSpec.Containers[0].Resources.Requests.Cpu().String())
	assert.Equal(t, "256Mi", podSpec.Containers[0].Resources.Requests.Memory().String())
	assert.Equal(t, corev1.RestartPolicyAlways, podSpec.RestartPolicy)
	assert.NotNil(t, podSpec.EnableServiceLinks)
	assert.False(t, *podSpec.EnableServiceLinks)
}

func TestBuildPodSpec_Pod_NilPodSpec(t *testing.T) {
	spec := &flyteapp.Spec{
		AppPayload: &flyteapp.Spec_Pod{
			Pod: &flytecoreapp.K8SPod{},
		},
	}

	_, err := buildPodSpec(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no pod spec")
}

func TestBuildPodSpec_Pod_InvalidJSON(t *testing.T) {
	// Create a Struct that cannot be unmarshaled into corev1.PodSpec.
	// "containers" must be an array, not a string.
	s := &structpb.Struct{
		Fields: map[string]*structpb.Value{
			"containers": {Kind: &structpb.Value_StringValue{StringValue: "not-an-array"}},
		},
	}

	spec := &flyteapp.Spec{
		AppPayload: &flyteapp.Spec_Pod{
			Pod: &flytecoreapp.K8SPod{
				PodSpec: s,
			},
		},
	}

	_, err := buildPodSpec(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to unmarshal K8sPod spec")
}

func TestBuildPodSpec_NoPayload(t *testing.T) {
	spec := &flyteapp.Spec{}
	_, err := buildPodSpec(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app spec has no payload")
}

func TestDeploy_TelemetryOptOutReachesApps(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("disabled=%v", disabled), func(t *testing.T) {
			for _, name := range []string{"FLYTE_DISABLE_TELEMETRY", "DO_NOT_TRACK", "FLYTE_DISABLE_SENTRY"} {
				t.Setenv(name, "")
			}
			if disabled {
				t.Setenv("DO_NOT_TRACK", "1")
			}
			c := testClient(t)
			app := testApp("proj", "dev", "myapp", "nginx:latest")
			require.NoError(t, c.Deploy(context.Background(), app))

			ksvc := &servingv1.Service{}
			require.NoError(t, c.k8sClient.Get(context.Background(),
				client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))

			var got []string
			for _, e := range ksvc.Spec.Template.Spec.Containers[0].Env {
				if e.Name == "DO_NOT_TRACK" {
					got = append(got, e.Value)
				}
			}
			if disabled {
				assert.Equal(t, []string{"1"}, got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

// setK8sConfig swaps in cfg for the rest of the test and restores the previous plugin config after.
func setK8sConfig(t *testing.T, cfg *k8sconfig.K8sPluginConfig) {
	t.Helper()
	previous := *k8sconfig.GetK8sPluginConfig()
	t.Cleanup(func() { require.NoError(t, k8sconfig.SetK8sPluginConfig(&previous)) })
	require.NoError(t, k8sconfig.SetK8sPluginConfig(cfg))
}

func appleSiliconApp() *flyteapp.App {
	app := testApp("proj", "dev", "llm", "ghcr.io/example/llm:latest")
	app.Spec.ExtendedResources = &flytecoreapp.ExtendedResources{
		GpuAccelerator: &flytecoreapp.GPUAccelerator{
			Device:      "AppleSilicon",
			DeviceClass: flytecoreapp.GPUAccelerator_APPLE_SILICON,
		},
	}
	return app
}

func TestDeploy_AppleSiliconInjectsBridge(t *testing.T) {
	setK8sConfig(t, &k8sconfig.K8sPluginConfig{
		AppleSiliconBridge: k8sconfig.AppleSiliconBridgeConfig{
			Endpoint: "http://192.168.65.254:30090", TokenSecret: "s3cret",
		},
	})

	c := testClient(t)
	require.NoError(t, c.Deploy(context.Background(), appleSiliconApp()))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "llm-proj-dev", Namespace: AppNamespace}, ksvc))
	env := map[string]string{}
	for _, e := range ksvc.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	assert.Equal(t, "http://192.168.65.254:30090/v1", env[flytek8s.OpenAIBaseURLEnvVar])
	workload := AppleSiliconWorkloadID("llm-proj-dev", ksvc.Annotations[annotationSpecSHA])
	assert.Equal(t, workload, env[flytek8s.AppleSiliconWorkloadEnvVar])
	assert.Equal(t, flytek8s.MintAppleSiliconToken("s3cret", workload), env[flytek8s.AppleSiliconTokenEnvVar])

	// A new revision gets its own host workload, so a rollout's old pods can't share or tear down the new one's.
	updated := appleSiliconApp()
	updated.Spec.GetContainer().Image = "ghcr.io/example/llm:v2"
	require.NoError(t, c.Deploy(context.Background(), updated))
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "llm-proj-dev", Namespace: AppNamespace}, ksvc))
	next := ""
	for _, e := range ksvc.Spec.Template.Spec.Containers[0].Env {
		if e.Name == flytek8s.AppleSiliconWorkloadEnvVar {
			next = e.Value
		}
	}
	assert.NotEqual(t, workload, next)
	assert.Equal(t, AppleSiliconWorkloadID("llm-proj-dev", ksvc.Annotations[annotationSpecSHA]), next)
}

func TestDeploy_AppleSiliconWithoutBridgeFails(t *testing.T) {
	setK8sConfig(t, &k8sconfig.K8sPluginConfig{})

	c := testClient(t)
	err := c.Deploy(context.Background(), appleSiliconApp())
	require.Error(t, err)
	assert.True(t, stdErrors.IsCausedBy(err, pluginserrors.AppleSiliconNotAvailable))
	assert.Contains(t, err.Error(), "requires an Apple Silicon devbox")
}

// --- Namespace mapping tests ---

const testNamespaceTemplate = "{{ project }}-{{ domain }}"

// mappedTestClient builds an AppK8sClient with namespaceMapping set, backed by a fake
// K8s client. It returns the fake client too so tests can inspect what was written.
func mappedTestClient(t *testing.T, createNamespaces bool, objs ...client.Object) (*AppK8sClient, client.WithWatch) {
	t.Helper()
	return templateTestClient(t, testNamespaceTemplate, createNamespaces, interceptor.Funcs{}, objs...)
}

// templateTestClient is mappedTestClient with another template and k8s calls intercepted by funcs.
func templateTestClient(t *testing.T, template string, createNamespaces bool, funcs interceptor.Funcs, objs ...client.Object) (*AppK8sClient, client.WithWatch) {
	t.Helper()
	fc := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	cfg := &config.InternalAppConfig{
		DefaultRequestTimeout: 5 * time.Minute,
		MaxRequestTimeout:     time.Hour,
		WatchBufferSize:       100,
		// The default, as in appconfig.
		NamespacedNameSuffixTemplate: "{{ project }}-{{ domain }}",
	}
	return NewAppK8sClient(fc, nil, AppNamespace, cfg, template, createNamespaces), fc
}

// managedKsvc builds a KService as Deploy writes it, in namespace ns.
func managedKsvc(project, domain, name, ns string) *servingv1.Service {
	id := &flyteapp.Identifier{Project: project, Domain: domain, Name: name}
	return &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KServiceName(id),
			Namespace: ns,
			Labels: map[string]string{
				labelAppManaged: "true",
				labelProject:    project,
				labelDomain:     domain,
				labelAppName:    name,
			},
			Annotations: map[string]string{
				annotationAppID: project + "/" + domain + "/" + name,
			},
		},
	}
}

func TestDeploy_MappedNamespace(t *testing.T) {
	c, fc := mappedTestClient(t, true)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	require.NoError(t, c.Deploy(context.Background(), app))

	// The mapped namespace was created and holds the KService, under the same name as before.
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "proj-dev"}, &corev1.Namespace{}))
	ksvc := &servingv1.Service{}
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: "proj-dev"}, ksvc))
	err := fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, &servingv1.Service{})
	assert.True(t, k8serrors.IsNotFound(err), "KService must not be created in the default namespace")

	// Apps calling other apps of the project-domain resolve them in the mapped namespace.
	var pattern string
	for _, e := range ksvc.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "INTERNAL_APP_ENDPOINT_PATTERN" {
			pattern = e.Value
		}
	}
	assert.Equal(t, "http://{app_fqdn}-proj-dev.proj-dev.svc.cluster.local", pattern)
}

func TestDeploy_EmptyTemplateUsesDefaultNamespace(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	require.NoError(t, c.Deploy(context.Background(), app))

	err := c.k8sClient.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, &servingv1.Service{})
	require.NoError(t, err)
}

func TestDeploy_MappedNamespaceMissingWithoutCreateNamespaces(t *testing.T) {
	c, fc := mappedTestClient(t, false)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	err := c.Deploy(context.Background(), app)
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), `"proj-dev"`)

	list := &servingv1.ServiceList{}
	require.NoError(t, fc.List(context.Background(), list))
	assert.Empty(t, list.Items)
}

func TestDeploy_MappedNamespaceExistsWithoutCreateNamespaces(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proj-dev"}}
	c, fc := mappedTestClient(t, false, ns)

	require.NoError(t, c.Deploy(context.Background(), testApp("proj", "dev", "myapp", "nginx:latest")))
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: "proj-dev"}, &servingv1.Service{}))
}

func TestDeploy_InvalidMappedNamespace(t *testing.T) {
	c, _ := mappedTestClient(t, true)

	err := c.Deploy(context.Background(), testApp("Proj_X", "dev", "myapp", "nginx:latest"))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestMappedNamespace_GetStopDelete(t *testing.T) {
	c, fc := mappedTestClient(t, true)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app))

	got, err := c.GetApp(context.Background(), app.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, "proj-dev", got.GetStatus().GetK8SMetadata().GetNamespace())

	require.NoError(t, c.Stop(context.Background(), app.Metadata.Id))
	stopped := &servingv1.Service{}
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: "proj-dev"}, stopped))
	assert.Equal(t, "true", stopped.Labels[labelAppStopped])

	require.NoError(t, c.Delete(context.Background(), app.Metadata.Id))
	_, err = c.GetApp(context.Background(), app.Metadata.Id)
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestMappedNamespace_StopAndDeleteMissingAppAreNoOps(t *testing.T) {
	c, _ := mappedTestClient(t, true)

	assert.NoError(t, c.Stop(context.Background(), testAppIDFor("missing")))
	assert.NoError(t, c.Delete(context.Background(), testAppIDFor("missing")))
}

func TestMappedNamespace_List(t *testing.T) {
	c, _ := mappedTestClient(t, true,
		managedKsvc("proj", "dev", "mapped", "proj-dev"),
		// Deployed before the template was set: not used until redeployed.
		managedKsvc("proj", "dev", "legacy", AppNamespace),
		managedKsvc("other", "dev", "otherapp", "other-dev"),
		// Labelled for proj/dev, but in a namespace this install does not map to it.
		managedKsvc("proj", "dev", "foreign", "another-install"),
	)

	apps, _, err := c.List(context.Background(), "proj", "dev", 0, "")
	require.NoError(t, err)
	var names []string
	for _, a := range apps {
		names = append(names, a.GetMetadata().GetId().GetName())
	}
	assert.ElementsMatch(t, []string{"mapped"}, names)

	all, _, err := c.List(context.Background(), "", "", 0, "")
	require.NoError(t, err)
	assert.Len(t, all, 2)
}

func TestMappedNamespace_Replicas(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myapp-abc",
			Namespace: "proj-dev",
			Labels:    map[string]string{labelKnativeService: "myapp-proj-dev"},
		},
	}
	c, fc := mappedTestClient(t, true, managedKsvc("proj", "dev", "myapp", "proj-dev"), pod)

	replicas, err := c.GetReplicas(context.Background(), testAppIDFor("myapp"))
	require.NoError(t, err)
	require.Len(t, replicas, 1)
	assert.Equal(t, "myapp-abc", replicas[0].GetMetadata().GetId().GetName())

	replicaID := &flyteapp.ReplicaIdentifier{AppId: testAppIDFor("myapp"), Name: "myapp-abc"}
	require.NoError(t, c.DeleteReplica(context.Background(), replicaID))
	err = fc.Get(context.Background(), client.ObjectKey{Name: "myapp-abc", Namespace: "proj-dev"}, &corev1.Pod{})
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestAppNamespace(t *testing.T) {
	c, _ := mappedTestClient(t, true)
	ns, err := c.AppNamespace(testAppIDFor("myapp"))
	require.NoError(t, err)
	assert.Equal(t, "proj-dev", ns)

	c = testClient(t)
	ns, err = c.AppNamespace(testAppIDFor("myapp"))
	require.NoError(t, err)
	assert.Equal(t, AppNamespace, ns, "an empty template keeps the configured namespace")
}

func TestOwnsKService(t *testing.T) {
	mapped, _ := mappedTestClient(t, true)
	unmapped := testClient(t)

	tests := []struct {
		name         string
		ksvc         *servingv1.Service
		wantMapped   bool
		wantUnmapped bool
	}{
		{"default namespace", managedKsvc("proj", "dev", "a", AppNamespace), false, true},
		{"mapped namespace", managedKsvc("proj", "dev", "a", "proj-dev"), true, false},
		{"another project's namespace", managedKsvc("proj", "dev", "a", "other-dev"), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantMapped, mapped.ownsKService(tt.ksvc))
			assert.Equal(t, tt.wantUnmapped, unmapped.ownsKService(tt.ksvc))
		})
	}
}

func TestSubscribe_SameNameInTwoProjectDomains(t *testing.T) {
	c, _ := mappedTestClient(t, true)
	devID := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	prodID := &flyteapp.Identifier{Project: "proj", Domain: "prod", Name: "myapp"}
	devCh := c.Subscribe(devID)
	defer c.Unsubscribe(devID, devCh)
	prodCh := c.Subscribe(prodID)
	defer c.Unsubscribe(prodID, prodCh)

	c.handleKServiceEvent(context.Background(), managedKsvc("proj", "prod", "myapp", "proj-prod"), k8swatch.Added)

	select {
	case resp := <-prodCh:
		assert.Equal(t, "prod", resp.GetCreateEvent().GetApp().GetMetadata().GetId().GetDomain())
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected event not received")
	}
	select {
	case <-devCh:
		t.Fatal("dev subscriber received the prod app's event")
	case <-time.After(30 * time.Millisecond):
	}
}

// --- Review follow-ups: org canonicalization, template rendering the default
// namespace, and mapped namespaces deleted after they were checked ---

const orgNamespaceTemplate = "{{ org }}-{{ project }}-{{ domain }}"

func TestOrgTemplate_OrgUsedAsGiven(t *testing.T) {
	ctx := context.Background()
	c, fc := templateTestClient(t, orgNamespaceTemplate, true, interceptor.Funcs{})

	// Deployed without an org: the empty {{ org }} is dropped, as for runs.
	require.NoError(t, c.Deploy(ctx, testApp("proj", "dev", "myapp", "nginx:latest")))
	require.NoError(t, fc.Get(ctx, client.ObjectKey{Name: "myapp-proj-dev", Namespace: "proj-dev"}, &servingv1.Service{}))

	// An explicit default org renders like any other org, as placeRootAction does,
	// so the app lands in the namespace its project-domain's tasks use.
	app := testApp("proj", "dev", "other", "nginx:latest")
	app.Metadata.Id.Org = defaultOrg
	require.NoError(t, c.Deploy(ctx, app))
	require.NoError(t, fc.Get(ctx, client.ObjectKey{Name: "other-proj-dev", Namespace: defaultOrg + "-proj-dev"}, &servingv1.Service{}))

	got, err := c.GetApp(ctx, app.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, defaultOrg+"-proj-dev", got.GetStatus().GetK8SMetadata().GetNamespace())

	apps, _, err := c.List(ctx, "proj", "dev", 0, "")
	require.NoError(t, err)
	assert.Len(t, apps, 2, "both apps are owned in the namespaces their stored org renders")
}

func TestOrgTemplate_ExplicitOrg(t *testing.T) {
	ctx := context.Background()
	c, fc := templateTestClient(t, orgNamespaceTemplate, true, interceptor.Funcs{})
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Metadata.Id.Org = "acme"

	require.NoError(t, c.Deploy(ctx, app))
	require.NoError(t, fc.Get(ctx, client.ObjectKey{Name: "myapp-proj-dev", Namespace: "acme-proj-dev"}, &servingv1.Service{}))

	got, err := c.GetApp(ctx, app.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, "acme", got.GetMetadata().GetId().GetOrg())
	assert.Equal(t, "acme-proj-dev", got.GetStatus().GetK8SMetadata().GetNamespace())
}
