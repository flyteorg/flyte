package actions

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/flyteorg/flyte/v2/actions/config"
	actionsk8s "github.com/flyteorg/flyte/v2/actions/k8s"
	"github.com/flyteorg/flyte/v2/actions/service"
	k8sconfig "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/app"
	"github.com/flyteorg/flyte/v2/flytestdlib/fastcheck"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/namespaceutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/otelutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/serviceclient"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions/actionsconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
)

const otelServiceName = "actions-service"

// Setup registers the ActionsService handler on the SetupContext mux.
// Requires sc.K8sClient, sc.K8sCache and sc.Namespace to be set. Call before
// starting the shared cache so TaskAction indexes can be registered.
func Setup(ctx context.Context, sc *app.SetupContext) error {
	cfg := config.GetConfig()
	sc.AddProfilingServer("actions", cfg.PprofPort)

	otelCfg := otelutils.GetConfig()
	if err := otelutils.RegisterProvidersWithContext(ctx, otelServiceName, otelCfg); err != nil {
		return fmt.Errorf("registering otel providers: %w", err)
	}
	otelInterceptor, err := otelutils.NewConnectInterceptor(
		otelconnect.WithTracerProvider(otelutils.GetTracerProvider(otelServiceName)),
		otelconnect.WithMeterProvider(otelutils.GetMeterProvider(otelServiceName)),
	)
	if err != nil {
		return fmt.Errorf("creating otel interceptor: %w", err)
	}

	if err := actionsk8s.InitScheme(); err != nil {
		return fmt.Errorf("actions: failed to initialize scheme: %w", err)
	}

	if err := actionsk8s.RegisterTaskActionIndexes(ctx, sc.K8sCache); err != nil {
		return err
	}

	runServiceCfg := cfg.RunService
	if sc.BaseURL != "" {
		runServiceCfg.URL = sc.BaseURL
	}
	runHTTPClient, err := serviceclient.NewHTTPClient(ctx, http.DefaultClient, runServiceCfg)
	if err != nil {
		return fmt.Errorf("actions: configure run service client: %w", err)
	}
	runClient := workflowconnect.NewInternalRunServiceClient(runHTTPClient, runServiceCfg.URL, connect.WithInterceptors(otelInterceptor))

	recordedFilter, err := fastcheck.NewOppoBloomFilter(
		cfg.RecordFilterSize,
		"actions_filter",
		otelutils.GetMeterProvider(otelServiceName),
	)
	if err != nil {
		return fmt.Errorf("actions: failed to create RecordAction dedup filter (size=%d): %w", cfg.RecordFilterSize, err)
	}

	nsCfg := namespaceutils.GetConfig()
	actionsClient, err := actionsk8s.NewActionsClient(
		sc.K8sClient,
		sc.K8sCache,
		sc.Namespace,
		cfg.WatchBufferSize,
		cfg.WatchWorkers,
		runClient,
		recordedFilter,
		nsCfg.Template,
		nsCfg.CreateNamespaces,
	)
	if err != nil {
		return fmt.Errorf("actions: failed to create actions client: %w", err)
	}
	// Co-pilot mounts its storage Secret from the task pod's namespace, which the chart
	// creates only in the default namespace.
	actionsClient.MirrorSecrets(k8sconfig.GetK8sPluginConfig().CoPilot.StorageConfigSecretName)
	logger.Infof(ctx, "Actions K8s client initialized")

	if err := actionsClient.RegisterWatchMetrics(otelutils.GetMeterProvider(otelServiceName)); err != nil {
		return fmt.Errorf("actions: register watch metrics: %w", err)
	}
	if err := actionsClient.RegisterRecoveryMetrics(otelutils.GetMeterProvider(otelServiceName)); err != nil {
		return fmt.Errorf("actions: register recovery metrics: %w", err)
	}

	if err := actionsClient.StartWatching(ctx); err != nil {
		return fmt.Errorf("actions: failed to start TaskAction watcher: %w", err)
	}
	sc.AddWorker("actions-watcher", func(ctx context.Context) error {
		<-ctx.Done()
		actionsClient.StopWatching()
		return nil
	})

	actionsSvc := service.NewActionsService(actionsClient)

	path, handler := actionsconnect.NewActionsServiceHandler(actionsSvc, app.ConnectHandlerOptions(otelInterceptor))
	sc.Mux.Handle(path, handler)
	logger.Infof(ctx, "Mounted ActionsService at %s", path)

	return nil
}
