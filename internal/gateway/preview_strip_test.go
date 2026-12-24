package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// The preview token opens the preview to whoever holds it, so the app inside
// the sandbox must not receive it. The app's own cookies and query pass as
// they are.
func TestPreviewTokenDoesNotReachTheApp(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	type seen struct {
		cookies []string
		query   string
	}
	got := make(chan seen, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Header["Cookie"], r.URL.RawQuery}
	}))
	s.addSandbox("sb1", "a")
	tok := s.previewToken("sb1", 8080, s.keyID("a"))
	ours := previewCookieName + "=" + tok

	for _, tc := range []struct {
		name, auth, query string
		cookies, want     []string
		wantQuery         string
	}{
		{"only ours", "token", "", []string{ours}, nil, ""},
		{"among the app's", "token", "", []string{`a=1; ` + ours + `; b="x y"; safepit_preview2=k`}, []string{`a=1; b="x y"; safepit_preview2=k`}, ""},
		{"twice", "token", "", []string{ours + "; a=1; " + ours}, []string{"a=1"}, ""},
		{"two headers", "token", "", []string{"a=1", ours}, []string{"a=1"}, ""},
		{"in the query too", "token", "b=2&safepit_token=&safepit_token=" + tok + "&a=%20;x", []string{ours}, nil, "b=2&a=%20;x"},
		{"escaped name in the query", "token", "b=2&s%61fepit_token=&safepit%5Ftoken=" + tok + "&a=%20;x", []string{ours}, nil, "b=2&a=%20;x"},
		{"public preview", "public", "safepit_token=app", []string{"safepit_preview=app"}, []string{"safepit_preview=app"}, "safepit_token=app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb, err := st.GetSandbox(t.Context(), "sb1")
			if err != nil {
				t.Fatal(err)
			}
			sb.PreviewAuth = tc.auth
			if err := st.UpdateSandbox(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("GET", "http://8080-sb1.safepit.test.local/x?"+tc.query, nil)
			req.Header["Cookie"] = tc.cookies
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			g := <-got
			if len(g.cookies) != len(tc.want) || len(tc.want) == 1 && g.cookies[0] != tc.want[0] {
				t.Errorf("the app got cookies %q, want %q", g.cookies, tc.want)
			}
			if g.query != tc.wantQuery {
				t.Errorf("the app got query %q, want %q", g.query, tc.wantQuery)
			}
		})
	}
}
