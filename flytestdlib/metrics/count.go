package metrics

import (
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
)

type SuccessAndFailureCounter struct {
	success promutils.Counter
	failure promutils.Counter
}

func (c SuccessAndFailureCounter) Inc(err *error) {
	if err != nil && *err != nil {
		c.failure.Inc()
	} else {
		c.success.Inc()
	}
}

func NewSuccessAndFailureCounter(scope promutils.Scope) SuccessAndFailureCounter {
	return SuccessAndFailureCounter{
		success: scope.MustNewCounter("success", "Number of successful events handled"),
		failure: scope.MustNewCounter("failure", "Number of failed events handled"),
	}
}

type SuccessAndFailureCounterVec struct {
	success *promutils.CounterVec
	failure *promutils.CounterVec
}

func (c SuccessAndFailureCounterVec) Inc(err *error, labels map[string]string) {
	if err != nil && *err != nil {
		c.failure.With(labels).Inc()
	} else {
		c.success.With(labels).Inc()
	}
}

func NewSuccessAndFailureCounterVec(scope promutils.Scope, labels ...string) SuccessAndFailureCounterVec {
	return SuccessAndFailureCounterVec{
		success: scope.MustNewCounterVec("success", "Number of successful events handled", labels...),
		failure: scope.MustNewCounterVec("failure", "Number of failed events handled", labels...),
	}
}
