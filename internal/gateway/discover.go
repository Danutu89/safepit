package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// What an agent asks before it starts: which templates there are, what its key
// may do, and which routes the API has (openapi.go).

func (s *Server) discoverRoutes() {
	m := s.mux
	m.HandleFunc("GET /openapi.json", s.handleOpenAPI()) // like /llms.txt, without a key
	m.Handle("GET /v1/templates", s.authed(s.handleListTemplates))
	m.Handle("GET /v1/me", s.authed(s.handleMe))
	m.HandleFunc("/v1", s.handleNoRoute)
	m.HandleFunc(noRoute, s.handleNoRoute)
}

// templateDescriptions are of the templates that seedTemplates adds.
var templateDescriptions = map[string]string{
	"base":                 "Minimal Debian 12 with curl, git and bash.",
	codingAgentTemplate.ID: "claude, codex, gemini, opencode, agy, Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH.",
	desktopTemplate.ID:     "Ubuntu 24.04 with a desktop to see and use: Chrome, VS Code, Docker, Postgres, Redis, coding agents.",
	dockerTemplate.ID:      "Docker Engine, Buildx and Compose. Firecracker only.",
	runnerTemplate.ID:      "One job of GitHub Actions: its runner on Ubuntu 24.04 with Docker, Node 24 and Python 3. Firecracker only.",
	naviTemplate.ID:        "A Navi runner with coding agents, Docker, Chrome, Node, Python, Go, Bun, Postgres, Redis.",
	t3osTemplate.ID:        "Ubuntu 26.04 with a desktop to see and use: Chrome, claude, codex, opencode, Node, Python, Go, Rust.",
}

// templateList is what a create can start from, in the order of the names, with
// the size that a sandbox gets when it asks for none, and whether a node has it.
func (s *Server) templateList(ctx context.Context) ([]proto.TemplateInfo, error) {
	list, err := s.cfg.Store.ListTemplates(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	out := make([]proto.TemplateInfo, 0, len(list))
	for _, t := range list {
		out = append(out, s.templateInfo(t))
	}
	slices.SortFunc(out, func(a, b proto.TemplateInfo) int { return cmp.Compare(a.ID, b.ID) })
	s.markInstalled(ctx, out)
	return out, nil
}

func (s *Server) templateInfo(t store.Template) proto.TemplateInfo {
	return proto.TemplateInfo{
		ID: t.ID, Description: cmp.Or(t.Description, templateDescriptions[t.ID]), Default: t.ID == s.cfg.DefaultTemplate,
		VCPUs: cmp.Or(t.VCPUs, proto.DefaultVCPUs), MemoryMiB: cmp.Or(t.MemoryMiB, proto.DefaultMemoryMiB),
		DiskMiB: templateDisk(t),
	}
}

// templateDisk is the disk of a sandbox of t that asks for none.
func templateDisk(t store.Template) int {
	return cmp.Or(t.DiskMiB, templateDiskMiB[t.ID], proto.DefaultDiskMiB)
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	list, err := s.templateList(r.Context())
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// me is the key of c and what it may do, without anything that is secret.
func (s *Server) me(ctx context.Context, c caller) (proto.Me, error) {
	var k store.APIKey
	var err error
	if c.admin == "" {
		k, err = s.cfg.Store.GetAPIKey(ctx, c.keyID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return proto.Me{}, &apiError{code: http.StatusUnauthorized, msg: "invalid API key"}
	}
	var list []store.Sandbox
	if err == nil {
		list, err = s.listSandboxes(ctx, c)
	}
	if err != nil {
		return proto.Me{}, s.storeErr(err)
	}
	own, err := s.meOwner(ctx, c)
	if err != nil {
		return proto.Me{}, s.storeErr(err)
	}
	me := proto.Me{Owner: own, OwnerID: c.owner, KeyID: c.keyID, KeyName: k.Name, Version: version.Version}
	for _, sb := range list {
		if sb.State != proto.StateLost { // as the quotas count
			me.Sandboxes++
		}
	}
	if c.policy != nil {
		limits := *c.policy
		if limits.Egress != nil {
			egress := *limits.Egress
			egress.Credentials = nil // checkKeyPolicy refuses them, too
			egress.AllowDomains = append([]string{}, egress.AllowDomains...)
			limits.Egress = &egress
		}
		me.Limits = &limits
	}
	return me, nil
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	me, err := s.me(r.Context(), callerOf(r))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, me)
}

// ---- what is not there ----

// noRoute takes what no other pattern of the public API does.
const noRoute = "/v1/"

// handleNoRoute answers a wrong path or method below /v1 as the API answers,
// where the mux would do it in plain text.
func (s *Server) handleNoRoute(w http.ResponseWriter, r *http.Request) {
	s.noRouteIn(s.mux, w, r)
}

func (s *Server) noRouteIn(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	var allow []string
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		_, pattern := mux.Handler(&http.Request{Method: method, URL: r.URL, Host: r.Host})
		if strings.Contains(pattern, " ") { // it names a method, so it isn't one of ours
			allow = append(allow, method)
		}
	}
	if len(allow) == 0 {
		s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "the API has no such path; GET /openapi.json lists them all"})
		return
	}
	methods := strings.Join(allow, ", ")
	w.Header().Set("Allow", methods)
	s.writeErr(w, r, &apiError{code: http.StatusMethodNotAllowed, kind: "method_not_allowed", msg: "this path takes " + methods + "; see GET /openapi.json"})
}
