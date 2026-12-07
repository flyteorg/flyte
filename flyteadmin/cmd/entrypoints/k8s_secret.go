package entrypoints

import (
	"github.com/spf13/cobra"

	"github.com/flyteorg/flyte/flyteadmin/auth"
)

var secretsCmd = &cobra.Command{
	Use:         "secret",
	Aliases:     []string{"secrets"},
	Annotations: map[string]string{oneShotAnnotation: "true"},
}

func init() {
	secretsCmd.AddCommand(auth.GetCreateSecretsCommand())
	secretsCmd.AddCommand(auth.GetInitSecretsCommand())
	RootCmd.AddCommand(secretsCmd)
}
