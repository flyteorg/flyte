package schedule

import (
	"fmt"
	"math"
	"time"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

// FixedRateDuration converts a FixedRate proto to a time.Duration. It rejects
// values whose duration does not fit in a time.Duration, which would otherwise
// wrap around to a negative or tiny interval.
func FixedRateDuration(rate *task.FixedRate) (time.Duration, error) {
	var unit time.Duration
	switch rate.GetUnit() {
	case task.FixedRateUnit_FIXED_RATE_UNIT_MINUTE:
		unit = time.Minute
	case task.FixedRateUnit_FIXED_RATE_UNIT_HOUR:
		unit = time.Hour
	case task.FixedRateUnit_FIXED_RATE_UNIT_DAY:
		unit = 24 * time.Hour
	default:
		return 0, fmt.Errorf("unsupported fixed rate unit %v", rate.GetUnit())
	}
	value := rate.GetValue()
	if value == 0 {
		return 0, fmt.Errorf("fixed rate value must be greater than 0")
	}
	if int64(value) > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("fixed rate %d %v is too large; maximum is %d", value, rate.GetUnit(), math.MaxInt64/int64(unit))
	}
	return time.Duration(value) * unit, nil
}
