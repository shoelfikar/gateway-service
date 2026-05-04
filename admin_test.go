package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

// fakeAdmins knows one admin with one session.
type fakeAdmins struct{}

func (fakeAdmins) login(_ context.Context, email, password string) (string, time.Time, error) {
	switch {
	case email == "broken@example.com":
		return "", time.Time{}, errors.New("no database")
	case email != "a@example.com" || password != "right":
		return "", time.Time{}, errBadLogin
	}
	return "session", time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC), nil
}

func (fakeAdmins) owner(_ context.Context, token string) (string, error) {
	if token != "session" {
		return "", errNoSession
	}
	return "admin1", nil
}

func (fakeAdmins) emails(context.Context) (map[string]string, error) {
	return map[string]string{"admin1": "a@example.com"}, nil
}

func (fakeAdmins) logout(_ context.Context, token string) error {
	if token == "broken" {
		return errors.New("no database")
	}
	return nil
}

func TestLoginRequest(t *testing.T) {
	for body, want := range map[string]struct {
		code int
		text string
	}{
		`{"email":"a@example.com","password":"right"}`:      {201, `{"token":"session","expires_at":"2026-12-28T13:00:00Z"}`},
		`{"email":"a@example.com","password":"wrong"}`:      {401, "bad_login"},
		`{"email":"b@example.com","password":"right"}`:      {401, "bad_login"},
		`{"email":"broken@example.com","password":"right"}`: {503, "unavailable"},
		`{"email":"a\u0000","password":"right"}`:            {400, "invalid_request"},
		`{"email":`:                                         {400, "invalid_request"},
		`{"email":"` + strings.Repeat("a", 5000) + `"}`:     {400, "invalid_request"},
	} {
		if w := call(t, &payments{}, "POST", "/v1/admin/session", body, nil); w.Code != want.code || !strings.Contains(w.Body.String(), want.text) {
			t.Errorf("%.60s: got %d %s", body, w.Code, w.Body)
		}
	}
	for token, want := range map[string]int{"session": 204, "none": 204, "Bearer broken": 503} {
		if w := call(t, &payments{}, "DELETE", "/v1/admin/session", "", map[string]string{"Authorization": token}); w.Code != want {
			t.Errorf("logout with %q: got %d", token, w.Code)
		}
	}
}

func TestAdminPayments(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	w := call(t, p, "GET", "/v1/admin/payments?status=paid&method=qris&provider=xendit&after=pay0", "", session)
	want := &paymentv1.AdminListPaymentsRequest{Status: paymentv1.PaymentStatus_PAYMENT_STATUS_PAID, Method: commonv1.Method_METHOD_QRIS, Provider: commonv1.Provider_PROVIDER_XENDIT, AfterId: "pay0"}
	if w.Code != 200 || !proto.Equal(p.listed, want) {
		t.Errorf("got %d, sent %v", w.Code, p.listed)
	}
	const payment = `{"id":"pay1","order_reference":"order-1","amount_idr":10000,"status":"open","checkout_url":"https://pay.example.com/token1","created_at":"2026-12-28T01:00:00Z","expires_at":"2026-12-29T01:00:00Z",` +
		`"attempts":[{"id":"att1","method":"qris","provider":"xendit","status":"not_created","not_created_reason":"rejected","created_at":"2026-12-28T01:00:00Z","expires_at":"2026-12-29T01:00:00Z","reference_id":"ref1","refundable_idr":0}],"refunds":[]}`
	if got := strings.TrimSpace(w.Body.String()); got != `{"payments":[`+payment+`],"more":true}` {
		t.Errorf("list: got %s", got)
	}
	if w := call(t, p, "GET", "/v1/admin/payments?status=expired", "", session); w.Body.String() != `{"payments":[],"more":false}`+"\n" {
		t.Errorf("empty list: got %s", w.Body)
	}
	if w := call(t, p, "GET", "/v1/admin/payments/pay1", "", session); w.Code != 200 || strings.TrimSpace(w.Body.String()) != payment || p.adminGot != "pay1" {
		t.Errorf("detail: got %d %s", w.Code, w.Body)
	}
	if w := call(t, &payments{err: status.Error(codes.NotFound, "")}, "GET", "/v1/admin/payments/x", "", session); w.Code != 404 {
		t.Errorf("got %d", w.Code)
	}
	for _, q := range []string{"status=x", "status=PAID", "status=unspecified", "method=cash", "provider=stripe"} {
		if w := call(t, p, "GET", "/v1/admin/payments?"+q, "", session); w.Code != 400 {
			t.Errorf("%s: got %d", q, w.Code)
		}
	}
	// An API key opens no admin page, and a session is no API key.
	for _, path := range []string{"/v1/admin/payments", "/v1/admin/payments/pay1"} {
		for _, token := range []string{"none", "Bearer good", "Bearer "} {
			p := &payments{}
			if w := call(t, p, "GET", path, "", map[string]string{"Authorization": token}); w.Code != 401 || p.listed != nil || p.adminGot != "" {
				t.Errorf("%s with %q: got %d", path, token, w.Code)
			}
		}
	}
	if w := call(t, p, "GET", "/v1/payments/pay1", "", session); w.Code != 401 {
		t.Errorf("a session as API key: got %d", w.Code)
	}
}

func TestAdmins(t *testing.T) {
	pool := testDB(t)
	s := admins{pool}
	run := func(args ...string) (password string) {
		t.Helper()
		out, err := s.command(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(out)[3]
	}
	login := func(email, password string) string {
		t.Helper()
		token, expires, err := s.login(t.Context(), email, password)
		if left := time.Until(expires); err != nil || left < sessionTime-time.Minute || left > sessionTime+time.Minute {
			t.Fatalf("got %v, %v", expires, err)
		}
		return token
	}
	valid := func(token string) bool {
		t.Helper()
		id, err := s.owner(t.Context(), token)
		if err != nil && !errors.Is(err, errNoSession) {
			t.Fatal(err)
		}
		return id != ""
	}

	password, other := run("create", "Admin@Example.com"), run("create", "other@example.com")
	first, second, others := login("admin@example.com", password), login("ADMIN@example.com", password), login("other@example.com", other)
	if !valid(first) || !valid(second) || !valid(others) || valid("") || valid("wrong") {
		t.Error("only the tokens of a login may be valid")
	}
	if id, err := s.owner(t.Context(), first); err != nil {
		t.Error(err)
	} else if byID, err := s.emails(t.Context()); err != nil || len(byID) != 2 || byID[id] != "admin@example.com" {
		t.Errorf("emails: got %v, %v", byID, err)
	}
	for _, c := range [][2]string{{"admin@example.com", other}, {"admin@example.com", ""}, {"nobody@example.com", password}, {"nobody@example.com", ""}, {"", ""}} {
		if token, _, err := s.login(t.Context(), c[0], c[1]); !errors.Is(err, errBadLogin) || token != "" {
			t.Errorf("%v: got %q, %v", c, token, err)
		}
	}

	if err := s.logout(t.Context(), first); err != nil || valid(first) || !valid(second) {
		t.Errorf("a logout must end one session: %v", err)
	}
	if _, err := pool.Exec(t.Context(), "UPDATE sessions SET expires_at = now() WHERE admin_id = (SELECT id FROM admins WHERE email = 'other@example.com')"); err != nil || valid(others) {
		t.Errorf("a session must end by itself: %v", err)
	}
	fresh := run("reset-password", "admin@example.com")
	if _, _, err := s.login(t.Context(), "admin@example.com", password); !errors.Is(err, errBadLogin) || valid(second) {
		t.Errorf("a new password must end the old one and its sessions: %v", err)
	}
	login("admin@example.com", fresh)
	var rows int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("a login must delete sessions that are over: %d left, %v", rows, err)
	}

	for _, args := range [][]string{{}, {"create"}, {"create", "x"}, {"create", "admin@EXAMPLE.com"}, {"reset-password", "nobody@example.com"}, {"delete", "admin@example.com"}} {
		if out, err := s.command(t.Context(), args); err == nil {
			t.Errorf("%v: got %q", args, out)
		}
	}
}

// A login that has read the old password must not start a session after the
// password is replaced.
func TestLoginDuringReset(t *testing.T) {
	pool := testDB(t)
	s := admins{pool}
	out, err := s.command(t.Context(), []string{"create", "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	password := strings.Fields(out)[3]
	// The login has its own connection, so its last query stays visible.
	own, err := pgxpool.New(t.Context(), pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	hashing <- struct{}{} // the login stops here, after it read the old hash
	done := make(chan error, 1)
	go func() {
		_, _, err := admins{own}.login(t.Context(), "a@example.com", password)
		done <- err
	}()
	waitFor := func(state string) {
		t.Helper()
		for range 500 {
			var ok bool
			if err := pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE "+state+")").Scan(&ok); err != nil {
				t.Fatal(err)
			}
			if ok {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("never saw %s", state)
	}
	waitFor("query LIKE 'SELECT id, salt%' AND state = 'idle'")
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "UPDATE admins SET password_hash = 'new'"); err != nil {
		t.Fatal(err)
	}
	<-hashing
	waitFor("query LIKE 'INSERT INTO sessions%' AND wait_event_type = 'Lock'")
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, errBadLogin) {
		t.Errorf("got %v", err)
	}
}
