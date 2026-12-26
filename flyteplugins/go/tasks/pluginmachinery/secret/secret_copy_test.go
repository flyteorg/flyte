package secret

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sRuntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	copyTestKey   = "u__org__flyte__domain__d__project__p__key__token"
	copyTestPodNS = "pod-ns"
)

var copyTestSource = types.NamespacedName{Name: EncodeK8sSecretName(copyTestKey), Namespace: "flyte"}

func newCopyTestSecret(namespace, value string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: copyTestSource.Name, Namespace: namespace, Labels: labels},
		Data:       map[string][]byte{copyTestKey: []byte(value)},
	}
}

func newCopyTestClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := k8sRuntime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

func getCopyTestSecret(t *testing.T, c client.Client, namespace string) *corev1.Secret {
	t.Helper()
	got := &corev1.Secret{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: copyTestSource.Name, Namespace: namespace}, got))
	return got
}

func TestEnsureSecretCopy(t *testing.T) {
	ctx := context.Background()
	source := newCopyTestSecret(copyTestSource.Namespace, "new", map[string]string{"app.flyte.org/managed": "true"})
	copyLabels := secretCopyLabels(copyTestSource)
	ensure := func(ctx context.Context, c client.Client) error {
		return EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, copyTestKey)
	}

	t.Run("creates a missing copy", func(t *testing.T) {
		c := newCopyTestClient(t, interceptor.Funcs{}, source.DeepCopy())
		require.NoError(t, ensure(ctx, c))
		got := getCopyTestSecret(t, c, copyTestPodNS)
		assert.Equal(t, source.Data, got.Data)
		assert.Equal(t, copyLabels, got.Labels)
	})

	t.Run("updates an outdated copy", func(t *testing.T) {
		c := newCopyTestClient(t, interceptor.Funcs{}, source.DeepCopy(), newCopyTestSecret(copyTestPodNS, "old", copyLabels))
		require.NoError(t, ensure(ctx, c))
		assert.Equal(t, source.Data, getCopyTestSecret(t, c, copyTestPodNS).Data)
	})

	t.Run("does not write an up-to-date copy", func(t *testing.T) {
		c := newCopyTestClient(t, interceptor.Funcs{}, source.DeepCopy(), newCopyTestSecret(copyTestPodNS, "new", copyLabels))
		before := getCopyTestSecret(t, c, copyTestPodNS).ResourceVersion
		require.NoError(t, ensure(ctx, c))
		assert.Equal(t, before, getCopyTestSecret(t, c, copyTestPodNS).ResourceVersion)
	})

	t.Run("does not overwrite a secret that is not its copy", func(t *testing.T) {
		otherInstall := secretCopyLabels(types.NamespacedName{Name: copyTestSource.Name, Namespace: "other-flyte"})
		for _, labels := range []map[string]string{nil, otherInstall} {
			c := newCopyTestClient(t, interceptor.Funcs{}, source.DeepCopy(), newCopyTestSecret(copyTestPodNS, "theirs", labels))
			assert.ErrorContains(t, ensure(ctx, c), "is not a copy of it")
			assert.Equal(t, "theirs", string(getCopyTestSecret(t, c, copyTestPodNS).Data[copyTestKey]))
		}
	})

	t.Run("accepts a copy created by a concurrent admission", func(t *testing.T) {
		creates := 0
		c := newCopyTestClient(t, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				creates++
				// Someone else creates the copy between this admission's Get and Create.
				require.NoError(t, c.Create(ctx, newCopyTestSecret(copyTestPodNS, "new", copyLabels)))
				return c.Create(ctx, obj, opts...)
			},
		}, source.DeepCopy())
		require.NoError(t, ensure(ctx, c))
		assert.Equal(t, 1, creates)
	})

	t.Run("retries an update that conflicts", func(t *testing.T) {
		updates := 0
		c := newCopyTestClient(t, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updates++
				if updates == 1 {
					return k8sError.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), nil)
				}
				return c.Update(ctx, obj, opts...)
			},
		}, source.DeepCopy(), newCopyTestSecret(copyTestPodNS, "old", copyLabels))
		require.NoError(t, ensure(ctx, c))
		assert.Equal(t, 2, updates)
		assert.Equal(t, source.Data, getCopyTestSecret(t, c, copyTestPodNS).Data)
	})

	t.Run("copies only the given keys, or all of them", func(t *testing.T) {
		multi := source.DeepCopy()
		multi.Type = corev1.SecretTypeOpaque
		multi.Data["otherTestKey"] = []byte("anotherNewOne")
		oneKey := map[string][]byte{copyTestKey: []byte("new")}

		tests := []struct {
			name     string
			existing map[string][]byte
			dataKeys []string
			want     map[string][]byte
			wantErr  string
		}{
			{name: "one key", dataKeys: []string{copyTestKey}, want: oneKey},
			{name: "all keys", want: multi.Data},
			{name: "all keys update a copy of one key", existing: oneKey, want: multi.Data},
			{name: "one key updates a copy of all keys", existing: multi.Data, dataKeys: []string{copyTestKey}, want: oneKey},
			{name: "a missing key", dataKeys: []string{"missing"}, wantErr: "no key [missing]"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				objs := []client.Object{multi.DeepCopy()}
				if tt.existing != nil {
					existing := newCopyTestSecret(copyTestPodNS, "", copyLabels)
					existing.Data = tt.existing
					objs = append(objs, existing)
				}
				c := newCopyTestClient(t, interceptor.Funcs{}, objs...)

				err := EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, tt.dataKeys...)
				if tt.wantErr != "" {
					assert.ErrorContains(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, getCopyTestSecret(t, c, copyTestPodNS).Data)
			})
		}
	})

	t.Run("fails when the source is gone", func(t *testing.T) {
		assert.True(t, k8sError.IsNotFound(ensure(ctx, newCopyTestClient(t, interceptor.Funcs{}))))
	})

	t.Run("writes nothing on dry run", func(t *testing.T) {
		c := newCopyTestClient(t, interceptor.Funcs{}, source.DeepCopy())
		require.NoError(t, ensure(ContextWithDryRun(ctx), c))
		err := c.Get(ctx, types.NamespacedName{Name: copyTestSource.Name, Namespace: copyTestPodNS}, &corev1.Secret{})
		assert.True(t, k8sError.IsNotFound(err))
	})
}

func TestEnsureSecretCopyConcurrently(t *testing.T) {
	ctx := context.Background()
	var creates, updates atomic.Int32
	c := newCopyTestClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			err := c.Create(ctx, obj, opts...)
			if err == nil {
				creates.Add(1)
			}
			return err
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates.Add(1)
			return c.Update(ctx, obj, opts...)
		},
	}, newCopyTestSecret(copyTestSource.Namespace, "v", nil))

	var wg sync.WaitGroup
	errs := make([]error, 200)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, copyTestKey)
		}()
	}
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), creates.Load())
	assert.Equal(t, int32(0), updates.Load())
}

func TestCollectSecretCopies(t *testing.T) {
	ctx := context.Background()
	copyLabels := secretCopyLabels(copyTestSource)
	source := newCopyTestSecret(copyTestSource.Namespace, "v", nil)
	idleCopy := newCopyTestSecret("idle-ns", "v", copyLabels)
	busyCopy := newCopyTestSecret("busy-ns", "v", copyLabels)
	notACopy := newCopyTestSecret("idle-ns", "v", nil)
	notACopy.Name = "plain"
	inUseErr := errors.New("apiserver unavailable")

	tests := []struct {
		name    string
		objs    []client.Object
		inUse   func(calls int, namespace string) (bool, error)
		funcs   interceptor.Funcs
		wantErr error
		kept    []client.Object
		deleted []client.Object
	}{
		{
			name:    "deletes the copies in a namespace that no longer uses them",
			objs:    []client.Object{idleCopy, busyCopy, notACopy},
			inUse:   func(_ int, namespace string) (bool, error) { return namespace == "busy-ns", nil },
			kept:    []client.Object{busyCopy, notACopy, source},
			deleted: []client.Object{idleCopy},
		},
		{
			name:  "recreates the copies when the namespace is used again while they are deleted",
			objs:  []client.Object{idleCopy},
			inUse: func(calls int, _ string) (bool, error) { return calls > 1, nil },
			kept:  []client.Object{idleCopy},
		},
		{
			name:  "keeps a copy that changed since it was read",
			objs:  []client.Object{idleCopy},
			inUse: func(int, string) (bool, error) { return false, nil },
			funcs: interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
					return k8sError.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), nil)
				},
			},
			kept: []client.Object{idleCopy},
		},
		{
			name:    "keeps the copies when it cannot tell whether they are used",
			objs:    []client.Object{idleCopy},
			inUse:   func(int, string) (bool, error) { return false, inUseErr },
			wantErr: inUseErr,
			kept:    []client.Object{idleCopy},
		},
		{
			name:  "tolerates having no access to other namespaces",
			objs:  []client.Object{idleCopy},
			inUse: func(int, string) (bool, error) { return false, nil },
			funcs: interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return k8sError.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
				},
			},
			kept: []client.Object{idleCopy},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{source.DeepCopy()}
			for _, obj := range tt.objs {
				objs = append(objs, obj.DeepCopyObject().(client.Object))
			}
			c := newCopyTestClient(t, tt.funcs, objs...)
			calls := map[string]int{}
			inUse := func(_ context.Context, namespace string) (bool, error) {
				calls[namespace]++
				return tt.inUse(calls[namespace], namespace)
			}

			err := CollectSecretCopies(ctx, c, c, inUse)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			for _, obj := range tt.kept {
				got := &corev1.Secret{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
				assert.Equal(t, obj.(*corev1.Secret).Data, got.Data)
			}
			for _, obj := range tt.deleted {
				assert.True(t, k8sError.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.Secret{})))
			}
		})
	}
}

func TestDeleteSecretCopies(t *testing.T) {
	ctx := context.Background()
	copyLabels := secretCopyLabels(copyTestSource)

	t.Run("deletes only the copies of the secret", func(t *testing.T) {
		otherInstall := secretCopyLabels(types.NamespacedName{Name: copyTestSource.Name, Namespace: "other-flyte"})
		c := newCopyTestClient(t, interceptor.Funcs{},
			newCopyTestSecret("ns-1", "v", copyLabels), newCopyTestSecret("ns-2", "v", copyLabels),
			newCopyTestSecret("ns-3", "v", otherInstall), newCopyTestSecret("ns-4", "v", nil))
		require.NoError(t, DeleteSecretCopies(ctx, c, copyTestSource))

		left := &corev1.SecretList{}
		require.NoError(t, c.List(ctx, left))
		var namespaces []string
		for _, s := range left.Items {
			namespaces = append(namespaces, s.Namespace)
		}
		assert.ElementsMatch(t, []string{"ns-3", "ns-4"}, namespaces)
	})

	t.Run("tolerates having no access to other namespaces", func(t *testing.T) {
		c := newCopyTestClient(t, interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return k8sError.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
			},
		})
		assert.NoError(t, DeleteSecretCopies(ctx, c, copyTestSource))
	})
}
