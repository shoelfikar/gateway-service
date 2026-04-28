package main

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

func (a *api) createRefund(w http.ResponseWriter, r *http.Request, merchantID string) {
	in, ok := readRefund(w, r)
	if !ok {
		return
	}
	in.MerchantId = merchantID
	res, err := a.payments.CreateRefund(r.Context(), in)
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	writeRefund(w, r, in.GetPaymentId(), res)
}

// adminCreateRefund makes a refund of any payment. An admin may repeat it with
// the same Idempotency-Key, as a merchant may.
func (a *api) adminCreateRefund(w http.ResponseWriter, r *http.Request, adminID string) {
	in, ok := readRefund(w, r)
	if !ok {
		return
	}
	res, err := a.payments.AdminCreateRefund(r.Context(), &paymentv1.AdminCreateRefundRequest{
		AdminId: adminID, IdempotencyKey: in.GetIdempotencyKey(), RequestHash: in.GetRequestHash(),
		PaymentId: in.GetPaymentId(), AttemptId: in.GetAttemptId(), AmountIdr: in.GetAmountIdr(),
	})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	writeRefund(w, r, in.GetPaymentId(), &paymentv1.CreateRefundResponse{Refund: res.GetRefund(), Replayed: res.GetReplayed()}, "admin_id", adminID)
}

// readRefund reads a refund without its merchant. If ok is false, the request was
// answered.
func readRefund(w http.ResponseWriter, r *http.Request) (_ *paymentv1.CreateRefundRequest, ok bool) {
	var in struct {
		AmountIDR int64  `json:"amount_idr"`
		AttemptID string `json:"attempt_id"`
	}
	key, hash, ok := readIdempotent(w, r, &in, "amount_idr as a whole number, and attempt_id if several attempts are paid")
	if !ok {
		return nil, false
	}
	if in.AmountIDR <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "amount_idr must be at least 1")
		return nil, false
	}
	return &paymentv1.CreateRefundRequest{
		IdempotencyKey: key, RequestHash: hash, PaymentId: strings.ToValidUTF8(r.PathValue("id"), ""), AttemptId: in.AttemptID, AmountIdr: in.AmountIDR,
	}, true
}

func writeRefund(w http.ResponseWriter, r *http.Request, paymentID string, res *paymentv1.CreateRefundResponse, who ...any) {
	ctx := telemetry.With(telemetry.With(r.Context(), "payment_id", paymentID), "refund_id", res.GetRefund().GetId())
	slog.InfoContext(ctx, "refund created", append(who, "status", res.GetRefund().GetStatus(), "replayed", res.GetReplayed())...)
	if res.GetReplayed() {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, http.StatusCreated, renderRefund(res.GetRefund()))
}

type refundJSON struct {
	ID        string    `json:"id"`
	AttemptID string    `json:"attempt_id"`
	AmountIDR int64     `json:"amount_idr"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func renderRefund(f *paymentv1.Refund) refundJSON {
	return refundJSON{f.GetId(), f.GetAttemptId(), f.GetAmountIdr(), enumName(f.GetStatus(), "REFUND_STATUS_"), f.GetCreatedAt().AsTime()}
}
