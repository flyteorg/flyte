package docker

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/connhelper"
	"github.com/docker/cli/cli/context"
	"github.com/docker/cli/cli/context/store"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/tlsconfig"
)

const (
	defaultDockerContext = "default"
	dockerEndpoint       = "docker"
)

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
		store.EndpointTypeGetter(dockerEndpoint, func() any { return &context.EndpointMetaBase{} }),
	))
	metadata, err := s.GetMetadata(name)
	if err != nil {
		return nil, fmt.Errorf("failed to load docker context %q: %w", name, err)
	}
	endpoint, ok := metadata.Endpoints[dockerEndpoint].(context.EndpointMetaBase)
	if !ok || endpoint.Host == "" {
		return nil, fmt.Errorf("docker context %q has no docker endpoint", name)
	}
	tlsData, err := context.LoadTLSData(s, name, dockerEndpoint)
	if err != nil {
		return nil, err
	}
	opts, err := endpointClientOpts(endpoint, tlsData)
	if err != nil {
		return nil, fmt.Errorf("failed to configure docker context %q: %w", name, err)
	}
	return append(opts, client.WithVersionFromEnv(), client.WithAPIVersionNegotiation()), nil
}

func endpointClientOpts(endpoint context.EndpointMetaBase, tlsData *context.TLSData) ([]client.Opt, error) {
	// A helper is only returned for hosts that need a custom connection, such as ssh://.
	helper, err := connhelper.GetConnectionHelper(endpoint.Host)
	if err != nil {
		return nil, err
	}
	if helper != nil {
		return []client.Opt{
			client.WithHTTPClient(&http.Client{Transport: &http.Transport{DialContext: helper.Dialer}}),
			client.WithHost(helper.Host),
			client.WithDialContext(helper.Dialer),
		}, nil
	}
	if tlsData == nil && !endpoint.SkipTLSVerify {
		return []client.Opt{client.WithHost(endpoint.Host)}, nil
	}

	tlsConfig := tlsconfig.ClientDefault()
	tlsConfig.InsecureSkipVerify = endpoint.SkipTLSVerify // #nosec G402
	if tlsData != nil && tlsData.CA != nil {
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(tlsData.CA) {
			return nil, errors.New("ca.pem is not a valid certificate")
		}
	}
	if tlsData != nil && tlsData.Cert != nil && tlsData.Key != nil {
		cert, err := tls.X509KeyPair(tlsData.Cert, tlsData.Key)
		if err != nil {
			return nil, fmt.Errorf("invalid client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	return []client.Opt{
		client.WithHTTPClient(&http.Client{
			Transport:     &http.Transport{TLSClientConfig: tlsConfig},
			CheckRedirect: client.CheckRedirect,
		}),
		client.WithHost(endpoint.Host),
	}, nil
}
