package snapshot

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// allSpaces reads every page.
func allSpaces(t *testing.T, s *S3) (ids []string, pages int) {
	t.Helper()
	for after := ""; ; {
		some, next, err := s.Spaces(t.Context(), after)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, some...)
		if pages++; next == "" {
			return ids, pages
		}
		after = next
	}
}

func putAll(t *testing.T, s *S3, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := s.Put(t.Context(), k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
}

// Only what is under sandboxes/ is there, each sandbox once, and only of this prefix
// of the bucket.
func TestSpaces(t *testing.T) {
	f := newFakeS3(t)
	s := NewS3(testS3Config(f, t.TempDir()))
	if ids, _ := allSpaces(t, s); len(ids) != 0 {
		t.Fatalf("an empty bucket has %v", ids)
	}
	putAll(t, s, "sandboxes/s1/hibernate/manifest.json", "sandboxes/s1/packs/1", "sandboxes/s1/packs/2", "sandboxes/s1/sleep/5-x",
		"sandboxes/s10/fork/manifest.json", "sandboxes/s1-b/mem.hot", "sandboxes/stray", "snapshots/n1/manifest.json", "templates/t1/x", "bases/b1/x")
	other := testS3Config(f, t.TempDir())
	other.Prefix = "snap2"
	putAll(t, NewS3(other), "sandboxes/foreign/x")
	want := []string{"s1", "s1-b", "s10"}
	for _, size := range []int{0, 1, 2} {
		f.mu.Lock()
		f.listPageSize = size
		f.mu.Unlock()
		ids, pages := allSpaces(t, s)
		slices.Sort(ids)
		if !slices.Equal(ids, want) || size == 1 && pages < 3 {
			t.Errorf("%d to a page: %v in %d pages, want %v", size, ids, pages, want)
		}
	}
}

// An answer that is not about sandboxes/, or that has no way on, is an error: what
// is listed gets deleted.
func TestSpacesOfABadBucket(t *testing.T) {
	type prefix struct {
		Prefix string `xml:"Prefix"`
	}
	type content struct {
		Key string `xml:"Key"`
	}
	type page struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
		Contents              []content `xml:"Contents"`
		CommonPrefixes        []prefix  `xml:"CommonPrefixes"`
	}
	for name, tc := range map[string]struct {
		page  page
		after string
		want  []string // nil = an error
	}{
		"no delimiter":     {page: page{Contents: []content{{"sandboxes/s1/a"}, {"sandboxes/s1/b"}, {"sandboxes/s2/a"}}}, want: []string{"s1", "s2"}},
		"another prefix":   {page: page{CommonPrefixes: []prefix{{"sandboxes/s1/"}, {"snapshots/n1/"}}}},
		"another object":   {page: page{Contents: []content{{"bases/b1"}}}},
		"no token":         {page: page{IsTruncated: true, CommonPrefixes: []prefix{{"sandboxes/s1/"}}}},
		"the same token":   {page: page{IsTruncated: true, NextContinuationToken: "t1"}, after: "t1"},
		"an empty id":      {page: page{CommonPrefixes: []prefix{{"sandboxes//"}, {"sandboxes/s1/"}}}, want: []string{"s1"}},
		"a token, no more": {page: page{NextContinuationToken: "t1", CommonPrefixes: []prefix{{"sandboxes/s1/"}}}, want: []string{"s1"}},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { xml.NewEncoder(w).Encode(tc.page) }))
			defer srv.Close()
			s := NewS3(S3Config{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", CacheDir: t.TempDir()})
			ids, next, err := s.Spaces(t.Context(), tc.after)
			if (err != nil) != (tc.want == nil) || !slices.Equal(ids, tc.want) || next != "" {
				t.Errorf("%v, %q, %v, want %v", ids, next, err, tc.want)
			}
		})
	}
}

// More sandboxes than a page of the endpoint has.
func TestEndpointSpaces(t *testing.T) {
	s := endpointStore(t, 0)()
	putAll(t, s, "templates/t1/x")
	var want []string
	for i := range 1005 {
		id := "s" + strconv.Itoa(10000+i)
		want = append(want, id)
	}
	if err := s.eachKey(t.Context(), want, func(ctx context.Context, id string) error {
		_, err := s.Put(ctx, "sandboxes/"+id+"/hibernate/manifest.json", strings.NewReader("x"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	putAll(t, s, "sandboxes/s10000/packs/1")
	ids, pages := allSpaces(t, s)
	if slices.Sort(ids); !slices.Equal(slices.Compact(ids), want) || pages < 2 {
		t.Fatalf("%d sandboxes in %d pages, want %d", len(ids), pages, len(want))
	}
}
