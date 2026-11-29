package secret

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/go-test/deep"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8sError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/mocks"
	cacheMocks "github.com/flyteorg/flyte/v2/flytestdlib/cache/gocachemocks"
	stdlibErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const (
	testReferenceNamespace = "test-reference-namespace"
	testPodNamespace       = "test-pod-namespace"
)

func expectStoredSecret(
	mockClient *mocks.MockableControllerRuntimeClient,
	secretID string,
	namespace string,
) string {
	name := EncodeK8sSecretName(secretID)
	stored := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string][]byte{secretID: []byte("stored value")},
	}

	mockClient.
		On("Get", mock.Anything, types.NamespacedName{Name: name, Namespace: namespace}, &corev1.Secret{}).
		Run(func(args mock.Arguments) {
			*args.Get(2).(*corev1.Secret) = *stored
		}).
		Return(nil).Maybe()

	return name
}

func newAlwaysMissCache(t *testing.T) *cacheMocks.CacheInterface[SecretValue] {
	t.Helper()
	m := cacheMocks.NewCacheInterface[SecretValue](t)
	m.EXPECT().Get(mock.Anything, mock.Anything).Return(SecretValue{}, fmt.Errorf("cache miss")).Maybe()
	m.EXPECT().Set(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	m.EXPECT().Delete(mock.Anything, mock.Anything).Return(nil).Maybe()
	m.EXPECT().Invalidate(mock.Anything).Return(nil).Maybe()
	m.EXPECT().Clear(mock.Anything).Return(nil).Maybe()
	m.EXPECT().GetType().Return("mock").Maybe()
	return m
}

func TestEmbeddedSecretManagerInjector_Inject(t *testing.T) {
	ctx = context.Background()
	gcpClient = &mocks.GCPSecretManagerClient{}
	gcpProject = "project"
	secretIDKey := "secretID"
	secretValue := "secretValue"

	projectSecretID := fmt.Sprintf(secretsStorageFormat, OrganizationLabel, DomainLabel, ProjectLabel, secretIDKey)
	domainSecretID := fmt.Sprintf(secretsStorageFormat, OrganizationLabel, DomainLabel, EmptySecretScope, secretIDKey)
	orgSecretID := fmt.Sprintf(secretsStorageFormat, OrganizationLabel, EmptySecretScope, EmptySecretScope, secretIDKey)

	gcpClient.On("AccessSecretVersion", ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf(GCPSecretNameFormat, gcpProject, projectSecretID),
	}).Return(nil, stdlibErrors.Errorf(ErrCodeSecretNotFound, SecretNotFoundErrorFormat, projectSecretID))
	gcpClient.On("AccessSecretVersion", ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf(GCPSecretNameFormat, gcpProject, domainSecretID),
	}).Return(nil, stdlibErrors.Errorf(ErrCodeSecretNotFound, SecretNotFoundErrorFormat, projectSecretID))
	gcpClient.On("AccessSecretVersion", ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf(GCPSecretNameFormat, gcpProject, orgSecretID),
	}).Return(&secretmanagerpb.AccessSecretVersionResponse{
		Payload: &secretmanagerpb.SecretPayload{
			Data: []byte(secretValue),
		},
	}, nil)

	gcpSecretsFetcher := NewGCPSecretFetcher(config.GCPConfig{
		Project: gcpProject,
	}, gcpClient)

	inputSecret := &core.Secret{
		Key: secretIDKey,
	}
	type test struct {
		name                  string
		pod                   *corev1.Pod
		expectedPod           *corev1.Pod
		expectedK8sSecretName string
		expectedInjected      bool
		expectedError         error
	}

	tests := []test{
		{
			name: "empty organization",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedK8sSecretName: "",
			expectedInjected:      false,
			expectedError:         stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, OrganizationLabel),
		},
		{
			name: "empty project",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedK8sSecretName: "",
			expectedInjected:      false,
			expectedError:         stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, ProjectLabel),
		},
		{
			name: "empty domain",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
						ProjectLabel:      ProjectLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
						ProjectLabel:      ProjectLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedK8sSecretName: "",
			expectedInjected:      false,
			expectedError:         stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, DomainLabel),
		},
		{
			name: "all labels",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testPodNamespace,
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
						ProjectLabel:      ProjectLabel,
						DomainLabel:       DomainLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{},
					},
				},
			},
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testPodNamespace,
					Labels: map[string]string{
						OrganizationLabel: OrganizationLabel,
						ProjectLabel:      ProjectLabel,
						DomainLabel:       DomainLabel,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Env: []corev1.EnvVar{
								{
									Name: "_UNION_SECRETID",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{
												Name: EncodeK8sSecretName(orgSecretID),
											},
											Key: orgSecretID,
										},
									},
								},
								{
									Name:  SecretEnvVarPrefix,
									Value: config.DefaultSecretEnvVarPrefix,
								},
							},
						},
					},
					InitContainers: []corev1.Container{},
				},
			},
			expectedK8sSecretName: ToImagePullK8sName(SecretNameComponents{
				Org:     OrganizationLabel,
				Domain:  "",
				Project: "",
				Name:    secretIDKey,
			}),
			expectedInjected: true,
			expectedError:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := &mocks.MockableControllerRuntimeClient{}

			if tt.expectedInjected {
				mockClient.
					On("Get", ctx, types.NamespacedName{Name: tt.expectedK8sSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
					Return(k8sError.NewNotFound(corev1.Resource("secret"), tt.expectedK8sSecretName))
				expectStoredSecret(mockClient, orgSecretID, tt.pod.GetNamespace())
			}

			secretCache := newAlwaysMissCache(t)
			parentCfg := &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix}
			injector := NewEmbeddedSecretManagerInjector(config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}}, []SecretFetcher{gcpSecretsFetcher}, mockClient, testReferenceNamespace, secretCache, parentCfg)

			actualP, injected, err := injector.Inject(ctx, inputSecret, tt.pod)
			assert.Equal(t, tt.expectedInjected, injected)
			assert.Equal(t, tt.expectedError, err)
			if diff := deep.Equal(actualP, tt.expectedPod); diff != nil {
				logger.Info(ctx, actualP)
				assert.Fail(t, "actual != expected", "Diff: %v", diff)
			}
		})
	}
}

func TestEmbeddedSecretManagerInjector_InjectAsFile(t *testing.T) {
	ctx = context.Background()

	type test struct {
		name   string
		secret *core.Secret
	}
	tests := []test{
		{
			name: "Without envVar",
			secret: &core.Secret{
				Key:              "secret1",
				MountRequirement: core.Secret_FILE,
			},
		},
		{
			name: "With envVar",
			secret: &core.Secret{
				Key:              "secret1",
				MountRequirement: core.Secret_FILE,
				EnvVar:           "MY_ENV_VAR",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"organization": "organization",
						"project":      "project",
						"domain":       "domain",
					},
				},
			}

			mockClient := &mocks.MockableControllerRuntimeClient{}
			kubernetesSecretName := ToImagePullK8sName(SecretNameComponents{
				Org:     "organization",
				Domain:  "domain",
				Project: "project",
				Name:    "secret1",
			})
			mockClient.
				On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
				Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName))

			secretCache := newAlwaysMissCache(t)
			injector := NewEmbeddedSecretManagerInjector(
				config.EmbeddedSecretManagerConfig{},
				[]SecretFetcher{secretFetcherMock{
					Secrets: map[string]SecretValue{
						"u__org__organization__domain__domain__project__project__key__secret1": {
							BinaryValue: []byte("banana"),
						},
					},
				}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

			pod, injected, err := injector.Inject(ctx, tt.secret, pod)
			assert.NoError(t, err)
			assert.True(t, injected)
			assert.Len(t, pod.Spec.InitContainers, 1)

			env, found := lo.Find(
				pod.Spec.InitContainers[0].Env,
				func(env corev1.EnvVar) bool { return env.Name == "SECRETS" })
			assert.True(t, found)
			assert.Equal(t, "secret1=YmFuYW5h\n", env.Value)

			if tt.secret.GetEnvVar() != "" {
				env, found = lo.Find(
					pod.Spec.Containers[0].Env,
					func(env corev1.EnvVar) bool { return env.Name == tt.secret.GetEnvVar() })
				assert.True(t, found)
				assert.Equal(t, "/etc/flyte/secrets/secret1", env.Value)
			}
		})
	}
}

func TestEmbeddedSecretManagerInjector_InjectSecretScopedToOrganization(t *testing.T) {
	ctx = context.Background()

	type test struct {
		name   string
		secret *core.Secret
	}
	tests := []test{
		{
			name:   "Without envVar",
			secret: &core.Secret{Key: "secret1"},
		},
		{
			name:   "With envVar",
			secret: &core.Secret{Key: "secret1", EnvVar: "MY_VAR"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testPodNamespace,
					Labels: map[string]string{
						"organization": "o-apple",
						"domain":       "d-cherry",
						"project":      "p-banana",
					},
				},
			}

			orgSecretID := "u__org__o-apple__domain____project____key__secret1"
			mockClient := &mocks.MockableControllerRuntimeClient{}
			kubernetesSecretName := ToImagePullK8sName(SecretNameComponents{
				Org:     "o-apple",
				Domain:  "",
				Project: "",
				Name:    "secret1",
			})
			mockClient.
				On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
				Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName))
			expectStoredSecret(mockClient, orgSecretID, testPodNamespace)

			secretCache := newAlwaysMissCache(t)
			injector := NewEmbeddedSecretManagerInjector(
				config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
				[]SecretFetcher{secretFetcherMock{
					Secrets: map[string]SecretValue{
						orgSecretID: {
							StringValue: "fruits",
						},
					},
				}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

			pod, injected, err := injector.Inject(ctx, tt.secret, pod)
			assert.NoError(t, err)
			assert.True(t, injected)
			assert.True(t, podHasSecretInjected(pod, "secret1", orgSecretID, tt.secret.GetEnvVar()))
		})
	}
}

func TestEmbeddedSecretManagerInjector_InjectSecretScopedToDomain(t *testing.T) {
	ctx = context.Background()
	secret := &core.Secret{Key: "secret1"}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{},
			},
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testPodNamespace,
			Labels: map[string]string{
				"organization": "o-apple",
				"domain":       "d-cherry",
				"project":      "p-banana",
			},
		},
	}

	mockClient := &mocks.MockableControllerRuntimeClient{}
	kubernetesSecretName1 := ToImagePullK8sName(SecretNameComponents{
		Org:     "o-apple",
		Domain:  "",
		Project: "",
		Name:    "secret1",
	})
	kubernetesSecretName2 := ToImagePullK8sName(SecretNameComponents{
		Org:     "o-apple",
		Domain:  "d-cherry",
		Project: "",
		Name:    "secret1",
	})
	domainSecretID := "u__org__o-apple__domain__d-cherry__project____key__secret1"
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName1, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName1))
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName2, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName2))
	expectStoredSecret(mockClient, domainSecretID, testPodNamespace)

	secretCache := newAlwaysMissCache(t)
	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
		[]SecretFetcher{secretFetcherMock{
			Secrets: map[string]SecretValue{
				"u__org__o-apple__domain____project____key__secret1": {
					StringValue: "fruits @ org",
				},
				domainSecretID: {
					StringValue: "fruits @ domain",
				},
			},
		}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

	pod, injected, err := injector.Inject(ctx, secret, pod)
	assert.NoError(t, err)
	assert.True(t, injected)
	// The domain-scoped secret shadows the org-scoped one, so the env var points at its object.
	assert.True(t, podHasSecretInjected(pod, "secret1", domainSecretID, ""))
}

func TestEmbeddedSecretManagerInjector_InjectSecretScopedToProject(t *testing.T) {
	ctx = context.Background()
	secret := &core.Secret{Key: "secret1"}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{},
			},
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testPodNamespace,
			Labels: map[string]string{
				"organization": "o-apple",
				"domain":       "d-cherry",
				"project":      "p-banana",
			},
		},
	}

	mockClient := &mocks.MockableControllerRuntimeClient{}
	kubernetesSecretName1 := ToImagePullK8sName(SecretNameComponents{
		Org:     "o-apple",
		Domain:  "",
		Project: "",
		Name:    "secret1",
	})
	kubernetesSecretName2 := ToImagePullK8sName(SecretNameComponents{
		Org:     "o-apple",
		Domain:  "d-cherry",
		Project: "",
		Name:    "secret1",
	})
	kubernetesSecretName3 := ToImagePullK8sName(SecretNameComponents{
		Org:     "o-apple",
		Domain:  "d-cherry",
		Project: "p-banana",
		Name:    "secret1",
	})
	projectSecretID := "u__org__o-apple__domain__d-cherry__project__p-banana__key__secret1"
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName1, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName1))
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName2, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName2))
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName3, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName3))
	expectStoredSecret(mockClient, projectSecretID, testPodNamespace)

	secretCache := newAlwaysMissCache(t)
	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
		[]SecretFetcher{secretFetcherMock{
			Secrets: map[string]SecretValue{
				"u__org__o-apple__domain____project____key__secret1": {
					StringValue: "fruits @ org",
				},
				"u__org__o-apple__domain__d-cherry__project____key__secret1": {
					StringValue: "fruits @ domain",
				},
				projectSecretID: {
					StringValue: "fruits @ project",
				},
			},
		}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

	pod, injected, err := injector.Inject(ctx, secret, pod)
	assert.NoError(t, err)
	assert.True(t, injected)
	// The project-scoped secret wins over the broader scopes, so the env var points at its object.
	assert.True(t, podHasSecretInjected(pod, "secret1", projectSecretID, ""))
}

// TestEmbeddedSecretManagerInjector_LookUpSecret_StaleOrgCacheDoesNotMaskProjectScope
// locks in the cache-then-fetch-per-scope fix. Previously a cached org-scoped
// value would short-circuit the entire lookup when the project+domain cache
// missed, masking a newly created project+domain secret. The fix checks the
// cache and fetches per scope so lower (more specific) scopes win when they
// exist in the backend.
func TestEmbeddedSecretManagerInjector_LookUpSecret_StaleOrgCacheDoesNotMaskProjectScope(t *testing.T) {
	ctx := context.Background()
	secret := &core.Secret{Key: "secret1"}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{}}},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testPodNamespace,
			Labels: map[string]string{
				"organization": "o-apple",
				"domain":       "d-cherry",
				"project":      "p-banana",
			},
		},
	}

	projectDomainID := "u__org__o-apple__domain__d-cherry__project__p-banana__key__secret1"
	orgID := "u__org__o-apple__domain____project____key__secret1"

	// Cache mock: project+domain MISS, but a stale org-scoped entry exists.
	// The fix must *not* return the org entry when a project+domain fetch
	// would succeed.
	secretCache := cacheMocks.NewCacheInterface[SecretValue](t)
	secretCache.EXPECT().Get(mock.Anything, projectDomainID).Return(SecretValue{}, fmt.Errorf("cache miss")).Maybe()
	secretCache.EXPECT().Get(mock.Anything, orgID).Return(SecretValue{StringValue: "stale org value"}, nil).Maybe()
	secretCache.EXPECT().Set(mock.Anything, projectDomainID, mock.Anything).Return(nil).Maybe()

	// image pull mirroring path calls Get on the controller-runtime client for
	// the org-scoped image-pull Secret; return NotFound so the happy path runs.
	mockClient := &mocks.MockableControllerRuntimeClient{}
	orgImagePullName := ToImagePullK8sName(SecretNameComponents{Org: "o-apple", Name: "secret1"})
	mockClient.
		On("Get", ctx, types.NamespacedName{Name: orgImagePullName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
		Return(k8sError.NewNotFound(corev1.Resource("secret"), orgImagePullName)).Maybe()
	expectStoredSecret(mockClient, projectDomainID, testPodNamespace)

	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
		[]SecretFetcher{secretFetcherMock{
			Secrets: map[string]SecretValue{
				projectDomainID: {StringValue: "fresh project value"},
				orgID:           {StringValue: "stale org value"},
			},
		}},
		mockClient, testReferenceNamespace, secretCache,
		&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix},
	)

	pod, injected, err := injector.Inject(ctx, secret, pod)
	assert.NoError(t, err)
	assert.True(t, injected)
	// Must pick up the newly-created project+domain value, not the stale cached org value.
	assert.True(t, podHasSecretInjected(pod, "secret1", projectDomainID, ""))
}

// Verifies which Kubernetes Secret an env var mount is pointed at, and that a secret the pod
// cannot reference fails injection.
func TestEmbeddedSecretManagerInjector_InjectAsEnvVar_ReferencesStoredSecret(t *testing.T) {
	ctx := context.Background()
	secretID := "u__org__o-apple__domain__d-cherry__project__p-banana__key__secret1" //nolint:gosec
	storedSecretName := EncodeK8sSecretName(secretID)

	newPod := func() *corev1.Pod {
		return &corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{}}},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testPodNamespace,
				Labels: map[string]string{
					"organization": "o-apple",
					"domain":       "d-cherry",
					"project":      "p-banana",
				},
			},
		}
	}

	newInjector := func(t *testing.T, mockClient *mocks.MockableControllerRuntimeClient) SecretsInjector {
		return NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
			[]SecretFetcher{secretFetcherMock{
				Secrets: map[string]SecretValue{secretID: {StringValue: "fruits"}},
			}},
			mockClient, testReferenceNamespace, newAlwaysMissCache(t),
			&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix},
		)
	}

	t.Run("stored in the pod's namespace", func(t *testing.T) {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		expectStoredSecret(mockClient, secretID, testPodNamespace)

		pod, injected, err := newInjector(t, mockClient).Inject(ctx, &core.Secret{Key: "secret1"}, newPod())
		assert.NoError(t, err)
		assert.True(t, injected)

		env, found := lo.Find(pod.Spec.Containers[0].Env, func(env corev1.EnvVar) bool {
			return env.Name == config.DefaultSecretEnvVarPrefix+"SECRET1"
		})
		assert.True(t, found)
		assert.Empty(t, env.Value)
		assert.Equal(t, storedSecretName, env.ValueFrom.SecretKeyRef.Name)
		assert.Equal(t, secretID, env.ValueFrom.SecretKeyRef.Key)

		mockClient.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
		mockClient.AssertNotCalled(t, "Update", mock.Anything, mock.Anything)
	})

	t.Run("not stored in the pod's namespace", func(t *testing.T) {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: storedSecretName, Namespace: testPodNamespace}, &corev1.Secret{}).
			Return(k8sError.NewNotFound(corev1.Resource("secret"), storedSecretName))

		pod, injected, err := newInjector(t, mockClient).Inject(ctx, &core.Secret{Key: "secret1"}, newPod())
		assert.ErrorContains(t, err, "it is not stored in a Kubernetes secret")
		assert.False(t, injected)
		assert.Empty(t, pod.Spec.Containers[0].Env)

		mockClient.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
	})

	t.Run("stored under a different key", func(t *testing.T) {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: storedSecretName, Namespace: testPodNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				*args.Get(2).(*corev1.Secret) = corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: storedSecretName, Namespace: testPodNamespace},
					Data:       map[string][]byte{"some-other-key": []byte("fruits")},
				}
			}).
			Return(nil)

		pod, injected, err := newInjector(t, mockClient).Inject(ctx, &core.Secret{Key: "secret1"}, newPod())
		assert.ErrorContains(t, err, "it is not stored in a Kubernetes secret")
		assert.False(t, injected)
		assert.Empty(t, pod.Spec.Containers[0].Env)
	})
}

// A pod without a namespace has no Secret the env var could reference.
func TestEmbeddedSecretManagerInjector_InjectAsEnvVar_FailsWithoutNamespace(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{}}},
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				"organization": "o-apple",
				"domain":       "d-cherry",
				"project":      "p-banana",
			},
		},
	}

	mockClient := &mocks.MockableControllerRuntimeClient{}
	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
		[]SecretFetcher{secretFetcherMock{
			Secrets: map[string]SecretValue{
				"u__org__o-apple__domain__d-cherry__project__p-banana__key__secret1": {StringValue: "fruits"},
			},
		}},
		mockClient, testReferenceNamespace, newAlwaysMissCache(t),
		&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix},
	)

	pod, injected, err := injector.Inject(ctx, &core.Secret{Key: "secret1"}, pod)
	assert.ErrorContains(t, err, "pod has no namespace")
	assert.False(t, injected)
	assert.Empty(t, pod.Spec.Containers[0].Env)
}

func TestEmbeddedSecretManagerInjector_InjectImagePullSecret(t *testing.T) {
	ctx = context.Background()

	testOrganization := "test-organization"
	testDomain := "test-domain"
	testProject := "test-project"
	testSecretName := "test-secret"
	testNamespace := "test-pod-namespace"

	secretName := "u__org__test-organization__domain__test-domain__project__test-project__key__test-secret" //nolint:gosec
	secretNameComponents := SecretNameComponents{
		Org:     testOrganization,
		Domain:  testDomain,
		Project: testProject,
		Name:    testSecretName,
	}
	kubernetesSecretName := ToImagePullK8sName(secretNameComponents)

	referenceImagePullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kubernetesSecretName,
			Namespace: testReferenceNamespace,
		},
		Data: map[string][]byte{
			".dockerconfigjson": []byte("test-credentials"),
		},
	}

	existingMirrorImagePullSecret := referenceImagePullSecret.DeepCopy()
	existingMirrorImagePullSecret.SetNamespace(testNamespace)

	secret := &core.Secret{Key: testSecretName}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{},
			},
		},
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				"organization": testOrganization,
				"domain":       testDomain,
				"project":      testProject,
			},
			Namespace: testNamespace,
		},
	}

	enabledConfig := config.EmbeddedSecretManagerConfig{
		Type:      config.EmbeddedSecretManagerTypeK8s,
		K8sConfig: config.K8sConfig{Namespace: testNamespace},
		ImagePullSecrets: config.ImagePullSecretsConfig{
			Enabled: true,
		},
	}

	t.Run("existing image pull secret", func(t *testing.T) {
		testPod := pod.DeepCopy()

		mockClient := &mocks.MockableControllerRuntimeClient{}
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				secret := args.Get(2).(*corev1.Secret)
				*secret = *referenceImagePullSecret
			}).
			Return(nil)

		mockClient.
			On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				secret := args.Get(2).(*corev1.Secret)
				*secret = *existingMirrorImagePullSecret
			}).
			Return(nil)
		expectStoredSecret(mockClient, secretName, testNamespace)

		secretCache := newAlwaysMissCache(t)
		injector := NewEmbeddedSecretManagerInjector(
			enabledConfig,
			[]SecretFetcher{secretFetcherMock{
				Secrets: map[string]SecretValue{
					secretName: {
						BinaryValue: []byte("test-credentials"),
					},
				},
			}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

		resultPod, injected, err := injector.Inject(ctx, secret, testPod)
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.Equal(t, []corev1.LocalObjectReference{{Name: kubernetesSecretName}}, resultPod.Spec.ImagePullSecrets)
	})

	t.Run("missing image pull secret", func(t *testing.T) {
		testPod := pod.DeepCopy()

		mockClient := &mocks.MockableControllerRuntimeClient{}
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				secret := args.Get(2).(*corev1.Secret)
				*secret = *referenceImagePullSecret
			}).
			Return(nil)

		mockClient.
			On("Get", ctx, types.NamespacedName{Name: kubernetesSecretName, Namespace: testNamespace}, &corev1.Secret{}).
			Return(k8sError.NewNotFound(corev1.Resource("secret"), kubernetesSecretName))

		mockClient.
			On("Create", ctx, existingMirrorImagePullSecret).
			Return(nil)
		expectStoredSecret(mockClient, secretName, testNamespace)

		secretCache := newAlwaysMissCache(t)
		injector := NewEmbeddedSecretManagerInjector(
			enabledConfig,
			[]SecretFetcher{secretFetcherMock{
				Secrets: map[string]SecretValue{
					secretName: {
						BinaryValue: []byte("test-credentials"),
					},
				},
			}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

		resultPod, injected, err := injector.Inject(ctx, secret, testPod)
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.Equal(t, []corev1.LocalObjectReference{{Name: kubernetesSecretName}}, resultPod.Spec.ImagePullSecrets)
	})

	t.Run("image pull secrets disabled", func(t *testing.T) {
		testPod := pod.DeepCopy()

		mockClient := &mocks.MockableControllerRuntimeClient{}
		expectStoredSecret(mockClient, secretName, testNamespace)

		secretCache := newAlwaysMissCache(t)
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeK8s, K8sConfig: config.K8sConfig{Namespace: testPodNamespace}},
			[]SecretFetcher{secretFetcherMock{
				Secrets: map[string]SecretValue{
					secretName: {
						BinaryValue: []byte("test-credentials"),
					},
				},
			}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

		resultPod, injected, err := injector.Inject(ctx, secret, testPod)
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.Nil(t, resultPod.Spec.ImagePullSecrets)

		mockClient.AssertNotCalled(t, "Get", mock.Anything, types.NamespacedName{Name: kubernetesSecretName, Namespace: testReferenceNamespace}, mock.Anything)
		mockClient.AssertNotCalled(t, "Create", mock.Anything, existingMirrorImagePullSecret)
	})

	t.Run("image pull secret is not scoped to project or domain", func(t *testing.T) {
		testPod := pod.DeepCopy()
		orgBasedSecretName := "u__org__test-organization__domain____project____key__test-secret" //nolint:gosec
		orgBasedKubernetesSecretName := ToImagePullK8sName(SecretNameComponents{
			Org:     testOrganization,
			Domain:  "",
			Project: "",
			Name:    testSecretName,
		})

		orgBasedReferenceImagePullSecret := referenceImagePullSecret.DeepCopy()
		orgBasedReferenceImagePullSecret.SetName(orgBasedKubernetesSecretName)
		mockClient := &mocks.MockableControllerRuntimeClient{}
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: orgBasedKubernetesSecretName, Namespace: testReferenceNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				secret := args.Get(2).(*corev1.Secret)
				*secret = *orgBasedReferenceImagePullSecret
			}).
			Return(nil)

		orgBasedExistingMirrorSecret := existingMirrorImagePullSecret.DeepCopy()
		orgBasedExistingMirrorSecret.SetName(orgBasedKubernetesSecretName)
		mockClient.
			On("Get", ctx, types.NamespacedName{Name: orgBasedKubernetesSecretName, Namespace: testNamespace}, &corev1.Secret{}).
			Run(func(args mock.Arguments) {
				secret := args.Get(2).(*corev1.Secret)
				*secret = *orgBasedExistingMirrorSecret
			}).
			Return(nil)
		expectStoredSecret(mockClient, orgBasedSecretName, testNamespace)

		secretCache := newAlwaysMissCache(t)
		injector := NewEmbeddedSecretManagerInjector(
			enabledConfig,
			[]SecretFetcher{secretFetcherMock{
				Secrets: map[string]SecretValue{
					orgBasedSecretName: {
						BinaryValue: []byte("test-credentials"),
					},
				},
			}}, mockClient, testReferenceNamespace, secretCache, &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})

		resultPod, injected, err := injector.Inject(ctx, secret, testPod)
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.Equal(t, []corev1.LocalObjectReference{{Name: orgBasedKubernetesSecretName}}, resultPod.Spec.ImagePullSecrets)
	})
}

func podHasSecretInjected(pod *corev1.Pod, secretKey string, secretID string, envVar string) bool {
	// When Secret.EnvVar is set the injector emits a single value env var with
	// that name; otherwise it emits the auto-generated <prefix><KEY> name.
	expectedName := config.DefaultSecretEnvVarPrefix + strings.ToUpper(secretKey)
	if envVar != "" {
		expectedName = envVar
	}
	return lo.EveryBy(pod.Spec.Containers, func(container corev1.Container) bool {
		hasValueEnvVar := lo.ContainsBy(container.Env, func(env corev1.EnvVar) bool {
			return env.Name == expectedName &&
				env.Value == "" &&
				env.ValueFrom != nil &&
				env.ValueFrom.SecretKeyRef != nil &&
				env.ValueFrom.SecretKeyRef.Name == EncodeK8sSecretName(secretID) &&
				env.ValueFrom.SecretKeyRef.Key == secretID
		})
		hasPrefixEnvVar := lo.ContainsBy(container.Env, func(env corev1.EnvVar) bool {
			return env.Name == SecretEnvVarPrefix && env.Value == config.DefaultSecretEnvVarPrefix
		})
		return hasValueEnvVar && hasPrefixEnvVar
	})
}

type secretFetcherMock struct {
	Secrets map[string]SecretValue
}

func (f secretFetcherMock) GetSecretValue(ctx context.Context, secretID string) (*SecretValue, error) {
	v, ok := f.Secrets[secretID]
	if !ok {
		return nil, stdlibErrors.Errorf(ErrCodeSecretNotFound, "secret %q not found", secretID)
	}

	return &v, nil
}

// A secret cached at a broader scope than the one being invalidated must still be dropped:
// lookUpSecret caches under whichever scope the fetcher resolved at, so invalidating only the
// (org, domain, project) key would leave a shadowing org- or domain-scoped entry behind and the
// cascade would keep serving the stale value until TTL eviction.
func TestEmbeddedSecretManagerInjector_InvalidateCache_ClearsAllCascadeScopes(t *testing.T) {
	ctx := context.Background()

	org, domain, project, name := "o-apple", "d-cherry", "p-banana", "secret1"
	wantKeys := []string{
		EncodeSecretName(org, domain, project, name),
		EncodeSecretName(org, domain, EmptySecretScope, name),
		EncodeSecretName(org, EmptySecretScope, EmptySecretScope, name),
	}

	var deleted []string
	secretCache := cacheMocks.NewCacheInterface[SecretValue](t)
	secretCache.EXPECT().Delete(mock.Anything, mock.Anything).
		Run(func(_ context.Context, key any) { deleted = append(deleted, key.(string)) }).
		Return(nil).Times(len(wantKeys))

	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{}, nil,
		&mocks.MockableControllerRuntimeClient{}, testReferenceNamespace, secretCache,
		&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix},
	)

	injector.InvalidateCache(ctx, org, domain, project, name)
	assert.ElementsMatch(t, wantKeys, deleted)
}

// Per-cluster secrets (the eager API key) are stored under a cluster-qualified name so clusters
// sharing one secret backend don't overwrite each other's copy. The pod-facing key, and so the
// injected env var name, must stay the same; only the storage name differs.
func TestEmbeddedSecretManagerInjector_InjectClusterScopedSecret(t *testing.T) {
	ctx := context.Background()
	const (
		org         = "o-apple"
		clusterName = "dp-gcp-default"
		legacyCred  = "legacy-cred"
	)
	// Storage names are org-scoped (empty domain/project); only the name component of the
	// cluster-scoped key is qualified. This must match what the provisioner writes.
	clusterScopedID := "u__org__o-apple__domain____project____key__EAGER_API_KEY-dp-gcp-default"
	legacyID := "u__org__o-apple__domain____project____key__EAGER_API_KEY"
	assert.Equal(t, clusterScopedID, EncodeSecretName(org, "", "", ClusterScopedSecretName(EagerSecretKey, clusterName)))

	newPod := func() *corev1.Pod {
		return &corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{}}},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testPodNamespace,
				Labels: map[string]string{
					"organization": org,
					"domain":       "d-cherry",
					"project":      "p-banana",
				},
			},
		}
	}

	newInjector := func(clusterCfg string, secrets map[string]SecretValue) SecretsInjector {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		for id := range secrets {
			expectStoredSecret(mockClient, id, testPodNamespace)
		}
		return NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{
				Type:        config.EmbeddedSecretManagerTypeK8s,
				K8sConfig:   config.K8sConfig{Namespace: testPodNamespace},
				ClusterName: clusterCfg,
			},
			[]SecretFetcher{secretFetcherMock{Secrets: secrets}},
			mockClient, testReferenceNamespace, newAlwaysMissCache(t),
			&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})
	}

	t.Run("prefers the cluster-scoped storage name", func(t *testing.T) {
		injector := newInjector(clusterName, map[string]SecretValue{
			clusterScopedID: {StringValue: "cluster-cred"},
			legacyID:        {StringValue: legacyCred},
		})
		pod, injected, err := injector.Inject(ctx, &core.Secret{Key: EagerSecretKey}, newPod())
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.True(t, podHasSecretInjected(pod, EagerSecretKey, clusterScopedID, ""))
	})

	t.Run("falls back to the unqualified name when the cluster-scoped one is absent", func(t *testing.T) {
		injector := newInjector(clusterName, map[string]SecretValue{
			legacyID: {StringValue: legacyCred},
		})
		pod, injected, err := injector.Inject(ctx, &core.Secret{Key: EagerSecretKey}, newPod())
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.True(t, podHasSecretInjected(pod, EagerSecretKey, legacyID, ""))
	})

	t.Run("no cluster name configured uses the unqualified name", func(t *testing.T) {
		injector := newInjector("", map[string]SecretValue{
			clusterScopedID: {StringValue: "cluster-cred"},
			legacyID:        {StringValue: legacyCred},
		})
		pod, injected, err := injector.Inject(ctx, &core.Secret{Key: EagerSecretKey}, newPod())
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.True(t, podHasSecretInjected(pod, EagerSecretKey, legacyID, ""))
	})

	t.Run("other keys are never cluster-scoped", func(t *testing.T) {
		otherID := "u__org__o-apple__domain____project____key__secret1"
		injector := newInjector(clusterName, map[string]SecretValue{
			otherID: {StringValue: "fruits"},
			"u__org__o-apple__domain____project____key__secret1-dp-gcp-default": {StringValue: "wrong"},
		})
		pod, injected, err := injector.Inject(ctx, &core.Secret{Key: "secret1"}, newPod())
		assert.NoError(t, err)
		assert.True(t, injected)
		assert.True(t, podHasSecretInjected(pod, "secret1", otherID, ""))
	})

	t.Run("a non-NotFound error on the cluster-scoped name is not masked by the fallback", func(t *testing.T) {
		injector := NewEmbeddedSecretManagerInjector(
			config.EmbeddedSecretManagerConfig{
				Type:        config.EmbeddedSecretManagerTypeK8s,
				K8sConfig:   config.K8sConfig{Namespace: testPodNamespace},
				ClusterName: clusterName,
			},
			[]SecretFetcher{failingSecretFetcher{}},
			&mocks.MockableControllerRuntimeClient{}, testReferenceNamespace, newAlwaysMissCache(t),
			&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})
		_, injected, err := injector.Inject(ctx, &core.Secret{Key: EagerSecretKey}, newPod())
		assert.Error(t, err)
		assert.False(t, injected)
		assert.True(t, stdlibErrors.IsCausedBy(err, ErrCodeSecretReadFailure))
	})
}

type failingSecretFetcher struct{}

func (failingSecretFetcher) GetSecretValue(_ context.Context, secretID string) (*SecretValue, error) {
	return nil, stdlibErrors.Errorf(ErrCodeSecretReadFailure, "secret %q failed to read", secretID)
}

// Invalidating a cluster-scoped key must also drop its cluster-qualified cache entries, since
// those are what the lookup resolves first.
func TestEmbeddedSecretManagerInjector_InvalidateCache_ClusterScopedKey(t *testing.T) {
	ctx := context.Background()
	org, domain, project := "o-apple", "d-cherry", "p-banana"
	scoped := ClusterScopedSecretName(EagerSecretKey, "c1")
	names := []string{EagerSecretKey, scoped}
	wantKeys := make([]string, 0, 3*len(names))
	for _, name := range names {
		wantKeys = append(wantKeys,
			EncodeSecretName(org, domain, project, name),
			EncodeSecretName(org, domain, EmptySecretScope, name),
			EncodeSecretName(org, EmptySecretScope, EmptySecretScope, name))
	}

	var deleted []string
	secretCache := cacheMocks.NewCacheInterface[SecretValue](t)
	secretCache.EXPECT().Delete(mock.Anything, mock.Anything).
		Run(func(_ context.Context, key any) { deleted = append(deleted, key.(string)) }).
		Return(nil).Times(len(wantKeys))

	injector := NewEmbeddedSecretManagerInjector(
		config.EmbeddedSecretManagerConfig{ClusterName: "c1"}, nil,
		&mocks.MockableControllerRuntimeClient{}, testReferenceNamespace, secretCache,
		&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix},
	)

	injector.InvalidateCache(ctx, org, domain, project, EagerSecretKey)
	assert.ElementsMatch(t, wantKeys, deleted)
}

// fetcherFunc is a SecretFetcher from a function.
type fetcherFunc func(ctx context.Context, secretID string) (*SecretValue, error)

func (f fetcherFunc) GetSecretValue(ctx context.Context, secretID string) (*SecretValue, error) {
	return f(ctx, secretID)
}

// Fetchers are consulted in order at each scope: a NotFound falls through to the next one, a value
// or any other error ends the lookup. WithSecretFetchers relies on this to put a deployment's own
// source ahead of the configured store.
func TestEmbeddedSecretManagerInjector_FetcherOrder(t *testing.T) {
	ctx := context.Background()
	components := &SecretNameComponents{Org: "o-apple", Name: "secret1"}
	holds := func(v string) SecretFetcher {
		return fetcherFunc(func(context.Context, string) (*SecretValue, error) { return &SecretValue{StringValue: v}, nil })
	}

	notFound := fetcherFunc(func(_ context.Context, id string) (*SecretValue, error) {
		return nil, stdlibErrors.Errorf(ErrCodeSecretNotFound, "secret %q not found", id)
	})

	failing := fetcherFunc(func(context.Context, string) (*SecretValue, error) {
		return nil, fmt.Errorf("control plane unreachable")
	})

	lookUp := func(fetchers ...SecretFetcher) (*resolvedUserSecret, error) {
		injector := NewEmbeddedSecretManagerInjector(config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS},
			fetchers, nil, testReferenceNamespace, newAlwaysMissCache(t), &config.Config{})
		resolved, _, err := injector.(*EmbeddedSecretManagerInjector).lookUpSecret(ctx, components)
		return resolved, err
	}

	got, err := lookUp(holds("extra"), holds("configured"))
	require.NoError(t, err)
	assert.Equal(t, "extra", got.value.StringValue, "the first fetcher holding the secret wins")

	got, err = lookUp(notFound, holds("configured"))
	require.NoError(t, err)
	assert.Equal(t, "configured", got.value.StringValue, "a NotFound falls through to the next fetcher")

	_, err = lookUp(failing, holds("configured"))
	assert.ErrorContains(t, err, "control plane unreachable", "any other error is not masked by a later fetcher")
}

// EnvVarMountMode decides how an ENV_VAR secret reaches the pod: Inline references the Secret when
// the pod shares its namespace and otherwise writes the value into the pod spec; Reference skips
// the Flyte lookup and mounts a user-managed Secret like the K8s secret manager; FlyteManagedReference only references the Flyte-managed Secret and fails for pods
// outside its namespace.
func TestEmbeddedSecretManagerInjector_EnvVarMountMode(t *testing.T) {
	ctx := context.Background()
	const (
		secretsNS = "secrets-ns"
		otherNS   = "o-apple"
		secretID  = "u__org__o-apple__domain__d__project__p__key__token" //nolint:gosec
	)

	newPod := func(ns string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Labels: map[string]string{"organization": "o-apple", "domain": "d", "project": "p"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		}
	}

	envOf := func(pod *corev1.Pod) *corev1.EnvVar {
		env, found := lo.Find(pod.Spec.Containers[0].Env, func(env corev1.EnvVar) bool {
			return env.Name == config.DefaultSecretEnvVarPrefix+"TOKEN"
		})
		if !found {
			return nil
		}
		return &env
	}

	inject := func(t *testing.T, cfg config.EmbeddedSecretManagerConfig, mockClient client.Client, podNS string) (*corev1.Pod, bool, error) {
		fetcher := secretFetcherMock{Secrets: map[string]SecretValue{secretID: {StringValue: "s3cr3t"}}}
		injector := NewEmbeddedSecretManagerInjector(cfg, []SecretFetcher{fetcher}, mockClient, testReferenceNamespace,
			newAlwaysMissCache(t), &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})
		return injector.Inject(ctx, &core.Secret{Key: "token", MountRequirement: core.Secret_ENV_VAR}, newPod(podNS))
	}

	k8sCfg := func(mode config.EnvVarMountMode) config.EmbeddedSecretManagerConfig {
		return config.EmbeddedSecretManagerConfig{
			Type:            config.EmbeddedSecretManagerTypeK8s,
			K8sConfig:       config.K8sConfig{Namespace: secretsNS},
			EnvVarMountMode: mode,
		}
	}

	assertReferenced := func(t *testing.T, env *corev1.EnvVar, podNS string) {
		require.NotNil(t, env, podNS)
		assert.Empty(t, env.Value, podNS)
		require.NotNil(t, env.ValueFrom, podNS)
		assert.Equal(t, EncodeK8sSecretName(secretID), env.ValueFrom.SecretKeyRef.Name, podNS)
		assert.Equal(t, secretID, env.ValueFrom.SecretKeyRef.Key, podNS)
	}

	t.Run("Inline references the Secret in its own namespace", func(t *testing.T) {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		expectStoredSecret(mockClient, secretID, secretsNS)

		pod, injected, err := inject(t, k8sCfg(config.EnvVarMountModeInline), mockClient, secretsNS)
		require.NoError(t, err)
		require.True(t, injected)
		assertReferenced(t, envOf(pod), secretsNS)
	})

	t.Run("Inline injects the value in other namespaces", func(t *testing.T) {
		for _, podNS := range []string{otherNS, ""} {
			mockClient := &mocks.MockableControllerRuntimeClient{}
			expectStoredSecret(mockClient, secretID, secretsNS)

			pod, injected, err := inject(t, k8sCfg(config.EnvVarMountModeInline), mockClient, podNS)
			require.NoError(t, err, podNS)
			require.True(t, injected, podNS)
			env := envOf(pod)
			require.NotNil(t, env, podNS)
			assert.Equal(t, "s3cr3t", env.Value, podNS)
			assert.Nil(t, env.ValueFrom, podNS)
		}
	})

	t.Run("Inline injects a secret not stored in a Kubernetes secret", func(t *testing.T) {
		cfg := config.EmbeddedSecretManagerConfig{Type: config.EmbeddedSecretManagerTypeAWS, EnvVarMountMode: config.EnvVarMountModeInline}
		pod, injected, err := inject(t, cfg, nil, otherNS)
		require.NoError(t, err)
		require.True(t, injected)
		assert.Equal(t, "s3cr3t", envOf(pod).Value)
	})

	// Reference hands every secret to the K8s secret manager: no Flyte lookup, and both env vars and
	// files reference the user-managed Secret named by the group, in whatever namespace the pod runs.
	referenceInjector := func(t *testing.T, cfg config.EmbeddedSecretManagerConfig) (SecretsInjector, *mocks.MockableControllerRuntimeClient) {
		// Flyte holds no such secret, and the client has no expectations: any lookup, Get or Create
		// would fail the test.
		mockClient := &mocks.MockableControllerRuntimeClient{}
		return NewEmbeddedSecretManagerInjector(cfg, []SecretFetcher{secretFetcherMock{}}, mockClient, testReferenceNamespace,
			newAlwaysMissCache(t), &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix}), mockClient
	}
	referenceCfgs := []config.EmbeddedSecretManagerConfig{
		k8sCfg(config.EnvVarMountModeReference),
		{Type: config.EmbeddedSecretManagerTypeAWS, K8sConfig: config.K8sConfig{Namespace: secretsNS}, EnvVarMountMode: config.EnvVarMountModeReference},
	}

	t.Run("Reference matches the K8s secret manager for env vars and files", func(t *testing.T) {
		k8sInjector := NewK8sSecretsInjector(&config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix})
		for _, cfg := range referenceCfgs {
			for _, podNS := range []string{secretsNS, otherNS, ""} {
				for _, mount := range []core.Secret_MountType{core.Secret_ENV_VAR, core.Secret_FILE, core.Secret_ANY} {
					secret := &core.Secret{Group: "my-k8s-secret", Key: "token", EnvVar: "MY_TOKEN", MountRequirement: mount}
					want, wantInjected, wantErr := k8sInjector.Inject(ctx, secret, newPod(podNS))
					require.NoError(t, wantErr)

					injector, mockClient := referenceInjector(t, cfg)
					got, injected, err := injector.Inject(ctx, secret, newPod(podNS))
					require.NoError(t, err, podNS, mount)
					assert.Equal(t, wantInjected, injected, podNS, mount)
					assert.Equal(t, want, got, podNS, mount)
					mockClient.AssertExpectations(t)
				}
			}
		}
	})

	t.Run("Reference uses the group as the Secret name and the key as its key", func(t *testing.T) {
		injector, _ := referenceInjector(t, k8sCfg(config.EnvVarMountModeReference))
		pod, injected, err := injector.Inject(ctx,
			&core.Secret{Group: "my-k8s-secret", Key: "token", EnvVar: "MY_TOKEN", MountRequirement: core.Secret_ENV_VAR}, newPod(otherNS))
		require.NoError(t, err)
		require.True(t, injected)
		env, found := lo.Find(pod.Spec.Containers[0].Env, func(env corev1.EnvVar) bool { return env.Name == "MY_TOKEN" })
		require.True(t, found)
		require.NotNil(t, env.ValueFrom)
		assert.Equal(t, "my-k8s-secret", env.ValueFrom.SecretKeyRef.Name)
		assert.Equal(t, "token", env.ValueFrom.SecretKeyRef.Key)
	})

	t.Run("Reference requires both group and key", func(t *testing.T) {
		for _, secret := range []*core.Secret{
			{Key: "token", MountRequirement: core.Secret_ENV_VAR},
			{Group: "my-k8s-secret", MountRequirement: core.Secret_ENV_VAR},
			{Key: "token", MountRequirement: core.Secret_FILE},
		} {
			injector, _ := referenceInjector(t, k8sCfg(config.EnvVarMountModeReference))
			pod, injected, err := injector.Inject(ctx, secret, newPod(otherNS))
			assert.ErrorContains(t, err, "require both key and group", secret)
			assert.False(t, injected, secret)
			assert.Equal(t, newPod(otherNS), pod, secret)
		}
	})

	t.Run("FlyteManagedReference references the Secret in its own namespace", func(t *testing.T) {
		mockClient := &mocks.MockableControllerRuntimeClient{}
		expectStoredSecret(mockClient, secretID, secretsNS)

		pod, injected, err := inject(t, k8sCfg(config.EnvVarMountModeFlyteManagedReference), mockClient, secretsNS)
		require.NoError(t, err)
		require.True(t, injected)
		assertReferenced(t, envOf(pod), secretsNS)
	})

	t.Run("FlyteManagedReference fails in other namespaces", func(t *testing.T) {
		for _, podNS := range []string{otherNS, ""} {
			pod, injected, err := inject(t, k8sCfg(config.EnvVarMountModeFlyteManagedReference), &mocks.MockableControllerRuntimeClient{}, podNS)
			assert.ErrorContains(t, err, "does not match the Kubernetes secret manager namespace", podNS)
			assert.False(t, injected, podNS)
			assert.Nil(t, envOf(pod), podNS)
		}
	})

	t.Run("FlyteManagedReference fails for a secret not stored in a Kubernetes secret", func(t *testing.T) {
		cfg := config.EmbeddedSecretManagerConfig{
			Type:            config.EmbeddedSecretManagerTypeAWS,
			K8sConfig:       config.K8sConfig{Namespace: secretsNS},
			EnvVarMountMode: config.EnvVarMountModeFlyteManagedReference,
		}
		pod, injected, err := inject(t, cfg, nil, secretsNS)
		assert.ErrorContains(t, err, "not stored in a Kubernetes secret")
		assert.False(t, injected)
		assert.Nil(t, envOf(pod))
	})
}
