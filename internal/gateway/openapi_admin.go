package gateway

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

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
	proto.CodeSecretInUse + ", " + proto.CodeAccountInUse + " and " + proto.CodeNodeInUse + " (409)."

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
		"agent":  "claude, codex, agy, copilot or opencode-go",
		"name":   "Name of the account: 1 to 64 letters, digits, '.', '_' and '-', beginning with a letter or a digit",
		"person": "Id of the person, as in the request for the token",
		"token":  "Id of the join token, not the token",
	} {
		pathParams["v1 "+name] = pathParamDoc{about: about, like: ""}
	}
}

var adminOps = []apiOp{
	{
		route: "GET /admin/v1", id: "getAdminInfo", summary: "What this server implements",
		answers: []apiAnswer{{status: http.StatusOK, about: "The server", body: proto.AdminInfo{},
			example: `{"version":"0.2.0","built":"2027-01-01T00:00:00Z","features":["keys","secrets"],"event_retention_sec":2592000,"usage_grace_sec":86400}`}},
	},
	{
		route: "GET /admin/v1/usage", id: "getUsage", summary: "How long sandboxes ran, and their traffic",
		params: append([]apiParam{
			{name: "from", needed: true, like: time.Time{}, about: "A full hour, UTC"},
			{name: "to", needed: true, like: time.Time{}, about: "A full hour, UTC; not part of the period. At most 366 days after from"},
			{name: "owner", like: "", about: "Only this owner"}, {name: "sandbox", like: "", about: "Only this sandbox, also a deleted one"},
			{name: "by", like: []string(nil), about: "sandbox, and hour or day. Default: one item for each owner. Repeat it for both"},
		}, adminPaged...),
		answers: []apiAnswer{{status: http.StatusOK, about: "Sorted by owner, sandbox and start; what has no usage is not there", body: proto.Usage{}, headers: nextPage,
			example: `{"from":"2027-01-01T00:00:00Z","to":"2027-02-01T00:00:00Z","final":true,"final_before":"2027-02-03T08:00:00Z","items":[{"owner_id":"ws_7f3k","active_ms":7200000,"vcpu_ms":14400000,"memory_mib_sec":29491200,"disk_mib_sec":117964800,"egress_bytes_in":1048576,"egress_bytes_out":20480}],"unmetered_nodes":[]}`}},
	},
	{
		route: "GET /admin/v1/events", id: "listEvents", summary: "What happened to the sandboxes of all owners",
		params: []apiParam{
			{name: "after", like: "", about: "Cursor of the last answer or event. Left out: from the oldest that is kept. now: from now on"},
			limit, {name: "wait_sec", like: 0, about: "Wait so long for the first event, 0 to 60 (default 0)"},
			{name: "owner", like: "", about: "Only this owner"}, {name: "type", like: []string(nil), about: "Only these types. Repeat it for more"},
		},
		answers: []apiAnswer{{status: http.StatusOK, about: "The events", body: proto.EventPage{},
			example: `{"events":[{"id":"evt_5f0c","cursor":"41877","type":"sandbox.paused","owner_id":"ws_7f3k","timestamp":"2027-01-10T09:05:00Z","data":{"sandbox_id":"sbt3jxrsdak64o2nvl","template":"base","state":"paused","reason":"idle"}}],"cursor":"41877","more":false}`}},
	},
	{
		route: "GET /admin/v1/owners", id: "listOwners", summary: "List owners, by id",
		params:  append([]apiParam{{name: "suspended", like: false, about: "Only those that are, or are not"}}, adminPaged...),
		answers: adminList("The owners", []proto.Owner{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}", id: "getOwner", summary: "Get an owner",
		answers: []apiAnswer{{status: http.StatusOK, about: "The owner", body: proto.Owner{},
			example: `{"id":"ws_7f3k","limits":{"max_sandboxes":5,"max_vcpus_per_sandbox":4,"max_memory_mib_per_sandbox":8192,"max_disk_mib_per_sandbox":40960,"max_storage_mib":102400},"default":{"template":"coding-agent"},"in_use":{"sandboxes":2,"queued":0,"snapshots":1,"snapshot_bytes":183500800,"asleep_bytes":0},"created_at":"2027-01-10T09:00:00Z","updated_at":"2027-01-10T09:00:00Z"}`}},
	},
	{
		route: "PATCH /admin/v1/owners/{owner}", id: "updateOwner", summary: "Set the limits, the default and the pools of an owner, or why it may start nothing",
		about: "Makes the owner if there is none.", body: proto.UpdateOwnerRequest{},
		example: `{"limits":{"max_sandboxes":5,"max_vcpus_per_sandbox":4,"max_storage_mib":102400,"max_requests":32,"max_starts":{"minute":3,"hour":50,"day":100},"idle_pause":{"min_sec":1800,"max_sec":1800,"can_disable":false},"max_run":{"start_sec":7200,"most_sec":28800},"cpu":"shared","egress_rate":{"bytes_per_sec":6250000,"burst_bytes":536870912}}}`,
		answers: answer(http.StatusOK, "The owner", proto.Owner{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/suspension", id: "suspendOwner", summary: "Suspend an owner",
		about: "Again with another reason: changes only the reason.", body: proto.SuspendRequest{}, example: `{"reason":"Contact support to continue."}`,
		answers: answer(http.StatusOK, "The owner. Its sandboxes go to sleep after the answer", proto.Owner{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/suspension", id: "unsuspendOwner", summary: "End the suspension of an owner",
		answers: answer(http.StatusOK, "The owner, also when it was not suspended", proto.Owner{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/browser-tokens", id: "createBrowserToken", summary: "Make a token that a page opens one terminal or one file with",
		about: "It works once, within 30 seconds, from the origins in --browser-origins. 501 on a server without that.", body: proto.BrowserTokenRequest{},
		example: `{"sandbox_id":"sbt3jxrsdak64o2nvl","person":"user_19","action":"terminal"}`,
		answers: []apiAnswer{{status: http.StatusCreated, about: "The token, shown only here", body: proto.BrowserToken{},
			example: `{"token":"spb_…","url":"wss://eu.example.com/v1/sandboxes/sbt3jxrsdak64o2nvl/pty","expires_at":"2027-01-10T09:00:30Z"}`}},
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/people/{person}/browser-tokens", id: "endBrowserAccess", summary: "Take back the browser tokens of a person",
		about:   "Also closes the terminals that they opened, within 5 seconds on every gateway.",
		answers: answer(http.StatusNoContent, "Done, also when there were none", nil),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/cpu-limit", id: "liftOwnerCPULimit", summary: "Give the sandboxes of an owner all of their vCPUs again",
		about: "Ends cpu_limited. What was used before doesn't count any more.", answers: answer(http.StatusOK, "The owner, also when there was no limit", proto.Owner{}),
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
		route: "GET /admin/v1/owners/{owner}/keys/{key}/activity", id: "listKeyActivity", summary: "What a key was used for lately: logins of sp, and MCP clients with the tools they called",
		about: "The last 24 hours, the newest first. With what came with the tokens for one sandbox made with the key.",
		params: []apiParam{{name: "since", like: time.Time{}, about: "Only what is after this time"},
			{name: "limit", like: 0, about: "1 to 200 (default 50)"}},
		answers: []apiAnswer{{status: http.StatusOK, about: "What it was used for", body: []proto.KeyActivity{},
			example: `[{"id":"act_7c1","type":"tool_call","at":"2027-01-10T09:12:04Z","ok":true,"tool":"create_sandbox","sandbox_id":"sbt3jxrsdak64o2nvl","client":{"kind":"mcp","name":"claude-code","version":"2.1.0"}},{"id":"act_7c0","type":"login","at":"2027-01-10T09:11:40Z","ok":true,"client":{"kind":"cli","name":"sp","version":"0.2.0"}}]`}},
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
		route: "GET /admin/v1/owners/{owner}/agent-accounts", id: "listOwnerAgentAccounts", summary: "List the accounts for coding agents",
		answers: answer(http.StatusOK, "The accounts, without their tokens", []proto.AgentAccount{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "getAgentAccount", summary: "Get an account, and which sandboxes have its last token",
		answers: answer(http.StatusOK, "The account, without its token", proto.AgentAccount{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "putAgentAccount", summary: "Make an account, or replace all of it",
		body: proto.PutAgentAccountRequest{}, example: `{"token":"…","account_id":"…","plan":"plus","expires_at":"2027-01-20T09:00:00Z"}`,
		answers: append(answer(http.StatusOK, "It was replaced", proto.AgentAccount{}), answer(http.StatusCreated, "It is new", proto.AgentAccount{})...),
	},
	{
		route: "PATCH /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "updateAgentAccount", summary: "Renew the token of an account, or change it",
		about: "What is left out stays.", body: proto.UpdateAgentAccountRequest{}, example: `{"token":"…","expires_at":"2027-01-30T09:00:00Z","if_version":3}`,
		answers: answer(http.StatusOK, "The account, without its token", proto.AgentAccount{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "deleteAgentAccount", summary: "Delete an account, also from the sandboxes that use it",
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
		route: "PATCH /admin/v1/nodes/{node}", id: "updateNode", summary: "Stop giving a node new sandboxes, or start again, and set its labels",
		body: proto.UpdateNodeRequest{}, example: `{"labels":{"provider":"hetzner","zone":"fsn1","kind":"metal"}}`, answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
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
		route: "POST /admin/v1/nodes/{node}/sleep", id: "sleepNode", summary: "Put all sandboxes of a node to sleep, before its machine reboots",
		about:   "They stay on the node, and none wakes until it has restarted. Get the node to see how far it is: sleep.state.",
		answers: answer(http.StatusAccepted, "The node", proto.AdminNode{}),
	},
	{
		route: "DELETE /admin/v1/nodes/{node}/sleep", id: "wakeNode", summary: "Let the sandboxes of a node wake again, without a reboot",
		answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/drain", id: "drainNode", summary: "Move everything off a node",
		about: "It also gets no new sandboxes until you uncordon it. Ask again for what is left.",
		body:  proto.DrainNodeRequest{}, optional: true, example: `{"timeout_sec":600}`, answers: answer(http.StatusAccepted, "What will be moved", proto.NodeDrain{}),
	},
	{
		route: "GET /admin/v1/nodes/{node}/drain", id: "getNodeDrain", summary: "How far a drain is",
		answers: answer(http.StatusOK, "What was moved, and what is left", proto.NodeDrain{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/lost", id: "loseNode", summary: "Give a lost node's sleeping sandboxes to other nodes",
		about: "Only for a node that will not come back: confirm has to be the node's id. Those that sleep in the shared bucket wake on another node, and those that were running are lost.",
		body:  proto.LoseNodeRequest{}, example: `{"confirm":"node-2"}`, answers: answer(http.StatusAccepted, "What will be done", proto.LostNode{}),
	},
	{
		route: "GET /admin/v1/nodes/{node}/lost", id: "getLostNode", summary: "How far the takeover of a lost node is",
		answers: answer(http.StatusOK, "What was taken over, and what is left", proto.LostNode{}),
	},
	{
		route: "POST /admin/v1/sandboxes/{id}/move", id: "moveSandbox", summary: "Move a sandbox to another node",
		about: "It stands still for some seconds, and its open connections end.",
		body:  proto.MoveSandboxRequest{}, optional: true, example: `{"to":"node-2"}`, answers: answer(http.StatusAccepted, "What will be done", proto.SandboxMove{}),
	},
	{
		route: "GET /admin/v1/sandboxes/{id}/move", id: "getSandboxMove", summary: "How the last move of a sandbox went",
		answers: answer(http.StatusOK, "The move", proto.SandboxMove{}),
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
	{
		route: "GET /admin/v1/owners/{owner}/nodes", id: "listOwnerNodes", summary: "List the nodes of an owner, by id",
		answers: answer(http.StatusOK, "The nodes, revoked ones too", []proto.AdminNode{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/nodes/{node}", id: "getOwnerNode", summary: "Get a node of an owner", answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "PATCH /admin/v1/owners/{owner}/nodes/{node}", id: "updateOwnerNode", summary: "Stop giving it new sandboxes, or start again",
		body: proto.UpdateNodeRequest{}, example: `{"cordoned":true}`, answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/nodes/{node}/rotate", id: "rotateOwnerNodeToken", summary: "Give it a new token at its next heartbeat",
		answers: answer(http.StatusAccepted, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/nodes/{node}/revoke", id: "revokeOwnerNode", summary: "Revoke its token",
		params:  []apiParam{{name: "force", like: false, about: "Also with sandboxes on it, which nobody can reach until it joins again"}},
		answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/nodes/{node}/sleep", id: "sleepOwnerNode", summary: "Put all of its sandboxes to sleep, before its machine reboots",
		about:   "They stay on the disk of the machine, and none wakes until the node has restarted. Get the node to see how far it is: sleep.state.",
		answers: answer(http.StatusAccepted, "The node", proto.AdminNode{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/nodes/{node}/sleep", id: "wakeOwnerNode", summary: "Let its sandboxes wake again, without a reboot",
		answers: answer(http.StatusOK, "The node", proto.AdminNode{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/join-tokens", id: "listOwnerJoinTokens", summary: "List the join tokens of an owner",
		answers: answer(http.StatusOK, "The tokens, without the tokens themselves", []proto.JoinToken{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/join-tokens", id: "createOwnerJoinToken", summary: "Make a join token for nodes of an owner",
		body: proto.CreateJoinTokenRequest{}, optional: true, example: `{"ttl_sec":3600,"max_uses":1}`,
		answers: answer(http.StatusCreated, "The token, shown once", proto.NewJoinToken{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/join-tokens/{token}", id: "revokeOwnerJoinToken", summary: "Revoke a join token of an owner",
		answers: answer(http.StatusNoContent, "No node can join with it any more", nil),
	},
}
