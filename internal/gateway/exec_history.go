package gateway

import (
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// The history of a sandbox is on its node, which reads along with every exec.
// Asking for it wakes nothing and isn't activity.

// handleExecHistory is GET /v1/sandboxes/{id}/history.
func (s *Server) handleExecHistory(w http.ResponseWriter, r *http.Request) {
	list := []proto.ExecRecord{}
	s.onHistory(w, r, "", &list)
}

// handleExecOutput is GET /v1/sandboxes/{id}/history/{exec}/output.
func (s *Server) handleExecOutput(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("exec") // decoded: only a checked one may enter the node's path
	if !proto.ValidExecID(id) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad exec id"})
		return
	}
	s.onHistory(w, r, "/"+id+"/output", &proto.ExecOutput{})
}

func (s *Server) onHistory(w http.ResponseWriter, r *http.Request, path string, out any) {
	sb, nc, err := s.loadSandbox(r)
	if err == nil {
		err = olderNode(nc.do(r.Context(), http.MethodGet, "/internal/v1/sandboxes/"+sb.ID+"/history"+path, nil, out), nc, "keep a history")
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
