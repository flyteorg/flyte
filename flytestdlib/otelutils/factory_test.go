package otelutils

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
)

func TestRegisterTracerProviderWithContext(t *testing.T) {
	ctx := context.Background()
	serviceName := "foo"

	// register tracer provider with no exporters
	err := RegisterProvidersWithContext(ctx, serviceName, defaultConfig)
	assert.Nil(t, err)

	// validate no tracerProviders are registered
	assert.Len(t, tracerProviders, 0)
	assert.Len(t, meterProviders, 0)

	// register tracer provider with all exporters
	fullConfig := Config{
		ExporterType: FileExporter,
		FileConfig: FileConfig{
			Filename: "/dev/null",
		},
		JaegerConfig: JaegerConfig{},
		SamplerConfig: SamplerConfig{
			ParentSampler: AlwaysSample,
		},
	}
	err = RegisterProvidersWithContext(ctx, serviceName, &fullConfig)
	assert.Nil(t, err)

	// validate tracerProvider is registered
	assert.Len(t, tracerProviders, 1)
	assert.Len(t, meterProviders, 1)
}

func TestNewSpan(t *testing.T) {
	ctx := context.TODO()
	_, span := NewSpan(ctx, "bar", "baz/bat")
	span.End()
}

func TestRegisterProvidersWithContextReusesProviders(t *testing.T) {
	ctx := context.Background()
	const serviceName = "ensure-providers-test"
	cfg := Config{
		ExporterType:  FileExporter,
		FileConfig:    FileConfig{Filename: t.TempDir() + "/telemetry.json"},
		SamplerConfig: SamplerConfig{ParentSampler: AlwaysSample},
	}
	t.Cleanup(func() {
		if tp := tracerProviders[serviceName]; tp != nil {
			assert.NoError(t, tp.Shutdown(ctx))
		}
		if mp := meterProviders[serviceName]; mp != nil {
			assert.NoError(t, mp.Shutdown(ctx))
		}
		delete(tracerProviders, serviceName)
		delete(meterProviders, serviceName)
	})
	if !assert.NoError(t, RegisterProvidersWithContext(ctx, serviceName, &cfg)) {
		return
	}
	tp, mp := GetTracerProvider(serviceName), GetMeterProvider(serviceName)
	assert.NoError(t, RegisterProvidersWithContext(ctx, serviceName, &cfg))
	assert.Same(t, tp, GetTracerProvider(serviceName))
	assert.Same(t, mp, GetMeterProvider(serviceName))
}

func instanceIDOf(attrs []attribute.KeyValue) (string, bool) {
	for _, kv := range attrs {
		if kv.Key == semconv.ServiceInstanceIDKey {
			return kv.Value.AsString(), true
		}
	}
	return "", false
}

// Two replicas of one service share service.name, so the resource is the only thing
// that tells their metrics apart.
func TestTelemetryResourceCarriesAnInstanceID(t *testing.T) {
	a := newTelemetryResourceFrom(nil, "actions-service", func() string { return "a" })
	b := newTelemetryResourceFrom(nil, "actions-service", func() string { return "b" })
	idA, okA := instanceIDOf(a.Attributes())
	idB, okB := instanceIDOf(b.Attributes())
	assert.True(t, okA)
	assert.True(t, okB)
	assert.NotEqual(t, idA, idB)
	assert.False(t, a.Equal(b))
}

func TestTelemetryResourceKeepsAnInstanceIDFromTheEnvironment(t *testing.T) {
	fromEnv := []attribute.KeyValue{semconv.ServiceInstanceIDKey.String("actions-0")}
	r := newTelemetryResourceFrom(fromEnv, "actions-service", func() string { return "generated" })
	id, ok := instanceIDOf(r.Attributes())
	assert.True(t, ok)
	assert.Equal(t, "actions-0", id)
	count := 0
	for _, kv := range r.Attributes() {
		if kv.Key == semconv.ServiceInstanceIDKey {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

func TestProcessInstanceIDIsStableAndNotEmpty(t *testing.T) {
	first := processInstanceID()
	assert.NotEmpty(t, first)
	assert.Equal(t, first, processInstanceID())
	id, ok := instanceIDOf(newTelemetryResource("actions-service").Attributes())
	assert.True(t, ok)
	assert.Equal(t, first, id)
}
