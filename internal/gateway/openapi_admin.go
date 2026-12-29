package gateway

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/version"
)

// GET /admin/v1/openapi.json describes the admin API, on its address and with
// its token. The document of the public API doesn't have it.

const adminAbout = `The admin API of this server; docs/ADMIN-API.md has the rules. Every request needs an admin token, made on the server with sp admin create. No API key opens these paths.

The same address serves /v1 and /mcp, as /openapi.json of the main address has them, for the owner in the header X-Safepit-Owner.`

func (s *Server) handleAdminOpenAPI() http.HandlerFunc {
	doc := sync.OnceValues(newAdminOpenAPI)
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

func newAdminOpenAPI() ([]byte, error) {
	g := schemas{made: object{}}
	paths := map[string]pathItem{}
	for _, op := range adminOps {
		method, path, _ := strings.Cut(op.route, " ")
		if paths[path] == nil {
			paths[path] = pathItem{}
		}
		paths[path][strings.ToLower(method)] = g.operation(op, path)
	}
	errs := g.of(reflect.TypeFor[apiErrorBody](), false)
	return json.Marshal(openAPI{
		OpenAPI:  "3.1.0",
		Info:     object{"title": "Safepit admin API", "version": version.Version, "description": adminAbout},
		Servers:  []object{{"url": "/"}},
		Security: []object{{"admin": []string{}}},
		Paths:    paths,
		Components: object{
			"securitySchemes": object{"admin": object{"type": "http", "scheme": "bearer", "description": "An admin token, spa_…"}},
			"responses": object{"Error": object{
				"description": "Any status from 400 on. " + codesAbout + " " + adminCodesAbout,
				"content":     object{"application/json": object{"schema": errs}},
			}},
			"schemas": g.made,
		},
	})
}

const adminCodesAbout = "Here there are also " + proto.CodeOwnerRequired + " (400), and " + proto.CodeVersionConflict + ", " +
	proto.CodeSecretInUse + " and " + proto.CodeNodeInUse + " (409)."

var (
	adminForce = apiParam{name: "force", like: false, about: "Also while something uses it"}
	adminPaged = []apiParam{limit, cursor}
)

func adminList(about string, body any) []apiAnswer {
	return []apiAnswer{{status: http.StatusOK, about: about, body: body, headers: nextPage}}
}

// The wildcards of the admin routes: the part after /admin is v1.
func init() {
	for name, about := range map[string]string{
		"owner":  "Id of the owner. A new one: 1 to 128 letters, digits, '.', '_', ':', '@' and '-', beginning with a letter or a digit",
		"key":    "Id of the key, not the key",
		"secret": "Name of the secret",
		"node":   "Id of the node",
		"token":  "Id of the join token, not the token",
	} {
		pathParams["v1 "+name] = pathParamDoc{about: about, like: ""}
	}
}

var adminOps = []apiOp{
	{
		route: "GET /admin/v1", id: "getAdminInfo", summary: "What this server implements",
		answers: []apiAnswer{{status: http.StatusOK, about: "The server", body: proto.AdminInfo{},
			example: `{"version":"0.2.0","features":["keys","secrets"],"event_retention_sec":0,"usage_grace_sec":0}`}},
	},
	{
		route: "GET /admin/v1/owners/{owner}/keys", id: "listOwnerKeys", summary: "List API keys, the oldest first",
		params: append([]apiParam{{name: "state", like: "", about: "active (default), revoked or all"},
			{name: "bound", like: false, about: "Also the tokens for one sandbox"}}, adminPaged...),
		answers: adminList("The keys, without the keys themselves", []proto.AdminKey{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/keys", id: "createKey", summary: "Make an API key",
		body: proto.CreateKeyRequest{}, optional: true, example: `{"name":"ci","policy":{"egress":{"allow_domains":["github.com"]},"max_concurrent":3,"max_ttl_sec":7200}}`,
		answers: answer(http.StatusCreated, "The key, shown once", proto.NewKey{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/keys/{key}", id: "getKey", summary: "Get an API key, also a revoked one",
		answers: answer(http.StatusOK, "The key", proto.AdminKey{}),
	},
	{
		route: "PATCH /admin/v1/owners/{owner}/keys/{key}", id: "updateKey", summary: "Change the name or the policy of a key",
		body: proto.UpdateKeyRequest{}, example: `{"policy":{"max_concurrent":5}}`, answers: answer(http.StatusOK, "The key", proto.AdminKey{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/keys/{key}", id: "revokeKey", summary: "Revoke a key, with the tokens made with it",
		answers: answer(http.StatusNoContent, "It opens nothing any more, also when it was revoked before", nil),
	},
	{
		route: "GET /admin/v1/owners/{owner}/secrets", id: "listOwnerSecrets", summary: "List named secrets",
		answers: answer(http.StatusOK, "The secrets, without their values", []proto.AdminSecret{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/secrets/{secret}", id: "getSecret", summary: "Get a secret",
		answers: answer(http.StatusOK, "The secret, without its value", proto.AdminSecret{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/secrets/{secret}", id: "putSecret", summary: "Make a secret, or replace all of it",
		body: proto.PutSecretRequest{}, example: `{"bindings":[{"domain":"api.example.com","header":"Authorization","format":"bearer"}],"env":["EXAMPLE_API_KEY"],"value":"…"}`,
		answers: append(answer(http.StatusOK, "It was replaced", proto.AdminSecret{}), answer(http.StatusCreated, "It is new", proto.AdminSecret{})...),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/secrets/{secret}/value", id: "putSecretValue", summary: "Give a secret a new value",
		body: proto.PutSecretValueRequest{}, example: `{"value":"…","if_version":3}`,
		answers: answer(http.StatusOK, "The secret, without its value", proto.AdminSecret{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/secrets/{secret}", id: "deleteSecret", summary: "Delete a secret",
		params: []apiParam{adminForce}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "GET /admin/v1/nodes", id: "listNodes", summary: "List nodes, by id",
		answers: answer(http.StatusOK, "The nodes, revoked ones too", []proto.AdminNode{}),
	},
	{
		route: "GET /admin/v1/nodes/{node}", id: "getNode", summary: "Get a node", answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "PATCH /admin/v1/nodes/{node}", id: "updateNode", summary: "Stop giving a node new sandboxes, or start again",
		body: proto.UpdateNodeRequest{}, example: `{"cordoned":true}`, answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/rotate", id: "rotateNodeToken", summary: "Give a node a new token at its next heartbeat",
		answers: answer(http.StatusAccepted, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/revoke", id: "revokeNode", summary: "Revoke the token of a node",
		params:  []apiParam{{name: "force", like: false, about: "Also with sandboxes on it, which nobody can reach until it joins again"}},
		answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "GET /admin/v1/join-tokens", id: "listJoinTokens", summary: "List join tokens",
		answers: answer(http.StatusOK, "The tokens, without the tokens themselves", []proto.JoinToken{}),
	},
	{
		route: "POST /admin/v1/join-tokens", id: "createJoinToken", summary: "Make a join token",
		body: proto.CreateJoinTokenRequest{}, optional: true, example: `{"ttl_sec":3600,"max_uses":1}`,
		answers: answer(http.StatusCreated, "The token, shown once", proto.NewJoinToken{}),
	},
	{
		route: "DELETE /admin/v1/join-tokens/{token}", id: "revokeJoinToken", summary: "Revoke a join token",
		answers: answer(http.StatusNoContent, "No node can join with it any more", nil),
	},
}
