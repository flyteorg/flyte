package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func newRateTrigger(t *testing.T, rate *task.FixedRate, updatedAt time.Time) *models.Trigger {
	t.Helper()
	spec, err := proto.Marshal(&task.TriggerAutomationSpec{
		Type: task.TriggerAutomationSpecType_TYPE_SCHEDULE,
		Automation: &task.TriggerAutomationSpec_Schedule{
			Schedule: &task.Schedule{Expression: &task.Schedule_Rate{Rate: rate}},
		},
	})
	require.NoError(t, err)
	return &models.Trigger{AutomationSpec: spec, UpdatedAt: updatedAt}
}

// A fixed rate whose duration does not fit in time.Duration used to wrap to a
// negative delay, making StartTime loop forever and hang the scheduler.
func TestFixedRateOverflowIsRejected(t *testing.T) {
	trigger := newRateTrigger(t, &task.FixedRate{
		Value:     200000,
		Unit:      task.FixedRateUnit_FIXED_RATE_UNIT_DAY,
		StartTime: timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
	}, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	_, err := ParseSchedule(trigger)
	require.Error(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := StartTime(trigger)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("StartTime did not return for an overflowing fixed rate")
	}
}

func TestFixedRateStartTimeAdvancesPastLastExecution(t *testing.T) {
	trigger := newRateTrigger(t, &task.FixedRate{
		Value:     1,
		Unit:      task.FixedRateUnit_FIXED_RATE_UNIT_DAY,
		StartTime: timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
	}, time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC))

	st, err := StartTime(trigger)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), st)
}
