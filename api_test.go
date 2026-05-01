package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
)

// payments is payment-service. It keeps the last request.
type payments struct {
	created       *paymentv1.CreatePaymentRequest
	got           *paymentv1.GetPaymentRequest
	token         string
	listed        *paymentv1.AdminListPaymentsRequest
	adminGot      string
	refunded      *paymentv1.CreateRefundRequest
	adminRefunded *paymentv1.AdminCreateRefundRequest
	decided       *paymentv1.AdminDecideRefundRequest
	reviews       *paymentv1.AdminListReviewsRequest
	closed        *paymentv1.AdminCloseReviewRequest
	replayed      bool
	err           error
	providers     providers
}

var stored = &paymentv1.Payment{
	Id: "pay1", OrderReference: "order-1", AmountIdr: 10_000, Status: paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN, CheckoutToken: "token1",
	CreatedAt: timestamppb.New(time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)), ExpiresAt: timestamppb.New(time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)),
	Attempts: []*paymentv1.Attempt{{
		Id: "att1", Method: commonv1.Method_METHOD_QRIS, Provider: commonv1.Provider_PROVIDER_XENDIT, ReferenceId: "ref1",
		Status: paymentv1.AttemptStatus_ATTEMPT_STATUS_NOT_CREATED, NotCreatedReason: paymentv1.NotCreatedReason_NOT_CREATED_REASON_REJECTED,
		CreatedAt: timestamppb.New(time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)), ExpiresAt: timestamppb.New(time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)),
	}},
}

const storedJSON = `{"id":"pay1","order_reference":"order-1","amount_idr":10000,"status":"open","checkout_url":"https://pay.example.com/token1","created_at":"2026-12-28T01:00:00Z","expires_at":"2026-12-29T01:00:00Z",` +
	`"attempts":[{"id":"att1","method":"qris","provider":"xendit","status":"not_created","not_created_reason":"rejected","created_at":"2026-12-28T01:00:00Z","expires_at":"2026-12-29T01:00:00Z"}],"refunds":[]}` + "\n"

func (p *payments) CreatePayment(_ context.Context, r *paymentv1.CreatePaymentRequest, _ ...grpc.CallOption) (*paymentv1.CreatePaymentResponse, error) {
	p.created = r
	return &paymentv1.CreatePaymentResponse{Payment: stored, Replayed: p.replayed}, p.err
}

func (p *payments) CreateRefund(_ context.Context, r *paymentv1.CreateRefundRequest, _ ...grpc.CallOption) (*paymentv1.CreateRefundResponse, error) {
	p.refunded = r
	return &paymentv1.CreateRefundResponse{Refund: storedRefund, Replayed: p.replayed}, p.err
}

func (p *payments) GetPayment(_ context.Context, r *paymentv1.GetPaymentRequest, _ ...grpc.CallOption) (*paymentv1.GetPaymentResponse, error) {
	p.got = r
	return &paymentv1.GetPaymentResponse{Payment: stored}, p.err
}

func (p *payments) GetCheckout(_ context.Context, r *paymentv1.GetCheckoutRequest, _ ...grpc.CallOption) (*paymentv1.GetCheckoutResponse, error) {
	p.token = r.GetCheckoutToken()
	return &paymentv1.GetCheckoutResponse{Payment: stored}, p.err
}

func (p *payments) AdminListPayments(_ context.Context, r *paymentv1.AdminListPaymentsRequest, _ ...grpc.CallOption) (*paymentv1.AdminListPaymentsResponse, error) {
	p.listed = r
	if r.GetStatus() == paymentv1.PaymentStatus_PAYMENT_STATUS_EXPIRED {
		return &paymentv1.AdminListPaymentsResponse{}, p.err
	}
	return &paymentv1.AdminListPaymentsResponse{Payments: []*paymentv1.Payment{stored}, More: true}, p.err
}

func (p *payments) AdminGetPayment(_ context.Context, r *paymentv1.AdminGetPaymentRequest, _ ...grpc.CallOption) (*paymentv1.AdminGetPaymentResponse, error) {
	p.adminGot = r.GetPaymentId()
	return &paymentv1.AdminGetPaymentResponse{Payment: stored}, p.err
}

func (p *payments) AdminCreateRefund(_ context.Context, r *paymentv1.AdminCreateRefundRequest, _ ...grpc.CallOption) (*paymentv1.AdminCreateRefundResponse, error) {
	p.adminRefunded = r
	return &paymentv1.AdminCreateRefundResponse{Refund: storedRefund, Replayed: p.replayed}, p.err
}

func (p *payments) AdminDecideRefund(_ context.Context, r *paymentv1.AdminDecideRefundRequest, _ ...grpc.CallOption) (*paymentv1.AdminDecideRefundResponse, error) {
	p.decided = r
	out := proto.CloneOf(stored)
	f := proto.CloneOf(storedRefund)
	f.Status, f.ReferenceId, f.ProviderRefundId, f.ProviderCode, f.AdminId = r.GetStatus(), "refundref1", "rfd-1", "INELIGIBLE_TRANSACTION", "admin2"
	f.Decision = &paymentv1.RefundDecision{AdminId: r.GetAdminId(), Status: r.GetStatus(), Note: r.GetNote(), DecidedAt: f.CreatedAt}
	out.Refunds = []*paymentv1.Refund{f}
	out.Attempts[0].ProviderTransactionId, out.Attempts[0].UnknownAt = "pr-1", f.CreatedAt
	return &paymentv1.AdminDecideRefundResponse{Payment: out}, p.err
}

var storedReview = &paymentv1.Review{
	Id: "review1", PaymentId: "pay1", OrderReference: "order-1", AttemptId: "att1", Method: commonv1.Method_METHOD_VA, Provider: commonv1.Provider_PROVIDER_XENDIT, ProviderTransactionId: "pr-2",
	AmountIdr: 10_000, Reason: paymentv1.ReviewReason_REVIEW_REASON_EXTRA_PAYMENT, Status: paymentv1.ReviewStatus_REVIEW_STATUS_OPEN,
	PaidAt: timestamppb.New(time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)), CreatedAt: timestamppb.New(time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)),
	RefundableIdr: 7000, RefundInProgress: true,
}

func (p *payments) AdminListReviews(_ context.Context, r *paymentv1.AdminListReviewsRequest, _ ...grpc.CallOption) (*paymentv1.AdminListReviewsResponse, error) {
	p.reviews = r
	if r.GetStatus() == paymentv1.ReviewStatus_REVIEW_STATUS_DONE {
		return &paymentv1.AdminListReviewsResponse{}, p.err
	}
	return &paymentv1.AdminListReviewsResponse{Reviews: []*paymentv1.Review{storedReview}, More: true}, p.err
}

func (p *payments) AdminCloseReview(_ context.Context, r *paymentv1.AdminCloseReviewRequest, _ ...grpc.CallOption) (*paymentv1.AdminCloseReviewResponse, error) {
	p.closed = r
	out := proto.CloneOf(storedReview)
	out.Status, out.DoneAt, out.AdminId, out.Note = paymentv1.ReviewStatus_REVIEW_STATUS_DONE, out.CreatedAt, r.GetAdminId(), r.GetNote()
	return &paymentv1.AdminCloseReviewResponse{Review: out}, p.err
}

const body = `{"order_reference":"order-1","amount_idr":10000,"method":"qris"}`

// ovo is a request to pay with OVO.
func ovo(phone string) string {
	return strings.Replace(body, `"qris"`, `"ovo","customer_phone":"`+phone+`"`, 1)
}

// call sends a request with a good API key. Header values replace the default,
// and "none" removes it. The answer must be one that openapi.yaml describes.
func call(t *testing.T, p *payments, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	(&api{payments: p, providers: &p.providers, admins: fakeAdmins{}, checkoutURL: "https://pay.example.com/", merchantOf: func(_ context.Context, key string) (string, error) {
		switch key {
		case "good":
			return "m1", nil
		case "broken":
			return "", errors.New("no database")
		}
		return "", errNoMerchant
	}}).routes(mux)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer good")
	r.Header.Set("Idempotency-Key", "key-1")
	for k, v := range headers {
		r.Header.Set(k, v)
		if v == "none" {
			r.Header.Del(k)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	_, route := mux.Handler(r)
	matchContract(t, route, w)
	return w
}

func TestCreatePayment(t *testing.T) {
	p := &payments{}
	w := call(t, p, "POST", "/v1/payments", body, nil)
	if w.Code != 201 || w.Body.String() != storedJSON || w.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("got %d %v %s", w.Code, w.Header(), w.Body)
	}
	hash := sha256.Sum256([]byte("POST /v1/payments\n" + body))
	want := &paymentv1.CreatePaymentRequest{MerchantId: "m1", IdempotencyKey: "key-1", RequestHash: hash[:], OrderReference: "order-1", AmountIdr: 10_000, Method: commonv1.Method_METHOD_QRIS}
	if !proto.Equal(p.created, want) {
		t.Errorf("got %v", p.created)
	}
	w = call(t, p, "POST", "/v1/payments", strings.Replace(body, "qris", "va", 1), nil)
	if w.Code != 201 || p.created.GetMethod() != commonv1.Method_METHOD_VA || p.created.GetAmountIdr() != 10_000 {
		t.Errorf("virtual account: got %d, sent %v", w.Code, p.created)
	}
	for name, method := range map[string]commonv1.Method{"dana": commonv1.Method_METHOD_DANA, "shopeepay": commonv1.Method_METHOD_SHOPEEPAY} {
		if w := call(t, p, "POST", "/v1/payments", strings.Replace(body, "qris", name, 1), nil); w.Code != 201 || p.created.GetMethod() != method {
			t.Errorf("%s: got %d, sent %v", name, w.Code, p.created)
		}
	}
	for _, phone := range []string{"081234567890", "6281234567890", "+6281234567890"} {
		if w := call(t, p, "POST", "/v1/payments", ovo(phone), nil); w.Code != 201 || p.created.GetMethod() != commonv1.Method_METHOD_OVO || p.created.GetCustomerPhone() != "+6281234567890" {
			t.Errorf("OVO with %s: got %d, sent %v", phone, w.Code, p.created)
		}
	}
	p.replayed = true
	if w := call(t, p, "POST", "/v1/payments", body, nil); w.Code != 201 || w.Body.String() != storedJSON || w.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("replayed: got %d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestBadRequests(t *testing.T) {
	order := func(v string) string { return strings.Replace(body, "order-1", v, 1) }
	amount := func(v string) string { return strings.Replace(body, "10000", v, 1) }
	with := func(method, v string) string { return strings.Replace(amount(v), "qris", method, 1) }
	va := func(v string) string { return with("va", v) }
	for name, tt := range map[string]struct {
		body    string
		headers map[string]string
		code    int
	}{
		"no idempotency key":      {body, map[string]string{"Idempotency-Key": "none"}, 400},
		"empty idempotency key":   {body, map[string]string{"Idempotency-Key": ""}, 400},
		"key of 256 characters":   {body, map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}, 400},
		"key with other bytes":    {body, map[string]string{"Idempotency-Key": "\xff"}, 400},
		"key of 255 characters":   {body, map[string]string{"Idempotency-Key": strings.Repeat("k", 255)}, 201},
		"no API key":              {body, map[string]string{"Authorization": "none"}, 401},
		"wrong API key":           {body, map[string]string{"Authorization": "Bearer bad"}, 401},
		"no database for keys":    {body, map[string]string{"Authorization": "Bearer broken"}, 503},
		"not JSON":                {"x", nil, 400},
		"two values":              {body + body, nil, 400},
		"unknown field":           {strings.Replace(body, "{", `{"currency":"USD",`, 1), nil, 400},
		"too large":               {body + strings.Repeat(" ", 64<<10), nil, 400},
		"no order":                {order(""), nil, 400},
		"order of 101 characters": {order(strings.Repeat("é", 101)), nil, 400},
		"order of 100 characters": {order(strings.Repeat("é", 100)), nil, 201},
		"order with a zero byte":  {order(`\u0000`), nil, 400},
		"fraction":                {amount("10000.5"), nil, 400},
		"text amount":             {amount(`"10000"`), nil, 400},
		"zero":                    {amount("0"), nil, 400},
		"negative":                {amount("-1"), nil, 400},
		"smallest":                {amount("1"), nil, 201},
		"largest":                 {amount("10000000"), nil, 201},
		"too much":                {amount("10000001"), nil, 400},
		"too little for a VA":     {va("9999"), nil, 400},
		"smallest VA":             {va("10000"), nil, 201},
		"largest VA":              {va("50000000"), nil, 201},
		"too much for a VA":       {va("50000001"), nil, 400},
		"too little for DANA":     {with("dana", "99"), nil, 400},
		"smallest DANA":           {with("dana", "100"), nil, 201},
		"largest DANA":            {with("dana", "20000000"), nil, 201},
		"too much for DANA":       {with("dana", "20000001"), nil, 400},
		"smallest ShopeePay":      {with("shopeepay", "1"), nil, 201},
		"largest ShopeePay":       {with("shopeepay", "20000000"), nil, 201},
		"too much for ShopeePay":  {with("shopeepay", "20000001"), nil, 400},
		"OVO without a phone":     {strings.Replace(body, "qris", "ovo", 1), nil, 400},
		"shortest OVO phone":      {ovo("0812345678"), nil, 201},
		"longest OVO phone":       {ovo("0812345678901"), nil, 201},
		"too short for a phone":   {ovo("081234567"), nil, 400},
		"too long for a phone":    {ovo("08123456789012"), nil, 400},
		"landline":                {ovo("02112345678"), nil, 400},
		"phone in Singapore":      {ovo("+6591234567"), nil, 400},
		"phone with other text":   {ovo("081234567890 x"), nil, 400},
		"phone after other text":  {ovo("x 081234567890"), nil, 400},
		"phone for another":       {strings.Replace(ovo("081234567890"), "ovo", "dana", 1), nil, 400},
		"too little for OVO":      {strings.Replace(ovo("081234567890"), "10000", "99", 1), nil, 400},
		"smallest OVO":            {strings.Replace(ovo("081234567890"), "10000", "100", 1), nil, 201},
		"largest OVO":             {strings.Replace(ovo("081234567890"), "10000", "20000000", 1), nil, 201},
		"too much for OVO":        {strings.Replace(ovo("081234567890"), "10000", "20000001", 1), nil, 400},
		"another method":          {strings.Replace(body, "qris", "gopay", 1), nil, 400},
		"no method":               {strings.Replace(body, "qris", "", 1), nil, 400},
	} {
		t.Run(name, func(t *testing.T) {
			p := &payments{}
			w := call(t, p, "POST", "/v1/payments", tt.body, tt.headers)
			if w.Code != tt.code || (p.created != nil) != (tt.code == 201) || !json.Valid(w.Body.Bytes()) {
				t.Errorf("got %d %s, sent %v", w.Code, w.Body, p.created)
			}
			if strings.Contains(w.Body.String(), "+6591234567") {
				t.Errorf("the answer has the phone: %s", w.Body)
			}
			if w.Code == 401 && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("headers %v", w.Header())
			}
		})
	}
}

// refused is an error of payment-service with a reason.
func refused(t *testing.T, code codes.Code, reason paymentv1.ErrorReason) error {
	t.Helper()
	s, err := status.New(code, "secret detail").WithDetails(&errdetails.ErrorInfo{Reason: reason.String(), Metadata: map[string]string{"payment_id": "pay1", "refundable_idr": "7000"}})
	if err != nil {
		t.Fatal(err)
	}
	return s.Err()
}

func TestCallErrors(t *testing.T) {
	for _, tt := range []struct {
		err        error
		code       int
		name       string
		paymentID  string
		retryAfter string
	}{
		{refused(t, codes.AlreadyExists, paymentv1.ErrorReason_ERROR_REASON_ORDER_REFERENCE_USED), 409, "order_reference_used", "pay1", ""},
		{refused(t, codes.Aborted, paymentv1.ErrorReason_ERROR_REASON_REQUEST_IN_PROGRESS), 409, "request_in_progress", "", "2"},
		{refused(t, codes.FailedPrecondition, paymentv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED), 422, "idempotency_key_reused", "", ""},
		{refused(t, codes.Unavailable, paymentv1.ErrorReason_ERROR_REASON_PROVIDERS_UNAVAILABLE), 503, "providers_unavailable", "", ""},
		{status.Error(codes.Unavailable, "secret detail"), 503, "unavailable", "", ""},
		{status.Error(codes.DeadlineExceeded, "secret detail"), 503, "unavailable", "", ""},
		{status.Error(codes.Internal, "secret detail"), 500, "internal_error", "", ""},
	} {
		w := call(t, &payments{err: tt.err}, "POST", "/v1/payments", body, nil)
		var got errorJSON
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if w.Code != tt.code || got.Error.Code != tt.name || got.Error.PaymentID != tt.paymentID || w.Header().Get("Retry-After") != tt.retryAfter || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%v: got %d %v %s", tt.err, w.Code, w.Header(), w.Body)
		}
	}
}

func TestGetPayment(t *testing.T) {
	p := &payments{}
	w := call(t, p, "GET", "/v1/payments/pay1", "", nil)
	if w.Code != 200 || w.Body.String() != storedJSON || !proto.Equal(p.got, &paymentv1.GetPaymentRequest{MerchantId: "m1", PaymentId: "pay1"}) {
		t.Errorf("got %d %s, sent %v", w.Code, w.Body, p.got)
	}
	if w := call(t, &payments{}, "GET", "/v1/payments/pay1", "", map[string]string{"Authorization": "Bearer bad"}); w.Code != 401 {
		t.Errorf("got %d", w.Code)
	}
	if w := call(t, &payments{err: status.Error(codes.NotFound, "secret detail")}, "GET", "/v1/payments/%ff", "", nil); w.Code != 404 || !strings.Contains(w.Body.String(), `"not_found"`) || strings.Contains(w.Body.String(), "secret") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

// testDB needs Docker. The test is skipped only if there is none and DOCKER_HOST
// does not ask for one.
func testDB(t *testing.T) *pgxpool.Pool {
	if os.Getenv("DOCKER_HOST") == "" {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}
	c, err := postgres.Run(t.Context(), "postgres:17.5-alpine", postgres.BasicWaitStrategies(), testcontainers.WithCmdArgs("-c", "fsync=off"))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	url, err := c.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", url)
	pool, err := db.Open(t.Context(), migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestAPIKeys(t *testing.T) {
	pool := testDB(t)
	create := func() (id, key string) {
		out, err := apiKey(t.Context(), pool, []string{"create", "m1"})
		if err != nil {
			t.Fatal(err)
		}
		f := strings.Fields(out)
		return f[1], f[3]
	}
	owner := merchantOf(pool)
	oldID, old := create()
	_, fresh := create()
	for _, key := range []string{old, fresh} {
		if m, err := owner(t.Context(), key); err != nil || m != "m1" {
			t.Errorf("got %q, %v", m, err)
		}
	}
	if _, err := apiKey(t.Context(), pool, []string{"revoke", oldID}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{old, "", "pgw_wrong"} {
		if m, err := owner(t.Context(), key); !errors.Is(err, errNoMerchant) {
			t.Errorf("got %q, %v", m, err)
		}
	}
	if m, err := owner(t.Context(), fresh); err != nil || m != "m1" {
		t.Errorf("the other key: got %q, %v", m, err)
	}
	for _, args := range [][]string{{}, {"create"}, {"create", ""}, {"revoke", oldID}, {"revoke", "x"}} {
		if out, err := apiKey(t.Context(), pool, args); err == nil {
			t.Errorf("%v: got %q", args, out)
		}
	}
	var leaked bool
	if err := pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM api_keys k WHERE k::text LIKE '%' || $1 || '%')", fresh).Scan(&leaked); err != nil || leaked {
		t.Errorf("the key itself is stored: %v, %v", leaked, err)
	}
}
