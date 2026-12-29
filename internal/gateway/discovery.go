package gateway

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/version"
)

// CheckLoginURL checks --login-url: an issuer of RFC 8414.
func CheckLoginURL(raw string) error {
	if raw == "" {
		return nil
	}
	err := proto.CheckLoginURL(raw)
	if u, perr := url.Parse(raw); err == nil && perr == nil && (u.RawQuery != "" || u.ForceQuery || u.Fragment != "") {
		err = fmt.Errorf("it must not have a query or a fragment")
	}
	if err != nil {
		return fmt.Errorf("--login-url: %w", err)
	}
	return nil
}

// handleDiscovery tells `sp login` where a person can log in. Whoever asks has
// no key yet.
func (s *Server) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	out := proto.Discovery{Version: version.Version}
	if s.cfg.LoginURL != "" {
		out.Login = &proto.LoginInfo{Issuer: s.cfg.LoginURL}
	}
	writeJSON(w, http.StatusOK, out)
}
