package proto

// CPUsRequest is the body of POST /v1/system/cpus: use this many of the VM's CPUs.
type CPUsRequest struct {
	VCPUs int `json:"vcpus"`
}

// CPUsStatus is its answer.
type CPUsStatus struct {
	Online  int `json:"online"`
	Present int `json:"present"`
}
