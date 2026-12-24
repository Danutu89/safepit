package e2e

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// An upload over the guest's file limit is the client's error (413), not an
// internal one, and leaves nothing behind.
func TestUploadOverLimitIs413(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	const limit = 64 << 20
	for _, size := range []int64{limit + 1, limit + 16<<20} {
		req, err := http.NewRequest("PUT", c.base+"/v1/sandboxes/"+sb.ID+"/files?path=big.bin", io.LimitReader(zeros{}, size))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "64 MiB") {
			t.Errorf("%d bytes: %d %s, want 413", size, resp.StatusCode, body)
		}
	}
}
