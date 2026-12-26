package cache_service

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	catalog "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/catalog"
	ioMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/ioutils"
	contextutils "github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils/labeled"
	mem "github.com/flyteorg/flyte/v2/flytestdlib/storage"
	cacheservicepb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cacheservice"
	cacheservicev2 "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cacheservice/v2"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cacheservice/v2/v2connect"
	corepb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func init() {
	labeled.SetMetricKeys(contextutils.ProjectKey, contextutils.DomainKey, contextutils.WorkflowIDKey, contextutils.TaskIDKey)
}

type stubCacheService struct {
	getFunc                    func(context.Context, *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error)
	putFunc                    func(context.Context, *connect.Request[cacheservicev2.PutCacheRequest]) (*connect.Response[cacheservicepb.PutCacheResponse], error)
	getOrExtendReservationFunc func(context.Context, *connect.Request[cacheservicev2.GetOrExtendReservationRequest]) (*connect.Response[cacheservicepb.GetOrExtendReservationResponse], error)
	releaseReservationFunc     func(context.Context, *connect.Request[cacheservicev2.ReleaseReservationRequest]) (*connect.Response[cacheservicepb.ReleaseReservationResponse], error)
}

var _ v2connect.CacheServiceClient = (*stubCacheService)(nil)

func (s *stubCacheService) Get(ctx context.Context, req *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error) {
	return s.getFunc(ctx, req)
}

func (s *stubCacheService) Put(ctx context.Context, req *connect.Request[cacheservicev2.PutCacheRequest]) (*connect.Response[cacheservicepb.PutCacheResponse], error) {
	return s.putFunc(ctx, req)
}

func (s *stubCacheService) Delete(context.Context, *connect.Request[cacheservicev2.DeleteCacheRequest]) (*connect.Response[cacheservicepb.DeleteCacheResponse], error) {
	return nil, nil
}

func (s *stubCacheService) GetOrExtendReservation(ctx context.Context, req *connect.Request[cacheservicev2.GetOrExtendReservationRequest]) (*connect.Response[cacheservicepb.GetOrExtendReservationResponse], error) {
	return s.getOrExtendReservationFunc(ctx, req)
}

func (s *stubCacheService) ReleaseReservation(ctx context.Context, req *connect.Request[cacheservicev2.ReleaseReservationRequest]) (*connect.Response[cacheservicepb.ReleaseReservationResponse], error) {
	return s.releaseReservationFunc(ctx, req)
}

func TestBuildCacheKey(t *testing.T) {
	reader := ioMocks.NewInputReader(t)

	key := catalog.Key{
		Identifier: &corepb.Identifier{
			ResourceType: corepb.ResourceType_TASK,
			Project:      "project",
			Domain:       "domain",
			Name:         "task",
			Version:      "ignored",
			Org:          "org",
		},
		CacheVersion:   "cache-v1",
		TypedInterface: &corepb.TypedInterface{},
		InputReader:    reader,
	}

	cacheKey, err := buildCacheKey(context.Background(), key)
	require.NoError(t, err)
	assert.Contains(t, cacheKey, "-cache-v1")
}

func TestBuildCacheKeyIgnoresPrecomputedCacheKeyShortcut(t *testing.T) {
	reader := ioMocks.NewInputReader(t)

	key := catalog.Key{
		Identifier: &corepb.Identifier{
			ResourceType: corepb.ResourceType_TASK,
			Project:      "project",
			Domain:       "domain",
			Name:         "task",
			Version:      "ignored",
			Org:          "org",
		},
		CacheVersion:   "cache-v1",
		CacheKey:       "precomputed-key-should-not-be-used",
		TypedInterface: &corepb.TypedInterface{},
		InputReader:    reader,
	}

	cacheKey, err := buildCacheKey(context.Background(), key)
	require.NoError(t, err)
	assert.NotEqual(t, "precomputed-key-should-not-be-used", cacheKey)
	assert.Contains(t, cacheKey, "-cache-v1")
}

func TestGetMapsNotFound(t *testing.T) {
	store := newTestDataStore(t)
	client := NewWithServiceClient(&stubCacheService{
		getFunc: func(context.Context, *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error) {
			return nil, connect.NewError(connect.CodeNotFound, assert.AnError)
		},
	}, store, 0)

	_, err := client.Get(context.Background(), newCatalogKey(t))
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, grpcstatus.Code(err))
}

func TestPutUsesOutputURI(t *testing.T) {
	store := newTestDataStore(t)
	var got *cacheservicev2.PutCacheRequest

	client := NewWithServiceClient(&stubCacheService{
		putFunc: func(_ context.Context, req *connect.Request[cacheservicev2.PutCacheRequest]) (*connect.Response[cacheservicepb.PutCacheResponse], error) {
			got = req.Msg
			return connect.NewResponse(&cacheservicepb.PutCacheResponse{}), nil
		},
	}, store, 0)

	// The test DataStore is in-memory (Type: mem), so use mem:// references — its primary scheme —
	// rather than s3://, which the multi-scheme router would dial as a separate (unconfigured) backend.
	outputPrefix := mem.DataReference("mem://bucket/prefix")
	reader := ioutils.NewRemoteFileOutputReader(context.Background(), store, ioutils.NewReadOnlyOutputFilePaths(context.Background(), store, outputPrefix), 0)
	require.NoError(t, store.WriteProtobuf(context.Background(), mem.DataReference("mem://bucket/prefix/outputs.pb"), mem.Options{}, &corepb.LiteralMap{}))
	status, err := client.Put(context.Background(), newCatalogKey(t), reader, catalog.Metadata{CreatedAt: timestamppb.Now()})
	require.NoError(t, err)
	assert.Equal(t, corepb.CatalogCacheStatus_CACHE_POPULATED, status.GetCacheStatus())
	require.NotNil(t, got)
	assert.Equal(t, "mem://bucket/prefix/outputs.pb", got.GetBaseRequest().GetOutput().GetOutputUri())
}

func TestPutMapsAlreadyExists(t *testing.T) {
	ctx := context.Background()
	store := newTestDataStore(t)
	client := NewWithServiceClient(&stubCacheService{
		putFunc: func(context.Context, *connect.Request[cacheservicev2.PutCacheRequest]) (*connect.Response[cacheservicepb.PutCacheResponse], error) {
			return nil, connect.NewError(connect.CodeAlreadyExists, assert.AnError)
		},
	}, store, 0)

	outputPrefix := mem.DataReference("mem://bucket/prefix")
	reader := ioutils.NewRemoteFileOutputReader(ctx, store, ioutils.NewReadOnlyOutputFilePaths(ctx, store, outputPrefix), 0)
	require.NoError(t, store.WriteProtobuf(ctx, mem.DataReference("mem://bucket/prefix/outputs.pb"), mem.Options{}, &corepb.LiteralMap{}))

	_, err := client.Put(ctx, newCatalogKey(t), reader, catalog.Metadata{CreatedAt: timestamppb.Now()})
	require.Error(t, err)
	// Callers (e.g. the executor's cache write-back) treat AlreadyExists as "already populated"
	// by checking the gRPC status code, so the connect code must be mapped like Get does for NotFound.
	assert.Equal(t, codes.AlreadyExists, grpcstatus.Code(err))
}

func TestPutSendsMaxCacheAge(t *testing.T) {
	tests := []struct {
		name        string
		maxCacheAge time.Duration
		overwrite   bool
	}{
		{name: "put without max age", maxCacheAge: 0},
		{name: "put with max age", maxCacheAge: time.Hour},
		{name: "update without max age", maxCacheAge: 0, overwrite: true},
		{name: "update with max age", maxCacheAge: 2 * time.Hour, overwrite: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestDataStore(t)
			var got *cacheservicepb.OverwriteOutput

			client := NewWithServiceClient(&stubCacheService{
				putFunc: func(
					_ context.Context, req *connect.Request[cacheservicev2.PutCacheRequest],
				) (*connect.Response[cacheservicepb.PutCacheResponse], error) {
					got = req.Msg.GetBaseRequest().GetOverwrite()
					return connect.NewResponse(&cacheservicepb.PutCacheResponse{}), nil
				},
			}, store, tt.maxCacheAge)

			outputPrefix := mem.DataReference("mem://bucket/prefix")
			paths := ioutils.NewReadOnlyOutputFilePaths(ctx, store, outputPrefix)
			reader := ioutils.NewRemoteFileOutputReader(ctx, store, paths, 0)
			outputs := mem.DataReference("mem://bucket/prefix/outputs.pb")
			require.NoError(t, store.WriteProtobuf(ctx, outputs, mem.Options{}, &corepb.LiteralMap{}))

			write := client.Put
			if tt.overwrite {
				write = client.Update
			}
			_, err := write(ctx, newCatalogKey(t), reader, catalog.Metadata{CreatedAt: timestamppb.Now()})
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.overwrite, got.GetOverwrite())
			// The cache service only replaces an existing entry when the request carries max_age,
			// so an entry older than maxCacheAge is never refreshed without it.
			assert.Equal(t, tt.maxCacheAge > 0, got.GetMaxAge() != nil)
			assert.Equal(t, tt.maxCacheAge, got.GetMaxAge().AsDuration())
		})
	}
}

func TestGetOrExtendReservationPassesHeartbeat(t *testing.T) {
	store := newTestDataStore(t)
	client := NewWithServiceClient(&stubCacheService{
		getOrExtendReservationFunc: func(_ context.Context, req *connect.Request[cacheservicev2.GetOrExtendReservationRequest]) (*connect.Response[cacheservicepb.GetOrExtendReservationResponse], error) {
			assert.Equal(t, "owner-1", req.Msg.GetBaseRequest().GetOwnerId())
			assert.Equal(t, 5*time.Second, req.Msg.GetBaseRequest().GetHeartbeatInterval().AsDuration())
			return connect.NewResponse(&cacheservicepb.GetOrExtendReservationResponse{
				Reservation: &cacheservicepb.Reservation{
					Key:               req.Msg.GetBaseRequest().GetKey(),
					OwnerId:           req.Msg.GetBaseRequest().GetOwnerId(),
					HeartbeatInterval: durationpb.New(5 * time.Second),
				},
			}), nil
		},
	}, store, 0)

	reservation, err := client.GetOrExtendReservation(context.Background(), newCatalogKey(t), "owner-1", 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "owner-1", reservation.GetOwnerId())
}

func TestReservationCache(t *testing.T) {
	client := &Client{}
	entry := catalog.ReservationCache{
		Timestamp:         time.Now(),
		ReservationStatus: corepb.CatalogReservation_RESERVATION_ACQUIRED,
	}

	client.UpdateReservationCache("owner-1", entry)
	assert.Equal(t, entry, client.GetReservationCache("owner-1"))
}

func TestCacheHitSourceRequiresRecordedAttempt(t *testing.T) {
	for _, tt := range []struct {
		name, run, action, retry string
		wantSource               bool
		wantRetry                uint32
	}{
		{name: "first attempt", run: "prior-run", action: "producer", retry: "0", wantSource: true},
		{name: "retry", run: "prior-run", action: "producer", retry: "2", wantSource: true, wantRetry: 2},
		{name: "missing run", action: "producer", retry: "0"},
		{name: "missing action", run: "prior-run", retry: "0"},
		{name: "missing attempt", run: "prior-run", action: "producer"},
		{name: "invalid attempt", run: "prior-run", action: "producer", retry: "0x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			md := &cacheservicepb.Metadata{
				SourceIdentifier: newCatalogKey(t).Identifier,
				KeyMap: &cacheservicepb.KeyMapMetadata{Values: map[string]string{
					ExecNameKey: tt.run, ExecNodeIDKey: tt.action, ExecTaskAttemptKey: tt.retry,
				}},
			}
			source, err := getSourceFromMetadata(md)
			require.NoError(t, err)
			if !tt.wantSource {
				assert.Nil(t, source)
				return
			}
			require.NotNil(t, source)
			assert.Equal(t, tt.wantRetry, source.GetRetryAttempt())
			assert.Equal(t, tt.run, source.GetNodeExecutionId().GetExecutionId().GetName())
			assert.Equal(t, tt.action, source.GetNodeExecutionId().GetNodeId())
		})
	}
}

func TestGetRespectsMaxCacheAge(t *testing.T) {
	store := newTestDataStore(t)
	key := newCatalogKey(t)
	client := NewWithServiceClient(&stubCacheService{
		getFunc: func(context.Context, *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error) {
			return connect.NewResponse(&cacheservicepb.GetCacheResponse{
				Output: &cacheservicepb.CachedOutput{
					Output: &cacheservicepb.CachedOutput_OutputUri{
						OutputUri: "s3://bucket/prefix/outputs.pb",
					},
					Metadata: &cacheservicepb.Metadata{
						SourceIdentifier: key.Identifier,
						LastUpdatedAt:    timestamppb.New(time.Now().Add(-2 * time.Hour)),
					},
				},
			}), nil
		},
	}, store, time.Hour)

	_, err := client.Get(context.Background(), key)
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, grpcstatus.Code(err))
}

func TestGetKeyMaxCacheAgeOverridesClientDefault(t *testing.T) {
	tests := []struct {
		name        string
		clientAge   time.Duration
		keyAge      *time.Duration
		expectedHit bool
	}{
		{name: "unset key age falls back to client default", clientAge: time.Hour, expectedHit: false},
		{name: "longer key age keeps entry", clientAge: time.Hour, keyAge: durationPtr(3 * time.Hour), expectedHit: true},
		{name: "shorter key age expires entry", clientAge: 0, keyAge: durationPtr(30 * time.Minute), expectedHit: false},
		{name: "zero key age disables expiry", clientAge: time.Hour, keyAge: durationPtr(0), expectedHit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestDataStore(t)
			key := newCatalogKey(t)
			key.MaxCacheAge = tt.keyAge
			client := NewWithServiceClient(&stubCacheService{
				getFunc: func(context.Context, *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error) {
					return connect.NewResponse(&cacheservicepb.GetCacheResponse{
						Output: &cacheservicepb.CachedOutput{
							Output: &cacheservicepb.CachedOutput_OutputLiterals{OutputLiterals: &corepb.LiteralMap{}},
							Metadata: &cacheservicepb.Metadata{
								SourceIdentifier: key.Identifier,
								LastUpdatedAt:    timestamppb.New(time.Now().Add(-2 * time.Hour)),
							},
						},
					}), nil
				},
			}, store, tt.clientAge)

			entry, err := client.Get(context.Background(), key)
			if tt.expectedHit {
				require.NoError(t, err)
				assert.Equal(t, corepb.CatalogCacheStatus_CACHE_HIT, entry.GetStatus().GetCacheStatus())
			} else {
				require.Error(t, err)
				assert.Equal(t, codes.NotFound, grpcstatus.Code(err))
			}
		})
	}
}

func TestPutKeyMaxCacheAgeOverridesClientDefault(t *testing.T) {
	tests := []struct {
		name      string
		clientAge time.Duration
		keyAge    *time.Duration
		expected  time.Duration
	}{
		{name: "unset key age falls back to client default", clientAge: time.Hour, expected: time.Hour},
		{name: "key age replaces client default", clientAge: time.Hour, keyAge: durationPtr(30 * time.Minute), expected: 30 * time.Minute},
		{name: "key age applies without client default", clientAge: 0, keyAge: durationPtr(2 * time.Hour), expected: 2 * time.Hour},
		{name: "zero key age sends no max age", clientAge: time.Hour, keyAge: durationPtr(0), expected: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestDataStore(t)
			var got *cacheservicepb.OverwriteOutput

			client := NewWithServiceClient(&stubCacheService{
				putFunc: func(
					_ context.Context, req *connect.Request[cacheservicev2.PutCacheRequest],
				) (*connect.Response[cacheservicepb.PutCacheResponse], error) {
					got = req.Msg.GetBaseRequest().GetOverwrite()
					return connect.NewResponse(&cacheservicepb.PutCacheResponse{}), nil
				},
			}, store, tt.clientAge)

			paths := ioutils.NewReadOnlyOutputFilePaths(ctx, store, mem.DataReference("mem://bucket/prefix"))
			reader := ioutils.NewRemoteFileOutputReader(ctx, store, paths, 0)
			require.NoError(t, store.WriteProtobuf(ctx, mem.DataReference("mem://bucket/prefix/outputs.pb"), mem.Options{}, &corepb.LiteralMap{}))

			key := newCatalogKey(t)
			key.MaxCacheAge = tt.keyAge
			_, err := client.Put(ctx, key, reader, catalog.Metadata{CreatedAt: timestamppb.Now()})
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.expected > 0, got.GetMaxAge() != nil)
			assert.Equal(t, tt.expected, got.GetMaxAge().AsDuration())
		})
	}
}

func durationPtr(d time.Duration) *time.Duration {
	return &d
}

func newCatalogKey(t *testing.T) catalog.Key {
	reader := ioMocks.NewInputReader(t)

	return catalog.Key{
		Identifier: &corepb.Identifier{
			ResourceType: corepb.ResourceType_TASK,
			Project:      "project",
			Domain:       "domain",
			Name:         "task",
			Version:      "v1",
			Org:          "org",
		},
		CacheVersion:   "cache-v1",
		TypedInterface: &corepb.TypedInterface{},
		InputReader:    reader,
	}
}

func newTestDataStore(t *testing.T) *mem.DataStore {
	t.Helper()

	store, err := mem.NewDataStore(&mem.Config{
		Type: mem.TypeMemory,
	}, promutils.NewTestScope())
	require.NoError(t, err)
	return store
}

func TestGetTreatsMissingLastUpdatedAtAsExpired(t *testing.T) {
	store := newTestDataStore(t)
	key := newCatalogKey(t)
	key.MaxCacheAge = durationPtr(time.Hour)
	client := NewWithServiceClient(&stubCacheService{
		getFunc: func(context.Context, *connect.Request[cacheservicev2.GetCacheRequest]) (*connect.Response[cacheservicepb.GetCacheResponse], error) {
			return connect.NewResponse(&cacheservicepb.GetCacheResponse{
				Output: &cacheservicepb.CachedOutput{
					Output:   &cacheservicepb.CachedOutput_OutputLiterals{OutputLiterals: &corepb.LiteralMap{}},
					Metadata: &cacheservicepb.Metadata{SourceIdentifier: key.Identifier},
				},
			}), nil
		},
	}, store, 0)

	_, err := client.Get(context.Background(), key)
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, grpcstatus.Code(err))
}
