package secret

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secretmanager"
	secretUtils "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils/secrets"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const (
	SecretPathDefaultDirEnvVar = "FLYTE_SECRETS_DEFAULT_DIR" // #nosec
	SecretPathFilePrefixEnvVar = "FLYTE_SECRETS_FILE_PREFIX" // #nosec
	SecretEnvVarPrefix         = "FLYTE_SECRETS_ENV_PREFIX"  // #nosec
	SecretsID                  = "secrets"
)

const (
	// NotFoundAcrossAllScopesMsg is the error message prefix returned when a secret is not found across all scopes,
	// and is used to match on errors.
	NotFoundAcrossAllScopesMsg = "none of the secret managers injected secret"
)

type SecretsPodMutator struct {
	// Secret manager types in order that they should be used.
	enabledSecretManagerTypes []config.SecretManagerType

	// It is expected that this map contains a key for every element in enabledSecretManagerTypes.
	injectors map[config.SecretManagerType]SecretsInjector
}

func (s SecretsPodMutator) ID() string {
	return SecretsID
}

func (s *SecretsPodMutator) Mutate(ctx context.Context, pod *corev1.Pod) (newP *corev1.Pod, podChanged bool, errResponse *admission.Response) {
	secrets, err := secretUtils.UnmarshalStringMapToSecrets(pod.GetAnnotations())
	if err != nil {
		admissionError := admission.Errored(http.StatusBadRequest, fmt.Errorf("failed to unmarshal secrets from pod annotations: %w", err))
		return pod, false, &admissionError
	}

	initialInitContainerCount := len(pod.Spec.InitContainers)
	securityContext := primaryContainerSecurityContext(pod)

	for _, secret := range secrets {
		mutatedPod, injected, err := s.injectSecret(ctx, secret, pod)
		if !injected {
			if err == nil {
				err = fmt.Errorf("%s [%v]", NotFoundAcrossAllScopesMsg, secret)
			} else {
				err = fmt.Errorf("%s [%v]: %w", NotFoundAcrossAllScopesMsg, secret, err)
			}
			admissionError := admission.Errored(http.StatusBadRequest, err)
			return pod, false, &admissionError
		}

		pod = mutatedPod
	}

	if securityContext != nil {
		for idx := initialInitContainerCount; idx < len(pod.Spec.InitContainers); idx++ {
			if pod.Spec.InitContainers[idx].SecurityContext == nil {
				pod.Spec.InitContainers[idx].SecurityContext = securityContext.DeepCopy()
			}
		}
	}

	return pod, len(secrets) > 0, nil
}

func primaryContainerSecurityContext(pod *corev1.Pod) *corev1.SecurityContext {
	for _, key := range []string{"primary_container_name", "kubectl.kubernetes.io/default-container"} {
		if name := pod.Annotations[key]; name != "" {
			for idx := range pod.Spec.Containers {
				if pod.Spec.Containers[idx].Name == name {
					return pod.Spec.Containers[idx].SecurityContext
				}
			}
			return nil
		}
	}

	for idx := range pod.Spec.Containers {
		if pod.Spec.Containers[idx].Name == pod.Name {
			return pod.Spec.Containers[idx].SecurityContext
		}
	}
	if len(pod.Spec.Containers) > 0 {
		return pod.Spec.Containers[0].SecurityContext
	}
	return nil
}

// InvalidateCache asks every enabled injector to drop its copy of the named secret, so a
// subsequent pod admission picks up the new value instead of waiting out the cache TTL.
func (s *SecretsPodMutator) InvalidateCache(ctx context.Context, org, domain, project, secretName string) {
	for _, secretManagerType := range s.enabledSecretManagerTypes {
		s.injectors[secretManagerType].InvalidateCache(ctx, org, domain, project, secretName)
	}
}

// GetSecretValue returns the value of the secret with the given encoded ID (see GetSecretID), for
// callers that need the value itself rather than a pod that mounts it. Only secret managers that
// read values in this process can serve it; the others are skipped.
func (s *SecretsPodMutator) GetSecretValue(ctx context.Context, secretID string) (*SecretValue, error) {
	var errs []error
	for _, secretManagerType := range s.enabledSecretManagerTypes {
		fetcher, ok := s.injectors[secretManagerType].(SecretFetcher)
		if !ok {
			continue
		}
		value, err := fetcher.GetSecretValue(ctx, secretID)
		if err == nil {
			return value, nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return nil, fmt.Errorf("none of the enabled secret managers %v can read the value of secret [%v]; enable [%v]",
			s.enabledSecretManagerTypes, secretID, config.SecretManagerTypeEmbedded)
	}
	return nil, fmt.Errorf("failed to read secret [%v]: %w", secretID, errors.Join(errs...))
}

func (s *SecretsPodMutator) LabelSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{
			secretUtils.PodLabel: secretUtils.PodLabelValue,
		},
	}
}

func (s *SecretsPodMutator) injectSecret(ctx context.Context, secret *core.Secret, pod *corev1.Pod) (*corev1.Pod, bool /*injected*/, error) {
	logger.Debugf(ctx, "Injecting secret [%v].", secret)
	for _, secretManagerType := range s.enabledSecretManagerTypes {
		injector := s.injectors[secretManagerType]

		mutatedPod, injected, err := injector.Inject(ctx, secret, pod)
		logger.Debugf(
			ctx,
			"injection result with injector type [%v]: injected = [%v], error = [%v].",
			injector.Type(), injected, err)

		if err != nil {
			continue
		}
		if injected {
			return mutatedPod, true, nil
		}
	}

	err := fmt.Errorf("failed to inject secret [%v] using any of the enabled secret managers: %v. Possible reasons: the secret cannot be found or an internal error occurred", secret, s.enabledSecretManagerTypes)
	return pod, false, err
}

// Option customizes NewSecretsMutatorWithOptions.
type Option func(*mutatorOptions)

type mutatorOptions struct {
	limitNamespace string
	secretFetchers []SecretFetcher
}

// WithLimitNamespace confines the embedded secret manager's Secret informer to the namespace task
// pods run in (plus the namespaces it always needs, see secretInformerNamespaces), instead of
// watching Secrets cluster-wide. "" or AllNamespaces means no limit.
func WithLimitNamespace(namespace string) Option {
	return func(o *mutatorOptions) {
		o.limitNamespace = namespace
	}
}

// WithSecretFetchers gives the embedded secret manager additional fetchers, consulted in order
// before the one its configuration selects. A fetcher reports a secret it does not hold with
// ErrCodeSecretNotFound, so the next fetcher (and finally the configured store) is tried; any other
// error fails the lookup. This lets a deployment resolve secrets from its own source (for example a
// control-plane secret service) without copying them into the configured store first.
func WithSecretFetchers(fetchers ...SecretFetcher) Option {
	return func(o *mutatorOptions) {
		o.secretFetchers = append(o.secretFetchers, fetchers...)
	}
}

// NewSecretsMutator creates a new SecretsMutator with all available plugins.
// It is equivalent to NewSecretsMutatorWithOptions with no options.
func NewSecretsMutator(ctx context.Context, cfg *config.Config, podNamespace string, scope promutils.Scope) (*SecretsPodMutator, error) {
	return NewSecretsMutatorWithOptions(ctx, cfg, podNamespace, scope)
}

// NewSecretsMutatorWithOptions creates a new SecretsMutator with all available plugins.
func NewSecretsMutatorWithOptions(
	ctx context.Context, cfg *config.Config, podNamespace string, scope promutils.Scope, opts ...Option,
) (*SecretsPodMutator, error) {
	o := mutatorOptions{}
	for _, opt := range opts {
		opt(&o)
	}

	enabledSecretManagerTypes := []config.SecretManagerType{
		config.SecretManagerTypeGlobal,
	}
	if len(cfg.SecretManagerTypes) != 0 {
		enabledSecretManagerTypes = append(enabledSecretManagerTypes, cfg.SecretManagerTypes...)
	} else {
		enabledSecretManagerTypes = append(enabledSecretManagerTypes, cfg.SecretManagerType) //nolint: staticcheck
	}

	injectors := make(map[config.SecretManagerType]SecretsInjector, len(enabledSecretManagerTypes))
	globalSecretManagerConfig := secretmanager.GetConfig()
	for _, secretManagerType := range enabledSecretManagerTypes {
		injector, err := newSecretsInjector(ctx, secretManagerType, cfg, globalSecretManagerConfig, podNamespace,
			o.limitNamespace, o.secretFetchers, scope.NewSubScope("secret_injector"))
		if err != nil {
			return nil, err
		}
		injectors[secretManagerType] = injector
	}

	return &SecretsPodMutator{
		enabledSecretManagerTypes,
		injectors,
	}, nil
}

// NewSecretsMutatorFromInjectors creates a SecretsPodMutator from pre-built injectors, applied in
// the order of enabledTypes. Useful for tests and for callers that build injectors themselves.
func NewSecretsMutatorFromInjectors(
	enabledTypes []config.SecretManagerType, injectors map[config.SecretManagerType]SecretsInjector,
) *SecretsPodMutator {
	return &SecretsPodMutator{
		enabledSecretManagerTypes: enabledTypes,
		injectors:                 injectors,
	}
}
