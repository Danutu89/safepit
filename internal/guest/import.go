package guest

import (
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// handleImport unpacks a tar over the sandbox's files, with owners, times and
// extended attributes: what a rebuild keeps. A file that is there already is
// replaced. Only the node calls it.
func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	c, _, err := s.buildCmd(r.Context(), proto.ExecRequest{Cwd: "/", Cmd: []string{
		"tar", "--extract", "--file=-", "--preserve-permissions", "--numeric-owner",
		"--acls", "--xattrs", "--xattrs-include=*",
	}})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var out limitedBuffer
	out.max = 4 << 10
	c.Stdin, c.Stdout, c.Stderr = r.Body, &out, &out
	if err := s.run(r.Context(), c); err != nil {
		msg := out.buf.String()
		if msg == "" {
			msg = err.Error()
		}
		writeErr(w, http.StatusUnprocessableEntity, msg)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
