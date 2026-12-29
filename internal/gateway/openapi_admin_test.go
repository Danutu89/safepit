package gateway

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

func adminDoc(t *testing.T) (doc apiDoc) {
	t.Helper()
	b, err := newAdminOpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestAdminRoutesAreDocumented(t *testing.T) {
	routes := []string{"GET /admin/v1/openapi.json"}
	for path, item := range adminDoc(t).Paths {
		for method := range item {
			routes = append(routes, strings.ToUpper(method)+" "+path)
		}
	}
	for _, route := range registeredRoutes(t) {
		if strings.Contains(route, " /admin/") != slices.Contains(routes, route) {
			t.Errorf("%s is registered and not documented, or the other way around", route)
		}
	}
}

// The examples are what clients copy: each fits its schema.
func TestAdminOpenAPIExamples(t *testing.T) {
	doc := adminDoc(t)
	ids, checked := map[string]bool{}, 0
	for path, item := range doc.Paths {
		for method, op := range item {
			id, _ := op["operationId"].(string)
			if id == "" || ids[id] {
				t.Errorf("%s %s: operationId %q is missing or not its own", method, path, id)
			}
			ids[id] = true
			responses, _ := op["responses"].(map[string]any)
			for _, body := range append(slices.Collect(maps.Values(responses)), op["requestBody"]) {
				media, _ := dig(body, "content", "application/json").(map[string]any)
				if media["example"] == nil {
					continue
				}
				checked++
				if err := doc.check(media["schema"].(map[string]any), media["example"], id); err != nil {
					t.Error(err)
				}
			}
		}
	}
	if checked < 10 {
		t.Errorf("only %d examples were checked", checked)
	}
}
