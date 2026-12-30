package proto

// IngressRequest asks for a Unix socket on the node that leads to a port of the
// sandbox, for a reverse proxy on the same machine.
type IngressRequest struct {
	Port int `json:"port"`
}

// Ingress is the socket of a sandbox made with IngressRequest. Its path stays
// the same as long as the sandbox lives.
type Ingress struct {
	Port   int    `json:"port"`
	Socket string `json:"socket" doc:"Its path on the node"`
}
