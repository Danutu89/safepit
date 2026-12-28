package gateway

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// notServedYet are routes that the document has from the shared contract
// (internal/proto/agents.go) while another branch builds them.
//
// REMOVE each entry, in the end the whole map, when that branch is merged:
// TestOpenAPIHasEveryRoute fails as long as a route is both here and served.
var notServedYet = map[string]bool{
	"GET /v1/sandboxes/{id}/egress/blocked":   true,
	"POST /v1/sandboxes/{id}/access-requests": true,
	"GET /v1/access-requests":                 true,
	"POST /v1/access-requests/{id}/approve":   true,
	"POST /v1/access-requests/{id}/deny":      true,
}

// registeredRoutes are the patterns that the source of this package gives to a
// mux: the mux itself doesn't tell.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		src, err := parser.ParseFile(token.NewFileSet(), f.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				if id, ok := call.Args[0].(*ast.Ident); !ok || id.Name != "noRoute" {
					t.Errorf("%s: a route that is not a plain string: this test can't see it", f.Name())
				}
				return true
			}
			route, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, route)
			return true
		})
	}
	if len(out) < 60 {
		t.Fatalf("found only %d routes", len(out))
	}
	return out
}

// publicRoute reports whether the document should have a route. /mcp speaks
// JSON-RPC and describes itself; /internal and /relay are for our own programs.
func publicRoute(route string) bool {
	method, path, ok := strings.Cut(route, " ")
	return ok && method != "" && !strings.HasPrefix(path, "/internal/") && !strings.HasPrefix(path, "/relay/") &&
		!strings.HasPrefix(path, "/viewers/") && path != "/mcp" && !strings.HasPrefix(path, "/mcp/")
}

type apiDoc struct {
	Servers    []struct{ URL string }
	Paths      map[string]map[string]map[string]any
	Components struct {
		Schemas   map[string]map[string]any
		Responses map[string]map[string]any
	}
}

func readDoc(t *testing.T, s *testServer) (apiDoc, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://api.test.local/openapi.json", nil)) // no key
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	return decode[apiDoc](t, rec.Body.String()), rec.Body.String()
}

func TestOpenAPIHasEveryRoute(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), func(c *Config) { c.PublicURL = "https://box.example.com/" })
	doc, text := readDoc(t, s)
	if len(doc.Servers) != 1 || doc.Servers[0].URL != "https://box.example.com" {
		t.Errorf("servers: %+v", doc.Servers)
	}
	documented, ids := map[string]bool{}, map[string]bool{}
	for path, item := range doc.Paths {
		for method, op := range item {
			route := strings.ToUpper(method) + " " + path
			documented[route] = true
			id, _ := op["operationId"].(string)
			if id == "" || ids[id] {
				t.Errorf("%s: operationId %q is missing or not its own", route, id)
			}
			ids[id] = true
			if op["summary"] == "" || op["responses"] == nil {
				t.Errorf("%s says too little", route)
			}
		}
	}
	registered := map[string]bool{}
	for _, route := range registeredRoutes(t) {
		if !publicRoute(route) {
			continue
		}
		registered[route] = true
		if !documented[route] {
			t.Errorf("%s is not in openapi_ops.go", route)
		}
		if notServedYet[route] {
			t.Errorf("%s is served now: remove it from notServedYet", route)
		}
	}
	for route := range documented {
		if !registered[route] && !notServedYet[route] {
			t.Errorf("the document has %s, which no mux does", route)
		}
		// And the source does not lie: the server that runs has it.
		method, path, _ := strings.Cut(route, " ")
		_, pattern := s.mux.Handler(httptest.NewRequest(method, "http://api.test.local"+pathParam.ReplaceAllString(path, "x"), nil))
		if !notServedYet[route] && pattern != route {
			t.Errorf("%s goes to %q", route, pattern)
		}
	}
	for route := range notServedYet {
		if !documented[route] {
			t.Errorf("%s is in notServedYet and not in the document", route)
		}
	}
	// An agent reads all of it.
	if len(text) > 72<<10 {
		t.Errorf("the document has %d bytes", len(text))
	}
	for _, key := range s.keys {
		if strings.Contains(text, key) {
			t.Error("the document has a key")
		}
	}
}

// ---- a small validator, strict: no field may be there that is not described ----

func (d apiDoc) resolve(schema map[string]any) (map[string]any, error) {
	ref, ok := schema["$ref"].(string)
	if !ok {
		return schema, nil
	}
	name, ok := strings.CutPrefix(ref, "#/components/schemas/")
	if !ok || d.Components.Schemas[name] == nil {
		return nil, fmt.Errorf("%s leads nowhere", ref)
	}
	return d.Components.Schemas[name], nil
}

func (d apiDoc) check(schema map[string]any, v any, at string) error {
	schema, err := d.resolve(schema)
	if err != nil {
		return err
	}
	if of, ok := schema["oneOf"].([]any); ok {
		fits := 0
		for _, one := range of {
			if err = d.check(one.(map[string]any), v, at); err == nil {
				fits++
			}
		}
		if fits != 1 {
			return fmt.Errorf("%s fits %d of the schemas: %v", at, fits, err)
		}
		return nil
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		return fmt.Errorf("%s: %v is not one of %v", at, v, enum)
	}
	wrong := fmt.Errorf("%s: %T, want %v", at, v, schema["type"])
	switch schema["type"] {
	case nil:
	case "string":
		s, ok := v.(string)
		if !ok {
			return wrong
		}
		if schema["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return wrong
		}
	case "integer":
		n, ok := v.(float64)
		if !ok || n != math.Trunc(n) {
			return wrong
		}
		if least, ok := schema["minimum"].(float64); ok && n < least {
			return fmt.Errorf("%s: %v is under %v", at, n, least)
		}
		if most, ok := schema["maximum"].(float64); ok && n > most {
			return fmt.Errorf("%s: %v is over %v", at, n, most)
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return wrong
		}
		for i, item := range list {
			if err := d.check(schema["items"].(map[string]any), item, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	case "object":
		o, ok := v.(map[string]any)
		if !ok {
			return wrong
		}
		props, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, name := range required {
			if _, ok := o[name.(string)]; !ok {
				return fmt.Errorf("%s has no %s", at, name)
			}
		}
		for name, value := range o {
			p, ok := props[name].(map[string]any)
			if !ok {
				p, ok = schema["additionalProperties"].(map[string]any)
			}
			if !ok {
				return fmt.Errorf("%s.%s is not in the schema", at, name)
			}
			if err := d.check(p, value, at+"."+name); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: unknown type %v", at, schema["type"])
	}
	return nil
}

func (d apiDoc) checkText(schema any, text string) error {
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return err
	}
	s, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("no schema for %s", text)
	}
	return d.check(s, v, "")
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

// ---- the schemas against the Go types ----

// filled is a value of t with something in every field.
func filled(t reflect.Type) reflect.Value {
	v := reflect.New(t).Elem()
	switch t.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(t.Elem()))
		v.Elem().Set(filled(t.Elem()))
	case reflect.Struct:
		if t == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(1, 0).UTC()))
			break
		}
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if t.Field(i).IsExported() && !neverSent[t.Name()+"."+name] {
				v.Field(i).Set(filled(t.Field(i).Type))
			}
		}
	case reflect.Slice:
		if t == reflect.TypeFor[json.RawMessage]() {
			b, _ := json.Marshal(filled(reflect.TypeFor[proto.Event]()).Interface())
			v.SetBytes(b)
			break
		}
		v.Set(reflect.Append(v, filled(t.Elem())))
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
		v.SetMapIndex(reflect.ValueOf("k"), filled(t.Elem()))
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Uint16:
		v.SetUint(1)
	default:
		v.SetInt(1)
	}
	return v
}

// withoutLimits takes out what a made up value can't know.
func withoutLimits(v any) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["type"].(string); ok {
			delete(v, "enum")
			delete(v, "minimum")
			delete(v, "maximum")
		}
		for _, x := range v {
			withoutLimits(x)
		}
	case []any:
		for _, x := range v {
			withoutLimits(x)
		}
	}
}

// What the types write fits the schemas, with every field there; and what a
// type requires is what it always writes.
func TestOpenAPISchemasAreTheGoTypes(t *testing.T) {
	doc, _ := readDoc(t, newTestServer(t, store.NewMemory(), nil))
	for _, s := range doc.Components.Schemas {
		withoutLimits(s)
	}
	fits := func(where string, schema any, v any) {
		typ := reflect.TypeOf(v)
		full, _ := json.Marshal(filled(typ).Interface())
		if err := doc.checkText(schema, string(full)); err != nil {
			t.Errorf("%s: %s does not fit: %v", where, typ, err)
		}
		s, _ := doc.resolve(schema.(map[string]any))
		if typ.Kind() != reflect.Struct || s["oneOf"] != nil {
			return
		}
		// Every field of the schema is one of the type.
		for name := range s["properties"].(map[string]any) {
			if _, ok := fieldNamed(typ, name); !ok {
				t.Errorf("%s: %s has no field %s", where, typ, name)
			}
		}
	}
	for _, op := range apiOps {
		method, path, _ := strings.Cut(op.route, " ")
		in := doc.Paths[path][strings.ToLower(method)]
		if op.body != nil {
			media := dig(in, "requestBody", "content", "application/json")
			fits(op.route, dig(media, "schema"), op.body)
			s, err := doc.resolve(dig(media, "schema").(map[string]any))
			if err != nil || s["additionalProperties"] != false {
				t.Errorf("%s: the document doesn't say that unknown fields are refused (%v)", op.route, err)
			}
		}
		for _, a := range op.answers {
			if a.body == nil {
				continue
			}
			media := "application/json"
			if a.media != "" {
				media = a.media
			}
			schema := dig(in, "responses", strconv.Itoa(a.status), "content", media, "schema")
			if of, ok := a.body.(either); ok {
				for _, v := range of {
					fits(op.route, schema, v)
				}
				continue
			}
			fits(op.route, schema, a.body)
		}
	}
	fits("errors", doc.Components.Schemas["Error"], apiErrorBody{})
}

// The examples are right, and what they show of a request is accepted.
func TestOpenAPIExamples(t *testing.T) {
	doc, _ := readDoc(t, newTestServer(t, store.NewMemory(), nil))
	for _, op := range apiOps {
		method, path, _ := strings.Cut(op.route, " ")
		in := doc.Paths[path][strings.ToLower(method)]
		if op.example != "" {
			if err := checkJSON([]byte(op.example), reflect.TypeOf(op.body)); err != nil {
				t.Errorf("%s: %v", op.route, err)
			}
			if err := doc.checkText(dig(in, "requestBody", "content", "application/json", "schema"), op.example); err != nil {
				t.Errorf("%s: %v", op.route, err)
			}
		}
		for _, a := range op.answers {
			if a.example != "" && a.media == "" {
				if err := doc.checkText(dig(in, "responses", strconv.Itoa(a.status), "content", "application/json", "schema"), a.example); err != nil {
					t.Errorf("%s: %v", op.route, err)
				}
			}
		}
	}
}

// Every field of a request is explained, and every explanation is of a field.
func TestOpenAPIFieldsAreExplained(t *testing.T) {
	seen := map[string]bool{}
	var walk func(t2 reflect.Type, sent bool)
	walk = func(typ reflect.Type, sent bool) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || typ == reflect.TypeFor[time.Time]() {
			return
		}
		for _, f := range wireFields(typ) {
			seen[f.of] = true
			if sent && !neverSent[f.of] && fieldDocs[f.of]["description"] == nil {
				t.Errorf("%s is not explained in fieldDocs", f.of)
			}
			walk(f.typ, sent)
		}
	}
	walk(reflect.TypeFor[apiErrorBody](), false)
	for _, op := range apiOps {
		if op.body != nil {
			walk(reflect.TypeOf(op.body), true)
		}
		for _, a := range op.answers {
			if of, ok := a.body.(either); ok {
				for _, v := range of {
					walk(reflect.TypeOf(v), false)
				}
			} else if a.body != nil {
				walk(reflect.TypeOf(a.body), false)
			}
		}
	}
	for _, m := range []map[string]bool{neverSent, mayBeLeftOut} {
		for of := range m {
			if !seen[of] {
				t.Errorf("there is no field %s", of)
			}
		}
	}
	for of := range fieldDocs {
		if !seen[of] {
			t.Errorf("there is no field %s", of)
		}
	}
	for of := range fieldTypes {
		if !seen[of] {
			t.Errorf("there is no field %s", of)
		}
	}
}

// The codes that a program can get are all named.
func TestOpenAPINamesTheCodes(t *testing.T) {
	codes := []string{proto.CodeSandboxPaused, proto.CodeQuotaExceeded, proto.CodeKeyReused, proto.CodeCallInProgress, "method_not_allowed"}
	for status := 400; status < 600; status++ {
		if c := codeOf(status); c != "error" {
			codes = append(codes, c)
		}
	}
	for _, c := range codes {
		if !strings.Contains(codesAbout, c) {
			t.Errorf("%s is not named", c)
		}
	}
}

// ---- the document against the server ----

// Each route that takes a body refuses one with an unknown field, and names the
// fields that the document has: so it is the type of the handler, not only of
// the table.
func TestOpenAPIRequestsAreWhatTheHandlersRead(t *testing.T) {
	s, _ := strictServer(t)
	doc, _ := readDoc(t, s)
	h := decode[proto.Webhook](t, s.want(http.StatusCreated, "a", "POST", "/v1/webhooks", `{"url":"https://example.com/"}`))
	for _, op := range apiOps {
		method, path, _ := strings.Cut(op.route, " ")
		if op.body == nil {
			continue
		}
		if notServedYet[op.route] {
			t.Logf("not served yet: %s", op.route)
			continue
		}
		schema, err := doc.resolve(dig(doc.Paths[path][strings.ToLower(method)], "requestBody", "content", "application/json", "schema").(map[string]any))
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		for name := range schema["properties"].(map[string]any) {
			want = append(want, name)
		}
		slices.Sort(want)
		id := "sb1"
		if strings.Contains(path, "/webhooks/") {
			id = h.ID
		}
		at := strings.NewReplacer("{id}", id, "{agent}", "claude", "{lease}", "me").Replace(path)
		rec := s.call(t.Context(), "a", method, at, `{"qqqqqqqq":1}`)
		_, got, _ := strings.Cut(messageOf(t, rec), "Valid fields: ")
		if rec.Code != http.StatusBadRequest || got != strings.Join(want, ", ") {
			t.Errorf("%s: the handler takes %q, the document says %q (%d)", op.route, got, want, rec.Code)
		}
	}
}

// What the gateway answers fits the document, with no field that it lacks.
func TestOpenAPIAnswersAreWhatTheHandlersWrite(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	doc, _ := readDoc(t, s)
	sb := decode[proto.Sandbox](t, s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes", `{"timeout_sec":60,"metadata":{"a":"b"},"egress":{"allow_domains":["a.com"]}}`))
	h := decode[proto.Webhook](t, s.want(http.StatusCreated, "a", "POST", "/v1/webhooks", `{"url":"https://example.com/"}`))
	for _, c := range []struct{ route, body string }{
		{"POST /v1/sandboxes", `{"timeout_sec":60}`},
		{"GET /v1/sandboxes", ""}, {"GET /v1/sandboxes/{id}", ""}, {"GET /v1/me", ""}, {"GET /v1/templates", ""}, {"GET /healthz", ""},
		{"GET /v1/sandboxes/{id}/egress", ""}, {"PATCH /v1/sandboxes/{id}/egress", `{"allow_domains":[]}`},
		{"GET /v1/sandboxes/{id}/preview/{port}", ""}, {"POST /v1/sandboxes/{id}/mcp-token", ""},
		{"GET /v1/secrets", ""}, {"GET /v1/snapshots", ""}, {"GET /v1/auth-profiles", ""},
		{"POST /v1/webhooks", `{"url":"https://example.com/"}`}, {"GET /v1/webhooks", ""}, {"GET /v1/webhooks/{id}", ""},
		{"POST /v1/webhooks/{id}/rotate", ""}, {"POST /v1/webhooks/{id}/test", ""}, {"GET /v1/webhooks/{id}/deliveries", ""},
	} {
		method, path, _ := strings.Cut(c.route, " ")
		id := sb.ID
		if strings.Contains(path, "/webhooks/") {
			id = h.ID
		}
		rec := s.call(t.Context(), "a", method, strings.NewReplacer("{id}", id, "{port}", "3000").Replace(path), c.body)
		schema := dig(doc.Paths[path][strings.ToLower(method)], "responses", strconv.Itoa(rec.Code), "content", "application/json", "schema")
		if err := doc.checkText(schema, rec.Body.String()); err != nil {
			t.Errorf("%s: %d %s: %v", c.route, rec.Code, rec.Body, err)
		}
	}
	rec := s.call(t.Context(), "a", "GET", "/v1/sandboxes/none", "")
	if err := doc.checkText(map[string]any(doc.Components.Schemas["Error"]), rec.Body.String()); err != nil {
		t.Errorf("an error: %s: %v", rec.Body, err)
	}
}
