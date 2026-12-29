package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The contract of docs/ADMIN-API.md as types, and the OpenAPI document made of
// them. It is in a test file so that no binary has it: what is implemented is
// in adminOps and apiOps, and TestAdminAPIKeepsToItsContract compares the two.
// The page says which parts are not implemented yet.

const draftFile = "../../docs/openapi/admin-draft.json"

var updateDraft = flag.Bool("update-draft", false, "write "+draftFile)

// ---- owners ----

type (
	AdminInfo struct {
		Version           string   `json:"version"`
		Features          []string `json:"features" doc:"What this server implements of the contract, by the names in docs/ADMIN-API.md"`
		EventRetentionSec int      `json:"event_retention_sec" doc:"How long events are kept"`
		UsageGraceSec     int      `json:"usage_grace_sec" doc:"How long after its end an hour of usage still changes"`
	}
	Owner struct {
		ID         string        `json:"id"`
		Limits     OwnerLimits   `json:"limits" doc:"What was set for this owner; a limit that was not is left out"`
		Default    *OwnerDefault `json:"default,omitempty" doc:"What a sandbox starts from when its request doesn't say. Not there: the default template of the server"`
		Suspension *Suspension   `json:"suspension,omitempty" doc:"Not there: the owner is not suspended"`
		InUse      *OwnerInUse   `json:"in_use,omitempty" doc:"Only in the answers about one owner, not in the list"`
		CreatedAt  time.Time     `json:"created_at"`
		UpdatedAt  time.Time     `json:"updated_at"`
	}
	OwnerLimits struct {
		MaxSandboxes           *int `json:"max_sandboxes,omitempty" doc:"Live sandboxes at once, paused and hibernated ones included. Left out: --max-sandboxes-per-owner. 0: none more. -1: no limit"`
		MaxVCPUsPerSandbox     *int `json:"max_vcpus_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
		MaxMemoryMiBPerSandbox *int `json:"max_memory_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
		MaxDiskMiBPerSandbox   *int `json:"max_disk_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
		MaxStorageMiB          *int `json:"max_storage_mib,omitempty" doc:"Snapshots and hibernated sandboxes together, as stored. Left out or -1: no limit. 0: no snapshots"`
	}
	OwnerDefault struct {
		Template string `json:"template,omitempty" doc:"Id of a template. Not together with snapshot"`
		Snapshot string `json:"snapshot,omitempty" doc:"Id or name of a ready snapshot of this owner. Answers have the id"`
	}
	OwnerInUse struct {
		Sandboxes     int   `json:"sandboxes" doc:"As max_sandboxes counts them: without lost ones"`
		SnapshotBytes int64 `json:"snapshot_bytes"`
		AsleepBytes   int64 `json:"asleep_bytes" doc:"What hibernated sandboxes take, as their nodes last said"`
	}
	Suspension struct {
		Reason  string    `json:"reason" doc:"The owner's clients see it"`
		Since   time.Time `json:"since"`
		State   string    `json:"state" enum:"applying,applied" doc:"applied: every sandbox is asleep"`
		Pending []string  `json:"pending" doc:"Sandboxes not known to be asleep yet, at most 100: their node is not connected, or is at it"`
	}
	UpdateOwnerRequest struct {
		Limits  *OwnerLimits  `json:"limits,omitempty" doc:"Replaces all of them. {} removes them"`
		Default *OwnerDefault `json:"default,omitempty" doc:"{} removes it"`
	}
	SuspendRequest struct {
		Reason string `json:"reason" doc:"1 to 500 bytes. The owner's clients see it"`
	}
)

// ---- keys ----

type (
	KeyPolicy struct {
		proto.KeyPolicy
		AgentAccounts []string `json:"agent_accounts,omitempty" doc:"Agent accounts that the key may use, as agent=name"`
	}
	ClientInfo struct {
		Kind    string `json:"kind" enum:"mcp,cli,sdk,other"`
		Name    string `json:"name,omitempty" doc:"As the client says: not checked"`
		Version string `json:"version,omitempty"`
	}
	KeyUse struct {
		At     time.Time   `json:"at" doc:"Up to a minute old"`
		Client *ClientInfo `json:"client,omitempty"`
	}
	AdminKey struct {
		ID         string     `json:"id"`
		OwnerID    string     `json:"owner_id"`
		Name       string     `json:"name"`
		Prefix     string     `json:"prefix" doc:"The first 12 characters of the key"`
		Policy     *KeyPolicy `json:"policy,omitempty" doc:"Not there: the key may do all that its owner may"`
		Unreadable bool       `json:"unreadable,omitempty" doc:"A newer version stored the policy: the key opens nothing until it gets another"`
		SandboxID  string     `json:"sandbox_id,omitempty" doc:"The only sandbox that a token made with POST /v1/sandboxes/{id}/mcp-token opens"`
		ParentID   string     `json:"parent_id,omitempty" doc:"The key that such a token was made with, or the admin token"`
		LastUsed   *KeyUse    `json:"last_used,omitempty" doc:"Not there: never, or not since the server counts it"`
		CreatedAt  time.Time  `json:"created_at"`
		RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	}
	CreateKeyRequest struct {
		Name   string     `json:"name,omitempty" doc:"At most 200 bytes. For people; it need not be unique"`
		Policy *KeyPolicy `json:"policy,omitempty" doc:"Left out: the key may do all that its owner may"`
	}
	NewKey struct {
		AdminKey
		Key string `json:"key" doc:"Shown only here"`
	}
	UpdateKeyRequest struct {
		Name         *string    `json:"name,omitempty"`
		Policy       *KeyPolicy `json:"policy,omitempty" doc:"Replaces all of it"`
		RemovePolicy bool       `json:"remove_policy,omitempty" doc:"The key may then do all that its owner may. Not together with policy"`
	}
)

// ---- secrets and agent accounts ----

type (
	SecretBinding struct {
		Domain   string `json:"domain" doc:"Such as github.com or *.github.com"`
		Header   string `json:"header"`
		Format   string `json:"format,omitempty" doc:"raw (default), bearer, basic, or basic:USER"`
		OnlySent bool   `json:"only_sent,omitempty" doc:"Set the header only in requests that came with it"`
	}
	Rollout struct {
		Version   int64           `json:"version" doc:"Of the value that is being given out"`
		Sandboxes int             `json:"sandboxes" doc:"How many live ones use it"`
		Applied   int             `json:"applied" doc:"How many of them have this version, asleep ones included"`
		Pending   []string        `json:"pending" doc:"Those that wait for their node, at most 100"`
		Failed    []RolloutFailed `json:"failed" doc:"Those that can't take it, at most 100"`
	}
	RolloutFailed struct {
		SandboxID string `json:"sandbox_id"`
		Error     string `json:"error"`
	}
	AdminSecret struct {
		OwnerID     string          `json:"owner_id"`
		Name        string          `json:"name"`
		Bindings    []SecretBinding `json:"bindings"`
		Env         []string        `json:"env"`
		Placeholder string          `json:"placeholder,omitempty"`
		Version     int64           `json:"version" doc:"Goes up with every write"`
		Unreadable  bool            `json:"unreadable,omitempty" doc:"It was stored with another cluster secret: write it again"`
		Rollout     *Rollout        `json:"rollout,omitempty" doc:"Only in the answers about one secret, not in the list"`
		CreatedAt   time.Time       `json:"created_at"`
		UpdatedAt   time.Time       `json:"updated_at"`
	}
	PutSecretRequest struct {
		Provider    string          `json:"provider,omitempty" enum:"anthropic,claude,gemini,github,openai,openrouter" doc:"A known API, in the place of bindings, env and placeholder"`
		Bindings    []SecretBinding `json:"bindings,omitempty" doc:"Where it goes. Needed without provider"`
		Env         []string        `json:"env,omitempty" doc:"Variables that hold the placeholder in the sandbox"`
		Placeholder string          `json:"placeholder,omitempty" doc:"At most 256 ASCII characters. Default: sp-proxy-managed"`
		Value       string          `json:"value" doc:"At most 64 KiB, on one line. No answer ever has it"`
		IfVersion   *int64          `json:"if_version,omitempty" doc:"Write only over this version. 0: only if there is none"`
	}
	PutSecretValueRequest struct {
		Value     string `json:"value" doc:"At most 64 KiB, on one line. No answer ever has it"`
		IfVersion *int64 `json:"if_version,omitempty" doc:"Write only over this version"`
	}
	AgentAccount struct {
		OwnerID   string     `json:"owner_id"`
		Agent     string     `json:"agent" enum:"claude,codex,agy,copilot,opencode-go"`
		Name      string     `json:"name"`
		Default   bool       `json:"default" doc:"Used when a request names only the agent"`
		Version   int64      `json:"version" doc:"Goes up with every write"`
		ExpiresAt *time.Time `json:"expires_at,omitempty" doc:"As written. The server does nothing about it"`
		Rollout   *Rollout   `json:"rollout,omitempty" doc:"Only in the answers about one account, not in the list"`
		CreatedAt time.Time  `json:"created_at"`
		UpdatedAt time.Time  `json:"updated_at"`
	}
	PutAgentAccountRequest struct {
		Token     string     `json:"token" doc:"What the vendor accepts from its client: a setup token, an access token, or an API key. No answer ever has it"`
		AccountID string     `json:"account_id,omitempty" doc:"codex: the ChatGPT account, sent as ChatGPT-Account-ID. Needed there"`
		Email     string     `json:"email,omitempty" doc:"codex: what the client shows. The sandbox can read it"`
		Plan      string     `json:"plan,omitempty" doc:"codex: chatgpt_plan_type of the login, which decides what the client offers. The sandbox can read it"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
		Default   *bool      `json:"default,omitempty" doc:"true takes it from the other accounts of the agent. The first account has it anyway"`
		IfVersion *int64     `json:"if_version,omitempty" doc:"Write only over this version. 0: only if there is none"`
	}
	UpdateAgentAccountRequest struct {
		Token     *string    `json:"token,omitempty"`
		AccountID *string    `json:"account_id,omitempty"`
		Email     *string    `json:"email,omitempty"`
		Plan      *string    `json:"plan,omitempty"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
		Default   *bool      `json:"default,omitempty" doc:"Only true"`
		IfVersion *int64     `json:"if_version,omitempty" doc:"Write only over this version"`
	}
	AgentAccountInfo struct {
		Agent     string     `json:"agent"`
		Name      string     `json:"name"`
		Default   bool       `json:"default"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
		UpdatedAt time.Time  `json:"updated_at"`
	}
)

// ---- nodes and join tokens ----

type (
	AdminNode struct {
		ID              string    `json:"id"`
		State           string    `json:"state" enum:"ready,offline,revoked" doc:"offline: no heartbeat for 30 seconds"`
		Cordoned        bool      `json:"cordoned" doc:"It gets no new sandboxes"`
		Runtime         string    `json:"runtime"`
		Version         string    `json:"version"`
		URL             string    `json:"url,omitempty" doc:"Not there: the node connects by a tunnel"`
		Capacity        int       `json:"capacity" doc:"0: no limit"`
		Sandboxes       int       `json:"sandboxes" doc:"Live ones on record"`
		CPUTemplate     string    `json:"cpu_template,omitempty"`
		SnapshotsShared bool      `json:"snapshots_shared"`
		Features        []string  `json:"features" doc:"What the node can do of this contract: usage, suspend, agent_accounts, attribution. Empty for one from before it"`
		LastHeartbeat   time.Time `json:"last_heartbeat"`
		TokenIssuedAt   time.Time `json:"token_issued_at"`
		CreatedAt       time.Time `json:"created_at"`
	}
	UpdateNodeRequest struct {
		Cordoned *bool `json:"cordoned,omitempty"`
	}
	JoinToken struct {
		ID        string     `json:"id"`
		MaxUses   int        `json:"max_uses" doc:"0: no limit"`
		Uses      int        `json:"uses"`
		CreatedAt time.Time  `json:"created_at"`
		ExpiresAt *time.Time `json:"expires_at,omitempty" doc:"Not there: never"`
		RevokedAt *time.Time `json:"revoked_at,omitempty"`
	}
	NewJoinToken struct {
		JoinToken
		Token string `json:"token" doc:"Shown only here"`
	}
	CreateJoinTokenRequest struct {
		TTLSec  *int `json:"ttl_sec,omitempty" doc:"Default: 86400. 0: it never expires"`
		MaxUses int  `json:"max_uses,omitempty" doc:"Default: 0, no limit"`
	}
)

// ---- usage and events ----

type (
	Usage struct {
		From         time.Time   `json:"from"`
		To           time.Time   `json:"to"`
		Final        bool        `json:"final" doc:"The same question will always have this answer"`
		FinalBefore  time.Time   `json:"final_before" doc:"Usage of the hours before this moment doesn't change any more"`
		Items        []UsageItem `json:"items"`
		UnmeteredIDs []string    `json:"unmetered_nodes" doc:"Nodes that are too old to count, with live sandboxes now"`
	}
	UsageItem struct {
		OwnerID        string     `json:"owner_id"`
		SandboxID      string     `json:"sandbox_id,omitempty" doc:"With by=sandbox"`
		Start          *time.Time `json:"start,omitempty" doc:"Of the hour or the UTC day, with by=hour or by=day"`
		ActiveMs       int64      `json:"active_ms" doc:"How long sandboxes ran, together"`
		VCPUMs         int64      `json:"vcpu_ms" doc:"active_ms times the vCPUs that each one had"`
		MemoryMiBSec   int64      `json:"memory_mib_sec" doc:"Active seconds times the MiB of memory that each one had, rounded down"`
		EgressBytesIn  int64      `json:"egress_bytes_in"`
		EgressBytesOut int64      `json:"egress_bytes_out"`
	}
	SandboxUsage struct {
		ActiveMs       int64     `json:"active_ms" doc:"How long it ran since it was made"`
		EgressBytesIn  int64     `json:"egress_bytes_in"`
		EgressBytesOut int64     `json:"egress_bytes_out"`
		AsOf           time.Time `json:"as_of" doc:"The last heartbeat of its node that counted it"`
	}
	EventData struct {
		proto.EventData
		KeyID      string               `json:"key_id,omitempty" doc:"The API key that made the sandbox"`
		Actor      string               `json:"actor,omitempty" doc:"X-Safepit-Actor of the request that did it, when it came through the admin address"`
		Snapshot   *Snapshot            `json:"snapshot,omitempty" doc:"In snapshot.*"`
		Access     *proto.AccessRequest `json:"access_request,omitempty" doc:"In access_request.*"`
		Reconciled bool                 `json:"reconciled,omitempty" doc:"The node did it and could not tell: this is the state it has now, not all that it went through"`
	}
	AdminEvent struct {
		ID        string    `json:"id" doc:"The same as webhook-id"`
		Cursor    string    `json:"cursor" doc:"Ask for what comes after it"`
		Type      string    `json:"type"`
		OwnerID   string    `json:"owner_id"`
		Timestamp time.Time `json:"timestamp" doc:"When it happened. The order is that of the cursors"`
		Data      EventData `json:"data"`
	}
	EventPage struct {
		Events []AdminEvent `json:"events" doc:"The oldest first"`
		Cursor string       `json:"cursor" doc:"Send it as after with the next request, also when there are no events"`
		More   bool         `json:"more" doc:"There are more already: ask again at once"`
	}
	Snapshot struct{ proto.Snapshot }
)

// ---- changes of the public API ----

type (
	Sandbox struct {
		proto.Sandbox
		Name          string           `json:"name,omitempty"`
		Usage         *SandboxUsage    `json:"usage,omitempty" doc:"Only in GET /v1/sandboxes/{id}. Not there: its node is too old to count"`
		AgentAccounts []SandboxAccount `json:"agent_accounts,omitempty"`
		KeyID         string           `json:"key_id,omitempty" doc:"The API key that made it, for the admin token and keys without a policy. Not there: the admin token did"`
		ParentID      string           `json:"parent_id,omitempty" doc:"The sandbox that it is a fork of. Not for keys with a policy"`
		Snapshot      string           `json:"snapshot,omitempty" doc:"Id of the snapshot that it started from. Not for keys with a policy"`
	}
	SandboxAccount struct {
		Agent   string `json:"agent"`
		Account string `json:"account"`
	}
	AgentAuthRequest struct {
		AgentAuth []string `json:"agent_auth" doc:"Agents, each as agent=name or as agent alone for the default account. An empty list removes them all"`
	}
	CreateSandboxRequest struct {
		proto.CreateSandboxRequest
		Name string `json:"name,omitempty" doc:"For people: 1 to 100 characters on one line. It need not be unique"`
	}
	UpdateSandboxRequest struct {
		proto.ResizeRequest
		Name       *string `json:"name,omitempty" doc:"Empty: removes it"`
		TimeoutSec *int    `json:"timeout_sec,omitempty" doc:"Delete it so many seconds from now. 0: never"`
	}
	Me struct {
		OwnerID   string     `json:"owner_id"`
		KeyID     string     `json:"key_id"`
		KeyName   string     `json:"key_name,omitempty"`
		Limits    *KeyPolicy `json:"limits,omitempty"`
		Owner     *MeOwner   `json:"owner,omitempty" doc:"What holds for all the keys of the owner"`
		Sandboxes int        `json:"sandboxes"`
		Version   string     `json:"version"`
	}
	MeOwner struct {
		Limits    OwnerLimits   `json:"limits"`
		Default   *OwnerDefault `json:"default,omitempty"`
		InUse     *OwnerInUse   `json:"in_use,omitempty" doc:"Not there for a key with a policy"`
		Suspended *MeSuspended  `json:"suspended,omitempty"`
	}
	MeSuspended struct {
		Reason string    `json:"reason"`
		Since  time.Time `json:"since"`
	}
	ExecBy struct {
		KeyID  string      `json:"key_id,omitempty" doc:"Not there for one that came through the admin API"`
		Client *ClientInfo `json:"client,omitempty"`
		Actor  string      `json:"actor,omitempty" doc:"X-Safepit-Actor of a request through the admin API"`
	}
	ExecRecord struct {
		proto.ExecRecord
		By *ExecBy `json:"by,omitempty" doc:"Not there: it ran before the server kept it, or its node is too old"`
	}
	Discovery struct {
		Version string     `json:"version"`
		Login   *LoginInfo `json:"login,omitempty" doc:"Not there: log in with an API key"`
	}
	LoginInfo struct {
		Issuer string `json:"issuer" doc:"Its /.well-known/oauth-authorization-server has the endpoints (RFC 8414)"`
	}
)

// draftParams are the wildcards of the paths.
var draftParams = map[string]string{
	"owner":  "Id of the owner. A new one: 1 to 128 letters, digits, '.', '_', ':', '@' and '-', beginning with a letter or a digit",
	"key":    "Id of the key, not the key",
	"secret": "Name of the secret",
	"agent":  "claude, codex, agy, copilot or opencode-go",
	"name":   "Name of the account: 1 to 64 letters, digits, '.', '_' and '-', beginning with a letter or a digit",
	"node":   "Id of the node",
	"token":  "Id of the join token, not the token",
	"id":     "Id of the sandbox",
}

var (
	draftForce = apiParam{name: "force", like: false, about: "Also while something uses it"}
	draftLimit = apiParam{name: "limit", like: 0, about: "Size of a page, 1 to 1000 (default 100)"}
	draftPaged = []apiParam{draftLimit, cursor}
)

func draftList(about string, body any) []apiAnswer {
	return []apiAnswer{{status: http.StatusOK, about: about, body: body, headers: nextPage}}
}

var draftOps = []apiOp{
	// ---- the admin API ----
	{
		route: "GET /admin/v1", id: "getAdminInfo", summary: "What this server implements",
		answers: []apiAnswer{{status: http.StatusOK, about: "The server", body: AdminInfo{},
			example: `{"version":"0.2.0","features":["keys","secrets"],"event_retention_sec":2592000,"usage_grace_sec":86400}`}},
	},
	{
		route: "GET /admin/v1/owners", id: "listOwners", summary: "List owners, by id",
		params:  append([]apiParam{{name: "suspended", like: false, about: "Only those that are, or are not"}}, draftPaged...),
		answers: draftList("The owners", []Owner{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}", id: "getOwner", summary: "Get an owner",
		answers: []apiAnswer{{status: http.StatusOK, about: "The owner", body: Owner{},
			example: `{"id":"ws_7f3k","limits":{"max_sandboxes":5,"max_vcpus_per_sandbox":4,"max_memory_mib_per_sandbox":8192,"max_disk_mib_per_sandbox":40960,"max_storage_mib":102400},"default":{"template":"coding-agent"},"in_use":{"sandboxes":2,"snapshot_bytes":183500800,"asleep_bytes":0},"created_at":"2027-01-10T09:00:00Z","updated_at":"2027-01-10T09:00:00Z"}`}},
	},
	{
		route: "PATCH /admin/v1/owners/{owner}", id: "updateOwner", summary: "Set the limits and the default of an owner",
		about: "Makes the owner if there is none.", body: UpdateOwnerRequest{},
		example: `{"limits":{"max_sandboxes":5,"max_vcpus_per_sandbox":4,"max_storage_mib":102400}}`,
		answers: answer(http.StatusOK, "The owner", Owner{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/suspension", id: "suspendOwner", summary: "Suspend an owner",
		about: "Again with another reason: changes only the reason.", body: SuspendRequest{}, example: `{"reason":"Contact support to continue."}`,
		answers: answer(http.StatusOK, "The owner. Its sandboxes go to sleep after the answer", Owner{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/suspension", id: "unsuspendOwner", summary: "End the suspension of an owner",
		answers: answer(http.StatusOK, "The owner, also when it was not suspended", Owner{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/keys", id: "listOwnerKeys", summary: "List API keys, the oldest first",
		params: append([]apiParam{{name: "state", like: "", about: "active (default), revoked or all"},
			{name: "bound", like: false, about: "Also the tokens for one sandbox"}}, draftPaged...),
		answers: draftList("The keys, without the keys themselves", []AdminKey{}),
	},
	{
		route: "POST /admin/v1/owners/{owner}/keys", id: "createKey", summary: "Make an API key",
		body: CreateKeyRequest{}, optional: true, example: `{"name":"ci","policy":{"egress":{"allow_domains":["github.com"]},"max_concurrent":3,"max_ttl_sec":7200}}`,
		answers: answer(http.StatusCreated, "The key, shown once", NewKey{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/keys/{key}", id: "getKey", summary: "Get an API key, also a revoked one",
		answers: answer(http.StatusOK, "The key", AdminKey{}),
	},
	{
		route: "PATCH /admin/v1/owners/{owner}/keys/{key}", id: "updateKey", summary: "Change the name or the policy of a key",
		body: UpdateKeyRequest{}, example: `{"policy":{"max_concurrent":5}}`, answers: answer(http.StatusOK, "The key", AdminKey{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/keys/{key}", id: "revokeKey", summary: "Revoke a key, with the tokens made with it",
		answers: answer(http.StatusNoContent, "It opens nothing any more, also when it was revoked before", nil),
	},
	{
		route: "GET /admin/v1/owners/{owner}/secrets", id: "listOwnerSecrets", summary: "List named secrets",
		answers: answer(http.StatusOK, "The secrets, without their values", []AdminSecret{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/secrets/{secret}", id: "getSecret", summary: "Get a secret, and which sandboxes have its last value",
		answers: answer(http.StatusOK, "The secret, without its value", AdminSecret{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/secrets/{secret}", id: "putSecret", summary: "Make a secret, or replace all of it",
		body: PutSecretRequest{}, example: `{"bindings":[{"domain":"api.example.com","header":"Authorization","format":"bearer"}],"env":["EXAMPLE_API_KEY"],"value":"…"}`,
		answers: append(answer(http.StatusOK, "It was replaced", AdminSecret{}), answer(http.StatusCreated, "It is new", AdminSecret{})...),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/secrets/{secret}/value", id: "putSecretValue", summary: "Give a secret a new value",
		about: "The sandboxes that use it get it by themselves.", body: PutSecretValueRequest{}, example: `{"value":"…","if_version":3}`,
		answers: answer(http.StatusOK, "The secret, without its value", AdminSecret{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/secrets/{secret}", id: "deleteSecret", summary: "Delete a secret, also from the sandboxes that use it",
		params: []apiParam{draftForce}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "GET /admin/v1/owners/{owner}/agent-accounts", id: "listOwnerAgentAccounts", summary: "List the accounts for coding agents",
		answers: answer(http.StatusOK, "The accounts, without their tokens", []AgentAccount{}),
	},
	{
		route: "GET /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "getAgentAccount", summary: "Get an account, and which sandboxes have its last token",
		answers: answer(http.StatusOK, "The account, without its token", AgentAccount{}),
	},
	{
		route: "PUT /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "putAgentAccount", summary: "Make an account, or replace all of it",
		body: PutAgentAccountRequest{}, example: `{"token":"…","account_id":"…","plan":"plus","expires_at":"2027-01-20T09:00:00Z"}`,
		answers: append(answer(http.StatusOK, "It was replaced", AgentAccount{}), answer(http.StatusCreated, "It is new", AgentAccount{})...),
	},
	{
		route: "PATCH /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "updateAgentAccount", summary: "Renew the token of an account, or change it",
		about: "What is left out stays.", body: UpdateAgentAccountRequest{}, example: `{"token":"…","expires_at":"2027-01-30T09:00:00Z","if_version":3}`,
		answers: answer(http.StatusOK, "The account, without its token", AgentAccount{}),
	},
	{
		route: "DELETE /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", id: "deleteAgentAccount", summary: "Delete an account, also from the sandboxes that use it",
		params: []apiParam{draftForce}, answers: answer(http.StatusNoContent, "It is gone", nil),
	},
	{
		route: "GET /admin/v1/nodes", id: "listNodes", summary: "List nodes, by id",
		answers: answer(http.StatusOK, "The nodes, revoked ones too", []AdminNode{}),
	},
	{
		route: "GET /admin/v1/nodes/{node}", id: "getNode", summary: "Get a node", answers: answer(http.StatusOK, "The node", AdminNode{}),
	},
	{
		route: "PATCH /admin/v1/nodes/{node}", id: "updateNode", summary: "Stop giving a node new sandboxes, or start again",
		body: UpdateNodeRequest{}, example: `{"cordoned":true}`, answers: answer(http.StatusOK, "The node", AdminNode{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/rotate", id: "rotateNodeToken", summary: "Give a node a new token at its next heartbeat",
		answers: answer(http.StatusAccepted, "The node", AdminNode{}),
	},
	{
		route: "POST /admin/v1/nodes/{node}/revoke", id: "revokeNode", summary: "Revoke the token of a node",
		params:  []apiParam{{name: "force", like: false, about: "Also with sandboxes on it, which nobody can reach until it joins again"}},
		answers: answer(http.StatusOK, "The node", AdminNode{}),
	},
	{
		route: "GET /admin/v1/join-tokens", id: "listJoinTokens", summary: "List join tokens",
		answers: answer(http.StatusOK, "The tokens, without the tokens themselves", []JoinToken{}),
	},
	{
		route: "POST /admin/v1/join-tokens", id: "createJoinToken", summary: "Make a join token",
		body: CreateJoinTokenRequest{}, optional: true, example: `{"ttl_sec":3600,"max_uses":1}`,
		answers: answer(http.StatusCreated, "The token, shown once", NewJoinToken{}),
	},
	{
		route: "DELETE /admin/v1/join-tokens/{token}", id: "revokeJoinToken", summary: "Revoke a join token",
		answers: answer(http.StatusNoContent, "No node can join with it any more", nil),
	},
	{
		route: "GET /admin/v1/usage", id: "getUsage", summary: "How long sandboxes ran, and their traffic",
		params: append([]apiParam{
			{name: "from", needed: true, like: time.Time{}, about: "A full hour, UTC"},
			{name: "to", needed: true, like: time.Time{}, about: "A full hour, UTC; not part of the period. At most 366 days after from"},
			{name: "owner", like: "", about: "Only this owner"}, {name: "sandbox", like: "", about: "Only this sandbox, also a deleted one"},
			{name: "by", like: []string(nil), about: "sandbox, and hour or day. Default: one item for each owner. Repeat it for both"},
		}, draftPaged...),
		answers: []apiAnswer{{status: http.StatusOK, about: "Sorted by owner, sandbox and start; what has no usage is not there", body: Usage{}, headers: nextPage,
			example: `{"from":"2027-01-01T00:00:00Z","to":"2027-02-01T00:00:00Z","final":true,"final_before":"2027-02-03T08:00:00Z","items":[{"owner_id":"ws_7f3k","active_ms":7200000,"vcpu_ms":14400000,"memory_mib_sec":29491200,"egress_bytes_in":1048576,"egress_bytes_out":20480}],"unmetered_nodes":[]}`}},
	},
	{
		route: "GET /admin/v1/events", id: "listEvents", summary: "What happened to the sandboxes of all owners",
		params: []apiParam{
			{name: "after", like: "", about: "Cursor of the last answer or event. Left out: from the oldest that is kept. now: from now on"},
			draftLimit, {name: "wait_sec", like: 0, about: "Wait so long for the first event, 0 to 60 (default 0)"},
			{name: "owner", like: "", about: "Only this owner"}, {name: "type", like: []string(nil), about: "Only these types. Repeat it for more"},
		},
		answers: []apiAnswer{{status: http.StatusOK, about: "The events", body: EventPage{},
			example: `{"events":[{"id":"evt_5f0c","cursor":"41877","type":"sandbox.paused","owner_id":"ws_7f3k","timestamp":"2027-01-10T09:05:00Z","data":{"sandbox_id":"sbt3jxrsdak64o2nvl","template":"base","state":"paused","reason":"idle"}}],"cursor":"41877","more":false}`}},
	},

	// ---- the public API ----
	{
		route: "GET /.well-known/safepit", id: "discover", summary: "How to log in to this server", open: true,
		answers: []apiAnswer{{status: http.StatusOK, about: "The server", body: Discovery{},
			example: `{"version":"0.2.0","login":{"issuer":"https://app.example.com"}}`}},
	},
	{
		route: "GET /v1/me", id: "getMe", summary: "Who this key is and what it may do",
		about: "The only route that a key of a suspended owner still has.", answers: answer(http.StatusOK, "The key", Me{}),
	},
	{
		route: "POST /v1/sandboxes", id: "createSandbox", summary: "Create a sandbox", params: []apiParam{idempotencyKey},
		body: CreateSandboxRequest{}, optional: true, example: `{"name":"Fix the login page","agent_auth":["claude=work","codex"]}`,
		answers: answer(http.StatusCreated, "The sandbox", Sandbox{}),
	},
	{
		route: "GET /v1/sandboxes/{id}", id: "getSandbox", summary: "Get a sandbox", answers: answer(http.StatusOK, "The sandbox", Sandbox{}),
	},
	{
		route: "PATCH /v1/sandboxes/{id}", id: "updateSandbox", summary: "Change the name, the end or the size of a sandbox",
		about: "The size goes in a request of its own.", body: UpdateSandboxRequest{}, example: `{"name":"Login page","timeout_sec":86400}`,
		answers: append(answer(http.StatusOK, "Done", Sandbox{}), answer(http.StatusAccepted, "It restarts for its new size", Sandbox{})...),
	},
	{
		route: "PUT /v1/sandboxes/{id}/agent-auth", id: "setAgentAuth", summary: "Choose the agent accounts of a sandbox",
		about: "Replaces all of them. Wakes nothing.", body: AgentAuthRequest{}, example: `{"agent_auth":["claude=work","codex"]}`,
		answers: answer(http.StatusOK, "The sandbox", Sandbox{}),
	},
	{
		route: "GET /v1/sandboxes/{id}/history", id: "listExecHistory", summary: "List what ran through exec, the newest first",
		answers: answer(http.StatusOK, "The last 100 commands", []ExecRecord{}),
	},
	{
		route: "GET /v1/agent-accounts", id: "listAgentAccounts", summary: "List the agent accounts that this key can use",
		answers: answer(http.StatusOK, "The accounts, without their tokens", []AgentAccountInfo{}),
	},
}

const draftAbout = `DRAFT: not all of this document is implemented. docs/ADMIN-API.md has the rules and says what is there; this file has the types.

Paths below /admin/v1 are the admin API, on an address of its own (--admin-listen) and with an admin token. The other paths are the public API and show only what changes in it.`

// draftOpenAPI makes the document out of draftOps.
func draftOpenAPI(t *testing.T) []byte {
	t.Helper()
	g := schemas{made: object{}}
	paths := map[string]pathItem{}
	for _, op := range draftOps {
		method, path, _ := strings.Cut(op.route, " ")
		item := g.operation(op, "") // its wildcards are not those of pathParams
		var wild []object
		for _, m := range pathParam.FindAllStringSubmatch(path, -1) {
			about, ok := draftParams[m[1]]
			if !ok {
				t.Errorf("%s: nothing says what %s is", op.route, m[1])
			}
			wild = append(wild, object{"name": m[1], "in": "path", "required": true, "description": about, "schema": object{"type": "string"}})
		}
		item.Params = append(wild, item.Params...)
		if strings.HasPrefix(path, "/admin/") {
			item.Security = &[]object{{"admin": []string{}}}
		}
		if paths[path] == nil {
			paths[path] = pathItem{}
		}
		paths[path][strings.ToLower(method)] = item
	}
	b, err := json.Marshal(object{
		"openapi":  "3.1.0",
		"info":     object{"title": "Safepit admin API (draft)", "version": "draft", "description": draftAbout},
		"security": []object{{"bearer": []string{}}},
		"paths":    paths,
		"components": object{
			"securitySchemes": object{
				"bearer": object{"type": "http", "scheme": "bearer", "description": "An API key, sp_…"},
				"admin":  object{"type": "http", "scheme": "bearer", "description": "An admin token, spa_…. No API key opens these paths"},
			},
			"responses": object{"Error": object{
				"description": "Any status from 400 on; docs/ADMIN-API.md has the codes",
				"content":     object{"application/json": object{"schema": g.of(reflect.TypeFor[draftError](), false)}},
			}},
			"schemas": g.made,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// draftError is the body of an error with what this contract adds to it.
type draftError struct {
	Error         string      `json:"error"`
	Code          string      `json:"code"`
	Retryable     bool        `json:"retryable"`
	RetryAfterSec int         `json:"retry_after_sec,omitempty"`
	Limit         *ErrorLimit `json:"limit,omitempty"`
}

type ErrorLimit struct {
	Name  string `json:"name"`
	Max   int64  `json:"max"`
	Asked int64  `json:"asked,omitempty"`
	Used  int64  `json:"used,omitempty"`
}

func TestDraftOpenAPIIsCurrent(t *testing.T) {
	got := draftOpenAPI(t)
	if *updateDraft {
		if err := os.WriteFile(draftFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s is not what the types say; run: go test ./internal/gateway -run TestDraftOpenAPIIsCurrent -update-draft", draftFile)
	}
}

// The examples are what clients copy: each fits its schema, and so does what the
// document says of itself.
func TestDraftOpenAPIExamples(t *testing.T) {
	var doc apiDoc
	if err := json.Unmarshal(draftOpenAPI(t), &doc); err != nil {
		t.Fatal(err)
	}
	ids, checked := map[string]bool{}, 0
	for path, item := range doc.Paths {
		for method, op := range item {
			id, _ := op["operationId"].(string)
			if id == "" || ids[id] {
				t.Errorf("%s %s: operationId %q is missing or not its own", method, path, id)
			}
			ids[id] = true
			bodies := []any{dig(op, "requestBody")}
			responses, _ := op["responses"].(map[string]any)
			bodies = append(bodies, slices.Collect(maps.Values(responses))...)
			for _, body := range bodies {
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
	if checked < 15 {
		t.Errorf("only %d examples were checked", checked)
	}
}

// What is implemented is what the contract says: the same routes, parameters
// and bodies. A field may still be missing in what is there; none may be new
// without being in the contract.
func TestAdminAPIKeepsToItsContract(t *testing.T) {
	var contract, real apiDoc
	if err := json.Unmarshal(draftOpenAPI(t), &contract); err != nil {
		t.Fatal(err)
	}
	b, err := newAdminOpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &real); err != nil {
		t.Fatal(err)
	}
	var routes []string
	for path, item := range real.Paths {
		for method, op := range item {
			at := strings.ToUpper(method) + " " + path
			routes = append(routes, at)
			want, ok := contract.Paths[path][method]
			if !ok {
				t.Errorf("%s is not in the contract", at)
				continue
			}
			theirs, _ := want["parameters"].([]any)
			ours, _ := op["parameters"].([]any)
			for _, p := range ours {
				name := dig(p, "name")
				if !slices.ContainsFunc(theirs, func(o any) bool { return dig(o, "name") == name && dig(o, "in") == dig(p, "in") }) {
					t.Errorf("%s: the contract has no parameter %v", at, name)
				}
			}
			if a, b := dig(op, "requestBody", "required"), dig(want, "requestBody", "required"); a != b {
				t.Errorf("%s: body required %v, in the contract %v", at, a, b)
			}
			bodies := map[string][2]any{"request": {dig(op, "requestBody"), dig(want, "requestBody")}}
			for status, a := range op["responses"].(map[string]any) {
				if dig(want, "responses", status) == nil {
					t.Errorf("%s: the contract has no answer %s", at, status)
				}
				bodies[status] = [2]any{a, dig(want, "responses", status)}
			}
			for what, two := range bodies {
				got, _ := dig(two[0], "content", "application/json", "schema").(map[string]any)
				say, _ := dig(two[1], "content", "application/json", "schema").(map[string]any)
				within(t, real, contract, got, say, at+" "+what)
			}
		}
	}
	routes = append(routes, "GET /admin/v1/openapi.json")
	for _, route := range registeredRoutes(t) {
		if strings.Contains(route, " /admin/") != slices.Contains(routes, route) {
			t.Errorf("%s is registered and not documented, or the other way around", route)
		}
	}
}

// within checks that the schema got of the document a has nothing that say of
// the document b doesn't.
func within(t *testing.T, a, b apiDoc, got, say map[string]any, at string) {
	t.Helper()
	if got == nil || len(got) == 0 {
		return
	}
	if say == nil {
		t.Errorf("%s: the contract has no such body", at)
		return
	}
	got, err1 := a.resolve(got)
	say, err2 := b.resolve(say)
	if err := errors.Join(err1, err2); err != nil {
		t.Errorf("%s: %v", at, err)
		return
	}
	if fmt.Sprint(got["type"], got["format"], got["enum"]) != fmt.Sprint(say["type"], say["format"], say["enum"]) {
		t.Errorf("%s is %v, in the contract %v", at, got, say)
	}
	if items, ok := got["items"].(map[string]any); ok {
		within(t, a, b, items, say["items"].(map[string]any), at+"[]")
	}
	props, _ := got["properties"].(map[string]any)
	theirs, _ := say["properties"].(map[string]any)
	for name, p := range props {
		q, ok := theirs[name].(map[string]any)
		if !ok {
			t.Errorf("%s.%s is not in the contract", at, name)
			continue
		}
		within(t, a, b, p.(map[string]any), q, at+"."+name)
		if x, y := has(got["required"], name), has(say["required"], name); x != y {
			t.Errorf("%s.%s: required %v, in the contract %v", at, name, x, y)
		}
	}
}

func has(list any, name string) bool {
	l, _ := list.([]any)
	return slices.Contains(l, any(name))
}
