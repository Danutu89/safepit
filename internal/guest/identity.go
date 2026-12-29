package guest

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A VM started for a template snapshot belongs to nobody. Its agent is locked:
// it runs no command, opens no file and forwards no preview. Every sandbox made
// from the snapshot starts as an exact copy of that VM, random generator
// included, and stays locked until the node gives it an identity of its own
// (POST /v1/identity). That works once: nothing can give a sandbox in use
// another identity.
//
// What a template hook started (template_hooks.go) is in every copy too, and goes
// on from the moment that the VM is resumed.

const (
	// minIdentityEntropy is what the kernel's generator needs to be unlike that
	// of every other copy.
	minIdentityEntropy = 32
	// maxIdentityBody has room for an environment and a CA.
	maxIdentityBody = maxJSONBody + 4*maxCACert
)

// lockable lets a request through only once the sandbox has an identity.
func (s *Server) lockable(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.locked.Load() {
			writeErr(w, http.StatusServiceUnavailable, "the sandbox has no identity yet")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// handleTemplatePrepare readies a locked VM for its snapshot.
func (s *Server) handleTemplatePrepare(w http.ResponseWriter, r *http.Request) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if !s.locked.Load() || s.identified {
		writeErr(w, http.StatusConflict, "this is not a template")
		return
	}
	if err := s.runTemplateHooks(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.cfg.System {
		if err := prepareTemplate(r.Context()); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	var req proto.IdentityRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxIdentityBody)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	if !validHostname(req.Hostname) {
		writeErr(w, http.StatusBadRequest, "bad hostname")
		return
	}
	if req.UnixNano <= 0 {
		writeErr(w, http.StatusBadRequest, "unix_nano must be positive")
		return
	}
	if n := len(req.Entropy); n < minIdentityEntropy || n > maxSyncEntropy {
		writeErr(w, http.StatusBadRequest, "entropy: want 32 to 512 bytes")
		return
	}
	if err := checkEnv(req.Env); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if !s.locked.Load() || s.identified {
		writeErr(w, http.StatusConflict, "the sandbox already has an identity")
		return
	}
	// Even when a step below fails: a sandbox with half an identity stays locked.
	s.identified = true
	if s.cfg.System {
		if _, err := applySystemSync(proto.SyncRequest{UnixNano: req.UnixNano, Entropy: req.Entropy}); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := setHostname(req.Hostname); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.mergeEnv(req.Env)
	if len(req.CA) > 0 {
		if code, err := s.installCA(req.CA); err != nil {
			writeErr(w, code, err.Error())
			return
		}
	}
	s.started.Store(time.Now())
	s.touch()
	s.locked.Store(false)
	if !req.HoldStart {
		s.startHooks(s.snapshotEnv())
	}
	w.WriteHeader(http.StatusNoContent)
}

func validHostname(h string) bool {
	if h == "" || len(h) > 64 || h[0] == '-' {
		return false
	}
	for _, c := range h {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
			return false
		}
	}
	return true
}
