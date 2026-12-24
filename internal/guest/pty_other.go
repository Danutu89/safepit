//go:build !linux && !darwin

package guest

import "net/http"

func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotImplemented, "no terminals on this system")
}
