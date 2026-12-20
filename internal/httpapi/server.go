// Package httpapi exposes the simulator over HTTP/JSON.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/money"
	"github.com/pablohen/splitpay/internal/payment"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/tax"
)

const maxBody = 64 << 10

var replays, _ = otel.Meter("github.com/pablohen/splitpay/internal/httpapi").Int64Counter("splitpay.idempotency.replays",
	metric.WithDescription("Mutations answered from a stored idempotent response"), metric.WithUnit("{request}"))

// Server handles the API.
type Server struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	mux     *http.ServeMux
	handler http.Handler
}

// New wires the routes.
func New(pool *pgxpool.Pool, log *slog.Logger) *Server {
	s := &Server{pool: pool, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", s.health)
	s.mux.HandleFunc("GET /profiles", s.profiles)
	s.mux.HandleFunc("POST /participants", s.createParticipant)
	s.mux.HandleFunc("GET /participants/{id}", s.getParticipant)
	s.mux.HandleFunc("GET /participants/{id}/balances", s.getBalances)
	s.mux.HandleFunc("GET /participants/{id}/statement", s.getStatement)
	s.mux.HandleFunc("POST /participants/{id}/deposits", s.deposit)
	s.mux.HandleFunc("POST /payments", s.pay)
	s.mux.HandleFunc("GET /payments/{id}", s.getPayment)
	s.mux.HandleFunc("GET /reconciliation", s.reconcile)

	// otelhttp opens the server span (continuing a caller's traceparent),
	// the access log runs inside it so log lines carry the trace_id, and the
	// route middleware names the span after the matched pattern.
	s.handler = otelhttp.NewHandler(s.accessLog(otelhttp.RouteMiddleware(s.mux)), "http.server",
		otelhttp.WithRouteTracking(),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method
		}),
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" }),
	)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.InfoContext(r.Context(), "request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"ms", time.Since(start).Milliseconds(), "replayed", rec.Header().Get("Idempotent-Replayed") != "")
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// --- handlers ---

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.pool.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("database unavailable"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) profiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, tax.Profiles())
}

func (s *Server) createParticipant(w http.ResponseWriter, r *http.Request) {
	var in payment.NewParticipant
	s.mutation(w, r, "participants", &in, func(ctx context.Context, tx pgx.Tx) (int, any, error) {
		p, err := payment.CreateParticipant(ctx, tx, in)
		return outcome(http.StatusCreated, p, err)
	})
}

func (s *Server) getParticipant(w http.ResponseWriter, r *http.Request) {
	var p payment.Participant
	err := s.read(r, func(q ledger.Querier) (err error) {
		p, err = payment.GetParticipant(r.Context(), q, r.PathValue("id"))
		return err
	})
	s.respond(r.Context(), w, http.StatusOK, p, err)
}

func (s *Server) getBalances(w http.ResponseWriter, r *http.Request) {
	var b payment.Balances
	err := s.read(r, func(q ledger.Querier) (err error) {
		b, err = payment.GetBalances(r.Context(), q, r.PathValue("id"))
		return err
	})
	s.respond(r.Context(), w, http.StatusOK, b, err)
}

func (s *Server) getStatement(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	accounts := map[string]string{"wallet": ledger.Wallet(id), "cbs_credit": ledger.CBSCredit(id), "ibs_credit": ledger.IBSCredit(id)}
	name := r.URL.Query().Get("account")
	if name == "" {
		name = "wallet"
	}
	account, ok := accounts[name]
	if !ok {
		writeJSON(w, http.StatusBadRequest, errBody("account deve ser wallet, cbs_credit ou ibs_credit"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var lines []ledger.Line
	err := s.read(r, func(q ledger.Querier) error {
		if _, err := payment.GetParticipant(r.Context(), q, id); err != nil {
			return err
		}
		var err error
		lines, err = ledger.Statement(r.Context(), q, account, limit)
		return err
	})
	if lines == nil {
		lines = []ledger.Line{}
	}
	s.respond(r.Context(), w, http.StatusOK, map[string]any{"account": account, "lines": lines}, err)
}

func (s *Server) deposit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Amount money.Cents `json:"amount"`
	}
	id := r.PathValue("id")
	s.mutation(w, r, "deposits:"+id, &in, func(ctx context.Context, tx pgx.Tx) (int, any, error) {
		entry, err := payment.Deposit(ctx, tx, id, in.Amount)
		if err != nil {
			return outcome(0, nil, err)
		}
		b, err := payment.GetBalances(ctx, tx, id)
		return outcome(http.StatusCreated, map[string]any{"entry_id": entry, "balances": b}, err)
	})
}

func (s *Server) pay(w http.ResponseWriter, r *http.Request) {
	var in payment.PayRequest
	s.mutation(w, r, "payments", &in, func(ctx context.Context, tx pgx.Tx) (int, any, error) {
		p, err := payment.Pay(ctx, tx, in)
		return outcome(http.StatusCreated, p, err)
	})
}

func (s *Server) getPayment(w http.ResponseWriter, r *http.Request) {
	var p payment.Payment
	err := s.read(r, func(q ledger.Querier) (err error) {
		p, err = payment.GetPayment(r.Context(), q, r.PathValue("id"))
		return err
	})
	s.respond(r.Context(), w, http.StatusOK, p, err)
}

func (s *Server) reconcile(w http.ResponseWriter, r *http.Request) {
	rep, err := ledger.Reconcile(r.Context(), s.pool)
	status := http.StatusOK
	if err == nil && !rep.OK {
		status = http.StatusConflict
	}
	s.respond(r.Context(), w, status, rep, err)
}

// --- plumbing ---

// mutation decodes the body into in, requires an Idempotency-Key, and runs
// fn exactly once for that key inside one transaction.
func (s *Server) mutation(w http.ResponseWriter, r *http.Request, scope string, in any,
	fn func(context.Context, pgx.Tx) (int, any, error),
) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 255 {
		writeJSON(w, http.StatusBadRequest, errBody("header Idempotency-Key é obrigatório (até 255 caracteres)"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, errBody("body muito grande"))
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody("JSON inválido: "+err.Error()))
		return
	}

	ctx := r.Context()
	var res result
	err = store.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		res, err = idempotent(ctx, tx, scope, key, raw, func(sp pgx.Tx) (int, any, error) {
			return fn(ctx, sp)
		})
		return err
	})
	switch {
	case errors.Is(err, errKeyReused):
		writeJSON(w, http.StatusUnprocessableEntity, errBody(err.Error()))
	case errors.Is(err, store.ErrPoolBusy):
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, errBody("servidor sobrecarregado; tente de novo com a mesma Idempotency-Key"))
	case errors.Is(err, ledger.ErrLockTimeout):
		// Transient: the whole transaction, idempotency key included, was
		// rolled back, so retrying with the same key is safe and will run.
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, errBody("conta ocupada por outro pagamento; tente de novo com a mesma Idempotency-Key"))
	case err != nil:
		s.log.ErrorContext(ctx, "mutation failed", "scope", scope, "err", err)
		writeJSON(w, http.StatusInternalServerError, errBody("erro interno"))
	default:
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("idempotency.replayed", res.replayed))
		if res.replayed {
			replays.Add(ctx, 1, metric.WithAttributes(attribute.String("scope", scopeKind(scope))))
			w.Header().Set("Idempotent-Replayed", "true")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(res.status)
		_, _ = w.Write(res.body)
	}
}

// outcome turns a domain result into (status, body, err): known errors
// become 4xx responses, anything else is returned as an internal error.
func outcome(okStatus int, v any, err error) (int, any, error) {
	if err == nil {
		return okStatus, v, nil
	}
	if status := statusFor(err); status != 0 {
		return status, errBody(err.Error()), nil
	}
	return 0, nil, err
}

func statusFor(err error) int {
	var verr payment.ValidationError
	switch {
	case errors.As(err, &verr):
		return http.StatusBadRequest
	case errors.Is(err, payment.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, payment.ErrDuplicateCNPJ):
		return http.StatusConflict
	case errors.Is(err, ledger.ErrInsufficientFunds):
		return http.StatusUnprocessableEntity
	}
	return 0
}

// read runs fn on one pool connection, bounded by the acquire timeout.
func (s *Server) read(r *http.Request, fn func(ledger.Querier) error) error {
	return store.WithConn(r.Context(), s.pool, func(conn *pgxpool.Conn) error { return fn(conn) })
}

func (s *Server) respond(ctx context.Context, w http.ResponseWriter, okStatus int, v any, err error) {
	if err == nil {
		writeJSON(w, okStatus, v)
		return
	}
	if errors.Is(err, store.ErrPoolBusy) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, errBody("servidor sobrecarregado; tente de novo"))
		return
	}
	if status := statusFor(err); status != 0 {
		writeJSON(w, status, errBody(err.Error()))
		return
	}
	s.log.ErrorContext(ctx, "request failed", "err", err)
	writeJSON(w, http.StatusInternalServerError, errBody("erro interno"))
}

func errBody(msg string) map[string]string { return map[string]string{"error": msg} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// scopeKind drops the per-participant suffix so metric labels stay bounded.
func scopeKind(scope string) string {
	if i := strings.IndexByte(scope, ':'); i >= 0 {
		return scope[:i]
	}
	return scope
}
