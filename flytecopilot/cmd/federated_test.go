package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy/dataproxyconnect"
)

// credentialServer serves GetStorageCredentials with one AWS grant, recording each request.
type credentialServer struct {
	dataproxyconnect.UnimplementedDataProxyServiceHandler
	requests []*dataproxy.GetStorageCredentialsRequest
	auth     []string
}

func (s *credentialServer) GetStorageCredentials(_ context.Context, req *connect.Request[dataproxy.GetStorageCredentialsRequest]) (*connect.Response[dataproxy.GetStorageCredentialsResponse], error) {
	s.requests = append(s.requests, req.Msg)
	s.auth = append(s.auth, req.Header().Get("Authorization"))
	return connect.NewResponse(&dataproxy.GetStorageCredentialsResponse{Grants: []*dataproxy.StorageGrant{{
		StoreEnforced: true,
		Credentials:   &dataproxy.StorageGrant_Aws{Aws: &dataproxy.AwsCredentials{AccessKeyId: "ASIA", SecretAccessKey: "secret", SessionToken: "tok"}},
	}}}), nil
}

// A copilot container on a federated store gets its attempt's run credentials, as its pod, before
// it opens the store; any other store is left as it is.
func TestWithFederatedStore(t *testing.T) {
	server := &credentialServer{}
	path, handler := dataproxyconnect.NewDataProxyServiceHandler(server)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("projected-sa-token\n"), 0o600))
	env := map[string]string{
		federatedStoreEnv: "federated",
		workloadEnv:       "acme/p/development/r1/a0/1",
		workloadTokenEnv:  tokenFile,
		endpointEnv:       "dns:///" + strings.TrimPrefix(srv.URL, "http://"),
		insecureEnv:       "true",
	}
	getenv := func(k string) string { return env[k] }
	s3 := &storage.Config{Stow: storage.StowConfig{Kind: "s3", Config: map[string]string{"region": "us-east-2"}}}

	out, err := withFederatedStore(context.Background(), s3, getenv, srv.Client())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"region": "us-east-2", "auth_type": "accesskey", "access_key_id": "ASIA", "secret_key": "secret", "token": "tok"}, out.Stow.Config)
	assert.Equal(t, map[string]string{"region": "us-east-2"}, s3.Stow.Config, "the shared config is not modified")

	require.Len(t, server.requests, 1)
	req := server.requests[0]
	assert.Equal(t, "acme", req.GetScope().GetOrganization())
	assert.Equal(t, "p", req.GetScope().GetName())
	assert.Equal(t, "development", req.GetScope().GetDomain())
	assert.Equal(t, "r1", req.GetMetadataStore().GetRunName())
	assert.Equal(t, "a0", req.GetMetadataStore().GetActionName())
	assert.Equal(t, dataproxy.CredentialAccess_CREDENTIAL_ACCESS_READ_WRITE, req.GetAccess())

	// As the pod: the workload credential carries the projected token and the workload it names.
	segments := strings.Split(strings.TrimPrefix(server.auth[0], "Bearer "), ".")
	require.Len(t, segments, 3)
	assert.Empty(t, segments[2], "unsigned")
	raw, err := base64.RawURLEncoding.DecodeString(segments[1])
	require.NoError(t, err)
	var payload map[string]string
	require.NoError(t, json.Unmarshal(raw, &payload))
	assert.Equal(t, map[string]string{"token": "projected-sa-token", "workload": "acme/p/development/r1/a0/1"}, payload)

	// Not federated, a keyed store, or not S3: left alone, with no call.
	same, err := withFederatedStore(context.Background(), s3, func(string) string { return "" }, srv.Client())
	require.NoError(t, err)
	assert.Same(t, s3, same)
	keyed := &storage.Config{Stow: storage.StowConfig{Kind: "s3", Config: map[string]string{"access_key_id": "AKIA"}}}
	same, err = withFederatedStore(context.Background(), keyed, getenv, srv.Client())
	require.NoError(t, err)
	assert.Same(t, keyed, same)
	gcs := &storage.Config{Stow: storage.StowConfig{Kind: "google"}}
	same, err = withFederatedStore(context.Background(), gcs, getenv, srv.Client())
	require.NoError(t, err)
	assert.Same(t, gcs, same)
	assert.Len(t, server.requests, 1)

	// Federated, but no workload identity, or one naming a pod rather than an attempt: a clear
	// error rather than the node's identity.
	delete(env, workloadEnv)
	_, err = withFederatedStore(context.Background(), s3, getenv, srv.Client())
	require.ErrorContains(t, err, "no workload identity")
	env[workloadEnv] = "pod/acme/p/development/c/ns/worker-0"
	_, err = withFederatedStore(context.Background(), s3, getenv, srv.Client())
	require.ErrorContains(t, err, "does not name one attempt")
}
