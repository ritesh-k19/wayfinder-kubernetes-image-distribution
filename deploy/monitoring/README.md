# Wayfinder monitoring

This directory contains an **optional** Grafana dashboard. Neither Prometheus
nor Grafana is required to build, test, or run Wayfinder.

## What Wayfinder exports

The agent serves a Prometheus-compatible scrape endpoint:

```bash
curl http://127.0.0.1:8080/metrics
# or, from a cluster
kubectl -n wayfinder port-forward pod/<agent-pod> 8080:8080
curl http://127.0.0.1:8080/metrics
curl http://127.0.0.1:8080/api/v1/metrics
```

The endpoint is implemented in `internal/observability` with the standard
library only. It emits the Prometheus text exposition format (version 0.0.4)
and adds no module dependencies to the project.

Label sets are deliberately low cardinality: `peer`, `strategy`, `node`, `scenario`,
and a small closed set of reasons. Request IDs, image names, and timestamps are
never used as label values, so a long-running agent will not create unbounded
time series.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `wayfinder_peer_selections_total` | counter | `peer`, `strategy` | Peer selections by winning peer and selection strategy. |
| `wayfinder_selection_failures_total` | counter | `reason` | Selection requests that produced no usable peer decision. |
| `wayfinder_registry_fallbacks_total` | counter | – | Decisions that fell back to the central registry. |
| `wayfinder_transfer_duration_seconds` | histogram | `peer`, `strategy` | Measured HTTP image transfer duration. |
| `wayfinder_transfer_failures_total` | counter | `peer`, `reason` | Failed transfer attempts by classified reason. |
| `wayfinder_transfer_bytes_total` | counter | `peer`, `strategy` | Bytes served by transfer attempts. |
| `wayfinder_transfer_fallbacks_total` | counter | `strategy` | Requests that needed a second peer attempt. |
| `wayfinder_peer_latency_seconds` | gauge | `peer` | Most recently measured peer round trip. |
| `wayfinder_peer_score` | gauge | `peer` | Most recent scoring-engine total score (lower is better). |
| `wayfinder_peer_eligible` | gauge | `peer` | 1 when the peer was eligible in the most recent scoring pass. |
| `wayfinder_peers_known` | gauge | – | Size of the agent's in-memory peer table. |
| `wayfinder_agent_ready` | gauge | `node` | 1 when the agent reports ready. |
| `wayfinder_peer_scrape_failures_total` | counter | `peer` | Failed telemetry scrapes of a remote peer. |
| `wayfinder_telemetry_collection_failures_total` | counter | – | Failed local node telemetry collections. |

Notes on interpretation:

- `wayfinder_peer_score` is a unitless ranking value from the existing scoring
  engine. It is **not** a predicted transfer time, and it is only comparable
  within the same scoring configuration.
- The transfer metrics are only populated by processes that actually perform
  image transfers, that is the experiment and benchmark runners. A cluster that
  only performs advisory selection will show zero-valued transfer panels, which
  is expected.
- `wayfinder_peer_latency_seconds` is inter-agent HTTP RTT in the Kubernetes
  prototype and a loopback probe in the local experiment. It is not a NIC
  throughput measurement.

## Loading the dashboard

1. Scrape the agent `/metrics` endpoints with Prometheus. A minimal scrape config:

   ```yaml
   scrape_configs:
     - job_name: wayfinder-agent
       kubernetes_sd_configs:
         - role: pod
       relabel_configs:
         - source_labels: [__meta_kubernetes_pod_label_app]
           action: keep
           regex: wayfinder
         - source_labels: [__meta_kubernetes_pod_container_port_name]
           target_label: __metrics_path__
           regex: http
           replacement: /metrics
   ```

2. Import `grafana/wayfinder-dashboard.json` in Grafana and select the
   Prometheus data source.

Every panel queries a metric that Wayfinder actually exports. The dashboard
contains no static series, no recorded values, and no demo data. Panels for
metrics that a given deployment does not produce will simply be empty.

## Verifying the metric names match the code

The metric names are Go constants in `internal/observability/wayfinder.go` and
are asserted by tests, so the dashboard, the documentation, and the
implementation cannot silently drift:

```bash
go test ./internal/observability/... ./tests/...
```
