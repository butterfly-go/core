# Observability

Metrics, health checks, tracing and logging. Metrics and health checks are served by the admin server, a separate listener from your HTTP API so that it never needs to be exposed publicly.

## Prometheus Metrics

The framework automatically exposes the `/metrics` endpoint on port 2223 (change it with `server.admin.addr`):

```go
import (
    "butterfly.orx.me/core/observe/otel"
    "github.com/prometheus/client_golang/prometheus"
)

// Get Prometheus registry
registry := otel.PrometheusRegistry()

// Register custom metrics
var (
    requestDuration = prometheus.NewHistogramVec(
        prometheus.HistogramOpts{
            Name: "http_request_duration_seconds",
            Help: "HTTP request latencies in seconds.",
        },
        []string{"method", "endpoint", "status"},
    )
    
    activeUsers = prometheus.NewGauge(
        prometheus.GaugeOpts{
            Name: "active_users_total",
            Help: "Number of active users.",
        },
    )
)

func init() {
    registry.MustRegister(requestDuration)
    registry.MustRegister(activeUsers)
}

// Use metrics
func measureRequest(c *gin.Context) {
    start := time.Now()
    
    c.Next()
    
    duration := time.Since(start).Seconds()
    requestDuration.WithLabelValues(
        c.Request.Method,
        c.FullPath(),
        fmt.Sprintf("%d", c.Writer.Status()),
    ).Observe(duration)
}
```

Access metrics:
```bash
curl http://localhost:2223/metrics
```

### Built-in metrics

The framework already exports these without any code on your side (OpenTelemetry names, as rendered by the Prometheus exporter). No hand-written instrumentation is needed for request rate, errors or latency.

| Metric | Type | Notable labels |
|---|---|---|
| `http_server_request_duration_seconds` | histogram | `http_request_method`, `http_route`, `http_response_status_code` |
| `rpc_server_call_duration_seconds` | histogram | `rpc_method` (`pkg.Service/Method`), `rpc_response_status_code` (`OK`, `INTERNAL`, ...), `error_type` |
| `db_sql_connection_open` | gauge | `pool_name`, `status` (`inuse`, `idle`) |
| `db_sql_connection_max_open` | gauge | `pool_name` (`0` means unlimited) |
| `db_sql_connection_wait_total` | counter | `pool_name` |
| `db_sql_connection_wait_duration_milliseconds_total` | counter | `pool_name` |
| `db_sql_connection_closed_max_idle_total`, `..._closed_max_idle_time_total`, `..._closed_max_lifetime_total` | counter | `pool_name` |
| `target_info` | gauge | `service_name`, `telemetry_sdk_*` |

Streaming RPCs, outbound calls and queues are not instrumented by these metrics.

**Service name.** `target_info{service_name}` is `app.Config.Service`. It does not depend on tracing, so it is correct with `BUTTERFLY_TRACING_DISABLE=true` too, and it takes priority over `OTEL_SERVICE_NAME`.

**SQL pools.** `pool_name` is the key under `store.db` in the core config (`primary` in `store.db.primary`). It is the only label the framework adds: DSNs, credentials, hosts and query text never become labels. A GORM handle from `gorm.GetDB(name)` shares its pool with the SQL store and does not report the pool a second time. A pool opened with `gorm.NewDB(dsn)` has no configured name and reports without `pool_name`.

### PromQL, Grafana and alert examples

OpenTelemetry metrics do not carry the service as a label. Prometheus attaches `job` and `instance` at scrape time, and `target_info` carries the same two labels plus `service_name`, so join on them to filter or group by service:

```promql
# <metric> * on (job, instance) group_left (service_name) target_info{service_name="my-service"}
```

If every service has its own scrape `job`, filtering on `job` is enough and the join is optional. The examples below use `$service` as a Grafana variable (query `label_values(target_info, service_name)`).

HTTP:

```promql
# QPS per route
sum by (http_route) (
  rate(http_server_request_duration_seconds_count[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)

# Error ratio (5xx)
sum(
  rate(http_server_request_duration_seconds_count{http_response_status_code=~"5.."}[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)
/
sum(
  rate(http_server_request_duration_seconds_count[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)

# p99 latency per route
histogram_quantile(0.99, sum by (le, http_route) (
  rate(http_server_request_duration_seconds_bucket[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
))
```

gRPC (treat only server-side failures as errors; `NOT_FOUND`, `INVALID_ARGUMENT` and similar are caller mistakes):

```promql
# QPS per method
sum by (rpc_method) (
  rate(rpc_server_call_duration_seconds_count[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)

# Error ratio
sum(
  rate(rpc_server_call_duration_seconds_count{rpc_response_status_code=~"INTERNAL|UNKNOWN|UNAVAILABLE|DATA_LOSS|DEADLINE_EXCEEDED"}[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)
/
sum(
  rate(rpc_server_call_duration_seconds_count[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
)

# p99 latency per method
histogram_quantile(0.99, sum by (le, rpc_method) (
  rate(rpc_server_call_duration_seconds_bucket[5m])
  * on (job, instance) group_left (service_name) target_info{service_name="$service"}
))
```

SQL connection pools, one series per `pool_name`:

```promql
# Pool utilisation (only pools with a limit)
sum by (pool_name) (db_sql_connection_open{status="inuse"}
  * on (job, instance) group_left (service_name) target_info{service_name="$service"})
/
sum by (pool_name) (db_sql_connection_max_open > 0
  * on (job, instance) group_left (service_name) target_info{service_name="$service"})

# Connection waits per second, and the average wait in milliseconds
sum by (pool_name) (rate(db_sql_connection_wait_total[5m]))
sum by (pool_name) (rate(db_sql_connection_wait_duration_milliseconds_total[5m]))
  / sum by (pool_name) (rate(db_sql_connection_wait_total[5m]))
```

Alert rules:

```yaml
groups:
  - name: core-service
    rules:
      - alert: HTTPHighErrorRatio
        expr: |
          sum by (job, instance) (rate(http_server_request_duration_seconds_count{http_response_status_code=~"5.."}[5m]))
          / sum by (job, instance) (rate(http_server_request_duration_seconds_count[5m])) > 0.05
        for: 10m
        labels: {severity: page}
        annotations:
          summary: "{{ $labels.job }}/{{ $labels.instance }}: more than 5% of HTTP requests fail"

      - alert: HTTPHighLatencyP99
        expr: |
          histogram_quantile(0.99, sum by (le, job, instance) (rate(http_server_request_duration_seconds_bucket[5m]))) > 1
        for: 10m
        labels: {severity: ticket}
        annotations:
          summary: "{{ $labels.job }}/{{ $labels.instance }}: HTTP p99 latency above 1s"

      - alert: GRPCHighErrorRatio
        expr: |
          sum by (job, instance) (rate(rpc_server_call_duration_seconds_count{rpc_response_status_code=~"INTERNAL|UNKNOWN|UNAVAILABLE|DATA_LOSS|DEADLINE_EXCEEDED"}[5m]))
          / sum by (job, instance) (rate(rpc_server_call_duration_seconds_count[5m])) > 0.05
        for: 10m
        labels: {severity: page}
        annotations:
          summary: "{{ $labels.job }}/{{ $labels.instance }}: more than 5% of gRPC calls fail"

      - alert: SQLPoolSaturated
        expr: |
          db_sql_connection_open{status="inuse"} / (db_sql_connection_max_open > 0) > 0.9
        for: 10m
        labels: {severity: ticket}
        annotations:
          summary: "{{ $labels.job }}/{{ $labels.instance }}: SQL pool {{ $labels.pool_name }} is over 90% in use"

      - alert: SQLPoolWaiting
        expr: |
          sum by (job, instance, pool_name) (rate(db_sql_connection_wait_total[5m])) > 1
        for: 10m
        labels: {severity: ticket}
        annotations:
          summary: "{{ $labels.job }}/{{ $labels.instance }}: callers wait for a connection from SQL pool {{ $labels.pool_name }}"
```

The alert rules group by `job` and `instance`. To route or name them by service, add `* on (job, instance) group_left (service_name) target_info` before the comparison and group by `service_name`.

## Health Checks

The admin server (default `:2223`, see `server.admin.addr`) serves two probe endpoints next to `/metrics`:

| Endpoint | Meaning | Status |
|---|---|---|
| `GET /healthz` | Liveness: the process is up. Never looks at dependencies, so a database outage does not get the pod restarted. | Always `200` |
| `GET /readyz` | Readiness: should this instance receive traffic? | `200` or `503` |

`/readyz` depends on the lifecycle state:

- `starting`: initialization has not finished and the servers are not listening yet. Returns `503`.
- `ready`: the dependency checks run. Returns `200` if all pass, `503` if any fails.
- `draining`: shutdown has begun. Returns `503`, so load balancers stop routing here while in-flight requests finish.

```json
{"status":"fail","state":"ready","checks":{"redis/cache":{"status":"ok","duration_ms":1},"sql/main":{"status":"fail","duration_ms":2000}}}
```

Error details are written to the log (only when a check starts failing or recovers) and never put in the response, because they can contain hostnames or credentials.

**Built-in checks** cover every configured Redis (`redis/<name>`), SQL (`sql/<name>`) and Mongo (`mongo/<name>`) client. Note that Mongo and SQL are allowed to start while unreachable (a failed ping at startup is only a warning), so such an instance starts but reports not ready until the dependency comes back. S3 is not checked by default; register your own check if you need one.

**Your own checks** go in `app.Config.HealthChecks`. Names must be unique:

```go
config := &app.Config{
    Service: "my-service",
    HealthChecks: []app.HealthCheck{{
        Name: "payments-api",
        Check: func(ctx context.Context) error {
            // ctx carries the per-check timeout (2s); honor it.
            return paymentsClient.Ping(ctx)
        },
    }},
}
```

Checks run concurrently, each with a 2s timeout, and a check that panics or hangs counts as failed. Results are cached for 1s, so a burst of probes costs one round of pings.

**gRPC:** when `GRPCRegister` is set, the standard `grpc.health.v1.Health` service is registered automatically and reports the same readiness (`SERVING` / `NOT_SERVING`) for every service name, including `Watch`. If your `GRPCRegister` registers its own health service, yours is kept and nothing is added.

**Zero-downtime shutdown:** on a shutdown signal the instance first goes `draining`, then stops the servers. Load balancers need a moment to notice, so you can pause in between:

```yaml
server:
  shutdown_delay: 5s   # default 0; must be smaller than ShutdownTimeout
```

During the delay the servers keep accepting traffic. The delay counts against `ShutdownTimeout` (default 30s).

## OpenTelemetry Tracing

The framework automatically configures OpenTelemetry tracing:

```go
import (
    "go.opentelemetry.io/otel"
    "go.opentelemetry.io/otel/attribute"
)

func processOrder(ctx context.Context, orderID string) error {
    // Create new span
    tracer := otel.Tracer("order-service")
    ctx, span := tracer.Start(ctx, "processOrder")
    defer span.End()
    
    // Add attributes
    span.SetAttributes(
        attribute.String("order.id", orderID),
        attribute.String("order.status", "processing"),
    )
    
    // Call other services
    if err := validateOrder(ctx, orderID); err != nil {
        span.RecordError(err)
        return err
    }
    
    // Add event
    span.AddEvent("order validated")
    
    return nil
}
```

Tracing is on by default and exports over OTLP. Pick the exporter with environment variables (see [Configuration](configuration.md#environment-variables)):

```bash
# OTLP over HTTP
export BUTTERFLY_TRACING_PROVIDER=http
export BUTTERFLY_TRACING_ENDPOINT=localhost:4318

# OTLP over gRPC (the default provider)
export BUTTERFLY_TRACING_PROVIDER=grpc
export BUTTERFLY_TRACING_ENDPOINT=localhost:4317

# No tracing, for local development
export BUTTERFLY_TRACING_DISABLE=true
```

### TLS and headers

A gRPC exporter sends plaintext unless told otherwise, and an HTTP exporter uses HTTPS. Change either with `BUTTERFLY_TRACING_INSECURE`, or configure TLS in detail, and add headers such as a hosted collector's API key:

```bash
# Hosted collector: TLS with the system CAs, plus an API key
export BUTTERFLY_TRACING_PROVIDER=grpc
export BUTTERFLY_TRACING_ENDPOINT=otlp.example.com:4317
export BUTTERFLY_TRACING_INSECURE=false
export BUTTERFLY_TRACING_HEADERS="x-api-key=abc123"

# Private CA, with a client certificate (mutual TLS)
export BUTTERFLY_TRACING_TLS_ENABLED=true
export BUTTERFLY_TRACING_TLS_CA_FILE=/etc/otel/ca.pem
export BUTTERFLY_TRACING_TLS_CERT_FILE=/etc/otel/client.pem
export BUTTERFLY_TRACING_TLS_KEY_FILE=/etc/otel/client-key.pem

# Plaintext OTLP/HTTP to a local collector
export BUTTERFLY_TRACING_PROVIDER=http
export BUTTERFLY_TRACING_ENDPOINT=localhost:4318
export BUTTERFLY_TRACING_INSECURE=true
```

See the [variable reference](configuration.md#environment-variables). Header values are never logged, only their names. Invalid settings, such as TLS enabled together with `BUTTERFLY_TRACING_INSECURE=true`, fail startup.

### Redis and SQL spans omit business values

Spans are exported to your collector, outside the reach of [log redaction](configuration.md#logging-and-secrets), so the framework keeps data out of Redis, `database/sql` and GORM spans by default:

| Client | Exported | Omitted |
|---|---|---|
| Redis (`redis.GetClient`, pipelines too) | span name (the command, or `redis.pipeline <names>`), `db.system`, `server.address`/`server.port`, `db.redis.num_cmd` for pipelines, caller `code.*` attributes, duration, error status | `db.statement` (command, keys, arguments) |
| SQL (`sqldb.GetDB`, and the pool under `gorm.GetDB`) | span name (`sql.conn.query`, `sql.conn.exec`, ...), `db.system.name`, `db.namespace`, duration, error status | `db.query.text` (SQL, including literals and bound values) |
| GORM (`gorm.GetDB`, `gorm.NewDB`) | span name (`<operation> <table>`), `db.operation.name`, `db.collection.name`, `db.query.summary`, `db.rows_affected`, `db.system.name`, `server.address`, duration, error status | `db.query.text` (the statement with bound values expanded into it) |

**Errors.** Driver and Redis error messages often quote the value that failed (a duplicate entry, a key, an argument), so the exception event and the span status description carry a summary instead of the message: the error code for Redis (`redis error: WRONGTYPE`), MySQL (`mysql error: 1062 (23000)`) and PostgreSQL (`postgres error: SQLSTATE 23505`), the fixed text of well-known errors such as `context deadline exceeded`, and the Go type (`exception.type`) for everything else. Only what the span records changes. The error your code receives is the original one, and so is anything you log from it.

Metrics are unchanged. Spans you create yourself with `otel.Tracer` are not filtered.

Sampling is controlled by `otel.trace_sample_ratio` in the config file. See [Configuration](configuration.md#otel). HTTP requests, gRPC calls, Redis, SQL, GORM and Mongo are traced without any code on your side. Trace context is propagated in the W3C `traceparent` header.

## Logging

The framework provides a structured logging system based on Go's `log/slog`. Logging is automatically configured during initialization via the `log` section in the config file.

### Log configuration

Configure logging in your YAML config:

```yaml
log:
  level: "info"        # debug, info, warn/warning, error (default: info)
  format: "json"       # json or text (default: text)
  add_source: false    # include source file/line in log entries
```

### Secrets in logs

Passwords, tokens and DSNs are not logged by the framework, and the global logger masks credential-looking attributes and URI passwords as a safety net. See [Logging and secrets](configuration.md#logging-and-secrets).

### Logger in the context

Use `log.FromContext(ctx)` instead of the global `slog` functions inside handlers. It returns the logger carried by the context, or `slog.Default()` when there is none, so it never returns nil:

```go
import "butterfly.orx.me/core/log"

func handler(c *gin.Context) {
    logger := log.FromContext(c.Request.Context())
    logger.Info("handling request", "path", c.Request.URL.Path)
    // {"msg":"handling request","request_id":"...","trace_id":"...","span_id":"...","path":"/users"}
}
```

For HTTP requests the built-in middleware has already put a logger with `request_id` into the context (see [HTTP](http.md#gin-framework-integration)), and `FromContext` adds the trace ids. In gRPC handlers the context carries the trace ids as well.

To add your own fields for the rest of a call, attach an extended logger and pass the context on:

```go
func processOrder(ctx context.Context, order *Order) error {
    logger := log.FromContext(ctx).With("order_id", order.ID)
    ctx = log.WithLogger(ctx, logger)

    return charge(ctx, order) // log.FromContext(ctx) in charge includes order_id
}
```

### Correlating logs with traces

When the context carries an OpenTelemetry span, `log.FromContext(ctx)` adds `trace_id` and `span_id` to the logger, so you can jump from a log line to its trace (and back). This works for HTTP requests (via the built-in `otelgin` middleware) and gRPC calls, and for any span you start yourself:

```go
func handler(c *gin.Context) {
    ctx := c.Request.Context()
    log.FromContext(ctx).Info("start")           // trace_id=T span_id=A

    ctx, span := tracer.Start(ctx, "load-profile")
    defer span.End()
    log.FromContext(ctx).Info("loading profile") // trace_id=T span_id=B (the child span)
}
```

The ids are read when you call `FromContext`, so call it again after starting a child span. A logger created earlier, or one obtained from `slog.Default()` directly, will not pick up the new span. Without a span in the context, `FromContext` returns the logger unchanged. The attribute names are available as `log.TraceIDKey` and `log.SpanIDKey`.
