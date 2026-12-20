package service

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"knative.dev/serving/pkg/apis/serving"

	appk8s "github.com/flyteorg/flyte/v2/app/internal/k8s"
	flyteapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
)

func streamerTestPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "flyte", Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
}

func TestK8sAppLogStreamer_TailLogs_RejectsPodOfAnotherApp(t *testing.T) {
	appID := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	otherApp := &flyteapp.Identifier{Project: "other", Domain: "dev", Name: "secretapp"}

	tests := []struct {
		name   string
		labels map[string]string
	}{
		{name: "pod of another app", labels: map[string]string{serving.ServiceLabelKey: appk8s.KServiceName(otherApp)}},
		{name: "non-app pod", labels: map[string]string{"flyte.org/task": "t"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &K8sAppLogStreamer{
				clientset: fake.NewSimpleClientset(streamerTestPod("victim-pod", tt.labels)),
				namespace: "flyte",
			}
			sent := 0
			err := s.TailLogs(context.Background(),
				&flyteapp.ReplicaIdentifier{AppId: appID, Name: "victim-pod"},
				func(*flyteapp.LogLines) error { sent++; return nil })
			require.Error(t, err)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
			assert.Zero(t, sent)
		})
	}
}

func TestK8sAppLogStreamer_TailLogs_OwnReplica(t *testing.T) {
	appID := &flyteapp.Identifier{Project: "proj", Domain: "dev", Name: "myapp"}
	s := &K8sAppLogStreamer{
		clientset: fake.NewSimpleClientset(streamerTestPod("myapp-pod",
			map[string]string{serving.ServiceLabelKey: appk8s.KServiceName(appID)})),
		namespace: "flyte",
	}
	err := s.TailLogs(context.Background(),
		&flyteapp.ReplicaIdentifier{AppId: appID, Name: "myapp-pod"},
		func(*flyteapp.LogLines) error { return nil })
	require.NoError(t, err)
}
