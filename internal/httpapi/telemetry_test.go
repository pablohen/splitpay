package httpapi_test

import (
	"net/http"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pablohen/splitpay/internal/payment"
)

// A payment request must produce one trace: the HTTP server span, the
// domain span and the ledger spans under it, plus the SQL spans.
func TestPaymentIsTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep", map[string]int{"amount": 50_000}, nil)

	var p payment.Payment
	if res := c.do("POST", "/payments", "pay", map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000, "mode": "smart"}, &p); res.StatusCode != http.StatusCreated {
		t.Fatalf("pay: %d", res.StatusCode)
	}

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range rec.Ended() {
		byName[s.Name()] = s
	}
	root, ok := byName["POST /payments"]
	if !ok {
		names := []string{}
		for n := range byName {
			names = append(names, n)
		}
		t.Fatalf("no server span named after the route; got %v", names)
	}
	settle := byName["payment.settle"]
	if settle == nil {
		t.Fatal("no payment.settle span")
	}
	for _, name := range []string{"payment.settle", "ledger.lock", "ledger.post"} {
		s := byName[name]
		if s == nil || s.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("%s missing or in another trace", name)
		}
	}
	attrs := map[string]any{}
	for _, kv := range settle.Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	if attrs["splitpay.outcome"] != "settled" || attrs["splitpay.payment.id"] != p.ID || attrs["splitpay.total"] != int64(10_100) {
		t.Fatalf("settle attributes %v", attrs)
	}
	sql := 0
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() == root.SpanContext().TraceID() && s.Parent().IsValid() && s.InstrumentationScope().Name != "" &&
			s.InstrumentationScope().Name != "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp" &&
			s.Name() != "payment.settle" && s.Name() != "ledger.lock" && s.Name() != "ledger.post" {
			sql++
		}
	}
	if sql == 0 {
		t.Error("no SQL spans in the payment trace")
	}
}
