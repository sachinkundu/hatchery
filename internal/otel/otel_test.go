package otel

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func testJWT() string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"test-tenant","exp":4102444800,"server_url":"http://127.0.0.1:8091","grpc_broadcast_address":"127.0.0.1:8092"}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte("signature"))
	return header + "." + payload + "." + sig
}

func TestNewInstrumentorMissingToken(t *testing.T) {
	t.Setenv("HATCHET_CLIENT_TOKEN", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	_, err := NewInstrumentor(context.Background(), "hatchery-test", "test")
	if err == nil || !strings.Contains(err.Error(), "Hatchet") {
		t.Fatalf("expected missing token error, got %v", err)
	}
}

func TestNewInstrumentorWithToken(t *testing.T) {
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
