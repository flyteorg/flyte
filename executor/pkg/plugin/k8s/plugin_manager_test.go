package k8s

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	"k8s.io/apimachinery/pkg/labels"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginsCoreMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/encoding"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/gpufault"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io"
	ioMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	k8sMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s/mocks"
	stdErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	storageMocks "github.com/flyteorg/flyte/v2/flytestdlib/storage/mocks"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func TestAddObjectMetadata_GeneratedNameMaxLength(t *testing.T) {
	longName := "a-very-long-task-execution-generated-name-that-exceeds-the-limit-12345"

	t.Run("nil GeneratedNameMaxLength preserves generated name", func(t *testing.T) {
		mockPlugin := k8sMocks.NewPlugin(t)
		mockPlugin.EXPECT().GetProperties().Return(k8s.PluginProperties{
			GeneratedNameMaxLength: nil,
		})

		pm := NewPluginManager("test-plugin", mockPlugin, nil, nil)

		taskMetadata := &pluginsCoreMock.TaskExecutionMetadata{}
		taskMetadata.EXPECT().GetNamespace().Return("test-ns")
		taskMetadata.EXPECT().GetAnnotations().Return(nil)
		taskMetadata.EXPECT().GetLabels().Return(nil)
		taskMetadata.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})

		tID := &pluginsCoreMock.TaskExecutionID{}
		tID.EXPECT().GetGeneratedName().Return(longName)
		taskMetadata.EXPECT().GetTaskExecutionID().Return(tID)

		pod := &v1.Pod{}
		pm.addObjectMetadata(taskMetadata, pod, &config.K8sPluginConfig{}, nil)

		assert.Equal(t, longName, pod.GetName())
		assert.Equal(t, "test-ns", pod.GetNamespace())
	})

	t.Run("GeneratedNameMaxLength set truncates long generated name", func(t *testing.T) {
		maxLength := 20
		mockPlugin := k8sMocks.NewPlugin(t)
		mockPlugin.EXPECT().GetProperties().Return(k8s.PluginProperties{
			GeneratedNameMaxLength: ptr.To(maxLength),
		})

		pm := NewPluginManager("test-plugin", mockPlugin, nil, nil)

		taskMetadata := &pluginsCoreMock.TaskExecutionMetadata{}
		taskMetadata.EXPECT().GetNamespace().Return("test-ns")
		taskMetadata.EXPECT().GetAnnotations().Return(nil)
		taskMetadata.EXPECT().GetLabels().Return(nil)
		taskMetadata.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})

		tID := &pluginsCoreMock.TaskExecutionID{}
		tID.EXPECT().GetGeneratedName().Return(longName)
		tID.EXPECT().GetGeneratedNameWith(0, maxLength).Return(encoding.FixedLengthUniqueID(longName, maxLength))
		taskMetadata.EXPECT().GetTaskExecutionID().Return(tID)

		pod := &v1.Pod{}
		pm.addObjectMetadata(taskMetadata, pod, &config.K8sPluginConfig{}, nil)

		expectedName, err := encoding.FixedLengthUniqueID(longName, maxLength)
		require.NoError(t, err)

		assert.Equal(t, expectedName, pod.GetName())
		assert.LessOrEqual(t, len(pod.GetName()), maxLength)
		assert.Equal(t, "test-ns", pod.GetNamespace())
	})

	t.Run("GeneratedNameMaxLength set with short name preserves name", func(t *testing.T) {
		maxLength := 50
		shortName := "short-name"
		mockPlugin := k8sMocks.NewPlugin(t)
		mockPlugin.EXPECT().GetProperties().Return(k8s.PluginProperties{
			GeneratedNameMaxLength: ptr.To(maxLength),
		})

		pm := NewPluginManager("test-plugin", mockPlugin, nil, nil)

		taskMetadata := &pluginsCoreMock.TaskExecutionMetadata{}
		taskMetadata.EXPECT().GetNamespace().Return("test-ns")
		taskMetadata.EXPECT().GetAnnotations().Return(nil)
		taskMetadata.EXPECT().GetLabels().Return(nil)
		taskMetadata.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})

		tID := &pluginsCoreMock.TaskExecutionID{}
		tID.EXPECT().GetGeneratedName().Return(shortName)
		tID.EXPECT().GetGeneratedNameWith(0, maxLength).Return(shortName, nil)
		taskMetadata.EXPECT().GetTaskExecutionID().Return(tID)

		pod := &v1.Pod{}
		pm.addObjectMetadata(taskMetadata, pod, &config.K8sPluginConfig{}, nil)

		assert.Equal(t, shortName, pod.GetName())
	})
}

// metadataMock builds a TaskExecutionMetadata sufficient for addObjectMetadata, returning the
// given generated name.
func metadataMock(generatedName string) *pluginsCoreMock.TaskExecutionMetadata {
	tID := &pluginsCoreMock.TaskExecutionID{}
	tID.EXPECT().GetGeneratedName().Return(generatedName).Maybe()

	meta := &pluginsCoreMock.TaskExecutionMetadata{}
	meta.EXPECT().GetTaskExecutionID().Return(tID).Maybe()
	meta.EXPECT().GetNamespace().Return("ns")
	meta.EXPECT().GetAnnotations().Return(nil)
	meta.EXPECT().GetLabels().Return(nil)
	meta.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})
	return meta
}

func taskReaderMock(taskTemplate *core.TaskTemplate) *pluginsCoreMock.TaskReader {
	reader := &pluginsCoreMock.TaskReader{}
	reader.EXPECT().Read(mock.Anything).Return(taskTemplate, nil)
	return reader
}

// TestGetResource_DoesNotReadTaskTemplate verifies that resolving the resource identity does not
// depend on the task template, so Abort and Finalize can still clean up when it cannot be read.
func TestGetResource_DoesNotReadTaskTemplate(t *testing.T) {
	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildIdentityResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

	// No TaskReader expectation: reading the template would panic the mock.
	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))

	pm := NewPluginManager("test", plugin, nil, nil)

	o, err := pm.getResource(context.Background(), tCtx)
	assert.NoError(t, err)
	assert.Equal(t, "name", o.GetName())
	assert.Equal(t, "ns", o.GetNamespace())
}

// TestLaunchResource_InvalidCreateFastFails verifies that a deterministic admission/validation
// rejection (e.g. a derived name exceeding k8s length limits) fast-fails instead of looping via
// UnknownTransition and leaving the execution stuck RUNNING.
func TestLaunchResource_InvalidCreateFastFails(t *testing.T) {
	invalidErr := k8serrors.NewInvalid(
		schema.GroupKind{Kind: "JobSet"}, "too-long-name",
		field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), "x", "must be no more than 63 characters")},
	)
	fakeClient := fake.NewClientBuilder().
		WithScheme(k8sscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return invalidErr
			},
		}).
		Build()

	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("too-long-name"))
	tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

	pm := NewPluginManager("test", plugin, kubeClient, nil)

	transition, err := pm.launchResource(context.Background(), tCtx)
	assert.NoError(t, err)
	assert.Equal(t, pluginsCore.PhasePermanentFailure, transition.Info().Phase())
	assert.Equal(t, "InvalidResource", transition.Info().Err().GetCode())
}

// A validating admission webhook rejecting the pod spec surfaces as HTTP 400, which is neither
// Forbidden nor Invalid: without its own branch it reaches the catch-all and the executor keeps
// retrying a request that can never succeed.
func TestLaunchResourceErrors(t *testing.T) {
	tests := []struct {
		name      string
		createErr error
		wantPhase pluginsCore.Phase
		wantCode  string
		wantErr   bool
	}{
		{
			name:      "webhook 400 fails",
			createErr: k8serrors.NewBadRequest(`admission webhook "validate.example.com" denied the request: spec.containers[0].image is required`),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "BadRequest",
		},
		{
			// A rejection can also arrive with no reason set and a bare 400; IsBadRequest
			// falls back to the status code for that shape.
			name: "bare 400 fails",
			createErr: &k8serrors.StatusError{ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    http.StatusBadRequest,
				Message: "the server rejected our request",
			}},
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "BadRequest",
		},
		{
			name: "invalid fails",
			createErr: k8serrors.NewInvalid(
				schema.GroupKind{Kind: "Pod"}, "name",
				field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), "x", "must be no more than 63 characters")},
			),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "InvalidResource",
		},
		{
			name:      "quota exhaustion waits",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.memory=3Gi, used: requests.memory=14Gi, limited: requests.memory=16Gi")),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "request above hard memory quota fails immediately",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.memory=20Gi, used: requests.memory=0, limited: requests.memory=16Gi")),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "QuotaRequestExceedsHardLimit",
		},
		{
			name:      "limit above hard memory quota fails immediately",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: limits.memory=40Gi, used: limits.memory=0, limited: limits.memory=32Gi")),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "QuotaRequestExceedsHardLimit",
		},
		{
			name:      "request equal to hard quota waits behind existing usage",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.memory=16Gi, used: requests.memory=1Gi, limited: requests.memory=16Gi")),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "request above hard CPU quota fails immediately",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.cpu=17, used: requests.cpu=0, limited: requests.cpu=16")),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "QuotaRequestExceedsHardLimit",
		},
		{
			name:      "request against zero GPU quota fails immediately",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.nvidia.com/gpu=1, used: requests.nvidia.com/gpu=0, limited: requests.nvidia.com/gpu=0")),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "QuotaRequestExceedsHardLimit",
		},
		{
			name:      "successful admission queues the task",
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "permission denial still fails",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("User executor cannot create resource pods in namespace ns")),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "RuntimeFailure",
		},
		{
			name:      "wrapped quota exhaustion waits",
			createErr: fmt.Errorf("create: %w", k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: pods=1, used: pods=10, limited: pods=10"))),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "wrapped impossible quota request fails immediately",
			createErr: fmt.Errorf("create: %w", k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.cpu=17000m, used: requests.cpu=1, limited: requests.cpu=16"))),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  "QuotaRequestExceedsHardLimit",
		},
		{
			name:      "incomplete quota diagnostic still waits",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.memory=20Gi, limited: requests.memory=16Gi")),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "malformed quota quantity still waits",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("exceeded quota: tasks, requested: requests.memory=20Gi, used: requests.memory=0, limited: requests.memory=unknown")),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "webhook quota message still fails",
			createErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf(`admission webhook "validate.example.com" denied the request: exceeded quota: policy`)),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "RuntimeFailure",
		},
		{
			name:      "unknown retries",
			createErr: k8serrors.NewInternalError(fmt.Errorf("etcd unavailable")),
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(k8sscheme.Scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
						return tt.createErr
					},
				}).
				Build()

			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)

			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
			plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))
			tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

			pm := NewPluginManager("test", plugin, kubeClient, nil)

			transition, err := pm.launchResource(context.Background(), tCtx)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Equal(t, pluginsCore.UnknownTransition, transition)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantPhase, transition.Info().Phase())
			assert.Equal(t, tt.wantCode, transition.Info().Err().GetCode())
			if tt.wantCode != "" {
				assert.Equal(t, core.ExecutionError_USER, transition.Info().Err().GetKind())
				assert.Contains(t, transition.Info().Err().GetMessage(), tt.createErr.Error())
			} else {
				assert.Nil(t, transition.Info().Err())
			}
			if tt.wantPhase == pluginsCore.PhaseWaitingForResources {
				assert.True(t, strings.HasPrefix(transition.Info().Reason(), quotaWaitReasonPrefix+"tasks"))
				assert.NotContains(t, transition.Info().Reason(), "used:")
				assert.Equal(t, pluginsCore.ReasonCodeNamespaceQuota, transition.Info().ReasonCode())
			}
		})
	}
}

func TestQuotaWaitReason(t *testing.T) {
	forbidden := func(msg string) error {
		return k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name", fmt.Errorf("%s", msg))
	}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "names quota and exceeded resources",
			err:  forbidden("exceeded quota: tasks, requested: requests.memory=3Gi,requests.cpu=1, used: requests.memory=14Gi,requests.cpu=15, limited: requests.memory=16Gi,requests.cpu=16"),
			want: "exceeded quota: tasks (requests.cpu,requests.memory)",
		},
		{
			name: "missing limited keeps quota name",
			err:  forbidden("exceeded quota: tasks, requested: requests.memory=3Gi"),
			want: "exceeded quota: tasks",
		},
		{
			name: "wrapped",
			err:  fmt.Errorf("create: %w", forbidden("exceeded quota: tasks, requested: pods=1, used: pods=10, limited: pods=10")),
			want: "exceeded quota: tasks (pods)",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, quotaWaitReason(test.err))
		})
	}

	a := forbidden("exceeded quota: tasks, requested: requests.memory=3Gi, used: requests.memory=14Gi, limited: requests.memory=16Gi")
	b := forbidden("exceeded quota: tasks, requested: requests.memory=3Gi, used: requests.memory=15Gi, limited: requests.memory=16Gi")
	assert.Equal(t, quotaWaitReason(a), quotaWaitReason(b))
}

func TestQuotaRequestExceedsHardLimit(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		limited   string
		want      bool
	}{
		{name: "memory unit conversion", requested: "requests.memory=2048Mi", limited: "requests.memory=1Gi", want: true},
		{name: "equivalent memory units", requested: "requests.memory=1024Mi", limited: "requests.memory=1Gi"},
		{name: "CPU millicores", requested: "requests.cpu=17000m", limited: "requests.cpu=16", want: true},
		{name: "equivalent CPU units", requested: "requests.cpu=1000m", limited: "requests.cpu=1"},
		{name: "CPU limit", requested: "limits.cpu=33", limited: "limits.cpu=32", want: true},
		{name: "zero pod quota", requested: "pods=1", limited: "pods=0", want: true},
		{name: "mixed resources", requested: "requests.cpu=1,requests.memory=20Gi", limited: "requests.memory=16Gi,requests.cpu=16", want: true},
		{name: "different resource names", requested: "requests.memory=20Gi", limited: "limits.memory=16Gi"},
		{name: "malformed request", requested: "requests.memory=invalid", limited: "requests.memory=16Gi"},
		{name: "malformed limit", requested: "requests.memory=20Gi", limited: "requests.memory=invalid"},
		{name: "empty request", limited: "requests.memory=16Gi"},
		{name: "empty limit", requested: "requests.memory=20Gi"},
		{name: "negative limit", requested: "requests.memory=20Gi", limited: "requests.memory=-1Gi"},
		{name: "duplicate limit", requested: "requests.memory=20Gi", limited: "requests.memory=16Gi,requests.memory=32Gi"},
		{name: "duplicate request", requested: "requests.memory=20Gi,requests.memory=1Gi", limited: "requests.memory=16Gi"},
		{name: "partially malformed request", requested: "requests.memory=20Gi,requests.cpu=bad", limited: "requests.memory=16Gi,requests.cpu=16"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name",
				fmt.Errorf("exceeded quota: tasks, requested: %s, used: requests.memory=0, limited: %s", test.requested, test.limited))
			assert.Equal(t, test.want, quotaRequestExceedsHardLimit(err))
		})
	}
}

// A launch that finds a resource already under its name adopts it only when that resource is
// alive: after a system retry the previous incarnation can still be draining its grace period
// under the same name, and adopting it would rediscover its deletion next round and retry again,
// once per reconcile, until it is finally gone.
func TestLaunchResource_AlreadyExists(t *testing.T) {
	now := metav1.Now()
	longAgo := metav1.NewTime(time.Now().Add(-time.Hour))
	tests := []struct {
		name     string
		existing *v1.Pod
		// getErr fails the read that follows the AlreadyExists.
		getErr    error
		wantPhase pluginsCore.Phase
		wantCode  string
		// wantReasonCode is the typed reason a waiting phase carries; a phase that is not a wait has none.
		wantReasonCode pluginsCore.ReasonCode
	}{
		{
			name:      "a live resource is adopted",
			existing:  &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "name", Namespace: "ns"}},
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name: "a draining resource is waited out",
			existing: &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name:              "name",
				Namespace:         "ns",
				DeletionTimestamp: &now,
				Finalizers:        []string{"flyte/flytek8s"},
			}},
			wantPhase:      pluginsCore.PhaseWaitingForResources,
			wantReasonCode: pluginsCore.ReasonCodePreviousResourceTerminating,
		},
		{
			// Nothing was seen draining, so the wait is not blamed on a terminating
			// resource: the next round reads again.
			name:      "a resource that cannot be read is retried without a reason code",
			existing:  &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "name", Namespace: "ns"}},
			getErr:    k8serrors.NewServiceUnavailable("apiserver is unavailable"),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			name:      "a resource gone by the time it is read is retried without a reason code",
			existing:  &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "name", Namespace: "ns"}},
			getErr:    k8serrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "name"),
			wantPhase: pluginsCore.PhaseWaitingForResources,
		},
		{
			// Stuck terminating well past its grace period, the resource may never free the
			// name: the launch fails into the system-retry budget rather than waiting forever.
			name: "a resource stuck terminating fails the launch",
			existing: &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name:              "name",
				Namespace:         "ns",
				DeletionTimestamp: &longAgo,
				Finalizers:        []string{"flyte/flytek8s"},
			}},
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  codePreviousResourceStuckTerminating,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(k8sscheme.Scheme).
				WithObjects(tt.existing).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tt.getErr != nil {
							return tt.getErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()

			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)

			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
			plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))
			tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

			pm := NewPluginManager("test", plugin, kubeClient, nil)

			transition, err := pm.launchResource(context.Background(), tCtx)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantPhase, transition.Info().Phase())
			assert.Equal(t, tt.wantCode, transition.Info().Err().GetCode())
			assert.Equal(t, tt.wantReasonCode, transition.Info().ReasonCode())
			if tt.wantCode != "" {
				assert.Equal(t, core.ExecutionError_SYSTEM, transition.Info().Err().GetKind())
			}
		})
	}
}

func TestStuckTerminating(t *testing.T) {
	deletedAt := func(ago time.Duration) client.Object {
		ts := metav1.NewTime(time.Now().Add(-ago))
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &ts}}
	}

	_, stuck := stuckTerminating(deletedAt(10*time.Minute), 5*time.Minute)
	assert.True(t, stuck, "terminating past the grace period")

	_, stuck = stuckTerminating(deletedAt(time.Minute), 5*time.Minute)
	assert.False(t, stuck, "still within the grace period")

	_, stuck = stuckTerminating(deletedAt(-time.Minute), 5*time.Minute)
	assert.False(t, stuck, "deletion grace period not yet over")

	_, stuck = stuckTerminating(deletedAt(time.Hour), 0)
	assert.False(t, stuck, "a zero grace period waits indefinitely")

	_, stuck = stuckTerminating(&v1.Pod{}, 5*time.Minute)
	assert.False(t, stuck, "an unread resource carries no deletion timestamp")
}

// While the previous resource drains, Handle leaves the plugin at NotStarted, so the next round
// launches again rather than checking on a resource that is not this attempt's and finding it
// deleted once more.
func TestHandle_WaitsForPreviousResourceToDrain(t *testing.T) {
	now := metav1.Now()
	draining := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:              "name",
		Namespace:         "ns",
		DeletionTimestamp: &now,
		Finalizers:        []string{"flyte/flytek8s"},
	}}
	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(draining).Build()
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	// Zero state: the plugin has not started this incarnation, as after a system retry.
	stateReader := &pluginsCoreMock.PluginStateReader{}
	stateReader.EXPECT().Get(mock.Anything).Return(uint8(pluginStateVersion), nil)
	var written PluginState
	stateWriter := &pluginsCoreMock.PluginStateWriter{}
	stateWriter.EXPECT().Put(uint8(pluginStateVersion), mock.Anything).Run(func(_ uint8, v interface{}) {
		written = *(v.(*PluginState))
	}).Return(nil)

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().PluginStateReader().Return(stateReader)
	tCtx.EXPECT().PluginStateWriter().Return(stateWriter)
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))
	tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

	pm := NewPluginManager("test", plugin, kubeClient, nil)

	transition, err := pm.Handle(context.Background(), tCtx)
	assert.NoError(t, err)
	assert.Equal(t, pluginsCore.PhaseWaitingForResources, transition.Info().Phase())
	assert.Equal(t, PluginPhaseNotStarted, written.Phase)
	assert.Equal(t, pluginsCore.PhaseWaitingForResources, written.K8sPluginState.Phase)
}

func TestHandle_QuotaWaitAdmitsOnLaterRound(t *testing.T) {
	quotaErr := k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "name",
		fmt.Errorf("exceeded quota: tasks, requested: requests.memory=3Gi, used: requests.memory=14Gi, limited: requests.memory=16Gi"))
	createCalls := 0
	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, underlying client.WithWatch, resource client.Object, options ...client.CreateOption) error {
				createCalls++
				if createCalls <= 2 {
					return quotaErr
				}
				return underlying.Create(ctx, resource, options...)
			},
		}).Build()
	kubeClient := pluginsCoreMock.NewKubeClient(t)
	kubeClient.EXPECT().GetClient().Return(fakeClient)
	plugin := k8sMocks.NewPlugin(t)
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)

	var stateBytes []byte
	stateReader := pluginsCoreMock.NewPluginStateReader(t)
	stateReader.EXPECT().Get(mock.Anything).RunAndReturn(func(destination interface{}) (uint8, error) {
		if len(stateBytes) == 0 {
			return 0, nil
		}
		return pluginStateVersion, gob.NewDecoder(bytes.NewReader(stateBytes)).Decode(destination)
	})
	stateWriter := pluginsCoreMock.NewPluginStateWriter(t)
	stateWriter.EXPECT().Put(uint8(pluginStateVersion), mock.Anything).RunAndReturn(func(_ uint8, value interface{}) error {
		var encoded bytes.Buffer
		if err := gob.NewEncoder(&encoded).Encode(value); err != nil {
			return err
		}
		stateBytes = encoded.Bytes()
		return nil
	})
	tCtx := pluginsCoreMock.NewTaskExecutionContext(t)
	tCtx.EXPECT().PluginStateReader().Return(stateReader)
	tCtx.EXPECT().PluginStateWriter().Return(stateWriter)
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))
	tCtx.EXPECT().TaskReader().Return(taskReaderMock(nil))

	for round := 0; round < 3; round++ {
		manager := NewPluginManager("test", plugin, kubeClient, nil)
		transition, err := manager.Handle(context.Background(), tCtx)
		require.NoError(t, err)
		require.Nil(t, transition.Info().Err())
		var persisted PluginState
		require.NoError(t, gob.NewDecoder(bytes.NewReader(stateBytes)).Decode(&persisted))
		if round < 2 {
			assert.Equal(t, pluginsCore.PhaseWaitingForResources, transition.Info().Phase())
			assert.Equal(t, PluginPhaseNotStarted, persisted.Phase)
			assert.Equal(t, pluginsCore.PhaseWaitingForResources, persisted.K8sPluginState.Phase)
			assert.Contains(t, persisted.K8sPluginState.Reason, "exceeded quota: tasks")
			err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "name"}, &v1.Pod{})
			assert.True(t, k8serrors.IsNotFound(err))
		} else {
			assert.Equal(t, pluginsCore.PhaseQueued, transition.Info().Phase())
			assert.Equal(t, PluginPhaseStarted, persisted.Phase)
			require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "name"}, &v1.Pod{}))
		}
	}
	assert.Equal(t, 3, createCalls)
}

func TestAbort_QuotaWaitWithoutPod(t *testing.T) {
	deleteCalls := 0
	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, underlying client.WithWatch, resource client.Object, options ...client.DeleteOption) error {
				deleteCalls++
				return underlying.Delete(ctx, resource, options...)
			},
		}).Build()
	kubeClient := pluginsCoreMock.NewKubeClient(t)
	kubeClient.EXPECT().GetClient().Return(fakeClient)
	plugin := k8sMocks.NewPlugin(t)
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	plugin.EXPECT().BuildIdentityResource(mock.Anything, mock.Anything).Return(&v1.Pod{}, nil)
	tCtx := pluginsCoreMock.NewTaskExecutionContext(t)
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("name"))

	require.NoError(t, NewPluginManager("test", plugin, kubeClient, nil).Abort(context.Background(), tCtx))
	require.Equal(t, 1, deleteCalls)
}

func TestHandle_CorruptedPluginStateFailsPermanently(t *testing.T) {
	stateReader := &pluginsCoreMock.PluginStateReader{}
	// (0, err) matches PluginStateManager's contract: the version is zeroed on decode failure.
	stateReader.EXPECT().Get(mock.Anything).Return(uint8(0), fmt.Errorf("gob: decode failed"))

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().PluginStateReader().Return(stateReader)

	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})

	pm := NewPluginManager("test", plugin, &pluginsCoreMock.KubeClient{}, nil)

	transition, err := pm.Handle(context.Background(), tCtx)
	assert.NoError(t, err)
	assert.Equal(t, pluginsCore.PhasePermanentFailure, transition.Info().Phase())
	assert.Equal(t, string(errors.CorruptedPluginState), transition.Info().Err().GetCode())
	assert.Equal(t, core.ExecutionError_SYSTEM, transition.Info().Err().GetKind())
}

// fakeEventWatcher stands in for the informer-backed watcher and records the window it
// was asked for, so a test can assert that classification looks at the whole attempt.
type fakeEventWatcher struct {
	events            map[watchedObjectKey][]*eventInfo
	lastCreatedAfter  time.Time
	lastRecordedAfter time.Time
}

func (w *fakeEventWatcher) List(objectKey watchedObjectKey, createdAfter time.Time, recordedAfter time.Time) []*eventInfo {
	w.lastCreatedAfter = createdAfter
	w.lastRecordedAfter = recordedAfter
	return w.events[objectKey]
}

// testPodUID is the UID of the pod the fault events are recorded against, so that a test
// can hand classification an event that belongs to some other incarnation of the pod.
const testPodUID k8stypes.UID = "pod-uid"

// testNodeName is the node the pod ran on, and so the only node a fault event about it
// may be reported from.
const testNodeName = "ip-10-0-0-1"

// otherNodeName is a node the pod did not run on.
const otherNodeName = "ip-10-0-0-2"

// ordinaryReason is an event reason the GPU fault emitter never uses.
const ordinaryReason = "BackOff"

func gpuFaultEvent(code int, severity gpufault.Severity, createdAt time.Time) *eventInfo {
	return gpuFaultEventFor(code, severity, createdAt, createdAt, testPodUID)
}

func gpuFaultEventFor(
	code int,
	severity gpufault.Severity,
	createdAt time.Time,
	lastObservedAt time.Time,
	regardingUID k8stypes.UID,
) *eventInfo {
	message := gpufault.FormatEventMessage(
		gpufault.Fault{
			Kind:     gpufault.KindXid,
			Code:     code,
			Name:     gpufault.NameFor(gpufault.KindXid, code),
			Severity: severity,
			PCI:      "0000:3b:00.0",
		},
		gpufault.Attribution{NodeName: testNodeName, GPUUUID: "GPU-1234", GPUIndex: 0},
	)
	return &eventInfo{
		Message:         message,
		Reason:          "GPUXidError",
		CreatedAt:       createdAt,
		RecordedAt:      createdAt,
		FirstObservedAt: createdAt,
		LastObservedAt:  lastObservedAt,
		RegardingUID:    regardingUID,
		ReportingNode:   testNodeName,
	}
}

func failedPod() *v1.Pod {
	pod := &v1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod", UID: testPodUID},
		Spec:       v1.PodSpec{NodeName: testNodeName},
	}
	return pod
}

// reportedFrom is the event as if it had been reported from the given node.
func reportedFrom(event *eventInfo, node string) *eventInfo {
	out := *event
	out.ReportingNode = node
	return &out
}

func TestClassifyGpuFailure(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	// Recency is measured against the clock now, so the fixtures have to sit relative to
	// it: base is inside the relevance window, stale is well outside it.
	base := time.Now().Add(-time.Minute)
	stale := time.Now().Add(-2 * gpufault.RelevanceWindow)

	tests := []struct {
		name        string
		events      []*eventInfo
		phaseInfo   pluginsCore.PhaseInfo
		wantPhase   pluginsCore.Phase
		wantCode    string
		wantKind    core.ExecutionError_ErrorKind
		wantFault   bool
		wantMessage string
	}{
		{
			name:      "a critical xid makes the failure a system retryable one",
			events:    []*eventInfo{gpuFaultEvent(79, gpufault.SeverityCritical, base)},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  gpufault.CodeGpuFallenOffBus,
			wantKind:  core.ExecutionError_SYSTEM,
			wantFault: true,
		},
		{
			name:      "a user xid names the failure but keeps the verdict",
			events:    []*eventInfo{gpuFaultEvent(31, gpufault.SeverityUser, base)},
			phaseInfo: pluginsCore.PhaseInfoFailure("UnknownError", "exit code 1", nil),
			wantPhase: pluginsCore.PhasePermanentFailure,
			wantCode:  gpufault.CodeGpuXidError,
			wantKind:  core.ExecutionError_USER,
			wantFault: true,
		},
		{
			name:      "a warning only rides along",
			events:    []*eventInfo{gpuFaultEvent(92, gpufault.SeverityWarn, base)},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: true,
		},
		{
			name: "events that are not gpu faults are ignored",
			events: []*eventInfo{
				{Message: "Back-off restarting failed container", CreatedAt: base, RecordedAt: base},
			},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: false,
		},
		{
			name: "a gpu-health message under an ordinary reason is not trusted",
			events: func() []*eventInfo {
				event := gpuFaultEvent(79, gpufault.SeverityCritical, base)
				event.Reason = ordinaryReason
				return []*eventInfo{event}
			}(),
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: false,
		},
		{
			name:      "no events at all",
			events:    nil,
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: false,
		},
		{
			name: "the first critical fault of the attempt wins",
			events: []*eventInfo{
				gpuFaultEvent(31, gpufault.SeverityUser, base),
				gpuFaultEvent(74, gpufault.SeverityCritical, base.Add(time.Second)),
				gpuFaultEvent(79, gpufault.SeverityCritical, base.Add(2*time.Second)),
			},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  gpufault.CodeGpuNvlinkError,
			wantKind:  core.ExecutionError_SYSTEM,
			wantFault: true,
		},
		{
			name: "a fault recorded against an earlier pod of the same name is ignored",
			events: []*eventInfo{
				gpuFaultEventFor(79, gpufault.SeverityCritical, base, base, "some-other-pod-uid"),
			},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: false,
		},
		{
			name: "an old fault still being observed now is classified",
			events: []*eventInfo{
				gpuFaultEventFor(79, gpufault.SeverityCritical, stale, base, testPodUID),
			},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  gpufault.CodeGpuFallenOffBus,
			wantKind:  core.ExecutionError_SYSTEM,
			wantFault: true,
		},
		{
			name: "a fault last observed long ago is ignored",
			events: []*eventInfo{
				gpuFaultEventFor(79, gpufault.SeverityCritical, stale, stale, testPodUID),
			},
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
			wantPhase: pluginsCore.PhaseRetryableFailure,
			wantCode:  "OOMKilled",
			wantKind:  core.ExecutionError_USER,
			wantFault: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{key: tt.events}}
			pm := NewPluginManager("test-plugin", nil, nil, nil)
			pm.eventWatcher = watcher

			got := pm.classifyGpuFailure(context.Background(), nil, failedPod(), tt.phaseInfo)

			assert.Equal(t, tt.wantPhase, got.Phase())
			require.NotNil(t, got.Err())
			assert.Equal(t, tt.wantCode, got.Err().GetCode())
			assert.Equal(t, tt.wantKind, got.Err().GetKind())
			if tt.wantFault {
				assert.NotNil(t, got.Err().GetGpuFault())
			} else {
				assert.Nil(t, got.Err().GetGpuFault())
			}
			// The search itself is unbounded: which events count is decided per event,
			// on the pod they name and on when they were last observed.
			assert.True(t, watcher.lastCreatedAfter.IsZero())
			assert.True(t, watcher.lastRecordedAfter.IsZero())
		})
	}
}

func TestClassifyGpuFailureRelevanceIsAnchoredOnTheFailure(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	failedAt := time.Now().Add(-2 * time.Hour)
	phase := pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", &pluginsCore.TaskInfo{OccurredAt: &failedAt})

	t.Run("a fault just before an old failure still classifies a late reconcile", func(t *testing.T) {
		observed := failedAt.Add(-5 * time.Minute)
		watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {gpuFaultEventFor(79, gpufault.SeverityCritical, observed, observed, testPodUID)},
		}}
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		got := pm.classifyGpuFailure(context.Background(), nil, failedPod(), phase)
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
	})

	t.Run("a fault observed well after the failure does not explain it", func(t *testing.T) {
		observed := failedAt.Add(10 * time.Minute)
		watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {gpuFaultEventFor(79, gpufault.SeverityCritical, observed, observed, testPodUID)},
		}}
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		got := pm.classifyGpuFailure(context.Background(), nil, failedPod(), phase)
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})
}

// TestClassifyGpuFailureRelevanceIsAnInterval covers the shape of a fault event that a
// single timestamp cannot express. A fault that keeps repeating is aggregated into one
// event whose last observation moves with every repeat, so the event says it was first
// recorded at one time and was still firing at another. What decides relevance is whether
// that stretch of time reaches the failure.
func TestClassifyGpuFailureRelevanceIsAnInterval(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	failedAt := time.Now().Add(-30 * time.Minute)
	phase := pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", &pluginsCore.TaskInfo{OccurredAt: &failedAt})

	classify := func(t *testing.T, createdAt, lastObservedAt time.Time) pluginsCore.PhaseInfo {
		t.Helper()
		watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {gpuFaultEventFor(79, gpufault.SeverityCritical, createdAt, lastObservedAt, testPodUID)},
		}}
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		return pm.classifyGpuFailure(context.Background(), nil, failedPod(), phase)
	}

	t.Run("a fault that started before the failure and kept firing after it explains it", func(t *testing.T) {
		// The GPU faulted a minute before the container died and went on faulting for
		// eleven minutes afterwards, which is what dying hardware does. Judging this by
		// its last observation alone would discard it, and the longer the hardware kept
		// faulting the more certainly it would be discarded.
		got := classify(t, failedAt.Add(-time.Minute), failedAt.Add(11*time.Minute))
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})

	t.Run("a fault older than the window but still firing at the failure explains it", func(t *testing.T) {
		// First recorded forty minutes before the failure, so outside the window, but
		// still going when the task died. Judging this by its creation alone would
		// discard it.
		got := classify(t, failedAt.Add(-40*time.Minute), failedAt)
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})

	t.Run("a fault that only started after the failure does not explain it", func(t *testing.T) {
		started := failedAt.Add(gpufault.AfterFailureSlack + time.Minute)
		got := classify(t, started, started.Add(5*time.Minute))
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})

	t.Run("a fault that stopped firing before the window opened does not explain it", func(t *testing.T) {
		got := classify(t, failedAt.Add(-90*time.Minute), failedAt.Add(-40*time.Minute))
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})
}

// TestClassifyGpuFailureJudgesTheRecorderClock covers a fault event whose times come from
// two clocks. The recorder on the node stamps when it saw the fault, in whole seconds, and
// the API server stamps the object's creation when the write lands, which can be later.
// Relevance is judged on the recorder's times alone.
func TestClassifyGpuFailureJudgesTheRecorderClock(t *testing.T) {
	failedAt := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	phase := pluginsCore.PhaseInfoRetryableFailure(
		"UnknownError", "Pod failed", &pluginsCore.TaskInfo{OccurredAt: &failedAt})

	faultEvent := func(observedAt, createdAt time.Time) *eventsv1.Event {
		event := testEvent("event-1", testPodUID, createdAt)
		event.Note = gpuFaultEvent(79, gpufault.SeverityCritical, observedAt).Message
		event.ReportingInstance = testNodeName
		event.EventTime = metav1.NewMicroTime(observedAt)
		return event
	}
	classify := func(t *testing.T, event *eventsv1.Event) pluginsCore.PhaseInfo {
		t.Helper()
		watcher := &controllerRuntimeEventWatcher{}
		watcher.OnAdd(event, false)
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		return pm.classifyGpuFailure(context.Background(), nil, failedPod(), phase)
	}

	t.Run("a write that lands a second after the recorder saw the fault still explains it", func(t *testing.T) {
		// The recorder saw the fault in the same second the task died, and the write
		// landed in the next one. Taking the creation as the start would put it after the
		// last observation and discard the fault as impossible.
		got := classify(t, faultEvent(failedAt, failedAt.Add(time.Second)))
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})

	t.Run("a delayed write of a fault seen before the failure is not a new occurrence", func(t *testing.T) {
		// The fault was seen a minute before the failure and kept repeating, but its first
		// write only landed well after the failure. Taking the creation as the start would
		// read it as a fault that began after the task died.
		event := faultEvent(failedAt.Add(-time.Minute), failedAt.Add(gpufault.AfterFailureSlack+3*time.Minute))
		event.Series = &eventsv1.EventSeries{Count: 4, LastObservedTime: metav1.NewMicroTime(failedAt.Add(10 * time.Minute))}
		got := classify(t, event)
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})
}

// TestClassifyGpuFailureAnchorsOnThePodNotItsStartTime covers the pod that failed without
// any container terminating. GetLastTransitionOccurredAt then reports the time the running
// container started, so the failure the plugin hands over is stamped hours before anything
// went wrong, and anchoring on it would put every real fault outside the window.
func TestClassifyGpuFailureAnchorsOnThePodNotItsStartTime(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}

	startedAt := time.Now().Add(-6 * time.Hour)
	evictedAt := time.Now().Add(-2 * time.Minute)
	faultedAt := evictedAt.Add(-time.Minute)

	// A long-running task, evicted while its container was still running. The plugin's
	// reported time is the container's start.
	pod := failedPod()
	deletion := metav1.NewTime(evictedAt)
	pod.DeletionTimestamp = &deletion
	pod.Status.ContainerStatuses = []v1.ContainerStatus{{
		Name:  "primary",
		State: v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: metav1.NewTime(startedAt)}},
	}}

	phase := pluginsCore.PhaseInfoRetryableFailure("Interrupted", "pod evicted",
		&pluginsCore.TaskInfo{OccurredAt: &startedAt})

	watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
		key: {gpuFaultEventFor(79, gpufault.SeverityCritical, faultedAt, faultedAt, testPodUID)},
	}}
	pm := NewPluginManager("test-plugin", nil, nil, nil)
	pm.eventWatcher = watcher

	got := pm.classifyGpuFailure(context.Background(), nil, pod, phase)

	assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
	assert.Equal(t, core.ExecutionError_SYSTEM, got.Err().GetKind())
	require.NotNil(t, got.Err().GetGpuFault())
}

func TestClassifyGpuFailureIdentity(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	phase := pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil)

	t.Run("an event without a regarding UID is not trusted", func(t *testing.T) {
		watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {gpuFaultEventFor(79, gpufault.SeverityCritical, base, base, "")},
		}}
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		got := pm.classifyGpuFailure(context.Background(), nil, failedPod(), phase)
		assert.Nil(t, got.Err().GetGpuFault())
		assert.Equal(t, "UnknownError", got.Err().GetCode())
	})

	t.Run("a pod whose UID is unknown is matched by name", func(t *testing.T) {
		// The pod was deleted before this round saw it, so the identity object the
		// manager builds carries no UID. The fault recorded against the pod name
		// must still classify the failure.
		watcher := &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {gpuFaultEvent(79, gpufault.SeverityCritical, base)},
		}}
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = watcher
		pod := failedPod()
		pod.UID = ""
		got := pm.classifyGpuFailure(context.Background(), nil, pod, phase)
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})
}

func TestClassifyGpuFailureReportingNode(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	phase := pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil)

	classify := func(t *testing.T, pod *v1.Pod, event *eventInfo) pluginsCore.PhaseInfo {
		t.Helper()
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{key: {event}}}
		return pm.classifyGpuFailure(context.Background(), nil, pod, phase)
	}
	fault := gpuFaultEvent(79, gpufault.SeverityCritical, base)

	t.Run("a fault reported from another node is not classified", func(t *testing.T) {
		// The emitter can only record events for its own node, so this one was not
		// written by the emitter that watched the pod's GPUs.
		got := classify(t, failedPod(), reportedFrom(fault, otherNodeName))
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})

	t.Run("a fault that names no reporting node is not classified when the pod's node is known", func(t *testing.T) {
		got := classify(t, failedPod(), reportedFrom(fault, ""))
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})

	t.Run("a pod that was never scheduled has no faults", func(t *testing.T) {
		pod := failedPod()
		pod.Spec.NodeName = ""
		got := classify(t, pod, fault)
		assert.Equal(t, "UnknownError", got.Err().GetCode())
		assert.Nil(t, got.Err().GetGpuFault())
	})

	t.Run("a deleted pod takes the fault from whichever node reported it", func(t *testing.T) {
		// The identity object of a pod that is already gone carries neither its UID nor
		// its node, so the name match is all there is, the same trade as for the UID.
		pod := failedPod()
		pod.UID = ""
		pod.Spec.NodeName = ""
		got := classify(t, pod, reportedFrom(fault, otherNodeName))
		assert.Equal(t, gpufault.CodeGpuFallenOffBus, got.Err().GetCode())
		assert.NotNil(t, got.Err().GetGpuFault())
	})
}

// TestAttachRecentObjectEventsGpuFault covers the fault carried as data on each attached
// reason. It is set only when the event passes the same trust rule classification uses;
// every other reason, a GPU fault message under some other reason included, has none.
func TestAttachRecentObjectEventsGpuFault(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	trusted := gpuFaultEvent(79, gpufault.SeverityCritical, base)
	otherReason := gpuFaultEvent(79, gpufault.SeverityCritical, base.Add(time.Second))
	otherReason.Reason = ordinaryReason
	otherNode := reportedFrom(gpuFaultEvent(79, gpufault.SeverityCritical, base.Add(2*time.Second)), otherNodeName)
	otherPodAt := base.Add(3 * time.Second)
	otherPod := gpuFaultEventFor(79, gpufault.SeverityCritical, otherPodAt, otherPodAt, "some-other-pod-uid")
	ordinaryAt := base.Add(4 * time.Second)
	ordinary := &eventInfo{Message: "Pulling image", Reason: "Pulling", CreatedAt: ordinaryAt, RecordedAt: ordinaryAt}

	attach := func(t *testing.T, resource client.Object) []pluginsCore.ReasonInfo {
		t.Helper()
		pm := NewPluginManager("test-plugin", nil, nil, nil)
		pm.eventWatcher = &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{
			key: {trusted, otherReason, otherNode, otherPod, ordinary},
		}}
		got, _, _ := pm.attachRecentObjectEvents(resource, pluginsCore.PhaseInfoRunning(1, &pluginsCore.TaskInfo{}),
			k8s.PluginState{}, time.Time{}, time.Time{})
		require.NotNil(t, got.Info())
		reasons := got.Info().AdditionalReasons
		require.Len(t, reasons, 4)
		assert.Equal(t, ordinary.Message, reasons[3].Reason)
		return reasons
	}

	t.Run("on a pod", func(t *testing.T) {
		reasons := attach(t, failedPod())
		require.NotNil(t, reasons[0].GpuFault)
		assert.Equal(t, uint32(79), reasons[0].GpuFault.GetCode())
		assert.Equal(t, testNodeName, reasons[0].GpuFault.GetNode())
		for _, reason := range reasons[1:] {
			assert.Nil(t, reason.GpuFault, reason.Reason)
		}
	})

	t.Run("on a pod that was never scheduled", func(t *testing.T) {
		pod := failedPod()
		pod.Spec.NodeName = ""
		for _, reason := range attach(t, pod) {
			assert.Nil(t, reason.GpuFault, reason.Reason)
		}
	})

	t.Run("on something that is not a pod", func(t *testing.T) {
		resource := &v1.Service{
			TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod", UID: testPodUID},
		}
		for _, reason := range attach(t, resource) {
			assert.Nil(t, reason.GpuFault, reason.Reason)
		}
	})
}

func TestAttachRecentObjectEventsSkipsReplacedResource(t *testing.T) {
	pod := failedPod()
	staleAt := time.Date(2026, 8, 19, 10, 0, 0, 0, time.UTC)
	lastEventAt := staleAt.Add(-time.Second)
	watcher := &controllerRuntimeEventWatcher{}
	watcher.OnAdd(&eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         pod.Namespace,
			Name:              "previous-pod-event",
			CreationTimestamp: metav1.NewTime(staleAt),
		},
		Regarding: v1.ObjectReference{
			Kind:      "Pod",
			Namespace: pod.Namespace,
			Name:      pod.Name,
			UID:       "previous-pod-uid",
		},
		Note: "Failed to pull image for previous pod",
	}, false)
	pm := NewPluginManager("test-plugin", nil, nil, watcher)

	phase := pluginsCore.PhaseInfoRunning(1, &pluginsCore.TaskInfo{})
	previous := k8s.PluginState{Phase: phase.Phase(), PhaseVersion: phase.Version()}
	got, createdAt, recordedAt := pm.attachRecentObjectEvents(pod, phase, previous, lastEventAt, lastEventAt)

	assert.Empty(t, got.Info().AdditionalReasons)
	assert.Equal(t, phase.Version(), got.Version())
	assert.Equal(t, lastEventAt, createdAt)
	assert.Equal(t, lastEventAt, recordedAt)
}

func TestClassifyGpuFailureSkips(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	base := time.Date(2026, 8, 19, 10, 0, 0, 0, time.UTC)
	events := map[watchedObjectKey][]*eventInfo{key: {gpuFaultEvent(79, gpufault.SeverityCritical, base)}}

	tests := []struct {
		name      string
		resource  client.Object
		phaseInfo pluginsCore.PhaseInfo
		noWatcher bool
	}{
		{
			name:      "the task did not fail",
			resource:  failedPod(),
			phaseInfo: pluginsCore.PhaseInfoRunning(1, nil),
		},
		{
			name:      "the task succeeded",
			resource:  failedPod(),
			phaseInfo: pluginsCore.PhaseInfoSuccess(nil),
		},
		{
			name:      "there is no event watcher",
			resource:  failedPod(),
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil),
			noWatcher: true,
		},
		{
			name:      "there is no resource",
			resource:  nil,
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("UnknownError", "Pod failed", nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pm := NewPluginManager("test-plugin", nil, nil, nil)
			if !tt.noWatcher {
				pm.eventWatcher = &fakeEventWatcher{events: events}
			}

			got := pm.classifyGpuFailure(context.Background(), nil, tt.resource, tt.phaseInfo)

			assert.Equal(t, tt.phaseInfo.Phase(), got.Phase())
			if tt.phaseInfo.Err() != nil {
				assert.Equal(t, tt.phaseInfo.Err().GetCode(), got.Err().GetCode())
				assert.Nil(t, got.Err().GetGpuFault())
			}
		})
	}
}

// TestAddObjectMetadata_ManagedLabel verifies that the label the manager's Pod cache selects
// on survives addObjectMetadata. NewTaskExecutionMetadata is the single injection point; this
// asserts nothing here drops it, since a Pod without the label is invisible to the executor
// that created it and checkResourcePhase would report it as deleted externally.
func TestAddObjectMetadata_ManagedLabel(t *testing.T) {
	newManager := func(t *testing.T) *PluginManager {
		mockPlugin := k8sMocks.NewPlugin(t)
		mockPlugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
		return NewPluginManager("test-plugin", mockPlugin, nil, nil)
	}

	// Mirrors what NewTaskExecutionMetadata injects into every task's labels.
	managedLabels := map[string]string{
		flytek8s.ManagedLabelKey: flytek8s.ManagedLabelValue,
	}

	newMeta := func(labels map[string]string) *pluginsCoreMock.TaskExecutionMetadata {
		tID := &pluginsCoreMock.TaskExecutionID{}
		tID.EXPECT().GetGeneratedName().Return("name").Maybe()
		meta := &pluginsCoreMock.TaskExecutionMetadata{}
		meta.EXPECT().GetTaskExecutionID().Return(tID).Maybe()
		meta.EXPECT().GetNamespace().Return("ns")
		meta.EXPECT().GetAnnotations().Return(nil)
		meta.EXPECT().GetLabels().Return(labels)
		meta.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})
		return meta
	}

	t.Run("propagates to the object", func(t *testing.T) {
		pod := &v1.Pod{}
		newManager(t).addObjectMetadata(newMeta(managedLabels), pod, &config.K8sPluginConfig{}, nil)

		assert.Equal(t, flytek8s.ManagedLabelValue, pod.GetLabels()[flytek8s.ManagedLabelKey])
	})

	t.Run("matches the selector the manager cache is configured with", func(t *testing.T) {
		pod := &v1.Pod{}
		newManager(t).addObjectMetadata(newMeta(managedLabels), pod, &config.K8sPluginConfig{}, nil)

		selector := labels.SelectorFromSet(labels.Set{
			flytek8s.ManagedLabelKey: flytek8s.ManagedLabelValue,
		})
		assert.True(t, selector.Matches(labels.Set(pod.GetLabels())))
	})

	t.Run("not dropped by platform defaults, task metadata or labels already on the object", func(t *testing.T) {
		pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{flytek8s.ManagedLabelKey: "object-value"},
		}}
		cfg := &config.K8sPluginConfig{
			DefaultLabels: map[string]string{flytek8s.ManagedLabelKey: "default-value"},
		}
		taskTemplate := &core.TaskTemplate{Metadata: &core.TaskMetadata{Metadata: &core.K8SObjectMetadata{
			Labels: map[string]string{flytek8s.ManagedLabelKey: "task-value"},
		}}}
		newManager(t).addObjectMetadata(newMeta(managedLabels), pod, cfg, taskTemplate)

		assert.Equal(t, flytek8s.ManagedLabelValue, pod.GetLabels()[flytek8s.ManagedLabelKey])
	})
}

// TestAddObjectMetadata_TaskMetadata verifies that TaskMetadata.metadata lands on the object
// itself, so a CRD-backed task can annotate its CR without annotating the CR's pods.
func TestAddObjectMetadata_TaskMetadata(t *testing.T) {
	mockPlugin := k8sMocks.NewPlugin(t)
	mockPlugin.EXPECT().GetProperties().Return(k8s.PluginProperties{})
	pm := NewPluginManager("test-plugin", mockPlugin, nil, nil)

	tID := &pluginsCoreMock.TaskExecutionID{}
	tID.EXPECT().GetGeneratedName().Return("name")
	meta := &pluginsCoreMock.TaskExecutionMetadata{}
	meta.EXPECT().GetTaskExecutionID().Return(tID)
	meta.EXPECT().GetNamespace().Return("ns")
	meta.EXPECT().GetAnnotations().Return(map[string]string{"shared-annotation": "execution"})
	meta.EXPECT().GetLabels().Return(map[string]string{"shared-label": "execution"})
	meta.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{})

	cfg := &config.K8sPluginConfig{
		DefaultAnnotations: map[string]string{"default-annotation": "default", "elastic": "default"},
		DefaultLabels:      map[string]string{"default-label": "default"},
	}
	// What a plugin may have copied onto the CR from its pod template.
	obj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{"elastic": "pod-template"},
		Labels:      map[string]string{"pod-template-label": "pod-template"},
	}}
	taskTemplate := &core.TaskTemplate{Metadata: &core.TaskMetadata{Metadata: &core.K8SObjectMetadata{
		Annotations: map[string]string{"elastic": "task", "shared-annotation": "task"},
		Labels:      map[string]string{"task-label": "task", "shared-label": "task"},
	}}}

	pm.addObjectMetadata(meta, obj, cfg, taskTemplate)

	assert.Equal(t, map[string]string{
		"default-annotation": "default",
		"elastic":            "task",
		"shared-annotation":  "execution",
	}, obj.GetAnnotations())
	assert.Equal(t, map[string]string{
		"default-label":      "default",
		"pod-template-label": "pod-template",
		"task-label":         "task",
		"shared-label":       "execution",
	}, obj.GetLabels())
}

func TestClassifyExternalTermination(t *testing.T) {
	key := watchedObjectKey{Namespace: "ns", Name: "pod", Kind: "Pod"}
	base := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	const kueueMessage = "Preempted to accommodate a workload (UID: 1234, JobUID: 5678) due to prioritization in the ClusterQueue"
	const explained = "Pod was terminated by an external controller: " + kueueMessage

	stopped := func(uid k8stypes.UID, at time.Time, message string) *eventInfo {
		return &eventInfo{
			Message: message, Reason: "Stopped", CreatedAt: at, RecordedAt: at, LastObservedAt: at, RegardingUID: uid,
		}
	}
	terminatingPod := func() *v1.Pod {
		pod := failedPod()
		pod.Status.Conditions = []v1.PodCondition{{
			Type:    v1.PodConditionType("TerminationTarget"),
			Status:  v1.ConditionTrue,
			Reason:  "WorkloadEvictedDueToPreempted",
			Message: kueueMessage,
		}}
		return pod
	}
	// The identity pod is what the manager has when the pod is already gone: name and
	// kind, but no UID and no status.
	identityPod := func() *v1.Pod {
		return &v1.Pod{
			TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod"},
		}
	}
	deletedInfo := &pluginsCore.TaskInfo{OccurredAt: &base}
	const deletedMessage = "object [ns/pod] terminated unexpectedly in the background"
	const goneMessage = "resource not found, name [ns/pod]"
	deleted := func() pluginsCore.PhaseInfo {
		return pluginsCore.PhaseInfoSystemRetryableFailure(codeUnexpectedObjectDeletion, deletedMessage, deletedInfo)
	}
	gone := func() pluginsCore.PhaseInfo {
		return pluginsCore.PhaseInfoSystemRetryableFailure(codeResourceDeletedExternally, goneMessage, nil)
	}

	tests := []struct {
		name        string
		resource    client.Object
		events      []*eventInfo
		phaseInfo   pluginsCore.PhaseInfo
		noWatcher   bool
		wantCode    string
		wantMessage string
		wantInfo    *pluginsCore.TaskInfo
	}{
		{
			name:        "a pod caught mid-deletion reports the controller's reason",
			resource:    terminatingPod(),
			phaseInfo:   deleted(),
			wantCode:    "WorkloadEvictedDueToPreempted",
			wantMessage: explained,
			wantInfo:    deletedInfo,
		},
		{
			name: "a pod a scheduler preempted reports the preemption",
			resource: func() *v1.Pod {
				pod := failedPod()
				pod.Status.Conditions = []v1.PodCondition{{
					Type:    v1.DisruptionTarget,
					Status:  v1.ConditionTrue,
					Reason:  v1.PodReasonPreemptionByScheduler,
					Message: "Pod ns/pod was preempted by higher priority workload ns/other",
				}}
				return pod
			}(),
			phaseInfo:   deleted(),
			wantCode:    v1.PodReasonPreemptionByScheduler,
			wantMessage: "Pod was terminated by an external controller: Pod ns/pod was preempted by higher priority workload ns/other",
			wantInfo:    deletedInfo,
		},
		{
			name: "a pod that had failed before a drain reached it is left alone",
			resource: func() *v1.Pod {
				pod := failedPod()
				pod.Annotations = map[string]string{flytek8s.PrimaryContainerKey: "primary"}
				pod.Status.ContainerStatuses = []v1.ContainerStatus{{
					Name: "primary",
					State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
						ExitCode: 1, FinishedAt: metav1.NewTime(base),
					}},
				}}
				pod.Status.Conditions = []v1.PodCondition{{
					Type:               v1.DisruptionTarget,
					Status:             v1.ConditionTrue,
					Reason:             "EvictionByEvictionAPI",
					LastTransitionTime: metav1.NewTime(base.Add(time.Minute)),
				}}
				return pod
			}(),
			phaseInfo: deleted(),
		},
		{
			name:      "a pod mid-deletion without the condition is left alone",
			resource:  failedPod(),
			phaseInfo: deleted(),
		},
		{
			name:        "a pod that is gone gets its Stopped event appended",
			resource:    failedPod(),
			events:      []*eventInfo{stopped(testPodUID, base, kueueMessage)},
			phaseInfo:   gone(),
			wantCode:    codeResourceDeletedExternally,
			wantMessage: goneMessage + "; last event [Stopped]: " + kueueMessage,
		},
		{
			name:     "the latest Stopped event wins",
			resource: failedPod(),
			events: []*eventInfo{
				stopped(testPodUID, base.Add(time.Minute), kueueMessage),
				stopped(testPodUID, base, "Not admitted by cluster queue"),
			},
			phaseInfo:   gone(),
			wantCode:    codeResourceDeletedExternally,
			wantMessage: goneMessage + "; last event [Stopped]: " + kueueMessage,
		},
		{
			name:      "a Stopped event of another incarnation of the pod is not credited",
			resource:  failedPod(),
			events:    []*eventInfo{stopped("other-uid", base, kueueMessage)},
			phaseInfo: gone(),
		},
		{
			name:      "a Stopped event without a regarding UID is not trusted",
			resource:  failedPod(),
			events:    []*eventInfo{stopped("", base, kueueMessage)},
			phaseInfo: gone(),
		},
		{
			name:        "a pod whose UID is unknown takes the event on the name alone",
			resource:    identityPod(),
			events:      []*eventInfo{stopped("other-uid", base, kueueMessage)},
			phaseInfo:   gone(),
			wantCode:    codeResourceDeletedExternally,
			wantMessage: goneMessage + "; last event [Stopped]: " + kueueMessage,
		},
		{
			name:     "events other than Stopped are ignored",
			resource: failedPod(),
			events: []*eventInfo{{
				Message: "Back-off restarting failed container", Reason: "BackOff",
				CreatedAt: base, RecordedAt: base, LastObservedAt: base, RegardingUID: testPodUID,
			}},
			phaseInfo: gone(),
		},
		{
			name:      "a failure the plugin classified itself is left alone",
			resource:  terminatingPod(),
			events:    []*eventInfo{stopped(testPodUID, base, kueueMessage)},
			phaseInfo: pluginsCore.PhaseInfoSystemRetryableFailure("WorkloadEvictedDueToPreempted", explained+"\r\n[primary] terminated with exit code (137).", nil),
		},
		{
			name:      "a user failure is left alone",
			resource:  terminatingPod(),
			phaseInfo: pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "oom", nil),
		},
		{
			name:      "a running task is left alone",
			resource:  terminatingPod(),
			phaseInfo: pluginsCore.PhaseInfoRunning(1, nil),
		},
		{
			name: "the resource is not a pod",
			resource: &v1.Service{
				TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod"},
			},
			phaseInfo: deleted(),
		},
		{
			name:      "there is no event watcher",
			resource:  failedPod(),
			events:    []*eventInfo{stopped(testPodUID, base, kueueMessage)},
			phaseInfo: gone(),
			noWatcher: true,
		},
		{
			name:      "there is no resource",
			resource:  nil,
			phaseInfo: gone(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pm := NewPluginManager("test-plugin", nil, nil, nil)
			if !tt.noWatcher {
				pm.eventWatcher = &fakeEventWatcher{events: map[watchedObjectKey][]*eventInfo{key: tt.events}}
			}

			got := pm.classifyExternalTermination(tt.resource, tt.phaseInfo)

			assert.Equal(t, tt.phaseInfo.Phase(), got.Phase())
			if tt.wantCode == "" {
				// Left alone: the failure, if any, is reported exactly as it came in.
				if tt.phaseInfo.Err() == nil {
					assert.Nil(t, got.Err())
					return
				}
				assert.Equal(t, tt.phaseInfo.Err().GetCode(), got.Err().GetCode())
				assert.Equal(t, tt.phaseInfo.Err().GetMessage(), got.Err().GetMessage())
				assert.Equal(t, tt.phaseInfo.Err().GetKind(), got.Err().GetKind())
				return
			}
			assert.Equal(t, tt.wantCode, got.Err().GetCode())
			assert.Equal(t, tt.wantMessage, got.Err().GetMessage())
			assert.Equal(t, core.ExecutionError_SYSTEM, got.Err().GetKind())
			if tt.wantInfo != nil {
				assert.Same(t, tt.wantInfo, got.Info())
			}
		})
	}
}

// TestCheckResourcePhase_GracefulDeleteIsNotUnexpectedDeletion covers
// https://github.com/flyteorg/flyte/issues/8066: a pod under a graceful delete carries a
// DeletionTimestamp and stays non-terminal for its whole grace period, which is not a one-shot
// condition. Reporting it as UnexpectedObjectDeletion (a SYSTEM-retryable failure) on every
// reconcile drives the controller to reset plugin state and recreate a pod under the same name,
// which collides with the still-terminating original (AlreadyExists) and livelocks. A pod that is
// merely shutting down should be observed, not failed.
func TestCheckResourcePhase_GracefulDeleteIsNotUnexpectedDeletion(t *testing.T) {
	pod := failedPod()
	pod.Status.Phase = v1.PodRunning
	deletion := metav1.NewTime(time.Now())
	pod.DeletionTimestamp = &deletion
	// A real apiserver only carries a deletionTimestamp while at least one finalizer remains;
	// the fake client enforces the same invariant.
	pod.Finalizers = []string{"kubernetes"}

	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(pod).Build()

	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	runningInfo := pluginsCore.PhaseInfoRunning(0, nil)
	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).Return(runningInfo, nil)

	pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(pod.Name))
	queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}
	k8sState := &k8s.PluginState{}

	transition, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, k8sState)
	require.NoError(t, err)
	assert.Equal(t, pluginsCore.PhaseRunning, transition.Info().Phase())
	assert.NotEqual(t, "UnexpectedObjectDeletion", transition.Info().Err().GetCode())
}

// A plugin's reader lists only its namespace and, for pods, only this attempt's, on top of
// whatever labels the plugin selects by itself.
func TestCheckResourcePhase_PluginReaderIsScopedToTheAttempt(t *testing.T) {
	attemptLabels := func(attempt string) map[string]string {
		return map[string]string{
			flytek8s.ManagedLabelKey: flytek8s.ManagedLabelValue,
			flytek8s.RunLabel:        "run",
			flytek8s.ActionLabel:     "a0",
			flytek8s.AttemptLabel:    attempt,
		}
	}
	pod := func(namespace, name, attempt, app string) *v1.Pod {
		labels := attemptLabels(attempt)
		labels["app"] = app
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels}}
	}
	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(
		pod("ns", "head", "2", "job"),
		pod("ns", "worker", "2", "other"),
		pod("ns", "head-attempt-1", "1", "job"),
		pod("other-ns", "head", "2", "job"),
		&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "unlabelled"}},
	).Build()

	tests := []struct {
		name       string
		taskLabels map[string]string
		wantPods   []string
	}{
		{name: "attempt labels", taskLabels: attemptLabels("2"), wantPods: []string{"ns/head"}},
		{name: "missing attempt labels", taskLabels: nil, wantPods: []string{"ns/head", "ns/head-attempt-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)
			meta := &pluginsCoreMock.TaskExecutionMetadata{}
			meta.EXPECT().GetLabels().Return(tt.taskLabels)
			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(meta)

			var pods, configMaps []string
			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(ctx context.Context, pCtx k8s.PluginContext, _ client.Object) (pluginsCore.PhaseInfo, error) {
					podList := &v1.PodList{}
					if err := pCtx.K8sReader().List(ctx, podList, client.MatchingLabels{"app": "job"}); err != nil {
						return pluginsCore.PhaseInfoUndefined, err
					}
					for _, p := range podList.Items {
						pods = append(pods, p.Namespace+"/"+p.Name)
					}
					cmList := &v1.ConfigMapList{}
					if err := pCtx.K8sReader().List(ctx, cmList); err != nil {
						return pluginsCore.PhaseInfoUndefined, err
					}
					for _, c := range cmList.Items {
						configMaps = append(configMaps, c.Namespace+"/"+c.Name)
					}
					return pluginsCore.PhaseInfoRunning(0, nil), nil
				})

			pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

			queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "head"}}
			_, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, &k8s.PluginState{})
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.wantPods, pods)
			assert.Equal(t, []string{"ns/unlabelled"}, configMaps)
		})
	}
}

type absentMetadata struct{}

func (absentMetadata) Exists() bool       { return false }
func (absentMetadata) Size() int64        { return 0 }
func (absentMetadata) Etag() string       { return "" }
func (absentMetadata) ContentMD5() string { return "" }

// Outputs over the store's download limit fail the task permanently instead of as a retryable system error.
func TestCheckResourcePhase_OutputsOverTheDownloadLimitFailPermanently(t *testing.T) {
	pod := failedPod()
	pod.Status.Phase = v1.PodSucceeded
	fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(pod).Build()
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).Return(pluginsCore.PhaseInfoSuccess(nil), nil)
	pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

	store := &storageMocks.ComposedProtobufStore{}
	store.EXPECT().Head(mock.Anything, mock.Anything).Return(absentMetadata{}, nil)
	store.EXPECT().ReadProtobuf(mock.Anything, mock.Anything, mock.Anything).
		Return(stdErrors.Errorf(storage.ErrExceedsLimit, "limit exceeded. 3.6mb > 2mb."))

	ow := &ioMocks.OutputWriter{}
	ow.EXPECT().GetErrorPath().Return("s3://bucket/error.pb")
	ow.EXPECT().GetOutputPath().Return("s3://bucket/outputs.pb")
	ow.EXPECT().Put(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, r io.OutputReader) error {
		_, _, err := r.Read(ctx)
		return err
	})

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(pod.Name))
	tCtx.EXPECT().DataStore().Return(storage.NewCompositeDataStore(storage.NewURLPathConstructor(), store))
	tCtx.EXPECT().OutputWriter().Return(ow)
	queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}

	transition, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, &k8s.PluginState{})
	require.NoError(t, err)
	assert.Equal(t, pluginsCore.PhasePermanentFailure, transition.Info().Phase())
	assert.Equal(t, "OutputsTooLarge", transition.Info().Err().GetCode())
}

type presentMetadata struct {
	absentMetadata
	size int64
}

func (presentMetadata) Exists() bool  { return true }
func (m presentMetadata) Size() int64 { return m.size }

// An error file over the store's download limit fails the task permanently; other read errors are retried.
func TestCheckResourcePhase_UnreadableErrorFile(t *testing.T) {
	limit := storage.GetConfig().Limits.GetLimitMegabytes * 1024 * 1024
	require.Positive(t, limit)
	for name, tt := range map[string]struct {
		size          int64
		readErr       error // nil if the file must not be read
		wantPermanent bool
	}{
		"size over the limit":     {size: limit + 1, wantPermanent: true},
		"download over the limit": {readErr: stdErrors.Errorf(storage.ErrExceedsLimit, "limit exceeded. 3.6mb > 2mb."), wantPermanent: true},
		"transient":               {readErr: fmt.Errorf("connection reset")},
	} {
		t.Run(name, func(t *testing.T) {
			pod := failedPod()
			pod.Status.Phase = v1.PodSucceeded
			fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(pod).Build()
			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)
			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).Return(pluginsCore.PhaseInfoSuccess(nil), nil)
			pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

			store := &storageMocks.ComposedProtobufStore{}
			store.EXPECT().Head(mock.Anything, mock.Anything).Return(presentMetadata{size: tt.size}, nil)
			if tt.readErr != nil {
				store.EXPECT().ReadProtobuf(mock.Anything, mock.Anything, mock.Anything).Return(tt.readErr)
			}
			ow := &ioMocks.OutputWriter{}
			ow.EXPECT().GetErrorPath().Return("s3://bucket/error.pb")
			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(pod.Name))
			tCtx.EXPECT().DataStore().Return(storage.NewCompositeDataStore(storage.NewURLPathConstructor(), store))
			tCtx.EXPECT().OutputWriter().Return(ow)
			queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}

			transition, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, &k8s.PluginState{})
			if !tt.wantPermanent {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, pluginsCore.PhasePermanentFailure, transition.Info().Phase())
			assert.Equal(t, "ErrorFileTooLarge", transition.Info().Err().GetCode())
		})
	}
}

// A succeeded task without outputs.pb succeeds only if it declares no outputs.
func TestCheckResourcePhase_MissingOutputs(t *testing.T) {
	tests := []struct {
		name      string
		outputs   *core.VariableMap
		wantPhase pluginsCore.Phase
		wantErr   bool
	}{
		{name: "none declared", outputs: nil, wantPhase: pluginsCore.PhaseSuccess},
		{
			name:    "declared",
			outputs: &core.VariableMap{Variables: []*core.VariableEntry{{Key: "o0", Value: &core.Variable{}}}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given
			pod := failedPod()
			pod.Status.Phase = v1.PodSucceeded
			fakeClient := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme).WithObjects(pod).Build()
			kubeClient := &pluginsCoreMock.KubeClient{}
			kubeClient.EXPECT().GetClient().Return(fakeClient)

			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).Return(pluginsCore.PhaseInfoSuccess(nil), nil)
			pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

			store := &storageMocks.ComposedProtobufStore{}
			store.EXPECT().Head(mock.Anything, mock.Anything).Return(absentMetadata{}, nil)
			store.EXPECT().ReadProtobuf(mock.Anything, mock.Anything, mock.Anything).
				Return(fmt.Errorf("path:s3://bucket/outputs.pb: %w", os.ErrNotExist))

			ow := &ioMocks.OutputWriter{}
			ow.EXPECT().GetErrorPath().Return("s3://bucket/error.pb")
			ow.EXPECT().GetOutputPath().Return("s3://bucket/outputs.pb")
			ow.EXPECT().Put(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, r io.OutputReader) error {
				_, _, err := r.Read(ctx)
				return err
			})

			taskReader := &pluginsCoreMock.TaskReader{}
			taskReader.EXPECT().Read(mock.Anything).Return(&core.TaskTemplate{
				Interface: &core.TypedInterface{Outputs: tt.outputs},
			}, nil)

			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(pod.Name))
			tCtx.EXPECT().DataStore().Return(storage.NewCompositeDataStore(storage.NewURLPathConstructor(), store))
			tCtx.EXPECT().OutputWriter().Return(ow)
			tCtx.EXPECT().TaskReader().Return(taskReader)
			queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}

			// When
			transition, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, &k8s.PluginState{})

			// Then
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPhase, transition.Info().Phase())
		})
	}
}

// The executor passes the manager to plugins as their KubeClient.
var _ apiReaderProvider = manager.Manager(nil)

// cachedKubeClient serves GetClient reads from cache and GetAPIReader reads from apiServer.
type cachedKubeClient struct {
	pluginsCore.KubeClient
	cache     client.Client
	apiServer client.Reader
}

func (c cachedKubeClient) GetClient() client.Client    { return c.cache }
func (c cachedKubeClient) GetAPIReader() client.Reader { return c.apiServer }

// A pod missing from the cache but present on the API server should not be reported as
// deleted externally.
func TestCheckResourcePhase_CacheMissAsksTheAPIServer(t *testing.T) {
	tests := []struct {
		name         string
		inCache      bool
		onAPIServer  bool
		forbidden    bool
		wantPhase    pluginsCore.Phase
		wantDeletion bool
	}{
		{name: "in the cache", inCache: true, onAPIServer: true, wantPhase: pluginsCore.PhaseRunning},
		{name: "not yet in the cache", onAPIServer: true, wantPhase: pluginsCore.PhaseRunning},
		{name: "gone", wantPhase: pluginsCore.PhaseRetryableFailure, wantDeletion: true},
		{name: "no permission to get", onAPIServer: true, forbidden: true, wantPhase: pluginsCore.PhaseRetryableFailure, wantDeletion: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given
			pod := failedPod()
			pod.Status.Phase = v1.PodRunning
			withPod := func(present, forbidden bool) client.Client {
				b := fake.NewClientBuilder().WithScheme(k8sscheme.Scheme)
				if present {
					b = b.WithObjects(pod.DeepCopy())
				}
				if forbidden {
					b = b.WithInterceptorFuncs(interceptor.Funcs{
						Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
							return k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.Name, fmt.Errorf("no get"))
						},
					})
				}
				return b.Build()
			}
			kubeClient := cachedKubeClient{cache: withPod(tt.inCache, false), apiServer: withPod(tt.onAPIServer, tt.forbidden)}

			plugin := &k8sMocks.Plugin{}
			plugin.EXPECT().GetTaskPhase(mock.Anything, mock.Anything, mock.Anything).
				Return(pluginsCore.PhaseInfoRunning(0, nil), nil).Maybe()
			pm := NewPluginManager("test-plugin", plugin, kubeClient, nil)

			tCtx := &pluginsCoreMock.TaskExecutionContext{}
			tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock(pod.Name)).Maybe()
			queryObj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}

			// When
			transition, err := pm.checkResourcePhase(context.Background(), tCtx, queryObj, &k8s.PluginState{})

			// Then
			require.NoError(t, err)
			assert.Equal(t, tt.wantPhase, transition.Info().Phase())
			if tt.wantDeletion {
				assert.Equal(t, codeResourceDeletedExternally, transition.Info().Err().GetCode())
			} else {
				assert.Nil(t, transition.Info().Err())
			}
		})
	}
}

func TestFinalizeAndAbortSucceedWhenKindIsNotInstalled(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "kubernetes.dask.org", Version: "v1", Kind: "DaskJob"}
	noMatch := &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	fakeClient := fake.NewClientBuilder().
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return noMatch
			},
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return noMatch
			},
		}).
		Build()

	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetClient().Return(fakeClient)

	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(gvk)
	plugin := &k8sMocks.Plugin{}
	plugin.EXPECT().BuildIdentityResource(mock.Anything, mock.Anything).Return(resource, nil)
	plugin.EXPECT().GetProperties().Return(k8s.PluginProperties{}).Maybe()

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(metadataMock("r1-a0"))

	pm := NewPluginManager("dask", plugin, kubeClient, nil)
	assert.NoError(t, pm.Finalize(context.Background(), tCtx))
	assert.NoError(t, pm.Abort(context.Background(), tCtx))
}
