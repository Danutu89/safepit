package snapshot

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxBulkDelete is how many keys S3 takes in one DeleteObjects.
const maxBulkDelete = 1000

// BulkDeleter is implemented by stores for which many keys at once cost less
// than one after another.
type BulkDeleter interface {
	// DeleteAll deletes the keys and returns why some are still there, by key.
	// One that fails does not keep the others.
	DeleteAll(ctx context.Context, keys []string) (failed map[string]error)
}

// DeleteAll implements BulkDeleter. The manifests go first: what is left of a
// snapshot after a crash must not pass for one that is whole.
func (s *S3) DeleteAll(ctx context.Context, keys []string) map[string]error {
	var manifests, others []string
	for _, k := range keys {
		if strings.HasSuffix(k, "/manifest.json") {
			manifests = append(manifests, k)
		} else {
			others = append(others, k)
		}
	}
	failed := map[string]error{}
	s.deleteKeys(ctx, manifests, failed)
	s.deleteKeys(ctx, others, failed)
	return failed
}

// deleteKeys deletes the keys in any order. A key that the bucket does not
// say it deleted gets a request of its own: some S3-compatible stores don't
// have DeleteObjects.
func (s *S3) deleteKeys(ctx context.Context, keys []string, failed map[string]error) {
	left := keys
	if len(keys) > 1 {
		left = nil
		for some := range slices.Chunk(keys, maxBulkDelete) {
			gone, _ := s.deleteObjects(ctx, some) // the requests below find out why
			for _, k := range some {
				if !gone[k] {
					left = append(left, k)
				}
			}
		}
	}
	var mu sync.Mutex
	tried := map[string]bool{}
	err := s.eachKey(ctx, left, func(ctx context.Context, key string) error {
		err := s.Delete(ctx, key)
		mu.Lock()
		defer mu.Unlock()
		if tried[key] = true; err != nil {
			failed[key] = err
		}
		return nil // on to the others
	})
	for _, k := range left {
		if !tried[k] {
			failed[k] = err
		}
	}
}

// deleteObjects sends one DeleteObjects and returns the keys that the bucket
// says are gone.
func (s *S3) deleteObjects(ctx context.Context, keys []string) (gone map[string]bool, err error) {
	type object struct {
		Key string `xml:"Key"`
	}
	req := struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Delete"`
		Objects []object `xml:"Object"`
	}{}
	byFull := make(map[string]string, len(keys))
	for _, k := range keys {
		full, err := s.fullKey(k)
		if err != nil {
			return nil, err
		}
		byFull[full] = k
		req.Objects = append(req.Objects, object{full})
	}
	body, err := xml.Marshal(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, k := range keys {
			s.dropCached(k)
		}
	}()
	if end, ok := ctx.Deadline(); ok {
		// A bucket that never answers this leaves time for the other way.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(end)/2)
		defer cancel()
	}
	sum := md5.Sum(body)
	resp, err := s.sendOnce(ctx, http.MethodPost, s.bucketURL(url.Values{"delete": {""}}), body,
		map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:]), "Content-Type": "application/xml"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, s3HTTPError("delete objects", resp)
	}
	var res struct {
		XMLName xml.Name `xml:"DeleteResult"`
		Deleted []object `xml:"Deleted"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&res); err != nil {
		return nil, fmt.Errorf("snapshot/s3: delete objects: %w", err)
	}
	gone = make(map[string]bool, len(res.Deleted))
	for _, o := range res.Deleted {
		if k, ok := byFull[o.Key]; ok {
			gone[k] = true
		}
	}
	return gone, nil
}
