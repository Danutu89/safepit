package gateway

import (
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

// pageOf reads limit and cursor. A client that sends neither knows nothing of
// pages and gets everything (paged is false): a shorter list would look whole.
func pageOf(q url.Values) (page store.SandboxPage, paged bool, err error) {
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
		if page.After, err = parseCursor(v); err != nil {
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

// A cursor is a place in the list, not a secret: whoever makes one up still
// sees only their own sandboxes.
func cursorOf(sb store.Sandbox) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(sb.CreatedAt.UnixNano(), 10) + "." + sb.ID))
}

func parseCursor(v string) (store.SandboxCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return store.SandboxCursor{}, err
	}
	at, id, _ := strings.Cut(string(raw), ".")
	nano, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return store.SandboxCursor{}, err
	}
	if id == "" || !storableText(id) {
		return store.SandboxCursor{}, fmt.Errorf("no sandbox id")
	}
	return store.SandboxCursor{CreatedAt: time.Unix(0, nano).UTC(), ID: id}, nil
}

// sandboxPage returns a page of the sandboxes c may use, and the cursor of the
// next one, "" after the last.
func (s *Server) sandboxPage(ctx context.Context, c caller, page store.SandboxPage) (list []store.Sandbox, next string, err error) {
	page.OwnerID = c.owner
	if c.policy != nil { // see mayUse
		page.APIKeyID = c.keyID
	}
	limit := page.Limit
	page.Limit++ // is there another one?
	if list, err = s.cfg.Store.ListSandboxPage(ctx, page); err != nil {
		return nil, "", err
	}
	if len(list) > limit {
		list = list[:limit]
		next = cursorOf(list[limit-1])
	}
	return slices.DeleteFunc(list, func(sb store.Sandbox) bool { return !c.mayUse(sb) }), next, nil
}
