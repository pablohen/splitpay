package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestTraceHandlerAddsIDs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(TraceHandler{slog.NewJSONHandler(&buf, nil)}).With("svc", "x")

	ctx, span := sdktrace.NewTracerProvider().Tracer("t").Start(context.Background(), "op")
	log.InfoContext(ctx, "hello")
	span.End()

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["trace_id"] != span.SpanContext().TraceID().String() || rec["svc"] != "x" {
		t.Fatalf("record %v", rec)
	}

	buf.Reset()
	log.Info("no span")
	if bytes.Contains(buf.Bytes(), []byte("trace_id")) {
		t.Fatal("trace_id without a span")
	}
}

func TestSetupIsNoopWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	shutdown, on, err := Setup(context.Background(), "s", "v")
	if err != nil || on {
		t.Fatalf("on=%v err=%v", on, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFanoutWritesToAll(t *testing.T) {
	var a, b bytes.Buffer
	log := slog.New(Fanout{slog.NewJSONHandler(&a, nil), slog.NewTextHandler(&b, nil)}).With("k", "v")
	log.Info("both")
	if !bytes.Contains(a.Bytes(), []byte(`"k":"v"`)) || !bytes.Contains(b.Bytes(), []byte("k=v")) {
		t.Fatalf("a=%q b=%q", a.String(), b.String())
	}
}
