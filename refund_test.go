package main

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

var storedRefund = &paymentv1.Refund{
	Id: "refund1", AttemptId: "att1", AmountIdr: 3000, Status: paymentv1.RefundStatus_REFUND_STATUS_PENDING,
	CreatedAt: timestamppb.New(time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)),
}

const (
	refundPath      = "/v1/payments/pay1/refunds"
	adminRefundPath = "/v1/admin/payments/pay1/refunds"
	refundBody      = `{"amount_idr":3000}`
	refundText      = `{"id":"refund1","attempt_id":"att1","amount_idr":3000,"status":"pending","created_at":"2026-12-28T02:00:00Z"}`
)

func TestCreateRefund(t *testing.T) {
	p := &payments{}
	w := call(t, p, "POST", refundPath, refundBody, nil)
	if w.Code != 201 || strings.TrimSpace(w.Body.String()) != refundText || w.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("got %d %v %s", w.Code, w.Header(), w.Body)
	}
	hash := sha256.Sum256([]byte("POST " + refundPath + "\n" + refundBody))
	want := &paymentv1.CreateRefundRequest{MerchantId: "m1", IdempotencyKey: "key-1", RequestHash: hash[:], PaymentId: "pay1", AmountIdr: 3000}
	if !proto.Equal(p.refunded, want) {
		t.Errorf("got %v", p.refunded)
	}
	p.replayed = true
	w = call(t, p, "POST", refundPath, `{"amount_idr":3000,"attempt_id":"att1"}`, nil)
	if w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" || p.refunded.GetAttemptId() != "att1" {
		t.Errorf("got %d %v, sent %v", w.Code, w.Header(), p.refunded)
	}
	if w := call(t, p, "POST", refundPath, `{"amount_idr":3000,"attempt_id":null}`, nil); w.Code != 201 || p.refunded.GetAttemptId() != "" {
		t.Errorf("no attempt: got %d, sent %v", w.Code, p.refunded)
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
		if w := call(t, p, "POST", refundPath, tt.body, tt.headers); w.Code != tt.code || p.refunded != nil {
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
		"amount of 7000":        {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_FULL_REFUND_ONLY, 422, ""},
		"refunds_off":           {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_REFUNDS_OFF, 422, ""},
		"refund_in_progress":    {codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REFUND_IN_PROGRESS, 409, "5"},
		"refund_not_ready":      {codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REFUND_NOT_READY, 409, "5"},
		"handled_outside":       {codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_HANDLED_OUTSIDE, 409, ""},
		"providers_unavailable": {codes.Unavailable, paymentv1.ErrorReason_ERROR_REASON_PROVIDERS_UNAVAILABLE, 503, ""},
	} {
		for path, headers := range map[string]map[string]string{refundPath: nil, adminRefundPath: {"Authorization": "Bearer session"}} {
			w := call(t, &payments{err: refused(t, tt.code, tt.reason)}, "POST", path, refundBody, headers)
			if w.Code != tt.http || !strings.Contains(w.Body.String(), want) || w.Header().Get("Retry-After") != tt.retry {
				t.Errorf("%s: got %d %v %s", want, w.Code, w.Header(), w.Body)
			}
		}
	}
}

func TestAdminCreateRefund(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	const body = `{"amount_idr":3000,"attempt_id":"att1"}`
	w := call(t, p, "POST", adminRefundPath, body, session)
	if w.Code != 201 || strings.TrimSpace(w.Body.String()) != refundText || w.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("got %d %v %s", w.Code, w.Header(), w.Body)
	}
	hash := sha256.Sum256([]byte("POST " + adminRefundPath + "\n" + body))
	want := &paymentv1.AdminCreateRefundRequest{AdminId: "admin1", IdempotencyKey: "key-1", RequestHash: hash[:], PaymentId: "pay1", AttemptId: "att1", AmountIdr: 3000}
	if !proto.Equal(p.adminRefunded, want) || p.refunded != nil {
		t.Errorf("got %v", p.adminRefunded)
	}
	p.replayed = true
	if w := call(t, p, "POST", adminRefundPath, body, session); w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("got %d %v", w.Code, w.Header())
	}
	for _, tt := range []struct {
		body    string
		headers map[string]string
		code    int
	}{
		{`{"amount_idr":0}`, session, 400},
		{body, map[string]string{"Authorization": "Bearer session", "Idempotency-Key": "none"}, 400},
		{body, nil, 401}, // of a merchant
		{body, map[string]string{"Authorization": "none"}, 401},
	} {
		p := &payments{}
		if w := call(t, p, "POST", adminRefundPath, tt.body, tt.headers); w.Code != tt.code || p.adminRefunded != nil {
			t.Errorf("%s with %v: got %d %s", tt.body, tt.headers, w.Code, w.Body)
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

func TestDecideRefund(t *testing.T) {
	const path = "/v1/admin/payments/pay1/refunds/refund1/decision"
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	w := call(t, p, "POST", path, `{"status":"failed","note":" not at the provider "}`, session)
	want := &paymentv1.AdminDecideRefundRequest{PaymentId: "pay1", RefundId: "refund1", Status: paymentv1.RefundStatus_REFUND_STATUS_FAILED, Note: "not at the provider", AdminId: "admin1"}
	if w.Code != 200 || !proto.Equal(p.decided, want) {
		t.Errorf("got %d, sent %v", w.Code, p.decided)
	}
	const text = `"refunds":[{"id":"refund1","attempt_id":"att1","amount_idr":3000,"status":"failed","created_at":"2026-12-28T02:00:00Z","reference_id":"refundref1","provider_refund_id":"rfd-1","provider_code":"INELIGIBLE_TRANSACTION","admin_id":"admin2",` +
		`"decision":{"admin_id":"admin1","status":"failed","note":"not at the provider","decided_at":"2026-12-28T02:00:00Z"}}]`
	if !strings.Contains(w.Body.String(), text) || !strings.Contains(w.Body.String(), `"reference_id":"ref1","provider_transaction_id":"pr-1","unknown_at":"2026-12-28T02:00:00Z","refundable_idr":0}`) {
		t.Errorf("got %s", w.Body)
	}
	if w := call(t, p, "POST", path, `{"status":"succeeded","note":"`+strings.Repeat("é", 1000)+`"}`, session); w.Code != 200 || p.decided.GetStatus() != paymentv1.RefundStatus_REFUND_STATUS_SUCCEEDED {
		t.Errorf("got %d, sent %v", w.Code, p.decided)
	}
	for _, bad := range []string{``, `{}`, `{"status":"failed"}`, `{"note":"x"}`, `{"status":"failed","note":" "}`, `{"status":"pending","note":"x"}`, `{"status":"FAILED","note":"x"}`,
		`{"status":"failed","note":"x\u0000"}`, `{"status":"failed","note":"x","more":1}`, `{"status":"failed","note":"` + strings.Repeat("x", 1001) + `"}`} {
		p := &payments{}
		if w := call(t, p, "POST", path, bad, session); w.Code != 400 || p.decided != nil {
			t.Errorf("%.60s: got %d", bad, w.Code)
		}
	}
	p = &payments{err: refused(t, codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_REFUND_NOT_IN_REVIEW)}
	if w := call(t, p, "POST", path, `{"status":"failed","note":"x"}`, session); w.Code != 409 || !strings.Contains(w.Body.String(), `"refund_not_in_review"`) {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
	// A merchant decides nothing.
	for _, token := range []string{"none", "Bearer good", "Bearer "} {
		p := &payments{}
		if w := call(t, p, "POST", path, `{"status":"failed","note":"x"}`, map[string]string{"Authorization": token}); w.Code != 401 || p.decided != nil {
			t.Errorf("with %q: got %d", token, w.Code)
		}
	}
}

// What only an admin may see stays out of the answers to a merchant.
func TestMerchantSeesNoDecision(t *testing.T) {
	f := proto.CloneOf(storedRefund)
	f.ReferenceId, f.ProviderCode, f.AdminId, f.Decision = "secretref", "secretcode", "secretadmin", &paymentv1.RefundDecision{AdminId: "admin1", Note: "secretnote"}
	p := proto.CloneOf(stored)
	p.Refunds = []*paymentv1.Refund{f}
	b, err := json.Marshal((&api{}).render(p))
	if err != nil || strings.Contains(string(b), "secret") || strings.Contains(string(b), "admin1") {
		t.Errorf("got %s, %v", b, err)
	}
}
