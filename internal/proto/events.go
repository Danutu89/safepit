package proto

import "time"

// The events of the admin API, as docs/ADMIN-API.md describes them. The doc tags
// are the text of the OpenAPI document.

// The types that only the admin API has.
const (
	EventAccessCreated = "access_request.created"
	EventAccessDecided = "access_request.decided"
)

// AdminEventTypes are those of GET /admin/v1/events.
var AdminEventTypes = append(append([]string{}, WebhookEvents...), EventAccessCreated, EventAccessDecided)

// MaxEventWait is the most that wait_sec may be.
const MaxEventWait = 60

// AdminEvent is an Event in the stream of all owners.
type AdminEvent struct {
	ID        string         `json:"id" doc:"The same as webhook-id"`
	Cursor    string         `json:"cursor" doc:"Ask for what comes after it"`
	Type      string         `json:"type"`
	OwnerID   string         `json:"owner_id"`
	Timestamp time.Time      `json:"timestamp" doc:"When it happened. The order is that of the cursors"`
	Data      AdminEventData `json:"data"`
}

// AdminEventData is EventData with what webhooks don't get.
type AdminEventData struct {
	EventData
	KeyID      string         `json:"key_id,omitempty" doc:"The API key that made the sandbox"`
	Actor      string         `json:"actor,omitempty" doc:"X-Safepit-Actor of the request that did it, when it came through the admin address"`
	Access     *AccessRequest `json:"access_request,omitempty" doc:"In access_request.*"`
	Reconciled bool           `json:"reconciled,omitempty" doc:"The node did it and could not tell: this is the state it has now, not all that it went through"`
}

// EventPage is the answer of GET /admin/v1/events.
type EventPage struct {
	Events []AdminEvent `json:"events" doc:"The oldest first"`
	Cursor string       `json:"cursor" doc:"Send it as after with the next request, also when there are no events"`
	More   bool         `json:"more" doc:"There are more already: ask again at once"`
}
