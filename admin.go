package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"golang.org/x/crypto/argon2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
)

const sessionTime = 12 * time.Hour

//go:embed openapi.yaml
var openAPI []byte

var (
	errNoSession = errors.New("the session is missing, over or revoked")
	errBadLogin  = errors.New("the email or the password is wrong")
)

// admins keeps the people who may use the dashboard, and their sessions.
type admins struct{ db *pgxpool.Pool }

// hashing lets one password through at a time, because each needs 19 MiB and
// everybody can send logins.
var hashing = make(chan struct{}, 1)

// hashPassword uses the settings that OWASP recommends. Changing them makes
// every stored password useless.
// https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html
func hashPassword(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case hashing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-hashing }()
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32), nil
}

// command runs the admin command. The password is random and shown once.
func (s admins) command(ctx context.Context, args []string) (string, error) {
	if len(args) != 2 || !strings.Contains(args[1], "@") || args[0] != "create" && args[0] != "reset-password" {
		return "", errors.New("usage: admin create <email> | admin reset-password <email>")
	}
	email, password, salt := strings.ToLower(args[1]), rand.Text(), make([]byte, 16)
	_, _ = rand.Read(salt) // it never fails
	hash, err := hashPassword(ctx, password, salt)
	if err != nil {
		return "", err
	}
	if args[0] == "create" {
		_, err = s.db.Exec(ctx, "INSERT INTO admins (id, email, salt, password_hash) VALUES ($1, $2, $3, $4)", uuid.NewV7().String(), email, salt, hash)
	} else {
		err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			var id string
			err := tx.QueryRow(ctx, "UPDATE admins SET salt = $2, password_hash = $3 WHERE email = $1 RETURNING id", email, salt, hash).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return errors.New("no admin has this email")
			}
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "DELETE FROM sessions WHERE admin_id = $1", id)
			return err
		})
	}
	return fmt.Sprintf("email    %s\npassword %s", email, password), err
}

// login starts a session and returns its token.
func (s admins) login(ctx context.Context, email, password string) (token string, expires time.Time, err error) {
	var id string
	var salt, want []byte
	err = s.db.QueryRow(ctx, "SELECT id, salt, password_hash FROM admins WHERE email = lower($1)", email).Scan(&id, &salt, &want)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", expires, err
	}
	// An unknown email takes as long as a known one, so nobody can find out
	// which emails exist.
	got, err := hashPassword(ctx, password, salt)
	if err != nil {
		return "", expires, err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return "", expires, errBadLogin
	}
	if _, err := s.db.Exec(ctx, "DELETE FROM sessions WHERE expires_at <= now()"); err != nil {
		return "", expires, err
	}
	token = rand.Text()
	hash := sha256.Sum256([]byte(token))
	// The lock makes a new password and this session wait for each other.
	// Without it, a session could start with the old password and stay.
	err = s.db.QueryRow(ctx, `INSERT INTO sessions (hash, admin_id, expires_at)
		SELECT $1, id, now() + $4 FROM (SELECT id FROM admins WHERE id = $2 AND password_hash = $3 FOR SHARE) admin RETURNING expires_at`,
		hash[:], id, want, sessionTime).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", expires, errBadLogin
	}
	if err != nil {
		return "", expires, err
	}
	slog.InfoContext(ctx, "admin logged in", "admin_id", id)
	return token, expires, nil
}

// owner returns the admin of a session.
func (s admins) owner(ctx context.Context, token string) (adminID string, err error) {
	hash := sha256.Sum256([]byte(token))
	err = s.db.QueryRow(ctx, "SELECT admin_id FROM sessions WHERE hash = $1 AND expires_at > now()", hash[:]).Scan(&adminID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoSession
	}
	return adminID, err
}

func (s admins) logout(ctx context.Context, token string) error {
	hash := sha256.Sum256([]byte(token))
	_, err := s.db.Exec(ctx, "DELETE FROM sessions WHERE hash = $1", hash[:])
	return err
}

// emails returns the email of every admin by ID. There are only a few, because each
// is made by hand.
func (s admins) emails(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.Query(ctx, "SELECT id::text, email FROM admins")
	if err != nil {
		return nil, err
	}
	byID := map[string]string{}
	var id, email string
	_, err = pgx.ForEachRow(rows, []any{&id, &email}, func() error { byID[id] = email; return nil })
	return byID, err
}

func (a *api) startSession(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	ctx, span := otel.Tracer("gateway-service").Start(ctx, r.Pattern)
	defer span.End()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || strings.ContainsRune(in.Email, 0) {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body must be a JSON object with email and password")
		return
	}
	token, expires, err := a.admins.login(ctx, in.Email, in.Password)
	if errors.Is(err, errBadLogin) {
		slog.WarnContext(ctx, "login refused")
		writeError(w, http.StatusUnauthorized, "bad_login", err.Error())
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "cannot log in", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}{token, expires})
}

// endSession needs no check of its own. A wrong token ends nothing.
func (a *api) endSession(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := a.admins.logout(ctx, bearer(r)); err != nil {
		slog.ErrorContext(ctx, "cannot log out", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminOpenAPI gives the contract to the page in the dashboard.
func (a *api) adminOpenAPI(w http.ResponseWriter, _ *http.Request, _ string) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(openAPI) // the client is gone if this fails
}

func (a *api) adminListPayments(w http.ResponseWriter, r *http.Request, _ string) {
	q := r.URL.Query()
	in := &paymentv1.AdminListPaymentsRequest{AfterId: strings.ToValidUTF8(q.Get("after"), "")}
	status, ok1 := filter(q, "status", "PAYMENT_STATUS_", paymentv1.PaymentStatus_value)
	method, ok2 := filter(q, "method", "METHOD_", commonv1.Method_value)
	provider, ok3 := filter(q, "provider", "PROVIDER_", commonv1.Provider_value)
	if !ok1 || !ok2 || !ok3 {
		writeError(w, http.StatusBadRequest, "invalid_request", "status, method or provider has an unknown value")
		return
	}
	in.Status, in.Method, in.Provider = paymentv1.PaymentStatus(status), commonv1.Method(method), commonv1.Provider(provider)
	res, err := a.payments.AdminListPayments(r.Context(), in)
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	out := struct {
		Payments []adminPaymentJSON `json:"payments"`
		More     bool               `json:"more"`
	}{Payments: []adminPaymentJSON{}, More: res.GetMore()}
	for _, p := range res.GetPayments() {
		out.Payments = append(out.Payments, a.renderAdmin(p))
	}
	writeJSON(w, http.StatusOK, out)
}

// filter reads a query parameter as the number of an enum. It is 0 if missing.
func filter(q url.Values, name, prefix string, values map[string]int32) (int32, bool) {
	want := q.Get(name)
	if want == "" {
		return 0, true
	}
	v := values[prefix+strings.ToUpper(want)]
	return v, v != 0 && want == strings.ToLower(want)
}

func (a *api) adminGetPayment(w http.ResponseWriter, r *http.Request, _ string) {
	res, err := a.payments.AdminGetPayment(r.Context(), &paymentv1.AdminGetPaymentRequest{PaymentId: strings.ToValidUTF8(r.PathValue("id"), "")})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a.renderAdmin(res.GetPayment()))
}

// adminDecideRefund needs no Idempotency-Key. Only a refund that waits for a
// decision takes one, so a repeated request changes nothing.
func (a *api) adminDecideRefund(w http.ResponseWriter, r *http.Request, adminID string) {
	var in struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if !readNote(w, r, &in, &in.Note) {
		return
	}
	to := map[string]paymentv1.RefundStatus{"succeeded": paymentv1.RefundStatus_REFUND_STATUS_SUCCEEDED, "failed": paymentv1.RefundStatus_REFUND_STATUS_FAILED}[in.Status]
	if to == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be succeeded or failed")
		return
	}
	res, err := a.payments.AdminDecideRefund(r.Context(), &paymentv1.AdminDecideRefundRequest{
		PaymentId: strings.ToValidUTF8(r.PathValue("id"), ""), RefundId: strings.ToValidUTF8(r.PathValue("refund"), ""), Status: to, Note: in.Note, AdminId: adminID,
	})
	if err != nil {
		writeCallError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a.renderAdmin(res.GetPayment()))
}

// readNote reads the body into in and checks its note. If it is false, the
// request was answered.
func readNote(w http.ResponseWriter, r *http.Request, in any, note *string) bool {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body must be a JSON object with only the documented fields")
		return false
	}
	// The contract counts the spaces around the note too.
	length := utf8.RuneCountInString(*note)
	*note = strings.TrimSpace(*note)
	if *note == "" || length > 1000 || strings.ContainsRune(*note, 0) {
		writeError(w, http.StatusBadRequest, "invalid_request", "note must have 1 to 1000 characters")
		return false
	}
	return true
}

func (a *api) adminListReviews(w http.ResponseWriter, r *http.Request, _ string) {
	q := r.URL.Query()
	want, ok := filter(q, "status", "REVIEW_STATUS_", paymentv1.ReviewStatus_value)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be open or done")
		return
	}
	res, err := a.payments.AdminListReviews(r.Context(), &paymentv1.AdminListReviewsRequest{Status: paymentv1.ReviewStatus(want), AfterId: strings.ToValidUTF8(q.Get("after"), "")})
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	out := struct {
		Reviews []reviewJSON `json:"reviews"`
		More    bool         `json:"more"`
	}{Reviews: []reviewJSON{}, More: res.GetMore()}
	for _, v := range res.GetReviews() {
		out.Reviews = append(out.Reviews, renderReview(v))
	}
	writeJSON(w, http.StatusOK, out)
}

// adminCloseReview needs no Idempotency-Key. Only an open review can end, so a
// repeated request changes nothing.
func (a *api) adminCloseReview(w http.ResponseWriter, r *http.Request, adminID string) {
	var in struct {
		Note string `json:"note"`
	}
	if !readNote(w, r, &in, &in.Note) {
		return
	}
	res, err := a.payments.AdminCloseReview(r.Context(), &paymentv1.AdminCloseReviewRequest{ReviewId: strings.ToValidUTF8(r.PathValue("id"), ""), Note: in.Note, AdminId: adminID})
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, renderReview(res.GetReview()))
}

func writeReviewError(w http.ResponseWriter, r *http.Request, err error) {
	if status.Code(err) == codes.NotFound {
		writeError(w, http.StatusNotFound, "not_found", "no such review")
		return
	}
	writeCallError(w, r, err)
}

type reviewJSON struct {
	ID                    string     `json:"id"`
	PaymentID             string     `json:"payment_id"`
	OrderReference        string     `json:"order_reference"`
	AttemptID             string     `json:"attempt_id"`
	Method                string     `json:"method"`
	Provider              string     `json:"provider"`
	ProviderTransactionID string     `json:"provider_transaction_id"`
	AmountIDR             int64      `json:"amount_idr"`
	Reason                string     `json:"reason"`
	Status                string     `json:"status"`
	PaidAt                time.Time  `json:"paid_at"`
	CreatedAt             time.Time  `json:"created_at"`
	DoneAt                *time.Time `json:"done_at,omitempty"`
	AdminID               string     `json:"admin_id,omitempty"`
	Note                  string     `json:"note,omitempty"`
	// What can be done with the money: a refund of this amount, or nothing now.
	RefundableIDR    int64 `json:"refundable_idr"`
	RefundInProgress bool  `json:"refund_in_progress"`
}

func renderReview(v *paymentv1.Review) reviewJSON {
	out := reviewJSON{
		ID: v.GetId(), PaymentID: v.GetPaymentId(), OrderReference: v.GetOrderReference(), AttemptID: v.GetAttemptId(),
		Method: enumName(v.GetMethod(), "METHOD_"), Provider: enumName(v.GetProvider(), "PROVIDER_"),
		ProviderTransactionID: v.GetProviderTransactionId(), AmountIDR: v.GetAmountIdr(),
		Reason: enumName(v.GetReason(), "REVIEW_REASON_"), Status: enumName(v.GetStatus(), "REVIEW_STATUS_"),
		PaidAt: v.GetPaidAt().AsTime(), CreatedAt: v.GetCreatedAt().AsTime(), AdminID: v.GetAdminId(), Note: v.GetNote(),
		RefundableIDR: v.GetRefundableIdr(), RefundInProgress: v.GetRefundInProgress(),
	}
	if v.GetDoneAt() != nil {
		out.DoneAt = new(v.GetDoneAt().AsTime())
	}
	return out
}

// adminPaymentJSON is a payment with what only an admin needs.
type adminPaymentJSON struct {
	paymentJSON
	Attempts []adminAttemptJSON `json:"attempts"` // hides the field of paymentJSON
	Refunds  []adminRefundJSON  `json:"refunds"`  // this too
}

type adminRefundJSON struct {
	refundJSON
	ReferenceID      string        `json:"reference_id"`
	ProviderRefundID string        `json:"provider_refund_id,omitempty"`
	ProviderCode     string        `json:"provider_code,omitempty"`
	AdminID          string        `json:"admin_id,omitempty"`
	Decision         *decisionJSON `json:"decision,omitempty"`
}

type decisionJSON struct {
	AdminID   string    `json:"admin_id"`
	Status    string    `json:"status"`
	Note      string    `json:"note"`
	DecidedAt time.Time `json:"decided_at"`
}

type adminAttemptJSON struct {
	attemptJSON
	ReferenceID           string     `json:"reference_id"`
	ProviderTransactionID string     `json:"provider_transaction_id,omitempty"`
	UnknownAt             *time.Time `json:"unknown_at,omitempty"`
	RefundableIDR         int64      `json:"refundable_idr"`
}

func (a *api) renderAdmin(p *paymentv1.Payment) adminPaymentJSON {
	out := adminPaymentJSON{paymentJSON: a.render(p), Refunds: []adminRefundJSON{}}
	for i, t := range p.GetAttempts() {
		j := adminAttemptJSON{attemptJSON: out.paymentJSON.Attempts[i], ReferenceID: t.GetReferenceId(), ProviderTransactionID: t.GetProviderTransactionId(), RefundableIDR: t.GetRefundableIdr()}
		if t.GetUnknownAt() != nil {
			j.UnknownAt = new(t.GetUnknownAt().AsTime())
		}
		out.Attempts = append(out.Attempts, j)
	}
	for _, f := range p.GetRefunds() {
		j := adminRefundJSON{refundJSON: renderRefund(f), ReferenceID: f.GetReferenceId(), ProviderRefundID: f.GetProviderRefundId(), ProviderCode: f.GetProviderCode(), AdminID: f.GetAdminId()}
		if d := f.GetDecision(); d != nil {
			j.Decision = &decisionJSON{d.GetAdminId(), enumName(d.GetStatus(), "REFUND_STATUS_"), d.GetNote(), d.GetDecidedAt().AsTime()}
		}
		out.Refunds = append(out.Refunds, j)
	}
	return out
}
