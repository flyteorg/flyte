package k8s

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret"
)

type PluginManagerOption func(*PluginManager)

func WithSecretNamespace(namespace string) PluginManagerOption {
	return func(pm *PluginManager) { pm.secretNamespace = namespace }
}

func (pm *PluginManager) copyCopilotStorageSecret(ctx context.Context, o client.Object) error {
	name := config.GetK8sPluginConfig().CoPilot.StorageConfigSecretName
	if name == "" || pm.secretNamespace == "" || o.GetNamespace() == pm.secretNamespace {
		return nil
	}
	if mounted, err := mountsSecret(o, name); err != nil || !mounted {
		return err
	}

	var reader client.Reader = pm.kubeClient.GetClient()
	if apiReader, ok := pm.kubeClient.(apiReaderProvider); ok {
		reader = apiReader.GetAPIReader()
	}
	return secret.EnsureSecretCopy(
		ctx,
		reader,
		pm.kubeClient.GetClient(),
		k8stypes.NamespacedName{Name: name, Namespace: pm.secretNamespace},
		o.GetNamespace(),
		nil,
	)
}

func mountsSecret(o client.Object, name string) (bool, error) {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return false, fmt.Errorf("failed to inspect %T for Secret volumes: %w", o, err)
	}
	return volumesMountSecret(obj, name), nil
}

func volumesMountSecret(node interface{}, name string) bool {
	switch n := node.(type) {
	case map[string]interface{}:
		if volumes, ok := n["volumes"].([]interface{}); ok {
			for _, volume := range volumes {
				if volumeMountsSecret(volume, name) {
					return true
				}
			}
		}
		for _, child := range n {
			if volumesMountSecret(child, name) {
				return true
			}
		}
	case []interface{}:
		for _, child := range n {
			if volumesMountSecret(child, name) {
				return true
			}
		}
	}
	return false
}

func volumeMountsSecret(volume interface{}, name string) bool {
	v, ok := volume.(map[string]interface{})
	if !ok {
		return false
	}
	if s, ok := v["secret"].(map[string]interface{}); ok && s["secretName"] == name {
		return true
	}
	projected, _ := v["projected"].(map[string]interface{})
	sources, _ := projected["sources"].([]interface{})
	for _, source := range sources {
		src, _ := source.(map[string]interface{})
		if s, ok := src["secret"].(map[string]interface{}); ok && s["name"] == name {
			return true
		}
	}
	return false
}
