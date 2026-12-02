package metrics

type SuccessAndFailureCounter struct {
	success Counter
	failure Counter
}

func (c SuccessAndFailureCounter) Inc(err *error) {
	if err != nil && *err != nil {
		c.failure.Inc()
	} else {
		c.success.Inc()
	}
}

func NewSuccessAndFailureCounter(scope Scope) SuccessAndFailureCounter {
	return SuccessAndFailureCounter{
		success: scope.MustNewCounter("success", "Number of successful events handled"),
		failure: scope.MustNewCounter("failure", "Number of failed events handled"),
	}
}

type SuccessAndFailureCounterVec struct {
	success *CounterVec
	failure *CounterVec
}

func (c SuccessAndFailureCounterVec) Inc(err *error, labels map[string]string) {
	if err != nil && *err != nil {
		c.failure.With(labels).Inc()
	} else {
		c.success.With(labels).Inc()
	}
}

func NewSuccessAndFailureCounterVec(scope Scope, labels ...string) SuccessAndFailureCounterVec {
	return SuccessAndFailureCounterVec{
		success: scope.MustNewCounterVec("success", "Number of successful events handled", labels...),
		failure: scope.MustNewCounterVec("failure", "Number of failed events handled", labels...),
	}
}
