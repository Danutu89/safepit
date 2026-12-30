package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/templates"
)

// Templates that an operator adds, over the admin API and with sp template add.
// Here they are names and sizes. Their files get to the nodes with sp template
// add or pull, and every create looks the template up: neither needs a restart.

func (s *Server) templateRoutes() {
	m := s.admin
	m.HandleFunc("GET /admin/v1/templates", s.handleListTemplates) // discover.go
	m.HandleFunc("POST /admin/v1/templates", s.handleAdminAddTemplate)
	m.HandleFunc("DELETE /admin/v1/templates/{template}", s.handleAdminRemoveTemplate)
}

// builtInTemplates are the ones beside base that seedTemplates adds at every start.
var builtInTemplates = []store.Template{codingAgentTemplate, desktopTemplate, dockerTemplate, naviTemplate, runnerTemplate, t3osTemplate}

func isBuiltIn(id string) bool {
	return id == "base" || slices.ContainsFunc(builtInTemplates, func(t store.Template) bool { return t.ID == id })
}

// CheckOwnTemplate refuses the name of a template of Safepit itself.
func CheckOwnTemplate(id string) error {
	if isBuiltIn(id) {
		return builtInErr(id)
	}
	return nil
}

func builtInErr(id string) error {
	return &apiError{code: http.StatusConflict, kind: proto.CodeTemplateBuiltIn,
		msg: fmt.Sprintf("%s is a template of Safepit itself: it can't be added or removed, and sp template pull installs its files", id)}
}

func checkTemplateName(id string) error {
	if !templates.ValidName(id) {
		return badBody("the id of a template must be %s", templates.NameRule)
	}
	return nil
}

// newTemplate is the row that req asks for.
func newTemplate(req proto.CreateTemplateRequest) (store.Template, error) {
	if err := checkTemplateName(req.ID); err != nil {
		return store.Template{}, err
	}
	if isBuiltIn(req.ID) {
		return store.Template{}, builtInErr(req.ID)
	}
	if err := checkSize(given(req.VCPUs), given(req.MemoryMiB), given(req.DiskMiB)); err != nil {
		return store.Template{}, err
	}
	odd := func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }
	if !storableText(req.Description) || utf8.RuneCountInString(req.Description) > proto.MaxTemplateDescription || strings.ContainsFunc(req.Description, odd) {
		return store.Template{}, badBody("description must be at most %d characters on one line", proto.MaxTemplateDescription)
	}
	return store.Template{ID: req.ID, Name: req.ID, Description: req.Description, VCPUs: cmp.Or(req.VCPUs, proto.DefaultVCPUs),
		MemoryMiB: cmp.Or(req.MemoryMiB, proto.DefaultMemoryMiB), DiskMiB: cmp.Or(req.DiskMiB, proto.DefaultDiskMiB)}, nil
}

func templateExists(id string) error {
	return &apiError{code: http.StatusConflict, msg: fmt.Sprintf("there is a template %s already; remove it first to change its size or description", id)}
}

// CheckNewTemplate returns the error that AddTemplate would, before the files of
// the template are installed. there reports that it is there already, just as req
// asks for it.
func CheckNewTemplate(ctx context.Context, st store.Store, req proto.CreateTemplateRequest) (there bool, err error) {
	t, err := newTemplate(req)
	if err != nil {
		return false, err
	}
	old, err := st.GetTemplate(ctx, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t.CreatedAt = old.CreatedAt
	if old != t {
		return false, templateExists(t.ID)
	}
	return true, nil
}

// AddTemplate makes the row of a template, for the admin API and for sp template
// add.
func AddTemplate(ctx context.Context, st store.Store, req proto.CreateTemplateRequest) (store.Template, error) {
	t, err := newTemplate(req)
	if err != nil {
		return t, err
	}
	if err = st.CreateTemplate(ctx, t); errors.Is(err, store.ErrConflict) {
		err = templateExists(t.ID)
	}
	return t, err
}

// RemoveTemplate deletes the row of a template that nothing needs, for the admin
// API and for sp template rm. store.ErrNotFound: there is none, and nothing needs
// it either.
func RemoveTemplate(ctx context.Context, st store.Store, id string) error {
	if err := checkTemplateName(id); err != nil {
		return err
	}
	if isBuiltIn(id) {
		return builtInErr(id)
	}
	err := st.DeleteTemplate(ctx, id)
	var use *store.TemplateInUseError
	if errors.As(err, &use) {
		return &apiError{code: http.StatusConflict, kind: proto.CodeTemplateInUse, msg: use.Error()}
	}
	return err
}

func (s *Server) handleAdminAddTemplate(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateTemplateRequest
	err := decodeBody(r, &req)
	var t store.Template
	if err == nil {
		t, err = AddTemplate(r.Context(), s.cfg.Store, req)
	}
	if err != nil {
		s.writeErr(w, r, s.ownErr(err))
		return
	}
	info := []proto.TemplateInfo{s.templateInfo(t)}
	s.markInstalled(r.Context(), info)
	writeJSON(w, http.StatusCreated, info[0])
}

func (s *Server) handleAdminRemoveTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("template")
	var err error
	if id == s.cfg.DefaultTemplate {
		err = &apiError{code: http.StatusConflict, kind: proto.CodeTemplateInUse, msg: "the template is the default one of this server"}
	} else {
		err = RemoveTemplate(r.Context(), s.cfg.Store, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		err = &apiError{code: http.StatusNotFound, msg: "no such template"}
	}
	if err != nil {
		s.writeErr(w, r, s.ownErr(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
