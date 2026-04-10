package main

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

var storedRefund = &paymentv1.Refund{
	Id: "refund1", AttemptId: "att1", AmountIdr: 3000, Status: paymentv1.RefundStatus_REFUND_STATUS_PENDING,
	CreatedAt: timestamppb.New(time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)),
}

const (
	refundPath = "/v1/payments/pay1/refunds"
	refundBody = `{"amount_idr":3000}`
	refundText = `{"id":"refund1","attempt_id":"att1","amount_idr":3000,"status":"pending","created_at":"2026-12-28T02:00:00Z"}`
)

func TestCreateRefund(t *testing.T) {
	p := &payments{}
	w := call(p, "POST", refundPath, refundBody, nil)
	if w.Code != 201 || strings.TrimSpace(w.Body.String()) != refundText || w.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("got %d %v %s", w.Code, w.Header(), w.Body)
	}
	hash := sha256.Sum256([]byte("POST " + refundPath + "\n" + refundBody))
	want := &paymentv1.CreateRefundRequest{MerchantId: "m1", IdempotencyKey: "key-1", RequestHash: hash[:], PaymentId: "pay1", AmountIdr: 3000}
	if !proto.Equal(p.refunded, want) {
		t.Errorf("got %v", p.refunded)
	}
	p.replayed = true
	w = call(p, "POST", refundPath, `{"amount_idr":3000,"attempt_id":"att1"}`, nil)
	if w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" || p.refunded.GetAttemptId() != "att1" {
		t.Errorf("got %d %v, sent %v", w.Code, w.Header(), p.refunded)
	}
}

func TestBadRefunds(t *testing.T) {
	for _, tt := range []struct {
		body    string
		headers map[string]string
		code    int
	}{
		{``, nil, 400},
		{`{}`, nil, 400},
		{`{"amount_idr":0}`, nil, 400},
		{`{"amount_idr":-1}`, nil, 400},
		{`{"amount_idr":1.5}`, nil, 400},
		{`{"amount_idr":"3000"}`, nil, 400},
		{`{"amount_idr":3000,"amount":1}`, nil, 400},
		{refundBody + refundBody, nil, 400},
		{refundBody, map[string]string{"Idempotency-Key": "none"}, 400},
		{refundBody, map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}, 400},
		{refundBody, map[string]string{"Authorization": "none"}, 401},
		{refundBody, map[string]string{"Authorization": "Bearer session"}, 401}, // of an admin
	} {
		p := &payments{}
		if w := call(p, "POST", refundPath, tt.body, tt.headers); w.Code != tt.code || p.refunded != nil {
			t.Errorf("%s with %v: got %d %s", tt.body, tt.headers, w.Code, w.Body)
		}
	}
}

func TestRefundErrors(t *testing.T) {
	for want, tt := range map[string]struct {
		code   codes.Code
		reason paymentv1.ErrorReason
		http   int
		retry  string
	}{
		"not_refundable":        {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_NOT_REFUNDABLE, 422, ""},
		"attempt_id_required":   {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_ATTEMPT_ID_REQUIRED, 422, ""},
		"at most 7000 can":      {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_REFUND_TOO_LARGE, 422, ""},
		"refund_in_progress":    {codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REFUND_IN_PROGRESS, 409, "5"},
		"refund_not_ready":      {codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REFUND_NOT_READY, 409, "5"},
		"providers_unavailable": {codes.Unavailable, paymentv1.ErrorReason_ERROR_REASON_PROVIDERS_UNAVAILABLE, 503, ""},
	} {
		s, err := status.New(tt.code, "").WithDetails(&errdetails.ErrorInfo{Reason: tt.reason.String(), Metadata: map[string]string{"refundable_idr": "7000"}})
		if err != nil {
			t.Fatal(err)
		}
		w := call(&payments{err: s.Err()}, "POST", refundPath, refundBody, nil)
		if w.Code != tt.http || !strings.Contains(w.Body.String(), want) || w.Header().Get("Retry-After") != tt.retry {
			t.Errorf("%s: got %d %v %s", want, w.Code, w.Header(), w.Body)
		}
	}
}

func TestPaymentShowsRefunds(t *testing.T) {
	p := proto.CloneOf(stored)
	p.Refunds = []*paymentv1.Refund{storedRefund}
	if got := (&api{}).render(p).Refunds; len(got) != 1 || got[0].ID != "refund1" || got[0].Status != "pending" || got[0].AmountIDR != 3000 {
		t.Errorf("got %v", got)
	}
}
