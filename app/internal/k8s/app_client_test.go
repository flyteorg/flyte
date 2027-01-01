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

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	return NewAppK8sClient(fc, nil, AppNamespace, cfg)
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
	c := NewAppK8sClient(fc, nil, AppNamespace, appconfig.GetInternalAppConfig())
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.Timeouts = &flyteapp.TimeoutConfig{RequestTimeout: durationpb.New(20 * time.Minute)}

	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, fc.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, int64(600), *ksvc.Spec.Template.Spec.TimeoutSeconds)
}

func TestDeploy_Create(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	err := c.Deploy(context.Background(), app, app.Spec)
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
	require.NotPanics(t, func() { err = c.Deploy(context.Background(), app, app.Spec) })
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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "app-requested-sa", ksvc.Spec.Template.Spec.ServiceAccountName)
}

func TestDeploy_PodServiceAccountOverridesDefault(t *testing.T) {
	c := testClient(t)
	c.cfg.DefaultServiceAccount = "flyte2"
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.AppPayload = &flyteapp.Spec_Pod{Pod: &flytecoreapp.K8SPod{
		PodSpec: transformStructToStructPB(t, corev1.PodSpec{
			ServiceAccountName: "pod-sa",
			Containers:         []corev1.Container{{Name: "app", Image: "nginx:latest"}},
		}),
	}}
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "pod-sa", ksvc.Spec.Template.Spec.ServiceAccountName)
}

// withServiceAccount returns a copy of spec that names a service account.
func withServiceAccount(spec *flyteapp.Spec, name string) *flyteapp.Spec {
	out := proto.Clone(spec).(*flyteapp.Spec)
	out.SecurityContext = &flyteapp.SecurityContext{RunAs: &flytecoreapp.Identity{K8SServiceAccount: name}}
	return out
}

func TestDeploy_RestartUsesNewResolvedSpec(t *testing.T) {
	ctx := context.Background()
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	podServiceAccount := func() string {
		ksvc := &servingv1.Service{}
		require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
		return ksvc.Spec.Template.Spec.ServiceAccountName
	}

	require.NoError(t, c.Deploy(ctx, app, withServiceAccount(app.Spec, "old-sa")))
	assert.Equal(t, "old-sa", podServiceAccount())

	// The stored spec is the user's own, so a client that sends it back requests no
	// service account.
	stored, err := c.GetApp(ctx, app.Metadata.Id)
	require.NoError(t, err)
	assert.Empty(t, stored.GetSpec().GetSecurityContext().GetRunAs().GetK8SServiceAccount())

	require.NoError(t, c.Stop(ctx, app.Metadata.Id))
	require.NoError(t, c.Deploy(ctx, stored, withServiceAccount(stored.Spec, "new-sa")))
	assert.Equal(t, "new-sa", podServiceAccount())
}

func TestDeploy_StoresAppSpecWhenOnlyItChanges(t *testing.T) {
	ctx := context.Background()
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	resolved := withServiceAccount(app.Spec, "my-sa")
	require.NoError(t, c.Deploy(ctx, app, resolved))

	// The user now names the service account that settings filled in before.
	app.Spec = withServiceAccount(app.Spec, "my-sa")
	require.NoError(t, c.Deploy(ctx, app, resolved))

	stored, err := c.GetApp(ctx, app.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, "my-sa", stored.GetSpec().GetSecurityContext().GetRunAs().GetK8SServiceAccount())
}

func TestDeploy_NoServiceAccountWhenUnset(t *testing.T) {
	c := testClient(t) // cfg.DefaultServiceAccount is empty
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Empty(t, ksvc.Spec.Template.Spec.ServiceAccountName)
}

func TestDeploy_UpdateOnSpecChange(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:1.0")
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	// Change image — spec SHA changes → update should happen.
	app.Spec.GetContainer().Image = "nginx:2.0"
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "nginx:2.0", ksvc.Spec.Template.Spec.Containers[0].Image)
}

func TestDeploy_SkipUpdateWhenUnchanged(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	// Get initial resource version.
	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	initialRV := ksvc.ResourceVersion

	// Deploy same spec — should be a no-op.
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, initialRV, ksvc.ResourceVersion, "resource version should not change on no-op deploy")
}

// A K8sPod payload holds its pod spec in a proto map, and plain proto.Marshal writes map
// entries in random order. The test repeats the deploy, so one lucky order cannot hide a
// spec whose bytes change between calls.
func TestDeploy_SkipUpdateWhenUnchanged_PodPayload(t *testing.T) {
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Spec.AppPayload = &flyteapp.Spec_Pod{Pod: &flytecoreapp.K8SPod{
		PodSpec: transformStructToStructPB(t, corev1.PodSpec{
			ServiceAccountName: "pod-sa",
			Containers:         []corev1.Container{{Name: "app", Image: "nginx:latest"}},
		}),
	}}
	key := client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(), key, ksvc))
	initialRV := ksvc.ResourceVersion

	for range 20 {
		require.NoError(t, c.Deploy(context.Background(), app, app.Spec))
	}

	require.NoError(t, c.k8sClient.Get(context.Background(), key, ksvc))
	assert.Equal(t, initialRV, ksvc.ResourceVersion, "resource version should not change on no-op deploy")
}

func TestDeploy_AfterStop_ClearsStoppedLabels(t *testing.T) {
	// Regression: Deploy() was skipping the update when the spec SHA was unchanged,
	// even if Stop() had marked the KService as stopped. Clicking "Start App" in the UI sends
	// the same spec, so the SHA matched and the app could never restart.
	c := testClient(t)
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	id := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	require.NoError(t, c.Stop(context.Background(), id))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(),
		client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "true", ksvc.Labels[labelAppStopped], "app-stopped label should be set after Stop")
	assert.Equal(t, visibilityClusterLocal, ksvc.Labels[labelKnativeVisibility], "service should be cluster-local after Stop")

	// Deploy same spec (as "Start App" would) — must not skip due to SHA match.
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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

// collidingApps returns two apps whose identities differ but whose KService names
// are both svc-team-prod-x.
func collidingApps() (*flyteapp.App, *flyteapp.App) {
	return testApp("team", "prod-x", "svc", "owner:v1"), testApp("team-prod", "x", "svc", "intruder:v1")
}

func TestDeploy_RefusesKServiceOfAnotherApp(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	a, b := collidingApps()
	require.Equal(t, KServiceName(a.Metadata.Id), KServiceName(b.Metadata.Id))
	require.NoError(t, c.Deploy(ctx, a, a.Spec))

	err := c.Deploy(ctx, b, b.Spec)
	require.ErrorIs(t, err, ErrAppNameConflict)

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKey{Name: "svc-team-prod-x", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "owner:v1", ksvc.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, "team/prod-x/svc", ksvc.Annotations[annotationAppID])

	got, err := c.GetApp(ctx, a.Metadata.Id)
	require.NoError(t, err)
	assert.Equal(t, "prod-x", got.Metadata.Id.Domain)
}

func TestGetApp_KServiceOfAnotherAppIsNotFound(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	a, b := collidingApps()
	require.NoError(t, c.Deploy(ctx, a, a.Spec))

	got, err := c.GetApp(ctx, b.Metadata.Id)
	require.Error(t, err)
	assert.True(t, k8serrors.IsNotFound(err))
	assert.Nil(t, got)
}

func TestStopAndDelete_LeaveKServiceOfAnotherApp(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	a, b := collidingApps()
	require.NoError(t, c.Deploy(ctx, a, a.Spec))

	require.NoError(t, c.Stop(ctx, b.Metadata.Id))
	require.NoError(t, c.Delete(ctx, b.Metadata.Id))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKey{Name: "svc-team-prod-x", Namespace: AppNamespace}, ksvc))
	_, stopped := ksvc.Labels[labelAppStopped]
	assert.False(t, stopped, "Stop of another app must not stop this one")

	require.NoError(t, c.Delete(ctx, a.Metadata.Id))
	err := c.k8sClient.Get(ctx, client.ObjectKey{Name: "svc-team-prod-x", Namespace: AppNamespace}, ksvc)
	assert.True(t, k8serrors.IsNotFound(err), "the owner can still delete its KService")
}

// recreatedKService returns the KService of app with the given UID and a ready Revision
// that Knative labeled as belonging to it. Both instances get the same Revision name.
func recreatedKService(app *flyteapp.App, uid types.UID) (*servingv1.Service, *servingv1.Revision) {
	id := app.Metadata.Id
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KServiceName(id),
			Namespace: AppNamespace,
			UID:       uid,
			Labels:    map[string]string{labelProject: id.Project, labelDomain: id.Domain, labelAppName: id.Name},
		},
	}
	ksvc.Status.LatestReadyRevisionName = ksvc.Name + "-00001"
	rev := testRevision(ksvc.Status.LatestReadyRevisionName, AppNamespace, 1)
	rev.UID = uid + "-rev"
	rev.Labels = map[string]string{labelKnativeServiceUID: string(uid)}
	return ksvc, rev
}

func TestStop_LeavesKServiceRecreatedForAnotherApp(t *testing.T) {
	a, b := collidingApps()
	oldKsvc, oldRev := recreatedKService(a, "old")
	newKsvc, newRev := recreatedKService(b, "new")

	for name, tc := range map[string]struct {
		replaceBeforePatch bool
		wantErr            bool
	}{
		"replaced before the patch":           {replaceBeforePatch: true, wantErr: true},
		"replaced before the revision delete": {replaceBeforePatch: false, wantErr: false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			replace := func(cl client.WithWatch) {
				require.NoError(t, cl.Delete(ctx, oldKsvc.DeepCopy()))
				require.NoError(t, cl.Delete(ctx, oldRev.DeepCopy()))
				require.NoError(t, cl.Create(ctx, newKsvc.DeepCopy()))
				require.NoError(t, cl.Create(ctx, newRev.DeepCopy()))
			}
			fc := fake.NewClientBuilder().
				WithScheme(testScheme(t)).
				WithObjects(oldKsvc.DeepCopy(), oldRev.DeepCopy()).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if tc.replaceBeforePatch {
							replace(cl)
						}
						// The fake client does not enforce that metadata.uid is immutable.
						data, err := patch.Data(obj)
						require.NoError(t, err)
						var sent metav1.PartialObjectMetadata
						require.NoError(t, json.Unmarshal(data, &sent))
						current := &servingv1.Service{}
						require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(obj), current))
						if sent.UID != "" && sent.UID != current.UID {
							return k8serrors.NewInvalid(servingv1.Kind("Service"), obj.GetName(), nil)
						}
						if err := cl.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
						if !tc.replaceBeforePatch {
							replace(cl)
						}
						return nil
					},
				}).
				Build()
			c := NewAppK8sClient(fc, nil, AppNamespace, &config.InternalAppConfig{})

			err := c.Stop(ctx, a.Metadata.Id)
			assert.Equal(t, tc.wantErr, err != nil, "err: %v", err)

			got := &servingv1.Service{}
			require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(newKsvc), got))
			assert.NotContains(t, got.Labels, labelAppStopped)
			assert.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(newRev), &servingv1.Revision{}))
		})
	}
}

func TestStop_IgnoresOrg(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	app := testApp("proj", "dev", "myapp", "nginx:latest")
	app.Metadata.Id.Org = "flyte-prod"
	require.NoError(t, c.Deploy(ctx, app, app.Spec))

	require.NoError(t, c.Stop(ctx, &flyteapp.Identifier{Org: "localhost", Project: "proj", Domain: "dev", Name: "myapp"}))

	ksvc := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, ksvc))
	assert.Equal(t, "true", ksvc.Labels[labelAppStopped])
}

func TestGetReplicas_KServiceOfAnotherAppHasNone(t *testing.T) {
	s := testScheme(t)
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "svc-team-prod-x",
			Namespace: AppNamespace,
			Labels:    map[string]string{labelProject: "team", labelDomain: "prod-x", labelAppName: "svc"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "svc-abc",
			Namespace: AppNamespace,
			Labels:    map[string]string{labelKnativeService: "svc-team-prod-x"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(ksvc, pod).Build()
	c := &AppK8sClient{k8sClient: fc, namespace: AppNamespace, cfg: &config.InternalAppConfig{}}

	_, b := collidingApps()
	replicas, err := c.GetReplicas(context.Background(), b.Metadata.Id)
	require.NoError(t, err)
	assert.Empty(t, replicas)
}

func TestGetReplicas_SkipsPodsOfDeletedKServiceWithSameName(t *testing.T) {
	_, b := collidingApps()
	ksvc, _ := recreatedKService(b, "new")
	pod := func(name string, labels map[string]string) *corev1.Pod {
		labels[labelKnativeService] = ksvc.Name
		labels[labelKnativeRevision] = ksvc.Name + "-00001"
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: AppNamespace, Labels: labels}}
	}

	for name, readyRevision := range map[string]string{"no ready revision": "", "ready revision": ksvc.Name + "-00001"} {
		t.Run(name, func(t *testing.T) {
			current := ksvc.DeepCopy()
			current.Status.LatestReadyRevisionName = readyRevision
			fc := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
				current,
				pod("old-pod", map[string]string{labelKnativeServiceUID: "old"}),
				pod("new-pod", map[string]string{labelKnativeServiceUID: "new"}),
				pod("unlabeled-pod", map[string]string{}),
			).Build()
			c := NewAppK8sClient(fc, nil, AppNamespace, &config.InternalAppConfig{})

			replicas, err := c.GetReplicas(context.Background(), b.Metadata.Id)
			require.NoError(t, err)
			names := make([]string, 0, len(replicas))
			for _, r := range replicas {
				names = append(names, r.GetMetadata().GetId().GetName())
			}
			assert.ElementsMatch(t, []string{"new-pod", "unlabeled-pod"}, names)
		})
	}
}

func TestGetReplicas_LeftoverPodsWithoutKService(t *testing.T) {
	_, b := collidingApps()
	leftover := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old-pod", Namespace: AppNamespace,
		Labels: map[string]string{labelKnativeService: KServiceName(b.Metadata.Id), labelKnativeServiceUID: "old"},
	}}
	fc := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(leftover).Build()
	c := NewAppK8sClient(fc, nil, AppNamespace, &config.InternalAppConfig{})

	replicas, err := c.GetReplicas(context.Background(), b.Metadata.Id)
	require.NoError(t, err)
	assert.Empty(t, replicas)
}

func TestDeploy_UpdatesKServiceWithoutIdentityLabels(t *testing.T) {
	ksvc := &servingv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "myapp-proj-dev",
			Namespace:   AppNamespace,
			Annotations: map[string]string{annotationAppID: "proj/dev/myapp"},
		},
	}
	c := testClient(t, ksvc)
	app := testApp("proj", "dev", "myapp", "nginx:latest")

	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

	got := &servingv1.Service{}
	require.NoError(t, c.k8sClient.Get(context.Background(), client.ObjectKey{Name: "myapp-proj-dev", Namespace: AppNamespace}, got))
	assert.Equal(t, "myapp", got.Labels[labelAppName])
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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	ksvc := &servingv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "myapp-proj-dev", Namespace: AppNamespace}}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(ksvc, pod).Build()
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
			ch := c.Subscribe("myapp")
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
	ch := c.Subscribe("myapp")
	defer c.Unsubscribe("myapp", ch)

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
	ch := c.Subscribe("app1")
	defer c.Unsubscribe("app1", ch)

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
	ch := c.Subscribe("myapp")
	c.Unsubscribe("myapp", ch)

	_, ok := <-ch
	assert.False(t, ok, "channel should be closed after Unsubscribe")
}

func TestSubscribe_MultipleSubscribers(t *testing.T) {
	c := testClient(t)
	ch1 := c.Subscribe("myapp")
	ch2 := c.Subscribe("myapp")
	defer c.Unsubscribe("myapp", ch1)
	defer c.Unsubscribe("myapp", ch2)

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

	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))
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
			require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	app := appleSiliconApp()
	require.NoError(t, c.Deploy(context.Background(), app, app.Spec))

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
	require.NoError(t, c.Deploy(context.Background(), updated, updated.Spec))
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
	app := appleSiliconApp()
	err := c.Deploy(context.Background(), app, app.Spec)
	require.Error(t, err)
	assert.True(t, stdErrors.IsCausedBy(err, pluginserrors.AppleSiliconNotAvailable))
	assert.Contains(t, err.Error(), "requires an Apple Silicon devbox")
}
