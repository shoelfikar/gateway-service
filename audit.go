package main

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// auditJSON is a change of the settings of a method or of the credentials of a
// provider. Type tells which, and so which of the other fields are there.
type auditJSON struct {
	ID          string           `json:"id"`
	CreatedAt   time.Time        `json:"created_at"`
	AdminID     string           `json:"admin_id,omitempty"`
	AdminEmail  string           `json:"admin_email,omitempty"`
	Type        string           `json:"type"`
	Method      string           `json:"method,omitempty"`
	Old         []switchesJSON   `json:"old,omitempty"`
	New         []switchesJSON   `json:"new,omitempty"`
	Provider    string           `json:"provider,omitempty"`
	Credentials []credentialJSON `json:"credentials,omitempty"`
}

type switchesJSON struct {
	Provider string `json:"provider"`
	Payments bool   `json:"payments"`
	Refunds  bool   `json:"refunds"`
}

type credentialJSON struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

func (a *api) adminListAuditLogs(w http.ResponseWriter, r *http.Request, _ string) {
	res, err := a.providers.ListAuditLogs(r.Context(), &providerv1.ListAuditLogsRequest{AfterId: strings.ToValidUTF8(r.URL.Query().Get("after"), "")})
	if err != nil {
		writeRouteError(w, r, err)
		return
	}
	emails, err := a.admins.emails(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot read the admins", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
		return
	}
	out := struct {
		AuditLogs []auditJSON `json:"audit_logs"`
		More      bool        `json:"more"`
	}{AuditLogs: []auditJSON{}, More: res.GetMore()}
	for _, e := range res.GetAuditLogs() {
		j := auditJSON{ID: e.GetId(), CreatedAt: e.GetCreatedAt().AsTime(), AdminID: e.GetAdminId(), AdminEmail: emails[e.GetAdminId()]}
		if c := e.GetRoutes(); c != nil {
			j.Type, j.Method, j.Old, j.New = "method_settings", enumName(c.GetMethod(), "METHOD_"), switches(c.GetOld()), switches(c.GetNew())
		}
		if c := e.GetCredentials(); c != nil {
			j.Type, j.Provider = "credentials", enumName(c.GetProvider(), "PROVIDER_")
			for _, v := range c.GetCredentials() {
				j.Credentials = append(j.Credentials, credentialJSON{v.GetName(), enumName(v.GetAction(), "CREDENTIAL_ACTION_")})
			}
		}
		out.AuditLogs = append(out.AuditLogs, j)
	}
	writeJSON(w, http.StatusOK, out)
}

func switches(all []*providerv1.Route) (out []switchesJSON) {
	for _, r := range all {
		out = append(out, switchesJSON{enumName(r.GetProvider(), "PROVIDER_"), r.GetPayments(), r.GetRefunds()})
	}
	return out
}
