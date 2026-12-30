package gateway

import (
	"net/http"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// The words of GET /openapi.json, and which types each route reads and writes.
// Agents read all of it: short, and only what a name doesn't say.

const apiAbout = `Isolated Linux sandboxes for AI agents. Create one (POST /v1/sandboxes), run commands in it (POST /v1/sandboxes/{id}/exec), read and write its files, and delete it when you are done.

- Send the API key as "Authorization: Bearer sp_…".
- Request bodies are strict: an unknown field or a wrong type answers 400 and says what is valid.
- A sandbox without timeout_sec never expires. An idle one pauses and wakes with the next call.
- Outbound traffic is denied unless the key, the server or the egress policy allows the host.
- /llms.txt is a shorter introduction. MCP clients use /mcp with the same key.`

const codesAbout = `"code" is for programs: invalid_request (400), unauthorized (401), forbidden, owner_suspended, limit_exceeded, service_not_allowed (403), not_found (404), method_not_allowed (405), conflict, sandbox_paused, idempotency_key_reused, idempotency_in_progress, default_missing, snapshot_is_default, node_too_old, volume_in_use (409), sandbox_lost (410), too_large (413), unprocessable, run_failed (422), rate_limited, quota_exceeded (429), internal (500), not_supported (501, or 409 for what a sandbox with a volume can't do), unreachable (502), unavailable (503), timeout (504); others may come. With limit_exceeded and quota_exceeded, "limit" says which one and how far. "retryable" says that the same request may work later and that sending it again does nothing twice. With the header X-Safepit-Errors: structured, the fields come as {"error": {"code", "message", "retryable", "retry_after_sec", "limit"}}.`

// Answers that have no type of their own in proto.
type (
	health struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	previewURL struct {
		URL string `json:"url"`
	}
	writtenFile struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
)

// schemaNames are the names in the document of types that have another in Go.
var schemaNames = map[string]string{"apiErrorBody": "Error", "health": "Health", "previewURL": "PreviewURL", "writtenFile": "WrittenFile",
	"AdminEventData": "EventData"}

type pathParamDoc struct {
	about string
	like  any
	more  object
}

// pathParams are the wildcards of the routes, by name, or by the part after /v1
// and name where one name means several things.
var pathParams = map[string]pathParamDoc{
	"id":                 {about: "Id of the sandbox", like: ""},
	"snapshots id":       {about: "Id or name of the snapshot", like: ""},
	"volumes id":         {about: "Id or name of the volume", like: ""},
	"webhooks id":        {about: "Id of the webhook", like: ""},
	"access-requests id": {about: "Id of the access request", like: ""},
	"port":               {about: "Port that a program in the sandbox listens on", like: 0, more: object{"minimum": 1, "maximum": 65535}},
	"pid":                {about: "pid from a background exec, or from the list of processes", like: 0},
	"exec":               {about: "Id from the history", like: ""},
	"lease":              {about: "Name of your choice: 1 to 64 letters, digits, '.', '_' and '-'", like: ""},
	"agent":              {about: "Coding agent", like: "", more: object{"enum": []string{"claude", "codex", "opencode", "agy"}}},
	"did":                {about: "Id of the delivery", like: ""},
}

var (
	idempotencyKey = apiParam{name: proto.HeaderIdempotencyKey, header: true, like: "",
		about: "1 to 255 printable ASCII characters. Send the request again with the same key after a lost answer: it happens once"}
	filePath = apiParam{name: "path", needed: true, like: "", about: "Absolute, or relative to the working directory"}
	limit    = apiParam{name: "limit", like: 0, about: "Size of a page, 1 to 1000 (default 100)"}
	cursor   = apiParam{name: "cursor", like: "", about: "X-Safepit-Next-Cursor of the page before"}
	nextPage = map[string]string{proto.HeaderNextCursor: "cursor of the next page; not there on the last"}
	replayed = map[string]string{proto.HeaderReplayed: `"true" when it is the answer of an earlier request with the same Idempotency-Key`}
)

func answer(status int, about string, body any) []apiAnswer {
	return []apiAnswer{{status: status, about: about, body: body}}
}

const (
	exampleSandbox = `{"id":"sbt3jxrsdak64o2nvl","template":"base","node_id":"server-1","runtime":"firecracker","state":"running","created_at":"2026-12-28T12:00:00Z","updated_at":"2026-12-28T12:00:00Z","expires_at":"2026-12-28T13:00:00Z","preview_auth":"public"}`
	exampleExec    = `{"exit_code":0,"stdout":"hello\n","stderr":"","duration_ms":12}`
	exampleStream  = "event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"hello\\n\"}\n\nevent: exit\ndata: {\"type\":\"exit\"}\n\n"
)

var apiOps = []apiOp{
	// ---- the common path ----
	{
		route: "POST /v1/sandboxes", id: "createSandbox", summary: "Create a sandbox",
		about:  "Every field is optional. Answers when the sandbox runs.",
		params: []apiParam{idempotencyKey}, body: proto.CreateSandboxRequest{}, optional: true,
		example: `{"template":"base","timeout_sec":3600,"egress":{"allow_domains":["registry.npmjs.org"]}}`,
		answers: []apiAnswer{{status: http.StatusCreated, about: "The sandbox", body: proto.Sandbox{}, example: exampleSandbox, headers: replayed}},
	},
	{
		route: "POST /v1/sandboxes/{id}/exec", id: "exec", summary: "Run a command",
		about: "Send cmd or shell. 200 doesn't mean that the command succeeded: see exit_code. An answer that ends before its JSON does is a failure. " +
			"With Accept: text/event-stream the output comes as it is printed: events stdout, stderr, error, and exit at the end.",
		body: proto.ExecRequest{}, example: `{"shell":"npm ci && npm test","cwd":"/workspace","timeout_ms":120000,"wait_ms":20000}`,
		answers: []apiAnswer{
			{status: http.StatusOK, about: "What the command did, or its pid if it still runs", body: proto.ExecResult{}, example: exampleExec,
				headers: map[string]string{proto.HeaderExecID: "id of the command in the history"}},
			{status: http.StatusOK, body: proto.ExecEvent{}, media: "text/event-stream", example: exampleStream},
		},
	},
	{
		route: "GET /v1/sandboxes/{id}/files", id: "readFile", summary: "Read a file", params: []apiParam{filePath},
		answers: []apiAnswer{{status: http.StatusOK, about: "The bytes of the file, at most 64 MiB", media: "application/octet-stream"}},
	},
	{
		route: "PUT /v1/sandboxes/{id}/files", id: "writeFile", summary: "Write a file", raw: true,
		about:   "The body is the file, at most 64 MiB. Makes the directories above it.",
		params:  []apiParam{filePath, {name: "mode", like: "", about: "Permissions in octal, such as 0755"}},
		answers: answer(http.StatusOK, "The file", writtenFile{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/files/list", id: "listFiles", summary: "List a directory",
		params:  []apiParam{{name: "path", like: "", about: "Default: the working directory"}},
		answers: answer(http.StatusOK, "What is in it", []proto.FileEntry{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/preview/{port}", id: "getPreviewURL", summary: "Get the public URL of a server in the sandbox",
		answers: []apiAnswer{{status: http.StatusOK, about: "The URL", body: previewURL{}, example: `{"url":"https://3000-sbt3jxrsdak64o2nvl.safepit.example.com/"}`}},
	},
	{
		route: "DELETE /v1/sandboxes/{id}", id: "deleteSandbox", summary: "Delete a sandbox with its files",
		params: []apiParam{idempotencyKey}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},

	// ---- discovery ----
	{
		route: "GET /v1/me", id: "getMe", summary: "Who this key is and what it may do",
		answers: []apiAnswer{{status: http.StatusOK, about: "The key", body: proto.Me{},
			example: `{"owner_id":"dev","key_id":"keyq3v7k2m5x4b6n7t2","key_name":"ci","limits":{"egress":{"allow_domains":["github.com"]},"max_concurrent":3,"max_ttl_sec":7200},"sandboxes":1,"version":"0.1.0"}`}},
	},
	{
		route: "GET /v1/templates", id: "listTemplates", summary: "List what a sandbox can start from",
		answers: []apiAnswer{{status: http.StatusOK, about: "The templates of this server. No sandbox can be created from one with installed: false", body: []proto.TemplateInfo{},
			example: `[{"id":"base","description":"Minimal Debian 12 with curl, git and bash.","vcpus":1,"memory_mib":512,"disk_mib":4096,"default":true,"installed":true}]`}},
	},
	{
		route: "GET /healthz", id: "getHealth", summary: "Whether the server runs", open: true,
		answers: answer(http.StatusOK, "It does", health{}),
	},
	{
		route: "GET /.well-known/safepit", id: "discover", summary: "The version of the server, and where people log in", open: true,
		answers: []apiAnswer{{status: http.StatusOK, about: "What there is to know without a key", body: proto.Discovery{},
			example: `{"version":"0.2.0","login":{"issuer":"https://app.example.com"}}`}},
	},
	{
		route: "GET /llms.txt", id: "getLlmsTxt", summary: "How to use this server, for agents", open: true,
		answers: []apiAnswer{{status: http.StatusOK, about: "Markdown", media: "text/plain"}},
	},
	{
		route: "GET /openapi.json", id: "getOpenAPI", summary: "This document", open: true,
		answers: []apiAnswer{{status: http.StatusOK, about: "OpenAPI 3.1", media: "application/json"}},
	},

	// ---- sandboxes ----
	{
		route: "GET /v1/sandboxes", id: "listSandboxes", summary: "List the sandboxes of this key",
		about: "All of them, the oldest first, unless limit or cursor asks for a page.",
		params: []apiParam{limit, cursor, {name: "meta", like: []string(nil),
			about: "key=value; only sandboxes that have it in their metadata. Repeat it for more"}},
		answers: []apiAnswer{{status: http.StatusOK, about: "The sandboxes", body: []proto.Sandbox{}, headers: nextPage}},
	},
	{
		route: "GET /v1/sandboxes/{id}", id: "getSandbox", summary: "Get a sandbox",
		answers: []apiAnswer{{status: http.StatusOK, about: "The sandbox", body: proto.Sandbox{}, example: exampleSandbox}},
	},
	{
		route: "PATCH /v1/sandboxes/{id}", id: "updateSandbox", summary: "Change the name, the end or the size of a sandbox",
		about: "The size goes in a request of its own. More disk is there at once; the rest waits for a restart. The size is for Firecracker only.",
		body:  proto.UpdateSandboxRequest{}, example: `{"name":"Login page","timeout_sec":86400}`,
		answers: []apiAnswer{{status: http.StatusOK, about: "Done; next_size is what waits for a restart", body: proto.Sandbox{}},
			{status: http.StatusAccepted, about: "It restarts: see rebuild in GET /v1/sandboxes/{id}", body: proto.Sandbox{}}},
	},
	{
		route: "POST /v1/sandboxes/{id}/pause", id: "pauseSandbox", summary: "Pause a sandbox until it is resumed",
		about:  "Calls to it answer 409 sandbox_paused meanwhile. An idle sandbox pauses by itself and wakes with the next call.",
		params: []apiParam{idempotencyKey}, answers: answer(http.StatusOK, "The sandbox", proto.Sandbox{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/resume", id: "resumeSandbox", summary: "Resume a paused sandbox",
		params: []apiParam{idempotencyKey}, answers: answer(http.StatusOK, "The sandbox", proto.Sandbox{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/wake", id: "wakeSandbox", summary: "Start waking an idle sandbox before its next call",
		answers: answer(http.StatusAccepted, "Asked for; it may still be asleep", nil),
	},
	{
		route: "POST /v1/sandboxes/{id}/fork", id: "forkSandbox", summary: "Copy a sandbox with its files and memory",
		params: []apiParam{idempotencyKey}, body: proto.ForkRequest{}, optional: true, example: `{"count":3,"metadata":{"try":"a"}}`,
		answers: answer(http.StatusCreated, "The copy; with count, a list", either{proto.Sandbox{}, []proto.Sandbox{}}),
	},
	{
		route: "POST /v1/sandboxes/{id}/rebuild", id: "rebuildSandbox", summary: "Give a sandbox the current image of its template",
		about: "Keeps " + strings.Join(proto.RebuildKeeps, ", ") + ". Programs stop.",
		body:  proto.RebuildRequest{}, optional: true, example: `{"keep":["/var/lib/postgresql"]}`,
		answers: answer(http.StatusAccepted, "It goes on: see rebuild in GET /v1/sandboxes/{id}", proto.Sandbox{}),
	},
	{
		route: "PUT /v1/sandboxes/{id}/leases/{lease}", id: "putLease", summary: "Keep a sandbox from pausing for being idle",
		about: "Send it again to renew it.", body: proto.LeaseRequest{}, example: `{"ttl_sec":300}`,
		answers: answer(http.StatusOK, "The lease", proto.Lease{}),
	},
	{
		route: "DELETE /v1/sandboxes/{id}/leases/{lease}", id: "deleteLease", summary: "End a lease",
		answers: answer(http.StatusNoContent, "It has ended", nil),
	},
	{
		route: "POST /v1/sandboxes/{id}/mcp-token", id: "createMCPToken", summary: "Make a token that opens only /mcp/{id} of this sandbox",
		about: "For an agent that must reach nothing else.", answers: answer(http.StatusCreated, "The token, shown once", proto.MCPToken{}),
	},

	// ---- processes ----
	{
		route: "GET /v1/sandboxes/{id}/procs", id: "listProcesses", summary: "List background processes",
		answers: answer(http.StatusOK, "The processes", []proto.Process{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/procs/{pid}/log", id: "readProcessLog", summary: "Read the output of a background process",
		params: []apiParam{{name: "offset", like: 0, about: "Byte to start from (default 0)"}},
		answers: []apiAnswer{{status: http.StatusOK, about: "stdout and stderr together, at most 1 MiB. Read on from the offset plus the length of the part", media: "application/octet-stream",
			headers: map[string]string{proto.HeaderLogOffset: "Where the part starts", proto.HeaderLogEnd: "Where the log ends now"}}},
	},
	{
		route: "POST /v1/sandboxes/{id}/procs/{pid}/kill", id: "killProcess", summary: "Kill a background process and what it started",
		answers: answer(http.StatusOK, "The process", proto.Process{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/history", id: "listExecHistory", summary: "List what ran through exec, the newest first",
		about: "Wakes nothing.", answers: answer(http.StatusOK, "The last 100 commands", []proto.ExecRecord{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/history/{exec}/output", id: "readExecOutput", summary: "Read the end of what a command printed",
		about: "Also after the answer of the exec was lost.", answers: answer(http.StatusOK, "The command with its output", proto.ExecOutput{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/status", id: "getGuestStatus", summary: "Whether something runs in the sandbox",
		answers: answer(http.StatusOK, "The status", proto.GuestStatus{}),
	},
	{
		route: "DELETE /v1/sandboxes/{id}/files", id: "deleteFile", summary: "Delete a file or a directory with all in it",
		params: []apiParam{filePath}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "GET /v1/sandboxes/{id}/pty", id: "openTerminal", summary: "Open a terminal (WebSocket)",
		about:   "The first message is JSON: {cmd or shell, cwd, env, user, rows, cols, term}. Then binary frames: a type byte, the length in 4 bytes, the payload. For a program use exec.",
		answers: answer(http.StatusSwitchingProtocols, "A WebSocket", nil),
	},
	{
		route: "GET /v1/sandboxes/{id}/tunnel/{port}", id: "openTunnel", summary: "Open a TCP connection to a port (WebSocket)",
		about: "Frames as in the terminal. sp tunnel uses it.", answers: answer(http.StatusSwitchingProtocols, "A WebSocket", nil),
	},

	// ---- egress ----
	{
		route: "GET /v1/sandboxes/{id}/egress", id: "getEgress", summary: "Read which hosts a sandbox may reach",
		answers: answer(http.StatusOK, "The policy, without the values of credentials", proto.EgressInfo{}),
	},
	{
		route: "PUT /v1/sandboxes/{id}/egress", id: "putEgress", summary: "Replace the egress policy",
		about: "What is left out goes back to its default. A key with limits can only narrow it.",
		body:  proto.EgressPolicy{}, example: `{"allow_domains":["github.com","*.githubusercontent.com"]}`,
		answers: answer(http.StatusNoContent, "It applies", nil),
	},
	{
		route: "PATCH /v1/sandboxes/{id}/egress", id: "patchEgress", summary: "Change parts of the egress policy",
		about: "A list replaces the old list.", body: proto.EgressPatch{}, example: `{"allow_domains":["github.com","pypi.org"]}`,
		answers: answer(http.StatusOK, "The new policy", proto.EgressInfo{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/egress/blocked", id: "listBlockedHosts", summary: "List the hosts that the policy refused, the latest first",
		params:  []apiParam{{name: "within_ms", like: 0, about: "Only those refused in the last so many milliseconds"}},
		answers: answer(http.StatusOK, "At most the last 50, forgotten when the node restarts", []proto.BlockedHost{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/access-requests", id: "createAccessRequest", summary: "Ask a human to let the sandbox reach more hosts",
		about: "Changes nothing until somebody approves it.", body: proto.CreateAccessRequest{}, example: `{"hosts":["pypi.org"],"reason":"to install pytest"}`,
		answers: append(answer(http.StatusCreated, "The request, pending", proto.AccessRequest{}),
			apiAnswer{status: http.StatusOK, about: "The pending request for the same hosts, asked before", body: proto.AccessRequest{}}),
	},
	{
		route: "GET /v1/access-requests", id: "listAccessRequests", summary: "List access requests",
		params:  []apiParam{{name: "state", like: "", about: "pending, approved or denied"}, {name: "sandbox", like: "", about: "Id of a sandbox"}},
		answers: answer(http.StatusOK, "The requests", []proto.AccessRequest{}),
	},
	{
		route: "POST /v1/access-requests/{id}/approve", id: "approveAccessRequest", summary: "Let the sandbox reach the hosts",
		about: "For people: don't let an agent approve its own request.", answers: answer(http.StatusOK, "The request, approved", proto.AccessRequest{}),
	},
	{
		route: "POST /v1/access-requests/{id}/deny", id: "denyAccessRequest", summary: "Refuse an access request",
		answers: answer(http.StatusOK, "The request, denied", proto.AccessRequest{}),
	},
	{
		route: "PUT /v1/sandboxes/{id}/agent-auth", id: "setAgentAuth", summary: "Choose the agent accounts of a sandbox",
		about: "Replaces all of them. Wakes nothing.", body: proto.AgentAuthRequest{}, example: `{"agent_auth":["claude=work","codex"]}`,
		answers: answer(http.StatusOK, "The sandbox", proto.Sandbox{}),
	},
	{
		route: "GET /v1/agent-accounts", id: "listAgentAccounts", summary: "List the agent accounts that this key can use",
		answers: answer(http.StatusOK, "The accounts, without their tokens", []proto.AgentAccountInfo{}),
	},
	{
		route: "GET /v1/secrets", id: "listSecrets", summary: "List the named secrets that this key can use",
		about: "Never their values.", answers: answer(http.StatusOK, "The secrets", []proto.SecretInfo{}),
	},

	// ---- snapshots ----
	{
		route: "POST /v1/sandboxes/{id}/snapshots", id: "saveSnapshot", summary: "Keep a sandbox under a name",
		body: proto.SaveSnapshotRequest{}, example: `{"name":"ready"}`, answers: answer(http.StatusCreated, "The snapshot", proto.Snapshot{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/restore", id: "restoreSandbox", summary: "Put a snapshot in the place of what a sandbox has",
		body: proto.RestoreRequest{}, example: `{"snapshot":"ready"}`, answers: answer(http.StatusOK, "The sandbox", proto.Sandbox{}),
	},
	{
		route: "GET /v1/snapshots", id: "listSnapshots", summary: "List snapshots, the oldest first",
		answers: answer(http.StatusOK, "The snapshots", []proto.Snapshot{}),
	},
	{
		route: "POST /v1/snapshots/import", id: "importSnapshot", summary: "Make a snapshot of a public Docker image",
		body: proto.ImportSnapshotRequest{}, example: `{"image":"python:3.13-slim","name":"py313"}`,
		answers: answer(http.StatusAccepted, "The snapshot, creating: GET it until it is ready", proto.Snapshot{}),
	},
	{
		route: "GET /v1/snapshots/{id}", id: "getSnapshot", summary: "Get a snapshot",
		answers: answer(http.StatusOK, "The snapshot", proto.Snapshot{}),
	},
	{
		route: "DELETE /v1/snapshots/{id}", id: "deleteSnapshot", summary: "Delete a snapshot",
		answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "GET /v1/snapshots/{id}/files", id: "listSnapshotFiles", summary: "List a directory of a snapshot",
		params:  []apiParam{{name: "path", like: "", about: "Default: /"}},
		answers: answer(http.StatusOK, "What is in it", []proto.FileEntry{}),
	},

	// ---- volumes ----
	{
		route: "POST /v1/volumes", id: "createVolume", summary: "Make a disk that outlives sandboxes",
		about:  "For data that must stay when a sandbox is replaced: name it in volumes of POST /v1/sandboxes. It is empty, and on one node. Only with the Firecracker runtime; else 501 not_supported.",
		params: []apiParam{idempotencyKey}, body: proto.CreateVolumeRequest{}, example: `{"name":"site-1","size_mib":10240}`,
		answers: []apiAnswer{{status: http.StatusCreated, about: "The volume", body: proto.Volume{}, headers: replayed}},
	},
	{
		route: "GET /v1/volumes", id: "listVolumes", summary: "List volumes, the oldest first",
		answers: answer(http.StatusOK, "The volumes", []proto.Volume{}),
	},
	{
		route: "GET /v1/volumes/{id}", id: "getVolume", summary: "Get a volume",
		answers: answer(http.StatusOK, "The volume", proto.Volume{}),
	},
	{
		route: "PATCH /v1/volumes/{id}", id: "resizeVolume", summary: "Make a volume bigger",
		about: "409 volume_in_use while a sandbox has it. The next one that gets it has the new size.",
		body:  proto.UpdateVolumeRequest{}, example: `{"size_mib":20480}`, answers: answer(http.StatusOK, "The volume", proto.Volume{}),
	},
	{
		route: "DELETE /v1/volumes/{id}", id: "deleteVolume", summary: "Delete a volume with all its files",
		about: "409 volume_in_use while a sandbox has it.", params: []apiParam{idempotencyKey}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},

	// ---- desktop ----
	{
		route: "GET /v1/sandboxes/{id}/desktop/status", id: "getDesktop", summary: "Whether the desktop runs",
		about: "Only the templates desktop and t3os have one.", answers: answer(http.StatusOK, "The desktop", proto.DesktopStatus{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/desktop/start", id: "startDesktop", summary: "Start the desktop and wait until it is ready",
		answers: answer(http.StatusOK, "The desktop", proto.DesktopStatus{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/desktop/stop", id: "stopDesktop", summary: "Stop the desktop",
		answers: answer(http.StatusOK, "The desktop", proto.DesktopStatus{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/desktop/screenshot", id: "getScreenshot", summary: "See the screen",
		answers: []apiAnswer{{status: http.StatusOK, about: "A picture; actions use its pixels", media: "image/png"}},
	},
	{
		route: "POST /v1/sandboxes/{id}/desktop/action", id: "doDesktopAction", summary: "Use the mouse, the keyboard or the browser",
		about: "click and move take x and y; drag takes from and to; scroll takes direction, amount, x and y; type takes text; press takes keys; open takes url.",
		body:  proto.DesktopAction{}, example: `{"action":"click","x":640,"y":400}`, answers: answer(http.StatusOK, "Where the mouse is", proto.Point{}),
	},
	{
		route: "POST /v1/sandboxes/{id}/desktop/stream", id: "createDesktopLink", summary: "Make a link to the desktop for somebody without a key",
		body: proto.DesktopStreamRequest{}, optional: true, example: `{"view_only":true,"ttl_sec":3600}`,
		answers: answer(http.StatusCreated, "The link", proto.DesktopStream{}),
	},
	{
		route: "DELETE /v1/sandboxes/{id}/desktop/stream", id: "revokeDesktopLinks", summary: "End all links to the desktop",
		answers: answer(http.StatusNoContent, "They are closed", nil),
	},

	// ---- agent logins ----
	{
		route: "GET /v1/auth-profiles", id: "listAgentLogins", summary: "List the coding agents with a saved login",
		answers: answer(http.StatusOK, "The logins, without the sessions", []proto.AuthProfile{}),
	},
	{
		route: "PUT /v1/auth-profiles/{agent}", id: "putAgentToken", summary: "Save a setup token of claude",
		body: proto.AuthTokenRequest{}, answers: answer(http.StatusNoContent, "It is saved", nil),
	},
	{
		route: "DELETE /v1/auth-profiles/{agent}", id: "deleteAgentLogin", summary: "Delete a login, also from the sandboxes that have it",
		params:  []apiParam{{name: "force", like: false, about: "Also while a sandbox uses it"}},
		answers: answer(http.StatusOK, "The sandboxes that had it", proto.AuthLogout{}),
	},
	{
		route: "POST /v1/auth-profiles/{agent}/login-sandbox", id: "createLoginSandbox", summary: "Start a sandbox to log in to an agent in",
		answers: answer(http.StatusCreated, "The sandbox, for 10 minutes", proto.Sandbox{}),
	},
	{
		route: "POST /v1/auth-profiles/{agent}/commit", id: "commitAgentLogin", summary: "Save the login made in that sandbox",
		body: proto.AuthCommitRequest{}, example: `{"sandbox_id":"sbt3jxrsdak64o2nvl"}`, answers: answer(http.StatusNoContent, "It is saved", nil),
	},

	// ---- webhooks ----
	{
		route: "POST /v1/webhooks", id: "createWebhook", summary: "Get called when something happens to your sandboxes",
		body: proto.CreateWebhookRequest{}, example: `{"url":"https://example.com/hook","events":["sandbox.deleted"]}`,
		answers: answer(http.StatusCreated, "The webhook with its secret, shown once", proto.Webhook{}),
	},
	{
		route: "GET /v1/webhooks", id: "listWebhooks", summary: "List webhooks",
		answers: answer(http.StatusOK, "The webhooks", []proto.Webhook{}),
	},
	{
		route: "GET /v1/webhooks/{id}", id: "getWebhook", summary: "Get a webhook",
		answers: answer(http.StatusOK, "The webhook", proto.Webhook{}),
	},
	{
		route: "PATCH /v1/webhooks/{id}", id: "updateWebhook", summary: "Change a webhook",
		body: proto.UpdateWebhookRequest{}, example: `{"disabled":true}`, answers: answer(http.StatusOK, "The webhook", proto.Webhook{}),
	},
	{
		route: "DELETE /v1/webhooks/{id}", id: "deleteWebhook", summary: "Delete a webhook",
		answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "POST /v1/webhooks/{id}/rotate", id: "rotateWebhookSecret", summary: "Give a webhook a new secret",
		about: "The old one signs too for 24 hours.", answers: answer(http.StatusOK, "The webhook with the new secret", proto.Webhook{}),
	},
	{
		route: "POST /v1/webhooks/{id}/test", id: "testWebhook", summary: "Send a test event",
		answers: answer(http.StatusAccepted, "The delivery", proto.WebhookDelivery{}),
	},
	{
		route: "GET /v1/webhooks/{id}/deliveries", id: "listWebhookDeliveries", summary: "List what was sent in the last 7 days, the newest first",
		params:  []apiParam{limit, cursor},
		answers: []apiAnswer{{status: http.StatusOK, about: "The deliveries", body: []proto.WebhookDelivery{}, headers: nextPage}},
	},
	{
		route: "POST /v1/webhooks/{id}/deliveries/{did}/retry", id: "retryWebhookDelivery", summary: "Send a delivery again",
		answers: answer(http.StatusAccepted, "The delivery", proto.WebhookDelivery{}),
	},
}

// mayBeLeftOut are the fields without omitempty that a request doesn't need.
var mayBeLeftOut = map[string]bool{
	"EgressPolicy.allow_domains": true, "Credential.domain": true, "Credential.header": true, "Credential.value": true,
}

// fieldTypes are of the fields whose Go type says less than there is to say.
var fieldTypes = map[string]any{"WebhookDelivery.payload": proto.Event{}}

func about(text string, more ...any) object {
	o := object{"description": text}
	for i := 0; i+1 < len(more); i += 2 {
		o[more[i].(string)] = more[i+1]
	}
	return o
}

// fieldDocs is what to know about a field, by type and name. All fields of
// requests are here.
var fieldDocs = map[string]object{
	"CreateSandboxRequest.template":     about("From GET /v1/templates. Default: the one marked so there"),
	"CreateSandboxRequest.env":          about("Variables for the commands in the sandbox. For keys use egress credentials: the sandbox never sees those"),
	"CreateSandboxRequest.timeout_sec":  about("Seconds until the sandbox is deleted. 0 or left out: never, unless the key has a limit", "minimum", 0, "maximum", maxTimeoutSec),
	"CreateSandboxRequest.vcpus":        about("Default: that of the template"),
	"CreateSandboxRequest.memory_mib":   about("Default: that of the template"),
	"CreateSandboxRequest.disk_mib":     about("Default: that of the template", "minimum", minDiskMiB, "maximum", maxDiskMiB),
	"CreateSandboxRequest.egress":       about("Which hosts the sandbox may reach. Default: what the key or the server says, else none"),
	"CreateSandboxRequest.metadata":     about("Labels of yours, to find the sandbox by"),
	"CreateSandboxRequest.preview_auth": about("Who can open previews: everybody with the URL, or only with a token in it", "enum", []string{"public", "token"}),
	"CreateSandboxRequest.agent_auth":   about("Coding agents that start logged in: agent=name for an account of GET /v1/agent-accounts, or agent alone for the default account, else the login of GET /v1/auth-profiles"),
	"CreateSandboxRequest.name":         about("For people: 1 to 100 characters on one line. It need not be unique"),
	"CreateSandboxRequest.snapshot":     about("Id or name of a snapshot to start from, instead of a template"),
	"CreateSandboxRequest.queue_sec":    about("Wait so long for a free place when max_sandboxes or max_concurrent is reached, as a sandbox in the state queued. Left out: 429", "minimum", proto.MinQueueSec, "maximum", proto.MaxQueueSec),
	"CreateSandboxRequest.services":     about("Unix sockets of the server that the sandbox may use, which its operator allows by name. Else 403 service_not_allowed"),
	"SandboxService.path":               about("Where the socket is in the sandbox, such as /run/mysql.sock"),
	"SandboxService.name":               about("Such as mysql"),
	"SandboxService.tcp_port":           about("Also on this port of 127.0.0.1 there"),
	"CreateSandboxRequest.run":          about("Start this command with the sandbox, as one operation: if it can't be started, there is no sandbox (422 run_failed). The sandbox doesn't sleep while it runs"),
	"CreateSandboxRequest.ingress":      about("Give it a Unix socket on its node, for a reverse proxy there"),
	"IngressRequest.port":               about("Where the socket leads", "minimum", 1, "maximum", 65535),
	"CreateSandboxRequest.volumes":      about("Volumes to mount, one at most. The sandbox starts on the node of the volume and has it until it is deleted; another gets 409 volume_in_use. It can't be forked, and pauses without hibernating"),
	"VolumeMount.volume":                about("Id or name of a volume"),
	"VolumeMount.path":                  about("Directory where it is mounted, such as /data. Made if missing; not one of the system"),
	"CreateVolumeRequest.name":          about("1 to 63 lower case letters, digits, '.', '_' or '-'"),
	"CreateVolumeRequest.size_mib":      about("Counts whole for the storage limit of the owner", "minimum", proto.MinVolumeMiB, "maximum", proto.MaxVolumeMiB),
	"UpdateVolumeRequest.size_mib":      about("Not less than it has", "minimum", proto.MinVolumeMiB, "maximum", proto.MaxVolumeMiB),
	"RunRequest.cmd":                    about("The program and its arguments, without a shell. Either this or shell. It is in the history: no secrets here"),
	"RunRequest.shell":                  about("Run with /bin/sh -c, instead of cmd"),
	"RunRequest.cwd":                    about("Default: the working directory, or the home of user"),
	"RunRequest.user":                   about("Default: root"),
	"RunRequest.env":                    about("Variables for this command only. Not shown or stored"),
	"RunRequest.stdin":                  about("Written to the command's input, which is then closed. May be a secret: it is in no answer, history, event or log, and not stored"),
	"RunRequest.timeout_ms":             about("End the command after so long. Default: only the end of the sandbox does", "minimum", 0),
	"RunRequest.on_exit":                about("What happens to the sandbox when the command has ended. Left out: it stays"),
	"RunOnExit.delete_after_sec":        about("Delete the sandbox so long after the command ended; meanwhile it is paused. 0: at once", "minimum", 0, "maximum", proto.MaxDeleteAfterSec),

	"EgressPolicy.allow_domains":       about(`Hosts as "github.com" or "*.github.com", or "*" for all. Empty: none`),
	"EgressPolicy.credentials":         about("Headers that the proxy adds to requests to a host"),
	"EgressPolicy.block_private":       about("Refuse private addresses. Default: true"),
	"EgressPolicy.upgrade_https":       about("Hosts whose http:// requests are sent as https://"),
	"EgressPolicy.intercept_tls":       about("Trust the CA of the proxy from the start. Credentials do that by themselves"),
	"EgressPatch.allow_domains":        about(`Hosts as "github.com" or "*.github.com", or "*" for all. Replaces the list`),
	"EgressPatch.credentials":          about("Replaces the list"),
	"EgressPatch.block_private":        about("Refuse private addresses"),
	"EgressPatch.upgrade_https":        about("Hosts whose http:// requests are sent as https://. Replaces the list"),
	"EgressPatch.intercept_tls":        about("Trust the CA of the proxy from the start"),
	"Credential.domain":                about("Host that gets the header"),
	"Credential.header":                about("Such as Authorization"),
	"Credential.value":                 about("Such as Bearer …. Never given back"),
	"Credential.allow_http":            about("Also over plain http://"),
	"Credential.secret":                about("Name of a secret of the server, instead of domain, header and value"),
	"EgressInfo.block_private":         about("Not there: the default of the node, which is true unless its operator chose otherwise"),
	"CredentialInfo.secret":            about("Its named secret, if this key may use it"),
	"CredentialInfo.gone":              about("The secret was deleted: 403"),
	"SecretInfo.env":                   about("Variables that hold a placeholder in the sandbox"),
	"SecretInfo.bindings":              about("Where the value goes"),
	"BlockedHost.count":                about("How many times"),
	"AccessRequest.reason":             about("Words of the agent: don't trust them"),
	"AccessRequest.state":              about("pending, approved or denied"),
	"CreateAccessRequest.hosts":        about(`As in allow_domains: "pypi.org" or "*.pypi.org"`),
	"CreateAccessRequest.reason":       about("For the person who decides"),
	"UpdateSandboxRequest.name":        about("For people: 1 to 100 characters on one line. Empty: removes it"),
	"UpdateSandboxRequest.timeout_sec": about("Delete it so many seconds from now. 0: never", "minimum", 0, "maximum", maxTimeoutSec),
	"ResizeRequest.vcpus":              about("Left out: stays", "minimum", 1, "maximum", proto.MaxVCPUs),
	"ResizeRequest.memory_mib":         about("Left out: stays", "minimum", proto.MinMemoryMiB, "maximum", proto.MaxMemoryMiB),
	"ResizeRequest.disk_mib":           about("Left out: stays", "minimum", proto.MinDiskMiB, "maximum", proto.MaxDiskMiB),
	"ResizeRequest.restart":            about("Restart now for what needs it. Ends the programs, keeps the files"),
	"ForkRequest.metadata":             about("Default: that of the source. fork_of is always added"),
	"ForkRequest.count":                about("How many copies, all or none. With it the answer is a list", "minimum", 1, "maximum", proto.MaxForks),
	"ForkRequest.elsewhere":            about("allow: copies that don't fit beside the source go to other nodes", "enum", []string{proto.ForkElsewhere}),
	"RebuildRequest.keep":              about("More absolute paths to keep"),
	"LeaseRequest.ttl_sec":             about("Seconds from now", "minimum", proto.MinLeaseSec, "maximum", proto.MaxLeaseSec),
	"SaveSnapshotRequest.name":         about("1 to 63 lower case letters, digits, '.', '_' or '-'"),
	"SaveSnapshotRequest.root_only":    about("Only the files, without memory and running programs. Its sandboxes can have another size"),
	"RestoreRequest.snapshot":          about("Id or name"),
	"ImportSnapshotRequest.image":      about("What docker pull takes. Only public images"),
	"ImportSnapshotRequest.name":       about("1 to 63 lower case letters, digits, '.', '_' or '-'"),
	"ImportSnapshotRequest.template":   about("Whose guest-agent is added. Default: base"),
	"ImportSnapshotRequest.vcpus":      about("Of the sandboxes made of it that ask for no size", "minimum", 1, "maximum", proto.MaxVCPUs),
	"ImportSnapshotRequest.memory_mib": about("As vcpus", "minimum", proto.MinMemoryMiB, "maximum", proto.MaxMemoryMiB),
	"ImportSnapshotRequest.disk_mib":   about("As vcpus. The files have to fit in it", "minimum", proto.MinDiskMiB, "maximum", proto.MaxDiskMiB),

	"ExecRequest.cmd":        about(`Program and arguments, each its own string: ["ls", "-la"]. No shell`),
	"ExecRequest.shell":      about(`Command line for /bin/sh -c: "ls -la | wc -l"`),
	"ExecRequest.cwd":        about("Default: the working directory, or the home of user"),
	"ExecRequest.user":       about("Name of a user in the sandbox. Default: root"),
	"ExecRequest.env":        about("More variables"),
	"ExecRequest.stdin":      about("Text for the standard input. The whole body is at most 1 MiB"),
	"ExecRequest.background": about("Answer at once with a pid; the output is in its log"),
	"ExecRequest.timeout_ms": about("Kill the command after so long. Default: 600000. Not for background"),
	"ExecRequest.wait_ms":    about("Wait only so long: a command that still runs then goes on in the background, and the answer has running, pid and the output so far. Not with a stream"),
	"ExecResult.exit_code":   about("Not final while running is true or background was asked for. -1: killed, or not started"),
	"ExecResult.pid":         about("Of a process in the background: read its log, or kill it"),
	"ExecResult.running":     about("It outlived wait_ms and goes on as pid"),
	"ExecResult.timed_out":   about("Killed after timeout_ms"),
	"ExecResult.oom_killed":  about("Killed because the sandbox ran out of memory"),
	"ExecResult.truncated":   about("stdout or stderr was over 8 MiB and the rest was dropped"),
	"ExecResult.error":       about("Why it didn't start"),
	"ExecEvent.type":         about("stdout, stderr, error or exit"),
	"ExecEvent.exit_code":    about("Of exit; left out for 0"),
	"ExecRecord.state":       about("running, exited, background or interrupted"),

	"Sandbox.state":                    about("queued, creating, running, paused, hibernated, lost, error or destroyed; others may come. A lost one can't come back"),
	"Sandbox.expires_at":               about("Not there: never"),
	"Sandbox.pause_reason":             about("idle: the next call wakes it. user: until resume"),
	"IdleLimits.idle_pause_sec":        about("Pauses after so long without a call"),
	"IdleLimits.idle_delete_sec":       about("Deleted after so long without a call"),
	"Rebuild.state":                    about("running, done or failed"),
	"Snapshot.state":                   about("creating, ready or error"),
	"TemplateInfo.default":             about("A sandbox made without a template starts from this one"),
	"TemplateInfo.installed":           about("Whether a node has its files. Not there: the nodes don't say"),
	"Me.limits":                        about("Not there: the key has none"),
	"Me.sandboxes":                     about("How many live ones the key sees"),
	"KeyPolicy.egress":                 about("The most that a sandbox may reach, and what it gets when the request has no egress"),
	"KeyPolicy.agent_accounts":         about("Accounts for coding agents that agent_auth may name, each as agent=name"),
	"AgentAuthRequest.agent_auth":      about("Agents, each as agent=name or as agent alone for the default account. An empty list removes them all"),
	"KeyPolicy.secrets":                about("Named secrets that the key may use"),
	"KeyPolicy.max_concurrent":         about("Live sandboxes at once. Not there: no limit"),
	"KeyPolicy.max_ttl_sec":            about("Longest timeout_sec, and the default"),
	"KeyPolicy.idle_pause_sec":         about("Its sandboxes pause after so long without a call"),
	"KeyPolicy.idle_delete_sec":        about("Its sandboxes are deleted after so long without a call"),
	"DesktopAction.action":             about("What to do", "enum", []string{proto.DesktopClick, proto.DesktopMove, proto.DesktopDrag, proto.DesktopScroll, proto.DesktopType, proto.DesktopPress, proto.DesktopOpen, proto.DesktopCursorPosition}),
	"DesktopAction.x":                  about("Pixels from the left of the screenshot"),
	"DesktopAction.y":                  about("Pixels from the top of the screenshot"),
	"DesktopAction.button":             about("Default: left", "enum", []string{"left", "right", "middle"}),
	"DesktopAction.double":             about("Click twice"),
	"DesktopAction.from":               about("Where the drag begins"),
	"DesktopAction.to":                 about("Where the drag ends"),
	"DesktopAction.direction":          about("Of scroll", "enum", []string{"up", "down", "left", "right"}),
	"DesktopAction.amount":             about("Steps of the wheel, 1 to 100. Default: 3"),
	"DesktopAction.text":               about("At most 5000 characters. A line break is the Enter key"),
	"DesktopAction.keys":               about(`Pressed together, 1 to 8: ["ctrl", "l"]`),
	"DesktopAction.url":                about("http or https"),
	"Point.x":                          about("Pixels from the left"),
	"Point.y":                          about("Pixels from the top"),
	"DesktopStreamRequest.view_only":   about("Default: true"),
	"DesktopStreamRequest.ttl_sec":     about("Default: 3600", "minimum", proto.MinDesktopStreamTTL, "maximum", proto.MaxDesktopStreamTTL),
	"AuthTokenRequest.setup_token":     about("What claude setup-token printed"),
	"AuthCommitRequest.sandbox_id":     about("The sandbox from login-sandbox"),
	"CreateWebhookRequest.url":         about("https:// at a public address"),
	"CreateWebhookRequest.events":      about("Default: all of them", "items", object{"type": "string", "enum": proto.WebhookEvents}),
	"CreateWebhookRequest.description": about("For you"),
	"CreateWebhookRequest.disabled":    about("Sends nothing"),
	"UpdateWebhookRequest.url":         about("https:// at a public address"),
	"UpdateWebhookRequest.events":      about("Empty: all of them", "items", object{"type": "string", "enum": proto.WebhookEvents}),
	"UpdateWebhookRequest.description": about("For you"),
	"UpdateWebhookRequest.disabled":    about("Sends nothing; what was on its way waits"),
	"Webhook.secret":                   about("To check signatures with. Only in the answers of create and rotate"),
	"Webhook.events":                   about("Empty: all of them"),
	"WebhookDelivery.state":            about("pending, delivered or failed"),
	"apiErrorBody.error":               about("What is wrong, and often what to do"),
	"apiErrorBody.code":                about("For programs; see the description of the answer"),
	"apiErrorBody.retryable":           about("The same request may work later, and sending it again does nothing twice"),
	"apiErrorBody.retry_after_sec":     about("How long to wait, when the server knows"),
}
