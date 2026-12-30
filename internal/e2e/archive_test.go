package e2e

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Archives go the way of the other requests for files: with the key of the
// owner, to a sandbox that wakes for them and isn't idle after them.
func TestArchives(t *testing.T) {
	a := startSlowWake(t, 200*time.Millisecond, 0)
	var sb proto.Sandbox
	if code := a.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	c, err := client.New(client.Config{BaseURL: a.base, APIKey: a.key})
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := client.New(client.Config{BaseURL: a.base, APIKey: "sp_" + "0123456789abcdef0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"/w/a b", "/w/d/é", "/w/empty"}
	var body bytes.Buffer
	tw := tar.NewWriter(&body)
	for _, name := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Size: int64(len(name))})
		io.WriteString(tw, name)
	}
	tw.Close()
	for what, do := range map[string]func(*client.Client) error{
		"write": func(c *client.Client) error { return c.WriteArchive(t.Context(), sb.ID, body.Bytes(), len(files)) },
		"read": func(c *client.Client) error {
			r, err := c.ReadArchive(t.Context(), sb.ID, files)
			if err == nil {
				err = r.Close()
			}
			return err
		},
	} {
		if ae := (*client.APIError)(nil); !errors.As(do(stranger), &ae) || ae.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s by a stranger: %v", what, ae)
		}
	}
	asleep := func() time.Time {
		t.Helper()
		waitFor(t, 20*time.Second, "the sandbox asleep", func() bool {
			var got proto.Sandbox
			return a.do("GET", "/v1/sandboxes/"+sb.ID, nil, &got) == http.StatusOK && got.State == proto.StatePaused
		})
		return time.Now()
	}
	active := func(what string, since time.Time) {
		t.Helper()
		st, err := a.sandbox(sb.ID).Status(t.Context())
		if err != nil || st.LastActivity.Before(since) {
			t.Errorf("%s isn't activity: %v, %v", what, st.LastActivity, err)
		}
	}
	since := asleep()
	if err := c.WriteArchive(t.Context(), sb.ID, body.Bytes(), len(files)); err != nil {
		t.Fatal(err)
	}
	active("a write", since)
	since = asleep()
	r, err := c.ReadArchive(t.Context(), sb.ID, append(slices.Clone(files), "/w/none", files[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var got []string
	for tr := tar.NewReader(r); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(tr); err != nil || string(b) != h.Name || h.Mode != 0o640 {
			t.Errorf("%q: %q, mode %o, %v", h.Name, b, h.Mode, err)
		}
		got = append(got, h.Name)
	}
	if !slices.Equal(got, files) {
		t.Errorf("got %q", got)
	}
	active("a read", since)
	tree, err := c.ListTree(t.Context(), sb.ID, "/w")
	if err != nil || len(tree) != 3 || !slices.ContainsFunc(tree, func(e proto.TreeEntry) bool { return e.Name == "d" && len(e.Entries) == 1 }) {
		t.Errorf("%+v, %v", tree, err)
	}
}

// Reading an archive ends when the owner is suspended, like reading a file.
func TestSuspendedOwnerReadsNoArchive(t *testing.T) {
	h := startHA(t, haOpts{})
	id := createSandbox(t, h.apiA)
	if err := h.apiA.sandbox(id).WriteFile(h.ctx, "/f", make([]byte, proto.ArchiveFileSize)); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(client.Config{BaseURL: h.apiA.base, APIKey: h.apiA.key})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.ReadArchive(h.ctx, id, slices.Repeat([]string{"/f"}, 20_000)) // 5 GB
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := h.a.Store.(store.OwnerStore).SuspendOwner(h.ctx, "o1", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	// The gateway looks for suspended owners every second or two, and a fast
	// machine sends all of it before that: read it slowly.
	n, buf := 0, make([]byte, 32<<10)
	for end := time.Now().Add(20 * time.Second); err == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it still comes, after %d bytes", n)
		}
		var got int
		got, err = r.Read(buf)
		n += got
	}
	if err == io.EOF {
		t.Errorf("all %d bytes came", n)
	}
}
