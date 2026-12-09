package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy/dataproxyconnect"
)

// The environment a platform gives a pod whose store it federates, as it gives a task's SDK: the
// store's marker, and the pod's workload identity (the attempt it runs and its projected
// service-account token) and the control plane's endpoint, to get the run's credentials with.
const (
	federatedStoreEnv = "FLYTE_STORAGE_CREDENTIALS"
	workloadEnv       = "_U_WORKLOAD"
	workloadTokenEnv  = "_U_WORKLOAD_TOKEN_FILE"
	endpointEnv       = "_U_EP_OVERRIDE"
	insecureEnv       = "_U_INSECURE"
)

const federatedCredentialsTimeout = 30 * time.Second

// withFederatedStore gives an S3 store config the credentials of the pod's own run when its store
// is federated: such a pod is given no key, and the node's identity is not the store's. The
// credentials come from the control plane (GetStorageCredentials, the attempt's run and action,
// READ_WRITE: the run's inputs are read and the action's outputs and error written), asked for as
// the pod, with its workload identity.
//
// Any other store, or one that already has a key, is returned as it is. A copilot container's
// work is shorter than the credentials' lifetime, so they are fetched once.
func withFederatedStore(ctx context.Context, cfg *storage.Config, getenv func(string) string, client *http.Client) (*storage.Config, error) {
	if getenv(federatedStoreEnv) != "federated" || cfg.Stow.Kind != "s3" || cfg.Stow.Config["access_key_id"] != "" {
		return cfg, nil
	}

	workload, tokenFile, endpoint := getenv(workloadEnv), getenv(workloadTokenEnv), strings.TrimPrefix(getenv(endpointEnv), "dns:///")
	if workload == "" || tokenFile == "" || endpoint == "" {
		return nil, fmt.Errorf("the store is federated, but this pod has no workload identity to get its credentials with")
	}

	attempt := strings.Split(workload, "/")
	if len(attempt) != 6 {
		return nil, fmt.Errorf("the store is federated, but workload %q does not name one attempt (org/project/domain/run/action/attempt)", workload)
	}

	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the workload token: %w", err)
	}

	scheme := "https://"
	if getenv(insecureEnv) == "true" {
		scheme = "http://"
	}

	org, project, domain, run, action := attempt[0], attempt[1], attempt[2], attempt[3], attempt[4]
	req := connect.NewRequest(&dataproxy.GetStorageCredentialsRequest{
		Target:   &dataproxy.GetStorageCredentialsRequest_Scope{Scope: &common.ProjectIdentifier{Organization: org, Name: project, Domain: domain}},
		Resource: &dataproxy.GetStorageCredentialsRequest_MetadataStore{MetadataStore: &dataproxy.MetadataStore{RunName: run, ActionName: action}},
		Access:   dataproxy.CredentialAccess_CREDENTIAL_ACCESS_READ_WRITE,
	})
	req.Header().Set("Authorization", "Bearer "+workloadCredential(strings.TrimSpace(string(token)), workload))

	callCtx, cancel := context.WithTimeout(ctx, federatedCredentialsTimeout)
	defer cancel()

	resp, err := dataproxyconnect.NewDataProxyServiceClient(client, scheme+endpoint).GetStorageCredentials(callCtx, req)
	if err != nil {
		return nil, fmt.Errorf("get the federated store's credentials for run %s: %w", run, err)
	}

	for _, grant := range resp.Msg.GetGrants() {
		aws := grant.GetAws()
		if aws == nil || aws.GetAccessKeyId() == "" {
			continue
		}

		out := *cfg
		out.Stow.Config = maps.Clone(cfg.Stow.Config)
		if out.Stow.Config == nil {
			out.Stow.Config = map[string]string{}
		}

		out.Stow.Config["auth_type"] = "accesskey"
		out.Stow.Config["access_key_id"] = aws.GetAccessKeyId()
		out.Stow.Config["secret_key"] = aws.GetSecretAccessKey()
		out.Stow.Config["token"] = aws.GetSessionToken()
		return &out, nil
	}

	return nil, fmt.Errorf("the control plane returned no AWS credentials for run %s's federated store", run)
}

// workloadCredential is the bearer credential a pod presents with its workload identity, as
// flyte-sdk sends it: an unsigned compact JWS whose payload carries the projected token and the
// workload it names.
func workloadCredential(token, workload string) string {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"typ": "union-workload", "alg": "none"})
	payload, _ := json.Marshal(map[string]string{"token": token, "workload": workload})
	return enc.EncodeToString(header) + "." + enc.EncodeToString(payload) + "."
}
