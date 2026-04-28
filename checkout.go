package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

// checkoutJSON is all that a customer may see. Providers and IDs stay out of it.
type checkoutJSON struct {
	State          string    `json:"state"`
	OrderReference string    `json:"order_reference"`
	AmountIDR      int64     `json:"amount_idr"`
	ExpiresAt      time.Time `json:"expires_at"`
	// Method is set for ready and preparing. Ready also has the matching one of
	// the three fields below it. OVO has none, because it asks the customer on
	// the phone.
	Method         string              `json:"method,omitempty"`
	QRString       string              `json:"qr_string,omitempty"`
	VirtualAccount *virtualAccountJSON `json:"virtual_account,omitempty"`
	RedirectURL    string              `json:"redirect_url,omitempty"`
	// While OVO may still take the money, no other method can start. ServerTime
	// comes with it, because the clock of the customer may be wrong.
	LockedUntil time.Time `json:"locked_until,omitzero"`
	ServerTime  time.Time `json:"server_time,omitzero"`
}

type virtualAccountJSON struct {
	Bank   string `json:"bank"`
	Number string `json:"number"`
}

const (
	statePaid        = "paid"
	stateReady       = "ready"       // the customer can pay
	statePreparing   = "preparing"   // a code, number, link or request is on its way
	stateUnavailable = "unavailable" // nothing to pay with will come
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
	base := checkoutJSON{State: stateUnavailable, OrderReference: p.GetOrderReference(), AmountIDR: p.GetAmountIdr(), ExpiresAt: p.GetExpiresAt().AsTime()}
	out := base
	switch {
	case p.GetStatus() == paymentv1.PaymentStatus_PAYMENT_STATUS_PAID:
		out.State = statePaid
		return out
	case p.GetStatus() != paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN || !now.Before(out.ExpiresAt):
		out.State = stateExpired
		return out
	}
	prepare := func(t *paymentv1.Attempt) {
		if out.State != stateReady {
			out.State, out.Method = statePreparing, enumName(t.GetMethod(), "METHOD_")
			if t.GetMethod() == commonv1.Method_METHOD_OVO {
				out.ExpiresAt = t.GetExpiresAt().AsTime() // the phone may already ask
			}
		}
	}
	// No other attempt follows one that the customer could pay or that a provider
	// refused.
	stop := func() {
		if out.State == statePreparing {
			out = base
		}
	}
	// The newest code wins, so a late answer to a lost request does not swap the
	// code in front of the customer.
	for _, t := range p.GetAttempts() {
		switch t.GetStatus() {
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_PAID:
			// The amount was wrong. Do not ask for more money.
			return base
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_PENDING:
			if t.GetInstruction() == nil && t.GetMethod() != commonv1.Method_METHOD_OVO {
				// The answer with the code got lost. payment-service is getting it
				// back or making another attempt.
				prepare(t)
				continue
			}
			if !now.Before(t.GetExpiresAt().AsTime()) {
				stop()
				continue
			}
			ready := base
			ready.State, ready.Method = stateReady, enumName(t.GetMethod(), "METHOD_")
			ready.ExpiresAt = t.GetExpiresAt().AsTime() // a wallet link ends before the payment
			switch i := t.GetInstruction().GetKind().(type) {
			case *commonv1.Instruction_QrString:
				ready.QRString = i.QrString
			case *commonv1.Instruction_VirtualAccount:
				ready.VirtualAccount = &virtualAccountJSON{i.VirtualAccount.GetBank(), i.VirtualAccount.GetNumber()}
			case *commonv1.Instruction_RedirectUrl:
				ready.RedirectURL = i.RedirectUrl
			}
			out = ready
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_SENDING, paymentv1.AttemptStatus_ATTEMPT_STATUS_UNKNOWN:
			// OVO stops asking the customer long before the lock ends.
			if t.GetMethod() == commonv1.Method_METHOD_OVO && !now.Before(t.GetExpiresAt().AsTime()) {
				continue
			}
			prepare(t)
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_FAILED, paymentv1.AttemptStatus_ATTEMPT_STATUS_EXPIRED:
			stop()
		case paymentv1.AttemptStatus_ATTEMPT_STATUS_NOT_CREATED:
			if t.GetNotCreatedReason() != paymentv1.NotCreatedReason_NOT_CREATED_REASON_NOT_SENT {
				stop()
			}
		}
	}
	if lock := p.GetLockedUntil().AsTime(); now.Before(lock) {
		out.LockedUntil, out.ServerTime = lock, now.UTC()
	}
	return out
}
