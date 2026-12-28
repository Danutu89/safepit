package snapshot

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Open builds the SnapshotStore from a flag/DSN-like spec:
//
//	""                                      disk:<dataDir>/snapshots (default)
//	disk:<dir>                              local disk store
//	s3://bucket/prefix?endpoint=https://…&region=us-east-1&path_style=true
//
// S3 credentials come from AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY (never
// from the spec or logs). Optional query parameters: path_style (default
// true), cache_max_bytes (default a tenth of the disk of dataDir, 0 = no
// limit), part_size, block_size, pack_size (0 = no packs), parallel, workers,
// lazy_memory (default true).
//
// It also removes what a crashed process left on the local disk, so a node
// calls it once, when it already has dataDir for itself.
func Open(spec, dataDir string) (SnapshotStore, error) {
	if spec == "" {
		if dataDir == "" {
			return nil, fmt.Errorf("snapshot: disk store needs a data dir")
		}
		spec = "disk:" + filepath.Join(dataDir, "snapshots")
	}
	if dir, ok := strings.CutPrefix(spec, "disk:"); ok {
		if dir == "" {
			return nil, fmt.Errorf("snapshot: disk: needs a directory")
		}
		d, err := NewDisk(dir)
		if err != nil {
			return nil, err
		}
		d.removeStale()
		return d, nil
	}
	if strings.HasPrefix(spec, "s3://") {
		u, err := url.Parse(spec)
		if err != nil {
			return nil, fmt.Errorf("snapshot: bad s3 URL: %w", err)
		}
		if u.Host == "" {
			return nil, fmt.Errorf("snapshot: s3 URL needs a bucket")
		}
		q := u.Query()
		cfg := S3Config{
			Bucket:    u.Host,
			Prefix:    strings.Trim(u.Path, "/"),
			Region:    q.Get("region"),
			Endpoint:  q.Get("endpoint"),
			AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			PathStyle: true,
		}
		if ps := q.Get("path_style"); ps != "" {
			v, err := strconv.ParseBool(ps)
			if err != nil {
				return nil, fmt.Errorf("snapshot: bad path_style %q", ps)
			}
			cfg.PathStyle = v
			cfg.VirtualHost = !v
		}
		if dataDir != "" {
			cfg.CacheDir = filepath.Join(dataDir, "snapshot-cache")
			// Nothing in it can be trusted to be current, and it holds
			// the memory of sandboxes.
			if err := emptyDir(cfg.CacheDir); err != nil {
				return nil, fmt.Errorf("snapshot: empty the cache: %w", err)
			}
			cfg.CacheMaxBytes = defaultCacheBytes(dataDir)
		}
		if v := q.Get("cache_max_bytes"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("snapshot: bad cache_max_bytes %q", v)
			}
			cfg.CacheMaxBytes = n
		}
		if v := q.Get("part_size"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("snapshot: bad part_size %q", v)
			}
			cfg.PartSize = n
		}
		if v := q.Get("block_size"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < minBlockSize || n > maxBlockSize || n%minBlockSize != 0 {
				return nil, fmt.Errorf("snapshot: bad block_size %q (a multiple of 4096 up to 64 MiB)", v)
			}
			cfg.BlockSize = n
		}
		if v := q.Get("parallel"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 64 {
				return nil, fmt.Errorf("snapshot: bad parallel %q (1 to 64)", v)
			}
			cfg.Parallel = n
		}
		if v := q.Get("pack_size"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n != 0 && (n < minPackSize || n > maxPackSize) {
				return nil, fmt.Errorf("snapshot: bad pack_size %q (0, or 1 MiB to 64 MiB in bytes)", v)
			}
			if cfg.PackSize = n; n == 0 {
				cfg.PackSize = -1
			}
		}
		if v := q.Get("workers"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1024 {
				return nil, fmt.Errorf("snapshot: bad workers %q (1 to 1024)", v)
			}
			cfg.Workers = n
		}
		if v := q.Get("lazy_memory"); v != "" {
			on, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("snapshot: bad lazy_memory %q", v)
			}
			cfg.NoLazyMemory = !on
		}
		return NewS3(cfg), nil
	}
	return nil, fmt.Errorf("snapshot: unknown store %q (want disk:<dir> or s3://bucket/prefix)", spec)
}
