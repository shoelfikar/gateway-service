package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

// callTimeout is longer than the 30 seconds that payment-service needs at most
// for a provider and its database.
const callTimeout = 35 * time.Second

// methods are the ones a merchant can ask for, with their limits at Xendit. The
// limits at Midtrans are the same or wider. Those at DOKU too, except that its
// sandbox refuses exactly 20,000,000 for DANA and ShopeePay, and more than
// 10,000,000 for OVO.
// https://docs.midtrans.com/docs/is-there-a-minimum-and-maximum-transaction-value-that-i-can-charge-with-midtrans
var methods = map[string]struct {
	id       commonv1.Method
	min, max int64
}{
	"qris":      {commonv1.Method_METHOD_QRIS, 1, 10_000_000},    // https://docs.xendit.co/docs/qris
	"va":        {commonv1.Method_METHOD_VA, 10_000, 50_000_000}, // https://docs.xendit.co/docs/bca-virtual-account
	"ovo":       {commonv1.Method_METHOD_OVO, 100, 20_000_000},   // https://docs.xendit.co/docs/ovo
	"dana":      {commonv1.Method_METHOD_DANA, 100, 20_000_000},  // the sandbox refuses other amounts for both wallets
	"shopeepay": {commonv1.Method_METHOD_SHOPEEPAY, 1, 20_000_000},
}

// mobile is an Indonesian mobile number. Xendit accepts any number, also one
// that is too short, and then the customer waits for a request that never comes.
var mobile = regexp.MustCompile(`^(?:\+62|62|0)(8[1-9][0-9]{7,10})$`)

type api struct {
	merchantOf  func(ctx context.Context, key string) (string, error)
	admins      sessions
	payments    paymentv1.PaymentServiceClient
	providers   providerv1.ProviderServiceClient
	checkoutURL string // the token of the payment comes after it
}

// sessions is what the admin routes need from admins.
type sessions interface {
	login(ctx context.Context, email, password string) (token string, expires time.Time, err error)
	owner(ctx context.Context, token string) (adminID string, err error)
	logout(ctx context.Context, token string) error
	emails(ctx context.Context) (byID map[string]string, err error)
}

func (a *api) routes(mux *http.ServeMux) {
	mux.Handle("POST /v1/payments", a.authenticated(a.merchantOf, a.createPayment))
	mux.Handle("GET /v1/payments/{id}", a.authenticated(a.merchantOf, a.getPayment))
	mux.Handle("POST /v1/payments/{id}/refunds", a.authenticated(a.merchantOf, a.createRefund))
	mux.HandleFunc("GET /v1/checkout/{token}", a.getCheckout)

	mux.HandleFunc("POST /v1/admin/session", a.startSession)
	mux.HandleFunc("DELETE /v1/admin/session", a.endSession)
	mux.Handle("GET /v1/admin/openapi.yaml", a.authenticated(a.admins.owner, a.adminOpenAPI))
	mux.Handle("GET /v1/admin/payments", a.authenticated(a.admins.owner, a.adminListPayments))
	mux.Handle("GET /v1/admin/payments/{id}", a.authenticated(a.admins.owner, a.adminGetPayment))
	mux.Handle("POST /v1/admin/payments/{id}/refunds", a.authenticated(a.admins.owner, a.adminCreateRefund))
	mux.Handle("POST /v1/admin/payments/{id}/refunds/{refund}/decision", a.authenticated(a.admins.owner, a.adminDecideRefund))
	mux.Handle("GET /v1/admin/reviews", a.authenticated(a.admins.owner, a.adminListReviews))
	mux.Handle("POST /v1/admin/reviews/{id}/done", a.authenticated(a.admins.owner, a.adminCloseReview))
	mux.Handle("GET /v1/admin/methods", a.authenticated(a.admins.owner, a.adminListMethods))
	mux.Handle("POST /v1/admin/methods/{method}", a.authenticated(a.admins.owner, a.adminUpdateMethod))
	mux.Handle("GET /v1/admin/audit-logs", a.authenticated(a.admins.owner, a.adminListAuditLogs))
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

// authenticated passes on who owns the API key or the session in the request.
func (a *api) authenticated(ownerOf func(ctx context.Context, token string) (string, error), next func(w http.ResponseWriter, r *http.Request, owner string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
		defer cancel()
		ctx, span := otel.Tracer("gateway-service").Start(ctx, r.Pattern)
		defer span.End()
		owner, err := ownerOf(ctx, bearer(r))
		if errors.Is(err, errNoMerchant) || errors.Is(err, errNoSession) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "cannot check an API key or a session", "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
			return
		}
		next(w, r.WithContext(ctx), owner)
	})
}

// readIdempotent reads the Idempotency-Key and the JSON body into v. The hash
// covers the request, so that a key cannot be used for two different ones. If it
// is false, the answer has been written.
func readIdempotent(w http.ResponseWriter, r *http.Request, v any, fields string) (key string, hash []byte, ok bool) {
	bad := func(message string) (string, []byte, bool) {
		writeError(w, http.StatusBadRequest, "invalid_request", message)
		return "", nil, false
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || len(keys[0]) < 1 || len(keys[0]) > 255 || strings.ContainsFunc(keys[0], func(c rune) bool { return c < ' ' || c > '~' }) {
		return bad("send one Idempotency-Key header with 1 to 255 ASCII characters")
	}
	// A client that sends its body slowly must not hold a connection for long.
	conn := http.NewResponseController(w)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return bad("the body is too large or incomplete")
	}
	_ = conn.SetReadDeadline(time.Time{})

	d := json.NewDecoder(strings.NewReader(string(body)))
	d.DisallowUnknownFields() // a misspelled field must not be ignored
	if err := d.Decode(v); err != nil {
		return bad("the body must be a JSON object with " + fields)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return bad("the body has more than one JSON value")
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %s\n%s", r.Method, r.URL.Path, body))
	return keys[0], sum[:], true
}

func (a *api) createPayment(w http.ResponseWriter, r *http.Request, merchantID string) {
	bad := func(message string) { writeError(w, http.StatusBadRequest, "invalid_request", message) }
	var in struct {
		OrderReference string `json:"order_reference"`
		AmountIDR      int64  `json:"amount_idr"`
		Method         string `json:"method"`
		CustomerPhone  string `json:"customer_phone"`
	}
	key, hash, ok := readIdempotent(w, r, &in, "order_reference, amount_idr as a whole number, method, and customer_phone for ovo")
	if !ok {
		return
	}
	method, known := methods[in.Method]
	switch {
	case in.OrderReference == "" || utf8.RuneCountInString(in.OrderReference) > 100 || strings.ContainsFunc(in.OrderReference, unicode.IsControl):
		bad("order_reference must have 1 to 100 characters")
		return
	case !known:
		bad("method must be qris, va, ovo, dana or shopeepay")
		return
	case in.AmountIDR < method.min || in.AmountIDR > method.max:
		bad(fmt.Sprintf("amount_idr must be %d to %d for %s", method.min, method.max, in.Method))
		return
	case method.id != commonv1.Method_METHOD_OVO && in.CustomerPhone != "":
		bad("customer_phone is only for ovo")
		return
	}
	phone := ""
	if method.id == commonv1.Method_METHOD_OVO {
		m := mobile.FindStringSubmatch(in.CustomerPhone)
		if m == nil {
			bad("customer_phone must be an Indonesian mobile number such as 081234567890")
			return
		}
		phone = "+62" + m[1]
	}

	res, err := a.payments.CreatePayment(r.Context(), &paymentv1.CreatePaymentRequest{
		MerchantId: merchantID, IdempotencyKey: key, RequestHash: hash,
		OrderReference: in.OrderReference, AmountIdr: in.AmountIDR, Method: method.id, CustomerPhone: phone,
	})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	slog.InfoContext(telemetry.With(r.Context(), "payment_id", res.GetPayment().GetId()), "payment created", "replayed", res.GetReplayed())
	if res.GetReplayed() {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, http.StatusCreated, a.render(res.GetPayment()))
}

func (a *api) getPayment(w http.ResponseWriter, r *http.Request, merchantID string) {
	res, err := a.payments.GetPayment(r.Context(), &paymentv1.GetPaymentRequest{MerchantId: merchantID, PaymentId: strings.ToValidUTF8(r.PathValue("id"), "")})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a.render(res.GetPayment()))
}

type paymentJSON struct {
	ID             string        `json:"id"`
	OrderReference string        `json:"order_reference"`
	AmountIDR      int64         `json:"amount_idr"`
	Status         string        `json:"status"`
	CheckoutURL    string        `json:"checkout_url"`
	CreatedAt      time.Time     `json:"created_at"`
	ExpiresAt      time.Time     `json:"expires_at"`
	Attempts       []attemptJSON `json:"attempts"`
	Refunds        []refundJSON  `json:"refunds"`
}

type attemptJSON struct {
	ID               string    `json:"id"`
	Method           string    `json:"method"`
	Provider         string    `json:"provider"`
	Status           string    `json:"status"`
	NotCreatedReason string    `json:"not_created_reason,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// enumName gives METHOD_VA the name va.
func enumName(enum fmt.Stringer, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(enum.String(), prefix))
}

func (a *api) render(p *paymentv1.Payment) paymentJSON {
	out := paymentJSON{
		ID: p.GetId(), OrderReference: p.GetOrderReference(), AmountIDR: p.GetAmountIdr(), Status: enumName(p.GetStatus(), "PAYMENT_STATUS_"),
		CheckoutURL: a.checkoutURL + p.GetCheckoutToken(), CreatedAt: p.GetCreatedAt().AsTime(), ExpiresAt: p.GetExpiresAt().AsTime(), Refunds: []refundJSON{},
	}
	for _, t := range p.GetAttempts() {
		j := attemptJSON{
			ID: t.GetId(), Method: enumName(t.GetMethod(), "METHOD_"), Provider: enumName(t.GetProvider(), "PROVIDER_"), Status: enumName(t.GetStatus(), "ATTEMPT_STATUS_"),
			CreatedAt: t.GetCreatedAt().AsTime(), ExpiresAt: t.GetExpiresAt().AsTime(),
		}
		if t.GetNotCreatedReason() != paymentv1.NotCreatedReason_NOT_CREATED_REASON_UNSPECIFIED {
			j.NotCreatedReason = enumName(t.GetNotCreatedReason(), "NOT_CREATED_REASON_")
		}
		out.Attempts = append(out.Attempts, j)
	}
	for _, f := range p.GetRefunds() {
		out.Refunds = append(out.Refunds, renderRefund(f))
	}
	return out
}

// writeCallError turns an error of payment-service into an HTTP answer.
func writeCallError(w http.ResponseWriter, r *http.Request, err error) {
	s := status.Convert(err)
	for _, d := range s.Details() {
		info, ok := d.(*errdetails.ErrorInfo)
		if !ok {
			continue
		}
		switch info.GetReason() {
		case paymentv1.ErrorReason_ERROR_REASON_ORDER_REFERENCE_USED.String():
			writeJSON(w, http.StatusConflict, errorJSON{errorBody{"order_reference_used", "this order already has a payment", info.GetMetadata()["payment_id"]}})
			return
		case paymentv1.ErrorReason_ERROR_REASON_REQUEST_IN_PROGRESS.String():
			w.Header().Set("Retry-After", "2")
			writeError(w, http.StatusConflict, "request_in_progress", "the first request with this Idempotency-Key is not finished")
			return
		case paymentv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED.String():
			writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reused", "this Idempotency-Key belongs to a different request")
			return
		case paymentv1.ErrorReason_ERROR_REASON_PROVIDERS_UNAVAILABLE.String():
			writeError(w, http.StatusServiceUnavailable, "providers_unavailable", "no payment provider is available, repeat the request with the same Idempotency-Key")
			return
		case paymentv1.ErrorReason_ERROR_REASON_NOT_REFUNDABLE.String():
			writeError(w, http.StatusUnprocessableEntity, "not_refundable", "there is no paid attempt that can be refunded, and va and ovo have no refunds")
			return
		case paymentv1.ErrorReason_ERROR_REASON_ATTEMPT_ID_REQUIRED.String():
			writeError(w, http.StatusUnprocessableEntity, "attempt_id_required", "several attempts of this payment are paid, choose one with attempt_id")
			return
		case paymentv1.ErrorReason_ERROR_REASON_REFUND_TOO_LARGE.String():
			writeError(w, http.StatusUnprocessableEntity, "refund_too_large", "at most "+info.GetMetadata()["refundable_idr"]+" can still be refunded")
			return
		case paymentv1.ErrorReason_ERROR_REASON_FULL_REFUND_ONLY.String():
			writeError(w, http.StatusUnprocessableEntity, "full_refund_only", "the provider only refunds the whole amount of "+info.GetMetadata()["refundable_idr"])
			return
		case paymentv1.ErrorReason_ERROR_REASON_REFUNDS_OFF.String():
			writeError(w, http.StatusUnprocessableEntity, "refunds_off", "refunds are switched off for this method at this provider")
			return
		case paymentv1.ErrorReason_ERROR_REASON_REFUND_IN_PROGRESS.String():
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusConflict, "refund_in_progress", "another refund of this payment is not finished")
			return
		case paymentv1.ErrorReason_ERROR_REASON_REFUND_NOT_READY.String():
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusConflict, "refund_not_ready", "the provider cannot refund this payment yet")
			return
		case paymentv1.ErrorReason_ERROR_REASON_REFUND_NOT_IN_REVIEW.String():
			writeError(w, http.StatusConflict, "refund_not_in_review", "this refund does not wait for a decision, load the payment again")
			return
		case paymentv1.ErrorReason_ERROR_REASON_HANDLED_OUTSIDE.String():
			writeError(w, http.StatusConflict, "handled_outside", "an admin already handled this money outside the system")
			return
		case paymentv1.ErrorReason_ERROR_REASON_REVIEW_DONE.String():
			writeError(w, http.StatusConflict, "review_done", "this review is done already, load the list again")
			return
		}
	}
	switch s.Code() {
	case codes.NotFound:
		writeError(w, http.StatusNotFound, "not_found", "no such payment")
	case codes.Unavailable, codes.DeadlineExceeded:
		slog.WarnContext(r.Context(), "payment-service is not available", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later, with the same Idempotency-Key")
	default:
		slog.ErrorContext(r.Context(), "payment-service failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "try again later, with the same Idempotency-Key")
	}
}

type errorJSON struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	PaymentID string `json:"payment_id,omitempty"`
}

func writeError(w http.ResponseWriter, code int, name, message string) {
	writeJSON(w, code, errorJSON{errorBody{Code: name, Message: message}})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // the client is gone if this fails
}
