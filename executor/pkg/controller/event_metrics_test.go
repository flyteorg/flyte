package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
)

// newTestMetrics returns TaskAction metrics wired to a manual reader.
func newTestMetrics(t *testing.T) (*taskActionMetrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	m, err := registerTaskActionMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)), nil)
	require.NoError(t, err)
	return m, reader
}

// counterValues returns the data points of the named Int64Counter, keyed by the values
// of keys joined with "/" (an empty value for a missing attribute). A counter with no
// data points returns an empty map.
func counterValues(t *testing.T, reader *sdkmetric.ManualReader, name string, keys ...string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "%s must be an Int64Counter", name)
			for _, dp := range sum.DataPoints {
				parts := make([]string, len(keys))
				for i, k := range keys {
					if v, ok := dp.Attributes.Value(attribute.Key(k)); ok {
						parts[i] = v.AsString()
					}
				}
				got[strings.Join(parts, "/")] += dp.Value
			}
		}
	}
	return got
}

func TestEmitK8sEventCountsCreates(t *testing.T) {
	ctx := context.Background()
	running := common.ActionPhase_ACTION_PHASE_RUNNING
	queued := common.ActionPhase_ACTION_PHASE_QUEUED
	eventsGR := schema.GroupResource{Group: "events.k8s.io", Resource: "events"}

	tests := []struct {
		name   string
		mode   K8sEventMode
		client func() client.WithWatch
		emits  int
		want   map[string]int64
	}{
		{
			name:   "a created Event is counted as created",
			mode:   K8sEventAll,
			client: func() client.WithWatch { return fake.NewClientBuilder().Build() },
			emits:  1,
			want:   map[string]int64{"created/": 1},
		},
		{
			name:   "a retried reconcile is counted as already_exists, not failed",
			mode:   K8sEventAll,
			client: func() client.WithWatch { return fake.NewClientBuilder().Build() },
			emits:  2,
			want:   map[string]int64{"created/": 1, "already_exists/": 1},
		},
		{
			name: "a failure a retry can fix is counted as failed, with its reason",
			mode: K8sEventAll,
			client: func() client.WithWatch {
				return failEventCreate(1, apierrors.NewServiceUnavailable("apiserver unavailable"))
			},
			emits: 1,
			want:  map[string]int64{"failed/ServiceUnavailable": 1},
		},
		{
			name: "a failure a retry cannot fix is counted as dropped, with its reason",
			mode: K8sEventAll,
			client: func() client.WithWatch {
				return failEventCreate(1, apierrors.NewForbidden(eventsGR, "uid-1.1.running.0", errors.New("no RBAC")))
			},
			emits: 1,
			want:  map[string]int64{"dropped/Forbidden": 1},
		},
		{
			name:   "an error that is not an API status has reason Unknown",
			mode:   K8sEventAll,
			client: func() client.WithWatch { return failEventCreate(1, errors.New("connection refused")) },
			emits:  1,
			want:   map[string]int64{"failed/Unknown": 1},
		},
		{
			name:   "an action event the mode skips is not counted",
			mode:   K8sEventTerminal,
			client: func() client.WithWatch { return fake.NewClientBuilder().Build() },
			emits:  1,
			want:   map[string]int64{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, reader := newTestMetrics(t)
			r := &TaskActionReconciler{Client: tt.client(), K8sEventMode: tt.mode, metrics: m}

			for i := 0; i < tt.emits; i++ {
				_ = r.emitK8sEvent(ctx, testTaskAction(), testActionEvent(running, 0), queued)
			}

			assert.Equal(t, tt.want, counterValues(t, reader, "taskaction.k8s_event.creates", "outcome", "reason"))
		})
	}
}
