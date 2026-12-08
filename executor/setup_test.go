package executor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
)

func TestWatchPodTemplatesPopulatesDefaultStore(t *testing.T) {
	flytek8s.DefaultPodTemplateStore = flytek8s.NewPodTemplateStore()
	podTemplate := &v1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "flyte-template", Namespace: "flyte"},
		Template: v1.PodTemplateSpec{
			Spec: v1.PodSpec{Containers: []v1.Container{{Name: "default", Image: "img"}}},
		},
	}
	client := fake.NewSimpleClientset(podTemplate)
	informerFactory := informers.NewSharedInformerFactory(client, 0)

	require.NoError(t, watchPodTemplates(informerFactory, "flyte"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	informerFactory.Start(ctx.Done())
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informerFactory.Core().V1().PodTemplates().Informer().HasSynced), "podtemplate informer cache never synced")

	// direct hit in the pod's namespace
	assert.NotNil(t, flytek8s.DefaultPodTemplateStore.LoadOrDefault("flyte", "flyte-template"))
	// fallback to the default namespace for pods running elsewhere
	assert.NotNil(t, flytek8s.DefaultPodTemplateStore.LoadOrDefault("other-ns", "flyte-template"))
	assert.Nil(t, flytek8s.DefaultPodTemplateStore.LoadOrDefault("flyte", "missing"))
}

// startRecordingCache records whether it was started.
type startRecordingCache struct {
	ctrlcache.Cache
	started bool
}

func (c *startRecordingCache) Start(context.Context) error {
	c.started = true
	return nil
}

// The Event cache must not be one of the caches the manager waits for before it starts
// leader election, so it runs as a runnable that needs no leader election and does not
// expose its cache.
func TestBackgroundCacheDoesNotGateLeaderElection(t *testing.T) {
	inner := &startRecordingCache{}
	var runnable manager.Runnable = backgroundCache{cache: inner}

	_, exposesCache := runnable.(interface{ GetCache() ctrlcache.Cache })
	assert.False(t, exposesCache, "the manager waits for runnables that expose a cache to sync")

	leaderElectionRunnable, ok := runnable.(manager.LeaderElectionRunnable)
	require.True(t, ok, "runnables that don't say otherwise wait for leader election")
	assert.False(t, leaderElectionRunnable.NeedLeaderElection())

	require.NoError(t, runnable.Start(context.Background()))
	assert.True(t, inner.started)
}
