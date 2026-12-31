package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// LocalPath implements LocalPather: it downloads key into CacheDir
// atomically (temp file + rename), deduplicates concurrent downloads of the
// same key, re-downloads when the object is no longer the one cached (its
// ETag changed), and evicts least-recently-used files above CacheMaxBytes
// (never the file returned). Another call may evict it right after: a caller
// that finds it gone reads the blob with Get.
func (s *S3) LocalPath(key string) (string, error) { return s.localPath(key, nil) }

// localPath is LocalPath for a blob that may be sealed: the copy is not. A copy
// counts only for the snapshot that it was made of, whatever the bucket says of the
// object now.
func (s *S3) localPath(key string, sl *seals) (string, error) {
	if s.Config.CacheDir == "" {
		return "", errors.New("snapshot/s3: CacheDir is not configured")
	}
	clean, err := cleanObjectKey(key)
	if err != nil {
		return "", err
	}
	path := s.cachePath(clean)

	ctx := context.Background()
	for {
		info, version, err := s.stat(ctx, key)
		if err != nil {
			return "", err
		}
		// Single-flight: one download per key at a time.
		s.cacheMu.Lock()
		if call := s.downloads[clean]; call != nil {
			s.cacheMu.Unlock()
			<-call.done
			if call.err != nil {
				return "", call.err
			}
			// It may have started before the object was replaced.
			continue
		}
		if version != "" && sl != nil {
			version += "\x00" + sl.run
		}
		size := info.Size
		if isBlocksKey(clean) || sl != nil {
			size = s.cacheSize[clean]
		}
		if version != "" && s.cacheVer[clean] == version {
			if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && fi.Size() == size {
				s.cacheUse[clean] = time.Now().UnixNano()
				s.cacheMu.Unlock()
				s.evict(clean, path)
				return path, nil
			}
		}
		call := &downloadCall{done: make(chan struct{})}
		s.downloads[clean] = call
		s.cacheMu.Unlock()

		got, size, err := s.download(ctx, key, path, sl)
		s.cacheMu.Lock()
		if err == nil {
			if sl != nil {
				got += "\x00" + sl.run
			}
			s.cacheVer[clean] = got
			s.cacheSize[clean] = size
			s.cacheUse[clean] = time.Now().UnixNano()
		}
		call.err = err
		delete(s.downloads, clean)
		close(call.done)
		s.cacheMu.Unlock()
		if err != nil {
			return "", err
		}
		s.evict(clean, path)
		return path, nil
	}
}

func (s *S3) cachePath(clean string) string {
	return filepath.Join(s.Config.CacheDir, filepath.FromSlash(clean))
}

// dropCached removes the local copy of an object that was replaced or
// deleted.
func (s *S3) dropCached(key string) {
	clean, err := cleanObjectKey(key)
	if err != nil || s.Config.CacheDir == "" {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	delete(s.cacheVer, clean)
	delete(s.cacheSize, clean)
	delete(s.cacheUse, clean)
	if os.Remove(s.cachePath(clean)) == nil {
		pruneEmptyDirs(filepath.Dir(s.cachePath(clean)), s.Config.CacheDir)
	}
}

// download returns the ETag and size of what it wrote to dst. A block list
// is written as the file it describes.
func (s *S3) download(ctx context.Context, key, dst string, sl *seals) (string, int64, error) {
	if isBlocksKey(key) {
		version, size, err := s.assemble(ctx, key, dst, sl)
		if err != nil {
			return "", 0, fmt.Errorf("snapshot/s3: cache download %s: %w", key, err)
		}
		return version, size, nil
	}
	rc, version, err := s.getOpened(ctx, key, sl)
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()
	n, err := writeAtomic(dst, ".dl-*", rc)
	if err != nil {
		return "", 0, fmt.Errorf("snapshot/s3: cache download %s: %w", key, err)
	}
	return version, n, nil
}

// evict removes least-recently-used cached files until the cache fits in
// CacheMaxBytes, never removing current (the file just returned) or keys
// currently being downloaded.
func (s *S3) evict(currentKey, currentPath string) {
	if s.Config.CacheMaxBytes <= 0 {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	type entry struct {
		key  string
		path string
		size int64
		used int64
	}
	var entries []entry
	var total int64
	filepath.WalkDir(s.Config.CacheDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".dl-") {
			return nil
		}
		rel, err := filepath.Rel(s.Config.CacheDir, p)
		if err != nil {
			return nil
		}
		k := filepath.ToSlash(rel)
		if _, busy := s.downloads[k]; busy && k != currentKey {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		used := s.cacheUse[k]
		if used == 0 {
			used = fi.ModTime().UnixNano()
		}
		size := diskUsage(fi)
		entries = append(entries, entry{key: k, path: p, size: size, used: used})
		total += size
		return nil
	})
	if total <= s.Config.CacheMaxBytes {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].used < entries[j].used })
	for _, e := range entries {
		if total <= s.Config.CacheMaxBytes {
			break
		}
		if e.key == currentKey || filepath.Clean(e.path) == filepath.Clean(currentPath) {
			continue
		}
		if _, busy := s.downloads[e.key]; busy {
			continue
		}
		if err := os.Remove(e.path); err == nil {
			total -= e.size
			delete(s.cacheUse, e.key)
			delete(s.cacheVer, e.key)
			delete(s.cacheSize, e.key)
		}
	}
}
