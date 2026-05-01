package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/support"
)

type methodJSON struct {
	Method    string      `json:"method"`
	Providers []routeJSON `json:"providers"`
}

type routeJSON struct {
	Provider               string `json:"provider"`
	Payments               bool   `json:"payments"`
	Refunds                bool   `json:"refunds"`
	HasCredentials         bool   `json:"has_credentials"`
	SupportsRefunds        bool   `json:"supports_refunds"`
	SupportsPartialRefunds bool   `json:"supports_partial_refunds"`
}

// renderRoutes groups the routes by method. Those of one method follow each other.
func renderRoutes(all []*providerv1.Route) []methodJSON {
	out := []methodJSON{}
	for _, r := range all {
		method := enumName(r.GetMethod(), "METHOD_")
		if len(out) == 0 || out[len(out)-1].Method != method {
			out = append(out, methodJSON{Method: method})
		}
		m := &out[len(out)-1]
		m.Providers = append(m.Providers, routeJSON{
			Provider: enumName(r.GetProvider(), "PROVIDER_"), Payments: r.GetPayments(), Refunds: r.GetRefunds(),
			HasCredentials: r.GetHasCredentials(), SupportsRefunds: support.Refunds(r.GetProvider(), r.GetMethod()),
			SupportsPartialRefunds: support.PartialRefunds(r.GetProvider(), r.GetMethod()),
		})
	}
	return out
}

func (a *api) adminListMethods(w http.ResponseWriter, r *http.Request, _ string) {
	res, err := a.providers.ListRoutes(r.Context(), &providerv1.ListRoutesRequest{})
	if err != nil {
		writeRouteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Methods []methodJSON `json:"methods"`
	}{renderRoutes(res.GetRoutes())})
}

func (a *api) adminUpdateMethod(w http.ResponseWriter, r *http.Request, adminID string) {
	method, ok := methods[r.PathValue("method")]
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "no such method")
		return
	}
	// Pointers, because a switch that is missing must not count as off.
	var in struct {
		Providers []struct {
			Provider string `json:"provider"`
			Payments *bool  `json:"payments"`
			Refunds  *bool  `json:"refunds"`
		} `json:"providers"`
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	err := d.Decode(&in)
	if _, end := d.Token(); err != nil || !errors.Is(end, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body must be a JSON object with only the documented fields")
		return
	}
	var routes []*providerv1.Route
	for _, p := range in.Providers {
		i := slices.IndexFunc(providerIDs, func(id commonv1.Provider) bool { return enumName(id, "PROVIDER_") == p.Provider })
		if i < 0 || p.Payments == nil || p.Refunds == nil || slices.ContainsFunc(routes, func(r *providerv1.Route) bool { return r.GetProvider() == providerIDs[i] }) {
			routes = nil
			break
		}
		routes = append(routes, &providerv1.Route{Provider: providerIDs[i], Payments: *p.Payments, Refunds: *p.Refunds})
	}
	if len(routes) != len(providerIDs) {
		writeError(w, http.StatusBadRequest, "invalid_request", "providers must have xendit, midtrans and doku once each, with payments and refunds")
		return
	}
	res, err := a.providers.UpdateRoutes(r.Context(), &providerv1.UpdateRoutesRequest{Method: method.id, Routes: routes, AdminId: adminID})
	if err != nil {
		writeRouteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, renderRoutes(res.GetRoutes())[0])
}

var providerIDs = []commonv1.Provider{commonv1.Provider_PROVIDER_XENDIT, commonv1.Provider_PROVIDER_MIDTRANS, commonv1.Provider_PROVIDER_DOKU}

func writeRouteError(w http.ResponseWriter, r *http.Request, err error) {
	switch status.Code(err) {
	case codes.NotFound:
		writeError(w, http.StatusNotFound, "not_found", "no such entry")
	case codes.FailedPrecondition:
		writeError(w, http.StatusUnprocessableEntity, "not_supported", status.Convert(err).Message())
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted:
		slog.WarnContext(r.Context(), "provider-service is not available", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
	default:
		slog.ErrorContext(r.Context(), "provider-service failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "try again later")
	}
}
