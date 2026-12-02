package metrics

// Defines a common interface for timers.
type StoppableTimer interface {
	// Stops the timer and reports observation.
	Stop() float64
}

type timer struct {
	Timers []StoppableTimer
}

func (t timer) Stop() float64 {
	var res float64
	for _, timer := range t.Timers {
		res = timer.Stop()
	}

	return res
}
