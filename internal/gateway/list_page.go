package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The size of a page of GET /v1/sandboxes, for a client that asks for pages.
const (
	defaultPage = 100
	maxPage     = 1000
)

// listPage is a page of the sandboxes, with those that wait from the one after
// queue on.
type listPage struct {
	store.SandboxPage
	queue int64
}

// pageOf reads limit and cursor. A client that sends neither knows nothing of
// pages and gets everything (paged is false): a shorter list would look whole.
func pageOf(q url.Values) (page listPage, paged bool, err error) {
	if page.Metadata, err = metaOf(q); err != nil {
		return page, false, err
	}
	if !q.Has("limit") && !q.Has("cursor") {
		return page, false, nil
	}
	page.Limit = defaultPage
	if v := q.Get("limit"); v != "" {
		if page.Limit, err = strconv.Atoi(v); err != nil || page.Limit < 1 || page.Limit > maxPage {
			return page, true, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("limit must be from 1 to %d", maxPage)}
		}
	}
	if v := q.Get("cursor"); v != "" {
		after, err := parseCursor(v)
		page.After, page.queue = after.SandboxCursor, after.queue
		if err != nil {
			return page, true, &apiError{code: http.StatusBadRequest, msg: "cursor must be the " + proto.HeaderNextCursor + " of an earlier answer"}
		}
	}
	return page, true, nil
}

// metaOf reads the meta=key=value of a list: a sandbox has to have them all.
func metaOf(q url.Values) (map[string]string, error) {
	want := map[string]string{}
	for _, kv := range q["meta"] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || !storableText(kv) {
			return nil, &apiError{code: http.StatusBadRequest, msg: "meta must be key=value"}
		}
		if old, twice := want[k]; twice && old != v {
			return nil, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("meta has two values for %q", k)}
		}
		want[k] = v
	}
	return want, nil
}

// listCursor is a place in the list, not a secret: whoever makes one up still
// sees only their own sandboxes. Those that wait to be started come after all
// the others, from the one after queue on: one that starts meanwhile is at the
// end of the others then, so it may come twice but is not left out.
type listCursor struct {
	store.SandboxCursor
	queue int64
}

func (c listCursor) String() string {
	at := "0"
	if !c.CreatedAt.IsZero() {
		at = strconv.FormatInt(c.CreatedAt.UnixNano(), 10)
	}
	text := at + "." + cmp.Or(c.ID, "-")
	if c.queue > 0 {
		text += "." + strconv.FormatInt(c.queue, 10)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(text))
}

func parseCursor(v string) (c listCursor, err error) {
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return c, err
	}
	at, id, _ := strings.Cut(string(raw), ".")
	nano, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return c, err
	}
	id, queue, waits := strings.Cut(id, ".")
	if waits {
		if c.queue, err = strconv.ParseInt(queue, 10, 64); err != nil || c.queue < 1 {
			return c, fmt.Errorf("no place in the queue")
		}
	}
	if id == "" || !storableText(id) {
		return c, fmt.Errorf("no sandbox id")
	}
	c.SandboxCursor = store.SandboxCursor{CreatedAt: time.Unix(0, nano).UTC(), ID: id}
	return c, nil
}

// listAll is listSandboxes with those that wait, at the end.
func (s *Server) listAll(ctx context.Context, c caller) ([]store.Sandbox, error) {
	queue, err := s.queuedOf(ctx, c) // first: one that starts in between is in the other list
	if err != nil {
		return nil, err
	}
	list, err := s.listSandboxes(ctx, c)
	if err != nil {
		return nil, err
	}
	return append(list, without(queue, list)...), nil
}

// without returns those of queue that are not in list.
func without(queue, list []store.Sandbox) []store.Sandbox {
	return slices.DeleteFunc(queue, func(w store.Sandbox) bool {
		return slices.ContainsFunc(list, func(sb store.Sandbox) bool { return sb.ID == w.ID })
	})
}

// sandboxPage returns a page of the sandboxes c may use, and the cursor of the
// next one, "" after the last.
func (s *Server) sandboxPage(ctx context.Context, c caller, page listPage) (list []store.Sandbox, next string, err error) {
	page.OwnerID = c.owner
	if c.policy != nil { // see mayUse
		page.APIKeyID = c.keyID
	}
	queue, err := s.queuedOf(ctx, c) // first, as in listAll
	if err != nil {
		return nil, "", err
	}
	limit := page.Limit
	page.Limit++ // is there another one?
	if list, err = s.cfg.Store.ListSandboxPage(ctx, page.SandboxPage); err != nil {
		return nil, "", err
	}
	after := listCursor{SandboxCursor: page.After, queue: page.queue}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	if len(list) > 0 {
		last := list[len(list)-1]
		after.SandboxCursor = store.SandboxCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if !more {
		for _, w := range without(queue, list) {
			if w.Queue.Seq <= page.queue || !w.HasMetadata(page.Metadata) {
				continue
			}
			if more = len(list) == limit; more {
				break
			}
			list, after.queue = append(list, w), w.Queue.Seq
		}
	}
	if more {
		next = after.String()
	}
	return slices.DeleteFunc(list, func(sb store.Sandbox) bool { return !c.mayUse(sb) }), next, nil
}
