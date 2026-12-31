package gateway

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/version"
)

// GET /openapi.json describes the public API to programs and agents. The
// operations and the words are in openapi_ops.go; the schemas are made of the
// Go types that the handlers read and write, so the two can't differ.

// apiOp is one operation.
type apiOp struct {
	route   string // as the mux has it: "GET /v1/sandboxes/{id}"
	id      string // operationId
	summary string
	about   string // more, when the summary doesn't say it all
	params  []apiParam
	// body is a value of the type that the handler reads; nil = no body.
	body     any
	optional bool   // the body
	example  string // of the body, JSON
	raw      bool   // the body is a file
	answers  []apiAnswer
	open     bool // needs no key
}

// apiParam is a parameter of the query or, with header, a header of a request.
type apiParam struct {
	name, about string
	like        any // a value of its type
	needed      bool
	header      bool
}

// apiAnswer is an answer that isn't an error.
type apiAnswer struct {
	status int
	about  string
	body   any    // a value of the type that is written; nil = none
	media  string // "" = application/json
	// example is JSON, or text for another media type.
	example string
	headers map[string]string
}

// either is a body that has one of several types.
type either []any

type object = map[string]any

// openAPI is the document. Its fields are in the order in which it is read.
type openAPI struct {
	OpenAPI    string              `json:"openapi"`
	Info       object              `json:"info"`
	Servers    []object            `json:"servers"`
	Security   []object            `json:"security"`
	Paths      map[string]pathItem `json:"paths"`
	Components object              `json:"components"`
}

type pathItem map[string]operation

type operation struct {
	ID        string            `json:"operationId"`
	Summary   string            `json:"summary"`
	About     string            `json:"description,omitempty"`
	Security  *[]object         `json:"security,omitempty"`
	Params    []object          `json:"parameters,omitempty"`
	Body      object            `json:"requestBody,omitempty"`
	Responses map[string]object `json:"responses"`
}

// handleOpenAPI serves the document, made at the first request.
func (s *Server) handleOpenAPI() http.HandlerFunc {
	doc := sync.OnceValues(func() ([]byte, error) { return newOpenAPI(s.cfg.PublicURL) })
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := doc()
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}
}

// newOpenAPI makes the document for a server at url.
func newOpenAPI(url string) ([]byte, error) {
	g := schemas{made: object{}}
	doc := openAPI{
		OpenAPI:  "3.1.0",
		Info:     object{"title": "Safepit", "version": version.Version, "description": apiAbout},
		Servers:  []object{{"url": cmp.Or(strings.TrimSuffix(url, "/"), "/")}},
		Security: []object{{"bearer": []string{}}, {"apiKey": []string{}}},
		Paths:    map[string]pathItem{},
	}
	for _, op := range apiOps {
		method, path, _ := strings.Cut(op.route, " ")
		if doc.Paths[path] == nil {
			doc.Paths[path] = pathItem{}
		}
		doc.Paths[path][strings.ToLower(method)] = g.operation(op, path)
	}
	errs := g.of(reflect.TypeFor[apiErrorBody](), false)
	doc.Components = object{
		"securitySchemes": object{
			"bearer": object{"type": "http", "scheme": "bearer", "description": "An API key, sp_…"},
			"apiKey": object{"type": "apiKey", "in": "header", "name": "X-API-Key", "description": "The same key in a header of its own"},
		},
		"responses": object{"Error": object{
			"description": "Any status from 400 on. " + codesAbout,
			"headers":     object{"Retry-After": object{"description": "Seconds to wait, when the server knows", "schema": object{"type": "integer"}}},
			"content": object{"application/json": object{"schema": errs, "example": json.RawMessage(
				`{"error":"unknown field \"timeout\"; did you mean \"timeout_sec\"? Valid fields: …","code":"invalid_request","retryable":false}`)}},
		}},
		"schemas": g.made,
	}
	return json.Marshal(doc)
}

var pathParam = regexp.MustCompile(`\{(\w+)\}`)

func (g schemas) operation(op apiOp, path string) operation {
	out := operation{ID: op.id, Summary: op.summary, About: op.about, Responses: map[string]object{
		"default": {"$ref": "#/components/responses/Error"},
	}}
	if op.open {
		out.Security = &[]object{}
	}
	for _, m := range pathParam.FindAllStringSubmatch(path, -1) {
		p, ok := pathParams[strings.Split(path, "/")[2]+" "+m[1]]
		if !ok {
			p = pathParams[m[1]]
		}
		schema := g.of(reflect.TypeOf(p.like), false)
		maps.Copy(schema, p.more)
		out.Params = append(out.Params, object{"name": m[1], "in": "path", "required": true, "description": p.about, "schema": schema})
	}
	for _, p := range op.params {
		in := "query"
		if p.header {
			in = "header"
		}
		o := object{"name": p.name, "in": in, "description": p.about, "schema": g.of(reflect.TypeOf(p.like), false)}
		if p.needed {
			o["required"] = true
		}
		out.Params = append(out.Params, o)
	}
	switch {
	case op.raw:
		out.Body = object{"required": true, "content": object{"application/octet-stream": object{}}}
	case op.body != nil:
		media := object{"schema": g.of(reflect.TypeOf(op.body), true)}
		if op.example != "" {
			media["example"] = json.RawMessage(op.example)
		}
		out.Body = object{"required": !op.optional, "content": object{"application/json": media}}
	}
	for _, a := range op.answers {
		status := strconv.Itoa(a.status)
		answer := out.Responses[status]
		if answer == nil {
			answer = object{"description": a.about}
			out.Responses[status] = answer
		}
		if len(a.headers) > 0 {
			h := object{}
			for name, about := range a.headers {
				h[name] = object{"description": about, "schema": object{"type": "string"}}
			}
			answer["headers"] = h
		}
		if a.body == nil && a.media == "" {
			continue
		}
		media := object{}
		if of, ok := a.body.(either); ok {
			var all []object
			for _, v := range of {
				all = append(all, g.of(reflect.TypeOf(v), false))
			}
			media["schema"] = object{"oneOf": all}
		} else if a.body != nil {
			media["schema"] = g.of(reflect.TypeOf(a.body), false)
		}
		if a.example != "" && a.media == "" {
			media["example"] = json.RawMessage(a.example)
		} else if a.example != "" {
			media["example"] = a.example
		}
		content, _ := answer["content"].(object)
		if content == nil {
			content = object{}
			answer["content"] = content
		}
		content[cmp.Or(a.media, "application/json")] = media
	}
	return out
}

// ---- schemas ----

// schemas makes the schemas of Go types and keeps those of the structs.
type schemas struct{ made object }

// of is the schema of t, or a reference to it. A type that comes in a request
// takes no other fields than its own.
func (g schemas) of(t reflect.Type, sent bool) object {
	switch t.Kind() {
	case reflect.Pointer:
		return g.of(t.Elem(), sent)
	case reflect.Slice:
		if t == reflect.TypeFor[json.RawMessage]() {
			return object{}
		}
		return object{"type": "array", "items": g.of(t.Elem(), sent)}
	case reflect.Map:
		return object{"type": "object", "additionalProperties": g.of(t.Elem(), sent)}
	case reflect.String:
		return object{"type": "string"}
	case reflect.Bool:
		return object{"type": "boolean"}
	case reflect.Float64:
		return object{"type": "number"}
	case reflect.Struct:
		if t == reflect.TypeFor[time.Time]() {
			return object{"type": "string", "format": "date-time"}
		}
		return g.ofStruct(t, sent)
	}
	return object{"type": "integer"}
}

func (g schemas) ofStruct(t reflect.Type, sent bool) object {
	name := cmp.Or(schemaNames[t.Name()], t.Name())
	ref := object{"$ref": "#/components/schemas/" + name}
	made, _ := g.made[name].(object)
	if made != nil && (!sent || made["additionalProperties"] != nil) {
		return ref
	}
	schema := object{"type": "object"}
	g.made[name] = schema // before its fields: one may have the same type
	if sent {
		schema["additionalProperties"] = false
	}
	props, required := object{}, []string{}
	for _, f := range wireFields(t) {
		if neverSent[f.of] {
			continue
		}
		p := g.of(f.typ, sent)
		if like := fieldTypes[f.of]; like != nil {
			p = g.of(reflect.TypeOf(like), sent)
		}
		maps.Copy(p, fieldDocs[f.of])
		if doc := f.tag.Get("doc"); doc != "" { // the types of the admin API say it there
			p["description"] = doc
		}
		if enum := f.tag.Get("enum"); enum != "" {
			p["enum"] = strings.Split(enum, ",")
		}
		props[f.name] = p
		if !f.optional && !mayBeLeftOut[f.of] {
			required = append(required, f.name)
		}
	}
	schema["properties"] = props
	if len(required) > 0 {
		slices.Sort(required)
		schema["required"] = required
	}
	return ref
}
