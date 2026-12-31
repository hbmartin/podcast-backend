package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

func TestInitTraceSampling(t *testing.T) {
	unsampledParent := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{1},
		Remote:  true,
	}))

	tests := []struct {
		name        string
		sampler     string
		samplerArg  string
		parent      context.Context
		wantSampled bool
	}{
		{name: "defaults to sampling everything", parent: context.Background(), wantSampled: true},
		{name: "default ignores an unsampled inbound parent", parent: unsampledParent, wantSampled: true},
		{name: "blank sampler keeps the default", sampler: "  ", parent: unsampledParent, wantSampled: true},
		{name: "always_off is honored", sampler: "always_off", parent: context.Background(), wantSampled: false},
		{name: "zero ratio is honored", sampler: "traceidratio", samplerArg: "0", parent: context.Background(), wantSampled: false},
		{name: "full ratio is honored", sampler: "traceidratio", samplerArg: "1", parent: context.Background(), wantSampled: true},
		{name: "parent-based sampler is honored", sampler: "parentbased_always_on", parent: unsampledParent, wantSampled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(collector.Close)

			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL)
			t.Setenv("OTEL_SERVICE_NAME", "telemetry-test")
			t.Setenv("OTEL_TRACES_SAMPLER", tt.sampler)
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tt.samplerArg)

			previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
			t.Cleanup(func() {
				otel.SetTracerProvider(previousProvider)
				otel.SetTextMapPropagator(previousPropagator)
			})

			shutdown, enabled, err := Init(context.Background())
			require.NoError(t, err)
			require.True(t, enabled)
			t.Cleanup(func() { assert.NoError(t, shutdown(context.Background())) })

			_, span := otel.Tracer("telemetry-test").Start(tt.parent, "request")
			defer span.End()
			assert.Equal(t, tt.wantSampled, span.SpanContext().IsSampled())
		})
	}
}
