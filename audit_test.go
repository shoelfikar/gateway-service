package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

func (p *providers) ListAuditLogs(_ context.Context, r *providerv1.ListAuditLogsRequest, _ ...grpc.CallOption) (*providerv1.ListAuditLogsResponse, error) {
	p.after = r.GetAfterId()
	at := timestamppb.New(time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC))
	return &providerv1.ListAuditLogsResponse{More: true, AuditLogs: []*providerv1.AuditLog{
		{Id: "log3", CreatedAt: at, AdminId: "admin1", Change: &providerv1.AuditLog_Routes{Routes: &providerv1.RoutesChange{
			Method: danaID, Old: []*providerv1.Route{{Provider: dokuID, Payments: true}}, New: []*providerv1.Route{{Provider: dokuID, Refunds: true}},
		}}},
		{Id: "log2", CreatedAt: at, AdminId: "gone", Change: &providerv1.AuditLog_Routes{Routes: &providerv1.RoutesChange{Method: vaID}}},
		{Id: "log1", CreatedAt: at, Change: &providerv1.AuditLog_Credentials{Credentials: &providerv1.CredentialsChange{
			Provider: xenditID, Credentials: []*providerv1.CredentialChange{{Name: "XENDIT_SECRET_KEY", Action: providerv1.CredentialAction_CREDENTIAL_ACTION_REPLACED}},
		}}},
	}}, p.err
}

func TestAuditLogs(t *testing.T) {
	const path = "/v1/admin/audit-logs"
	session := map[string]string{"Authorization": "Bearer session"}
	p := &payments{}
	w := call(t, p, "GET", path+"?after=log4", "", session)
	const want = `{"audit_logs":[{"id":"log3","created_at":"2026-12-28T02:00:00Z","admin_id":"admin1","admin_email":"a@example.com","type":"method_settings","method":"dana","old":[{"provider":"doku","payments":true,"refunds":false}],"new":[{"provider":"doku","payments":false,"refunds":true}]},` +
		`{"id":"log2","created_at":"2026-12-28T02:00:00Z","admin_id":"gone","type":"method_settings","method":"va"},` +
		`{"id":"log1","created_at":"2026-12-28T02:00:00Z","type":"credentials","provider":"xendit","credentials":[{"name":"XENDIT_SECRET_KEY","action":"replaced"}]}],"more":true}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want || p.providers.after != "log4" {
		t.Errorf("got %d %s after %q", w.Code, w.Body, p.providers.after)
	}
	if w := call(t, p, "GET", path, "", nil); w.Code != 401 {
		t.Errorf("a merchant reads the audit log: got %d", w.Code)
	}
	for code, want := range map[codes.Code]int{codes.NotFound: 404, codes.Aborted: 503, codes.Internal: 500} {
		p := &payments{providers: providers{err: status.Error(code, "secret detail")}}
		if w := call(t, p, "GET", path, "", session); w.Code != want || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s: got %d %s", code, w.Code, w.Body)
		}
	}
}
