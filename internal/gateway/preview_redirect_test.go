package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// The redirect that drops ?safepit_token= stays on the preview host, whatever the
// path looks like to a browser.
func TestPreviewTokenRedirectStaysOnHost(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	sb, err := st.GetSandbox(t.Context(), "sb1")
	if err != nil {
		t.Fatal(err)
	}
	sb.PreviewAuth = "token"
	if err := st.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	const host = "8080-sb1.safepit.test.local"
	for path, want := range map[string]string{
		"/app?x=1":              "/app?x=1",
		"//evil.example/a":      "/evil.example/a",
		"///evil.example/a?x=1": "/evil.example/a?x=1",
		"/%5Cevil.example/a":    "/%5Cevil.example/a",
	} {
		u, err := url.Parse("http://" + host + path)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("safepit_token", s.previewToken("sb1", 8080, s.keyID("a")))
		u.RawQuery = q.Encode()
		req := httptest.NewRequest("GET", u.String(), nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != want {
			t.Errorf("%s: %d Location %q, want %q", path, rec.Code, loc, want)
		}
	}
}
