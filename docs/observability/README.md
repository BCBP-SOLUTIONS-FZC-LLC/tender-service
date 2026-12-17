# Observability

The Tender Service follows the Enterprise Platform Observability Standard. Its design is LLD §13: metrics in §13.1, §13.4 and §13.5, logging in §13.2, alerts in §13.3, tracing in §13.6 and runbooks in §13.8.

## Files

| File | Holds |
| :--- | :--- |
| [metric-registry.md](metric-registry.md) | Every metric the service emits or will emit, with its type and labels |
| [runbooks.md](../runbooks.md) | One section per runbook anchor, with the alerts that point to it |
| `deploy/helm/tender-service/files/tender_alerts.yaml` | The alert and recording rules, shipped by the chart's PrometheusRule |
| `deploy/helm/tender-service/files/tender_alerts_test.yaml` | The promtool tests of those rules |

`make alerts-check` checks the rules and runs their tests.

## Platform libraries

Every log, metric and trace goes through `platform-gincommon` (LLD §17.1 rule 1).

- The router mounts the library's observability chain on every route: panic recovery, request id, tracing, correlation headers, metrics, logging and the request timeout ([router.go](../../internal/adapter/inbound/http/router.go)).
- The library's configuration takes the service name and the domain from `SERVICE_NAME` (`tender-service`) and `OBSERVABILITY_DOMAIN` (`tender_management`) ([boot.go](../../cmd/internal/boot/boot.go)).
- `platform-pgcommon` records the pool and query metrics and adds a span per statement.
- `platform-sealing` records `platform_sealing_*` for every key, timestamp, augmenter and seal call, through gincommon.
- `platform-events` records the outbox, publisher and consumer metrics once the relay and the consumers run.

## Metric tiers

| Tier | Prefix | Built by |
| :--- | :--- | :--- |
| 1, platform | `platform_*` | The platform libraries, on the shared registry |
| 2, domain | `tender_management_*` | Shared with the Domain Profile Service; none defined yet |
| 3, service | `tender_management_tender_service_*` | This service, with gincommon constructors |

Service collectors are built only in `internal/adapter/outbound/metrics`. The worker exports the gauges computed from database state: the age of the oldest Tender due for purge, the open terminal-failure records by operation, and `restore_hold`. The registry's Built column says which series the code emits. Each CronJob pushes its run metrics to the Pushgateway under the job name `tender-service-reconciler`, grouped by `cronjob` (LLD §15.5).

## Endpoints

| Workload | Port | Paths |
| :--- | :--- | :--- |
| API (`cmd/server`) | `METRICS_PORT`, 9090 by default | `/metrics` |
| Worker (`cmd/worker`) | `METRICS_PORT` | `/healthz`, `/readyz`, `/metrics` |

The API serves `/healthz` and `/readyz` on `HTTP_PORT`, 8080 by default.

## Checks

| Check | Runs | Enforces |
| :--- | :--- | :--- |
| `.github/scripts/check-metric-naming.sh` | CI quality job | No `prometheus.New*` outside the metrics package; names, suffixes and label names of LLD §13.1 |
| `make metrics-lint` | CI quality job, once the metrics package exists | The library's metricslint in strict mode over a real scrape, the registry document check and the metric references under `deploy/` and `docs/` |
| `make alerts-check` | CI quality job and `make ci` | `promtool check rules` and `promtool test rules` |

## Logs and traces

- Every log line carries `trace_id`, `span_id`, `request_id`, `correlation_id` and `tenant_id`. The full field list and the never-logged list are LLD §13.2.
- A `5xx` logs at error level with the stack of the service's own fault. A `4xx` logs at info level without a stack.
- A request without `x-correlation-id` uses its `x-request-id` as the correlation id.
- Sampling is parent-based at `OTEL_TRACES_SAMPLER_ARG`. Sealing routes, internal routes and job runs are always sampled.
