package executor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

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

func TestNewCacheWithoutTimeoutKeepsCallerConfig(t *testing.T) {
	cfg := &rest.Config{Host: "https://127.0.0.1:6443", Timeout: 30 * time.Second}

	c, err := newCacheWithoutTimeout(cfg, ctrlcache.Options{Scheme: clientgoscheme.Scheme})
	assert.NoError(t, err)
	assert.NotNil(t, c)
	assert.Equal(t, 30*time.Second, cfg.Timeout, "the manager's config must keep its timeout")
}

func TestManagerCacheTrimsEvents(t *testing.T) {
	for obj, opts := range managerCacheOptions().ByObject {
		if _, ok := obj.(*eventsv1.Event); !ok {
			continue
		}
		require.NotNil(t, opts.Transform)
		out, err := opts.Transform(&eventsv1.Event{
			ObjectMeta: metav1.ObjectMeta{ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}}},
		})
		require.NoError(t, err)
		assert.Empty(t, out.(*eventsv1.Event).ManagedFields)
		return
	}
	t.Fatal("the manager's cache has no entry for Events, so it holds every full Event in the cluster")
}
