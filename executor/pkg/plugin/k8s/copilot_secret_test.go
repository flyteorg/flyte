package k8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pluginsCoreMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	k8sMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s/mocks"
)

const copilotTestSecret = "flyte-copilot-storage-config"

func projectedSecretVolume(name string) v1.Volume {
	return v1.Volume{Name: "copilot", VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{
		Sources: []v1.VolumeProjection{{Secret: &v1.SecretProjection{LocalObjectReference: v1.LocalObjectReference{Name: name}}}},
	}}}
}

func TestMountsSecret(t *testing.T) {
	secretVolume := v1.Volume{Name: "s", VolumeSource: v1.VolumeSource{Secret: &v1.SecretVolumeSource{SecretName: copilotTestSecret}}}
	job := &batchv1.Job{Spec: batchv1.JobSpec{Template: v1.PodTemplateSpec{
		Spec: v1.PodSpec{Volumes: []v1.Volume{projectedSecretVolume(copilotTestSecret)}},
	}}}

	tests := []struct {
		name string
		obj  client.Object
		want bool
	}{
		{"projected volume", &v1.Pod{Spec: v1.PodSpec{Volumes: []v1.Volume{projectedSecretVolume(copilotTestSecret)}}}, true},
		{"secret volume", &v1.Pod{Spec: v1.PodSpec{Volumes: []v1.Volume{secretVolume}}}, true},
		{"pod template of a custom resource", job, true},
		{"another secret", &v1.Pod{Spec: v1.PodSpec{Volumes: []v1.Volume{projectedSecretVolume("other")}}}, false},
		{"no volumes", &v1.Pod{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mountsSecret(tt.obj, copilotTestSecret)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLaunchResource_CopiesCopilotStorageSecret(t *testing.T) {
	ctx := context.Background()
	previous := config.GetK8sPluginConfig()
	cfg := *previous
	cfg.CoPilot.StorageConfigSecretName = copilotTestSecret
	require.NoError(t, config.SetK8sPluginConfig(&cfg))
	t.Cleanup(func() { require.NoError(t, config.SetK8sPluginConfig(previous)) })

	source := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: copilotTestSecret, Namespace: "flyte"},
		Data:       map[string][]byte{"storage.yaml": []byte("stow: {}"), "more.yaml": []byte("x: 1")},
	}
	copilotPod := func() *v1.Pod {
		return &v1.Pod{Spec: v1.PodSpec{Volumes: []v1.Volume{projectedSecretVolume(copilotTestSecret)}}}
	}

	tests := []struct {
		name            string
		pod             *v1.Pod
		secretNamespace string
		wantCopy        bool
	}{
		{"copies the whole Secret to the namespace of a pod that mounts it", copilotPod(), "flyte", true},
		{"skips a pod without the co-pilot Secret volume", &v1.Pod{}, "flyte", false},
		{"not for a pod in the Secret's own namespace", copilotPod(), "ns", false},
		{"not when the Secret's namespace is not configured", copilotPod(), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(source.DeepCopy()).Build()
			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)
			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
			plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(tt.pod, nil)
			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("task-pod"))
			tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))
			var opts []PluginManagerOption
			if tt.secretNamespace != "" {
				opts = append(opts, WithSecretNamespace(tt.secretNamespace))
			}

			_, err := NewPluginManager("test", plugin, kubeClient, nil, opts...).launchResource(ctx, tCtx)
			require.NoError(t, err)
			require.NoError(t, fakeClient.Get(ctx, k8stypes.NamespacedName{Name: "task-pod", Namespace: "ns"}, &v1.Pod{}))

			secretCopy := &v1.Secret{}
			err = fakeClient.Get(ctx, k8stypes.NamespacedName{Name: copilotTestSecret, Namespace: "ns"}, secretCopy)
			if !tt.wantCopy {
				assert.True(t, k8serrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, source.Data, secretCopy.Data)
		})
	}
}
