package webhook

import (
	"context"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret"
	webhookConfig "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/metrics"
)

func newSecretsMutator(ctx context.Context, cfg *webhookConfig.Config, podNamespace, limitNamespace string,
	fetchers []secret.SecretFetcher, scope metrics.Scope) (*secret.SecretsPodMutator, error) {
	return secret.NewSecretsMutatorWithOptions(ctx, cfg, podNamespace, scope,
		secret.WithLimitNamespace(limitNamespace), secret.WithSecretFetchers(fetchers...))
}
