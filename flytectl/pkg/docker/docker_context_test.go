package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/cli/cli/config"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
)

// setupDockerConfig points the Docker config at a temporary directory that has the given contexts, as name to host.
func setupDockerConfig(t *testing.T, currentContext string, contexts map[string]string) {
	dir := t.TempDir()
	previousDir := config.Dir()
	config.SetDir(dir)
	previousClient := Client
	Client = nil
	t.Cleanup(func() {
		config.SetDir(previousDir)
		Client = previousClient
	})
	for _, env := range []string{client.EnvOverrideHost, client.EnvOverrideCertPath, client.EnvTLSVerify, "DOCKER_CONTEXT"} {
		t.Setenv(env, "")
	}

	assert.NoError(t, os.WriteFile(filepath.Join(dir, config.ConfigFileName), []byte(fmt.Sprintf(`{"currentContext": %q}`, currentContext)), 0600))
	for name, host := range contexts {
		digest := sha256.Sum256([]byte(name))
		metaDir := filepath.Join(config.ContextStoreDir(), "meta", hex.EncodeToString(digest[:]))
		assert.NoError(t, os.MkdirAll(metaDir, 0700))
		meta := fmt.Sprintf(`{"Name": %q, "Metadata": {}, "Endpoints": {"docker": {"Host": %q, "SkipTLSVerify": false}}}`, name, host)
		assert.NoError(t, os.WriteFile(filepath.Join(metaDir, "meta.json"), []byte(meta), 0600))
	}
}

func TestGetDockerClientUsesActiveContext(t *testing.T) {
	contexts := map[string]string{
		"desktop": "tcp://127.0.0.1:1111",
		"colima":  "tcp://127.0.0.1:2222",
	}
	tests := []struct {
		name           string
		currentContext string
		env            map[string]string
		expectedHost   string
	}{
		{"current context", "desktop", nil, "tcp://127.0.0.1:1111"},
		{"DOCKER_CONTEXT overrides the current context", "desktop", map[string]string{"DOCKER_CONTEXT": "colima"}, "tcp://127.0.0.1:2222"},
		{"DOCKER_HOST overrides every context", "desktop", map[string]string{"DOCKER_CONTEXT": "colima", "DOCKER_HOST": "tcp://127.0.0.1:3333"}, "tcp://127.0.0.1:3333"},
		{"no context selected", "", nil, client.DefaultDockerHost},
		{"default context", "desktop", map[string]string{"DOCKER_CONTEXT": "default"}, client.DefaultDockerHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupDockerConfig(t, tt.currentContext, contexts)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			cli, err := GetDockerClient()
			if assert.NoError(t, err) {
				assert.Equal(t, tt.expectedHost, cli.(*client.Client).DaemonHost())
			}
		})
	}
}

func TestGetDockerClientMissingContext(t *testing.T) {
	setupDockerConfig(t, "gone", nil)
	_, err := GetDockerClient()
	assert.ErrorContains(t, err, `failed to load docker context "gone"`)
}
