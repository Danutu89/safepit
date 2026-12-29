package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// bothLook is a store that two replicas ask for its keys at the same time: the
// first answer waits until both have asked.
type bothLook struct {
	*store.SQL
	asked *sync.WaitGroup
	once  sync.Once
}

func (b *bothLook) ListAPIKeys(ctx context.Context) ([]store.APIKey, error) {
	keys, err := b.SQL.ListAPIKeys(ctx)
	b.once.Do(func() {
		b.asked.Done()
		b.asked.Wait()
	})
	return keys, err
}

// Replicas that start together on an empty store make one key, not one each.
func TestFirstAPIKeyOfTwoReplicas(t *testing.T) {
	var asked, done sync.WaitGroup
	asked.Add(2)
	path := filepath.Join(t.TempDir(), "sp.db")
	apps := make([]*App, 2)
	errs := make([]error, 2)
	for i := range apps {
		db, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		st := &bothLook{SQL: db, asked: &asked}
		gw, err := gateway.New(gateway.Config{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gw.Close() })
		apps[i] = &App{Store: st, Gateway: gw}
	}
	for i, a := range apps {
		done.Add(1)
		go func() {
			defer done.Done()
			errs[i] = a.firstAPIKey(t.Context())
		}()
	}
	done.Wait()
	made := 0
	for i, a := range apps {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if a.APIKey != "" {
			made++
		} else if !a.ExistingAPIKey || a.APIKeysRevoked {
			t.Errorf("the other replica: existing %t, revoked %t", a.ExistingAPIKey, a.APIKeysRevoked)
		}
	}
	if keys, err := apps[0].Store.ListAPIKeys(t.Context()); err != nil || made != 1 || len(keys) != 1 {
		t.Errorf("%d keys made, %d in the store (%v), want 1", made, len(keys), err)
	}
}
