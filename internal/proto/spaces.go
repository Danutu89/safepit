package proto

// Spaces is the answer to GET /internal/v1/spaces, for nodes with NodeFeatureSpaces:
// sandboxes that have something in the bucket of the node, whoever they belong to.
// DELETE /internal/v1/spaces/{id} deletes all that one of them has there.
type Spaces struct {
	SandboxIDs []string `json:"sandbox_ids"`
	// Next is for ?after= of the next page, "" on the last one.
	Next string `json:"next,omitempty"`
}
