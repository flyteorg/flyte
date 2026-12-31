package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	stdlibapp "github.com/flyteorg/flyte/v2/flytestdlib/app"
)

func TestSetupApp_RequiresRunServiceURL(t *testing.T) {
	// The default config sets no apps.runService.url.
	err := setupApp(context.Background(), &stdlibapp.SetupContext{})
	require.ErrorContains(t, err, "apps.runService.url is required")
}
