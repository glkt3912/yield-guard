package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/proto"
)

func TestSetup_StdoutExporter(t *testing.T) {
	// Ensure GOOGLE_CLOUD_PROJECT is unset so stdout exporter is used.
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	ctx := context.Background()
	shutdown, err := Setup(ctx, "test-service", "0.0.1")
	if err != nil {
		t.Fatalf("Setup() returned unexpected error: %v", err)
	}
	if shutdown == nil {
		t.Fatal("Setup() returned nil shutdown function")
	}

	// Global providers should be the real SDK providers after Setup.
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Error("global TracerProvider is not *sdktrace.TracerProvider after Setup")
	}
	if _, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider); !ok {
		t.Error("global MeterProvider is not *sdkmetric.MeterProvider after Setup")
	}

	// First shutdown should succeed.
	if err := shutdown(ctx); err != nil {
		t.Errorf("first shutdown returned error: %v", err)
	}

	// Second shutdown should not panic.
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("second shutdown panicked: %v", r)
		}
	}()
	_ = shutdown(ctx)
}

func TestSetup_InstrumentsInitialised(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	ctx := context.Background()
	shutdown, err := Setup(ctx, "test-service", "0.0.1")
	if err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	defer func() { _ = shutdown(ctx) }()

	// Instruments should be callable without panic after Setup.
	AnalyzeRequestsTotal.Add(ctx, 1)
	MLITAPILatencyHistogram.Record(ctx, 42.5)
	MLITCacheHits.Add(ctx, 1)
	MLITCacheMisses.Add(ctx, 1)
}

func TestNewOTLPMetricExporter_SendsAuthenticatedMetrics(t *testing.T) {
	type request struct {
		path, auth string
		body       []byte
	}
	got := make(chan request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- request{r.URL.Path, r.Header.Get("Authorization"), body}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()

	ctx := context.Background()
	exporter, err := newOTLPMetricExporter(ctx, srv.URL+"/v1/metrics",
		oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	if err != nil {
		t.Fatalf("newOTLPMetricExporter() error: %v", err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
	counter, err := mp.Meter("test").Int64Counter("mlit.cache.hits")
	if err != nil {
		t.Fatalf("Int64Counter() error: %v", err)
	}
	counter.Add(ctx, 1)
	if err := mp.Shutdown(ctx); err != nil { // flushes synchronously
		t.Fatalf("Shutdown() error: %v", err)
	}

	req := <-got
	if req.path != "/v1/metrics" {
		t.Errorf("path = %q, want /v1/metrics", req.path)
	}
	if req.auth != "Bearer test-token" {
		t.Errorf("Authorization = %q, want bearer token", req.auth)
	}
	var payload colmetricpb.ExportMetricsServiceRequest
	if err := proto.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("unmarshal OTLP body: %v", err)
	}
	if name := payload.GetResourceMetrics()[0].GetScopeMetrics()[0].GetMetrics()[0].GetName(); name != "mlit.cache.hits" {
		t.Errorf("metric name = %q, want mlit.cache.hits", name)
	}
}
