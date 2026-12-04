package entrypoints

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/flytestdlib/config"
)

func TestMain(m *testing.M) {
	// root.go's init() parses flag.CommandLine before the test binary does, which leaves the go test flags
	// (-test.run, -test.coverprofile, ...) unparsed. Parse them here.
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}

	os.Exit(m.Run())
}

func TestIsOneShotCommand(t *testing.T) {
	for args, expected := range map[string]bool{
		"migrate run":           true,
		"migrate rollback":      true,
		"migrate seed-projects": true,
		"clusterresource sync":  true,
		"secret init":           true,
		"secret create":         true,
		"serve":                 false,
		"clusterresource run":   false,
	} {
		t.Run(args, func(t *testing.T) {
			cmd, _, err := RootCmd.Find(strings.Split(args, " "))
			require.NoError(t, err)
			require.Equal(t, args, strings.TrimPrefix(cmd.CommandPath(), RootCmd.Name()+" "))
			assert.Equal(t, expected, isOneShotCommand(cmd))
		})
	}
}

func TestPersistentPreRunE_LoadsConfig(t *testing.T) {
	origCfgFile, origAccessor, origNew := cfgFile, configAccessor, newConfigAccessor
	t.Cleanup(func() { cfgFile, configAccessor, newConfigAccessor = origCfgFile, origAccessor, origNew })

	var opts config.Options
	newConfigAccessor = func(o config.Options) config.Accessor {
		opts = o
		return origNew(o)
	}

	cfgFile = filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("logger:\n  level: 5\n"), 0600))

	for args, watch := range map[string]bool{"migrate run": false, "serve": true} {
		t.Run(args, func(t *testing.T) {
			cmd, _, err := RootCmd.Find(strings.Split(args, " "))
			require.NoError(t, err)
			require.NoError(t, RootCmd.PersistentPreRunE(cmd, nil))
			assert.Equal(t, !watch, opts.DisableConfigWatch)
			assert.Equal(t, []string{cfgFile}, configAccessor.ConfigFilesUsed())
		})
	}
}
