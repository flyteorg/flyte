package secret

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	goCache "github.com/eko/gocache/lib/v4/cache"
	slices2 "golang.org/x/exp/slices"
	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	k8sError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	stdlibErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const (
	// Static name of the volume used for mounting secrets with file mount requirement.
	EmbeddedSecretsFileMountVolumeName = "embedded-secret-vol" // #nosec G101
	EmbeddedSecretsFileMountPath       = "/etc/flyte/secrets"  // #nosec G101

	// Name of the environment variable in the init container used for mounting secrets as files.
	// This environment variable is used to pass secret names and values to the init container.
	// The init container then reads its value and writes secrets to files.
	// Format of this environment variable's value:
	// 		secret_name1=base64_encoded_secret_value1
	// 		secret_name2=base64_encoded_secret_value2
	//		...
	EmbeddedSecretsFileMountInitContainerEnvVariableName = "SECRETS" // #nosec G101

	ProjectLabel      = "project"
	DomainLabel       = "domain"
	OrganizationLabel = "organization"
	EmptySecretScope  = ""

	// DefaultOrganization is the placeholder org for Flyte OSS v2, which has no organization
	// concept, but whose secret fetcher still requires one. Everything that stamps the
	// OrganizationLabel on a pod, encodes a secret name, or invalidates a cached secret must
	// use this same value: the org is part of the cache key, so a mismatch between any two of
	// them silently resolves to a different secret or clears a key nobody reads.
	DefaultOrganization = "flyte"

	// All of the namespace, group and key cannot contain '/' so it is safe to use '/' as a delimiter.
	NamespaceGroupKeyDelimiter = "/"
	rawK8sSecretsStorageFormat = valueFormatter + NamespaceGroupKeyDelimiter + valueFormatter + NamespaceGroupKeyDelimiter + valueFormatter

	SecretNotFoundErrorFormat                                   = "secret %v not found in the secret manager"                                // #nosec G101
	SecretReadFailureErrorFormat                                = "secret %v failed to be read from secret manager"                          // #nosec G101
	SecretNilErrorFormat                                        = "secret %v read as empty from the secret manager"                          // #nosec G101
	SecretRequirementsErrorFormat                               = "secret read requirements not met due to empty %v field in the pod labels" // #nosec G101
	SecretSecretNotFoundAcrossAllScopes                         = "secret not found across all scopes"                                       // #nosec G101
	ErrCodeSecretRequirementsError       stdlibErrors.ErrorCode = "SecretRequirementsError"                                                  // #nosec G101
	ErrCodeSecretNotFound                stdlibErrors.ErrorCode = "SecretNotFound"                                                           // #nosec G101
	ErrCodeSecretNotFoundAcrossAllScopes stdlibErrors.ErrorCode = "SecretNotFoundAcrossAllScopes"                                            // #nosec G101
	ErrCodeSecretReadFailure             stdlibErrors.ErrorCode = "SecretReadFailure"                                                        // #nosec G101
	ErrCodeSecretNil                     stdlibErrors.ErrorCode = "SecretNil"                                                                // #nosec G101

	ownerSecretNamePrefix        = "flyte-secrets-" // #nosec G101
	ownerSecretManagedByLabel    = "app.kubernetes.io/managed-by"
	ownerSecretManagedByValue    = "flyte-pod-webhook"
	ownerSecretUpsertMaxAttempts = 5
	ownerSecretCacheTTL          = 5 * time.Minute
	ownerSecretCacheMaxOwners    = 4096
)

type dryRunContextKey struct{}

// WithDryRun marks ctx as a dry-run admission request so injectors skip persistent side effects
// such as creating or updating owner-scoped Kubernetes Secrets.
func WithDryRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunContextKey{}, true)
}

func isDryRun(ctx context.Context) bool {
	dryRun, _ := ctx.Value(dryRunContextKey{}).(bool)
	return dryRun
}

type ownerSecretBatchContextKey struct{}

type ownerSecretBatch struct {
	injector  *EmbeddedSecretManagerInjector
	namespace string
	owner     *metav1.OwnerReference
	entries   map[string][]byte
}

func withOwnerSecretBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerSecretBatchContextKey{}, &ownerSecretBatch{})
}

func flushOwnerSecretBatch(ctx context.Context) error {
	batch, _ := ctx.Value(ownerSecretBatchContextKey{}).(*ownerSecretBatch)
	if batch == nil || batch.injector == nil || len(batch.entries) == 0 {
		return nil
	}
	_, err := batch.injector.upsertOwnerSecrets(ctx, batch.namespace, batch.owner, batch.entries)
	return err
}

type ownerSecretCacheEntry struct {
	digests   map[string][32]byte
	expiresAt time.Time
}

// AWSSecretManagerInjector allows injecting of secrets from AWS Secret Manager as environment variable. It uses AWS-provided SideCar
// as an init-container to download the secret and save it to a local volume shared with all other containers in the pod.
// It supports multiple secrets to be mounted but that will result into adding an init container for each secret.
// The role/serviceaccount used to run the Pod must have permissions to pull the secret from AWS Secret Manager.
// Otherwise, the Pod will fail with an init-error.
// Files will be mounted on /etc/flyte/secrets/<SecretGroup>/<SecretKey>
type EmbeddedSecretManagerInjector struct {
	cfg                config.EmbeddedSecretManagerConfig
	secretFetchers     []SecretFetcher
	k8sClient          client.Client
	directClient       client.Client
	referenceNamespace string
	secretCache        goCache.CacheInterface[SecretValue]
	parentCfg          *config.Config
	ownerSecretGroup   singleflight.Group
	ownerSecretCacheMu sync.Mutex
	ownerSecretCache   map[string]ownerSecretCacheEntry
}

func (i *EmbeddedSecretManagerInjector) Type() config.SecretManagerType {
	return config.SecretManagerTypeEmbedded
}

// InvalidateCache drops the cached value(s) for a secret so the next pod admission re-reads it
// from the fetchers. lookUpSecret caches under whichever cascade scope the fetcher resolved the
// secret at (project+domain, domain, or org), and the caller has no way to know which one that
// was, so all three keys are cleared.
//
// For a cluster-scoped key (see ClusterScopedSecretKeys) the cluster-qualified storage name is
// cleared as well, since that is the name lookUpSecretWithClusterScope resolves first.
func (i *EmbeddedSecretManagerInjector) InvalidateCache(ctx context.Context, org, domain, project, secretName string) {
	names := []string{secretName}
	if i.cfg.ClusterName != "" && IsClusterScopedSecretKey(secretName) {
		names = append(names, ClusterScopedSecretName(secretName, i.cfg.ClusterName))
	}
	for _, name := range names {
		for _, cacheKey := range []string{
			EncodeSecretName(org, domain, project, name),
			EncodeSecretName(org, domain, EmptySecretScope, name),
			EncodeSecretName(org, EmptySecretScope, EmptySecretScope, name),
		} {
			if err := i.secretCache.Delete(ctx, cacheKey); err != nil {
				logger.Debugf(ctx, "Failed to delete cache entry [%s]: %v", cacheKey, err)
			}
		}
	}

	logger.Infof(ctx, "Invalidated cache entries for secret [%s/%s/%s/%s]", org, domain, project, secretName)
}

func GetSecretID(secretKey string, labels map[string]string) (string, error) {
	return EncodeSecretName(labels[OrganizationLabel], labels[DomainLabel], labels[ProjectLabel], secretKey), nil
}

func validateRequiredFieldsExist(labels map[string]string) error {
	if labels[OrganizationLabel] == "" {
		return stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, OrganizationLabel)
	}
	if labels[ProjectLabel] == "" {
		return stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, ProjectLabel)
	}
	if labels[DomainLabel] == "" {
		return stdlibErrors.Errorf(ErrCodeSecretRequirementsError, SecretRequirementsErrorFormat, DomainLabel)
	}
	return nil
}

func deriveSecretNameComponents(secret *core.Secret, pod *corev1.Pod) (*SecretNameComponents, error) {
	err := validateRequiredFieldsExist(pod.Labels)
	if err != nil {
		return nil, err
	}

	return &SecretNameComponents{
		Project: pod.Labels[ProjectLabel],
		Domain:  pod.Labels[DomainLabel],
		Org:     pod.Labels[OrganizationLabel],
		Name:    secret.Key,
	}, nil
}

func encodeSecretName(components *SecretNameComponents) string {
	return EncodeSecretName(components.Org, components.Domain, components.Project, components.Name)
}

type resolvedUserSecret struct {
	value       *SecretValue
	secretID    string
	isK8sSecret bool
}

func (i *EmbeddedSecretManagerInjector) lookUpSecret(ctx context.Context, components *SecretNameComponents) (*resolvedUserSecret, string, error) {
	componentsCopy := *components // Create a copy to avoid modifying the original

	// Compute encoded IDs for each scope in priority order.
	projectDomainScopedSecret := encodeSecretName(&componentsCopy)
	projectDomainScopedImagePullSecretName := ToImagePullK8sName(componentsCopy)

	componentsCopy.Project = EmptySecretScope
	domainScopedSecret := encodeSecretName(&componentsCopy)
	domainScopedImagePullSecretName := ToImagePullK8sName(componentsCopy)

	componentsCopy.Domain = EmptySecretScope
	orgScopedSecret := encodeSecretName(&componentsCopy)
	orgScopedImagePullSecretName := ToImagePullK8sName(componentsCopy)

	scopes := []struct {
		secretID            string
		imagePullSecretName string
	}{
		{projectDomainScopedSecret, projectDomainScopedImagePullSecretName},
		{domainScopedSecret, domainScopedImagePullSecretName},
		{orgScopedSecret, orgScopedImagePullSecretName},
	}

	isK8sSecret := i.cfg.Type == config.EmbeddedSecretManagerTypeK8s

	// Walk scopes in priority order (project+domain → domain → org). For each
	// scope, check the cache first; on miss, fall through to the fetchers for
	// that same scope. Only move to the next broader scope when the current
	// one is confirmed absent (cache miss AND fetchers return NotFound).
	for _, scope := range scopes {
		if cachedValue, err := i.secretCache.Get(ctx, scope.secretID); err == nil {
			logger.Debugf(ctx, "Found secret [%s] in cache.", scope.secretID)
			if isK8sSecret {
				storedSecret := &corev1.Secret{}
				err := i.k8sClient.Get(ctx, types.NamespacedName{Name: EncodeK8sSecretName(scope.secretID), Namespace: i.cfg.K8sConfig.Namespace}, storedSecret)
				_, isK8sSecret = storedSecret.Data[scope.secretID]
				isK8sSecret = isK8sSecret && err == nil
			}
			return &resolvedUserSecret{&cachedValue, scope.secretID, isK8sSecret}, scope.imagePullSecretName, nil
		}

		for _, secretFetcher := range i.secretFetchers {
			secretValue, err := secretFetcher.GetSecretValue(ctx, scope.secretID)
			if err == nil {
				if cacheErr := i.secretCache.Set(ctx, scope.secretID, *secretValue); cacheErr != nil {
					logger.Warnf(ctx, "Failed to cache secret [%s]: %v", scope.secretID, cacheErr)
				}
				if isK8sSecret {
					storedSecret := &corev1.Secret{}
					err := i.k8sClient.Get(ctx, types.NamespacedName{Name: EncodeK8sSecretName(scope.secretID), Namespace: i.cfg.K8sConfig.Namespace}, storedSecret)
					_, isK8sSecret = storedSecret.Data[scope.secretID]
					isK8sSecret = isK8sSecret && err == nil
				}
				return &resolvedUserSecret{secretValue, scope.secretID, isK8sSecret}, scope.imagePullSecretName, nil
			}
			if !stdlibErrors.IsCausedBy(err, ErrCodeSecretNotFound) {
				return nil, "", err
			}
			// NotFound from this fetcher — try the next fetcher at the same scope.
		}
		// All fetchers reported NotFound at this scope — fall through to the next broader scope.
	}

	return nil, "", stdlibErrors.Errorf(ErrCodeSecretNotFoundAcrossAllScopes, SecretSecretNotFoundAcrossAllScopes)
}

// lookUpSecretWithClusterScope resolves the secret for a pod-facing key. For keys provisioned per
// cluster (see ClusterScopedSecretKeys) and a configured ClusterName, it first resolves the
// cluster-qualified storage name (ClusterScopedSecretName), then falls back to the unqualified
// name so secrets written before cluster scoping, or by clusters without a configured name, keep
// resolving. The pod-facing key, and so the injected env var name, is unchanged either way.
func (i *EmbeddedSecretManagerInjector) lookUpSecretWithClusterScope(
	ctx context.Context, components *SecretNameComponents,
) (*resolvedUserSecret, string, error) {
	if i.cfg.ClusterName != "" && IsClusterScopedSecretKey(components.Name) {
		scoped := *components
		scoped.Name = ClusterScopedSecretName(components.Name, i.cfg.ClusterName)
		resolved, imagePullSecretName, err := i.lookUpSecret(ctx, &scoped)
		if err == nil {
			return resolved, imagePullSecretName, nil
		}
		if !stdlibErrors.IsCausedBy(err, ErrCodeSecretNotFoundAcrossAllScopes) {
			return nil, "", err
		}
		logger.Infof(ctx, "cluster-scoped secret [%s] not found; falling back to [%s]", scoped.Name, components.Name)
	}
	return i.lookUpSecret(ctx, components)
}

// addImagePullSecretToPod adds an image pull secret to a pod if it doesn't already exist
func (i *EmbeddedSecretManagerInjector) addImagePullSecretToPod(
	ctx context.Context,
	pod *corev1.Pod,
	secret *corev1.Secret,
) (*corev1.Pod, error) {
	// Check if there is a Secret in the same namespace of the Pod that has the same labels of the Secret parameter

	mirroredSecret := &corev1.Secret{}
	err := i.k8sClient.Get(ctx, types.NamespacedName{Name: secret.GetName(), Namespace: pod.GetNamespace()}, mirroredSecret)
	if err != nil && k8sError.IsNotFound(err) {
		// Can't deep copy existing secret because it is not in the same namespace and has fields not allowed in Create
		newSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        secret.GetName(),
				Namespace:   pod.GetNamespace(),
				Labels:      secret.Labels,
				Annotations: secret.Annotations,
			},
			Type:       secret.Type,
			Data:       secret.Data,
			StringData: secret.StringData,
		}
		err = i.k8sClient.Create(ctx, newSecret)
		mirroredSecret = newSecret
		if err != nil {
			logger.Errorf(ctx, "Failed to create mirrored secret [%s] in namespace [%s]: %v", secret.GetName(), pod.GetNamespace(), err)
			return pod, fmt.Errorf("failed to create mirrored secret [%s] in namespace [%s]: %w", secret.GetName(), pod.GetNamespace(), err)
		}
	} else if err != nil {
		logger.Errorf(ctx, "Failed to check for mirrored secret [%s] in namespace [%s]: %v", secret.GetName(), pod.GetNamespace(), err)
		return pod, fmt.Errorf("failed to check for mirrored secret [%s] in namespace [%s]: %w", secret.GetName(), pod.GetNamespace(), err)
	}

	// Now add the image pull secret reference to the pod
	imagePullSecretRef := corev1.LocalObjectReference{
		Name: mirroredSecret.GetName(),
	}

	// Check if the secret reference already exists to avoid duplicates
	secretExists := false
	if pod.Spec.ImagePullSecrets != nil {
		for _, existingSecret := range pod.Spec.ImagePullSecrets {
			if existingSecret.Name == mirroredSecret.GetName() {
				secretExists = true
				break
			}
		}
	}

	// Add the image pull secret reference if it doesn't already exist
	if !secretExists {
		if pod.Spec.ImagePullSecrets == nil {
			pod.Spec.ImagePullSecrets = make([]corev1.LocalObjectReference, 0)
		}

		pod.Spec.ImagePullSecrets = append(pod.Spec.ImagePullSecrets, imagePullSecretRef)
		slices2.SortStableFunc(pod.Spec.ImagePullSecrets, func(e corev1.LocalObjectReference, e2 corev1.LocalObjectReference) int { //nolint: govet
			return strings.Compare(e.Name, e2.Name)
		})

		logger.Infof(ctx, "Added image pull secret [%s] to pod [%s/%s]",
			mirroredSecret.GetName(), pod.Namespace, pod.Name)
		return pod, nil
	} else {
		logger.Debugf(ctx, "Image pull secret [%s] already exists in pod [%s/%s]",
			mirroredSecret.GetName(), pod.Namespace, pod.Name)
		return pod, nil
	}
}

// findAndAddImagePullSecret finds image pull secrets for the given secret and adds them to the pod
func (i *EmbeddedSecretManagerInjector) findAndAddImagePullSecret(
	ctx context.Context,
	k8sSecretName string,
	pod *corev1.Pod,
) (*corev1.Pod, error) {
	referenceSecret := &corev1.Secret{}
	// Pass an empty slice of client.GetOption instead of nil
	err := i.k8sClient.Get(ctx, types.NamespacedName{Name: k8sSecretName, Namespace: i.referenceNamespace}, referenceSecret)
	if err != nil && !k8sError.IsNotFound(err) {
		return pod, fmt.Errorf("failed to get reference secret [%s]: %w", k8sSecretName, err)
	}

	if k8sError.IsNotFound(err) {
		logger.Debugf(ctx, "No reference Kubernetes secret found [%s]. Assuming not image pull secret.", k8sSecretName)
		return pod, nil
	}

	return i.addImagePullSecretToPod(ctx, pod, referenceSecret)
}

func (i *EmbeddedSecretManagerInjector) Inject(
	ctx context.Context,
	secret *core.Secret,
	pod *corev1.Pod,
) (*corev1.Pod, bool /*injected*/, error) {
	if len(secret.Key) == 0 {
		return pod, false, fmt.Errorf("EmbeddedSecretManager requires key to be set. Secret: [%v]", secret)
	}

	secretNameComponents, err := deriveSecretNameComponents(secret, pod)
	if err != nil {
		return pod, false, err
	}

	// A SecretKeyRef can only reference a Secret in the same namespace as the pod, so the pod
	// must either run in the Kubernetes-native secret manager's namespace, have a controller/owner
	// reference that lets us materialize a GC'd Secret in the pod's namespace, or allow inline
	// values via EnvVarsFromValues.
	owner, useOwnerSecret := i.canUseOwnerSecret(pod)
	envFromRef := pod.GetNamespace() == i.cfg.K8sConfig.Namespace
	needsEnvSecret := secret.MountRequirement == core.Secret_ANY || secret.MountRequirement == core.Secret_ENV_VAR
	if needsEnvSecret && !envFromRef && !useOwnerSecret && !i.cfg.EnvVarsFromValues {
		return pod, false, fmt.Errorf(
			"cannot mount secret [%s]: pod namespace [%s] does not match the Kubernetes secret manager namespace [%s]",
			secret.Key, pod.GetNamespace(), i.cfg.K8sConfig.Namespace)
	}

	resolved, imagePullSecretName, err := i.lookUpSecretWithClusterScope(ctx, secretNameComponents)
	if err != nil {
		return pod, false, err
	}
	secretValue := resolved.value

	switch secret.MountRequirement {
	case core.Secret_ANY:
		fallthrough
	case core.Secret_ENV_VAR:
		// GCP secrets store values as binary only. This means a secret could be
		// defined as a file, but mounted as an environment variable.
		// We could fail this path for AWS, but for consistent behaviour between
		// AWS and GCP we will allow this path for AWS as well.
		if secretValue.StringValue == "" && !utf8.Valid(secretValue.BinaryValue) {
			return pod, false, fmt.Errorf(
				"secret %q is attempted to be mounted as an environment variable, "+
					"but has a binary value that is not a valid UTF-8 string; mount "+
					"as a file instead", secret.Key)
		}
		switch {
		case resolved.isK8sSecret && envFromRef:
			i.injectAsEnvVar(secret, &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: EncodeK8sSecretName(resolved.secretID)},
				Key:                  resolved.secretID,
			}, pod)
		case useOwnerSecret:
			value := secretValue.StringValue
			if value == "" {
				value = string(secretValue.BinaryValue)
			}
			dataKey := EncodeK8sSecretName(resolved.secretID)
			secretName, err := i.upsertOwnerSecret(ctx, pod.GetNamespace(), owner, dataKey, []byte(value))
			if err != nil {
				return pod, false, err
			}
			i.injectAsEnvVar(secret, &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  dataKey,
			}, pod)
		case i.cfg.EnvVarsFromValues:
			value := secretValue.StringValue
			if value == "" {
				value = string(secretValue.BinaryValue)
			}

			i.injectAsEnvVarValue(secret, value, pod)
		default:
			return pod, false, fmt.Errorf(
				"secret %q cannot be mounted as an environment variable: "+
					"it is not stored in a Kubernetes secret", secret.Key)
		}
	case core.Secret_FILE:
		secretBytes := secretValue.BinaryValue
		if len(secretValue.StringValue) > 0 {
			secretBytes = []byte(secretValue.StringValue)
		}
		if useOwnerSecret {
			dataKey := EncodeK8sSecretName(resolved.secretID)
			secretName, err := i.upsertOwnerSecret(ctx, pod.GetNamespace(), owner, dataKey, secretBytes)
			if err != nil {
				return pod, false, err
			}
			i.injectAsSecretFile(secret, secretName, dataKey, pod)
		} else {
			i.injectAsFile(secret, secretBytes, pod)
		}
	default:
		err := fmt.Errorf("unrecognized mount requirement [%v] for secret [%v]", secret.MountRequirement.String(), secret.Key)
		logger.Error(ctx, err)
		return pod, false, err
	}

	if i.cfg.ImagePullSecrets.Enabled {
		pod, err = i.findAndAddImagePullSecret(ctx, imagePullSecretName, pod)
		if err != nil {
			logger.Errorf(ctx, "Failed to add image pull secret [%s]: %v", secretNameComponents.Name, err)
			return pod, false, err
		}
	}

	return pod, true, nil
}

func (i *EmbeddedSecretManagerInjector) injectAsEnvVar(secret *core.Secret, secretRef *corev1.SecretKeySelector, pod *corev1.Pod) {
	valueEnvVarName := i.parentCfg.SecretEnvVarPrefix + strings.ToUpper(secret.GetKey())
	if secret.GetEnvVar() != "" {
		valueEnvVarName = secret.EnvVar
	}
	envVars := []corev1.EnvVar{
		{
			Name:  SecretEnvVarPrefix,
			Value: i.parentCfg.SecretEnvVarPrefix,
		},
		{
			Name: valueEnvVarName,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: secretRef,
			},
		},
	}
	pod.Spec.InitContainers = AppendEnvVars(pod.Spec.InitContainers, envVars...)
	pod.Spec.Containers = AppendEnvVars(pod.Spec.Containers, envVars...)
}

// injectAsEnvVarValue sets the secret's environment variable to its value (EnvVarsFromValues).
func (i *EmbeddedSecretManagerInjector) injectAsEnvVarValue(secret *core.Secret, value string, pod *corev1.Pod) {
	valueEnvVarName := i.parentCfg.SecretEnvVarPrefix + strings.ToUpper(secret.GetKey())
	if secret.GetEnvVar() != "" {
		valueEnvVarName = secret.EnvVar
	}

	envVars := []corev1.EnvVar{
		{Name: SecretEnvVarPrefix, Value: i.parentCfg.SecretEnvVarPrefix},
		{Name: valueEnvVarName, Value: value},
	}
	pod.Spec.InitContainers = AppendEnvVars(pod.Spec.InitContainers, envVars...)
	pod.Spec.Containers = AppendEnvVars(pod.Spec.Containers, envVars...)
}

func primaryOwnerRef(pod *corev1.Pod) *metav1.OwnerReference {
	var first *metav1.OwnerReference
	for idx := range pod.OwnerReferences {
		ref := &pod.OwnerReferences[idx]
		if ref.UID == "" {
			continue
		}
		if ref.Controller != nil && *ref.Controller {
			return ref
		}
		if first == nil {
			first = ref
		}
	}
	return first
}

func ownerSecretName(owner *metav1.OwnerReference) string {
	return ownerSecretNamePrefix + strings.ToLower(string(owner.UID))
}

func hasOwnerUID(refs []metav1.OwnerReference, uid types.UID) bool {
	for _, ref := range refs {
		if ref.UID == uid {
			return true
		}
	}
	return false
}

func isLongLivedOwner(ref *metav1.OwnerReference) bool {
	if ref == nil || ref.APIVersion != "apps/v1" {
		return false
	}
	switch ref.Kind {
	case "ReplicaSet", "StatefulSet", "DaemonSet":
		return true
	default:
		return false
	}
}

func (i *EmbeddedSecretManagerInjector) canUseOwnerSecret(pod *corev1.Pod) (*metav1.OwnerReference, bool) {
	if i.directClient == nil || pod.GetNamespace() == "" {
		return nil, false
	}
	owner := primaryOwnerRef(pod)
	if !isLongLivedOwner(owner) {
		return nil, false
	}
	return owner, true
}

// upsertOwnerSecret stages value into the per-admission batch when present in ctx (so a pod with
// multiple secrets writes once after every secret resolves), or flushes immediately otherwise.
func (i *EmbeddedSecretManagerInjector) upsertOwnerSecret(
	ctx context.Context,
	namespace string,
	owner *metav1.OwnerReference,
	dataKey string,
	value []byte,
) (string, error) {
	name := ownerSecretName(owner)
	if isDryRun(ctx) {
		return name, nil
	}
	if batch, _ := ctx.Value(ownerSecretBatchContextKey{}).(*ownerSecretBatch); batch != nil {
		if batch.injector == nil {
			batch.injector = i
			batch.namespace = namespace
			batch.owner = owner
			batch.entries = make(map[string][]byte)
		}
		batch.entries[dataKey] = bytes.Clone(value)
		return name, nil
	}
	return i.upsertOwnerSecrets(ctx, namespace, owner, map[string][]byte{dataKey: value})
}

func ownerSecretCacheKey(namespace string, uid types.UID) string {
	return namespace + "\x00" + string(uid)
}

func computeSecretDigests(entries map[string][]byte) map[string][32]byte {
	digests := make(map[string][32]byte, len(entries))
	for k, v := range entries {
		digests[k] = sha256.Sum256(v)
	}
	return digests
}

func (i *EmbeddedSecretManagerInjector) ownerSecretCached(cacheKey string, want map[string][32]byte) bool {
	i.ownerSecretCacheMu.Lock()
	defer i.ownerSecretCacheMu.Unlock()
	entry, ok := i.ownerSecretCache[cacheKey]
	if !ok || time.Now().After(entry.expiresAt) {
		return false
	}
	for k, sum := range want {
		if got, exists := entry.digests[k]; !exists || got != sum {
			return false
		}
	}
	return true
}

func (i *EmbeddedSecretManagerInjector) recordOwnerSecret(cacheKey string, digests map[string][32]byte) {
	i.ownerSecretCacheMu.Lock()
	defer i.ownerSecretCacheMu.Unlock()
	if i.ownerSecretCache == nil || len(i.ownerSecretCache) >= ownerSecretCacheMaxOwners {
		i.ownerSecretCache = make(map[string]ownerSecretCacheEntry)
	}
	now := time.Now()
	entry, ok := i.ownerSecretCache[cacheKey]
	if !ok || now.After(entry.expiresAt) {
		entry = ownerSecretCacheEntry{digests: make(map[string][32]byte, len(digests))}
	}
	for k, sum := range digests {
		entry.digests[k] = sum
	}
	entry.expiresAt = now.Add(ownerSecretCacheTTL)
	i.ownerSecretCache[cacheKey] = entry
}

// upsertOwnerSecrets ensures the owner-scoped Secret in namespace holds every entry. Concurrent
// admissions for the same owner coalesce via singleflight, and a bounded digest cache skips API
// server calls once all requested entries are already materialized. The Secret is owned by owner
// (non-controller, non-blocking) so Kubernetes garbage-collects it when the owner is deleted.
func (i *EmbeddedSecretManagerInjector) upsertOwnerSecrets(
	ctx context.Context,
	namespace string,
	owner *metav1.OwnerReference,
	entries map[string][]byte,
) (string, error) {
	name := ownerSecretName(owner)
	if isDryRun(ctx) || len(entries) == 0 {
		return name, nil
	}

	cacheKey := ownerSecretCacheKey(namespace, owner.UID)
	digests := computeSecretDigests(entries)
	if i.ownerSecretCached(cacheKey, digests) {
		return name, nil
	}

	for {
		ch := i.ownerSecretGroup.DoChan(cacheKey, func() (any, error) {
			if i.ownerSecretCached(cacheKey, digests) {
				return name, nil
			}
			// Detach cancellation so one aborted admission does not fail sibling waiters.
			writeCtx := context.WithoutCancel(ctx)
			if err := i.writeOwnerSecrets(writeCtx, namespace, name, owner, entries); err != nil {
				return "", err
			}
			i.recordOwnerSecret(cacheKey, digests)
			return name, nil
		})
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return "", res.Err
			}
			if i.ownerSecretCached(cacheKey, digests) {
				return name, nil
			}
			// A coalesced call wrote a different subset of keys; retry once to merge ours.
		}
	}
}

func (i *EmbeddedSecretManagerInjector) writeOwnerSecrets(
	ctx context.Context,
	namespace string,
	name string,
	owner *metav1.OwnerReference,
	entries map[string][]byte,
) error {
	controller := false
	blockOwnerDeletion := false
	ownerRef := metav1.OwnerReference{
		APIVersion:         owner.APIVersion,
		Kind:               owner.Kind,
		Name:               owner.Name,
		UID:                owner.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}

	newSecret := func() *corev1.Secret {
		data := make(map[string][]byte, len(entries))
		for k, v := range entries {
			data[k] = bytes.Clone(v)
		}
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       namespace,
				Labels:          map[string]string{ownerSecretManagedByLabel: ownerSecretManagedByValue},
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
	}

	// Optimistically create so the first pod for an owner issues a single API server call.
	err := i.directClient.Create(ctx, newSecret())
	if err == nil {
		return nil
	}
	if !k8sError.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create owner-scoped secret [%s/%s]: %w", namespace, name, err)
	}

	key := types.NamespacedName{Name: name, Namespace: namespace}
	lastErr := err
	for range ownerSecretUpsertMaxAttempts {
		existing := &corev1.Secret{}
		err = i.directClient.Get(ctx, key, existing)
		if k8sError.IsNotFound(err) {
			err = i.directClient.Create(ctx, newSecret())
			if err == nil {
				return nil
			}
			if k8sError.IsAlreadyExists(err) {
				lastErr = err
				continue
			}
			return fmt.Errorf("failed to create owner-scoped secret [%s/%s]: %w", namespace, name, err)
		}
		if err != nil {
			return fmt.Errorf("failed to get owner-scoped secret [%s/%s]: %w", namespace, name, err)
		}
		if !hasOwnerUID(existing.OwnerReferences, owner.UID) {
			return fmt.Errorf("secret [%s/%s] exists without expected owner UID [%s]", namespace, name, owner.UID)
		}
		changed := false
		if existing.Data == nil {
			existing.Data = make(map[string][]byte, len(entries))
		}
		for k, v := range entries {
			if !bytes.Equal(existing.Data[k], v) {
				existing.Data[k] = bytes.Clone(v)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		err = i.directClient.Update(ctx, existing)
		if err == nil {
			return nil
		}
		if k8sError.IsConflict(err) {
			lastErr = err
			continue
		}
		return fmt.Errorf("failed to update owner-scoped secret [%s/%s]: %w", namespace, name, err)
	}
	return fmt.Errorf("failed to upsert owner-scoped secret [%s/%s] after %d attempts: %w",
		namespace, name, ownerSecretUpsertMaxAttempts, lastErr)
}

func (i *EmbeddedSecretManagerInjector) injectAsSecretFile(
	secret *core.Secret, secretName, dataKey string, pod *corev1.Pod,
) {
	item := corev1.KeyToPath{
		Key:  dataKey,
		Path: strings.ToLower(secret.GetKey()),
	}
	volIdx := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == EmbeddedSecretsFileMountVolumeName && v.Secret != nil
	})
	if volIdx != -1 {
		secretVol := pod.Spec.Volumes[volIdx].Secret
		if !slices.ContainsFunc(secretVol.Items, func(existing corev1.KeyToPath) bool {
			return existing.Key == item.Key
		}) {
			secretVol.Items = append(secretVol.Items, item)
		}
	} else {
		pod.Spec.Volumes = appendVolumeIfNotExists(pod.Spec.Volumes, corev1.Volume{
			Name: EmbeddedSecretsFileMountVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: secretName,
					Items:      []corev1.KeyToPath{item},
				},
			},
		})
	}

	volumeMount := corev1.VolumeMount{
		Name:      EmbeddedSecretsFileMountVolumeName,
		ReadOnly:  true,
		MountPath: EmbeddedSecretsFileMountPath,
	}
	pod.Spec.InitContainers = AppendVolumeMounts(pod.Spec.InitContainers, volumeMount)
	pod.Spec.Containers = AppendVolumeMounts(pod.Spec.Containers, volumeMount)

	envVars := []corev1.EnvVar{
		{Name: SecretPathDefaultDirEnvVar, Value: EmbeddedSecretsFileMountPath},
		{Name: SecretPathFilePrefixEnvVar, Value: ""},
	}
	if secret.GetEnvVar() != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name:  secret.GetEnvVar(),
			Value: filepath.Join(EmbeddedSecretsFileMountPath, strings.ToLower(secret.GetKey())),
		})
	}
	pod.Spec.InitContainers = AppendEnvVars(pod.Spec.InitContainers, envVars...)
	pod.Spec.Containers = AppendEnvVars(pod.Spec.Containers, envVars...)
}

func (i *EmbeddedSecretManagerInjector) injectAsFile(secret *core.Secret, secretValue []byte, pod *corev1.Pod) {
	initContainer, exists := i.getOrAppendFileMountInitContainer(pod)
	appendSecretToFileMountInitContainer(initContainer, secret.GetKey(), secretValue)

	if exists {
		if secret.GetEnvVar() != "" {
			envVar := corev1.EnvVar{
				Name:  secret.GetEnvVar(),
				Value: filepath.Join(EmbeddedSecretsFileMountPath, strings.ToLower(secret.GetKey())),
			}
			pod.Spec.InitContainers = AppendEnvVars(pod.Spec.InitContainers, envVar)
			pod.Spec.Containers = AppendEnvVars(pod.Spec.Containers, envVar)
		}
		return
	}

	volume := corev1.Volume{
		Name: EmbeddedSecretsFileMountVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory,
			},
		},
	}
	pod.Spec.Volumes = appendVolumeIfNotExists(pod.Spec.Volumes, volume)

	volumeMount := corev1.VolumeMount{
		Name:      EmbeddedSecretsFileMountVolumeName,
		ReadOnly:  true,
		MountPath: EmbeddedSecretsFileMountPath,
	}
	pod.Spec.InitContainers = AppendVolumeMounts(pod.Spec.InitContainers, volumeMount)
	pod.Spec.Containers = AppendVolumeMounts(pod.Spec.Containers, volumeMount)

	envVars := []corev1.EnvVar{
		// Set environment variable to let the containers know where to find the mounted files.
		{
			Name:  SecretPathDefaultDirEnvVar,
			Value: EmbeddedSecretsFileMountPath,
		},
		// Sets an empty prefix to let the containers know the file names will match the secret keys as-is.
		{
			Name:  SecretPathFilePrefixEnvVar,
			Value: "",
		},
	}
	if secret.GetEnvVar() != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name:  secret.GetEnvVar(),
			Value: filepath.Join(EmbeddedSecretsFileMountPath, strings.ToLower(secret.GetKey())),
		})
	}
	pod.Spec.InitContainers = AppendEnvVars(pod.Spec.InitContainers, envVars...)
	pod.Spec.Containers = AppendEnvVars(pod.Spec.Containers, envVars...)
}

func (i *EmbeddedSecretManagerInjector) getOrAppendFileMountInitContainer(pod *corev1.Pod) (*corev1.Container, bool /*exists*/) {
	index := slices.IndexFunc(
		pod.Spec.InitContainers,
		func(c corev1.Container) bool {
			return c.Name == i.cfg.FileMountInitContainer.ContainerName
		})
	if index != -1 {
		return &pod.Spec.InitContainers[index], true
	}

	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
		Name:  i.cfg.FileMountInitContainer.ContainerName,
		Image: i.cfg.FileMountInitContainer.Image,
		Command: []string{
			"sh",
			"-c",
			// Script below expects an environment variable EmbeddedSecretsFileMountInitContainerEnvVariableName
			// with contents in the following format:
			// 		secret_name1=base64_encoded_secret_value1
			// 		secret_name2=base64_encoded_secret_value2
			//		...
			//
			// It base64-decodes each secret value and writes it to a separate
			// file in the EmbeddedSecretsFileMountPath directory.
			fmt.Sprintf(`
				printf "%%s" "$%s" \
				| awk '/^.+=/ {
					i = index($0, "=");
					name = substr($0, 0, i - 1);
					value = substr($0, i + 1);
					output_file = "%s/" name;
					print value | "base64 -d > " output_file;
				}'
				`,
				EmbeddedSecretsFileMountInitContainerEnvVariableName,
				EmbeddedSecretsFileMountPath),
		},
		Resources: i.cfg.FileMountInitContainer.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      EmbeddedSecretsFileMountVolumeName,
				ReadOnly:  false,
				MountPath: EmbeddedSecretsFileMountPath,
			},
		},
	})

	return &pod.Spec.InitContainers[len(pod.Spec.InitContainers)-1], false
}

func appendSecretToFileMountInitContainer(initContainer *corev1.Container, secretKey string, secretValue []byte) {
	var envVar *corev1.EnvVar
	index := slices.IndexFunc(
		initContainer.Env,
		func(env corev1.EnvVar) bool { return env.Name == EmbeddedSecretsFileMountInitContainerEnvVariableName })
	if index != -1 {
		envVar = &initContainer.Env[index]
	} else {
		initContainer.Env = append(initContainer.Env, corev1.EnvVar{
			Name: EmbeddedSecretsFileMountInitContainerEnvVariableName,
		})
		envVar = &initContainer.Env[len(initContainer.Env)-1]
	}

	envVar.Value += fmt.Sprintf("%s=%s\n", secretKey, base64.StdEncoding.EncodeToString(secretValue))
}

func NewEmbeddedSecretManagerInjector(
	cfg config.EmbeddedSecretManagerConfig,
	secretFetchers []SecretFetcher,
	k8sClient client.Client,
	referenceNamespace string,
	secretCache goCache.CacheInterface[SecretValue],
	parentCfg *config.Config,
) SecretsInjector {
	return &EmbeddedSecretManagerInjector{
		cfg:                cfg,
		secretFetchers:     secretFetchers,
		k8sClient:          k8sClient,
		directClient:       k8sClient,
		referenceNamespace: referenceNamespace,
		secretCache:        secretCache,
		parentCfg:          parentCfg,
	}
}

type MockableControllerRuntimeClient interface {
	client.Client
}
