package gateway

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The gateway knows the names and sizes of the templates, but their files are
// on the nodes, and a node may have only some of them.

// installedTimeout bounds the question to the nodes: who asks for the templates
// waits for it.
const installedTimeout = 2 * time.Second

// markInstalled sets Installed where the nodes that can start sandboxes say
// enough: true when one has the template, false when all of them answered and
// none has it. An older node, and one that needs no files for a template (the
// local runtime), doesn't say. Those of owner count, and of nobody else: they
// could say what they like, and others would wait for them.
func (s *Server) markInstalled(ctx context.Context, owner string, list []proto.TemplateInfo) {
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "which templates are installed isn't known", "err", err)
		return
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool {
		return n.OwnerID != "" && n.OwnerID != owner || n.State != "ready" || time.Since(n.LastHeartbeat) > NodeTTL
	})
	ctx, cancel := context.WithTimeout(ctx, installedTimeout)
	defer cancel()
	has := make([][]string, len(nodes)) // nil for a node that didn't say
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nc, err := s.resolveNode(ctx, n.ID)
			if err != nil {
				return
			}
			var info struct {
				Templates []string `json:"templates"`
			}
			if nc.do(ctx, http.MethodGet, "/internal/v1/info", nil, &info) == nil {
				has[i] = info.Templates
			}
		}()
	}
	wg.Wait()
	all := len(nodes) > 0 && !slices.ContainsFunc(has, func(names []string) bool { return names == nil })
	for i := range list {
		found := slices.ContainsFunc(has, func(names []string) bool { return slices.Contains(names, list[i].ID) })
		if found || all {
			list[i].Installed = &found
		}
	}
}

// notInstalled reports whether t can't be started on any node.
func notInstalled(t proto.TemplateInfo) bool { return t.Installed != nil && !*t.Installed }

// templatesHint is what a tool adds to an error about a template: those that
// there are, but for the ones that no node has.
func (s *Server) templatesHint(ctx context.Context, owner string) string {
	list, err := s.templateList(ctx, owner)
	if err != nil {
		return ""
	}
	var names []string
	for _, t := range list {
		if notInstalled(t) {
			continue
		}
		name := oneLine(t.ID)
		if t.Default {
			name += " (default)"
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "; no template is installed on this server"
	}
	return "; there are: " + strings.Join(names, ", ")
}
