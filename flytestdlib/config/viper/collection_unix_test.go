//go:build unix

package viper

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"

	viperLib "github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectionProxy_MergeAllConfigsClosesFiles(t *testing.T) {
	if _, err := os.Stat("/dev/fd"); err != nil {
		t.Skipf("file descriptor inspection is unavailable: %v", err)
	}
	// A finalizer could otherwise hide an unclosed reader.
	previousGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGC)

	for _, tc := range []struct {
		name    string
		content string
		wantErr bool
	}{
		{name: "valid", content: "value: 42\n"},
		{name: "invalid", content: "value: [\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
			var info syscall.Stat_t
			require.NoError(t, syscall.Stat(path, &info))
			v := viperLib.New()
			v.SetConfigFile(path)
			proxy := CollectionProxy{underlying: []Viper{v}}

			merged, err := proxy.MergeAllConfigs()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 42, merged.AllSettings()["value"])
			}

			descriptors, err := os.ReadDir("/dev/fd")
			require.NoError(t, err)
			for _, descriptor := range descriptors {
				fd, err := strconv.Atoi(descriptor.Name())
				require.NoError(t, err)
				var openInfo syscall.Stat_t
				if syscall.Fstat(fd, &openInfo) == nil {
					assert.False(t, info.Dev == openInfo.Dev && info.Ino == openInfo.Ino,
						"config file remains open on descriptor %d", fd)
				}
			}
		})
	}
}
