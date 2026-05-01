package main

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// providers is provider-service. Only the calls of the admin pages work.
type providers struct {
	providerv1.ProviderServiceClient
	updated *providerv1.UpdateRoutesRequest
	after   string
	err     error
}

const (
	xenditID   = commonv1.Provider_PROVIDER_XENDIT
	midtransID = commonv1.Provider_PROVIDER_MIDTRANS
	dokuID     = commonv1.Provider_PROVIDER_DOKU
	vaID       = commonv1.Method_METHOD_VA
	danaID     = commonv1.Method_METHOD_DANA
)

func (p *providers) ListRoutes(context.Context, *providerv1.ListRoutesRequest, ...grpc.CallOption) (*providerv1.ListRoutesResponse, error) {
	return &providerv1.ListRoutesResponse{Routes: []*providerv1.Route{
		{Method: vaID, Provider: dokuID, Payments: true, HasCredentials: true},
		{Method: vaID, Provider: xenditID, HasCredentials: true},
		{Method: danaID, Provider: xenditID, Payments: true, Refunds: true, HasCredentials: true},
		{Method: danaID, Provider: midtransID},
		{Method: commonv1.Method_METHOD_SHOPEEPAY, Provider: midtransID},
	}}, p.err
}

func (p *providers) UpdateRoutes(_ context.Context, r *providerv1.UpdateRoutesRequest, _ ...grpc.CallOption) (*providerv1.UpdateRoutesResponse, error) {
	p.updated = r
	return &providerv1.UpdateRoutesResponse{Routes: []*providerv1.Route{{Method: r.GetMethod(), Provider: dokuID, Payments: true, HasCredentials: true}}}, p.err
}

const (
	listPath   = "/v1/admin/methods"
	updatePath = "/v1/admin/methods/dana"
	updateBody = `{"providers":[{"provider":"doku","payments":true,"refunds":false},{"provider":"xendit","payments":false,"refunds":true},{"provider":"midtrans","payments":false,"refunds":false}]}`
)

func TestAdminMethods(t *testing.T) {
	session := map[string]string{"Authorization": "Bearer session"}
	w := call(t, &payments{}, "GET", listPath, "", session)
	const want = `{"methods":[{"method":"va","providers":[{"provider":"doku","payments":true,"refunds":false,"has_credentials":true,"supports_refunds":false,"supports_partial_refunds":false},{"provider":"xendit","payments":false,"refunds":false,"has_credentials":true,"supports_refunds":false,"supports_partial_refunds":false}]},` +
		`{"method":"dana","providers":[{"provider":"xendit","payments":true,"refunds":true,"has_credentials":true,"supports_refunds":true,"supports_partial_refunds":true},{"provider":"midtrans","payments":false,"refunds":false,"has_credentials":false,"supports_refunds":true,"supports_partial_refunds":true}]},` +
		`{"method":"shopeepay","providers":[{"provider":"midtrans","payments":false,"refunds":false,"has_credentials":false,"supports_refunds":true,"supports_partial_refunds":false}]}]}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("list: got %d %s", w.Code, w.Body)
	}

	p := &payments{}
	w = call(t, p, "POST", updatePath, updateBody, session)
	sent := &providerv1.UpdateRoutesRequest{Method: danaID, AdminId: "admin1", Routes: []*providerv1.Route{{Provider: dokuID, Payments: true}, {Provider: xenditID, Refunds: true}, {Provider: midtransID}}}
	if w.Code != 200 || !strings.HasPrefix(w.Body.String(), `{"method":"dana","providers":[{"provider":"doku",`) || !proto.Equal(p.providers.updated, sent) {
		t.Errorf("update: got %d %s, sent %v", w.Code, w.Body, p.providers.updated)
	}

	for name, tt := range map[string]struct {
		path, body string
		headers    map[string]string
		code       int
	}{
		"a merchant":            {updatePath, updateBody, nil, 401},
		"nobody":                {updatePath, updateBody, map[string]string{"Authorization": "none"}, 401},
		"unknown method":        {"/v1/admin/methods/cash", updateBody, session, 404},
		"no body":               {updatePath, "", session, 400},
		"no providers":          {updatePath, `{}`, session, 400},
		"a provider is missing": {updatePath, `{"providers":[{"provider":"doku","payments":true,"refunds":false}]}`, session, 400},
		"twice":                 {updatePath, strings.Replace(updateBody, "midtrans", "doku", 1), session, 400},
		"unknown provider":      {updatePath, strings.Replace(updateBody, "midtrans", "stripe", 1), session, 400},
		"upper case":            {updatePath, strings.Replace(updateBody, "midtrans", "MIDTRANS", 1), session, 400},
		"unspecified":           {updatePath, strings.Replace(updateBody, "midtrans", "unspecified", 1), session, 400},
		"a switch is missing":   {updatePath, strings.Replace(updateBody, `"payments":true,`, "", 1), session, 400},
		"a switch is null":      {updatePath, strings.Replace(updateBody, `"refunds":true`, `"refunds":null`, 1), session, 400},
		"unknown field":         {updatePath, strings.Replace(updateBody, `{"providers"`, `{"secret":"x","providers"`, 1), session, 400},
		"two values":            {updatePath, updateBody + "{}", session, 400},
	} {
		p := &payments{}
		if w := call(t, p, "POST", tt.path, tt.body, tt.headers); w.Code != tt.code || p.providers.updated != nil {
			t.Errorf("%s: got %d %s", name, w.Code, w.Body)
		}
	}
	if w := call(t, &payments{}, "GET", listPath, "", nil); w.Code != 401 {
		t.Errorf("a merchant reads the settings: got %d", w.Code)
	}

	for code, want := range map[codes.Code]int{codes.Aborted: 503, codes.Unavailable: 503, codes.DeadlineExceeded: 503, codes.Internal: 500, codes.InvalidArgument: 500} {
		for method, path := range map[string]string{"GET": listPath, "POST": updatePath} {
			p := &payments{providers: providers{err: status.Error(code, "secret detail")}}
			if w := call(t, p, method, path, updateBody, session); w.Code != want || strings.Contains(w.Body.String(), "secret") {
				t.Errorf("%s with %s: got %d %s", method, code, w.Code, w.Body)
			}
		}
	}
	p = &payments{providers: providers{err: status.Error(codes.FailedPrecondition, "doku has no credentials for this method")}}
	if w := call(t, p, "POST", updatePath, updateBody, session); w.Code != 422 || !strings.Contains(w.Body.String(), "doku has no credentials") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}
