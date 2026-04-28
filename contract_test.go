package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
)

var loadContract = sync.OnceValues(func() (*openapi3.T, error) { return openapi3.NewLoader().LoadFromFile("openapi.yaml") })

func contract(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := loadContract()
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// matchContract fails the test if openapi.yaml does not describe the answer of
// a route, such as "GET /v1/payments/{id}".
func matchContract(t *testing.T, route string, w *httptest.ResponseRecorder) {
	t.Helper()
	if slices.Contains(internal, route) {
		return
	}
	doc := contract(t)
	method, path, _ := strings.Cut(route, " ")
	item := doc.Paths.Value(path)
	if item == nil || item.GetOperation(method) == nil {
		t.Errorf("openapi.yaml does not have %q", route)
		return
	}
	op, body := item.GetOperation(method), w.Body.Bytes()
	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: &http.Request{Method: method}, Route: &routers.Route{Spec: doc, Operation: op}},
		Status:                 w.Code, Header: w.Header(), Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	in.SetBodyBytes(body)
	if err := openapi3filter.ValidateResponse(t.Context(), in); err != nil {
		t.Errorf("%s: the answer %d %s is not in openapi.yaml: %v", route, w.Code, body, err)
		return
	}
	content := op.Responses.Status(w.Code).Value.Content
	if len(content) == 0 {
		if len(body) > 0 {
			t.Errorf("%s: openapi.yaml has no body for %d, got %s", route, w.Code, body)
		}
		return
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if more := unknownFields(v, []*openapi3.Schema{content.Get("application/json").Schema.Value}, ""); len(more) > 0 {
		t.Errorf("%s: openapi.yaml does not have the fields%s of %d", route, strings.Join(more, ","), w.Code)
	}
}

// unknownFields returns the fields of v that none of the schemas has. The
// contract itself allows them, because later versions may add some.
func unknownFields(v any, schemas []*openapi3.Schema, at string) (more []string) {
	for i := 0; i < len(schemas); i++ { // it grows
		for _, part := range schemas[i].AllOf {
			schemas = append(schemas, part.Value)
		}
	}
	switch v := v.(type) {
	case map[string]any:
		for name, field := range v {
			var of []*openapi3.Schema
			for _, s := range schemas {
				if p := s.Properties[name]; p != nil {
					of = append(of, p.Value)
				}
			}
			if of == nil {
				more = append(more, " "+at+name)
				continue
			}
			more = append(more, unknownFields(field, of, at+name+".")...)
		}
	case []any:
		var of []*openapi3.Schema
		for _, s := range schemas {
			if s.Items != nil {
				of = append(of, s.Items.Value)
			}
		}
		for _, item := range v {
			more = append(more, unknownFields(item, of, at)...)
		}
	}
	return more
}

// Validate also checks that every example fits its schema.
func TestContractIsValid(t *testing.T) {
	if err := contract(t).Validate(t.Context()); err != nil {
		t.Error(err)
	}
}

// sources returns the code of the service without the tests.
func sources(t *testing.T) map[string]*ast.File {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		if files[name], err = parser.ParseFile(token.NewFileSet(), name, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// internal are the routes that only our own pages and Docker use.
var internal = []string{"GET /healthz", "GET /v1/admin/openapi.yaml", "GET /v1/checkout/{token}"}

func TestRoutesAreInContract(t *testing.T) {
	var inCode, written []string
	for name, file := range sources(t) {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			f, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || f.Sel.Name != "Handle" && f.Sel.Name != "HandleFunc" {
				return true
			}
			pattern, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				t.Errorf("%s has a route that this test cannot read, write it as a string", name)
				return true
			}
			route, _ := strconv.Unquote(pattern.Value)
			inCode = append(inCode, route)
			return true
		})
	}
	for path, item := range contract(t).Paths.Map() {
		for method := range item.Operations() {
			written = append(written, method+" "+path)
		}
	}
	for _, route := range inCode {
		if slices.Contains(written, route) == slices.Contains(internal, route) {
			t.Errorf("%s must be either in openapi.yaml or in internal", route)
		}
	}
	for _, route := range append(written, internal...) {
		if !slices.Contains(inCode, route) {
			t.Errorf("the code does not have %s", route)
		}
	}
}

func TestContractIsForAdmins(t *testing.T) {
	const path = "/v1/admin/openapi.yaml"
	w := call(t, &payments{}, "GET", path, "", map[string]string{"Authorization": "Bearer session"})
	want, err := os.ReadFile("openapi.yaml")
	if err != nil || w.Code != 200 || w.Header().Get("Content-Type") != "application/yaml" || w.Body.String() != string(want) {
		t.Errorf("got %d %v, %v", w.Code, w.Header(), err)
	}
	for _, token := range []string{"none", "Bearer good", "Bearer "} {
		if w := call(t, &payments{}, "GET", path, "", map[string]string{"Authorization": token}); w.Code != 401 || strings.Contains(w.Body.String(), "openapi") {
			t.Errorf("with %q: got %d", token, w.Code)
		}
	}
}

// explanation is the line of an error code in the description of an answer.
var explanation = regexp.MustCompile("(?m)^- `(\\w+)`: ")

func TestErrorCodesAreInContract(t *testing.T) {
	inCode := map[string]bool{}
	for name, file := range sources(t) {
		if name == "checkout.go" {
			continue // its route is internal
		}
		// writeError(w, http.StatusConflict, "code", ...), or writeJSON with an
		// errorBody that starts with the code.
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 3 {
				return true
			}
			status, ok := call.Args[1].(*ast.SelectorExpr)
			if !ok || !strings.HasPrefix(status.Sel.Name, "Status") || status.Sel.Name == "StatusOK" || status.Sel.Name == "StatusCreated" {
				return true
			}
			code := ""
			ast.Inspect(call.Args[2], func(n ast.Node) bool {
				if s, ok := n.(*ast.BasicLit); ok && s.Kind == token.STRING && code == "" {
					code, _ = strconv.Unquote(s.Value)
				}
				return code == ""
			})
			if code != "" {
				inCode[strings.TrimPrefix(status.Sel.Name, "Status")+" "+code] = true
			}
			return true
		})
	}
	written := map[string]bool{}
	for path, item := range contract(t).Paths.Map() {
		for method, op := range item.Operations() {
			for status, res := range op.Responses.Map() {
				n, _ := strconv.Atoi(status)
				if n < 400 {
					continue
				}
				codes := errorCodes(res.Value.Content.Get("application/json").Schema)
				if len(codes) == 0 {
					t.Errorf("%s %s: %s has no error codes", method, path, status)
				}
				for _, code := range codes {
					written[strings.ReplaceAll(http.StatusText(n), " ", "")+" "+code] = true
				}
				var explained []string
				for _, m := range explanation.FindAllStringSubmatch(*res.Value.Description, -1) {
					explained = append(explained, m[1])
				}
				slices.Sort(codes)
				slices.Sort(explained)
				if !slices.Equal(codes, explained) {
					t.Errorf("%s %s: %s has the codes %v, but explains %v", method, path, status, codes, explained)
				}
			}
		}
	}
	if len(inCode) < 10 {
		t.Fatalf("found only %d error codes in the code", len(inCode))
	}
	for _, e := range slices.Sorted(maps.Keys(inCode)) {
		if !written[e] {
			t.Errorf("openapi.yaml does not have %s", e)
		}
	}
	for _, e := range slices.Sorted(maps.Keys(written)) {
		if !inCode[e] {
			t.Errorf("openapi.yaml has %s, but the code does not", e)
		}
	}
}

// errorCodes reads the values that error.code can have.
func errorCodes(schema *openapi3.SchemaRef) (codes []string) {
	for _, part := range schema.Value.AllOf {
		if e := part.Value.Properties["error"]; e != nil && e.Value.Properties["code"] != nil {
			for _, code := range e.Value.Properties["code"].Value.Enum {
				codes = append(codes, code.(string))
			}
		}
	}
	return codes
}
