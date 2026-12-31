package gateway

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// The leases of a sandbox live on its node, which is what pauses it. The
// gateway checks a request and passes it on.

// handlePutLease is PUT /v1/sandboxes/{id}/leases/{lease}: it makes a lease or
// renews it.
func (s *Server) handlePutLease(w http.ResponseWriter, r *http.Request) {
	var req proto.LeaseRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	var lease proto.Lease
	if err := s.onLease(r, req.TTLSec, req, &lease); err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, lease)
}

// handleDeleteLease is DELETE /v1/sandboxes/{id}/leases/{lease}, also for one
// that has ended.
func (s *Server) handleDeleteLease(w http.ResponseWriter, r *http.Request) {
	if err := s.onLease(r, proto.MinLeaseSec, nil, nil); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) onLease(r *http.Request, ttlSec int, in, out any) error {
	id := r.PathValue("lease") // decoded: only a checked one may enter the node's path
	if err := proto.CheckLease(id, ttlSec); err != nil {
		return &apiError{code: http.StatusBadRequest, msg: err.Error()}
	}
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		return err
	}
	if in != nil { // a new lease wakes it
		if err := s.awake(r.Context(), callerOf(r).own, nc, sb); err != nil {
			return err
		}
	}
	return olderNode(nc.do(r.Context(), r.Method, "/internal/v1/sandboxes/"+sb.ID+"/leases/"+id, in, out), nc, "keep leases")
}

// olderNode explains err when the node has no such route.
func olderNode(err error, nc *nodeConn, cannot string) error {
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusNotFound && strings.Contains(ae.msg, "page not found") {
		return &apiError{code: http.StatusConflict, msg: "node " + nc.id + " is older than this server and can't " + cannot + ": upgrade it"}
	}
	return err
}
