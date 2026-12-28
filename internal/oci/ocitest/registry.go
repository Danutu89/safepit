// Package ocitest has a registry on this machine, for tests.
package ocitest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Image serves an image with these files, and environment, and returns what to
// pull.
func Image(t testing.TB, env []string, files map[string]string) (ref string) {
	t.Helper()
	docs := map[string][]byte{}
	add := func(kind string, b []byte) map[string]any {
		h := sha256.Sum256(b)
		digest := "sha256:" + hex.EncodeToString(h[:])
		docs[kind+digest] = b
		return map[string]any{"digest": digest, "size": len(b)}
	}
	doc := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(files[name]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	config := doc(map[string]any{"os": "linux", "architecture": runtime.GOARCH, "config": map[string]any{"Env": env}})
	docs["manifests/1"] = doc(map[string]any{"schemaVersion": 2,
		"config": add("blobs/", config), "layers": []any{add("blobs/", layer.Bytes())}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, _ := strings.CutPrefix(r.URL.Path, "/v2/test/image/")
		b, ok := docs[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/test/image:1"
}
