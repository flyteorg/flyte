package internal

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	stdlibapp "github.com/flyteorg/flyte/v2/flytestdlib/app"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/otelutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/sentryutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/serviceclient"

	appconfig "github.com/flyteorg/flyte/v2/app/internal/config"
	appk8s "github.com/flyteorg/flyte/v2/app/internal/k8s"
	"github.com/flyteorg/flyte/v2/app/internal/service"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app/appconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings/settingsconnect"
)

const otelServiceName = "internal-app-service"
const (
	activeAppsGauge          = "flyte.active_apps"
	activeAppsGaugesInterval = time.Minute
)

// Setup registers the InternalAppService handler on the SetupContext mux.
// It is mounted at /internal<path> to avoid collision with the control plane
// AppService, which shares the same proto service definition.
// runServiceCfg points at the runs service, which serves SettingsService.
func Setup(
	ctx context.Context,
	sc *stdlibapp.SetupContext,
	cfg *appconfig.InternalAppConfig,
	runServiceCfg serviceclient.ServiceConfig,
) error {
	if !cfg.Enabled {
		logger.Infof(ctx, "InternalAppService disabled (apps.enabled=false), skipping setup")
		return nil
	}

	if err := stdlibapp.InitAppScheme(); err != nil {
		return fmt.Errorf("internalapp: failed to register Knative scheme: %w", err)
	}

	appK8sClient := appk8s.NewAppK8sClient(sc.K8sClient, sc.K8sCache, sc.Namespace, cfg)

	if err := appK8sClient.StartWatching(ctx); err != nil {
		return fmt.Errorf("internalapp: failed to start KService watcher: %w", err)
	}
	sc.AddWorker("app-kservice-watcher", func(ctx context.Context) error {
		<-ctx.Done()
		appK8sClient.StopWatching()
		return nil
	})

	// app.Setup initializes Sentry; it runs after this
	if !sentryutils.Disabled() {
		sc.AddWorker("app-sentry-active-gauges", func(ctx context.Context) error {
			return sentryutils.SampleGauges(ctx, activeAppsGaugesInterval, func(ctx context.Context) (map[string]float64, error) {
				n, err := appK8sClient.CountActiveApps(ctx)
				if err != nil {
					return nil, err
				}
				return map[string]float64{
					activeAppsGauge: float64(n),
				}, nil
			})
		})
	}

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

	// The configured URL wins over BaseURL here. In a standalone app component, BaseURL
	// is the app service itself, which does not serve SettingsService.
	if runServiceCfg.URL == "" {
		runServiceCfg.URL = sc.BaseURL
	}
	runHTTPClient, err := serviceclient.NewHTTPClient(ctx, http.DefaultClient, runServiceCfg)
	if err != nil {
		return fmt.Errorf("internalapp: configure runs service client: %w", err)
	}
	settingsClient := settingsconnect.NewSettingsServiceClient(
		runHTTPClient,
		runServiceCfg.URL,
		connect.WithInterceptors(otelInterceptor),
	)
	internalAppSvc := service.NewInternalAppService(appK8sClient, settingsClient)

	path, handler := appconnect.NewAppServiceHandler(internalAppSvc, stdlibapp.ConnectHandlerOptions(otelInterceptor))
	sc.Mux.Handle("/internal"+path, http.StripPrefix("/internal", handler))
	logger.Infof(ctx, "Mounted InternalAppService at /internal%s", path)

	if sc.K8sConfig != nil {
		streamer, err := service.NewK8sAppLogStreamer(sc.K8sConfig, sc.Namespace)
		if err != nil {
			return fmt.Errorf("internalapp: failed to create log streamer: %w", err)
		}
		logsSvc := service.NewInternalAppLogsService(appK8sClient, streamer)
		logsPath, logsHandler := appconnect.NewAppLogsServiceHandler(logsSvc, stdlibapp.ConnectHandlerOptions(otelInterceptor))
		sc.Mux.Handle("/internal"+logsPath, http.StripPrefix("/internal", logsHandler))
		logger.Infof(ctx, "Mounted InternalAppLogsService at /internal%s", logsPath)
	} else {
		logger.Warnf(ctx, "K8sConfig not set, skipping InternalAppLogsService setup")
	}

	return nil
}
