package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	k8sError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
)

const (
	// Labels on a copy of a Flyte-managed Secret, naming the Secret it was copied from. The namespace
	// tells apart Flyte installations in one cluster, whose Secrets can have the same name.
	secretCopySourceNameLabel      = "app.flyte.org/copied-from-name"      // #nosec G101
	secretCopySourceNamespaceLabel = "app.flyte.org/copied-from-namespace" // #nosec G101
)

var errCopyGone = errors.New("the copy was deleted while being updated")

type dryRunKey struct{}

// ContextWithDryRun marks ctx as belonging to a dry-run admission request, which must not write to
// the cluster.
func ContextWithDryRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunKey{}, true)
}

// IsDryRun reports whether ctx was marked by ContextWithDryRun.
func IsDryRun(ctx context.Context) bool {
	dryRun, _ := ctx.Value(dryRunKey{}).(bool)
	return dryRun
}

func secretCopyLabels(source types.NamespacedName) map[string]string {
	return map[string]string{
		secretCopySourceNameLabel:      source.Name,
		secretCopySourceNamespaceLabel: source.Namespace,
	}
}

// EnsureSecretCopy makes the Secret named like source in namespace hold the current value of
// source's dataKeys, or of all of its keys when none are given. It refuses to overwrite a Secret
// that is not a copy of source.
//
// reader must not read from an informer: a replica whose informer lags would overwrite a copy
// with the previous value.
func EnsureSecretCopy(ctx context.Context, reader client.Reader, writer client.Writer, source types.NamespacedName,
	namespace string, dataKeys ...string) error {
	if IsDryRun(ctx) {
		return nil
	}

	// Pods admitted at the same time race to create or update the copy; the loser checks again.
	lostRace := func(err error) bool {
		return k8sError.IsAlreadyExists(err) || k8sError.IsConflict(err) || errors.Is(err, errCopyGone)
	}
	err := retry.OnError(retry.DefaultBackoff, lostRace, func() error {
		stored := &corev1.Secret{}
		if err := reader.Get(ctx, source, stored); err != nil {
			return err
		}
		data := stored.Data
		if len(dataKeys) > 0 {
			data = make(map[string][]byte, len(dataKeys))
			for _, key := range dataKeys {
				value, ok := stored.Data[key]
				if !ok {
					return fmt.Errorf("secret has no key [%s]", key)
				}
				data[key] = value
			}
		}

		secretCopy := &corev1.Secret{}
		err := reader.Get(ctx, types.NamespacedName{Name: source.Name, Namespace: namespace}, secretCopy)
		if k8sError.IsNotFound(err) {
			return writer.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      source.Name,
					Namespace: namespace,
					Labels:    secretCopyLabels(source),
				},
				Type: stored.Type,
				Data: data,
			})
		}
		if err != nil {
			return err
		}

		for label, want := range secretCopyLabels(source) {
			if secretCopy.Labels[label] != want {
				return fmt.Errorf("a secret with this name exists there and is not a copy of it")
			}
		}
		if maps.EqualFunc(secretCopy.Data, data, bytes.Equal) {
			return nil
		}
		secretCopy.Data = data
		if err := writer.Update(ctx, secretCopy); k8sError.IsNotFound(err) {
			return errCopyGone
		} else if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to copy secret [%s] to namespace [%s]: %w", source, namespace, err)
	}
	return nil
}

func CollectSecretCopies(ctx context.Context, reader client.Reader, writer client.Writer,
	inUse func(ctx context.Context, namespace string) (bool, error)) error {
	isCopy, err := labels.NewRequirement(secretCopySourceNamespaceLabel, selection.Exists, nil)
	if err != nil {
		return err
	}
	copies := &metav1.PartialObjectMetadataList{}
	copies.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	err = reader.List(ctx, copies, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*isCopy)})
	if k8sError.IsForbidden(err) {
		logger.Warnf(ctx, "Not allowed to look for secret copies in other namespaces: %v", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to list secret copies: %w", err)
	}

	byNamespace := map[string][]types.NamespacedName{}
	for idx := range copies.Items {
		key := client.ObjectKeyFromObject(&copies.Items[idx])
		byNamespace[key.Namespace] = append(byNamespace[key.Namespace], key)
	}

	var errs []error
	for namespace, keys := range byNamespace {
		if err := collectNamespaceSecretCopies(ctx, reader, writer, namespace, keys, inUse); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func collectNamespaceSecretCopies(ctx context.Context, reader client.Reader, writer client.Writer, namespace string,
	keys []types.NamespacedName, inUse func(ctx context.Context, namespace string) (bool, error)) error {
	if used, err := inUse(ctx, namespace); err != nil || used {
		return err
	}

	var deleted []*corev1.Secret
	for _, key := range keys {
		secretCopy := &corev1.Secret{}
		if err := reader.Get(ctx, key, secretCopy); err != nil {
			if k8sError.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to read secret copy [%s]: %w", key, err)
		}
		uid, version := secretCopy.UID, secretCopy.ResourceVersion
		err := writer.Delete(ctx, secretCopy, client.Preconditions{UID: &uid, ResourceVersion: &version})
		if k8sError.IsNotFound(err) || k8sError.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to delete secret copy [%s]: %w", key, err)
		}
		deleted = append(deleted, secretCopy)
	}
	if len(deleted) == 0 {
		return nil
	}

	used, err := inUse(ctx, namespace)
	if err != nil || !used {
		return err
	}
	var errs []error
	for _, secretCopy := range deleted {
		source := types.NamespacedName{
			Name:      secretCopy.Labels[secretCopySourceNameLabel],
			Namespace: secretCopy.Labels[secretCopySourceNamespaceLabel],
		}
		dataKeys := slices.Sorted(maps.Keys(secretCopy.Data))
		if err := EnsureSecretCopy(ctx, reader, writer, source, namespace, dataKeys...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeleteSecretCopies deletes every copy of source that Reference mode made in other namespaces.
func DeleteSecretCopies(ctx context.Context, k8sClient client.Client, source types.NamespacedName) error {
	// Only the names are needed, so leave the secret values on the API server.
	copies := &metav1.PartialObjectMetadataList{}
	copies.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	err := k8sClient.List(ctx, copies, client.MatchingLabels(secretCopyLabels(source)))
	if k8sError.IsForbidden(err) {
		// Without access to other namespaces there is nothing to clean up, unless the webhook runs
		// with wider permissions than this client.
		logger.Warnf(ctx, "Not allowed to look for copies of secret [%s] in other namespaces: %v", source, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to list copies of secret [%s]: %w", source, err)
	}

	for idx := range copies.Items {
		secretCopy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: copies.Items[idx].Name, Namespace: copies.Items[idx].Namespace,
		}}
		if err := client.IgnoreNotFound(k8sClient.Delete(ctx, secretCopy)); err != nil {
			return fmt.Errorf("failed to delete the copy of secret [%s] in namespace [%s]: %w", source, secretCopy.Namespace, err)
		}
	}
	return nil
}
