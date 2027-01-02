package schedule

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

func TestFixedRateDuration(t *testing.T) {
	tests := []struct {
		name    string
		rate    *task.FixedRate
		want    time.Duration
		wantErr bool
	}{
		{name: "minutes", rate: &task.FixedRate{Value: 5, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_MINUTE}, want: 5 * time.Minute},
		{name: "largest day value", rate: &task.FixedRate{Value: 106751, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_DAY}, want: 106751 * 24 * time.Hour},
		{name: "day value overflows duration", rate: &task.FixedRate{Value: 106752, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_DAY}, wantErr: true},
		{name: "zero value", rate: &task.FixedRate{Value: 0, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_HOUR}, wantErr: true},
		{name: "unspecified unit", rate: &task.FixedRate{Value: 1}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FixedRateDuration(tt.rate)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}