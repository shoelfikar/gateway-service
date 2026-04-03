package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

// checkoutJSON is all that a customer may see. Providers and IDs stay out of it.
type checkoutJSON struct {
	State          string    `json:"state"`
	OrderReference string    `json:"order_reference"`
	AmountIDR      int64     `json:"amount_idr"`
	ExpiresAt      time.Time `json:"expires_at"`
	QRString       string    `json:"qr_string,omitempty"`
}

const (
	statePaid        = "paid"
	stateReady       = "ready"       // qr_string can be paid
	statePreparing   = "preparing"   // a code is on its way
	stateUnavailable = "unavailable" // no code will come
	stateExpired     = "expired"     // money can still arrive and settle it
)

// getCheckout needs no API key, because the token in the address cannot be
// guessed.
func (a *api) getCheckout(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// The pattern has no token in it.
	ctx, span := otel.Tracer("gateway-service").Start(ctx, r.Pattern)
	defer span.End()
	w.Header().Set("Cache-Control", "no-store")
	token := r.PathValue("token")
	if strings.Trim(token, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" { // the alphabet of rand.Text
		writeError(w, http.StatusNotFound, "not_found", "no such payment")
		return
	}
	res, err := a.payments.GetCheckout(ctx, &paymentv1.GetCheckoutRequest{CheckoutToken: token})
	if err != nil {
		writeCallError(w, r.WithContext(ctx), err)
		return
	}
	writeJSON(w, http.StatusOK, checkout(res.GetPayment(), time.Now()))
}

func checkout(p *paymentv1.Payment, now time.Time) checkoutJSON {
	out := checkoutJSON{State: stateUnavailable, OrderReference: p.GetOrderReference(), AmountIDR: p.GetAmountIdr(), ExpiresAt: p.GetExpiresAt().AsTime()}
	switch {
	case p.GetStatus() == paymentv1.PaymentStatus_PAYMENT_STATUS_PAID:
		out.State = statePaid
		return out
	case p.GetStatus() != paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN || !now.Before(out.ExpiresAt):
		out.State = stateExpired
		return out
	}
	// The newest code wins, so a late answer to a lost request does not swap the
	// code in front of the customer.
	for _, t := range p.GetAttempts() {
		switch t.GetStatus() {
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_PAID:
			// The amount was wrong. Do not ask for more money.
			out.State, out.QRString = stateUnavailable, ""
			return out
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_PENDING:
			if qr := t.GetInstruction().GetQrString(); qr != "" && now.Before(t.GetExpiresAt().AsTime()) {
				out.State, out.QRString = stateReady, qr
			}
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_SENDING, paymentv1.AttemptStatus_ATTEMPT_STATUS_UNKNOWN:
			if out.State != stateReady {
				out.State = statePreparing
			}
		}
	}
	return out
}
