package secret

import (
	"context"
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
		return EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, nil, copyTestKey)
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

				err := EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, nil, tt.dataKeys...)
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

func copyTestOwner(name string) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{APIVersion: "flyte.org/v1", Kind: "TaskAction", Name: name, UID: types.UID(name + "-uid"),
		Controller: &controller, BlockOwnerDeletion: &controller}
}

func plainOwner(owner metav1.OwnerReference) metav1.OwnerReference {
	owner.Controller, owner.BlockOwnerDeletion = nil, nil
	return owner
}

func TestEnsureSecretCopyOwners(t *testing.T) {
	ctx := context.Background()
	source := newCopyTestSecret(copyTestSource.Namespace, "v", nil)
	copyLabels := secretCopyLabels(copyTestSource)
	a, b := copyTestOwner("a"), copyTestOwner("b")

	tests := []struct {
		name                     string
		existingBindingActions   []metav1.OwnerReference
		newBindingActions        [][]metav1.OwnerReference
		endingActionDuringUpdate *metav1.OwnerReference
		wantOwners               []metav1.OwnerReference
	}{
		{
			name:              "records the owners as plain owners, once",
			newBindingActions: [][]metav1.OwnerReference{{a}, {a, b}, {b}},
			wantOwners:        []metav1.OwnerReference{plainOwner(a), plainOwner(b)},
		},
		{
			name:                   "adds a new action to a copy in use",
			existingBindingActions: []metav1.OwnerReference{plainOwner(a)},
			newBindingActions:      [][]metav1.OwnerReference{{b}},
			wantOwners:             []metav1.OwnerReference{plainOwner(a), plainOwner(b)},
		},
		{
			name:                     "recreates a copy released while a new action is added",
			existingBindingActions:   []metav1.OwnerReference{plainOwner(a)},
			newBindingActions:        [][]metav1.OwnerReference{{b}},
			endingActionDuringUpdate: &a,
			wantOwners:               []metav1.OwnerReference{plainOwner(b)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{source.DeepCopy()}
			if tt.existingBindingActions != nil {
				existing := newCopyTestSecret(copyTestPodNS, "v", copyLabels)
				existing.OwnerReferences = tt.existingBindingActions
				objs = append(objs, existing)
			}
			var funcs interceptor.Funcs
			if tt.endingActionDuringUpdate != nil {
				ending := tt.endingActionDuringUpdate.UID
				funcs.Update = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := ReleaseSecretCopies(ctx, c, c, copyTestPodNS, ending); err != nil {
						return err
					}
					return c.Update(ctx, obj, opts...)
				}
			}
			c := newCopyTestClient(t, funcs, objs...)

			for _, owners := range tt.newBindingActions {
				require.NoError(t, EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS, owners, copyTestKey))
			}
			assert.Equal(t, tt.wantOwners, getCopyTestSecret(t, c, copyTestPodNS).OwnerReferences)
		})
	}
}

func TestReleaseSecretCopies(t *testing.T) {
	ctx := context.Background()
	source := newCopyTestSecret(copyTestSource.Namespace, "v", nil)
	copyLabels := secretCopyLabels(copyTestSource)
	a, b := plainOwner(copyTestOwner("a")), plainOwner(copyTestOwner("b"))
	copyOwnedBy := func(namespace string, owners ...metav1.OwnerReference) *corev1.Secret {
		secretCopy := newCopyTestSecret(namespace, "v", copyLabels)
		secretCopy.OwnerReferences = owners
		return secretCopy
	}
	copyKey := types.NamespacedName{Name: copyTestSource.Name, Namespace: copyTestPodNS}
	notACopy := newCopyTestSecret(copyTestPodNS, "v", nil)
	notACopy.Name, notACopy.OwnerReferences = "plain", []metav1.OwnerReference{a}
	otherNamespace := copyOwnedBy("other-ns", a)

	tests := []struct {
		name                  string
		objs                  []client.Object
		newActionDuringDelete *metav1.OwnerReference
		kept                  map[types.NamespacedName][]metav1.OwnerReference
		deleted               []types.NamespacedName
	}{
		{
			name:    "deletes a copy it was the last owner of",
			objs:    []client.Object{copyOwnedBy(copyTestPodNS, a)},
			deleted: []types.NamespacedName{copyKey},
		},
		{
			name: "keeps a copy that other owners still use",
			objs: []client.Object{copyOwnedBy(copyTestPodNS, a, b)},
			kept: map[types.NamespacedName][]metav1.OwnerReference{copyKey: {b}},
		},
		{
			name: "leaves other copies and Secrets alone",
			objs: []client.Object{notACopy, otherNamespace, copyOwnedBy(copyTestPodNS, b)},
			kept: map[types.NamespacedName][]metav1.OwnerReference{
				client.ObjectKeyFromObject(notACopy):       {a},
				client.ObjectKeyFromObject(otherNamespace): {a},
				copyKey: {b},
			},
		},
		{
			name:                  "keeps a copy that a new action starts using while it is released",
			objs:                  []client.Object{copyOwnedBy(copyTestPodNS, a)},
			newActionDuringDelete: &b,
			kept:                  map[types.NamespacedName][]metav1.OwnerReference{copyKey: {b}},
		},
		{
			name: "succeeds when there is nothing to release",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var funcs interceptor.Funcs
			if tt.newActionDuringDelete != nil {
				newAction := *tt.newActionDuringDelete
				deletes := 0
				funcs.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					if deletes > 1 {
						return c.Delete(ctx, obj, opts...)
					}
					if err := EnsureSecretCopy(ctx, c, c, copyTestSource, copyTestPodNS,
						[]metav1.OwnerReference{newAction}, copyTestKey); err != nil {
						return err
					}
					return k8sError.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), nil)
				}
			}
			c := newCopyTestClient(t, funcs, append([]client.Object{source.DeepCopy()}, tt.objs...)...)

			require.NoError(t, ReleaseSecretCopies(ctx, c, c, copyTestPodNS, a.UID))
			for key, owners := range tt.kept {
				got := &corev1.Secret{}
				require.NoError(t, c.Get(ctx, key, got), key)
				assert.Equal(t, owners, got.OwnerReferences, key)
			}
			for _, key := range tt.deleted {
				assert.True(t, k8sError.IsNotFound(c.Get(ctx, key, &corev1.Secret{})), key)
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
