# Monitoring assets

Grafana dashboards for Flyte v2.

```
dashboards/flyte-execution.json   RPC latency, throughput and error rates per service
```

## What it charts

The RPC call duration histograms emitted by otelconnect v0.10.0 over OTLP
(`rpc.server.call.duration` and `rpc.client.call.duration`) are exported to Prometheus
as `rpc_server_call_duration_seconds` and `rpc_client_call_duration_seconds`.
Durations and histogram buckets are in seconds; `_count` supplies call rates.
The dashboard groups by `service_name` and the fully-qualified `rpc_method`
(e.g. `flyteidl2.workflow.EventsProxyService/Record`), and selects failures with
`error_type!=""`. The former request/response size metrics and `rpc_service`
label are no longer emitted. It expects a Prometheus
datasource with **uid `prometheus`** — the default that kube-prometheus-stack
creates. Point it elsewhere by editing the datasource uid, or by importing
through the Grafana UI and picking a datasource.

Metrics only reach Prometheus if flyte2 exports them, so the deployment needs an
`otel` config section pointing at a collector, and the collector's Prometheus
exporter needs to be scraped.

## Actions service metrics

The actions service exports three gauges for its `WatchForUpdates` subscriptions,
the long-lived streams a client opens to follow one parent action's children. Each
replica reports its own, so a fleet-wide sum is the number of open watches in the
deployment and a per-instance `max` shows a replica carrying more than its share.
The gauges are per process and carry no replica label of their own. Prometheus scrapes the
collector, not flyte2, so the labels the scrape adds (such as `pod`) name the collector and
cannot tell replicas apart. To get one series per replica, give each replica its own resource
attribute, for example `OTEL_RESOURCE_ATTRIBUTES=service.instance.id=$(POD_NAME)` with
`POD_NAME` set from the pod's `metadata.name`, and keep `resource_to_telemetry_conversion`
enabled on the collector's Prometheus exporter so the attribute becomes a label. Without one,
the replicas of a service share a series and the gauges flip between their values instead of
adding up.

| metric | meaning |
| --- | --- |
| `actions.watch.subscriptions` | open `WatchForUpdates` streams on this replica |
| `actions.watch.parents` | watched `(run, parent action)` keys, meaning parents with at least one open stream |
| `actions.watch.max_subscriptions_per_parent` | most streams on a single `(run, parent action)` key |

A stream that ends with an error leaves the count the same way a clean finish
does, because `WatchForUpdates` defers its `Unsubscribe`. There is no cap on
streams overall or per parent: the gauges report load, and a parent whose count
keeps climbing is a client that opened a watch it never closed.

## Executor event metrics

The executor counts the two ways an action event can fail to leave it:

| metric | labels | meaning |
| --- | --- | --- |
| `taskaction.k8s_event.creates` | `outcome`, `reason` | attempts to create a Kubernetes Event for an action event; stays empty while `executor.k8sEventMode` is `off` |
| `taskaction.event.record_failures` | `reason` | action events the executor could not record; the reconcile requeues after each one |

`outcome` is one of:

- `created`: the Event is new.
- `already_exists`: a retried reconcile emitted the same Event again. This is expected.
- `failed`: a retry can fix it, so the reconcile requeues and the action status update waits.
- `dropped`: a retry cannot fix it, so the Event is lost. `reason="Forbidden"` usually means the
  executor may not create `events.k8s.io` Events.

On `taskaction.k8s_event.creates`, `reason` is set only for `failed` and `dropped`. The two failure
panels plot the counter itself and not `rate()`, because a series does not exist before its first
failure and `rate()` would show that failure as zero.

## Controller metrics

The executor also serves controller-runtime's own metrics for Prometheus to scrape directly,
without a collector: reconcile counts, errors and latency (`controller_runtime_*`), work queue
depth (`workqueue_*`), Kubernetes API client calls (`rest_client_*`), and the Go runtime and
process (`go_*`, `process_*`). None of the metrics above are on this endpoint. In the
`flyte-binary` chart, create a Prometheus Operator `ServiceMonitor` for it with:

```yaml
serviceMonitor:
  enabled: true
  labels:
    release: kube-prometheus-stack   # whatever your Prometheus selects ServiceMonitors by
```

This serves the metrics over plain HTTP inside the cluster. If the chart uses
`configuration.externalConfigMap` or `configuration.externalSecretRef`, set
`executor.metricsSecure: false` there yourself.

## Using it

**Devbox** — bundled, nothing to do:

```bash
make devbox-run
make devbox-monitoring     # http://localhost:30300/d/oss/flyte-execution
```

**A cluster running kube-prometheus-stack** (typical AWS/GCP install) — the
Grafana sidecar provisions any ConfigMap carrying the `grafana_dashboard: "1"`
label, from any namespace:

```bash
kubectl create configmap flyte-execution-dashboard \
  --from-file=monitoring/dashboards/ -n default \
  --dry-run=client -o yaml | \
  kubectl label -f - --local grafana_dashboard=1 --dry-run=client -o yaml | \
  kubectl apply -f -
```

**Any other Grafana** — import `dashboards/flyte-execution.json` through the UI
(Dashboards → New → Import), or mount it via file provisioning.

## Editing

Edit in Grafana, then export via **Share → Export → Save to file** and replace
the JSON here, so changes are reviewable as a JSON diff. Keep the `uid` stable
(`oss`) — links to `/d/oss/flyte-execution` depend on it.
