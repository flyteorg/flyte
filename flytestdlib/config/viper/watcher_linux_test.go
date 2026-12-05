//go:build linux

package viper

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/flytestdlib/config"
)

const inotifyHelperEnv = "FLYTESTDLIB_INOTIFY_HELPER"

func countInotifyInstances(t *testing.T) int {
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	count := 0
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == "anon_inode:inotify" {
			count++
		}
	}

	return count
}

// TestInotifyInstancesHelper runs in a child process (see TestAccessor_InotifyInstances) so that watchers created and
// closed asynchronously by other tests can't skew the count. It prints how many inotify instances UpdateConfig added.
func TestInotifyInstancesHelper(t *testing.T) {
	disable := os.Getenv(inotifyHelperEnv)
	if disable == "" {
		t.Skip("only runs as a helper process")
	}

	dir := t.TempDir()
	for i := 0; i < 16; i++ {
		writeConfig(t, filepath.Join(dir, fmt.Sprintf("config-%02d.yaml", i)), "v1")
	}

	before := countInotifyInstances(t)
	a := newAccessor(config.Options{
		SearchPaths:        []string{filepath.Join(dir, "*.yaml")},
		RootSection:        config.NewRootSection(),
		DisableConfigWatch: disable == "true",
	})
	require.NoError(t, a.UpdateConfig(context.Background()))
	require.Len(t, a.ConfigFilesUsed(), 16)
	fmt.Printf("inotify-delta=%d\n", countInotifyInstances(t)-before)
}

func TestAccessor_InotifyInstances(t *testing.T) {
	for disable, expected := range map[string]int{"false": 1, "true": 0} {
		t.Run("DisableConfigWatch="+disable, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInotifyInstancesHelper$", "-test.v") //nolint:gosec // re-executes the test binary itself
			cmd.Env = append(os.Environ(), inotifyHelperEnv+"="+disable)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))

			_, after, found := strings.Cut(string(out), "inotify-delta=")
			require.True(t, found, string(out))
			delta, err := strconv.Atoi(strings.Fields(after)[0])
			require.NoError(t, err)
			assert.Equal(t, expected, delta, "16 config files in one dir")
		})
	}
}
