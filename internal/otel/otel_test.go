package otel

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"hatchery/internal/langfuse"
)

func testJWT() string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"test-tenant","exp":4102444800,"server_url":"http://127.0.0.1:8091","grpc_broadcast_address":"127.0.0.1:8092"}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte("signature"))
	return header + "." + payload + "." + sig
}

func clearLangfuseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("LANGFUSE_PUBLIC_KEY", "")
	t.Setenv("LANGFUSE_SECRET_KEY", "")
	t.Setenv("HATCHERY_LANGFUSE_BASE_URL", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
}

func TestNewInstrumentorMissingToken(t *testing.T) {
	clearLangfuseEnv(t)
	t.Setenv("HATCHET_CLIENT_TOKEN", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	_, err := NewInstrumentor(context.Background(), "hatchery-test", "test")
	if err == nil || !strings.Contains(err.Error(), "Hatchet") {
		t.Fatalf("expected missing token error, got %v", err)
	}
}

func TestNewInstrumentorWithToken(t *testing.T) {
	clearLangfuseEnv(t)
	t.Setenv("HATCHET_CLIENT_TOKEN", testJWT())
	t.Setenv("HATCHET_CLIENT_TLS_STRATEGY", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	inst, err := NewInstrumentor(context.Background(), "hatchery-test", "test")
	if err != nil {
		t.Fatalf("NewInstrumentor() error = %v", err)
	}
	if inst == nil {
		t.Fatal("NewInstrumentor() returned nil")
	}
	if err := inst.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestNewInstrumentorExportsDirectToLangfuseV4(t *testing.T) {
	pk := "pk-lf-" + "otelTestPub"
	sk := "sk-lf-" + "otelTestSec"
	wantAuth := langfuse.BasicAuthHeader(pk, sk)

	var (
		mu          sync.Mutex
		gotPath     string
		gotAuth     string
		gotVersion  string
		gotBodySize int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("x-langfuse-ingestion-version")
		gotBodySize += len(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("HATCHET_CLIENT_TOKEN", testJWT())
	t.Setenv("HATCHET_CLIENT_TLS_STRATEGY", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4317")
	t.Setenv("HATCHERY_LANGFUSE_BASE_URL", srv.URL)
	t.Setenv("LANGFUSE_PUBLIC_KEY", pk)
	t.Setenv("LANGFUSE_SECRET_KEY", sk)

	inst, err := NewInstrumentor(context.Background(), "hatchery", "homedesktop")
	if err != nil {
		t.Fatalf("NewInstrumentor() error = %v", err)
	}

	if tp, ok := inst.TracerProvider().(*sdktrace.TracerProvider); ok {
		tracer := tp.Tracer("hatchery-test")
		_, span := tracer.Start(context.Background(), "agy.propose")
		span.SetAttributes(
			attribute.String("langfuse.observation.type", "agent"),
			attribute.String("langfuse.observation.input", "redacted prompt"),
		)
		span.End()
		flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = tp.ForceFlush(flushCtx)
		cancel()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	_ = inst.Shutdown(shutdownCtx)
	cancel()

	// Also verify customProvider cleanup path when Hatchet token is missing.
	t.Setenv("HATCHET_CLIENT_TOKEN", "")
	if _, err := NewInstrumentor(context.Background(), "hatchery", "homedesktop"); err == nil {
		t.Fatal("expected missing Hatchet token error even when external exporters are configured")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/api/public/otel/v1/traces" {
		t.Fatalf("gotPath = %q, want /api/public/otel/v1/traces", gotPath)
	}
	if gotAuth != wantAuth {
		t.Fatalf("gotAuth = %q, want %q", gotAuth, wantAuth)
	}
	if gotVersion != "4" {
		t.Fatalf("x-langfuse-ingestion-version = %q, want 4", gotVersion)
	}
	if gotBodySize == 0 {
		t.Fatal("expected non-empty OTLP protobuf trace payload")
	}

	if _, err := NewLangfuseExporter(context.Background(), langfuse.Config{}); err == nil {
		t.Fatal("expected error for missing keys in NewLangfuseExporter")
	}
}
