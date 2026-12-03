package secret

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// MirroredFromLabel marks a Secret the webhook copied into a task pod's namespace, with the
// namespace the reference secret lives in as its value. The garbage collector only ever deletes
// Secrets carrying this label for its own reference namespace, so another Flyte install's
// secrets in the same cluster are never touched.
const MirroredFromLabel = "flyte.org/mirrored-from"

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

// Collect deletes every copy this install mirrored from referenceNamespace whose same-named
// reference secret no longer exists, and returns how many it deleted. Image pull secrets are
// few, so one unpaged list each is enough.
func (gc *ImagePullSecretGarbageCollector) Collect(ctx context.Context) (int, error) {
	logger := log.FromContext(ctx).WithName("imagepull-secret-gc")

	references := &corev1.SecretList{}
	if err := gc.reader.List(ctx, references, client.InNamespace(gc.referenceNamespace), client.MatchingLabels(ImagePullLabels)); err != nil {
		return 0, err
	}
	live := map[string]struct{}{}
	for i := range references.Items {
		live[references.Items[i].Name] = struct{}{}
	}

	copies := &corev1.SecretList{}
	if err := gc.reader.List(ctx, copies, client.MatchingLabels{MirroredFromLabel: gc.referenceNamespace}); err != nil {
		return 0, err
	}

	deleted := 0
	for i := range copies.Items {
		s := &copies.Items[i]
		if s.Namespace == gc.referenceNamespace {
			continue
		}
		if _, ok := live[s.Name]; ok {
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
