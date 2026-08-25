/*
Copyright 2025.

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

package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	executorconfig "github.com/flyteorg/flyte/v2/executor/pkg/config"
	executorplugin "github.com/flyteorg/flyte/v2/executor/pkg/plugin"
	pluginserrors "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	k8sPlugin "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
)

var errFakeWebhookDenied = stderrors.New(`admission webhook denied: secret "test1" not found`)

// fakePlugin is a minimal Plugin implementation for unit tests.
type fakePlugin struct {
	id             string
	handleFunc     func(context.Context, pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error)
	transitions    []pluginsCore.Transition
	handleErrors   []error
	abortErrors    []error
	finalizeErrors []error
	handleCalls    int
	abortCalls     int
	finalizeCalls  int
}

func (f *fakePlugin) GetID() string { return f.id }
func (f *fakePlugin) GetProperties() pluginsCore.PluginProperties {
	return pluginsCore.PluginProperties{}
}
func (f *fakePlugin) Handle(ctx context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
	call := f.handleCalls
	f.handleCalls++
	if f.handleFunc != nil {
		return f.handleFunc(ctx, tCtx)
	}
	if call < len(f.handleErrors) && f.handleErrors[call] != nil {
		return pluginsCore.UnknownTransition, f.handleErrors[call]
	}
	if len(f.transitions) == 0 {
		return pluginsCore.UnknownTransition, nil
	}
	if call >= len(f.transitions) {
		call = len(f.transitions) - 1
	}
	return f.transitions[call], nil
}
func (f *fakePlugin) Abort(_ context.Context, _ pluginsCore.TaskExecutionContext) error {
	call := f.abortCalls
	f.abortCalls++
	if call < len(f.abortErrors) {
		return f.abortErrors[call]
	}
	return nil
}
func (f *fakePlugin) Finalize(_ context.Context, _ pluginsCore.TaskExecutionContext) error {
	call := f.finalizeCalls
	f.finalizeCalls++
	if call < len(f.finalizeErrors) {
		return f.finalizeErrors[call]
	}
	return nil
}

// fakeEventsClient is a no-op implementation of EventsProxyServiceClient for tests.
type fakeEventsClient struct{}

func (f *fakeEventsClient) Record(_ context.Context, _ *connect.Request[workflow.RecordRequest]) (*connect.Response[workflow.RecordResponse], error) {
	return connect.NewResponse(&workflow.RecordResponse{}), nil
}

type failingEventsClient struct {
	recordingEventsClient
	failures int
}

func (f *failingEventsClient) Record(ctx context.Context, req *connect.Request[workflow.RecordRequest]) (*connect.Response[workflow.RecordResponse], error) {
	if f.failures > 0 {
		f.failures--
		return nil, stderrors.New("events unavailable")
	}
	return f.recordingEventsClient.Record(ctx, req)
}

// retryEventRejectingClient records every event but the ones a system retry publishes,
// standing in for a store that cannot accept those (an unencodable version, say).
type retryEventRejectingClient struct {
	recordingEventsClient
	rejected int
}

func (c *retryEventRejectingClient) Record(ctx context.Context, req *connect.Request[workflow.RecordRequest]) (*connect.Response[workflow.RecordResponse], error) {
	for _, e := range req.Msg.GetEvents() {
		if e.GetVersion() >= systemRetryEventVersionBase {
			c.rejected++
			return nil, stderrors.New("unable to encode version")
		}
	}
	return c.recordingEventsClient.Record(ctx, req)
}

// systemRetryEvents picks out the events a system retry published, which are the only
// ones versioned from systemRetryEventVersionBase.
func systemRetryEvents(events []*workflow.ActionEvent) []*workflow.ActionEvent {
	var out []*workflow.ActionEvent
	for _, e := range events {
		if e.GetVersion() >= systemRetryEventVersionBase {
			out = append(out, e)
		}
	}
	return out
}

type failingStatusClient struct {
	client.Client
	failUpdates bool
	afterUpdate func()
}

func (f *failingStatusClient) Status() client.SubResourceWriter {
	return &failingStatusWriter{
		SubResourceWriter: f.Client.Status(),
		client:            f,
	}
}

type failingStatusWriter struct {
	client.SubResourceWriter
	client *failingStatusClient
}

func (f *failingStatusWriter) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.SubResourceUpdateOption,
) error {
	if f.client.failUpdates {
		return stderrors.New("status unavailable")
	}
	if err := f.SubResourceWriter.Update(ctx, obj, opts...); err != nil {
		return err
	}
	if f.client.afterUpdate != nil {
		f.client.afterUpdate()
	}
	return nil
}

// recordingEventsClient captures all recorded ActionEvents for assertion in tests.
type recordingEventsClient struct {
	mu     sync.Mutex
	events []*workflow.ActionEvent
}

func (r *recordingEventsClient) Record(_ context.Context, req *connect.Request[workflow.RecordRequest]) (*connect.Response[workflow.RecordResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, req.Msg.GetEvents()...)
	return connect.NewResponse(&workflow.RecordResponse{}), nil
}

func (r *recordingEventsClient) RecordedEvents() []*workflow.ActionEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*workflow.ActionEvent, len(r.events))
	copy(out, r.events)
	return out
}

// buildTaskTemplateBytes creates a minimal protobuf-serialized TaskTemplate
// with a container spec that the pod plugin can use to build a Pod.
func buildTaskTemplateBytes(taskType, image string) []byte {
	tmpl := &core.TaskTemplate{
		Type: taskType,
		Target: &core.TaskTemplate_Container{
			Container: &core.Container{
				Image:   image,
				Command: []string{"echo"},
				Args:    []string{"hello"},
			},
		},
		Metadata: &core.TaskMetadata{
			Runtime: &core.RuntimeMetadata{
				Type: core.RuntimeMetadata_FLYTE_SDK,
			},
		},
		Interface: &core.TypedInterface{},
	}
	data, err := proto.Marshal(tmpl)
	Expect(err).NotTo(HaveOccurred())
	return data
}

func buildTaskTemplateBytesWithTimeoutAndRetries(
	taskType, image string,
	timeout time.Duration,
	retries uint32,
) []byte {
	tmpl := &core.TaskTemplate{}
	Expect(proto.Unmarshal(buildTaskTemplateBytes(taskType, image), tmpl)).To(Succeed())
	if timeout > 0 {
		tmpl.Metadata.Timeout = durationpb.New(timeout)
	}
	tmpl.Metadata.Retries = &core.RetryStrategy{Retries: retries}
	data, err := proto.Marshal(tmpl)
	Expect(err).NotTo(HaveOccurred())
	return data
}

func withRetryBackoff(template []byte, backoff *core.Backoff) []byte {
	tmpl := &core.TaskTemplate{}
	Expect(proto.Unmarshal(template, tmpl)).To(Succeed())
	tmpl.Metadata.Retries.Backoff = backoff
	data, err := proto.Marshal(tmpl)
	Expect(err).NotTo(HaveOccurred())
	return data
}

type fakeCorePluginRegistry struct {
	plugin *fakePlugin
}

func (f fakeCorePluginRegistry) GetCorePlugins() []pluginsCore.PluginEntry {
	return []pluginsCore.PluginEntry{{
		ID:                  f.plugin.id,
		RegisteredTaskTypes: []pluginsCore.TaskType{"timeout-test"},
		LoadPlugin: func(context.Context, pluginsCore.SetupContext) (pluginsCore.Plugin, error) {
			return f.plugin, nil
		},
	}}
}

func (fakeCorePluginRegistry) GetK8sPlugins() []k8sPlugin.PluginEntry {
	return nil
}

func newFakePluginRegistry(fake *fakePlugin) *executorplugin.Registry {
	registry := executorplugin.NewRegistry(nil, fakeCorePluginRegistry{plugin: fake})
	Expect(registry.Initialize(context.Background())).To(Succeed())
	return registry
}

// emptyPluginRegistry satisfies plugin.PluginRegistryIface with no registered plugins.
type emptyPluginRegistry struct{}

func (emptyPluginRegistry) GetCorePlugins() []pluginsCore.PluginEntry { return nil }
func (emptyPluginRegistry) GetK8sPlugins() []k8sPlugin.PluginEntry    { return nil }

var _ = Describe("TaskAction Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		taskaction := &flyteorgv1.TaskAction{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind TaskAction")
			err := k8sClient.Get(ctx, typeNamespacedName, taskaction)
			if err != nil && errors.IsNotFound(err) {
				resource := &flyteorgv1.TaskAction{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
					},
					Spec: flyteorgv1.TaskActionSpec{
						RunName:       "test-run",
						Project:       "test-project",
						Domain:        "test-domain",
						ActionName:    "test-action",
						InputURI:      "/tmp/input",
						RunOutputBase: "/tmp/output",
						TaskType:      "python",
						TaskTemplate:  buildTaskTemplateBytes("python", "python:3.11"),
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			// TODO(user): Cleanup logic after each test, like removing the resource instance.
			resource := &flyteorgv1.TaskAction{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance TaskAction")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")

			controllerReconciler := &TaskActionReconciler{
				Client:         k8sClient,
				Scheme:         k8sClient.Scheme(),
				Recorder:       events.NewFakeRecorder(10),
				PluginRegistry: pluginRegistry,
				DataStore:      dataStore,
				eventsClient:   &fakeEventsClient{},
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// After the first reconciliation the controller should have added
			// a finalizer and/or set conditions on the TaskAction status.
			updatedTaskAction := &flyteorgv1.TaskAction{}
			err = k8sClient.Get(ctx, typeNamespacedName, updatedTaskAction)
			Expect(err).NotTo(HaveOccurred())

			// The first reconcile adds the finalizer; a second reconcile
			// drives the plugin Handle path which sets conditions.
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, typeNamespacedName, updatedTaskAction)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedTaskAction.Status.Conditions).NotTo(BeEmpty())
		})
	})

	Context("When reconciling a terminal TaskAction", func() {
		const terminalResourceName = "terminal-test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      terminalResourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("creating a terminal TaskAction")
			resource := &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      terminalResourceName,
					Namespace: "default",
				},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "test-run",
					Project:       "test-project",
					Domain:        "test-domain",
					ActionName:    "test-action",
					InputURI:      "/tmp/input",
					RunOutputBase: "/tmp/output",
					TaskType:      "python",
					TaskTemplate:  buildTaskTemplateBytes("python", "python:3.11"),
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			// Set terminal condition on status
			resource.Status.Conditions = []metav1.Condition{
				{
					Type:               string(flyteorgv1.ConditionTypeSucceeded),
					Status:             metav1.ConditionTrue,
					Reason:             string(flyteorgv1.ConditionReasonCompleted),
					Message:            "TaskAction completed successfully",
					LastTransitionTime: metav1.Now(),
				},
			}
			Expect(k8sClient.Status().Update(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			resource := &flyteorgv1.TaskAction{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err == nil {
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}
		})

		It("should set GC labels on terminal TaskAction", func() {
			By("Reconciling the terminal resource")

			controllerReconciler := &TaskActionReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify GC labels are set
			updatedTaskAction := &flyteorgv1.TaskAction{}
			err = k8sClient.Get(ctx, typeNamespacedName, updatedTaskAction)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedTaskAction.GetLabels()).To(HaveKeyWithValue(LabelTerminationStatus, LabelValueTerminated))
			Expect(updatedTaskAction.GetLabels()).To(HaveKey(LabelCompletedTime))
		})
	})

	Context("mapPhaseToConditions", func() {
		It("should keep PhaseHistory using controller time, not pod time", func() {
			ta := &flyteorgv1.TaskAction{}
			podTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) // far in the past
			info := pluginsCore.PhaseInfoRunning(0, &pluginsCore.TaskInfo{
				OccurredAt: &podTime,
			})
			before := time.Now().Add(-time.Second)
			mapPhaseToConditions(ta, info)
			after := time.Now().Add(time.Second)

			Expect(ta.Status.PhaseHistory).To(HaveLen(1))
			phTime := ta.Status.PhaseHistory[0].OccurredAt.Time
			Expect(phTime.After(before)).To(BeTrue(), "PhaseHistory should use controller time, not pod time")
			Expect(phTime.Before(after)).To(BeTrue(), "PhaseHistory should use controller time, not pod time")
		})

		It("should persist ErrorState (Code/Kind/Message) on permanent failure", func() {
			ta := &flyteorgv1.TaskAction{}
			info := pluginsCore.PhaseInfoFailure("OOMKilled", "Pod OOMKilled", nil)
			mapPhaseToConditions(ta, info)

			Expect(ta.Status.ErrorState).NotTo(BeNil())
			Expect(ta.Status.ErrorState.Code).To(Equal("OOMKilled"))
			Expect(ta.Status.ErrorState.Kind).To(Equal("USER"))
			Expect(ta.Status.ErrorState.Message).To(Equal("Pod OOMKilled"))
		})

		It("should persist ErrorState on retryable failure with system kind", func() {
			ta := &flyteorgv1.TaskAction{}
			info := pluginsCore.PhaseInfoSystemRetryableFailure("ResourceDeletedExternally", "node lost", nil)
			mapPhaseToConditions(ta, info)

			Expect(ta.Status.ErrorState).NotTo(BeNil())
			Expect(ta.Status.ErrorState.Code).To(Equal("ResourceDeletedExternally"))
			Expect(ta.Status.ErrorState.Kind).To(Equal("SYSTEM"))
		})
	})

	Context("maxSystemFailures", func() {
		It("returns the default when MaxSystemFailures is zero", func() {
			r := &TaskActionReconciler{}
			Expect(r.maxSystemFailures()).To(Equal(executorconfig.DefaultMaxSystemFailures))
		})

		It("returns the configured value when set", func() {
			r := &TaskActionReconciler{MaxSystemFailures: 7}
			Expect(r.maxSystemFailures()).To(Equal(uint32(7)))
		})
	})

	Context("recordSystemError", func() {
		const handleErrResource = "handle-err-resource"
		ctx := context.Background()
		nn := types.NamespacedName{Name: handleErrResource, Namespace: "default"}

		BeforeEach(func() {
			resource := &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{Name: handleErrResource, Namespace: "default"},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "test-run",
					Project:       "test-project",
					Domain:        "test-domain",
					ActionName:    "test-action",
					InputURI:      "/tmp/input",
					RunOutputBase: "/tmp/output",
					TaskType:      "python",
					TaskTemplate:  buildTaskTemplateBytes("python", "python:3.11"),
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			resource := &flyteorgv1.TaskAction{}
			if err := k8sClient.Get(ctx, nn, resource); err == nil {
				resource.Finalizers = nil
				_ = k8sClient.Update(ctx, resource)
				_ = k8sClient.Delete(ctx, resource)
			}
		})

		It("increments SystemFailures and requeues without consuming user retries", func() {
			r := &TaskActionReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				Recorder:          events.NewFakeRecorder(10),
				MaxSystemFailures: 3,
			}
			ta := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			original := ta.DeepCopy()
			startingAttempts := ta.Status.Attempts

			res, err := r.recordSystemError(ctx, ta, original, "pod", errFakeWebhookDenied, taskTimeouts{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))
			Expect(ta.Status.SystemFailures).To(Equal(uint32(1)))
			Expect(ta.Status.Attempts).To(Equal(startingAttempts), "user retry budget must not be consumed by system errors")
			Expect(isTerminal(ta)).To(BeFalse())

			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(1)))
		})

		It("persists the count when the TaskAction changed since it was read", func() {
			r := &TaskActionReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				Recorder:          events.NewFakeRecorder(10),
				MaxSystemFailures: 3,
			}
			ta := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			original := ta.DeepCopy()

			// A write the reconciler has not seen leaves ta at a stale resourceVersion.
			concurrent := ta.DeepCopy()
			concurrent.Status.PluginPhase = pluginsCore.PhaseQueued.String()
			Expect(k8sClient.Status().Update(ctx, concurrent)).To(Succeed())

			_, err := r.recordSystemError(ctx, ta, original, "pod", errFakeWebhookDenied, taskTimeouts{})
			Expect(err).NotTo(HaveOccurred())

			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(1)))
			Expect(persisted.Status.PluginPhase).To(Equal(pluginsCore.PhaseQueued.String()), "the concurrent write survives")
		})

		It("converts to PermanentFailure once the threshold is exceeded", func() {
			r := &TaskActionReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				Recorder:          events.NewFakeRecorder(10),
				eventsClient:      &fakeEventsClient{},
				MaxSystemFailures: 2,
			}
			ta := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			ta.Status.SystemFailures = 2
			Expect(k8sClient.Status().Update(ctx, ta)).To(Succeed())
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			original := ta.DeepCopy()

			res, err := r.recordSystemError(ctx, ta, original, "pod", errFakeWebhookDenied, taskTimeouts{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(), "terminal — should not requeue")
			Expect(ta.Status.SystemFailures).To(Equal(uint32(3)))
			Expect(ta.Status.ErrorState).NotTo(BeNil())
			Expect(ta.Status.ErrorState.Code).To(Equal(MaxSystemFailuresExceededCode))
			Expect(ta.Status.ErrorState.Kind).To(Equal("SYSTEM"))
			Expect(ta.Status.ErrorState.Message).To(ContainSubstring("admission webhook"))
			Expect(isTerminal(ta)).To(BeTrue())
		})

		It("fails immediately on a non-retryable error without consuming any attempts", func() {
			r := &TaskActionReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				Recorder:          events.NewFakeRecorder(10),
				eventsClient:      &fakeEventsClient{},
				MaxSystemFailures: 3,
			}
			ta := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			original := ta.DeepCopy()
			startingAttempts := ta.Status.Attempts

			handleErr := pluginserrors.Errorf(pluginserrors.BadTaskSpecification, "invalid ray submission mode %q", "HttpMode")

			res, err := r.recordSystemError(ctx, ta, original, "ray", handleErr, taskTimeouts{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(), "terminal - should not requeue")
			Expect(ta.Status.SystemFailures).To(BeZero(), "a deterministic failure must not consume system attempts")
			Expect(ta.Status.Attempts).To(Equal(startingAttempts), "user retry budget must not be consumed")
			Expect(ta.Status.ErrorState).NotTo(BeNil())
			Expect(ta.Status.ErrorState.Code).To(Equal(pluginserrors.BadTaskSpecification))
			Expect(ta.Status.ErrorState.Kind).To(Equal("USER"))
			Expect(ta.Status.ErrorState.Message).To(ContainSubstring("invalid ray submission mode"))
			Expect(isTerminal(ta)).To(BeTrue())
		})

		It("fails an Apple Silicon task immediately when the backend has no bridge", func() {
			r := &TaskActionReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				Recorder:          events.NewFakeRecorder(10),
				eventsClient:      &fakeEventsClient{},
				MaxSystemFailures: 3,
			}
			ta := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, ta)).To(Succeed())
			original := ta.DeepCopy()
			startingAttempts := ta.Status.Attempts

			handleErr := pluginserrors.Errorf(pluginserrors.AppleSiliconNotAvailable,
				"gpu='AppleSilicon' requires an Apple Silicon devbox; this backend has no Apple Silicon bridge.")

			res, err := r.recordSystemError(ctx, ta, original, "container", handleErr, taskTimeouts{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(), "terminal - should not requeue")
			Expect(ta.Status.SystemFailures).To(BeZero(), "retrying cannot conjure a bridge")
			Expect(ta.Status.Attempts).To(Equal(startingAttempts))
			Expect(ta.Status.ErrorState).NotTo(BeNil())
			Expect(ta.Status.ErrorState.Code).To(Equal(pluginserrors.AppleSiliconNotAvailable))
			Expect(ta.Status.ErrorState.Kind).To(Equal("USER"))
			Expect(isTerminal(ta)).To(BeTrue())
		})
	})

	Context("task max runtime", func() {
		ctx := context.Background()
		var created []types.NamespacedName

		createTaskAction := func(name string, template []byte) types.NamespacedName {
			nn := types.NamespacedName{Name: name, Namespace: "default"}
			resource := &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:       nn.Name,
					Namespace:  nn.Namespace,
					Finalizers: []string{taskActionFinalizer},
				},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "timeout-run",
					Project:       "timeout-project",
					Domain:        "timeout-domain",
					ActionName:    name,
					InputURI:      "file:///tmp/input",
					RunOutputBase: "file:///tmp/output",
					TaskType:      "timeout-test",
					TaskTemplate:  template,
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			created = append(created, nn)
			return nn
		}

		getTaskAction := func(nn types.NamespacedName) *flyteorgv1.TaskAction {
			resource := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, resource)).To(Succeed())
			return resource
		}

		newReconciler := func(
			fake *fakePlugin,
			fakeClock *testingclock.FakeClock,
			eventsClient workflowconnect.EventsProxyServiceClient,
			kubeClient client.Client,
		) *TaskActionReconciler {
			if kubeClient == nil {
				kubeClient = k8sClient
			}
			return &TaskActionReconciler{
				Client:         kubeClient,
				Scheme:         k8sClient.Scheme(),
				Recorder:       events.NewFakeRecorder(20),
				PluginRegistry: newFakePluginRegistry(fake),
				DataStore:      dataStore,
				eventsClient:   eventsClient,
				Clock:          fakeClock,
			}
		}

		runningTransition := func(startedAt time.Time) pluginsCore.Transition {
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoRunning(
				pluginsCore.DefaultPhaseVersion,
				&pluginsCore.TaskInfo{OccurredAt: &startedAt},
			))
		}

		AfterEach(func() {
			for _, nn := range created {
				resource := &flyteorgv1.TaskAction{}
				if err := k8sClient.Get(ctx, nn, resource); err != nil {
					Expect(errors.IsNotFound(err)).To(BeTrue())
					continue
				}
				resource.Finalizers = nil
				Expect(k8sClient.Update(ctx, resource)).To(Succeed())
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}
			created = nil
		})

		It("leaves tasks with no max runtime unlimited", func() {
			startedAt := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(startedAt)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(startedAt)},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-unset",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))
			// The clock is anchored even without a bound; nothing reads it.
			Expect(getTaskAction(nn).Status.AttemptStartedAt.Time).To(BeTemporally("==", startedAt))

			fakeClock.Step(24 * time.Hour)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(fake.abortCalls).To(BeZero())
			Expect(isTerminal(getTaskAction(nn))).To(BeFalse())
		})

		It("leaves a valid zero max runtime unlimited", func() {
			startedAt := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(startedAt)
			template := &core.TaskTemplate{}
			Expect(proto.Unmarshal(buildTaskTemplateBytes("timeout-test", "busybox"), template)).To(Succeed())
			template.Metadata.Timeout = durationpb.New(0)
			templateBytes, err := proto.Marshal(template)
			Expect(err).NotTo(HaveOccurred())
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(startedAt)},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction("timeout-zero", templateBytes)
			request := reconcile.Request{NamespacedName: nn}

			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))
			// The clock is anchored even without a bound; nothing reads it.
			Expect(getTaskAction(nn).Status.AttemptStartedAt.Time).To(BeTemporally("==", startedAt))

			fakeClock.Step(24 * time.Hour)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.abortCalls).To(BeZero())
			Expect(isTerminal(getTaskAction(nn))).To(BeFalse())
		})

		It("fails malformed task templates and timeout durations as InvalidSpec", func() {
			template := &core.TaskTemplate{}
			Expect(proto.Unmarshal(buildTaskTemplateBytes("timeout-test", "busybox"), template)).To(Succeed())
			template.Metadata.Timeout = &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}
			invalidDuration, err := proto.Marshal(template)
			Expect(err).NotTo(HaveOccurred())
			template.Metadata.Timeout = durationpb.New(-time.Second)
			negativeDuration, err := proto.Marshal(template)
			Expect(err).NotTo(HaveOccurred())
			cases := []struct {
				name     string
				template []byte
			}{
				{name: "template", template: []byte{0xff}},
				{name: "duration", template: invalidDuration},
				{name: "negative", template: negativeDuration},
			}

			for _, testCase := range cases {
				fakeClock := testingclock.NewFakeClock(time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC))
				fake := &fakePlugin{id: "timeout-plugin"}
				r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
				nn := createTaskAction("timeout-invalid-"+testCase.name, testCase.template)

				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				Expect(isTerminal(persisted)).To(BeTrue())
				Expect(persisted.Status.Conditions).To(ContainElement(And(
					HaveField("Type", string(flyteorgv1.ConditionTypeFailed)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(flyteorgv1.ConditionReasonInvalidSpec)),
				)))
				Expect(fake.handleCalls).To(BeZero())
			}
		})

		It("excludes queueing and initialization and requeues at the exact deadline", func() {
			const timeout = 2 * time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			startedAt := base.Add(2 * time.Hour)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id: "timeout-plugin",
				transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoQueued(
						base,
						pluginsCore.DefaultPhaseVersion,
						"queued",
					)),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoInitializing(
						base.Add(time.Hour),
						pluginsCore.DefaultPhaseVersion,
						"initializing",
						nil,
					)),
					runningTransition(startedAt),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-deadline",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(getTaskAction(nn).Status.AttemptStartedAt).To(BeNil())

			fakeClock.Step(time.Hour)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(getTaskAction(nn).Status.AttemptStartedAt).To(BeNil())

			fakeClock.Step(time.Hour)
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(timeout))
			Expect(getTaskAction(nn).Status.AttemptStartedAt.Time).To(BeTemporally("==", startedAt))

			fakeClock.Step(timeout - time.Nanosecond)
			result, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Nanosecond))
			Expect(fake.abortCalls).To(BeZero())

			fakeClock.Step(time.Nanosecond)
			result, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			persisted := getTaskAction(nn)
			Expect(persisted.Status.TimeoutAt.Time).To(BeTemporally("==", startedAt.Add(timeout)))
			Expect(persisted.Status.ErrorState).To(Equal(&flyteorgv1.ErrorState{
				Code:    TaskExecutionTimedOutCode,
				Kind:    "USER",
				Message: "task attempt 1 exceeded its max runtime of 2s",
			}))
			Expect(persisted.Status.Conditions).To(ContainElement(And(
				HaveField("Type", string(flyteorgv1.ConditionTypeFailed)),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", string(flyteorgv1.ConditionReasonTimedOut)),
			)))
			Expect(fake.abortCalls).To(Equal(1))
			Expect(fake.finalizeCalls).To(Equal(1))
		})

		It("anchors the attempt clock on now when the attempt has no recorded Queued", func() {
			const timeout = time.Hour
			now := time.Date(2026, time.August, 25, 4, 0, 0, 0, time.UTC)
			startedAt := now.Add(-10 * time.Minute)
			fakeClock := testingclock.NewFakeClock(now)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(startedAt)},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-anchor-plugin",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))
			// PhaseHistory is written after recordAttemptStart, so the first
			// reconcile has no Queued entry to validate the reported time
			// against and falls back to the controller clock.
			Expect(getTaskAction(nn).Status.AttemptStartedAt.Time).To(BeTemporally("==", now))
		})

		It("bootstraps an action already Running from its recorded Executing transition", func() {
			const timeout = 2 * time.Hour
			now := time.Date(2026, time.August, 25, 4, 0, 0, 0, time.UTC)
			queuedAt := now.Add(-2 * time.Hour)
			executingAt := now.Add(-90 * time.Minute)
			fakeClock := testingclock.NewFakeClock(now)
			// A terminal report, so there is no live Running phase to anchor on —
			// the state an upgrade mid-attempt leaves behind.
			fake := &fakePlugin{
				id: "timeout-plugin",
				transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(
						&pluginsCore.TaskInfo{OccurredAt: &now},
					)),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-existing-running",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			resource := getTaskAction(nn)
			resource.Status.Attempts = 1
			resource.Status.PluginPhase = pluginsCore.PhaseRunning.String()
			resource.Status.PhaseHistory = []flyteorgv1.PhaseTransition{
				{Phase: string(flyteorgv1.ConditionReasonQueued), OccurredAt: metav1.NewTime(queuedAt)},
				{Phase: string(flyteorgv1.ConditionReasonExecuting), OccurredAt: metav1.NewTime(executingAt)},
			}
			Expect(k8sClient.Status().Update(ctx, resource)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			persisted := getTaskAction(nn)
			Expect(persisted.Status.AttemptStartedAt.Time).To(BeTemporally("==", executingAt))
			// 90 minutes into a 2 hour budget: the run completed inside it.
			Expect(persisted.Status.TimeoutAt).To(BeNil())
			Expect(fake.abortCalls).To(BeZero())
		})

		It("ignores a reported start time from before the attempt was queued", func() {
			const timeout = time.Hour
			now := time.Date(2026, time.August, 25, 4, 0, 0, 0, time.UTC)
			previousQueuedAt := now.Add(-4 * time.Hour)
			previousExecutingAt := now.Add(-3 * time.Hour)
			retryQueuedAt := now.Add(-10 * time.Minute)
			fakeClock := testingclock.NewFakeClock(now)
			// The plugin reports the *previous* attempt's start time. Taking it at
			// face value would expire attempt 2 the moment it starts.
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(previousExecutingAt)},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-stale-start",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 1),
			)
			resource := getTaskAction(nn)
			resource.Status.Attempts = 2
			resource.Status.PhaseHistory = []flyteorgv1.PhaseTransition{
				{Phase: string(flyteorgv1.ConditionReasonQueued), OccurredAt: metav1.NewTime(previousQueuedAt)},
				{Phase: string(flyteorgv1.ConditionReasonExecuting), OccurredAt: metav1.NewTime(previousExecutingAt)},
				{Phase: string(flyteorgv1.ConditionReasonQueued), OccurredAt: metav1.NewTime(retryQueuedAt)},
			}
			Expect(k8sClient.Status().Update(ctx, resource)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			persisted := getTaskAction(nn)
			Expect(persisted.Status.AttemptStartedAt.Time).To(BeTemporally("==", now))
			Expect(persisted.Status.TimeoutAt).To(BeNil())
			Expect(fake.abortCalls).To(BeZero())
		})

		It("uses authoritative completion time after controller downtime", func() {
			const timeout = time.Minute
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			cases := []struct {
				name             string
				completedAt      time.Time
				expectTimedOut   bool
				expectedTerminal common.ActionPhase
			}{
				{
					name:             "before",
					completedAt:      base.Add(timeout - time.Nanosecond),
					expectedTerminal: common.ActionPhase_ACTION_PHASE_SUCCEEDED,
				},
				{
					name:             "at",
					completedAt:      base.Add(timeout),
					expectedTerminal: common.ActionPhase_ACTION_PHASE_SUCCEEDED,
				},
				{
					name:             "after",
					completedAt:      base.Add(timeout + time.Nanosecond),
					expectTimedOut:   true,
					expectedTerminal: common.ActionPhase_ACTION_PHASE_TIMED_OUT,
				},
			}

			for _, testCase := range cases {
				fakeClock := testingclock.NewFakeClock(base)
				fake := &fakePlugin{
					id: "timeout-plugin",
					transitions: []pluginsCore.Transition{
						runningTransition(base),
						pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(
							&pluginsCore.TaskInfo{OccurredAt: &testCase.completedAt},
						)),
					},
				}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, fakeClock, recorded, nil)
				nn := createTaskAction(
					"timeout-completion-"+testCase.name,
					buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
				)
				request := reconcile.Request{NamespacedName: nn}

				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(timeout + time.Hour)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())

				persisted := getTaskAction(nn)
				Expect(isTerminal(persisted)).To(BeTrue())
				Expect(fake.handleCalls).To(Equal(2))
				if testCase.expectTimedOut {
					Expect(fake.abortCalls).To(Equal(1))
				} else {
					Expect(fake.abortCalls).To(BeZero())
				}
				allEvents := recorded.RecordedEvents()
				Expect(allEvents[len(allEvents)-1].GetPhase()).To(Equal(testCase.expectedTerminal))
			}
		})

		It("honours a terminal result observed inside the deadline whatever it reports", func() {
			// The bound is enforced against the controller clock. A task seen
			// finishing with half its budget left has not overrun, however
			// unusable the timestamp it came with — a skewed or absent
			// completion time must not manufacture a timeout.
			const timeout = time.Minute
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			cases := []string{"future", "missing", "zero"}

			for i, testCase := range cases {
				startedAt := base.Add(time.Duration(i) * time.Hour)
				futureCompletion := startedAt.Add(timeout + time.Second)
				zeroCompletion := time.Time{}
				info := &pluginsCore.TaskInfo{OccurredAt: &futureCompletion}
				if testCase == "missing" {
					info = &pluginsCore.TaskInfo{}
				} else if testCase == "zero" {
					info = &pluginsCore.TaskInfo{OccurredAt: &zeroCompletion}
				}
				fakeClock := testingclock.NewFakeClock(startedAt)
				fake := &fakePlugin{
					id: "timeout-plugin",
					transitions: []pluginsCore.Transition{
						runningTransition(startedAt),
						pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(info)),
					},
				}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, fakeClock, recorded, nil)
				nn := createTaskAction(
					"timeout-inside-"+testCase,
					buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
				)
				request := reconcile.Request{NamespacedName: nn}

				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(timeout / 2)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())

				persisted := getTaskAction(nn)
				Expect(isTerminal(persisted)).To(BeTrue())
				Expect(persisted.Status.TimeoutAt).To(BeNil())
				Expect(fake.abortCalls).To(BeZero())
				allEvents := recorded.RecordedEvents()
				Expect(allEvents[len(allEvents)-1].GetPhase()).To(
					Equal(common.ActionPhase_ACTION_PHASE_SUCCEEDED),
				)
			}
		})

		It("times out a terminal result that cannot prove it finished in time", func() {
			// Same unusable timestamps, but now observed after the deadline: the
			// task cannot show it finished inside its budget, so the bound wins.
			const timeout = time.Minute
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			cases := []string{"future", "missing", "zero"}

			for i, testCase := range cases {
				startedAt := base.Add(time.Duration(i) * time.Hour)
				futureCompletion := startedAt.Add(timeout + time.Second)
				zeroCompletion := time.Time{}
				info := &pluginsCore.TaskInfo{OccurredAt: &futureCompletion}
				if testCase == "missing" {
					info = &pluginsCore.TaskInfo{}
				} else if testCase == "zero" {
					info = &pluginsCore.TaskInfo{OccurredAt: &zeroCompletion}
				}
				fakeClock := testingclock.NewFakeClock(startedAt)
				fake := &fakePlugin{
					id: "timeout-plugin",
					transitions: []pluginsCore.Transition{
						runningTransition(startedAt),
						pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(info)),
					},
				}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, fakeClock, recorded, nil)
				nn := createTaskAction(
					"timeout-outside-"+testCase,
					buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
				)
				request := reconcile.Request{NamespacedName: nn}

				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(timeout)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())

				persisted := getTaskAction(nn)
				Expect(isTerminal(persisted)).To(BeTrue())
				Expect(persisted.Status.ErrorState.Code).To(Equal(TaskExecutionTimedOutCode))
				Expect(fake.abortCalls).To(Equal(1))
				allEvents := recorded.RecordedEvents()
				Expect(allEvents[len(allEvents)-1].GetPhase()).To(
					Equal(common.ActionPhase_ACTION_PHASE_TIMED_OUT),
				)
			}
		})

		It("resets the runtime per user retry and consumes the configured retry count", func() {
			const timeout = time.Second
			const retries = uint32(2)
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			attemptStarts := map[uint32]time.Time{}
			fake := &fakePlugin{id: "timeout-plugin"}
			fake.handleFunc = func(_ context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
				attempt := tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetID().GetRetryAttempt() + 1
				startedAt, ok := attemptStarts[attempt]
				if !ok {
					startedAt = fakeClock.Now()
					attemptStarts[attempt] = startedAt
				}
				return runningTransition(startedAt), nil
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"timeout-retries",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, retries),
			)
			request := reconcile.Request{NamespacedName: nn}

			for attempt := uint32(1); attempt <= retries+1; attempt++ {
				if attempt > 1 {
					fakeClock.Step(time.Hour)
				}

				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				running := getTaskAction(nn)
				Expect(running.Status.Attempts).To(Equal(attempt))
				Expect(running.Status.AttemptStartedAt.Time).To(BeTemporally("==", fakeClock.Now()))

				fakeClock.Step(timeout)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				afterTimeout := getTaskAction(nn)

				if attempt <= retries {
					Expect(isTerminal(afterTimeout)).To(BeFalse())
					Expect(afterTimeout.Status.Attempts).To(Equal(attempt + 1))
					Expect(afterTimeout.Status.AttemptStartedAt).To(BeNil())
					Expect(afterTimeout.Status.TimeoutAt).To(BeNil())
					Expect(afterTimeout.Status.PluginPhase).To(Equal(pluginsCore.PhaseQueued.String()))
				} else {
					Expect(isTerminal(afterTimeout)).To(BeTrue())
					Expect(afterTimeout.Status.Attempts).To(Equal(retries + 1))
					Expect(afterTimeout.Status.ErrorState.Code).To(Equal(TaskExecutionTimedOutCode))
				}
			}

			events := recorded.RecordedEvents()
			expectedHistory := []struct {
				phase   common.ActionPhase
				attempt uint32
			}{
				{common.ActionPhase_ACTION_PHASE_RUNNING, 1},
				{common.ActionPhase_ACTION_PHASE_TIMED_OUT, 1},
				{common.ActionPhase_ACTION_PHASE_QUEUED, 2},
				{common.ActionPhase_ACTION_PHASE_RUNNING, 2},
				{common.ActionPhase_ACTION_PHASE_TIMED_OUT, 2},
				{common.ActionPhase_ACTION_PHASE_QUEUED, 3},
				{common.ActionPhase_ACTION_PHASE_RUNNING, 3},
				{common.ActionPhase_ACTION_PHASE_TIMED_OUT, 3},
			}
			Expect(events).To(HaveLen(len(expectedHistory)))
			for i, expected := range expectedHistory {
				Expect(events[i].GetPhase()).To(Equal(expected.phase))
				Expect(events[i].GetAttempt()).To(Equal(expected.attempt))
				if expected.phase == common.ActionPhase_ACTION_PHASE_TIMED_OUT {
					Expect(events[i].GetUpdatedTime().AsTime()).To(
						BeTemporally("==", attemptStarts[expected.attempt].Add(timeout)),
					)
				}
			}
			Expect(fake.abortCalls).To(Equal(int(retries + 1)))
			Expect(fake.finalizeCalls).To(Equal(int(retries + 1)))

			handleCalls := fake.handleCalls
			abortCalls := fake.abortCalls
			finalizeCalls := fake.finalizeCalls
			restarted := newReconciler(fake, fakeClock, recorded, nil)
			_, err := restarted.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(handleCalls))
			Expect(fake.abortCalls).To(Equal(abortCalls))
			Expect(fake.finalizeCalls).To(Equal(finalizeCalls))
		})

		It("retries Abort failures without publishing terminal timeout", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(base)},
				abortErrors: []error{stderrors.New("abort failed"), nil},
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"timeout-abort-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(timeout)
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))

			pending := getTaskAction(nn)
			Expect(pending.Status.TimeoutAt).NotTo(BeNil())
			Expect(isTerminal(pending)).To(BeFalse())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(fake.abortCalls).To(Equal(1))
			Expect(fake.finalizeCalls).To(BeZero())
			for _, event := range recorded.RecordedEvents() {
				Expect(event.GetPhase()).NotTo(Equal(common.ActionPhase_ACTION_PHASE_TIMED_OUT))
			}

			restarted := newReconciler(fake, fakeClock, recorded, nil)
			_, err = restarted.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(isTerminal(getTaskAction(nn))).To(BeTrue())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(fake.abortCalls).To(Equal(2))
			Expect(fake.finalizeCalls).To(Equal(1))
		})

		It("retries Finalize failures without publishing terminal timeout", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id:             "timeout-plugin",
				transitions:    []pluginsCore.Transition{runningTransition(base)},
				finalizeErrors: []error{stderrors.New("finalize failed"), nil},
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"timeout-finalize-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(timeout)
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))

			pending := getTaskAction(nn)
			Expect(pending.Status.TimeoutAt).NotTo(BeNil())
			Expect(isTerminal(pending)).To(BeFalse())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(fake.abortCalls).To(Equal(1))
			Expect(fake.finalizeCalls).To(Equal(1))
			for _, event := range recorded.RecordedEvents() {
				Expect(event.GetPhase()).NotTo(Equal(common.ActionPhase_ACTION_PHASE_TIMED_OUT))
			}

			restarted := newReconciler(fake, fakeClock, recorded, nil)
			_, err = restarted.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(isTerminal(getTaskAction(nn))).To(BeTrue())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(fake.abortCalls).To(Equal(2))
			Expect(fake.finalizeCalls).To(Equal(2))
		})

		It("persists attempt time independently from ActionEvent publication", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(base)},
			}
			failingEvents := &failingEventsClient{failures: 1}
			r := newReconciler(fake, fakeClock, failingEvents, nil)
			nn := createTaskAction(
				"timeout-event-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).To(MatchError("events unavailable"))
			persisted := getTaskAction(nn)
			Expect(persisted.Status.AttemptStartedAt.Time).To(BeTemporally("==", base))
			Expect(persisted.Status.StateJSON).To(BeEmpty())

			fakeClock.Step(timeout)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			persisted = getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.TimeoutAt.Time).To(BeTemporally("==", base.Add(timeout)))
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("waits out the retry backoff before relaunching a failed attempt", func() {
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			failed := pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailure("UserError", "task raised", nil))
			fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{failed}}
			r := newReconciler(fake, fakeClock, &fakeEventsClient{}, nil)
			backoff := &core.Backoff{
				Base:   durationpb.New(10 * time.Second),
				Factor: proto.Float64(2),
				Cap:    durationpb.New(10 * time.Minute),
			}
			nn := createTaskAction(
				"retry-backoff",
				withRetryBackoff(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 2), backoff),
			)
			request := reconcile.Request{NamespacedName: nn}

			// The first attempt fails: its retry is due in 10s and the plugin stays untouched until then.
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))
			persisted := getTaskAction(nn)
			Expect(persisted.Status.Attempts).To(Equal(uint32(2)))
			Expect(persisted.Status.NextAttemptAt.Time).To(BeTemporally("==", base.Add(10*time.Second)))
			Expect(fake.handleCalls).To(Equal(1))

			fakeClock.Step(4 * time.Second)
			result, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(6 * time.Second))
			Expect(fake.handleCalls).To(Equal(1))

			// Once due, the retry launches; its own failure waits twice as long.
			fakeClock.Step(6 * time.Second)
			result, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(2))
			Expect(result.RequeueAfter).To(Equal(20 * time.Second))
			persisted = getTaskAction(nn)
			Expect(persisted.Status.Attempts).To(Equal(uint32(3)))
			Expect(persisted.Status.NextAttemptAt.Time).To(BeTemporally("==", base.Add(30*time.Second)))

			// The last attempt exhausts the retries: terminal, with nothing left to schedule.
			fakeClock.Step(20 * time.Second)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(3))
			persisted = getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.NextAttemptAt).To(BeNil())
		})

		It("waits out the retry backoff after a max-runtime timeout", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{runningTransition(base)}}
			r := newReconciler(fake, fakeClock, &fakeEventsClient{}, nil)
			backoff := &core.Backoff{
				Base:   durationpb.New(10 * time.Second),
				Factor: proto.Float64(2),
				Cap:    durationpb.New(10 * time.Minute),
			}
			nn := createTaskAction(
				"timeout-retry-backoff",
				withRetryBackoff(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 1), backoff),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(1))
			running := getTaskAction(nn)
			Expect(running.Status.AttemptStartedAt.Time).To(BeTemporally("==", base))
			Expect(running.Status.NextAttemptAt).To(BeNil())

			// The attempt times out and is retried: the retry is due 10s after the timeout reconcile.
			fakeClock.Step(timeout)
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))
			retrying := getTaskAction(nn)
			Expect(retrying.Status.Attempts).To(Equal(uint32(2)))
			Expect(retrying.Status.TimeoutAt).To(BeNil())
			Expect(retrying.Status.NextAttemptAt.Time).To(BeTemporally("==", fakeClock.Now().Add(10*time.Second)))
			Expect(fake.abortCalls).To(Equal(1))
			// The timeout reconcile handled the plugin once more before enforcing the deadline.
			handled := fake.handleCalls

			fakeClock.Step(4 * time.Second)
			result, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(6 * time.Second))
			Expect(fake.handleCalls).To(Equal(handled))

			fakeClock.Step(6 * time.Second)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.handleCalls).To(Equal(handled + 1))
			Expect(getTaskAction(nn).Status.NextAttemptAt).To(BeNil())
		})

		It("retains the timeout deadline when retry event publication fails", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(base)},
			}
			failingEvents := &failingEventsClient{}
			r := newReconciler(fake, fakeClock, failingEvents, nil)
			nn := createTaskAction(
				"timeout-retry-event-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 1),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			failingEvents.failures = 1
			fakeClock.Step(timeout)
			result, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))

			pending := getTaskAction(nn)
			Expect(pending.Status.Attempts).To(Equal(uint32(1)))
			Expect(pending.Status.TimeoutAt.Time).To(BeTemporally("==", base.Add(timeout)))
			Expect(isTerminal(pending)).To(BeFalse())
			Expect(fake.abortCalls).To(Equal(1))
			Expect(fake.finalizeCalls).To(Equal(1))

			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			retrying := getTaskAction(nn)
			Expect(retrying.Status.Attempts).To(Equal(uint32(2)))
			Expect(retrying.Status.AttemptStartedAt).To(BeNil())
			Expect(retrying.Status.TimeoutAt).To(BeNil())
			Expect(fake.abortCalls).To(Equal(2))
			Expect(fake.finalizeCalls).To(Equal(2))
		})

		It("retries status persistence and anchors the clock on the retrying reconcile", func() {
			const timeout = time.Second
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id:          "timeout-plugin",
				transitions: []pluginsCore.Transition{runningTransition(base)},
			}
			failingClient := &failingStatusClient{Client: k8sClient, failUpdates: true}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, failingClient)
			nn := createTaskAction(
				"timeout-status-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).To(MatchError("status unavailable"))
			Expect(getTaskAction(nn).Status.AttemptStartedAt).To(BeNil())

			// The retry anchors on the controller clock: the failed reconcile left
			// no Queued entry to validate the plugin's reported time against.
			fakeClock.Step(timeout)
			failingClient.failUpdates = false
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			persisted := getTaskAction(nn)
			Expect(persisted.Status.AttemptStartedAt.Time).To(BeTemporally("==", base.Add(timeout)))
			// The deadline is read before recordAttemptStart, so enforcement starts
			// on the following reconcile.
			Expect(persisted.Status.TimeoutAt).To(BeNil())

			fakeClock.Step(timeout)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			persisted = getTaskAction(nn)
			Expect(persisted.Status.TimeoutAt.Time).To(BeTemporally("==", base.Add(2*timeout)))
			Expect(isTerminal(persisted)).To(BeTrue())
		})

		It("does not misclassify ordinary failure as timeout", func() {
			const timeout = time.Hour
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			fake := &fakePlugin{
				id: "timeout-plugin",
				transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure(
						"OrdinaryFailure",
						"ordinary failure",
						&pluginsCore.TaskInfo{OccurredAt: &base},
					)),
				},
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"timeout-ordinary-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 0),
			)

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			persisted := getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.ErrorState.Code).To(Equal("OrdinaryFailure"))
			Expect(persisted.Status.TimeoutAt).To(BeNil())
			Expect(recorded.RecordedEvents()).To(HaveLen(1))
			Expect(recorded.RecordedEvents()[0].GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_FAILED))
			Expect(fake.abortCalls).To(BeZero())
		})

		It("does not consume a user attempt for a system retry", func() {
			const timeout = time.Hour
			base := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			systemFailureAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: "timeout-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
						"TransientSystemFailure",
						"transient failure",
						&pluginsCore.TaskInfo{OccurredAt: &systemFailureAt},
					)),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"timeout-system-retry",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(time.Minute)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			persisted := getTaskAction(nn)
			Expect(persisted.Status.Attempts).To(Equal(uint32(1)))
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(1)))
			Expect(persisted.Status.AttemptStartedAt.Time).To(BeTemporally("==", base))
			Expect(persisted.Status.TimeoutAt).To(BeNil())
			Expect(isTerminal(persisted)).To(BeFalse())
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("reports the system failure before relaunching the attempt in place", func() {
			base := time.Date(2026, time.September, 18, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			preemptedAt := base.Add(time.Minute)
			const code = "WorkloadEvictedDueToPreempted"
			const message = "Pod was terminated by an external controller: Preempted to accommodate a workload"
			fake := &fakePlugin{
				id: "kueue-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
						code,
						message,
						&pluginsCore.TaskInfo{OccurredAt: &preemptedAt},
					)),
				},
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"system-retry-reported",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(time.Minute)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			events := recorded.RecordedEvents()
			Expect(len(events)).To(BeNumerically(">=", 2))
			Expect(events[len(events)-2].GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_RUNNING))
			retry := events[len(events)-1]
			Expect(retry.GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_QUEUED))
			Expect(retry.GetAttempt()).To(Equal(uint32(1)))
			// Events are stored under (action, attempt, phase, version) and a duplicate key
			// is dropped, so this event must not reuse a version the launch events of the
			// same attempt already spent in the same phase. Plugins count up from zero.
			Expect(retry.GetVersion()).To(Equal(systemRetryEventVersionBase))
			Expect(retry.GetVersion()).To(BeNumerically(">", 1000))
			// The store keeps this column in a signed 32-bit integer.
			Expect(retry.GetVersion()).To(BeNumerically("<", uint32(1)<<31))
			Expect(retry.GetErrorInfo()).To(BeNil())
			Expect(retry.GetClusterEvents()).To(HaveLen(2))
			Expect(retry.GetClusterEvents()[0].GetMessage()).To(Equal(systemRetryReason))
			warning := retry.GetClusterEvents()[1]
			Expect(warning.GetType()).To(Equal(workflow.ClusterEvent_TYPE_WARNING))
			Expect(warning.GetReason()).To(Equal(code))
			Expect(warning.GetMessage()).To(Equal("[" + code + "] " + message))
			Expect(warning.GetOccurredAt().AsTime()).To(BeTemporally("==", preemptedAt))

			persisted := getTaskAction(nn)
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(1)))
			Expect(persisted.Status.SystemRetries).To(Equal(uint32(1)))
			Expect(persisted.Status.PluginState).To(BeNil())
			Expect(isTerminal(persisted)).To(BeFalse())
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("gives every system retry of an attempt its own event version", func() {
			base := time.Date(2026, time.September, 21, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			preempted := func(at time.Time) pluginsCore.Transition {
				return pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
					"WorkloadEvictedDueToPreempted",
					"preempted",
					&pluginsCore.TaskInfo{OccurredAt: &at},
				))
			}
			// Preempted, relaunched and running again, then preempted a second time. Both
			// failures belong to the same attempt, so the progress in between does not
			// reset the system-failure count.
			fake := &fakePlugin{
				id: "kueue-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					preempted(base.Add(time.Minute)),
					runningTransition(base.Add(2 * time.Minute)),
					preempted(base.Add(3 * time.Minute)),
				},
			}
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, fakeClock, recorded, nil)
			nn := createTaskAction(
				"system-retry-twice",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			for i := 0; i < len(fake.transitions); i++ {
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(time.Minute)
			}

			// Both retries belong to attempt 1 and report Queued, so the version is all
			// that keeps the store from dropping the second as a duplicate of the first.
			retries := systemRetryEvents(recorded.RecordedEvents())
			Expect(retries).To(HaveLen(2))
			for _, retry := range retries {
				Expect(retry.GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_QUEUED))
				Expect(retry.GetAttempt()).To(Equal(uint32(1)))
			}
			Expect(retries[0].GetVersion()).To(Equal(systemRetryEventVersionBase))
			Expect(retries[1].GetVersion()).To(Equal(systemRetryEventVersionBase + 1))

			persisted := getTaskAction(nn)
			Expect(persisted.Status.Attempts).To(Equal(uint32(1)))
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(2)), "both failures count against the attempt")
			Expect(persisted.Status.SystemRetries).To(Equal(uint32(2)))
			Expect(isTerminal(persisted)).To(BeFalse())
		})

		It("fails the TaskAction once an attempt is relaunched past the system-failure limit", func() {
			base := time.Date(2026, time.October, 24, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			deleted := func(at time.Time) pluginsCore.Transition {
				return pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
					"ResourceDeletedExternally",
					"pod deleted",
					&pluginsCore.TaskInfo{OccurredAt: &at},
				))
			}
			// The pod is deleted every time it starts running. Each relaunch reports
			// Running again, which must not reset the count, or the pod would be
			// relaunched forever.
			var transitions []pluginsCore.Transition
			for i := 0; i <= int(executorconfig.DefaultMaxSystemFailures); i++ {
				transitions = append(transitions,
					runningTransition(base.Add(time.Duration(2*i)*time.Minute)),
					deleted(base.Add(time.Duration(2*i+1)*time.Minute)),
				)
			}
			fake := &fakePlugin{id: "k8s-plugin", transitions: transitions}
			r := newReconciler(fake, fakeClock, &fakeEventsClient{}, nil)
			nn := createTaskAction(
				"system-retry-limit",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			for i := 0; i < len(transitions); i++ {
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(time.Minute)
				if i < len(transitions)-1 {
					Expect(isTerminal(getTaskAction(nn))).To(BeFalse(), "reconcile %d", i)
				}
			}

			persisted := getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.ErrorState).NotTo(BeNil())
			Expect(persisted.Status.ErrorState.Code).To(Equal(MaxSystemFailuresExceededCode))
			Expect(persisted.Status.SystemFailures).To(Equal(executorconfig.DefaultMaxSystemFailures + 1))
			Expect(persisted.Status.Attempts).To(Equal(uint32(1)), "system failures do not consume user retries")
		})

		It("resets the system-failure count when a user failure starts a new attempt", func() {
			base := time.Date(2026, time.October, 24, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			preemptedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: "k8s-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
						"WorkloadEvictedDueToPreempted",
						"preempted",
						&pluginsCore.TaskInfo{OccurredAt: &preemptedAt},
					)),
					runningTransition(base.Add(2 * time.Minute)),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailure("UserError", "task raised", nil)),
				},
			}
			r := newReconciler(fake, fakeClock, &fakeEventsClient{}, nil)
			nn := createTaskAction(
				"system-failures-new-attempt",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			for i := 0; i < 3; i++ {
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				fakeClock.Step(time.Minute)
			}
			Expect(getTaskAction(nn).Status.SystemFailures).To(Equal(uint32(1)), "running again does not reset the count")

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			persisted := getTaskAction(nn)
			Expect(persisted.Status.Attempts).To(Equal(uint32(2)))
			Expect(persisted.Status.SystemFailures).To(BeZero(), "the new attempt starts with a clean count")
			Expect(persisted.Status.SystemRetries).To(Equal(uint32(1)))
			Expect(isTerminal(persisted)).To(BeFalse())
		})

		It("republishes a system retry under the same version until it is persisted", func() {
			base := time.Date(2026, time.September, 21, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			preemptedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: "kueue-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
						"WorkloadEvictedDueToPreempted",
						"preempted",
						&pluginsCore.TaskInfo{OccurredAt: &preemptedAt},
					)),
				},
			}
			recorded := &recordingEventsClient{}
			failingClient := &failingStatusClient{Client: k8sClient}
			r := newReconciler(fake, fakeClock, recorded, failingClient)
			nn := createTaskAction(
				"system-retry-republished",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			// The event goes out but the status does not, so the next reconcile meets the
			// same failure with the same counters and publishes it again.
			fakeClock.Step(time.Minute)
			failingClient.failUpdates = true
			_, err = r.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred())
			Expect(getTaskAction(nn).Status.SystemRetries).To(BeZero())

			fakeClock.Step(time.Minute)
			failingClient.failUpdates = false
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			retries := systemRetryEvents(recorded.RecordedEvents())
			Expect(retries).To(HaveLen(2))
			Expect(retries[0].GetVersion()).To(Equal(systemRetryEventVersionBase))
			Expect(retries[1].GetVersion()).To(Equal(systemRetryEventVersionBase), "the store drops it as a duplicate")
			Expect(getTaskAction(nn).Status.SystemRetries).To(Equal(uint32(1)))
		})

		It("retries even when the system retry event cannot be published", func() {
			base := time.Date(2026, time.September, 18, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			failedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: "kueue-plugin",
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSystemRetryableFailure(
						"WorkloadEvictedDueToPreempted",
						"preempted",
						&pluginsCore.TaskInfo{OccurredAt: &failedAt},
					)),
				},
			}
			// The event store rejects the retry event, as it does when its version cannot
			// be encoded. The attempt must still be retried rather than held back.
			rejecting := &retryEventRejectingClient{}
			r := newReconciler(fake, fakeClock, rejecting, nil)
			nn := createTaskAction(
				"system-retry-event-unavailable",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(time.Minute)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(rejecting.rejected).To(BeNumerically(">=", 1), "the retry event was rejected")
			persisted := getTaskAction(nn)
			Expect(persisted.Status.SystemFailures).To(Equal(uint32(1)), "the retry proceeded")
			Expect(persisted.Status.PluginState).To(BeNil(), "the plugin resource was reset")
			Expect(isTerminal(persisted)).To(BeFalse())
			Expect(fake.abortCalls).To(Equal(1))
		})

		const cleanupPluginID = "cleanup-plugin"

		It("cleans up the resource when a retryable failure with cleanup has no retries left", func() {
			base := time.Date(2026, time.October, 7, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			evictedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: cleanupPluginID,
				transitions: []pluginsCore.Transition{
					runningTransition(base),
					pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailureWithCleanup(
						"GangEvicted", "gang evicted by kueue (Preempted)", &pluginsCore.TaskInfo{OccurredAt: &evictedAt},
					)),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"cleanup-no-retries-left",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 0),
			)
			request := reconcile.Request{NamespacedName: nn}

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			fakeClock.Step(time.Minute)
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			persisted := getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.ErrorState.Code).To(Equal("GangEvicted"))
			Expect(fake.abortCalls).To(Equal(1), "the resource is deleted so it cannot run again")
		})

		It("cleans up the resource when the plugin reports a permanent failure with cleanup", func() {
			base := time.Date(2026, time.October, 7, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			failedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: cleanupPluginID,
				transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoFailed(
						pluginsCore.PhasePermanentFailure,
						&core.ExecutionError{Kind: core.ExecutionError_USER, Code: "KueueLocalQueueNotFound", Message: "no such queue"},
						&pluginsCore.TaskInfo{OccurredAt: &failedAt},
					).WithCleanupOnFailure()),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"cleanup-permanent-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())

			persisted := getTaskAction(nn)
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.ErrorState.Code).To(Equal("KueueLocalQueueNotFound"))
			Expect(persisted.Status.Attempts).To(Equal(uint32(1)), "a permanent failure is not retried")
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("leaves the resource alone for a permanent failure without cleanup", func() {
			base := time.Date(2026, time.October, 7, 0, 0, 0, 0, time.UTC)
			fakeClock := testingclock.NewFakeClock(base)
			failedAt := base.Add(time.Minute)
			fake := &fakePlugin{
				id: cleanupPluginID,
				transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoFailure(
						"OrdinaryFailure", "ordinary failure", &pluginsCore.TaskInfo{OccurredAt: &failedAt},
					)),
				},
			}
			r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
			nn := createTaskAction(
				"no-cleanup-permanent-failure",
				buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", time.Hour, 2),
			)

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(isTerminal(getTaskAction(nn))).To(BeTrue())
			Expect(fake.abortCalls).To(BeZero())
		})

		Context("k8s events and the status write", func() {
			startedAt := time.Date(2026, time.August, 25, 0, 0, 0, 0, time.UTC)

			// interceptor.NewClient needs a WithWatch; wrap the envtest config in one.
			watchClient := func() client.WithWatch {
				c, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
				Expect(err).NotTo(HaveOccurred())
				return c
			}

			k8sEventsFor := func(nn types.NamespacedName) []eventsv1.Event {
				list := &eventsv1.EventList{}
				Expect(k8sClient.List(ctx, list, client.InNamespace(nn.Namespace))).To(Succeed())
				var out []eventsv1.Event
				for _, e := range list.Items {
					if e.Regarding.Name == nn.Name {
						out = append(out, e)
					}
				}
				return out
			}

			It("emits before the status write, and the retried reconcile does not duplicate it", func() {
				// Fail only the write that carries the Running phase, and only once.
				// Earlier writes in the same reconcile (AttemptStartedAt) must succeed
				// so the reconcile reaches recordEvent.
				failures := 1
				flaky := interceptor.NewClient(watchClient(), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						ta, ok := obj.(*flyteorgv1.TaskAction)
						if ok && failures > 0 && ta.Status.PluginPhase == pluginsCore.PhaseRunning.String() {
							failures--
							return stderrors.New("injected status write failure")
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
				})
				fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{runningTransition(startedAt)}}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, testingclock.NewFakeClock(startedAt), recorded, flaky)
				r.K8sEventMode = K8sEventAll
				r.reportingInstance = "taskaction-controller-test"
				nn := createTaskAction("k8s-event-retry", buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0))
				request := reconcile.Request{NamespacedName: nn}

				_, err := r.Reconcile(ctx, request)
				Expect(err).To(MatchError(ContainSubstring("injected")))
				Expect(recorded.RecordedEvents()).To(HaveLen(1), "events service was called")
				k8sEvents := k8sEventsFor(nn)
				Expect(k8sEvents).To(HaveLen(1), "emitted before the failed status write, so it is not lost")
				first := k8sEvents[0]
				Expect(first.Reason).To(Equal(string(ReasonActionRunning)))
				uid := string(getTaskAction(nn).UID)
				Expect(first.Name).To(HavePrefix(uid+"."), "the name starts with the TaskAction UID")
				Expect(first.Name).To(HaveSuffix(".running.0"))

				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(recorded.RecordedEvents()).To(HaveLen(2), "re-recorded; the events DB dedups this")
				k8sEvents = k8sEventsFor(nn)
				Expect(k8sEvents).To(HaveLen(1), "the re-emitted k8s Event has the same name, so the API server keeps one")
				Expect(k8sEvents[0].Name).To(Equal(first.Name))
				Expect(k8sEvents[0].UID).To(Equal(first.UID), "the first k8s Event is kept, not replaced")
			})

			It("holds the status write until a failed k8s Event create succeeds", func() {
				failures := 1
				flaky := interceptor.NewClient(watchClient(), interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*eventsv1.Event); ok && failures > 0 {
							failures--
							return errors.NewServiceUnavailable("injected event create failure")
						}
						return c.Create(ctx, obj, opts...)
					},
				})
				fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{runningTransition(startedAt)}}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, testingclock.NewFakeClock(startedAt), recorded, flaky)
				r.K8sEventMode = K8sEventAll
				r.reportingInstance = "taskaction-controller-test"
				template := buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0)
				nn := createTaskAction("k8s-event-create-retry", template)
				request := reconcile.Request{NamespacedName: nn}

				_, err := r.Reconcile(ctx, request)
				Expect(err).To(MatchError(ContainSubstring("injected event create failure")))
				Expect(k8sEventsFor(nn)).To(BeEmpty())
				Expect(getTaskAction(nn).Status.PluginPhase).NotTo(Equal(pluginsCore.PhaseRunning.String()),
					"the status write waits for the k8s Event")

				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(recorded.RecordedEvents()).To(HaveLen(2), "re-recorded; the events DB dedups this")
				k8sEvents := k8sEventsFor(nn)
				Expect(k8sEvents).To(HaveLen(1))
				Expect(k8sEvents[0].Reason).To(Equal(string(ReasonActionRunning)))
				Expect(getTaskAction(nn).Status.PluginPhase).To(Equal(pluginsCore.PhaseRunning.String()))
			})

			It("keeps the terminal event when a step after the status write fails", func() {
				noPatch := interceptor.NewClient(watchClient(), interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return stderrors.New("injected label patch failure")
					},
				})
				fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{
					pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(&pluginsCore.TaskInfo{OccurredAt: &startedAt})),
				}}
				r := newReconciler(fake, testingclock.NewFakeClock(startedAt), &recordingEventsClient{}, noPatch)
				r.K8sEventMode = K8sEventTerminal
				r.reportingInstance = "taskaction-controller-test"
				nn := createTaskAction("k8s-event-terminal", buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0))

				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
				Expect(err).To(MatchError(ContainSubstring("injected")))
				Expect(isTerminal(getTaskAction(nn))).To(BeTrue(), "status was persisted before the patch failed")
				k8sEvents := k8sEventsFor(nn)
				Expect(k8sEvents).To(HaveLen(1))
				Expect(k8sEvents[0].Reason).To(Equal(string(ReasonActionSucceeded)))
			})
		})

		Context("action deadline", func() {
			withDeadline := func(template []byte, deadline time.Duration) []byte {
				tmpl := &core.TaskTemplate{}
				Expect(proto.Unmarshal(template, tmpl)).To(Succeed())
				tmpl.Metadata.Timeouts = &core.TimeoutStrategy{Deadline: durationpb.New(deadline)}
				data, err := proto.Marshal(tmpl)
				Expect(err).NotTo(HaveOccurred())
				return data
			}

			// The deadline is anchored on CreationTimestamp, which the API server sets from
			// the real clock, so each test starts its fake clock there.
			createdAt := func(nn types.NamespacedName) time.Time {
				return getTaskAction(nn).CreationTimestamp.Time
			}

			queuedTransition := func(at time.Time) pluginsCore.Transition {
				return pluginsCore.DoTransition(pluginsCore.PhaseInfoQueued(at, pluginsCore.DefaultPhaseVersion, "waiting"))
			}

			expectDeadlineExceeded := func(ta *flyteorgv1.TaskAction) {
				Expect(isTerminal(ta)).To(BeTrue())
				Expect(ta.Status.ErrorState).NotTo(BeNil())
				Expect(ta.Status.ErrorState.Code).To(Equal(TaskDeadlineExceededCode))
				Expect(ta.Status.ErrorState.Kind).To(Equal("USER"))
				Expect(ta.Status.Conditions).To(ContainElement(And(
					HaveField("Type", string(flyteorgv1.ConditionTypeFailed)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(flyteorgv1.ConditionReasonTimedOut)),
				)))
			}

			It("counts queue time and times out an action that never started", func() {
				const deadline = 30 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				fake := &fakePlugin{id: "timeout-plugin"}
				fake.handleFunc = func(context.Context, pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
					return queuedTransition(fakeClock.Now()), nil
				}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, fakeClock, recorded, nil)
				nn := createTaskAction(
					"deadline-queued",
					withDeadline(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 2), deadline),
				)
				created := createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				// Close to the deadline, the requeue is cut short so the deadline is not overshot.
				fakeClock.SetTime(created.Add(25 * time.Second))
				result, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(5 * time.Second))
				Expect(fake.handleCalls).To(Equal(1))

				fakeClock.SetTime(created.Add(deadline))
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				expectDeadlineExceeded(persisted)
				Expect(persisted.Status.Attempts).To(Equal(uint32(1)))
				Expect(persisted.Status.AttemptStartedAt).To(BeNil())
				Expect(fake.handleCalls).To(Equal(1))
				Expect(fake.abortCalls).To(Equal(1))
				Expect(fake.finalizeCalls).To(Equal(1))

				events := recorded.RecordedEvents()
				last := events[len(events)-1]
				Expect(last.GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_TIMED_OUT))
				Expect(last.GetUpdatedTime().AsTime()).To(BeTemporally("==", created.Add(deadline)))
				Expect(last.GetErrorInfo().GetCode()).To(Equal(TaskDeadlineExceededCode))
			})

			It("spans attempts and is not reset by a user retry", func() {
				const deadline = 30 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				fake := &fakePlugin{id: "timeout-plugin"}
				fake.handleFunc = func(_ context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
					if tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetID().GetRetryAttempt() == 0 {
						return pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailure("UserError", "task raised", nil)), nil
					}
					return runningTransition(fakeClock.Now()), nil
				}
				r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
				nn := createTaskAction(
					"deadline-spans-attempts",
					withDeadline(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 3), deadline),
				)
				created := createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				// Attempt 1 fails 10s in and is retried at once.
				fakeClock.SetTime(created.Add(10 * time.Second))
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(getTaskAction(nn).Status.Attempts).To(Equal(uint32(2)))

				// Attempt 2 starts running; its requeue is bounded by what is left of the deadline.
				fakeClock.SetTime(created.Add(20 * time.Second))
				result, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(10 * time.Second))
				Expect(isTerminal(getTaskAction(nn))).To(BeFalse())

				// Retries remain, but the deadline ends the action anyway.
				fakeClock.SetTime(created.Add(deadline))
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				expectDeadlineExceeded(persisted)
				Expect(persisted.Status.Attempts).To(Equal(uint32(2)))
				Expect(persisted.Status.ErrorState.Message).To(ContainSubstring("deadline of 30s across all attempts (attempt 2)"))
			})

			It("cuts a retry backoff short and times out without relaunching", func() {
				const deadline = 30 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				failed := pluginsCore.DoTransition(pluginsCore.PhaseInfoRetryableFailure("UserError", "task raised", nil))
				fake := &fakePlugin{id: "timeout-plugin", transitions: []pluginsCore.Transition{failed}}
				r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
				backoff := &core.Backoff{Base: durationpb.New(time.Minute)}
				nn := createTaskAction(
					"deadline-backoff",
					withDeadline(
						withRetryBackoff(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 2), backoff),
						deadline,
					),
				)
				created := createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				fakeClock.SetTime(created)
				result, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(getTaskAction(nn).Status.NextAttemptAt.Time).To(BeTemporally("==", created.Add(time.Minute)))
				Expect(result.RequeueAfter).To(Equal(deadline))

				fakeClock.SetTime(created.Add(10 * time.Second))
				result, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(20 * time.Second))
				Expect(fake.handleCalls).To(Equal(1))

				fakeClock.SetTime(created.Add(deadline))
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				expectDeadlineExceeded(persisted)
				Expect(persisted.Status.Attempts).To(Equal(uint32(2)))
				Expect(persisted.Status.NextAttemptAt).To(BeNil())
				Expect(fake.handleCalls).To(Equal(1))
			})

			It("keeps max-runtime retries until the deadline ends the action", func() {
				const timeout = 5 * time.Second
				const deadline = 12 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				attemptStarts := map[uint32]time.Time{}
				fake := &fakePlugin{id: "timeout-plugin"}
				fake.handleFunc = func(_ context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
					attempt := tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetID().GetRetryAttempt() + 1
					startedAt, ok := attemptStarts[attempt]
					if !ok {
						startedAt = fakeClock.Now()
						attemptStarts[attempt] = startedAt
					}
					return runningTransition(startedAt), nil
				}
				recorded := &recordingEventsClient{}
				r := newReconciler(fake, fakeClock, recorded, nil)
				nn := createTaskAction(
					"deadline-after-max-runtime",
					withDeadline(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", timeout, 5), deadline),
				)
				created := createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				fakeClock.SetTime(created)
				for attempt := uint32(1); attempt <= 2; attempt++ {
					_, err := r.Reconcile(ctx, request)
					Expect(err).NotTo(HaveOccurred())
					fakeClock.Step(timeout)
					_, err = r.Reconcile(ctx, request)
					Expect(err).NotTo(HaveOccurred())
					persisted := getTaskAction(nn)
					Expect(isTerminal(persisted)).To(BeFalse())
					Expect(persisted.Status.Attempts).To(Equal(attempt + 1))
				}

				// Attempt 3 would run until created+15s, but the deadline at created+12s comes first.
				result, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(2 * time.Second))

				fakeClock.Step(2 * time.Second)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				expectDeadlineExceeded(persisted)
				Expect(persisted.Status.Attempts).To(Equal(uint32(3)))

				var timeoutCodes []string
				for _, event := range recorded.RecordedEvents() {
					if event.GetPhase() == common.ActionPhase_ACTION_PHASE_TIMED_OUT {
						timeoutCodes = append(timeoutCodes, event.GetErrorInfo().GetCode())
					}
				}
				Expect(timeoutCodes).To(Equal([]string{
					TaskExecutionTimedOutCode,
					TaskExecutionTimedOutCode,
					TaskDeadlineExceededCode,
				}))
			})

			It("lets a result that finished before the deadline win over a late reconcile", func() {
				const deadline = 30 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				var created time.Time
				fake := &fakePlugin{id: "timeout-plugin"}
				fake.handleFunc = func(_ context.Context, tCtx pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
					Expect(tCtx.PluginStateWriter().Put(1, "launched")).To(Succeed())
					if fake.handleCalls == 1 {
						return runningTransition(fakeClock.Now()), nil
					}
					finishedAt := created.Add(20 * time.Second)
					return pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(&pluginsCore.TaskInfo{OccurredAt: &finishedAt})), nil
				}
				r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
				nn := createTaskAction(
					"deadline-success-before",
					withDeadline(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0), deadline),
				)
				created = createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				fakeClock.SetTime(created)
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(getTaskAction(nn).Status.PluginState).NotTo(BeEmpty())

				// The controller only gets back to the action after the deadline.
				fakeClock.SetTime(created.Add(time.Minute))
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				persisted := getTaskAction(nn)
				Expect(persisted.Status.ErrorState).To(BeNil())
				Expect(persisted.Status.Conditions).To(ContainElement(And(
					HaveField("Type", string(flyteorgv1.ConditionTypeSucceeded)),
					HaveField("Status", metav1.ConditionTrue),
				)))
				Expect(fake.abortCalls).To(BeZero())
			})

			It("resumes deadline cleanup after an Abort failure", func() {
				const deadline = 30 * time.Second
				fakeClock := testingclock.NewFakeClock(time.Now())
				fake := &fakePlugin{
					id:          "timeout-plugin",
					abortErrors: []error{stderrors.New("abort failed")},
				}
				fake.handleFunc = func(context.Context, pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
					return queuedTransition(fakeClock.Now()), nil
				}
				r := newReconciler(fake, fakeClock, &recordingEventsClient{}, nil)
				nn := createTaskAction(
					"deadline-abort-failure",
					withDeadline(buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 2), deadline),
				)
				created := createdAt(nn)
				request := reconcile.Request{NamespacedName: nn}

				fakeClock.SetTime(created.Add(deadline))
				result, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(TaskActionDefaultRequeueDuration))
				pending := getTaskAction(nn)
				Expect(isTerminal(pending)).To(BeFalse())
				Expect(pending.Status.TimeoutAt.Time).To(BeTemporally("==", created.Add(deadline)))

				fakeClock.Step(TaskActionDefaultRequeueDuration)
				_, err = r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				expectDeadlineExceeded(getTaskAction(nn))
				Expect(fake.abortCalls).To(Equal(2))
				Expect(fake.handleCalls).To(BeZero())
			})
		})
	})

	Context("terminal failure cleanup", func() {
		ctx := context.Background()
		var created []types.NamespacedName

		createTaskAction := func(name string) types.NamespacedName {
			nn := types.NamespacedName{Name: name, Namespace: "default"}
			Expect(k8sClient.Create(ctx, &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:       nn.Name,
					Namespace:  nn.Namespace,
					Finalizers: []string{taskActionFinalizer},
				},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "cleanup-run",
					Project:       "cleanup-project",
					Domain:        "cleanup-domain",
					ActionName:    name,
					InputURI:      "file:///tmp/input",
					RunOutputBase: "file:///tmp/output",
					TaskType:      "timeout-test",
					TaskTemplate:  buildTaskTemplateBytesWithTimeoutAndRetries("timeout-test", "busybox", 0, 0),
				},
			})).To(Succeed())
			created = append(created, nn)
			return nn
		}

		newReconciler := func(fake *fakePlugin, eventsClient workflowconnect.EventsProxyServiceClient) *TaskActionReconciler {
			return &TaskActionReconciler{
				Client:         k8sClient,
				Scheme:         k8sClient.Scheme(),
				Recorder:       events.NewFakeRecorder(20),
				PluginRegistry: newFakePluginRegistry(fake),
				DataStore:      dataStore,
				eventsClient:   eventsClient,
			}
		}

		failingWith := func(failure pluginsCore.PhaseInfo) *fakePlugin {
			return &fakePlugin{
				id:          "cleanup-plugin",
				transitions: []pluginsCore.Transition{pluginsCore.DoTransition(failure)},
			}
		}

		reconcileFailure := func(name string, failure pluginsCore.PhaseInfo) (*fakePlugin, *flyteorgv1.TaskAction) {
			nn := createTaskAction(name)
			fake := failingWith(failure)
			_, err := newReconciler(fake, &recordingEventsClient{}).Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())

			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			return fake, persisted
		}

		AfterEach(func() {
			for _, nn := range created {
				resource := &flyteorgv1.TaskAction{}
				if err := k8sClient.Get(ctx, nn, resource); err != nil {
					Expect(errors.IsNotFound(err)).To(BeTrue())
					continue
				}
				resource.Finalizers = nil
				Expect(k8sClient.Update(ctx, resource)).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, resource))).To(Succeed())
			}
			created = nil
		})

		It("aborts the plugin resource when a permanent failure requests cleanup", func() {
			now := time.Now()
			fake, persisted := reconcileFailure("cleanup-permanent", pluginsCore.PhaseInfoFailureWithCleanup(
				"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))

			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("aborts the plugin resource when the last attempt fails with cleanup requested", func() {
			now := time.Now()
			fake, persisted := reconcileFailure("cleanup-retries-exhausted", pluginsCore.PhaseInfoRetryableFailureWithCleanup(
				"ImagePullBackOff", "image pull back-off", &pluginsCore.TaskInfo{OccurredAt: &now}))

			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(persisted.Status.ErrorState.Code).To(Equal("ImagePullBackOff"))
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("leaves the plugin resource alone when the failure does not request cleanup", func() {
			now := time.Now()
			fake, persisted := reconcileFailure("cleanup-not-requested", pluginsCore.PhaseInfoFailure(
				"OrdinaryFailure", "ordinary failure", &pluginsCore.TaskInfo{OccurredAt: &now}))

			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(fake.abortCalls).To(BeZero())
		})

		It("keeps the plugin resource until the failure is persisted", func() {
			now := time.Now()
			nn := createTaskAction("cleanup-after-persist")
			fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
				"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
			r := newReconciler(fake, &failingEventsClient{failures: 1})

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).To(HaveOccurred())
			Expect(fake.abortCalls).To(BeZero())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(isTerminal(persisted)).To(BeTrue())
			Expect(fake.abortCalls).To(Equal(1))
		})

		It("resumes cleanup after a crash following terminal persistence", func() {
			nn := createTaskAction("cleanup-crash-persist")
			now := time.Now()
			fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
				"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
			recorded := &recordingEventsClient{}
			r := newReconciler(fake, recorded)
			crash := stderrors.New("controller stopped after status persistence")
			r.Client = &failingStatusClient{
				Client: k8sClient,
				afterUpdate: func() {
					panic(crash)
				},
			}
			request := reconcile.Request{NamespacedName: nn}
			Expect(func() { _, _ = r.Reconcile(ctx, request) }).To(PanicWith(crash))
			Expect(fake.abortCalls).To(BeZero())
			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(isTerminal(persisted)).To(BeTrue())
			failure := persisted.Status.ErrorState
			GinkgoWriter.Printf("after_crash phase=%s cleanup_pending=%t abort_calls=%d\n",
				persisted.Status.PluginPhase,
				meta.IsStatusConditionTrue(persisted.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending)),
				fake.abortCalls)

			_, err := newReconciler(fake, recorded).Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.abortCalls).To(Equal(1))
			Expect(fake.handleCalls).To(Equal(1))
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(persisted.Status.ErrorState).To(Equal(failure))
			GinkgoWriter.Printf("after_restart phase=%s cleanup_pending=%t abort_calls=%d error_code=%s\n",
				persisted.Status.PluginPhase,
				meta.IsStatusConditionTrue(persisted.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending)),
				fake.abortCalls, persisted.Status.ErrorState.Code)
			Expect(recorded.RecordedEvents()).To(HaveLen(1))
			Expect(recorded.RecordedEvents()[0].GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_FAILED))
		})

		DescribeTable("allows garbage collection after a restart without the cleanup plugin",
			func(deleting bool) {
				nn := createTaskAction(fmt.Sprintf("cleanup-missing-plugin-%t", deleting))
				now := time.Now()
				fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
					"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
				fake.abortErrors = []error{stderrors.New("cleanup temporarily unavailable")}
				recorded := &recordingEventsClient{}
				request := reconcile.Request{NamespacedName: nn}
				_, err := newReconciler(fake, recorded).Reconcile(ctx, request)
				Expect(err).To(HaveOccurred())

				persisted := &flyteorgv1.TaskAction{}
				Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
				Expect(isTerminal(persisted)).To(BeTrue())
				Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
					string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
				failure := persisted.Status.ErrorState.DeepCopy()
				if deleting {
					Expect(k8sClient.Delete(ctx, persisted)).To(Succeed())
				}

				restarted := newReconciler(fake, recorded)
				restarted.PluginRegistry = executorplugin.NewRegistry(nil, emptyPluginRegistry{})
				Expect(restarted.PluginRegistry.Initialize(ctx)).To(Succeed())
				result, err := restarted.Reconcile(ctx, request)
				getErr := k8sClient.Get(ctx, nn, persisted)
				deleted := errors.IsNotFound(getErr)
				labeled := persisted.Labels[LabelTerminationStatus] == LabelValueTerminated
				GinkgoWriter.Printf("missing_plugin deleting=%t cleanup_pending=true reconcile_error=%v "+
					"action_deleted=%t gc_labeled=%t\n",
					deleting, err, deleted, labeled)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeZero())
				if deleting {
					Expect(deleted).To(BeTrue())
				} else {
					Expect(getErr).NotTo(HaveOccurred())
					Expect(labeled).To(BeTrue())
					Expect(persisted.Status.ErrorState).To(Equal(failure))
					Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
						string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
					gc := NewGarbageCollector(k8sClient, k8sClient, time.Minute, 0, metricnoop.NewMeterProvider())
					Expect(gc.collect(ctx)).To(Succeed())
					Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
					deletionRequested := !persisted.DeletionTimestamp.IsZero()
					Expect(deletionRequested).To(BeTrue())
					_, err = restarted.Reconcile(ctx, request)
					Expect(err).NotTo(HaveOccurred())
					deleted = errors.IsNotFound(k8sClient.Get(ctx, nn, persisted))
					GinkgoWriter.Printf("missing_plugin_gc deletion_requested=%t action_deleted=%t\n", deletionRequested, deleted)
					Expect(deleted).To(BeTrue())
				}
				Expect(fake.handleCalls).To(Equal(1))
				Expect(fake.abortCalls).To(Equal(1))
				Expect(recorded.RecordedEvents()).To(HaveLen(1))
				Expect(recorded.RecordedEvents()[0].GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_FAILED))
			},
			Entry("before deletion", false),
			Entry("during deletion", true),
		)

		It("keeps the finalizer of a replacement TaskAction", func() {
			nn := createTaskAction("cleanup-replaced")
			original := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, original)).To(Succeed())
			Expect(k8sClient.Delete(ctx, original)).To(Succeed())
			deleting := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, deleting)).To(Succeed())
			deleting.Finalizers = nil
			Expect(k8sClient.Update(ctx, deleting)).To(Succeed())
			createTaskAction(nn.Name)
			replacement := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, replacement)).To(Succeed())
			Expect(replacement.UID).NotTo(Equal(original.UID))

			r := &TaskActionReconciler{Client: k8sClient}
			_, err := r.removeFinalizer(ctx, original)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, nn, replacement)).To(Succeed())
			GinkgoWriter.Printf("replacement_task old_uid=%s new_uid=%s finalizers=%v\n",
				original.UID, replacement.UID, replacement.Finalizers)
			Expect(replacement.Finalizers).To(ConsistOf(taskActionFinalizer))
		})

		DescribeTable("preserves concurrent metadata during terminal finalization",
			func(conflict bool) {
				nn := createTaskAction(fmt.Sprintf("cleanup-metadata-%t", conflict))
				now := time.Now()
				fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
					"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
				fake.abortErrors = []error{stderrors.New("cleanup temporarily unavailable")}
				recorded := &recordingEventsClient{}
				request := reconcile.Request{NamespacedName: nn}
				_, err := newReconciler(fake, recorded).Reconcile(ctx, request)
				Expect(err).To(HaveOccurred())

				persisted := &flyteorgv1.TaskAction{}
				Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
				Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
					string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
				failure := persisted.Status.ErrorState.DeepCopy()
				persisted.Finalizers = append(persisted.Finalizers, "example.org/other-controller")
				Expect(k8sClient.Update(ctx, persisted)).To(Succeed())
				Expect(k8sClient.Delete(ctx, persisted)).To(Succeed())

				apiClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
				Expect(err).NotTo(HaveOccurred())
				metadataUpdated := false
				finalizerWriteUpdated := false
				conflicts := 0
				restarted := newReconciler(fake, recorded)
				restarted.Client = interceptor.NewClient(apiClient, interceptor.Funcs{
					Get: func(
						callCtx context.Context, c client.WithWatch, key client.ObjectKey,
						obj client.Object, opts ...client.GetOption,
					) error {
						if err := c.Get(callCtx, key, obj, opts...); err != nil {
							return err
						}
						if metadataUpdated || key != nn {
							return nil
						}
						metadataUpdated = true
						return c.Patch(callCtx, obj.(*flyteorgv1.TaskAction).DeepCopy(),
							client.RawPatch(types.MergePatchType, []byte(`{"metadata":{
								"annotations":{"example.org/cleanup-note":"kept"},
								"labels":{"example.org/cleanup-owner":"other-controller"}
							}}`)))
					},
					Update: func(
						callCtx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption,
					) error {
						if conflict && !finalizerWriteUpdated {
							finalizerWriteUpdated = true
							if err := c.Patch(callCtx, obj.(*flyteorgv1.TaskAction).DeepCopy(),
								client.RawPatch(types.MergePatchType, []byte(`{"metadata":{
									"annotations":{"example.org/finalizer-note":"kept"}
								}}`))); err != nil {
								return err
							}
						}
						err := c.Update(callCtx, obj, opts...)
						if errors.IsConflict(err) {
							conflicts++
						}
						return err
					},
				})

				result, err := restarted.Reconcile(ctx, request)
				Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
				GinkgoWriter.Printf("cleanup_metadata race=%t error=%v note=%q owner=%q finalizers=%v conflicts=%d\n",
					conflict, err, persisted.Annotations["example.org/cleanup-note"],
					persisted.Labels["example.org/cleanup-owner"], persisted.Finalizers, conflicts)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeZero())
				Expect(persisted.Annotations["example.org/cleanup-note"]).To(Equal("kept"))
				Expect(persisted.Labels["example.org/cleanup-owner"]).To(Equal("other-controller"))
				Expect(persisted.Finalizers).To(ConsistOf("example.org/other-controller"))
				Expect(persisted.Status.ErrorState).To(Equal(failure))
				Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
					string(flyteorgv1.ConditionTypeCleanupPending))).To(BeFalse())
				if conflict {
					Expect(persisted.Annotations["example.org/finalizer-note"]).To(Equal("kept"))
					Expect(conflicts).To(Equal(1))
				}
				Expect(recorded.RecordedEvents()).To(HaveLen(1))
			},
			Entry("after the initial read", false),
			Entry("during the finalizer write", true),
		)

		DescribeTable("allows garbage collection when terminal cleanup cannot build its context",
			func(deleting bool) {
				nn := createTaskAction(fmt.Sprintf("cleanup-context-%t", deleting))
				now := time.Now()
				fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
					"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
				fake.abortErrors = []error{stderrors.New("cleanup temporarily unavailable")}
				recorded := &recordingEventsClient{}
				request := reconcile.Request{NamespacedName: nn}
				_, err := newReconciler(fake, recorded).Reconcile(ctx, request)
				Expect(err).To(HaveOccurred())

				persisted := &flyteorgv1.TaskAction{}
				Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
				Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
					string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
				failure := persisted.Status.ErrorState.DeepCopy()
				persisted.Spec.RunOutputBase = "://"
				Expect(k8sClient.Update(ctx, persisted)).To(Succeed())
				if deleting {
					Expect(k8sClient.Delete(ctx, persisted)).To(Succeed())
				}

				restarted := newReconciler(fake, recorded)
				result, err := restarted.Reconcile(ctx, request)
				getErr := k8sClient.Get(ctx, nn, persisted)
				deleted := errors.IsNotFound(getErr)
				labeled := persisted.Labels[LabelTerminationStatus] == LabelValueTerminated
				GinkgoWriter.Printf("cleanup_context deleting=%t reconcile_error=%v action_deleted=%t gc_labeled=%t\n",
					deleting, err, deleted, labeled)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeZero())
				if deleting {
					Expect(deleted).To(BeTrue())
					Expect(restarted.Recorder.(*events.FakeRecorder).Events).To(
						Receive(ContainSubstring("Underlying resources may need manual cleanup")))
				} else {
					Expect(getErr).NotTo(HaveOccurred())
					Expect(labeled).To(BeTrue())
					Expect(persisted.Status.ErrorState).To(Equal(failure))
					Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
						string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
				}
				Expect(fake.handleCalls).To(Equal(1))
				Expect(fake.abortCalls).To(Equal(1))
				Expect(fake.finalizeCalls).To(BeZero())
				Expect(recorded.RecordedEvents()).To(HaveLen(1))
			},
			Entry("before deletion", false),
			Entry("during finalization", true),
		)

		DescribeTable("retries failed terminal cleanup after a restart",
			func(deleting bool) {
				nn := createTaskAction(fmt.Sprintf("cleanup-recovery-%t", deleting))
				now := time.Now()
				fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
					"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
				fake.abortErrors = []error{stderrors.New("cleanup temporarily unavailable")}
				recorded := &recordingEventsClient{}
				request := reconcile.Request{NamespacedName: nn}
				result, err := newReconciler(fake, recorded).Reconcile(ctx, request)
				Expect(err).To(HaveOccurred())
				persisted := &flyteorgv1.TaskAction{}
				Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
				Expect(isTerminal(persisted)).To(BeTrue())
				failure := persisted.Status.ErrorState
				GinkgoWriter.Printf("abort_error deleting=%t phase=%s cleanup_pending=%t abort_calls=%d reconcile_error=%v\n",
					deleting, persisted.Status.PluginPhase,
					meta.IsStatusConditionTrue(persisted.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending)),
					fake.abortCalls, err)
				if deleting {
					Expect(k8sClient.Delete(ctx, persisted)).To(Succeed())
				}

				result, err = newReconciler(fake, recorded).Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())
				Expect(fake.abortCalls).To(Equal(2))
				Expect(fake.handleCalls).To(Equal(1))
				if deleting {
					Expect(errors.IsNotFound(k8sClient.Get(ctx, nn, persisted))).To(BeTrue())
					Expect(fake.finalizeCalls).To(Equal(1))
					GinkgoWriter.Printf("finalized action_deleted=true abort_calls=%d finalize_calls=%d\n",
						fake.abortCalls, fake.finalizeCalls)
				} else {
					Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
					Expect(persisted.Status.ErrorState).To(Equal(failure))
					GinkgoWriter.Printf("after_retry phase=%s cleanup_pending=%t abort_calls=%d error_code=%s\n",
						persisted.Status.PluginPhase,
						meta.IsStatusConditionTrue(persisted.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending)),
						fake.abortCalls, persisted.Status.ErrorState.Code)
					_, err = newReconciler(fake, recorded).Reconcile(ctx, request)
					Expect(err).NotTo(HaveOccurred())
					Expect(fake.abortCalls).To(Equal(2))
				}
				Expect(recorded.RecordedEvents()).To(HaveLen(1))
				Expect(recorded.RecordedEvents()[0].GetPhase()).To(Equal(common.ActionPhase_ACTION_PHASE_FAILED))
			},
			Entry("while the action remains available", false),
			Entry("during finalization", true),
		)

		It("labels the action for GC and removes the finalizer when terminal cleanup keeps failing", func() {
			nn := createTaskAction("cleanup-persistent-failure")
			now := time.Now()
			fake := failingWith(pluginsCore.PhaseInfoFailureWithCleanup(
				"ContainerCannotRun", "container cannot run", &pluginsCore.TaskInfo{OccurredAt: &now}))
			abortErr := stderrors.New("forbidden")
			fake.abortErrors = []error{abortErr, abortErr}
			recorded := &recordingEventsClient{}
			request := reconcile.Request{NamespacedName: nn}
			_, err := newReconciler(fake, recorded).Reconcile(ctx, request)
			Expect(err).To(MatchError(abortErr))

			persisted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, nn, persisted)).To(Succeed())
			Expect(persisted.Labels[LabelTerminationStatus]).To(Equal(LabelValueTerminated))
			Expect(meta.IsStatusConditionTrue(persisted.Status.Conditions,
				string(flyteorgv1.ConditionTypeCleanupPending))).To(BeTrue())
			Expect(k8sClient.Delete(ctx, persisted)).To(Succeed())

			_, err = newReconciler(fake, recorded).Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, nn, persisted))).To(BeTrue())
			Expect(fake.abortCalls).To(Equal(2))
			Expect(fake.finalizeCalls).To(Equal(1))
		})
	})

	Context("resetPluginResource", func() {
		It("aborts the plugin and clears persisted plugin state", func() {
			r := &TaskActionReconciler{}
			ta := &flyteorgv1.TaskAction{}
			ta.Status.PluginState = []byte("stale")
			ta.Status.PluginStateVersion = 1

			fp := &fakePlugin{id: "pod"}
			r.resetPluginResource(context.Background(), ta, fp, nil)

			Expect(fp.abortCalls).To(Equal(1))
			Expect(ta.Status.PluginState).To(BeNil())
			Expect(ta.Status.PluginStateVersion).To(Equal(uint8(0)))
		})
	})

	Context("isSystemRetryableFailure", func() {
		It("is true for PhaseInfoSystemRetryableFailure (PhaseRetryableFailure + kind SYSTEM)", func() {
			info := pluginsCore.PhaseInfoSystemRetryableFailure("ResourceDeletedExternally", "node lost", nil)
			Expect(isSystemRetryableFailure(info)).To(BeTrue())
		})

		It("is false for a user-kind retryable failure", func() {
			info := pluginsCore.PhaseInfoRetryableFailure("OOMKilled", "container OOMKilled", nil)
			Expect(isSystemRetryableFailure(info)).To(BeFalse())
		})

		It("is false for a permanent failure", func() {
			info := pluginsCore.PhaseInfoFailure("BadInput", "invalid spec", nil)
			Expect(isSystemRetryableFailure(info)).To(BeFalse())
		})

		It("is false for a running phase", func() {
			info := pluginsCore.PhaseInfoRunning(0, nil)
			Expect(isSystemRetryableFailure(info)).To(BeFalse())
		})
	})

	Context("systemErrorFromPhaseInfo", func() {
		It("formats code and message from the ExecutionError", func() {
			info := pluginsCore.PhaseInfoSystemRetryableFailure("ResourceDeletedExternally", "node lost", nil)
			err := systemErrorFromPhaseInfo(info)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ResourceDeletedExternally"))
			Expect(err.Error()).To(ContainSubstring("node lost"))
		})
	})

	Context("errorStateFromExecError", func() {
		It("returns nil for nil input", func() {
			Expect(errorStateFromExecError(nil)).To(BeNil())
		})

		It("preserves Code, Kind=USER, and Message", func() {
			es := errorStateFromExecError(&core.ExecutionError{
				Code:    "OOMKilled",
				Kind:    core.ExecutionError_USER,
				Message: "container OOMKilled",
			})
			Expect(es).NotTo(BeNil())
			Expect(es.Code).To(Equal("OOMKilled"))
			Expect(es.Kind).To(Equal("USER"))
			Expect(es.Message).To(Equal("container OOMKilled"))
		})

		It("maps ExecutionError_SYSTEM kind to \"SYSTEM\"", func() {
			es := errorStateFromExecError(&core.ExecutionError{
				Code: "InternalError",
				Kind: core.ExecutionError_SYSTEM,
			})
			Expect(es.Kind).To(Equal("SYSTEM"))
		})

		It("leaves Kind empty when ExecutionError kind is UNKNOWN", func() {
			es := errorStateFromExecError(&core.ExecutionError{
				Code: "Unknown",
				Kind: core.ExecutionError_UNKNOWN,
			})
			Expect(es.Kind).To(Equal(""))
		})
	})

	Context("taskActionStatusChanged", func() {
		It("should detect PhaseHistory changes", func() {
			oldStatus := flyteorgv1.TaskActionStatus{
				PhaseHistory: []flyteorgv1.PhaseTransition{
					{Phase: "Queued", OccurredAt: metav1.Now()},
				},
			}
			newStatus := flyteorgv1.TaskActionStatus{
				PhaseHistory: []flyteorgv1.PhaseTransition{
					{Phase: "Queued", OccurredAt: metav1.Now()},
					{Phase: "Executing", OccurredAt: metav1.Now()},
				},
			}
			Expect(taskActionStatusChanged(oldStatus, newStatus)).To(BeTrue())
		})

		It("should return false when nothing changed", func() {
			now := metav1.Now()
			status := flyteorgv1.TaskActionStatus{
				PhaseHistory: []flyteorgv1.PhaseTransition{
					{Phase: "Queued", OccurredAt: now},
				},
			}
			Expect(taskActionStatusChanged(status, status)).To(BeFalse())
		})

		It("should detect PhaseHistory addition from empty", func() {
			oldStatus := flyteorgv1.TaskActionStatus{}
			newStatus := flyteorgv1.TaskActionStatus{
				PhaseHistory: []flyteorgv1.PhaseTransition{
					{Phase: "Queued", OccurredAt: metav1.Now()},
				},
			}
			Expect(taskActionStatusChanged(oldStatus, newStatus)).To(BeTrue())
		})
	})

	Context("When a TaskAction is deleted (abort flow)", func() {
		const abortResourceName = "abort-test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      abortResourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			resource := &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:       abortResourceName,
					Namespace:  "default",
					Finalizers: []string{taskActionFinalizer},
				},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "abort-run",
					Project:       "abort-project",
					Domain:        "abort-domain",
					ActionName:    "abort-action",
					InputURI:      "/tmp/input",
					RunOutputBase: "/tmp/output",
					TaskType:      "python",
					TaskTemplate:  buildTaskTemplateBytes("python", "python:3.11"),
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			resource := &flyteorgv1.TaskAction{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err == nil {
				resource.Finalizers = nil
				Expect(k8sClient.Update(ctx, resource)).To(Succeed())
			}
		})

		It("should emit an ACTION_PHASE_ABORTED event before removing the finalizer", func() {
			recorder := &recordingEventsClient{}
			reconciler := &TaskActionReconciler{
				Client:         k8sClient,
				Scheme:         k8sClient.Scheme(),
				Recorder:       events.NewFakeRecorder(10),
				PluginRegistry: pluginRegistry,
				DataStore:      dataStore,
				eventsClient:   recorder,
			}

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Finalizer should have been removed — object is gone.
			deleted := &flyteorgv1.TaskAction{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, deleted)).NotTo(Succeed())

			// An ABORTED event must have been emitted.
			recorded := recorder.RecordedEvents()
			Expect(recorded).NotTo(BeEmpty())
			phases := make([]interface{}, len(recorded))
			for i, e := range recorded {
				phases[i] = e.GetPhase()
			}
			Expect(phases).To(ContainElement(common.ActionPhase_ACTION_PHASE_ABORTED))
		})

		It("should finalize a terminal TaskAction without aborting it or emitting ACTION_PHASE_ABORTED", func() {
			fake := &fakePlugin{id: "timeout-plugin"}
			terminalResource := &flyteorgv1.TaskAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "abort-terminal-resource",
					Namespace:  "default",
					Finalizers: []string{taskActionFinalizer},
				},
				Spec: flyteorgv1.TaskActionSpec{
					RunName:       "terminal-run",
					Project:       "terminal-project",
					Domain:        "terminal-domain",
					ActionName:    "terminal-action",
					InputURI:      "/tmp/input",
					RunOutputBase: "/tmp/output",
					TaskType:      "timeout-test",
					TaskTemplate:  buildTaskTemplateBytes("timeout-test", "busybox"),
				},
			}
			Expect(k8sClient.Create(ctx, terminalResource)).To(Succeed())
			terminalResource.Status.Conditions = []metav1.Condition{{
				Type:               string(flyteorgv1.ConditionTypeSucceeded),
				Status:             metav1.ConditionTrue,
				Reason:             string(flyteorgv1.ConditionReasonCompleted),
				Message:            "TaskAction completed successfully",
				LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, terminalResource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, terminalResource)).To(Succeed())

			recorder := &recordingEventsClient{}
			reconciler := &TaskActionReconciler{
				Client:         k8sClient,
				Scheme:         k8sClient.Scheme(),
				Recorder:       events.NewFakeRecorder(10),
				PluginRegistry: newFakePluginRegistry(fake),
				DataStore:      dataStore,
				eventsClient:   recorder,
			}

			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "abort-terminal-resource", Namespace: "default"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
			Expect(fake.abortCalls).To(BeZero())
			Expect(fake.finalizeCalls).To(Equal(1))

			deleted := &flyteorgv1.TaskAction{}
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "abort-terminal-resource", Namespace: "default"}, deleted))).To(BeTrue())

			recorded := recorder.RecordedEvents()
			phases := make([]interface{}, 0, len(recorded))
			for _, e := range recorded {
				phases = append(phases, e.GetPhase())
			}
			Expect(phases).NotTo(ContainElement(common.ActionPhase_ACTION_PHASE_ABORTED))
		})
	})

	Context("toClusterEvents", func() {
		It("should include both phase reason and additional reasons", func() {
			phaseOccurredAt := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)
			eventOccurredAt := phaseOccurredAt.Add(2 * time.Minute)
			fallbackTime := metav1.NewTime(phaseOccurredAt.Add(5 * time.Minute))

			phaseInfo := pluginsCore.PhaseInfoQueuedWithTaskInfo(
				phaseOccurredAt,
				pluginsCore.DefaultPhaseVersion,
				"cluster is creating",
				&pluginsCore.TaskInfo{
					OccurredAt: &phaseOccurredAt,
					AdditionalReasons: []pluginsCore.ReasonInfo{
						{
							Reason:     "Head pod pending",
							OccurredAt: &eventOccurredAt,
						},
					},
				},
			)

			events := toClusterEvents(phaseInfo, timestamppb.New(fallbackTime.Time))
			Expect(events).To(HaveLen(2))
			Expect(events[0].GetMessage()).To(Equal("cluster is creating"))
			Expect(events[0].GetOccurredAt().AsTime()).To(Equal(phaseOccurredAt))
			Expect(events[1].GetMessage()).To(Equal("Head pod pending"))
			Expect(events[1].GetOccurredAt().AsTime()).To(Equal(eventOccurredAt))
		})

		It("should carry a reason's gpu fault over as data and never read one from the text", func() {
			occurredAt := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)
			fault := &core.GpuFault{Kind: core.GpuFault_KIND_XID, Code: 79, Node: "ip-10-0-0-1"}
			faultMessage := "[gpu-health] [critical] Xid 79 (GPU has fallen off the bus) on GPU 0. xid=79 severity=critical"

			phaseInfo := pluginsCore.PhaseInfoRunning(pluginsCore.DefaultPhaseVersion, &pluginsCore.TaskInfo{
				OccurredAt: &occurredAt,
				AdditionalReasons: []pluginsCore.ReasonInfo{
					{Reason: faultMessage, OccurredAt: &occurredAt, GpuFault: fault},
					// The plugin did not trust this one, so the message alone must not
					// turn into a fault.
					{Reason: faultMessage, OccurredAt: &occurredAt},
				},
			})

			events := toClusterEvents(phaseInfo, timestamppb.New(occurredAt))
			Expect(events).To(HaveLen(2))
			Expect(proto.Equal(events[0].GetGpuFault(), fault)).To(BeTrue())
			Expect(events[1].GetGpuFault()).To(BeNil())
		})
	})
})
