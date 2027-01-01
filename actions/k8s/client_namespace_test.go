package k8s

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	executorv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
)

const projectDomainTemplate = "{{ project }}-{{ domain }}"

// newMappedClient returns an ActionsClient that maps runs to "<project>-<domain>",
// backed by a fake k8s client holding objs.
func newMappedClient(t *testing.T, createNamespaces bool, objs ...client.Object) *ActionsClient {
	return newMappedClientWithFuncs(t, createNamespaces, interceptor.Funcs{}, objs...)
}

// newMappedClientWithFuncs is newMappedClient with k8s calls intercepted by funcs.
func newMappedClientWithFuncs(t *testing.T, createNamespaces bool, funcs interceptor.Funcs, objs ...client.Object) *ActionsClient {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, executorv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&executorv1.TaskAction{}).
		WithIndex(&executorv1.TaskAction{}, parentActionIndex, indexTaskActionParent).
		WithInterceptorFuncs(funcs).
		Build()
	return &ActionsClient{
		recordedFilter:            testFilter(),
		namespace:                 "flyte",
		namespaceTemplate:         projectDomainTemplate,
		requireExistingNamespaces: !createNamespaces,
		k8sClient:                 k8sClient,
		sharedCache:               &indexedTestCache{reader: k8sClient},
	}
}

func mappedRunID(project string) *common.RunIdentifier {
	return &common.RunIdentifier{Project: project, Domain: "development", Name: "run1"}
}

func newTask(runID *common.RunIdentifier, name string, parent *string) *actions.Action {
	return &actions.Action{
		ActionId:         &common.ActionIdentifier{Run: runID, Name: name},
		ParentActionName: parent,
		Spec: &actions.Action_Task{
			Task: &workflow.TaskAction{
				Spec: &task.TaskSpec{TaskTemplate: &core.TaskTemplate{Type: "python"}},
			},
		},
	}
}

func namespaceObj(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

// legacyRoot is the root TaskAction of a run started before the namespace
// template was set, so it is in the default namespace.
func legacyRoot(runID *common.RunIdentifier) *executorv1.TaskAction {
	return &executorv1.TaskAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runID.Name + "-a0",
			Namespace: "flyte",
			Labels: map[string]string{
				"flyte.org/project": runID.Project,
				"flyte.org/domain":  runID.Domain,
				"flyte.org/run":     runID.Name,
			},
		},
		Spec: executorv1.TaskActionSpec{ActionName: runID.Name},
	}
}

func TestEnqueue_RootGoesToMappedNamespace(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	root, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name})
	require.NoError(t, err)
	assert.Equal(t, "flytesnacks-development", root.Namespace)

	// The mapped namespace was created for the run.
	require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKey{Name: "flytesnacks-development"}, &corev1.Namespace{}))
}

func TestEnqueue_ChildGoesToParentNamespace(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	runID := mappedRunID("flytesnacks")
	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	parent := runID.Name
	require.NoError(t, c.Enqueue(ctx, newTask(runID, "a1", &parent), nil))

	child, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runID, Name: "a1"})
	require.NoError(t, err)
	assert.Equal(t, "flytesnacks-development", child.Namespace)
	require.Len(t, child.OwnerReferences, 1)
	assert.Equal(t, "run1-a0", child.OwnerReferences[0].Name)

	children, err := c.ListChildActions(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name})
	require.NoError(t, err)
	assert.Len(t, children, 2) // the parent and its child
}

// A run started before the namespace template was set keeps its TaskActions in
// the default namespace: children follow the parent there, and lookups find them.
func TestEnqueue_RunStartedBeforeMappingStaysInDefaultNamespace(t *testing.T) {
	ctx := context.Background()
	runID := mappedRunID("flytesnacks")
	c := newMappedClient(t, true, legacyRoot(runID))

	parent := runID.Name
	require.NoError(t, c.Enqueue(ctx, newTask(runID, "a1", &parent), nil))

	child, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runID, Name: "a1"})
	require.NoError(t, err)
	assert.Equal(t, "flyte", child.Namespace)

	children, err := c.ListChildActions(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name})
	require.NoError(t, err)
	assert.Len(t, children, 2)

	require.NoError(t, c.AbortAction(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name}, nil))
	err = c.k8sClient.Get(ctx, client.ObjectKey{Name: "run1-a0", Namespace: "flyte"}, &executorv1.TaskAction{})
	assert.True(t, apierrors.IsNotFound(err), "abort must delete the root in the default namespace")
}

// Resubmitting a run started before the namespace template was set, as the
// scheduler does when it fires a run again, must not start a second root.
func TestEnqueue_ResubmittedLegacyRootIsNotLaunchedAgain(t *testing.T) {
	ctx := context.Background()
	runID := mappedRunID("flytesnacks")
	c := newMappedClient(t, true, legacyRoot(runID))

	err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))

	all := &executorv1.TaskActionList{}
	require.NoError(t, c.k8sClient.List(ctx, all))
	require.Len(t, all.Items, 1)
	assert.Equal(t, "flyte", all.Items[0].Namespace)
}

// TaskAction names hold only the run name, so the default namespace can hold a
// same-named action of another project's run started before the mapping. It must
// not be read, aborted or mistaken for this run's root.
func TestLegacyActionOfAnotherProjectIsIgnored(t *testing.T) {
	ctx := context.Background()
	runA, runB := mappedRunID("proj-a"), mappedRunID("proj-b")
	c := newMappedClient(t, true, legacyRoot(runA))
	rootB := &common.ActionIdentifier{Run: runB, Name: runB.Name}

	_, err := c.GetTaskAction(ctx, rootB)
	assert.True(t, apierrors.IsNotFound(err), "got %v", err)
	assert.Error(t, c.AbortAction(ctx, rootB, nil))
	require.NoError(t, c.k8sClient.Get(ctx, client.ObjectKeyFromObject(legacyRoot(runA)), &executorv1.TaskAction{}),
		"project A's action must survive an abort of project B's run")

	require.NoError(t, c.Enqueue(ctx, newTask(runB, runB.Name, nil), nil))
	b, err := c.GetTaskAction(ctx, rootB)
	require.NoError(t, err)
	assert.Equal(t, "proj-b-development", b.Namespace)
}

func TestEnqueue_InvalidMappedNamespace(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	runID := mappedRunID("Flyte_Snacks")

	err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestEnqueue_RequireExistingNamespaces(t *testing.T) {
	ctx := context.Background()

	t.Run("missing namespace fails the run", func(t *testing.T) {
		c := newMappedClient(t, false)
		runID := mappedRunID("flytesnacks")

		err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
		require.Error(t, err)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.ErrorContains(t, err, `namespace "flytesnacks-development" does not exist`)

		// Nothing was created on the run's behalf.
		err = c.k8sClient.Get(ctx, client.ObjectKey{Name: "flytesnacks-development"}, &corev1.Namespace{})
		assert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("existing namespace is used", func(t *testing.T) {
		c := newMappedClient(t, false, namespaceObj("flytesnacks-development"))
		runID := mappedRunID("flytesnacks")

		require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))
		root, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name})
		require.NoError(t, err)
		assert.Equal(t, "flytesnacks-development", root.Namespace)
	})
}

// A namespace is checked once and then remembered, until creating a TaskAction in
// it reports that it no longer exists.
func TestEnqueue_RemembersExistingNamespaces(t *testing.T) {
	ctx := context.Background()
	namespaceGets := 0
	failNextCreate := false
	c := newMappedClientWithFuncs(t, false, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				namespaceGets++
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if failNextCreate {
				failNextCreate = false
				return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, obj.GetNamespace())
			}
			return cl.Create(ctx, obj, opts...)
		},
	}, namespaceObj("flytesnacks-development"))

	enqueueRoot := func(runName string) error {
		runID := &common.RunIdentifier{Project: "flytesnacks", Domain: "development", Name: runName}
		return c.Enqueue(ctx, newTask(runID, runName, nil), nil)
	}

	require.NoError(t, enqueueRoot("run1"))
	require.NoError(t, enqueueRoot("run2"))
	assert.Equal(t, 1, namespaceGets, "the namespace should be checked once and then remembered")

	// A namespace deleted after it was remembered fails the run, as Flyte must not create it.
	require.NoError(t, c.k8sClient.Delete(ctx, namespaceObj("flytesnacks-development")))
	failNextCreate = true
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(enqueueRoot("run3")))
	require.NoError(t, c.k8sClient.Create(ctx, namespaceObj("flytesnacks-development")))
	require.NoError(t, enqueueRoot("run4"))
	assert.Equal(t, 3, namespaceGets, "a namespace reported missing is confirmed gone, then checked again")
}

// Runs with the same name in two projects get their own TaskActions.
func TestEnqueue_SameRunNameInTwoProjects(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	runA, runB := mappedRunID("proj-a"), mappedRunID("proj-b")

	require.NoError(t, c.Enqueue(ctx, newTask(runA, runA.Name, nil), nil))
	require.NoError(t, c.Enqueue(ctx, newTask(runB, runB.Name, nil), nil))

	a, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runA, Name: runA.Name})
	require.NoError(t, err)
	b, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runB, Name: runB.Name})
	require.NoError(t, err)
	assert.Equal(t, "proj-a-development", a.Namespace)
	assert.Equal(t, "proj-b-development", b.Namespace)
}

func TestEnqueue_NoTemplateUsesDefaultNamespace(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	c.namespaceTemplate = ""
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))
	root, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: runID, Name: runID.Name})
	require.NoError(t, err)
	assert.Equal(t, "flyte", root.Namespace)
}

// A namespace Flyte manages that was deleted after it was remembered is created again
// for the next root action instead of failing its run.
func TestEnqueue_RecreatesDeletedNamespace(t *testing.T) {
	ctx := context.Background()
	namespaceCreates := 0
	failNextCreate := false
	c := newMappedClientWithFuncs(t, true, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				namespaceCreates++
			} else if failNextCreate {
				failNextCreate = false
				return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, obj.GetNamespace())
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	enqueueRoot := func(runName string) error {
		runID := &common.RunIdentifier{Project: "flytesnacks", Domain: "development", Name: runName}
		return c.Enqueue(ctx, newTask(runID, runName, nil), nil)
	}

	require.NoError(t, enqueueRoot("run1"))
	assert.Equal(t, 1, namespaceCreates)

	require.NoError(t, c.k8sClient.Delete(ctx, namespaceObj("flytesnacks-development")))
	failNextCreate = true
	require.NoError(t, enqueueRoot("run2"))
	assert.Equal(t, 2, namespaceCreates, "the namespace should be created again")
	run2 := &common.RunIdentifier{Project: "flytesnacks", Domain: "development", Name: "run2"}
	_, err := c.GetTaskAction(ctx, &common.ActionIdentifier{Run: run2, Name: "run2"})
	require.NoError(t, err)
}

// A namespace being deleted refuses new objects and may take minutes to go away, so the
// run fails instead of staying queued.
func TestEnqueue_TerminatingNamespace(t *testing.T) {
	ctx := context.Background()
	runID := mappedRunID("flytesnacks")

	t.Run("seen as terminating before the create", func(t *testing.T) {
		ns := namespaceObj("flytesnacks-development")
		ns.Status.Phase = corev1.NamespaceTerminating
		c := newMappedClient(t, true, ns)

		err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.ErrorContains(t, err, "is being deleted")
		_, known := c.knownNamespaces.Load("flytesnacks-development")
		assert.False(t, known)
	})

	t.Run("create refused because the namespace is terminating", func(t *testing.T) {
		c := newMappedClientWithFuncs(t, true, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*executorv1.TaskAction); ok {
					err := apierrors.NewForbidden(schema.GroupResource{Group: "flyte.org", Resource: "taskactions"}, obj.GetName(), errors.New("namespace is being terminated"))
					err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}
					return err
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		_, known := c.knownNamespaces.Load("flytesnacks-development")
		assert.False(t, known, "a namespace refusing objects must be checked again next time")
	})
}

// The informer is cluster-wide. TaskActions outside the namespaces this client places
// actions in belong to another install and must not be recorded or notified.
func TestDispatchEvent_IgnoresTaskActionsOfOtherInstalls(t *testing.T) {
	c := newMappedClient(t, true)
	c.numWorkers = 1
	c.workerChs = []chan watch.Event{make(chan watch.Event, 8)}
	c.dispatchedActions = map[string]struct{}{}
	dispatch := func(namespace, name string) {
		ta := runningTaskAction(name)
		ta.Namespace = namespace
		c.dispatchEvent(ta, watch.Modified)
	}

	dispatch("other-install", "c1")
	assert.Empty(t, c.workerChs[0])
	assert.Empty(t, c.dispatchedActions)

	dispatch("p-d", "c1")
	assert.Len(t, c.workerChs[0], 1, "the mapped namespace for project p, domain d is this install's")
	dispatch("flyte", "c2")
	assert.Len(t, c.workerChs[0], 2, "the default namespace is this install's")
}

// A NotFound from Create does not always mean the namespace is gone (the TaskAction
// resource may not be served yet), so it is confirmed before the run is failed.
func TestEnqueue_NotFoundWithExistingNamespaceIsNotFatal(t *testing.T) {
	ctx := context.Background()
	c := newMappedClientWithFuncs(t, true, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*executorv1.TaskAction); ok {
				return apierrors.NewNotFound(schema.GroupResource{Group: "flyte.org", Resource: "taskactions"}, obj.GetName())
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	runID := mappedRunID("flytesnacks")

	err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
	require.Error(t, err)
	assert.NotEqual(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, known := c.knownNamespaces.Load("flytesnacks-development")
	assert.True(t, known, "the namespace exists and stays remembered")
}

// Only the namespace being gone is a definite rejection; a transient failure of the
// retried create is returned as is so the run is not failed.
func TestEnqueue_RetryAfterRecreateKeepsTransientErrors(t *testing.T) {
	ctx := context.Background()
	taskActionCreates := 0
	c := newMappedClientWithFuncs(t, true, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*executorv1.TaskAction); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			taskActionCreates++
			if taskActionCreates == 1 {
				// The namespace is deleted between the check and the create.
				require.NoError(t, cl.Delete(ctx, namespaceObj(obj.GetNamespace())))
				return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, obj.GetNamespace())
			}
			return apierrors.NewServiceUnavailable("etcd leader changed")
		},
	})
	runID := mappedRunID("flytesnacks")

	err := c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil)
	require.Error(t, err)
	assert.Equal(t, 2, taskActionCreates)
	assert.NotEqual(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// With a template that leaves out the project, projects share a namespace and a
// TaskAction name holds only the run name. A same-named run of another project must
// not be read as this run's.
func TestSharedNamespace_SameRunNameInAnotherProjectIsNotFound(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	c.namespaceTemplate = "{{ domain }}"
	runA, runB := mappedRunID("proj-a"), mappedRunID("proj-b")
	require.NoError(t, c.Enqueue(ctx, newTask(runA, runA.Name, nil), nil))

	rootB := &common.ActionIdentifier{Run: runB, Name: runB.Name}
	_, err := c.GetTaskAction(ctx, rootB)
	assert.True(t, apierrors.IsNotFound(err), "got %v", err)
	children, err := c.ListChildActions(ctx, rootB)
	require.NoError(t, err)
	assert.Empty(t, children)

	rootA := &common.ActionIdentifier{Run: runA, Name: runA.Name}
	a, err := c.GetTaskAction(ctx, rootA)
	require.NoError(t, err)
	assert.Equal(t, "development", a.Namespace)
	children, err = c.ListChildActions(ctx, rootA)
	require.NoError(t, err)
	assert.Len(t, children, 1)
}

const copilotSecret = "flyte-binary-copilot-storage-config-secret"

func copilotSecretObj(namespace, data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: copilotSecret, Namespace: namespace},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"copilot-storage-config.yaml": []byte(data)},
	}
}

func getCopilotSecret(t *testing.T, c *ActionsClient, namespace string) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	require.NoError(t, c.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: copilotSecret}, s))
	return s
}

// Co-pilot mounts its storage Secret from the task pod's namespace, so a run mapped to
// another namespace gets a copy of it there.
func TestEnqueue_MirrorsSecretsIntoMappedNamespace(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true, copilotSecretObj("flyte", "v1"))
	c.MirrorSecrets(copilotSecret, "")
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	mirrored := getCopilotSecret(t, c, "flytesnacks-development")
	assert.Equal(t, []byte("v1"), mirrored.Data["copilot-storage-config.yaml"])
	assert.Equal(t, corev1.SecretTypeOpaque, mirrored.Type)
	assert.Equal(t, "flyte", mirrored.Annotations[mirroredSecretAnnotation])

	// A later process (both caches are empty again) refreshes a copy whose source changed.
	src := getCopilotSecret(t, c, "flyte")
	src.Data["copilot-storage-config.yaml"] = []byte("v2")
	require.NoError(t, c.k8sClient.Update(ctx, src))
	c.knownNamespaces.Clear()
	c.mirroredNamespaces.Clear()
	runID2 := &common.RunIdentifier{Project: "flytesnacks", Domain: "development", Name: "run2"}
	require.NoError(t, c.Enqueue(ctx, newTask(runID2, runID2.Name, nil), nil))
	assert.Equal(t, []byte("v2"), getCopilotSecret(t, c, "flytesnacks-development").Data["copilot-storage-config.yaml"])
}

// A Secret of the same name that Flyte did not copy is the operator's, and is kept.
func TestEnqueue_KeepsSecretFlyteDidNotMirror(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, false, namespaceObj("flytesnacks-development"),
		copilotSecretObj("flyte", "flyte"), copilotSecretObj("flytesnacks-development", "operator"))
	c.MirrorSecrets(copilotSecret)
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	kept := getCopilotSecret(t, c, "flytesnacks-development")
	assert.Equal(t, []byte("operator"), kept.Data["copilot-storage-config.yaml"])
	assert.NotContains(t, kept.Annotations, mirroredSecretAnnotation)
}

// Failing to copy a Secret does not fail the action, and the copy is retried for the
// next action placed in that namespace.
func TestEnqueue_MirrorFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	c.MirrorSecrets(copilotSecret)
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))
	err := c.k8sClient.Get(ctx, client.ObjectKey{Namespace: "flytesnacks-development", Name: copilotSecret}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "nothing to copy yet: %v", err)

	require.NoError(t, c.k8sClient.Create(ctx, copilotSecretObj("flyte", "v1")))
	runID2 := &common.RunIdentifier{Project: "flytesnacks", Domain: "development", Name: "run2"}
	require.NoError(t, c.Enqueue(ctx, newTask(runID2, runID2.Name, nil), nil))
	assert.Equal(t, []byte("v1"), getCopilotSecret(t, c, "flytesnacks-development").Data["copilot-storage-config.yaml"])
}

// Children run in their parent's namespace, so a child enqueued after the root's copy
// failed retries it, before a raw container child would mount the missing Secret.
func TestEnqueue_ChildRetriesFailedMirror(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true)
	c.MirrorSecrets(copilotSecret)
	runID := mappedRunID("flytesnacks")
	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	require.NoError(t, c.k8sClient.Create(ctx, copilotSecretObj("flyte", "v1")))
	parent := runID.Name
	require.NoError(t, c.Enqueue(ctx, newTask(runID, "a1", &parent), nil))
	assert.Equal(t, []byte("v1"), getCopilotSecret(t, c, "flytesnacks-development").Data["copilot-storage-config.yaml"])
}

// After a restart, a child of a run started before it refreshes a copy whose source changed.
func TestEnqueue_ChildRefreshesMirrorAfterRestart(t *testing.T) {
	ctx := context.Background()
	c := newMappedClient(t, true, copilotSecretObj("flyte", "v1"))
	c.MirrorSecrets(copilotSecret)
	runID := mappedRunID("flytesnacks")
	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))

	src := getCopilotSecret(t, c, "flyte")
	src.Data["copilot-storage-config.yaml"] = []byte("v2")
	require.NoError(t, c.k8sClient.Update(ctx, src))
	c.knownNamespaces.Clear()
	c.mirroredNamespaces.Clear()
	parent := runID.Name
	require.NoError(t, c.Enqueue(ctx, newTask(runID, "a1", &parent), nil))
	assert.Equal(t, []byte("v2"), getCopilotSecret(t, c, "flytesnacks-development").Data["copilot-storage-config.yaml"])
}

// Runs in the default namespace already have the Secret, so nothing is copied.
func TestEnqueue_DoesNotMirrorIntoDefaultNamespace(t *testing.T) {
	ctx := context.Background()
	creates := 0
	c := newMappedClientWithFuncs(t, true, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				creates++
			}
			return cl.Create(ctx, obj, opts...)
		},
	}, copilotSecretObj("flyte", "v1"))
	c.namespaceTemplate = ""
	c.MirrorSecrets(copilotSecret)
	runID := mappedRunID("flytesnacks")

	require.NoError(t, c.Enqueue(ctx, newTask(runID, runID.Name, nil), nil))
	assert.Zero(t, creates)
}
