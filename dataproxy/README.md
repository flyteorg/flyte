# Data Proxy

Data proxy is the service that communicates with the data storage to handle operations like:
- Generate signed URLs for uploading data
- Generate download URLs for retrieving data
- Manage data access and permissions

Data proxy lives in the Flyte control plane, while the data storage lives in the data plane. Data proxy is the bridge
to request URLs for uploading/downloading data to any data storage you have.

## Quick Start

For production deployment:

1. Configure your storage backend (S3, RustFS, GCS, etc.)
2. Create a configuration file based on `config/config.example.yaml`
3. Run the service:

```bash
go run cmd/main.go --config config/config.yaml
```

The service will start on port 8088 by default. You can override with `--port` and `--host` flags.

## Configuration

The data proxy service uses a YAML configuration file. See [config.example.yaml](config/config.example.yaml) for a complete example.

### Data Proxy Settings

| Field | Description | Default |
|-------|-------------|---------|
| `dataproxy.upload.maxSize` | Maximum allowed upload size | `100Mi` |
| `dataproxy.upload.maxExpiresIn` | Maximum expiration time for signed upload URLs | `1h` |
| `dataproxy.upload.defaultFileNameLength` | Default length for auto-generated filenames | `20` |
| `dataproxy.upload.storagePrefix` | Prefix for all uploaded files in storage | `uploads` |
| `dataproxy.download.maxExpiresIn` | Maximum expiration time for download URLs | `1h` |

### Task Log Settings

`TailLogs` tries the streamers in `dataproxy.logs.streamers` in order, moving to the next
when one reports the logs as not found. `k8s` reads from the pod while it exists; `loki`
reads stored lines from Grafana Loki and does not follow a running pod; a query that
returns no lines counts as not found. Use `[k8s, loki]` to keep logs readable after the
pod is deleted.

Loki searches from the primary container's start through its finish, with one minute
of padding on each side by default. Running containers are queried through the
current time. If only the finish time is available, Loki searches within the padding
around that time. With neither timestamp, Flyte skips Loki and tries the next streamer.

| Field | Description | Default |
|-------|-------------|---------|
| `dataproxy.logs.streamers` | Ordered list of log streamers: `k8s`, `loki` | `[k8s]` |
| `dataproxy.logs.loki.url` | Loki base URL | |
| `dataproxy.logs.loki.queryTemplate` | Go template for the LogQL selector. Fields: `.Namespace`, `.PodName`, `.ContainerName` | `{namespace="{{ .Namespace }}", pod="{{ .PodName }}", container="{{ .ContainerName }}"}` |
| `dataproxy.logs.loki.tenantId` | Sent as `X-Scope-OrgID` for multi-tenant Loki | `""` |
| `dataproxy.logs.loki.basicAuth.username` / `.password` | HTTP basic auth credentials | |
| `dataproxy.logs.loki.basicAuth.passwordPath` | File holding the basic auth password; mutually exclusive with `password` | |
| `dataproxy.logs.loki.bearerToken` | Bearer token for the `Authorization` header | |
| `dataproxy.logs.loki.bearerTokenPath` | File holding the bearer token; mutually exclusive with `bearerToken` | |
| `dataproxy.logs.loki.timeout` | Per-request timeout | `30s` |
| `dataproxy.logs.loki.pageSize` | Lines per `query_range` call; keep at or below Loki's `max_entries_limit_per_query` | `1000` |
| `dataproxy.logs.loki.maxLines` | Cap on lines returned per attempt; `0` for unlimited | `0` |
| `dataproxy.logs.loki.timePadding` | Padding added around the recorded container start/end window | `1m` |

Match `queryTemplate` to the labels your collector attaches (the OpenTelemetry collector,
for example, uses `k8s_namespace_name`, `k8s_pod_name` and `k8s_container_name`).

### Storage Backend Settings

| Field | Description | Options |
|-------|-------------|---------|
| `storage.type` | Storage backend type | `s3`, `stow`, `local`, `mem` |
| `storage.container` | Initial bucket/container name | - |
| `storage.enable-multicontainer` | Allow access to multiple buckets | `true`/`false` |
| `storage.connection.endpoint` | Storage endpoint URL | - |
| `storage.connection.auth-type` | Authentication method | `iam`, `accesskey` |
| `storage.connection.access-key` | Access key (when using `accesskey` auth) | - |
| `storage.connection.secret-key` | Secret key (when using `accesskey` auth) | - |
| `storage.connection.region` | Storage region | `us-east-1` |
| `storage.connection.disable-ssl` | Disable SSL (for local dev only) | `true`/`false` |

### RustFS Configuration

For RustFS (used in local development and sandbox):

```yaml
storage:
  type: stow
  container: "flyte-data"
  stow:
    kind: s3
    config:
      auth_type: accesskey
      access_key_id: "rustfs"
      secret_key: "rustfsstorage"
      endpoint: "http://rustfs.flyte-dataproxy.svc.cluster.local:9000"
      region: "us-east-1"
      disable_ssl: "true"
```

### S3-Compatible Storage

For AWS S3 or S3-compatible storage:

```yaml
storage:
  type: stow
  container: "my-flyte-bucket"
  stow:
    kind: s3
    config:
      auth_type: iam
      region: "us-west-2"
```

## Troubleshooting

### RustFS Connection Issues

1. **Check RustFS is running:**
   ```bash
   kubectl get pods -n <your_namespace>
   ```

2. **Check RustFS logs:**
   ```bash
   kubectl logs -n <your_namespace> -l app=rustfs
   ```

3. **Verify network connectivity:**
   ```bash
   kubectl run -it --rm debug --image=curlimages/curl --restart=Never -- \
     curl http://rustfs.flyte-dataproxy.svc.cluster.local:9000
   ```

### Data Proxy Service Issues

1. **Check configuration:**
   - Verify the storage endpoint is correct
   - Ensure credentials are valid
   - Check that the bucket/container exists

2. **Enable debug logging:**
   ```yaml
   logger:
     level: 5  # Debug level
     show-source: true
   ```

3. **Common errors:**
   - `connection refused`: RustFS service not reachable
   - `access denied`: Invalid credentials
   - `bucket not found`: Container doesn't exist (enable auto-creation or create manually)

## Production Deployment

For production use:

1. **Use a production-grade storage backend** (AWS S3, GCS, Azure Blob Storage, or RustFS in distributed mode)
2. **Enable TLS/SSL** for all connections
3. **Use IAM roles** instead of static credentials when possible
4. **Configure resource limits** and proper scaling
5. **Set up monitoring and alerting** for storage operations
6. **Review security settings** for signed URL expiration times

See the Flyte documentation for production deployment guides.
