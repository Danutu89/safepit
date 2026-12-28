package gateway

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

//go:embed llms.txt
var llmsText string

// llmsFresh is how long the templates of /llms.txt are kept: nobody needs a key
// for it, so its readers must not be able to keep the store busy.
const llmsFresh = 5 * time.Second

type llmsPage struct {
	mu   sync.Mutex
	text string
	at   time.Time
}

// handleLLMs serves what an agent has to know about this server, with the
// templates it has now. It is open to all: it has no names but those of templates.
func (s *Server) handleLLMs(w http.ResponseWriter, r *http.Request) {
	text, err := s.llms.get(r.Context(), s)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	fmt.Fprint(w, text)
}

func (p *llmsPage) get(ctx context.Context, s *Server) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.text == "" || time.Since(p.at) >= llmsFresh {
		// Not with the reader's context: others wait for the same answer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		list, err := s.cfg.Store.ListTemplates(ctx)
		if err != nil {
			return "", err
		}
		p.text, p.at = s.llmsFor(list), time.Now()
	}
	return p.text, nil
}

func (s *Server) llmsFor(list []store.Template) string {
	slices.SortFunc(list, func(a, b store.Template) int { return cmp.Compare(a.ID, b.ID) })
	var lines []string
	for _, t := range list {
		line := fmt.Sprintf("- `%s`: %d vCPU, %d MiB of memory", oneLine(t.ID), cmp.Or(t.VCPUs, proto.DefaultVCPUs), cmp.Or(t.MemoryMiB, proto.DefaultMemoryMiB))
		if d := templateDiskMiB[t.ID]; d > 0 {
			line += fmt.Sprintf(", %d MiB of disk", d)
		}
		if t.ID == s.cfg.DefaultTemplate {
			line += " (default)"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		lines = []string{"None."}
	}
	return strings.NewReplacer(
		"{{URL}}", cmp.Or(strings.TrimSuffix(s.cfg.PublicURL, "/"), "the one of this page"),
		"{{TEMPLATES}}", strings.Join(lines, "\n"),
	).Replace(llmsText)
}

// oneLine keeps a name from adding lines, or ending its quotes, in the page.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '`' {
			return -1
		}
		return r
	}, s)
}
