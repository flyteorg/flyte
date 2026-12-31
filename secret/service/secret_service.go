package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/executor/pkg/webhook"
	flytesecret "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/serviceclient"
	commonpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	secretpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/secret"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/secret/secretconnect"
	"github.com/flyteorg/flyte/v2/secret/config"
)

const (
	managedSecretLabelKey   = "app.flyte.org/managed"
	managedSecretLabelValue = "true"
	projectLabelKey         = "app.flyte.org/project"
	domainLabelKey          = "app.flyte.org/domain"

	// secretTypeLabelKey records SECRET_TYPE_IMAGE_PULL_SECRET on the managed Secret so Get/List
	// can report the type and Update knows to maintain the companion image pull Secret.
	secretTypeLabelKey       = "app.flyte.org/secret-type"
	imagePullSecretTypeLabel = "image-pull"

	// cacheInvalidationTimeout bounds the best-effort call to the webhook's invalidation
	// endpoint so a wedged webhook can't stall secret writes.
	cacheInvalidationTimeout = 5 * time.Second

	// rollbackTimeout bounds the cleanup of a half-created secret, which runs detached from the
	// request context so a cancelled request still gets rolled back.
	rollbackTimeout = 10 * time.Second

	// defaultCacheInvalidationPort is used when webhookURL names no port. Must match
	// the webhook's cacheInvalidationPort.
	defaultCacheInvalidationPort = "9444"

	// schemeSeparator and defaultWebhookScheme fill in a scheme when webhookURL omits one.
	schemeSeparator      = "://"
	defaultWebhookScheme = "http" + schemeSeparator

	staleWarning = "the old value may be served until the webhook cache TTL expires"

	// defaultOrganization is a placeholder org used in the encoded secret ID
	// because Flyte OSS v2 has no organization concept. It must match the
	// organization label stamped on task pods by the executor.
	defaultOrganization = flytesecret.DefaultOrganization
)

// Ensure SecretService implements SecretServiceHandler at compile time.
var _ secretconnect.SecretServiceHandler = (*SecretService)(nil)

// SecretService implements the SecretService gRPC API.
type SecretService struct {
	k8sClient client.Client

	// webhookURL is the base URL of the pod webhook's cache invalidation server — its 9444
	// port, not the 9443 admission port. Empty disables invalidation, in which case writes
	// take effect after the webhook's TTL.
	webhookURL string
	httpClient *http.Client
}

// NewSecretService creates a new SecretService. webhookURL is the base URL of the pod
// webhook's cache invalidation server; pass "" to disable cache invalidation.
func NewSecretService(k8sClient client.Client, webhookURL string) *SecretService {
	return &SecretService{
		k8sClient:  k8sClient,
		webhookURL: webhookURL,
		httpClient: &http.Client{Timeout: cacheInvalidationTimeout},
	}
}

// NewSecretServiceWithConfig creates a SecretService with an optionally
// authenticated webhook cache-invalidation client. An empty URL disables
// invalidation.
func NewSecretServiceWithConfig(ctx context.Context, k8sClient client.Client, webhookCfg serviceclient.ServiceConfig) (*SecretService, error) {
	if webhookCfg.URL == "" {
		return NewSecretService(k8sClient, ""), nil
	}
	httpClient, err := serviceclient.NewHTTPClient(ctx, &http.Client{Timeout: cacheInvalidationTimeout}, webhookCfg)
	if err != nil {
		return nil, err
	}
	return &SecretService{
		k8sClient:  k8sClient,
		webhookURL: webhookCfg.URL,
		httpClient: httpClient,
	}, nil
}

// invalidateWebhookSecretCache asks the pod webhook to drop any cached value for id.
func (s *SecretService) invalidateWebhookSecretCache(ctx context.Context, id *secretpb.SecretIdentifier) {
	if s.webhookURL == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheInvalidationTimeout)
	defer cancel()

	body, err := json.Marshal(webhook.InvalidateRequest{
		Org:     defaultOrganization,
		Domain:  id.GetDomain(),
		Project: id.GetProject(),
		Name:    id.GetName(),
	})
	if err != nil {
		logger.Warnf(ctx, "failed to encode cache invalidation request for %v: %v", id.GetName(), err)
		return
	}

	targets, err := s.invalidationTargets(ctx)
	if err != nil {
		logger.Warnf(ctx, "failed to resolve webhook cache invalidation targets for %v: %v; %s", id.GetName(), err, staleWarning)
		return
	}

	failed := 0
	for _, target := range targets {
		if err := s.postInvalidation(ctx, target, body); err != nil {
			failed++
			logger.Warnf(ctx, "failed to invalidate secret cache for %v on %s: %v", id.GetName(), target, err)
		}
	}

	if failed > 0 {
		logger.Warnf(ctx, "secret cache invalidation for %v failed on %d/%d webhook pod(s); %s", id.GetName(), failed, len(targets), staleWarning)
		return
	}

	logger.Debugf(ctx, "invalidated webhook secret cache for %v across %d pod(s)", id.GetName(), len(targets))
}

// invalidationTargets resolves the configured host to one URL per webhook pod.
//
// Resolution rather than a single request is what makes this correct against a headless Service.
func (s *SecretService) invalidationTargets(ctx context.Context) ([]string, error) {
	raw := strings.TrimSuffix(s.webhookURL, "/")
	if !strings.Contains(raw, schemeSeparator) {
		raw = defaultWebhookScheme + raw
	}

	base, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing %q: %w", s.webhookURL, err)
	}

	host := base.Hostname()
	if host == "" {
		return nil, fmt.Errorf("no host in %q", s.webhookURL)
	}
	port := base.Port()
	if port == "" {
		port = defaultCacheInvalidationPort
	}

	// LookupHost passes IP literals straight through, so an explicitly configured address works.
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no webhook pods resolved for %q", host)
	}

	targets := make([]string, 0, len(ips))
	for _, ip := range ips {
		targets = append(targets, (&url.URL{
			Scheme: base.Scheme,
			Host:   net.JoinHostPort(ip, port),
			Path:   webhook.InvalidateSecretPath,
		}).String())
	}
	return targets, nil
}

func (s *SecretService) postInvalidation(ctx context.Context, target string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() // nolint: errcheck

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("returned %s", resp.Status)
	}
	return nil
}

// validateScope enforces the valid scope combinations supported by the secret
// fetcher: global, domain-only, or domain+project. Project is only valid when
// a domain is also set.
func validateScope(domain, project string) error {
	if domain == "" && project != "" {
		return fmt.Errorf("project-scoped secrets must also specify a domain, got project=%q domain=%q", project, domain)
	}
	return nil
}

// getK8sSecretName returns the encoded secret ID (used as the data key inside
// the Kubernetes Secret and as input to EncodeK8sSecretName) and the k8s-safe
// hashed resource name. The encoding matches what the secret fetcher looks up
// when a task pod is admitted.
func getK8sSecretName(_ context.Context, id *secretpb.SecretIdentifier) (string, string, error) {
	if err := validateScope(id.GetDomain(), id.GetProject()); err != nil {
		return "", "", err
	}
	encoded := flytesecret.EncodeSecretName(defaultOrganization, id.GetDomain(), id.GetProject(), id.GetName())
	return encoded, flytesecret.EncodeK8sSecretName(encoded), nil
}

// secretNamespace returns the single namespace used for all flyte-managed secrets.
func secretNamespace() string {
	return config.GetConfig().Kubernetes.Namespace
}

func (s *SecretService) CreateSecret(ctx context.Context, req *connect.Request[secretpb.CreateSecretRequest]) (*connect.Response[secretpb.CreateSecretResponse], error) {
	logger.Debugf(ctx, "SecretService.CreateSecret called for %v", req.Msg.GetId().GetName())

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	encodedName, k8sSecretName, err := getK8sSecretName(ctx, req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	logger.Debugf(ctx, "encoded secret name %v, k8s secret name %v", encodedName, k8sSecretName)

	k8sSecret, err := buildK8sSecret(encodedName, k8sSecretName, secretNamespace(), req.Msg.GetId(), req.Msg.GetSecretSpec())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	isImagePull := req.Msg.GetSecretSpec().GetType() == secretpb.SecretType_SECRET_TYPE_IMAGE_PULL_SECRET
	if isImagePull {
		if err := validateImagePullSpec(req.Msg.GetId(), req.Msg.GetSecretSpec()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	if err := s.k8sClient.Create(ctx, k8sSecret); err != nil {
		if k8sErrors.IsAlreadyExists(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, err)
		}
		logger.Errorf(ctx, "failed to create secret %v: %v", encodedName, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	if isImagePull {
		if err := s.syncImagePullSecret(ctx, req.Msg.GetId(), client.ObjectKeyFromObject(k8sSecret), encodedName); err != nil {
			logger.Errorf(ctx, "failed to write image pull secret for %v: %v", req.Msg.GetId().GetName(), err)
			// Roll back so the secret is not left half-created and a retry does not hit AlreadyExists.
			// The request context may already be cancelled (that can be why the write failed).
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			// Only delete the version this call created: if another caller has since updated or
			// recreated the secret, that write is theirs to keep.
			created := client.Preconditions{UID: &k8sSecret.UID, ResourceVersion: &k8sSecret.ResourceVersion}
			if delErr := s.k8sClient.Delete(rollbackCtx, k8sSecret, created); delErr != nil && !k8sErrors.IsNotFound(delErr) {
				logger.Errorf(ctx, "failed to roll back secret %v: %v", encodedName, delErr)
			}
			// A pod admitted in the meantime may have made the webhook cache the rolled-back value.
			s.invalidateWebhookSecretCache(ctx, req.Msg.GetId())
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}

	s.invalidateWebhookSecretCache(ctx, req.Msg.GetId())

	return connect.NewResponse(&secretpb.CreateSecretResponse{}), nil
}

// imagePullSecretComponents names the image pull Secret the way the pod webhook derives it from
// task pod labels, so the webhook finds it in its reference namespace and attaches it to the pod.
func imagePullSecretComponents(id *secretpb.SecretIdentifier) flytesecret.SecretNameComponents {
	return flytesecret.SecretNameComponents{
		Org:     defaultOrganization,
		Domain:  id.GetDomain(),
		Project: id.GetProject(),
		Name:    id.GetName(),
	}
}

func specValueBytes(spec *secretpb.SecretSpec) ([]byte, error) {
	switch v := spec.GetValue().(type) {
	case *secretpb.SecretSpec_StringValue:
		return []byte(v.StringValue), nil
	case *secretpb.SecretSpec_BinaryValue:
		return v.BinaryValue, nil
	default:
		return nil, fmt.Errorf("string or binary value expected, got %T", v)
	}
}

// validateImagePullSpec rejects image pull secret values that are not a dockerconfigjson document.
func validateImagePullSpec(id *secretpb.SecretIdentifier, spec *secretpb.SecretSpec) error {
	value, err := specValueBytes(spec)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(value, &doc); err != nil || doc == nil {
		return fmt.Errorf("image pull secret %q must be a dockerconfigjson document", id.GetName())
	}
	return nil
}

// buildImagePullK8sSecret builds the kubernetes.io/dockerconfigjson Secret the pod webhook mirrors
// into task namespaces and adds to pod.spec.imagePullSecrets. The managed Secret owns it, so
// Kubernetes garbage-collects it once that exact Secret (by UID) is gone. Nothing deletes it by
// name, which could remove the image pull Secret of a secret recreated in the meantime.
func buildImagePullK8sSecret(managed *corev1.Secret, id *secretpb.SecretIdentifier, value []byte) *corev1.Secret {
	components := imagePullSecretComponents(id)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      flytesecret.ToImagePullK8sName(components),
			Namespace: managed.GetNamespace(),
			Labels:    flytesecret.ToImagePullK8sLabels(components),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Kind:       "Secret",
				Name:       managed.GetName(),
				UID:        managed.GetUID(),
			}},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: value},
	}
}

func managedSecretValue(k8sSecret *corev1.Secret, encodedName string) ([]byte, bool) {
	if value, ok := k8sSecret.Data[encodedName]; ok {
		return value, true
	}
	if value, ok := k8sSecret.StringData[encodedName]; ok {
		return []byte(value), true
	}
	return nil, false
}

// syncImagePullSecret makes the companion image pull Secret match the managed Secret's current value.
// It copies from the managed Secret, not from the request, and re-checks the managed Secret after
// writing: if a concurrent rotation changed or replaced it meanwhile, the copy is redone, so the
// companion always ends on the value that won the managed write.
func (s *SecretService) syncImagePullSecret(ctx context.Context, id *secretpb.SecretIdentifier, managedKey client.ObjectKey, encodedName string) error {
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return k8sErrors.IsConflict(err) || k8sErrors.IsAlreadyExists(err)
	}, func() error {
		managed := &corev1.Secret{}
		if err := s.k8sClient.Get(ctx, managedKey, managed); err != nil {
			return err
		}
		if !isImagePullK8sSecret(managed) {
			return fmt.Errorf("secret %v was replaced by one that is not an image pull secret", managedKey.Name)
		}
		value, ok := managedSecretValue(managed, encodedName)
		if !ok {
			return fmt.Errorf("secret %v has no value for key %v", managedKey.Name, encodedName)
		}
		if err := s.upsertImagePullSecret(ctx, buildImagePullK8sSecret(managed, id, value)); err != nil {
			return err
		}
		latest := &corev1.Secret{}
		if err := s.k8sClient.Get(ctx, managedKey, latest); err != nil {
			return err
		}
		if latest.GetUID() != managed.GetUID() || latest.GetResourceVersion() != managed.GetResourceVersion() {
			return k8sErrors.NewConflict(corev1.Resource("secrets"), managedKey.Name,
				fmt.Errorf("secret changed while its image pull secret was being written"))
		}
		return nil
	})
}

// upsertImagePullSecret creates desired, or overwrites a Secret left behind under the same name.
func (s *SecretService) upsertImagePullSecret(ctx context.Context, desired *corev1.Secret) error {
	existing := &corev1.Secret{}
	err := s.k8sClient.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if k8sErrors.IsNotFound(err) {
		return s.k8sClient.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if existing.Type != desired.Type {
		// Secret type is immutable, so replace the Secret instead of updating it.
		// Only the version read above: a concurrent call may already have replaced it.
		observed := client.Preconditions{UID: &existing.UID, ResourceVersion: &existing.ResourceVersion}
		if err := s.k8sClient.Delete(ctx, existing, observed); err != nil && !k8sErrors.IsNotFound(err) {
			return err
		}
		return s.k8sClient.Create(ctx, desired)
	}
	existing.Labels = desired.Labels
	existing.OwnerReferences = desired.OwnerReferences
	existing.Data = desired.Data
	existing.StringData = nil
	return s.k8sClient.Update(ctx, existing)
}

func isImagePullK8sSecret(k8sSecret *corev1.Secret) bool {
	return k8sSecret.GetLabels()[secretTypeLabelKey] == imagePullSecretTypeLabel
}

func secretTypeOf(k8sSecret *corev1.Secret) secretpb.SecretType {
	if isImagePullK8sSecret(k8sSecret) {
		return secretpb.SecretType_SECRET_TYPE_IMAGE_PULL_SECRET
	}
	return secretpb.SecretType_SECRET_TYPE_GENERIC
}

func (s *SecretService) UpdateSecret(ctx context.Context, req *connect.Request[secretpb.UpdateSecretRequest]) (*connect.Response[secretpb.UpdateSecretResponse], error) {
	logger.Debugf(ctx, "SecretService.UpdateSecret called for %v", req.Msg.GetId().GetName())

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	encodedName, k8sSecretName, err := getK8sSecretName(ctx, req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	logger.Debugf(ctx, "encoded secret name %v, k8s secret name %v", encodedName, k8sSecretName)

	// Get the existing secret first to obtain the ResourceVersion required by controller-runtime Update.
	existing := &corev1.Secret{}
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Name: k8sSecretName, Namespace: secretNamespace()}, existing); err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("secret %v not found", req.Msg.GetId().GetName()))
		}
		logger.Errorf(ctx, "failed to get secret %v: %v", encodedName, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	isImagePull := isImagePullK8sSecret(existing)
	if isImagePull {
		if err := validateImagePullSpec(req.Msg.GetId(), req.Msg.GetSecretSpec()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	switch v := req.Msg.GetSecretSpec().GetValue().(type) {
	case *secretpb.SecretSpec_StringValue:
		existing.StringData = map[string]string{encodedName: v.StringValue}
		existing.Data = nil
	case *secretpb.SecretSpec_BinaryValue:
		existing.Data = map[string][]byte{encodedName: v.BinaryValue}
		existing.StringData = nil
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("string or binary value expected, got %T", v))
	}

	if err := s.k8sClient.Update(ctx, existing); err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("secret %v not found", req.Msg.GetId().GetName()))
		}
		logger.Errorf(ctx, "failed to update secret %v: %v", encodedName, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	if isImagePull {
		if err := s.syncImagePullSecret(ctx, req.Msg.GetId(), client.ObjectKeyFromObject(existing), encodedName); err != nil {
			logger.Errorf(ctx, "failed to write image pull secret for %v: %v", req.Msg.GetId().GetName(), err)
			// The new value is already committed to the managed Secret, so drop cached copies of the
			// old one; a retried UpdateSecret brings the image pull Secret back in line.
			s.invalidateWebhookSecretCache(ctx, req.Msg.GetId())
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}

	s.invalidateWebhookSecretCache(ctx, req.Msg.GetId())

	return connect.NewResponse(&secretpb.UpdateSecretResponse{}), nil
}

func (s *SecretService) GetSecret(ctx context.Context, req *connect.Request[secretpb.GetSecretRequest]) (*connect.Response[secretpb.GetSecretResponse], error) {
	logger.Infof(ctx, "SecretService.GetSecret called for %v", req.Msg.GetId().GetName())

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	encodedName, k8sSecretName, err := getK8sSecretName(ctx, req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	logger.Debugf(ctx, "encoded secret name %v, k8s secret name %v", encodedName, k8sSecretName)

	k8sSecret := &corev1.Secret{}
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Name: k8sSecretName, Namespace: secretNamespace()}, k8sSecret); err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("secret %v not found", req.Msg.GetId().GetName()))
		}
		logger.Errorf(ctx, "failed to get secret %v: %v", encodedName, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&secretpb.GetSecretResponse{
		Secret: &secretpb.Secret{
			Id: req.Msg.GetId(),
			SecretMetadata: &secretpb.SecretMetadata{
				CreatedTime:  timestamppb.New(k8sSecret.GetCreationTimestamp().Time),
				SecretStatus: fullyPresentStatus(),
				Type:         secretTypeOf(k8sSecret),
			},
		},
	}), nil
}

func (s *SecretService) DeleteSecret(ctx context.Context, req *connect.Request[secretpb.DeleteSecretRequest]) (*connect.Response[secretpb.DeleteSecretResponse], error) {
	logger.Debugf(ctx, "SecretService.DeleteSecret called for %v", req.Msg.GetId().GetName())

	if err := req.Msg.Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	encodedName, k8sSecretName, err := getK8sSecretName(ctx, req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	logger.Debugf(ctx, "encoded secret name %v, k8s secret name %v", encodedName, k8sSecretName)

	k8sSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      k8sSecretName,
			Namespace: secretNamespace(),
		},
	}

	// If the Secret is already gone
	// (deleted out-of-band) this returns NotFound, but the webhook may still be serving the
	// old value from cache — leaving a secret the user believes is deleted injected into pods
	// for up to the cache TTL. Deferred so the NotFound and error paths are covered too.
	defer s.invalidateWebhookSecretCache(ctx, req.Msg.GetId())

	if err := s.k8sClient.Delete(ctx, k8sSecret); err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("secret %v not found", req.Msg.GetId().GetName()))
		}
		logger.Errorf(ctx, "failed to delete secret %v: %v", encodedName, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	logger.Debugf(ctx, "deleted k8s secret %v", k8sSecretName)

	return connect.NewResponse(&secretpb.DeleteSecretResponse{}), nil
}

func (s *SecretService) ListSecrets(ctx context.Context, req *connect.Request[secretpb.ListSecretsRequest]) (*connect.Response[secretpb.ListSecretsResponse], error) {
	logger.Debugf(ctx, "SecretService.ListSecrets called")

	reqProject := req.Msg.GetProject()
	reqDomain := req.Msg.GetDomain()
	if err := validateScope(reqDomain, reqProject); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	matchLabels := client.MatchingLabels{managedSecretLabelKey: managedSecretLabelValue}
	if reqDomain != "" {
		matchLabels[domainLabelKey] = reqDomain
	}
	if reqProject != "" {
		matchLabels[projectLabelKey] = reqProject
	}

	k8sSecretList := &corev1.SecretList{}
	listOpts := []client.ListOption{
		client.InNamespace(secretNamespace()),
		client.Limit(int64(req.Msg.GetLimit())),
		client.Continue(req.Msg.GetToken()),
		matchLabels,
	}

	if err := s.k8sClient.List(ctx, k8sSecretList, listOpts...); err != nil {
		logger.Errorf(ctx, "failed to list secrets: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	rawSecrets := make([]*secretpb.Secret, 0, len(k8sSecretList.Items))
	for _, k8sSecret := range k8sSecretList.Items {
		if len(k8sSecret.Data) != 1 {
			logger.Errorf(ctx, "unexpected number of keys in secret %v: %d", k8sSecret.Name, len(k8sSecret.Data))
			continue
		}
		var encodedKey string
		for key := range k8sSecret.Data {
			encodedKey = key
			break
		}
		components, err := flytesecret.DecodeSecretName(encodedKey)
		if err != nil {
			logger.Errorf(ctx, "failed to decode secret key %q in %v: %v", encodedKey, k8sSecret.Name, err)
			continue
		}
		rawSecrets = append(rawSecrets, &secretpb.Secret{
			Id: &secretpb.SecretIdentifier{
				Project: components.Project,
				Domain:  components.Domain,
				Name:    components.Name,
			},
			SecretMetadata: &secretpb.SecretMetadata{
				CreatedTime:  timestamppb.New(k8sSecret.GetCreationTimestamp().Time),
				SecretStatus: fullyPresentStatus(),
				Type:         secretTypeOf(&k8sSecret),
			},
		})
	}

	return connect.NewResponse(&secretpb.ListSecretsResponse{
		Secrets: rawSecrets,
		Token:   k8sSecretList.Continue,
	}), nil
}

// fullyPresentStatus returns a SecretStatus indicating the secret is present in this single cluster.
func fullyPresentStatus() *secretpb.SecretStatus {
	cfg := config.GetConfig()
	return &secretpb.SecretStatus{
		OverallStatus: secretpb.OverallStatus_FULLY_PRESENT,
		ClusterStatus: []*secretpb.ClusterSecretStatus{
			{
				Cluster: &commonpb.ClusterIdentifier{
					Name: cfg.Kubernetes.ClusterName,
				},
				PresenceStatus: secretpb.SecretPresenceStatus_PRESENT,
			},
		},
	}
}

// buildK8sSecret constructs a Kubernetes Secret object. The encoded secret ID
// (full org/domain/project/name form produced by flytesecret.EncodeSecretName)
// is used as the data map key so the fetcher can read it back by the same key.
func buildK8sSecret(encodedName, k8sSecretName, namespace string, id *secretpb.SecretIdentifier, spec *secretpb.SecretSpec) (*corev1.Secret, error) {
	labels := map[string]string{
		managedSecretLabelKey: managedSecretLabelValue,
	}
	if id.GetDomain() != "" {
		labels[domainLabelKey] = id.GetDomain()
	}
	if id.GetProject() != "" {
		labels[projectLabelKey] = id.GetProject()
	}
	if spec.GetType() == secretpb.SecretType_SECRET_TYPE_IMAGE_PULL_SECRET {
		labels[secretTypeLabelKey] = imagePullSecretTypeLabel
	}
	k8sSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      k8sSecretName,
			Namespace: namespace,
			Labels:    labels,
		},
	}

	switch v := spec.GetValue().(type) {
	case *secretpb.SecretSpec_StringValue:
		k8sSecret.StringData = map[string]string{encodedName: v.StringValue}
	case *secretpb.SecretSpec_BinaryValue:
		k8sSecret.Data = map[string][]byte{encodedName: v.BinaryValue}
	default:
		return nil, fmt.Errorf("string or binary value expected, got %T", v)
	}

	return k8sSecret, nil
}
