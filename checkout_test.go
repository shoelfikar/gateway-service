package main

import (
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

func TestGetCheckout(t *testing.T) {
	noKey := map[string]string{"Authorization": ""}
	p := &payments{}
	w := call(t, p, "GET", "/v1/checkout/ABC234", "", noKey)
	// Whatever the time is, a customer must not see IDs or providers.
	want := `{"state":"` + checkout(stored, time.Now()).State + `","order_reference":"order-1","amount_idr":10000,"expires_at":"2026-12-29T01:00:00Z"}` + "\n"
	if w.Code != 200 || w.Body.String() != want || p.token != "ABC234" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("got %d %s, sent %q", w.Code, w.Body, p.token)
	}
	for _, token := range []string{"abc", "%00", "A%2FB", "A1"} {
		p := &payments{}
		if w := call(t, p, "GET", "/v1/checkout/"+token, "", noKey); w.Code != 404 || p.token != "" {
			t.Errorf("%s: got %d, sent %q", token, w.Code, p.token)
		}
	}
	for code, want := range map[codes.Code]int{codes.NotFound: 404, codes.Unavailable: 503} {
		if w := call(t, &payments{err: status.Error(code, "")}, "GET", "/v1/checkout/ABC", "", noKey); w.Code != want {
			t.Errorf("%s: got %d", code, w.Code)
		}
	}
}

func TestCheckoutState(t *testing.T) {
	const (
		open    = paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN
		paid    = paymentv1.PaymentStatus_PAYMENT_STATUS_PAID
		expired = paymentv1.PaymentStatus_PAYMENT_STATUS_EXPIRED

		sending    = paymentv1.AttemptStatus_ATTEMPT_STATUS_SENDING
		unknown    = paymentv1.AttemptStatus_ATTEMPT_STATUS_UNKNOWN
		pending    = paymentv1.AttemptStatus_ATTEMPT_STATUS_PENDING
		paidA      = paymentv1.AttemptStatus_ATTEMPT_STATUS_PAID
		failed     = paymentv1.AttemptStatus_ATTEMPT_STATUS_FAILED
		expiredA   = paymentv1.AttemptStatus_ATTEMPT_STATUS_EXPIRED
		notCreated = paymentv1.AttemptStatus_ATTEMPT_STATUS_NOT_CREATED
	)
	now := time.Now()
	attempt := func(s paymentv1.AttemptStatus, qr string) *paymentv1.Attempt {
		a := &paymentv1.Attempt{Status: s, Method: commonv1.Method_METHOD_QRIS, ExpiresAt: timestamppb.New(now.Add(time.Hour))}
		if qr != "" {
			a.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: qr}}
		}
		return a
	}
	va := attempt(pending, "")
	va.Method = commonv1.Method_METHOD_VA
	va.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: "BCA", Number: "3816"}}}
	lostVA := attempt(unknown, "")
	lostVA.Method = commonv1.Method_METHOD_VA
	wallet := attempt(pending, "")
	wallet.Method = commonv1.Method_METHOD_SHOPEEPAY
	wallet.ExpiresAt = timestamppb.New(now.Add(30 * time.Minute))
	wallet.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: "https://wallet"}}
	usedWallet := proto.CloneOf(wallet)
	usedWallet.ExpiresAt = timestamppb.New(now)
	over := attempt(pending, "over")
	over.ExpiresAt = timestamppb.New(now)
	shortLost := attempt(unknown, "")
	shortLost.ExpiresAt = timestamppb.New(now.Add(time.Minute))
	notSent, refused := attempt(notCreated, ""), attempt(notCreated, "")
	notSent.NotCreatedReason = paymentv1.NotCreatedReason_NOT_CREATED_REASON_NOT_SENT
	refused.NotCreatedReason = paymentv1.NotCreatedReason_NOT_CREATED_REASON_REJECTED
	for name, c := range map[string]struct {
		status   paymentv1.PaymentStatus
		left     time.Duration
		attempts []*paymentv1.Attempt
		state    string
		qr       string // "va" is the virtual account, "wallet" the link
	}{
		"code":                        {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a")}, stateReady, "a"},
		"first request runs":          {open, time.Hour, []*paymentv1.Attempt{attempt(sending, "")}, statePreparing, ""},
		"lost answer":                 {open, time.Hour, []*paymentv1.Attempt{attempt(unknown, "")}, statePreparing, ""},
		"lost, its end is no help":    {open, time.Hour, []*paymentv1.Attempt{shortLost}, statePreparing, ""},
		"replacement":                 {open, time.Hour, []*paymentv1.Attempt{attempt(unknown, ""), attempt(pending, "b")}, stateReady, "b"},
		"replacement not sent":        {open, time.Hour, []*paymentv1.Attempt{attempt(unknown, ""), notSent}, statePreparing, ""},
		"found without its code":      {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "")}, statePreparing, ""},
		"found, new one runs":         {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), attempt(sending, "")}, statePreparing, ""},
		"found, new one not sent":     {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), notSent}, statePreparing, ""},
		"found, new one has a code":   {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), attempt(pending, "b")}, stateReady, "b"},
		"found, new one refused":      {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), refused}, stateUnavailable, ""},
		"found, new one failed":       {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), attempt(failed, "b")}, stateUnavailable, ""},
		"found, new one expired":      {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), attempt(expiredA, "b")}, stateUnavailable, ""},
		"found, new code is over":     {open, time.Hour, []*paymentv1.Attempt{attempt(pending, ""), over}, stateUnavailable, ""},
		"old code outlives a new one": {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), attempt(failed, "b")}, stateReady, "a"},
		"replacement lost, old found": {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), attempt(unknown, "")}, stateReady, "a"},
		"both found":                  {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), attempt(pending, "b")}, stateReady, "b"},
		"virtual account":             {open, time.Hour, []*paymentv1.Attempt{va}, stateReady, "va"},
		"lost virtual account":        {open, time.Hour, []*paymentv1.Attempt{lostVA}, statePreparing, ""},
		"QR code after an account":    {open, time.Hour, []*paymentv1.Attempt{va, attempt(pending, "b")}, stateReady, "b"},
		"account after a QR code":     {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), va}, stateReady, "va"},
		"wallet":                      {open, 24 * time.Hour, []*paymentv1.Attempt{wallet}, stateReady, "wallet"},
		"wallet after a QR code":      {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), wallet}, stateReady, "wallet"},
		"wallet link is over":         {open, 24 * time.Hour, []*paymentv1.Attempt{usedWallet}, stateUnavailable, ""},
		"wrong amount on an account":  {open, time.Hour, []*paymentv1.Attempt{va, attempt(paidA, "b")}, stateUnavailable, ""},
		"failed":                      {open, time.Hour, []*paymentv1.Attempt{attempt(failed, "a")}, stateUnavailable, ""},
		"code is over":                {open, time.Hour, []*paymentv1.Attempt{over}, stateUnavailable, ""},
		"wrong amount":                {open, time.Hour, []*paymentv1.Attempt{attempt(pending, "a"), attempt(paidA, "b"), attempt(pending, "c")}, stateUnavailable, ""},
		"time is over":                {open, 0, []*paymentv1.Attempt{attempt(pending, "a")}, stateExpired, ""},
		"expired":                     {expired, 0, []*paymentv1.Attempt{attempt(pending, "a")}, stateExpired, ""},
		"paid":                        {paid, time.Hour, []*paymentv1.Attempt{attempt(paidA, "a"), attempt(pending, "b")}, statePaid, ""},
		"paid after the end":          {paid, 0, []*paymentv1.Attempt{attempt(paidA, "a")}, statePaid, ""},
	} {
		got := checkout(&paymentv1.Payment{Status: c.status, ExpiresAt: timestamppb.New(now.Add(c.left)), Attempts: c.attempts}, now)
		want := checkoutJSON{State: c.state, ExpiresAt: now.Add(c.left).UTC(), QRString: c.qr}
		if c.state == stateReady || c.state == statePreparing {
			want.Method = "qris"
		}
		if c.qr == "va" {
			want.QRString, want.VirtualAccount = "", &virtualAccountJSON{"BCA", "3816"}
		}
		if c.state == stateReady && c.qr != "wallet" {
			want.ExpiresAt = now.Add(time.Hour).UTC()
		}
		if c.qr == "wallet" {
			// The link ends before the payment does.
			want.Method, want.QRString, want.RedirectURL, want.ExpiresAt = "shopeepay", "", "https://wallet", now.Add(30*time.Minute).UTC()
		}
		if c.qr == "va" || c.attempts[0] == lostVA {
			want.Method = "va"
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
}

// A lock means nothing once the payment has ended or money has arrived.
func TestCheckoutHidesLock(t *testing.T) {
	now := time.Now()
	for name, p := range map[string]*paymentv1.Payment{
		"paid":         {Status: paymentv1.PaymentStatus_PAYMENT_STATUS_PAID},
		"expired":      {Status: paymentv1.PaymentStatus_PAYMENT_STATUS_EXPIRED},
		"wrong amount": {Status: paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN, Attempts: []*paymentv1.Attempt{{Status: paymentv1.AttemptStatus_ATTEMPT_STATUS_PAID}}},
	} {
		p.ExpiresAt, p.LockedUntil = timestamppb.New(now.Add(time.Hour)), timestamppb.New(now.Add(time.Minute))
		if got := checkout(p, now); !got.LockedUntil.IsZero() || !got.ServerTime.IsZero() {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

// OVO asks the customer on the phone, so there is nothing to show but the state
// and the lock.
func TestOVOCheckout(t *testing.T) {
	const (
		sending = paymentv1.AttemptStatus_ATTEMPT_STATUS_SENDING
		unknown = paymentv1.AttemptStatus_ATTEMPT_STATUS_UNKNOWN
		pending = paymentv1.AttemptStatus_ATTEMPT_STATUS_PENDING
		failed  = paymentv1.AttemptStatus_ATTEMPT_STATUS_FAILED
	)
	now := time.Now()
	for name, tt := range map[string]struct {
		status            paymentv1.AttemptStatus
		left, lock        time.Duration
		state, method     string
		endsWithTheMethod bool
	}{
		"asked":                     {pending, 15 * time.Minute, 17 * time.Minute, stateReady, "ovo", true},
		"asking":                    {sending, 70 * time.Second, 17 * time.Minute, statePreparing, "ovo", true},
		"lost answer":               {unknown, time.Second, 16 * time.Minute, statePreparing, "ovo", true},
		"still sending, but over":   {sending, 0, 16 * time.Minute, stateUnavailable, "", false},
		"lost, the phone is silent": {unknown, 0, 16 * time.Minute, stateUnavailable, "", false},
		"lost, the lock is over":    {unknown, -16 * time.Minute, 0, stateUnavailable, "", false},
		"nobody approved it":        {pending, 0, 2 * time.Minute, stateUnavailable, "", false},
		"refused":                   {failed, 15 * time.Minute, 0, stateUnavailable, "", false},
	} {
		got := checkout(&paymentv1.Payment{
			Status: paymentv1.PaymentStatus_PAYMENT_STATUS_OPEN, ExpiresAt: timestamppb.New(now.Add(24 * time.Hour)), LockedUntil: timestamppb.New(now.Add(tt.lock)),
			Attempts: []*paymentv1.Attempt{{Status: tt.status, Method: commonv1.Method_METHOD_OVO, ExpiresAt: timestamppb.New(now.Add(tt.left))}},
		}, now)
		want := checkoutJSON{State: tt.state, Method: tt.method, ExpiresAt: now.Add(24 * time.Hour).UTC()}
		if tt.endsWithTheMethod {
			want.ExpiresAt = now.Add(tt.left).UTC()
		}
		if tt.lock > 0 {
			want.LockedUntil, want.ServerTime = now.Add(tt.lock).UTC(), now.UTC()
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
}
