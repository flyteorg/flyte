package docker

import (
	"fmt"
	"os"

	"github.com/docker/cli/cli/config"
	ctxdocker "github.com/docker/cli/cli/context/docker"
	"github.com/docker/cli/cli/context/store"
	"github.com/docker/docker/client"
)

const defaultDockerContext = "default"

// activeDockerContext returns the name of the Docker context that the docker CLI would use. DOCKER_HOST takes precedence
// over DOCKER_CONTEXT, which takes precedence over the context selected with `docker context use`.
func activeDockerContext() string {
	if os.Getenv(client.EnvOverrideHost) != "" {
		return defaultDockerContext
	}
	if name := os.Getenv("DOCKER_CONTEXT"); name != "" {
		return name
	}
	if name := config.LoadDefaultConfigFile(os.Stderr).CurrentContext; name != "" {
		return name
	}
	return defaultDockerContext
}

// dockerClientOpts returns the options to connect to the same daemon as the docker CLI. Docker Desktop, Colima and
// Rancher Desktop register their socket in a Docker context and don't always provide /var/run/docker.sock.
func dockerClientOpts() ([]client.Opt, error) {
	name := activeDockerContext()
	if name == defaultDockerContext {
		return []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}, nil
	}

	s := store.New(config.ContextStoreDir(), store.NewConfig(
		func() any { return &map[string]any{} },
		store.EndpointTypeGetter(ctxdocker.DockerEndpoint, func() any { return &ctxdocker.EndpointMeta{} }),
	))
	metadata, err := s.GetMetadata(name)
	if err != nil {
		return nil, fmt.Errorf("failed to load docker context %q: %w", name, err)
	}
	endpointMeta, err := ctxdocker.EndpointFromContext(metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to read the docker endpoint of context %q: %w", name, err)
	}
	endpoint, err := ctxdocker.WithTLSData(s, name, endpointMeta)
	if err != nil {
		return nil, fmt.Errorf("failed to load the TLS data of docker context %q: %w", name, err)
	}
	opts, err := endpoint.ClientOpts()
	if err != nil {
		return nil, fmt.Errorf("failed to configure docker context %q: %w", name, err)
	}
	return opts, nil
}
