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
)

func TestImagePullSecretGarbageCollector(t *testing.T) {
	ctx := context.Background()
	imagePull := func(namespace, name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: ImagePullLabels}}
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		imagePull("flyte", "ips-live"),
		imagePull("proj-a", "ips-live"), // copy whose reference still exists
		imagePull("proj-b", "ips-live"),
		imagePull("proj-b", "ips-gone"), // copy whose reference was deleted
		// Same name as a dangling copy, but not an image pull secret.
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "proj-c", Name: "ips-gone"}},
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
	assert.True(t, exists("flyte", "ips-live"), "reference secrets are never touched")
	assert.True(t, exists("proj-a", "ips-live"), "a copy with a live reference stays")
	assert.True(t, exists("proj-b", "ips-live"))
	assert.False(t, exists("proj-b", "ips-gone"), "a copy without a reference is deleted")
	assert.True(t, exists("proj-c", "ips-gone"), "secrets without the image pull labels are not touched")
}
