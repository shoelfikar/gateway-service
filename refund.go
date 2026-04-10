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
	var in struct {
		AmountIDR int64  `json:"amount_idr"`
		AttemptID string `json:"attempt_id"`
	}
	key, hash, ok := readIdempotent(w, r, &in, "amount_idr as a whole number, and attempt_id if several attempts are paid")
	if !ok {
		return
	}
	if in.AmountIDR <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "amount_idr must be at least 1")
		return
	}
	paymentID := strings.ToValidUTF8(r.PathValue("id"), "")
	res, err := a.payments.CreateRefund(r.Context(), &paymentv1.CreateRefundRequest{
		MerchantId: merchantID, IdempotencyKey: key, RequestHash: hash,
		PaymentId: paymentID, AttemptId: in.AttemptID, AmountIdr: in.AmountIDR,
	})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	ctx := telemetry.With(telemetry.With(r.Context(), "payment_id", paymentID), "refund_id", res.GetRefund().GetId())
	slog.InfoContext(ctx, "refund created", "status", res.GetRefund().GetStatus(), "replayed", res.GetReplayed())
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
