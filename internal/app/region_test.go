package app

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

func regionDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sp") // short: with HA it holds a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestRegionOfReplicas(t *testing.T) {
	dir := regionDir(t)
	start := func(region string, ha bool) (*App, error) {
		a, err := Start(t.Context(), Config{Role: "gateway", DataDir: dir, Store: "sqlite", HA: ha, Region: region,
			NoHandover: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err == nil {
			t.Cleanup(func() { a.Close() })
		}
		return a, err
	}
	// Without the flag, as ever.
	first, err := start("", true)
	if err != nil {
		t.Fatal(err)
	}
	if gateway.RegionOf(first.APIKey) != "" || !strings.HasPrefix(first.APIKey, "sp_") || gateway.RegionOf(first.JoinToken) != "" {
		t.Error("a server without a region makes keys of one")
	}
	// Replicas get the flag one at a time, while others serve.
	if _, err := start("eu", true); err != nil {
		t.Fatal(err)
	}
	for _, ha := range []bool{true, false} {
		for region, want := range map[string]string{"us": "this database is of region eu", "": "--region=eu"} {
			if _, err := start(region, ha); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("region %q, ha %t: %v, want %q", region, ha, err, want)
			}
		}
		if _, err := start("eu", ha); err != nil {
			t.Errorf("ha %t: %v", ha, err)
		}
	}
}

// Of replicas that start together with different regions only those of one do.
func TestRegionsThatStartTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sp.db")
	regions := []string{"eu", "us", "eu", "us"}
	errs := make([]error, len(regions))
	var wg sync.WaitGroup
	for i, region := range regions {
		st, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = claimRegion(t.Context(), st, region)
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || (errs[0] == nil) != (errs[2] == nil) || (errs[1] == nil) != (errs[3] == nil) {
		t.Errorf("%v", errs)
	}
}

func TestFirstKeyOfARegion(t *testing.T) {
	a, err := Start(t.Context(), Config{Role: "gateway", DataDir: regionDir(t), Store: "sqlite", Region: "eu",
		NoHandover: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if gateway.RegionOf(a.APIKey) != "eu" || gateway.RegionOf(a.JoinToken) != "eu" {
		t.Error("the first key or the join token has no region")
	}
}

func TestRegionRefused(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  Config
		want string
	}{
		"a bad name":   {Config{Role: "gateway", Store: "sqlite", Region: "eu-west"}, "lowercase letters"},
		"a node":       {Config{Role: "node", Region: "eu"}, "applies to the gateway"},
		"memory store": {Config{Role: "gateway", Store: "memory", Region: "eu"}, "SQL store"},
		"file store":   {Config{Role: "gateway", Store: "file", Region: "eu"}, "SQL store"},
	} {
		c.cfg.DataDir, c.cfg.NoHandover = regionDir(t), true
		if a, err := Start(t.Context(), c.cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			if err == nil {
				a.Close()
			}
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
