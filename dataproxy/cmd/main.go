package main

import (
	"context"
	"fmt"
	"os"

	"github.com/flyteorg/flyte/v2/dataproxy"
	dataproxyconfig "github.com/flyteorg/flyte/v2/dataproxy/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/app"
	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/metrics"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
)

func main() {
	a := &app.App{
		Name:  "dataproxy-service",
		Short: "Data Proxy Service for Flyte",
		Setup: func(ctx context.Context, sc *app.SetupContext) error {
			cfg := dataproxyconfig.GetConfig()
			sc.Host = cfg.Server.Host
			sc.Port = cfg.Server.Port

			metrics.SetMetricKeys(contextutils.ProjectKey, contextutils.DomainKey, contextutils.WorkflowIDKey, contextutils.TaskIDKey)
			dataStore, err := storage.NewDataStore(storage.GetConfig(), metrics.NewScope("dataproxy:storage"))
			if err != nil {
				return fmt.Errorf("failed to initialize storage: %w", err)
			}
			sc.DataStore = dataStore

			return dataproxy.Setup(ctx, sc)
		},
	}
	if err := a.Run(); err != nil {
		os.Exit(1)
	}
}
