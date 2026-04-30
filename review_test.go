package main

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

const (
	reviewPath = "/v1/admin/reviews/review1/done"
	reviewText = `{"id":"review1","payment_id":"pay1","order_reference":"order-1","attempt_id":"att1","method":"va","provider":"xendit","provider_transaction_id":"pr-2","amount_idr":10000,` +
		`"reason":"extra_payment","status":"open","paid_at":"2026-12-28T01:00:00Z","created_at":"2026-12-28T02:00:00Z","refundable_idr":7000,"refund_in_progress":true}`
)

func TestListReviews(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	w := call(t, p, "GET", "/v1/admin/reviews?status=open&after=review0", "", session)
	if w.Code != 200 || w.Body.String() != `{"reviews":[`+reviewText+`],"more":true}`+"\n" {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
	if want := (&paymentv1.AdminListReviewsRequest{Status: paymentv1.ReviewStatus_REVIEW_STATUS_OPEN, AfterId: "review0"}); !proto.Equal(p.reviews, want) {
		t.Errorf("sent %v", p.reviews)
	}
	if w := call(t, p, "GET", "/v1/admin/reviews?status=done", "", session); w.Body.String() != `{"reviews":[],"more":false}`+"\n" {
		t.Errorf("got %s", w.Body)
	}
	if w := call(t, p, "GET", "/v1/admin/reviews", "", session); w.Code != 200 || p.reviews.GetStatus() != 0 {
		t.Errorf("got %d, sent %v", w.Code, p.reviews)
	}
	for _, bad := range []string{"paid", "unspecified"} {
		p := &payments{}
		if w := call(t, p, "GET", "/v1/admin/reviews?status="+bad, "", session); w.Code != 400 || p.reviews != nil {
			t.Errorf("%s: got %d", bad, w.Code)
		}
	}
}

func TestCloseReview(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	w := call(t, p, "POST", reviewPath, `{"note":" sent back by hand "}`, session)
	want := strings.NewReplacer(`"open"`, `"done"`, `,"refundable_idr"`, `,"done_at":"2026-12-28T02:00:00Z","admin_id":"admin1","note":"sent back by hand","refundable_idr"`).Replace(reviewText)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
	if want := (&paymentv1.AdminCloseReviewRequest{ReviewId: "review1", Note: "sent back by hand", AdminId: "admin1"}); !proto.Equal(p.closed, want) {
		t.Errorf("sent %v", p.closed)
	}
	for _, bad := range []string{``, `{}`, `{"note":" "}`, `{"note":"x\u0000"}`, `{"note":"x","status":"done"}`, `{"note":"` + strings.Repeat("x", 1001) + `"}`, `{"note":" ` + strings.Repeat("x", 1000) + `"}`} {
		p := &payments{}
		if w := call(t, p, "POST", reviewPath, bad, session); w.Code != 400 || p.closed != nil {
			t.Errorf("%.60s: got %d", bad, w.Code)
		}
	}
}

func TestReviewCannotClose(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	for _, tt := range []struct {
		code        codes.Code
		reason      paymentv1.ErrorReason
		want, retry string
	}{
		{codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_REVIEW_DONE, "review_done", ""},
		{codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REFUND_IN_PROGRESS, "refund_in_progress", "5"},
	} {
		w := call(t, &payments{err: refused(t, tt.code, tt.reason)}, "POST", reviewPath, `{"note":"x"}`, session)
		if w.Code != 409 || !strings.Contains(w.Body.String(), `"`+tt.want+`"`) || w.Header().Get("Retry-After") != tt.retry {
			t.Errorf("%s: got %d %v %s", tt.want, w.Code, w.Header(), w.Body)
		}
	}
}

func TestReviewsAreForAdmins(t *testing.T) {
	for _, token := range []string{"none", "Bearer good", "Bearer "} {
		p := &payments{}
		headers := map[string]string{"Authorization": token}
		if w := call(t, p, "GET", "/v1/admin/reviews", "", headers); w.Code != 401 || p.reviews != nil {
			t.Errorf("list with %q: got %d", token, w.Code)
		}
		if w := call(t, p, "POST", reviewPath, `{"note":"x"}`, headers); w.Code != 401 || p.closed != nil {
			t.Errorf("close with %q: got %d", token, w.Code)
		}
	}
	session := map[string]string{"Authorization": "Bearer session"}
	for code, want := range map[codes.Code]int{codes.NotFound: 404, codes.Unavailable: 503} {
		p := &payments{err: status.Error(code, "")}
		if w := call(t, p, "GET", "/v1/admin/reviews?after=x", "", session); w.Code != want || code == codes.NotFound && !strings.Contains(w.Body.String(), "no such review") {
			t.Errorf("list: got %d %s", w.Code, w.Body)
		}
		if w := call(t, p, "POST", reviewPath, `{"note":"x"}`, session); w.Code != want {
			t.Errorf("close: got %d %s", w.Code, w.Body)
		}
	}
}
