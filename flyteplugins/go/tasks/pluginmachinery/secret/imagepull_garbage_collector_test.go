package secret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils"
)

func TestImagePullSecretGarbageCollector(t *testing.T) {
	ctx := context.Background()
	reference := func(namespace, name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: ImagePullLabels}}
	}
	mirrored := func(namespace, name, from string) *corev1.Secret {
		s := reference(namespace, name)
		s.Labels = utils.UnionMaps(ImagePullLabels, map[string]string{MirroredFromLabel: from})
		return s
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		reference("flyte", "ips-live"),
		mirrored("proj-a", "ips-live", "flyte"), // copy whose reference still exists
		mirrored("proj-b", "ips-live", "flyte"),
		mirrored("proj-b", "ips-gone", "flyte"), // copy whose reference was deleted
		// Another Flyte install's reference secret and copy: same labels, other namespace.
		reference("flyte-two", "ips-other"),
		mirrored("proj-c", "ips-other-gone", "flyte-two"),
		// A copy made before copies were marked, and a secret without the image pull labels.
		reference("proj-d", "ips-gone"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "proj-e", Name: "ips-gone"}},
	).Build()

	deleted, err := NewImagePullSecretGarbageCollector(k8sClient, k8sClient, "flyte", 0).Collect(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)

	exists := func(namespace, name string) bool {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &corev1.Secret{})
		if apierrors.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	assert.False(t, exists("proj-b", "ips-gone"), "a copy without a reference is deleted")
	assert.True(t, exists("flyte", "ips-live"), "reference secrets are never touched")
	assert.True(t, exists("proj-a", "ips-live"), "a copy with a live reference stays")
	assert.True(t, exists("proj-b", "ips-live"))
	assert.True(t, exists("flyte-two", "ips-other"), "another install's reference secret is not a copy")
	assert.True(t, exists("proj-c", "ips-other-gone"), "another install's copies are its own business")
	assert.True(t, exists("proj-d", "ips-gone"), "an unmarked secret is never deleted")
	assert.True(t, exists("proj-e", "ips-gone"), "secrets without the image pull labels are not touched")
}
