package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// The previews of all sandboxes are one site to a browser, so it sends the
// cookie of one along with what a page of another asks for. Only pages of the
// same sandbox may use it.
func TestTokenPreviewTakesOnlyItsOwnPages(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	reached := false
	s.addNode(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	s.addSandbox("sb1", "a")
	cookie := previewCookieName + "=" + s.previewToken("sb1", 6080, s.keyID("a"))

	const host = "6080-sb1.safepit.test.local"
	for _, tc := range []struct {
		name, auth, cookie string
		header             http.Header
		want               int
	}{
		{"no origin", "token", cookie, nil, 200},
		{"itself", "token", cookie, http.Header{"Origin": {"https://" + host}}, 200},
		{"itself, on a port", "token", cookie, http.Header{"Origin": {"http://" + host + ":8080"}}, 200},
		{"another port of the sandbox", "token", cookie, http.Header{"Origin": {"https://3000-SB1.safepit.test.local"}}, 200},
		{"another sandbox", "token", cookie, http.Header{"Origin": {"https://6080-sb2.safepit.test.local"}}, 403},
		{"the gateway", "token", cookie, http.Header{"Origin": {"https://safepit.test.local"}}, 403},
		{"another site", "token", cookie, http.Header{"Origin": {"https://evil.example"}}, 403},
		{"a name that starts the same", "token", cookie, http.Header{"Origin": {"https://" + host + ".evil.example"}}, 403},
		{"not a web page", "token", cookie, http.Header{"Origin": {"ftp://" + host}}, 403},
		{"two origins", "token", cookie, http.Header{"Origin": {"https://" + host, "https://evil.example"}}, 403},
		{"hidden origin", "token", cookie, http.Header{"Origin": {"null"}}, 403},
		{"hidden origin, other site", "token", cookie, http.Header{"Origin": {"null"}, "Sec-Fetch-Site": {"same-site"}}, 403},
		{"hidden origin, own page", "token", cookie, http.Header{"Origin": {"null"}, "Sec-Fetch-Site": {"same-origin"}}, 200},
		{"another site without the cookie", "token", "", http.Header{"Origin": {"https://evil.example"}}, 401},
		{"public", "public", "", http.Header{"Origin": {"https://evil.example"}}, 200},
	} {
		for _, ws := range []bool{false, true} {
			sb, err := st.GetSandbox(t.Context(), "sb1")
			if err != nil {
				t.Fatal(err)
			}
			sb.PreviewAuth = tc.auth
			if err := st.UpdateSandbox(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("GET", "http://"+host+"/websockify", nil)
			for k, v := range tc.header {
				req.Header[k] = v
			}
			if tc.cookie != "" {
				req.Header.Set("Cookie", tc.cookie)
			}
			if ws {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			reached = false
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want || reached != (tc.want == 200) {
				t.Errorf("%s (websocket %v): %d %s, reached the sandbox: %v; want %d", tc.name, ws, rec.Code, rec.Body, reached, tc.want)
			}
		}
	}
}
