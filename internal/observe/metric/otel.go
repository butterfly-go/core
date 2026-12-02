package metric

import (
	"context"
	"fmt"
	"sync"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"

	"butterfly.orx.me/core/internal/runtime"
)

var (
	registry = prom.NewRegistry()

	mu            sync.Mutex
	meterProvider *metric.MeterProvider
)

func PrometheusRegister() *prom.Registry {
	return registry
}

// newResource describes the process for the metrics pipeline. The service name
// is the configured app.Config.Service, which is what becomes
// target_info{service_name=...} on /metrics. It does not depend on tracing
// being initialized (tracing builds its own resource).
func newResource(ctx context.Context) (*resource.Resource, error) {
	opts := []resource.Option{
		resource.WithTelemetrySDK(),
		// OTEL_RESOURCE_ATTRIBUTES and friends, but the configured service
		// name below always wins over OTEL_SERVICE_NAME.
		resource.WithFromEnv(),
	}
	if service := runtime.Service(); service != "" {
		opts = append(opts, resource.WithAttributes(semconv.ServiceName(service)))
	}
	res, err := resource.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("create metrics resource: %w", err)
	}
	return res, nil
}

func Init() error {
	res, err := newResource(context.Background())
	if err != nil {
		return err
	}

	// The exporter embeds a default OpenTelemetry Reader and
	// implements prometheus.Collector, allowing it to be used as
	// both a Reader and Collector.
	exporter, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		return fmt.Errorf("create prometheus exporter: %w", err)
	}

	// Add go runtime metrics and process collectors.
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	provider := metric.NewMeterProvider(metric.WithReader(exporter), metric.WithResource(res))
	otel.SetMeterProvider(provider)

	mu.Lock()
	meterProvider = provider
	mu.Unlock()
	return nil
}

// Shutdown shuts down the OpenTelemetry meter provider. The /metrics HTTP
// endpoint is served by the admin server, which is stopped separately. It is
// safe to call when Init was never called, and safe to call more than once.
func Shutdown(ctx context.Context) error {
	mu.Lock()
	provider := meterProvider
	meterProvider = nil
	mu.Unlock()

	if provider == nil {
		return nil
	}
	if err := provider.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown meter provider: %w", err)
	}
	return nil
}
