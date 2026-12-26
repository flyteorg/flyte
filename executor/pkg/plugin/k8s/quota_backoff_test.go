package k8s

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginsCoreMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	k8sMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s/mocks"
	config2 "github.com/flyteorg/flyte/v2/flytestdlib/config"
)

func quotaRejection(msg string) error {
	return k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("%s", msg))
}

func memoryRejection(requested string) error {
	return quotaRejection(fmt.Sprintf("exceeded quota: tasks, requested: requests.memory=%s, used: requests.memory=9Gi, limited: requests.memory=10Gi", requested))
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestQuotaBackoff(baseDelay, maxDelay time.Duration) (*QuotaBackoff, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	b := NewQuotaBackoff()
	b.now = clock.Now
	b.config = func() config.QuotaBackoffConfig {
		return config.QuotaBackoffConfig{
			BaseDelay: config2.Duration{Duration: baseDelay},
			MaxDelay:  config2.Duration{Duration: maxDelay},
		}
	}
	return b, clock
}

func memoryUsage(amount string) v1.ResourceList {
	return podQuotaUsage(memoryPod(amount))
}

func memoryPod(amount string) *v1.Pod {
	return &v1.Pod{Spec: v1.PodSpec{Containers: []v1.Container{{
		Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse(amount)}},
	}}}}
}

func TestQuotaBackoff_HoldsBackPodsAtOrAboveRejectedAmount(t *testing.T) {
	b, clock := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))

	tests := []struct {
		name      string
		namespace string
		usage     v1.ResourceList
		want      bool
	}{
		{name: "larger request", namespace: "ns", usage: memoryUsage("6Gi"), want: true},
		{name: "same request", namespace: "ns", usage: memoryUsage("4Gi"), want: true},
		{name: "smaller request", namespace: "ns", usage: memoryUsage("512Mi"), want: false},
		{name: "other namespace", namespace: "other", usage: memoryUsage("6Gi"), want: false},
		{name: "resource not exceeded", namespace: "ns", usage: v1.ResourceList{v1.ResourceCPU: resource.MustParse("8")}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, held := b.holdBack(tt.namespace, tt.usage)
			assert.Equal(t, tt.want, held)
			if tt.want {
				assert.Equal(t, "exceeded quota: tasks (requests.memory)", reason)
			}
		})
	}

	clock.Advance(2 * time.Second)
	_, held := b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held, "the backoff ends after its delay")
}

func TestQuotaBackoff_DoesNotHoldBackPodsOverHardLimit(t *testing.T) {
	b, _ := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))

	_, held := b.holdBack("ns", memoryUsage("12Gi"))
	assert.False(t, held, "a pod over the 10Gi hard limit can never fit and must fail fast")
	_, held = b.holdBack("ns", memoryUsage("10Gi"))
	assert.True(t, held, "a pod at the hard limit may still fit once usage drops")
}

func TestQuotaBackoff_DelayDoublesUpToMax(t *testing.T) {
	b, clock := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	var delays []time.Duration
	for range 6 {
		b.rejected("ns", memoryRejection("4Gi"))
		delays = append(delays, b.namespaces["ns"].until.Sub(clock.Now()))
		clock.Advance(delays[len(delays)-1])
	}
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 20 * time.Second, 20 * time.Second}, delays)
}

func TestQuotaBackoff_RejectionDuringBackoffLowersCeilingOnly(t *testing.T) {
	b, clock := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))
	until := b.namespaces["ns"].until
	clock.Advance(time.Second)

	// A smaller pod tried during the backoff and did not fit either.
	b.rejected("ns", memoryRejection("1Gi"))
	assert.Equal(t, until, b.namespaces["ns"].until, "the backoff keeps its end time")
	_, held := b.holdBack("ns", memoryUsage("1Gi"))
	assert.True(t, held)
	_, held = b.holdBack("ns", memoryUsage("512Mi"))
	assert.False(t, held)

	// A larger rejection does not raise the ceiling.
	b.rejected("ns", memoryRejection("8Gi"))
	_, held = b.holdBack("ns", memoryUsage("2Gi"))
	assert.True(t, held)
}

func TestQuotaBackoff_AdmittedClearsNamespace(t *testing.T) {
	b, clock := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))
	clock.Advance(2 * time.Second)
	b.rejected("ns", memoryRejection("4Gi"))
	b.admitted("ns")

	_, held := b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held)

	b.rejected("ns", memoryRejection("4Gi"))
	assert.Equal(t, 2*time.Second, b.namespaces["ns"].until.Sub(clock.Now()), "the delay starts over")
}

func TestQuotaBackoff_StaleStateExpires(t *testing.T) {
	b, clock := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))
	clock.Advance(2 * time.Second)
	b.rejected("ns", memoryRejection("2Gi"))

	// Within max delay of the end, the state still counts.
	clock.Advance(4*time.Second + 20*time.Second)
	b.rejected("ns", memoryRejection("8Gi"))
	assert.Equal(t, 8*time.Second, b.namespaces["ns"].until.Sub(clock.Now()), "the delay keeps doubling")

	// Long after the backoff ended, quota pressure starts over.
	clock.Advance(8*time.Second + 21*time.Second)
	_, held := b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held)
	assert.NotContains(t, b.namespaces, "ns", "idle namespaces are dropped")

	b.rejected("ns", memoryRejection("8Gi"))
	assert.Equal(t, 2*time.Second, b.namespaces["ns"].until.Sub(clock.Now()), "the delay starts over")
	_, held = b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held, "the old 2Gi ceiling is gone")
}

func TestQuotaBackoff_ZeroBaseDelayDisables(t *testing.T) {
	b, _ := newTestQuotaBackoff(0, 20*time.Second)

	b.rejected("ns", memoryRejection("4Gi"))
	_, held := b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held)
	assert.Empty(t, b.namespaces)
}

func TestQuotaBackoff_PodCountQuotaHoldsBackEveryPod(t *testing.T) {
	b, _ := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", quotaRejection("exceeded quota: tasks, requested: pods=1, used: pods=10, limited: pods=10"))
	_, held := b.holdBack("ns", memoryUsage("1Mi"))
	assert.True(t, held)
}

func TestQuotaBackoff_MalformedRejectionBacksOffWithoutHoldingBack(t *testing.T) {
	b, _ := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	b.rejected("ns", quotaRejection("exceeded quota: tasks, requested: requests.memory=lots, used: requests.memory=9Gi, limited: requests.memory=10Gi"))
	_, held := b.holdBack("ns", memoryUsage("6Gi"))
	assert.False(t, held)
}

func TestPodQuotaUsage(t *testing.T) {
	pod := &v1.Pod{Spec: v1.PodSpec{
		InitContainers: []v1.Container{
			{
				// A regular init container runs alone, before the sidecar starts.
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3")}},
			},
			{
				RestartPolicy: ptr.To(v1.ContainerRestartPolicyAlways),
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("500m"), v1.ResourceMemory: resource.MustParse("256Mi")},
				},
			},
		},
		Containers: []v1.Container{
			{
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
				},
			},
			{
				// No request: the API server defaults it to the limit.
				Resources: v1.ResourceRequirements{Limits: v1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			},
		},
		Overhead: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")},
	}}

	usage := podQuotaUsage(pod)

	want := map[v1.ResourceName]string{
		"pods":                    "1",
		"count/pods":              "1",
		"cpu":                     "3",
		"requests.cpu":            "3",
		"memory":                  "1344Mi",
		"requests.memory":         "1344Mi",
		"requests.nvidia.com/gpu": "1",
		"nvidia.com/gpu":          "1",
		"limits.cpu":              "2",
		"limits.memory":           "2112Mi",
		"limits.nvidia.com/gpu":   "1",
	}
	require.Len(t, usage, len(want))
	for name, amount := range want {
		got, found := usage[name]
		require.True(t, found, name)
		assert.Zero(t, got.Cmp(resource.MustParse(amount)), "%s: got %s, want %s", name, got.String(), amount)
	}
}

// TestLaunchResource_QuotaBackoff walks the example from the backoff proposal: with 9Gi of a
// 10Gi memory quota used, A (4Gi) is rejected, B (6Gi) waits without an API call, and
// C (512Mi) still gets created, which ends the backoff.
func TestLaunchResource_QuotaBackoff(t *testing.T) {
	backoff, _ := newTestQuotaBackoff(2*time.Second, 20*time.Second)

	var creates []string
	fakeClient := fake.NewClientBuilder().
		WithScheme(k8sscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				creates = append(creates, o.GetName())
				memory := o.(*v1.Pod).Spec.Containers[0].Resources.Requests[v1.ResourceMemory]
				if memory.Cmp(resource.MustParse("1Gi")) > 0 {
					return memoryRejection(memory.String())
				}
				return c.Create(ctx, o, opts...)
			},
		}).
		Build()
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	launch := func(name, memory string) pluginsCore.PhaseInfo {
		plugin := &k8sMocks.Plugin{}
		plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
		plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(memoryPod(memory), nil)
		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(name))
		tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

		pm := NewPluginManager("test", plugin, kubeClient, nil, WithQuotaBackoff(backoff))
		transition, err := pm.launchResource(context.Background(), tCtx)
		require.NoError(t, err)
		return transition.Info()
	}

	a := launch("a", "4Gi")
	assert.Equal(t, pluginsCore.PhaseWaitingForResources, a.Phase())

	b := launch("b", "6Gi")
	assert.Equal(t, pluginsCore.PhaseWaitingForResources, b.Phase())
	assert.Equal(t, a.Reason(), b.Reason())
	assert.Equal(t, []string{"a"}, creates, "b waits without calling the API server")

	big := launch("big", "12Gi")
	assert.Equal(t, pluginsCore.PhasePermanentFailure, big.Phase())
	assert.Equal(t, "QuotaRequestExceedsHardLimit", big.Err().GetCode())
	assert.Equal(t, []string{"a", "big"}, creates, "a pod over the hard limit is not held back")

	c := launch("c", "512Mi")
	assert.Equal(t, pluginsCore.PhaseQueued, c.Phase())
	assert.Equal(t, []string{"a", "big", "c"}, creates)

	b = launch("b", "6Gi")
	assert.Equal(t, pluginsCore.PhaseWaitingForResources, b.Phase())
	assert.Equal(t, []string{"a", "big", "c", "b"}, creates, "c's admission ended the backoff")
}

// TestLaunchResource_QuotaBackoffSkipsNonPods checks that custom resources are created as
// before: their quota usage can't be read off the spec.
func TestLaunchResource_QuotaBackoffSkipsNonPods(t *testing.T) {
	backoff, _ := newTestQuotaBackoff(2*time.Second, 20*time.Second)
	backoff.rejected("ns", quotaRejection("exceeded quota: tasks, requested: pods=1, used: pods=10, limited: pods=10"))

	creates := 0
	fakeClient := fake.NewClientBuilder().
		WithScheme(k8sscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				creates++
				return nil
			},
		}).
		Build()
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.ConfigMap{}, nil)
	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("cr"))
	tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

	pm := NewPluginManager("test", plugin, kubeClient, nil, WithQuotaBackoff(backoff))
	transition, err := pm.launchResource(context.Background(), tCtx)
	require.NoError(t, err)
	assert.Equal(t, pluginsCore.PhaseQueued, transition.Info().Phase())
	assert.Equal(t, 1, creates)
	_, held := backoff.holdBack("ns", memoryUsage("1Mi"))
	assert.True(t, held, "a custom resource create leaves the pod backoff alone")
}
