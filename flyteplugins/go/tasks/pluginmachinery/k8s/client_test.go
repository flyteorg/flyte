package k8s

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func TestNewKubeClientWithLegacyMapperProvider(t *testing.T) {
	// Expose only the methods available to providers written before Kubernetes 1.38.
	type legacyMapper struct{ meta.RESTMapper }
	gv := schema.GroupVersion{Group: "example.org", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.Add(gv.WithKind("Widget"), meta.RESTScopeNamespace)

	kube, err := NewKubeClient(&rest.Config{Host: "https://localhost"}, Options{
		MapperProvider: func(*rest.Config) (meta.RESTMapper, error) {
			return legacyMapper{mapper}, nil
		},
	})
	require.NoError(t, err)
	kind, err := kube.GetClient().RESTMapper().KindForWithContext(t.Context(), gv.WithResource("widgets"))
	require.NoError(t, err)
	require.Equal(t, gv.WithKind("Widget"), kind)
}
