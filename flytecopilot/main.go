package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/flyteorg/flyte/v2/flytecopilot/cmd"
	"github.com/flyteorg/flyte/v2/flytestdlib/otelutils"
)

func main() {
	rootCmd := cmd.NewDataCommand()
	err := rootCmd.Execute()
	// Short transfers can finish before the periodic metric reader exports.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if flushErr := otelutils.FlushMetrics(ctx, rootCmd.Name()); flushErr != nil {
		fmt.Fprintln(os.Stderr, "flush telemetry:", flushErr)
	}
	cancel()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
