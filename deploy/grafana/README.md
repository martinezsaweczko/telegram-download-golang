# Grafana dashboard

`telegram-download-golang.json` shows the service's `tgdl_*` metrics and its HTTP request metrics. It needs a Prometheus data source that scrapes the metrics port (9090 by default; see the ServiceMonitor in `deploy/kubernetes/monitoring/`).

## Install

- **Import:** in Grafana, Dashboards > New > Import, upload `telegram-download-golang.json`, then pick your Prometheus data source.
- **Sidecar (kube-prometheus-stack or the Grafana Helm chart):** `kubectl apply -k deploy/grafana -n <grafana-namespace>` creates a ConfigMap labelled `grafana_dashboard: "1"`, which the sidecar loads.

The `Data source` and `Job` variables at the top select the Prometheus data source and the scrape job.

## Rows

| Row | Shows |
| --- | --- |
| Overview | Login, connection, frozen account, instance lock, live watch, storage use; queued, downloading and failed documents; downloads and bytes in the last 24h; channels with pending gaps |
| Downloads | Downloads, failures and skips per minute, throughput, duration (p50/p95/p99), failures, skips and retries by reason, breaker trips and storage pauses |
| Queue | Documents and jobs by status |
| Storage and retention | Used and capacity bytes, evicted files and bytes |
| Telegram | Login and connection state over time, flood waits and their duration, session losses |
| Live watch and backfill | Live updates by result, gaps reported and gap jobs, backfill jobs by result, messages scanned and documents queued |
| HTTP API | Requests by route and status, p95 latency by route |

What to do when a panel turns red is in the operations runbook in the main README.

## Editing

Keep metric names in step with `internal/observability/metrics.go`: `TestDashboardUsesExportedMetrics` fails when the dashboard queries a `tgdl_*` metric the service does not export. After editing in Grafana, export the JSON ("Export for sharing externally" off) and replace the file.
