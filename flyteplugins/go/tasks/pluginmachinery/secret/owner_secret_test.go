package secret

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	secretUtils "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils/secrets"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const (
	testOwnerNamespace = "system-production"
	testAPIKeyName     = "API_KEY"
	testOtherKeyName   = "OTHER_KEY"
	testCertFileName   = "CERT_FILE"
	testAppsV1         = "apps/v1"
)

func newTestFakeClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(funcs).
		WithObjects(objs...).
		Build()
}

func newOwnedTestPod(owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app-pod-1",
			Namespace: testOwnerNamespace,
			Labels: map[string]string{
				OrganizationLabel: "org",
				DomainLabel:       "production",
				ProjectLabel:      "system",
			},
			OwnerReferences: owners,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
}

func findEnvVar(envs []corev1.EnvVar, name string) *corev1.EnvVar {
	for idx := range envs {
		if envs[idx].Name == name {
			return &envs[idx]
		}
	}
	return nil
}

func TestEmbeddedSecretManagerInjector_OwnerScopedSecret(t *testing.T) {
	isController := true
	rsUID := types.UID("B8280A37-095A-4FA7-997B-75FE179E2DBC")
	rsOwner := metav1.OwnerReference{
		APIVersion: testAppsV1,
		Kind:       "ReplicaSet",
		Name:       "gateway-rs-1",
		UID:        rsUID,
		Controller: &isController,
	}
	nonControllerOwner := metav1.OwnerReference{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "other",
		UID:        "11111111-1111-1111-1111-111111111111",
	}
	expectedSecretName := "flyte-secrets-b8280a37-095a-4fa7-997b-75fe179e2dbc"
	secretKey := types.NamespacedName{Name: expectedSecretName, Namespace: testOwnerNamespace}
	apiEnvSecret := &core.Secret{Key: testAPIKeyName, MountRequirement: core.Secret_ENV_VAR}

	fetcher := secretFetcherMock{
		Secrets: map[string]SecretValue{
			EncodeSecretName("org", "production", "system", testAPIKeyName):   {StringValue: "super-secret-api-key"},
			EncodeSecretName("org", "production", "system", testOtherKeyName): {StringValue: "second-secret-value"},
			EncodeSecretName("org", "production", "system", testCertFileName): {BinaryValue: []byte("pem-bytes")},
		},
	}
	parentCfg := &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix}

	t.Run("env var uses secretKeyRef with controller owner and omits plaintext from pod spec", func(t *testing.T) {
		ctx := t.Context()
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{
				Type:              config.EmbeddedSecretManagerTypeAWS,
				EnvVarsFromValues: true,
			},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(nonControllerOwner, rsOwner)
		apiSecret := &core.Secret{Key: testAPIKeyName, EnvVar: "ANTHROPIC_API_KEY", MountRequirement: core.Secret_ENV_VAR}
		pod, injected, err := injector.Inject(ctx, apiSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		otherSecret := &core.Secret{Key: testOtherKeyName, MountRequirement: core.Secret_ANY}
		pod, injected, err = injector.Inject(ctx, otherSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		rawPod, err := json.Marshal(pod)
		require.NoError(t, err)
		assert.NotContains(t, string(rawPod), "super-secret-api-key")
		assert.NotContains(t, string(rawPod), "second-secret-value")

		apiEnv := findEnvVar(pod.Spec.Containers[0].Env, "ANTHROPIC_API_KEY")
		require.NotNil(t, apiEnv)
		require.Empty(t, apiEnv.Value)
		require.NotNil(t, apiEnv.ValueFrom)
		require.NotNil(t, apiEnv.ValueFrom.SecretKeyRef)
		assert.Equal(t, expectedSecretName, apiEnv.ValueFrom.SecretKeyRef.Name)

		otherEnv := findEnvVar(pod.Spec.Containers[0].Env, "_UNION_OTHER_KEY")
		require.NotNil(t, otherEnv)
		require.NotNil(t, otherEnv.ValueFrom)
		require.NotNil(t, otherEnv.ValueFrom.SecretKeyRef)
		assert.Equal(t, expectedSecretName, otherEnv.ValueFrom.SecretKeyRef.Name)

		stored := &corev1.Secret{}
		require.NoError(t, fakeClient.Get(ctx, secretKey, stored))
		assert.Equal(t, corev1.SecretTypeOpaque, stored.Type)
		assert.Equal(t, ownerSecretManagedByValue, stored.Labels[ownerSecretManagedByLabel])
		assert.Equal(t, []byte("super-secret-api-key"), stored.Data[apiEnv.ValueFrom.SecretKeyRef.Key])
		assert.Equal(t, []byte("second-secret-value"), stored.Data[otherEnv.ValueFrom.SecretKeyRef.Key])
		require.Len(t, stored.OwnerReferences, 1)
		assert.Equal(t, rsUID, stored.OwnerReferences[0].UID)
		assert.False(t, *stored.OwnerReferences[0].Controller)
		assert.False(t, *stored.OwnerReferences[0].BlockOwnerDeletion)
	})

	t.Run("env var works when EnvVarsFromValues is false and pod has owner", func(t *testing.T) {
		ctx := t.Context()
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{
				Type:              config.EmbeddedSecretManagerTypeAWS,
				EnvVarsFromValues: false,
			},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(rsOwner)
		pod, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		env := findEnvVar(pod.Spec.Containers[0].Env, "_UNION_API_KEY")
		require.NotNil(t, env)
		require.NotNil(t, env.ValueFrom)
		require.NotNil(t, env.ValueFrom.SecretKeyRef)
		assert.Equal(t, expectedSecretName, env.ValueFrom.SecretKeyRef.Name)
	})

	t.Run("merges into existing secret and retries on AlreadyExists and Conflict", func(t *testing.T) {
		ctx := t.Context()
		var createCalls, updateCalls atomic.Int32
		fakeClient := newTestFakeClient(t, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if createCalls.Add(1) == 1 {
					// Simulate another replica winning the Create with a different key.
					controller := false
					require.NoError(t, c.Create(ctx, &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      expectedSecretName,
							Namespace: testOwnerNamespace,
							OwnerReferences: []metav1.OwnerReference{{
								APIVersion: testAppsV1,
								Kind:       "ReplicaSet",
								Name:       "gateway-rs-1",
								UID:        rsUID,
								Controller: &controller,
							}},
						},
						Data: map[string][]byte{"preexisting": []byte("keep-me")},
					}))
					return k8sError.NewAlreadyExists(schema.GroupResource{Resource: SecretsID}, expectedSecretName)
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if updateCalls.Add(1) == 1 {
					return k8sError.NewConflict(schema.GroupResource{Resource: SecretsID}, expectedSecretName, assert.AnError)
				}
				return c.Update(ctx, obj, opts...)
			},
		})

		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(rsOwner)
		_, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)
		assert.Equal(t, int32(1), createCalls.Load())
		assert.Equal(t, int32(2), updateCalls.Load())

		stored := &corev1.Secret{}
		require.NoError(t, fakeClient.Get(ctx, secretKey, stored))
		assert.Equal(t, []byte("keep-me"), stored.Data["preexisting"])
		dataKey := EncodeK8sSecretName(EncodeSecretName("org", "production", "system", testAPIKeyName))
		assert.Equal(t, []byte("super-secret-api-key"), stored.Data[dataKey])
	})

	t.Run("refuses to overwrite secret owned by another UID", func(t *testing.T) {
		ctx := t.Context()
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      expectedSecretName,
				Namespace: testOwnerNamespace,
			},
			Data: map[string][]byte{"unrelated": []byte("do-not-touch")},
		}
		fakeClient := newTestFakeClient(t, interceptor.Funcs{}, foreign)
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(rsOwner)
		_, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.Error(t, err)
		assert.False(t, injected)
		assert.ErrorContains(t, err, "without expected owner UID")
	})

	t.Run("file mount uses Secret volume without init container and sets multiple env vars", func(t *testing.T) {
		ctx := t.Context()
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(rsOwner)
		// Also inject an env-var secret to ensure it is NOT listed in the file volume Items.
		pod, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		certSecret := &core.Secret{Key: testCertFileName, EnvVar: "CERT_PATH", MountRequirement: core.Secret_FILE}
		pod, injected, err = injector.Inject(ctx, certSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		otherSecret := &core.Secret{Key: testOtherKeyName, EnvVar: "OTHER_PATH", MountRequirement: core.Secret_FILE}
		pod, injected, err = injector.Inject(ctx, otherSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		assert.Empty(t, pod.Spec.InitContainers)
		require.Len(t, pod.Spec.Volumes, 1)
		vol := pod.Spec.Volumes[0]
		assert.Equal(t, EmbeddedSecretsFileMountVolumeName, vol.Name)
		require.NotNil(t, vol.Secret)
		assert.Equal(t, expectedSecretName, vol.Secret.SecretName)
		assert.Len(t, vol.Secret.Items, 2)
		assert.Equal(t, "cert_file", vol.Secret.Items[0].Path)
		assert.Equal(t, "other_key", vol.Secret.Items[1].Path)

		require.Len(t, pod.Spec.Containers[0].VolumeMounts, 1)
		assert.True(t, pod.Spec.Containers[0].VolumeMounts[0].ReadOnly)
		assert.Equal(t, EmbeddedSecretsFileMountPath, pod.Spec.Containers[0].VolumeMounts[0].MountPath)

		certEnv := findEnvVar(pod.Spec.Containers[0].Env, "CERT_PATH")
		require.NotNil(t, certEnv)
		assert.Equal(t, "/etc/flyte/secrets/cert_file", certEnv.Value)

		otherEnv := findEnvVar(pod.Spec.Containers[0].Env, "OTHER_PATH")
		require.NotNil(t, otherEnv)
		assert.Equal(t, "/etc/flyte/secrets/other_key", otherEnv.Value)
	})

	t.Run("dry run mutates pod without creating Secret", func(t *testing.T) {
		ctx := WithDryRun(t.Context())
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod(rsOwner)
		pod, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)

		env := findEnvVar(pod.Spec.Containers[0].Env, "_UNION_API_KEY")
		require.NotNil(t, env)
		require.NotNil(t, env.ValueFrom)
		assert.Equal(t, expectedSecretName, env.ValueFrom.SecretKeyRef.Name)

		secretList := &corev1.SecretList{}
		require.NoError(t, fakeClient.List(ctx, secretList, client.InNamespace(testOwnerNamespace)))
		assert.Empty(t, secretList.Items)
	})

	t.Run("unowned pod keeps fallback behavior without creating Secret", func(t *testing.T) {
		ctx := t.Context()
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{
				Type:              config.EmbeddedSecretManagerTypeAWS,
				EnvVarsFromValues: true,
			},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)

		pod := newOwnedTestPod()
		pod, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)
		env := findEnvVar(pod.Spec.Containers[0].Env, "_UNION_API_KEY")
		require.NotNil(t, env)
		assert.Equal(t, "super-secret-api-key", env.Value)

		// Multiple file secrets without owner must both get their EnvVar populated.
		certSecret := &core.Secret{Key: testCertFileName, EnvVar: "CERT_PATH", MountRequirement: core.Secret_FILE}
		pod, injected, err = injector.Inject(ctx, certSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)
		otherSecret := &core.Secret{Key: testOtherKeyName, EnvVar: "OTHER_PATH", MountRequirement: core.Secret_FILE}
		pod, injected, err = injector.Inject(ctx, otherSecret, pod)
		require.NoError(t, err)
		require.True(t, injected)
		assert.Len(t, pod.Spec.InitContainers, 1)
		assert.Equal(t, "/etc/flyte/secrets/cert_file", findEnvVar(pod.Spec.Containers[0].Env, "CERT_PATH").Value)
		assert.Equal(t, "/etc/flyte/secrets/other_key", findEnvVar(pod.Spec.Containers[0].Env, "OTHER_PATH").Value)

		secretList := &corev1.SecretList{}
		require.NoError(t, fakeClient.List(ctx, secretList, client.InNamespace(testOwnerNamespace)))
		assert.Empty(t, secretList.Items)
	})

	t.Run("Mutate batches all secrets into a single Create and coalesces concurrent replicas", func(t *testing.T) {
		ctx := t.Context()
		var getCalls, createCalls, updateCalls atomic.Int32
		started := make(chan struct{})
		gate := make(chan struct{})
		var closeOnce sync.Once
		fakeClient := newTestFakeClient(t, interceptor.Funcs{
			Get: func(
				ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				getCalls.Add(1)
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if createCalls.Add(1) == 1 {
					close(started)
					<-gate
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls.Add(1)
				return c.Update(ctx, obj, opts...)
			},
		})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)
		mutator := NewSecretsMutatorFromInjectors(
			[]config.SecretManagerType{config.SecretManagerTypeEmbedded},
			map[config.SecretManagerType]SecretsInjector{config.SecretManagerTypeEmbedded: injector},
		)

		annotations, err := secretUtils.MarshalSecretsToMapStrings([]*core.Secret{
			apiEnvSecret,
			{Key: testOtherKeyName, MountRequirement: core.Secret_ENV_VAR},
			{Key: testCertFileName, MountRequirement: core.Secret_FILE},
		})
		require.NoError(t, err)

		const replicas = 20
		var wg sync.WaitGroup
		wg.Add(replicas)
		for range replicas {
			go func() {
				defer wg.Done()
				pod := newOwnedTestPod(rsOwner)
				pod.Annotations = annotations
				mutated, changed, resp := mutator.Mutate(ctx, pod)
				assert.Nil(t, resp)
				assert.True(t, changed)
				assert.Empty(t, mutated.Spec.InitContainers)
			}()
		}
		<-started
		closeOnce.Do(func() { close(gate) })
		wg.Wait()

		assert.Equal(t, int32(1), createCalls.Load())
		assert.Equal(t, int32(0), getCalls.Load())
		assert.Equal(t, int32(0), updateCalls.Load())

		stored := &corev1.Secret{}
		require.NoError(t, fakeClient.Get(ctx, secretKey, stored))
		assert.Len(t, stored.Data, 3)
	})

	t.Run("Mutate writes no Secret when a later secret fails to resolve", func(t *testing.T) {
		ctx := t.Context()
		fakeClient := newTestFakeClient(t, interceptor.Funcs{})
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			[]SecretFetcher{fetcher},
			fakeClient,
			testReferenceNamespace,
			newAlwaysMissCache(t),
			parentCfg,
		)
		mutator := NewSecretsMutatorFromInjectors(
			[]config.SecretManagerType{config.SecretManagerTypeEmbedded},
			map[config.SecretManagerType]SecretsInjector{config.SecretManagerTypeEmbedded: injector},
		)
		annotations, err := secretUtils.MarshalSecretsToMapStrings([]*core.Secret{
			apiEnvSecret,
			{Key: "DOES_NOT_EXIST", MountRequirement: core.Secret_ENV_VAR},
		})
		require.NoError(t, err)

		pod := newOwnedTestPod(rsOwner)
		pod.Annotations = annotations
		_, changed, resp := mutator.Mutate(ctx, pod)
		assert.NotNil(t, resp)
		assert.False(t, changed)

		secretList := &corev1.SecretList{}
		require.NoError(t, fakeClient.List(ctx, secretList, client.InNamespace(testOwnerNamespace)))
		assert.Empty(t, secretList.Items)
	})

	t.Run("scopes strictly to long-lived apps/v1 owners and skips ephemeral workloads", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			owner       metav1.OwnerReference
			wantCreated bool
		}{
			{"StatefulSet", metav1.OwnerReference{APIVersion: testAppsV1, Kind: "StatefulSet", Name: "s", UID: "u-sts"}, true},
			{"DaemonSet", metav1.OwnerReference{APIVersion: testAppsV1, Kind: "DaemonSet", Name: "d", UID: "u-ds"}, true},
			{"Spark executor Pod", metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: "driver", UID: "u-pod"}, false},
			{
				"SparkApplication",
				metav1.OwnerReference{
					APIVersion: "sparkoperator.k8s.io/v1beta2", Kind: "SparkApplication", Name: "sp", UID: "u-sp",
				},
				false,
			},
			{"RayCluster", metav1.OwnerReference{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "rc", UID: "u-rc"}, false},
			{"Job", metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: "j", UID: "u-job"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				fakeClient := newTestFakeClient(t, interceptor.Funcs{})
				injector := NewEmbeddedSecretManagerInjector(
					config.EmbeddedSecretManagerConfig{
						Type:              config.EmbeddedSecretManagerTypeAWS,
						EnvVarsFromValues: true,
					},
					[]SecretFetcher{fetcher},
					fakeClient,
					testReferenceNamespace,
					newAlwaysMissCache(t),
					parentCfg,
				)
				owner := tc.owner
				owner.Controller = &isController
				pod := newOwnedTestPod(owner)
				_, injected, err := injector.Inject(ctx, apiEnvSecret, pod)
				require.NoError(t, err)
				require.True(t, injected)

				secretList := &corev1.SecretList{}
				require.NoError(t, fakeClient.List(ctx, secretList, client.InNamespace(testOwnerNamespace)))
				if tc.wantCreated {
					assert.Len(t, secretList.Items, 1)
				} else {
					assert.Empty(t, secretList.Items)
				}
			})
		}
	})
}
