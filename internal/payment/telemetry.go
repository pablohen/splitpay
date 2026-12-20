package payment

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/tax"
)

const scope = "github.com/pablohen/splitpay/internal/payment"

var (
	tracer = otel.Tracer(scope)
	meter  = otel.Meter(scope)

	paymentsCounter = must(meter.Int64Counter("splitpay.payments",
		metric.WithDescription("Payments attempted, by split mode and outcome"), metric.WithUnit("{payment}")))
	withheldCounter = must(meter.Int64Counter("splitpay.tax.withheld",
		metric.WithDescription("Tax withheld by the split and sent to government accounts, in centavos"), metric.WithUnit("{centavo}")))
	creditsCounter = must(meter.Int64Counter("splitpay.credits.used",
		metric.WithDescription("Supplier tax credits used by smart split, in centavos"), metric.WithUnit("{centavo}")))
	settledAmount = must(meter.Int64Histogram("splitpay.payment.total",
		metric.WithDescription("Total paid per settled payment (base + taxes), in centavos"), metric.WithUnit("{centavo}"),
		metric.WithExplicitBucketBoundaries(1_000, 10_000, 100_000, 1_000_000, 10_000_000, 100_000_000)))
)

func must[T any](v T, err error) T {
	if err != nil {
		otel.Handle(err)
	}
	return v
}

// outcomeOf names an error for the payments counter.
func outcomeOf(err error) string {
	var verr ValidationError
	switch {
	case err == nil:
		return "settled"
	case errors.As(err, &verr):
		return "invalid"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ledger.ErrInsufficientFunds):
		return "insufficient_funds"
	case errors.Is(err, ledger.ErrLockTimeout):
		return "busy"
	}
	return "error"
}

// observe records the span outcome and the payment metrics.
func observe(ctx context.Context, span trace.Span, req PayRequest, p Payment, err error) {
	mode := req.Mode
	if mode == "" {
		mode = string(tax.Simple)
	}
	outcome := outcomeOf(err)
	span.SetAttributes(attribute.String("splitpay.outcome", outcome))
	paymentsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("mode", mode), attribute.String("outcome", outcome)))
	if err != nil {
		if outcome == "error" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		return
	}
	s := p.Split
	span.SetAttributes(
		attribute.String("splitpay.payment.id", p.ID),
		attribute.Int64("splitpay.base", int64(s.Base)),
		attribute.Int64("splitpay.total", int64(s.Total)),
		attribute.Int64("splitpay.withheld", int64(s.Withheld())),
		attribute.Int64("splitpay.credit_used", int64(s.CBSCreditUsed+s.IBSCreditUsed)),
		attribute.Int64("splitpay.to_supplier", int64(s.ToSupplier)),
	)
	m := attribute.String("mode", string(s.Mode))
	withheldCounter.Add(ctx, int64(s.WithheldCBS), metric.WithAttributes(m, attribute.String("tax", "cbs")))
	withheldCounter.Add(ctx, int64(s.WithheldIBSUF), metric.WithAttributes(m, attribute.String("tax", "ibs_uf")))
	withheldCounter.Add(ctx, int64(s.WithheldIBSMun), metric.WithAttributes(m, attribute.String("tax", "ibs_mun")))
	creditsCounter.Add(ctx, int64(s.CBSCreditUsed), metric.WithAttributes(attribute.String("tax", "cbs")))
	creditsCounter.Add(ctx, int64(s.IBSCreditUsed), metric.WithAttributes(attribute.String("tax", "ibs")))
	settledAmount.Record(ctx, int64(s.Total), metric.WithAttributes(m))
}
