package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	executorplugin "github.com/flyteorg/flyte/v2/executor/pkg/plugin"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/catalog"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/ioutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cacheservice"
	corepb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type stubCatalogClient struct {
	getFunc                    func(context.Context, catalog.Key) (catalog.Entry, error)
	getOrExtendReservationFunc func(context.Context, catalog.Key, string, time.Duration) (*cacheservice.Reservation, error)
	putFunc                    func(context.Context, catalog.Key, io.OutputReader, catalog.Metadata) (catalog.Status, error)
	updateFunc                 func(context.Context, catalog.Key, io.OutputReader, catalog.Metadata) (catalog.Status, error)
	releaseReservationFunc     func(context.Context, catalog.Key, string) error
}

func (s *stubCatalogClient) Get(ctx context.Context, key catalog.Key) (catalog.Entry, error) {
	return s.getFunc(ctx, key)
}

func (s *stubCatalogClient) GetOrExtendReservation(ctx context.Context, key catalog.Key, ownerID string, heartbeatInterval time.Duration) (*cacheservice.Reservation, error) {
	return s.getOrExtendReservationFunc(ctx, key, ownerID, heartbeatInterval)
}

func (s *stubCatalogClient) Put(ctx context.Context, key catalog.Key, reader io.OutputReader, metadata catalog.Metadata) (catalog.Status, error) {
	return s.putFunc(ctx, key, reader, metadata)
}

func (s *stubCatalogClient) Update(ctx context.Context, key catalog.Key, reader io.OutputReader, metadata catalog.Metadata) (catalog.Status, error) {
	if s.updateFunc == nil {
		return catalog.Status{}, nil
	}
	return s.updateFunc(ctx, key, reader, metadata)
}

func (s *stubCatalogClient) ReleaseReservation(ctx context.Context, key catalog.Key, ownerID string) error {
	return s.releaseReservationFunc(ctx, key, ownerID)
}

func (s *stubCatalogClient) GetReservationCache(string) catalog.ReservationCache {
	return catalog.ReservationCache{}
}

func (s *stubCatalogClient) UpdateReservationCache(string, catalog.ReservationCache) {}

func TestBuildTaskCacheConfig(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	cfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, cfg.key.CacheKey)
	assert.Equal(t, taskAction.Spec.CacheKey, cfg.key.CacheVersion)
	assert.Equal(t, []string{"ignored_input"}, cfg.key.CacheIgnoreInputVars)
	assert.True(t, cfg.serializable)
	assert.Equal(t, "default/cacheable-action", cfg.ownerID)
}

func TestBuildTaskCacheConfigCacheMaxAge(t *testing.T) {
	tests := []struct {
		name     string
		maxAge   *durationpb.Duration
		expected *time.Duration
	}{
		{name: "unset uses client default", maxAge: nil, expected: nil},
		{name: "zero disables expiry", maxAge: durationpb.New(0), expected: durationPtr(0)},
		{name: "negative uses client default", maxAge: durationpb.New(-5 * time.Second), expected: nil},
		{name: "task age is carried on the key", maxAge: durationpb.New(90 * time.Minute), expected: durationPtr(90 * time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ensureTestMetricKeys()
			ctx := context.Background()
			taskAction, dataStore := newCacheableTaskAction(t, true, false)

			taskTemplate := &corepb.TaskTemplate{}
			require.NoError(t, proto.Unmarshal(taskAction.Spec.TaskTemplate, taskTemplate))
			taskTemplate.GetMetadata().CacheMaxAge = tt.maxAge
			templateBytes, err := proto.Marshal(taskTemplate)
			require.NoError(t, err)
			taskAction.Spec.TaskTemplate = templateBytes

			tCtx := newTaskExecutionContext(t, taskAction, dataStore)
			cfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tt.expected, cfg.key.MaxCacheAge)
		})
	}
}

func durationPtr(d time.Duration) *time.Duration {
	return &d
}

func TestHandleCacheBeforeExecutionHit(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, false)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)
	expected := &corepb.LiteralMap{
		Literals: map[string]*corepb.Literal{
			"o0": {
				Value: &corepb.Literal_Scalar{
					Scalar: &corepb.Scalar{
						Value: &corepb.Scalar_Primitive{
							Primitive: &corepb.Primitive{Value: &corepb.Primitive_StringValue{StringValue: "cached"}},
						},
					},
				},
			},
		},
	}

	source := &corepb.CatalogMetadata{SourceExecution: &corepb.CatalogMetadata_SourceTaskExecution{
		SourceTaskExecution: &corepb.TaskExecutionIdentifier{
			NodeExecutionId: &corepb.NodeExecutionIdentifier{
				ExecutionId: &corepb.WorkflowExecutionIdentifier{Org: "org", Project: "project", Domain: "domain", Name: "earlier-run"},
				NodeId:      "producer",
			},
			RetryAttempt: 2,
		},
	}}

	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				return catalog.NewCatalogEntry(ioutils.NewInMemoryOutputReader(expected, nil, nil), catalog.NewStatus(corepb.CatalogCacheStatus_CACHE_HIT, source)), nil
			},
		},
	}

	transition, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, false)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, pluginsCore.PhaseSuccess, transition.Info().Phase())
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_HIT, transition.Info().Info().ExternalResources[0].CacheStatus)

	event := r.buildActionEvent(ctx, taskAction, transition.Info())
	got := event.GetCacheMetadata().GetSourceActionAttempt()
	require.NotNil(t, got)
	assert.Equal(t, uint32(3), got.GetAttempt())
	assert.Equal(t, "producer", got.GetActionId().GetName())
	run := got.GetActionId().GetRun()
	assert.Equal(t, "earlier-run", run.GetName())
	assert.Equal(t, "project", run.GetProject())
	assert.Equal(t, "domain", run.GetDomain())
	assert.Equal(t, "org", run.GetOrg())

	actual := &corepb.LiteralMap{}
	require.NoError(t, dataStore.ReadProtobuf(ctx, tCtx.OutputWriter().GetOutputPath(), actual))
	assert.True(t, proto.Equal(expected, actual))
}

func TestHandleCacheBeforeExecutionWaitingForReservation(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				return catalog.Entry{}, grpcstatus.Error(codes.NotFound, "miss")
			},
			getOrExtendReservationFunc: func(_ context.Context, _ catalog.Key, ownerID string, heartbeat time.Duration) (*cacheservice.Reservation, error) {
				// This reconciler leaves RequeueDuration unset, so the heartbeat
				// falls back to the default requeue duration.
				assert.Equal(t, TaskActionDefaultRequeueDuration, heartbeat)
				assert.Equal(t, "default/cacheable-action", ownerID)
				return &cacheservice.Reservation{OwnerId: "default/other-action"}, nil
			},
		},
	}

	transition, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, false)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, pluginsCore.PhaseWaitingForCache, transition.Info().Phase())
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_MISS, transition.Info().Info().ExternalResources[0].CacheStatus)
}

// The reservation lease has to track the requeue duration. If it did not, an
// operator who raised the requeue duration would have reservations expire before
// the next reconcile and another owner could take them.
func TestHandleCacheBeforeExecutionReservationHeartbeatTracksRequeueDuration(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	const configuredRequeue = 45 * time.Second
	var gotHeartbeat time.Duration

	r := &TaskActionReconciler{
		DataStore:       dataStore,
		RequeueDuration: configuredRequeue,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				return catalog.Entry{}, grpcstatus.Error(codes.NotFound, "miss")
			},
			getOrExtendReservationFunc: func(_ context.Context, _ catalog.Key, _ string, heartbeat time.Duration) (*cacheservice.Reservation, error) {
				gotHeartbeat = heartbeat
				return &cacheservice.Reservation{OwnerId: "default/other-action"}, nil
			},
		},
	}

	_, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, false)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, configuredRequeue, gotHeartbeat)
}

func TestRequeueDurationFallsBackToDefault(t *testing.T) {
	tests := []struct {
		name string
		set  time.Duration
		want time.Duration
	}{
		{name: "unset", set: 0, want: TaskActionDefaultRequeueDuration},
		{name: "negative", set: -1 * time.Second, want: TaskActionDefaultRequeueDuration},
		{name: "configured", set: 45 * time.Second, want: 45 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &TaskActionReconciler{RequeueDuration: tt.set}
			assert.Equal(t, tt.want, r.requeueDuration())
			assert.Equal(t, tt.want, r.cacheReservationHeartbeat())
		})
	}
}

func TestHandleCacheBeforeExecutionMissWithoutSerializableSkipsReservation(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, false)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				return catalog.Entry{}, grpcstatus.Error(codes.NotFound, "miss")
			},
			getOrExtendReservationFunc: func(context.Context, catalog.Key, string, time.Duration) (*cacheservice.Reservation, error) {
				t.Fatal("reservation should not be requested for non-serializable cache")
				return nil, nil
			},
		},
	}

	transition, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, false)
	require.NoError(t, err)
	require.False(t, handled)
	assert.Equal(t, pluginsCore.UnknownTransition, transition)
}

func TestHandleCacheBeforeExecutionRunningSkipsGet(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	// non-serializable cacheable action already RUNNING: the cache-hit lookup must be skipped.
	taskAction, dataStore := newCacheableTaskAction(t, true, false)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				t.Fatal("Catalog.Get must not be called for an already-running action")
				return catalog.Entry{}, nil
			},
		},
	}

	transition, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, true)
	require.NoError(t, err)
	require.False(t, handled) // falls through to plugin.Handle
	assert.Equal(t, pluginsCore.UnknownTransition, transition)
}

func TestHandleCacheAfterExecutionWritesBackAndReleasesReservation(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)
	require.NoError(t, tCtx.OutputWriter().Put(ctx, ioutils.NewInMemoryOutputReader(&corepb.LiteralMap{}, nil, nil)))

	putCalled := false
	released := false
	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				return catalog.Entry{}, nil
			},
			putFunc: func(_ context.Context, key catalog.Key, reader io.OutputReader, metadata catalog.Metadata) (catalog.Status, error) {
				putCalled = true
				assert.Empty(t, key.CacheKey)
				assert.Equal(t, taskAction.Spec.CacheKey, key.CacheVersion)
				assert.Equal(t, "task-name", metadata.TaskExecutionIdentifier.GetTaskId().GetName())
				return catalog.NewStatus(corepb.CatalogCacheStatus_CACHE_POPULATED, nil), nil
			},
			releaseReservationFunc: func(_ context.Context, _ catalog.Key, ownerID string) error {
				released = true
				assert.Equal(t, "default/cacheable-action", ownerID)
				return nil
			},
		},
	}

	transition := pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(&pluginsCore.TaskInfo{}))
	transition, err := r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, transition, false)
	require.NoError(t, err)
	assert.True(t, putCalled)
	assert.True(t, released)
	require.Len(t, transition.Info().Info().ExternalResources, 1)
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_POPULATED, transition.Info().Info().ExternalResources[0].CacheStatus)
}

func TestHandleCacheAfterExecutionReleasesReservationOnFailure(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	released := false
	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			releaseReservationFunc: func(_ context.Context, _ catalog.Key, ownerID string) error {
				released = true
				assert.Equal(t, "default/cacheable-action", ownerID)
				return nil
			},
		},
	}

	transition := pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("User", "boom", &pluginsCore.TaskInfo{}))
	_, err := r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, transition, false)
	require.NoError(t, err)
	assert.True(t, released)
}

func TestHandleCacheAfterExecutionKeepsReservationWhileAttemptIsRetried(t *testing.T) {
	tests := []struct {
		name           string
		phase          pluginsCore.PhaseInfo
		attempts       uint32
		systemFailures uint32
		wantReleased   bool
	}{
		{
			name:     "user retryable failure with attempts left",
			phase:    pluginsCore.PhaseInfoRetryableFailure("User", "boom", &pluginsCore.TaskInfo{}),
			attempts: 1,
		},
		{
			name:     "system retryable failure within budget",
			phase:    pluginsCore.PhaseInfoSystemRetryableFailure("System", "boom", &pluginsCore.TaskInfo{}),
			attempts: 1,
		},
		{
			name:         "user retryable failure on the last attempt",
			phase:        pluginsCore.PhaseInfoRetryableFailure("User", "boom", &pluginsCore.TaskInfo{}),
			attempts:     2,
			wantReleased: true,
		},
		{
			name:           "system retryable failure past the budget",
			phase:          pluginsCore.PhaseInfoSystemRetryableFailure("System", "boom", &pluginsCore.TaskInfo{}),
			attempts:       1,
			systemFailures: DefaultMaxSystemFailures,
			wantReleased:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ensureTestMetricKeys()
			ctx := context.Background()
			taskAction, dataStore := newCacheableTaskAction(t, true, true)
			taskTemplate := &corepb.TaskTemplate{}
			require.NoError(t, proto.Unmarshal(taskAction.Spec.TaskTemplate, taskTemplate))
			taskTemplate.GetMetadata().Retries = &corepb.RetryStrategy{Retries: 1}
			templateBytes, err := proto.Marshal(taskTemplate)
			require.NoError(t, err)
			taskAction.Spec.TaskTemplate = templateBytes
			taskAction.Status.Attempts = tt.attempts
			taskAction.Status.SystemFailures = tt.systemFailures
			tCtx := newTaskExecutionContext(t, taskAction, dataStore)

			released := false
			r := &TaskActionReconciler{
				DataStore: dataStore,
				Catalog: &stubCatalogClient{
					releaseReservationFunc: func(context.Context, catalog.Key, string) error {
						released = true
						return nil
					},
				},
			}

			_, err = r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, pluginsCore.DoTransition(tt.phase), false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantReleased, released)
		})
	}
}

func TestHandleCacheBeforeExecutionOverwriteSkipsLookupAndReservation(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	taskAction.Spec.OverwriteCache = true
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getFunc: func(context.Context, catalog.Key) (catalog.Entry, error) {
				t.Fatal("Catalog.Get must not be called when overwriting the cache")
				return catalog.Entry{}, nil
			},
			getOrExtendReservationFunc: func(context.Context, catalog.Key, string, time.Duration) (*cacheservice.Reservation, error) {
				t.Fatal("reservation must not be requested when overwriting the cache")
				return nil, nil
			},
		},
	}

	transition, handled, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, false)
	require.NoError(t, err)
	require.False(t, handled)
	assert.Equal(t, pluginsCore.UnknownTransition, transition)
}

func TestHandleCacheAfterExecutionOverwriteReplacesEntry(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	taskAction.Spec.OverwriteCache = true
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)
	require.NoError(t, tCtx.OutputWriter().Put(ctx, ioutils.NewInMemoryOutputReader(&corepb.LiteralMap{}, nil, nil)))

	updated := false
	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			putFunc: func(context.Context, catalog.Key, io.OutputReader, catalog.Metadata) (catalog.Status, error) {
				t.Fatal("Catalog.Put keeps an existing entry, so overwriting must use Update")
				return catalog.Status{}, nil
			},
			updateFunc: func(_ context.Context, key catalog.Key, _ io.OutputReader, _ catalog.Metadata) (catalog.Status, error) {
				updated = true
				assert.Equal(t, taskAction.Spec.CacheKey, key.CacheVersion)
				return catalog.NewStatus(corepb.CatalogCacheStatus_CACHE_POPULATED, nil), nil
			},
			releaseReservationFunc: func(context.Context, catalog.Key, string) error {
				t.Fatal("an overwriting task holds no reservation to release")
				return nil
			},
		},
	}

	transition := pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(&pluginsCore.TaskInfo{}))
	transition, err := r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, transition, false)
	require.NoError(t, err)
	assert.True(t, updated)
	require.Len(t, transition.Info().Info().ExternalResources, 1)
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_POPULATED, transition.Info().Info().ExternalResources[0].CacheStatus)
}

func TestHandleCacheAfterExecutionOverwriteReportsSkippedUntilSuccess(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	taskAction.Spec.OverwriteCache = true
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	r := &TaskActionReconciler{DataStore: dataStore, Catalog: &stubCatalogClient{}}

	transition := pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure("User", "boom", &pluginsCore.TaskInfo{}))
	transition, err := r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, transition, false)
	require.NoError(t, err)
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_SKIPPED, observedCacheStatus(transition.Info().Info()))
}

func TestTimeoutMaintainsSerializedCacheReservationUntilTerminal(t *testing.T) {
	ensureTestMetricKeys()
	ctx := context.Background()
	taskAction, dataStore := newCacheableTaskAction(t, true, true)
	tCtx := newTaskExecutionContext(t, taskAction, dataStore)

	extended := 0
	released := 0
	r := &TaskActionReconciler{
		DataStore: dataStore,
		Catalog: &stubCatalogClient{
			getOrExtendReservationFunc: func(_ context.Context, _ catalog.Key, ownerID string, heartbeat time.Duration) (*cacheservice.Reservation, error) {
				extended++
				assert.Equal(t, "default/cacheable-action", ownerID)
				assert.Equal(t, TaskActionDefaultRequeueDuration, heartbeat)
				return &cacheservice.Reservation{OwnerId: ownerID}, nil
			},
			releaseReservationFunc: func(_ context.Context, _ catalog.Key, ownerID string) error {
				released++
				assert.Equal(t, "default/cacheable-action", ownerID)
				return nil
			},
		},
	}

	require.NoError(t, r.maintainCacheReservation(ctx, taskAction, tCtx))
	require.NoError(t, r.maintainCacheReservation(ctx, taskAction, tCtx))
	assert.Equal(t, 2, extended)
	assert.Zero(t, released)

	require.NoError(t, r.releaseTaskCacheReservation(ctx, taskAction, tCtx))
	assert.Equal(t, 1, released)
}

func newCacheableTaskAction(t *testing.T, discoverable bool, serializable bool) (*flyteorgv1.TaskAction, *storage.DataStore) {
	t.Helper()

	dataStore, err := storage.NewDataStore(&storage.Config{Type: storage.TypeMemory}, promutils.NewTestScope())
	require.NoError(t, err)

	taskTemplate := &corepb.TaskTemplate{
		Id: &corepb.Identifier{
			ResourceType: corepb.ResourceType_TASK,
			Project:      "project",
			Domain:       "domain",
			Name:         "task-name",
			Version:      "task-version",
		},
		Type: "python",
		Metadata: &corepb.TaskMetadata{
			Discoverable:         discoverable,
			DiscoveryVersion:     "discovery-v1",
			CacheSerializable:    serializable,
			CacheIgnoreInputVars: []string{"ignored_input"},
			Runtime: &corepb.RuntimeMetadata{
				Type: corepb.RuntimeMetadata_FLYTE_SDK,
			},
		},
		Interface: &corepb.TypedInterface{},
		Target: &corepb.TaskTemplate_Container{
			Container: &corepb.Container{
				Image:   "python:3.11",
				Command: []string{"echo"},
			},
		},
	}
	taskTemplateBytes, err := proto.Marshal(taskTemplate)
	require.NoError(t, err)

	taskAction := &flyteorgv1.TaskAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cacheable-action",
			Namespace: "default",
		},
		Spec: flyteorgv1.TaskActionSpec{
			RunName:       "run-name",
			Project:       "project",
			Domain:        "domain",
			ActionName:    "action-name",
			InputURI:      "mem://bucket/inputs.pb",
			RunOutputBase: "mem://bucket/run-output",
			CacheKey:      "precomputed-cache-key",
			TaskType:      "python",
			TaskTemplate:  taskTemplateBytes,
		},
	}
	return taskAction, dataStore
}

func newTaskExecutionContext(t *testing.T, taskAction *flyteorgv1.TaskAction, dataStore *storage.DataStore) pluginsCore.TaskExecutionContext {
	t.Helper()

	err := dataStore.WriteProtobuf(context.Background(), storage.DataReference(taskAction.Spec.InputURI), storage.Options{}, &corepb.LiteralMap{})
	require.NoError(t, err)

	tCtx, err := executorplugin.NewTaskExecutionContext(
		taskAction,
		dataStore,
		executorplugin.NewPluginStateManager(nil, 0),
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	return tCtx
}
