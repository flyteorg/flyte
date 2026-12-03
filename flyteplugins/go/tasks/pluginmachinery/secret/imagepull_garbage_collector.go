package secret

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ImagePullSecretGarbageCollector deletes mirrored image pull secrets whose reference secret is
// gone. The webhook copies a reference secret from referenceNamespace into each task pod's
// namespace (addImagePullSecretToPod); deleting the reference secret does not remove the copies,
// so a revoked pull secret would otherwise stay usable in every task namespace.
// It implements the controller-runtime manager.Runnable interface.
type ImagePullSecretGarbageCollector struct {
	client             client.Client
	reader             client.Reader
	referenceNamespace string
	interval           time.Duration
}

// NewImagePullSecretGarbageCollector returns a collector that sweeps every interval. reader should
// be an uncached reader (mgr.GetAPIReader()) so the manager's cache does not hold every Secret.
func NewImagePullSecretGarbageCollector(c client.Client, reader client.Reader, referenceNamespace string, interval time.Duration) *ImagePullSecretGarbageCollector {
	return &ImagePullSecretGarbageCollector{client: c, reader: reader, referenceNamespace: referenceNamespace, interval: interval}
}

// Start sweeps once, then every interval until the context is cancelled.
func (gc *ImagePullSecretGarbageCollector) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("imagepull-secret-gc")
	logger.Info("starting mirrored image pull secret garbage collector", "interval", gc.interval, "referenceNamespace", gc.referenceNamespace)

	ticker := time.NewTicker(gc.interval)
	defer ticker.Stop()
	for {
		if _, err := gc.Collect(ctx); err != nil {
			logger.Error(err, "mirrored image pull secret collection failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Collect deletes every image pull secret outside referenceNamespace that has no same-named
// reference secret, and returns how many it deleted. Image pull secrets are few, so one unpaged
// list is enough.
func (gc *ImagePullSecretGarbageCollector) Collect(ctx context.Context) (int, error) {
	logger := log.FromContext(ctx).WithName("imagepull-secret-gc")

	secrets := &corev1.SecretList{}
	if err := gc.reader.List(ctx, secrets, client.MatchingLabels(ImagePullLabels)); err != nil {
		return 0, err
	}

	references := map[string]struct{}{}
	for i := range secrets.Items {
		if secrets.Items[i].Namespace == gc.referenceNamespace {
			references[secrets.Items[i].Name] = struct{}{}
		}
	}

	deleted := 0
	for i := range secrets.Items {
		s := &secrets.Items[i]
		if s.Namespace == gc.referenceNamespace {
			continue
		}
		if _, ok := references[s.Name]; ok {
			continue
		}
		if err := gc.client.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to delete mirrored image pull secret", "namespace", s.Namespace, "name", s.Name)
			continue
		}
		logger.Info("deleted mirrored image pull secret without a reference secret", "namespace", s.Namespace, "name", s.Name)
		deleted++
	}
	return deleted, nil
}
