/*
Copyright 2016 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package promutils

import (
	"k8s.io/client-go/util/workqueue"
)

func init() {
	provider := workqueueMetricsProvider{}
	workqueue.SetProvider(provider)
}

type workqueueMetricsProvider struct{}

func (workqueueMetricsProvider) NewLongestRunningProcessorSecondsMetric(name string) workqueue.SettableGaugeMetric {
	return NewScope(name).MustNewGauge("longest_running_processor_s", "Elapsed time in seconds of the longest-running processor in workqueue "+name)
}

func (workqueueMetricsProvider) NewUnfinishedWorkSecondsMetric(name string) workqueue.SettableGaugeMetric {
	return NewScope(name).MustNewGauge("unfinished_work_s", "How many seconds of work in progress in workqueue: "+name)
}

func (workqueueMetricsProvider) NewLongestRunningProcessorMicrosecondsMetric(name string) workqueue.SettableGaugeMetric {
	return NewScope(name).MustNewGauge("longest_running_processor_us", "How many microseconds longest running processor from workqueue "+name+" takes.")
}

func (workqueueMetricsProvider) NewDepthMetric(name string) workqueue.GaugeMetric {
	return NewScope(name).MustNewGauge("depth", "Current depth of workqueue: "+name)
}

func (workqueueMetricsProvider) NewAddsMetric(name string) workqueue.CounterMetric {
	return NewScope(name).MustNewCounter("adds", "Total number of adds handled by workqueue: "+name)
}

func (workqueueMetricsProvider) NewLatencyMetric(name string) workqueue.HistogramMetric {
	return NewScope(name).MustNewHistogram("queue_latency_s", "How long an item stays in workqueue "+name+" before being requested.")
}

func (workqueueMetricsProvider) NewWorkDurationMetric(name string) workqueue.HistogramMetric {
	return NewScope(name).MustNewHistogram("work_duration_s", "How long processing an item from workqueue "+name+" takes.")
}

func (workqueueMetricsProvider) NewRetriesMetric(name string) workqueue.CounterMetric {
	return NewScope(name).MustNewCounter("retries", "Total number of retries handled by workqueue: "+name)
}
