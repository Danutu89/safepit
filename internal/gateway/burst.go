package gateway

import (
	"fmt"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// checkBurst refuses CreateSandboxRequest.BurstVCPUs where the sandbox could not
// have a size with so many vCPUs: the limit of its owner is for both.
func checkBurst(c caller, req proto.CreateSandboxRequest) error {
	if req.BurstVCPUs == 0 {
		return nil
	}
	if req.BurstVCPUs < 0 || req.BurstVCPUs > proto.MaxVCPUs {
		return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("burst_vcpus must be from 1 to %d", proto.MaxVCPUs)}
	}
	return ownerErr(c.limits().CheckSize(req.BurstVCPUs, 0, 0))
}
